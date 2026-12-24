package direct

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/transport"
)

// Server supports serial or multiplexed unary calls.
// Registration ends when Start succeeds. A stopped server cannot restart.
type Server struct {
	cfg      config
	handlers chan struct{} // non-nil only on a multiplexed server
	buffers  transport.Buffers
	routes   map[string]map[string]rpc.Method

	mu            sync.Mutex
	listener      net.Listener
	conns         map[net.Conn]bool // true between header acceptance and response write
	starting      bool
	stopping      bool
	registrations []discovery.Registration
	stopErr       error // published by closing done
	done          chan struct{}
	cancel        context.CancelFunc
}

func NewServer(opts ...Option) *Server {
	return &Server{
		cfg:    configure(opts),
		routes: make(map[string]map[string]rpc.Method),
		conns:  make(map[net.Conn]bool),
		done:   make(chan struct{}),
	}
}

// NewMuxServer enables concurrent dispatch, out-of-order replies, Cancel
// and graceful GoAway. It also accepts serial clients using the same wire format.
func NewMuxServer(opts ...Option) *Server {
	s := NewServer(opts...)
	s.handlers = make(chan struct{}, s.cfg.handlers)
	return s
}

func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

// Start binds the address before returning. Canceling ctx forces shutdown.
func (s *Server) Start(ctx context.Context, address string) error {
	s.mu.Lock()
	base, err := s.bind(ctx, address)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	// The routes are immutable after bind. Never hold the server lock
	// across registry I/O: Stop must be able to cancel a blocked startup.
	regs, err := s.publish(base)
	s.mu.Lock()
	s.starting = false
	s.registrations = regs
	if err == nil {
		err = base.Err()
	}
	if err == nil && s.stopping {
		err = ErrClosed
	}
	s.mu.Unlock()
	if err != nil {
		s.shutdown(true)
		s.withdraw()
		close(s.done)
		return errors.Join(err, s.stopErr)
	}
	go s.accept(base)
	return nil
}

func (s *Server) bind(ctx context.Context, address string) (context.Context, error) {
	if s.stopping {
		return nil, ErrClosed
	}
	if s.listener != nil {
		return nil, ErrStarted
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.cfg.registrySet && (rpc.IsNil(s.cfg.registry) || s.handlers == nil || len(s.routes) == 0) {
		return nil, ErrRegistration
	}
	lc := net.ListenConfig{KeepAlive: 30 * time.Second}
	ln, err := lc.Listen(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	s.starting = true
	s.listener = ln
	base, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	return base, nil
}

func (s *Server) accept(base context.Context) {
	stop := context.AfterFunc(base, func() { s.shutdown(true) })
	var wg sync.WaitGroup
	for {
		c, err := s.listener.Accept()
		if err != nil {
			break
		}
		s.mu.Lock()
		if s.stopping || len(s.conns) >= s.cfg.maxConnections {
			s.mu.Unlock()
			c.Close()
			continue
		}
		s.conns[c] = false
		s.mu.Unlock()
		wg.Go(func() {
			defer func() {
				c.Close()
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
			}()
			if s.handlers != nil {
				s.serveMux(base, c)
			} else {
				s.serve(base, transport.New(c, s.cfg.limits))
			}
		})
	}
	s.shutdown(false)
	s.withdraw()
	wg.Wait()
	stop()
	s.cancel()
	close(s.done)
}

func (s *Server) shutdown(force bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.stopping {
		s.stopping = true
		if s.listener == nil {
			close(s.done)
			return
		}
		s.listener.Close()
	}
	if (force || s.starting) && s.cancel != nil {
		s.cancel()
	}
	for c, active := range s.conns {
		if !force && s.handlers != nil {
			// Wake the reader without interrupting active response writes.
			c.SetReadDeadline(time.Now())
		} else if force || !active {
			c.Close()
		}
	}
}

// Stop rejects new work, closes idle sockets and drains active calls. When
// ctx expires, it cancels handlers and closes all remaining connections.
func (s *Server) Stop(ctx context.Context) error {
	s.shutdown(false)
	select {
	case <-s.done:
		return s.stopErr
	case <-ctx.Done():
		s.shutdown(true)
		return ctx.Err()
	}
}

func (s *Server) mark(c net.Conn, active bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return false
	}
	s.conns[c] = active
	return true
}

func (s *Server) serve(base context.Context, c *transport.Conn) {
	var last uint64
	for {
		if c.SetReadDeadline(time.Now().Add(s.cfg.idle)) != nil {
			return
		}
		h, err := c.ReadHeader()
		if err != nil {
			return
		}
		timeout := s.cfg.request
		if h.Timeout != 0 {
			timeout = min(timeout, time.Duration(h.Timeout)*time.Millisecond)
		}
		until := time.Now().Add(timeout)
		if !s.mark(c.Conn, true) || c.SetDeadline(until) != nil {
			return
		}
		switch h.Type {
		case protocol.Ping:
			c.Begin()
			h.Type = protocol.Pong
			if c.Seal(h) != nil {
				return
			}
		case protocol.Request:
			if h.RequestID <= last {
				return
			}
			last = h.RequestID
			f, err := c.ReadPayload(h)
			if err != nil {
				return
			}
			ctx, cancel := context.WithDeadline(base, until)
			code, public := s.dispatch(ctx, c, f)
			cancel()
			if code == "deadline_exceeded" {
				// The server budget may be shorter than the caller's.
				if c.SetWriteDeadline(time.Now().Add(time.Second)) != nil {
					return
				}
			}
			if prepareResponse(c, h, code, public) != nil {
				return
			}
		default:
			return
		}
		if c.WriteFrame() != nil {
			return
		}
		c.Release()
		if !s.mark(c.Conn, false) {
			return
		}
	}
}

func prepareResponse(c *transport.Conn, h protocol.Header, code string, public *rpc.Error) error {
	if public != nil {
		c.Begin()
		if public.Code != "" && c.Field(protocol.ErrorCode, applicationPrefix+public.Code, false) == nil &&
			c.Field(protocol.ErrorMessage, public.Message, false) == nil {
			h.Type, h.Timeout = protocol.Response, 0
			h.Flags |= protocol.FlagError
			return c.Seal(h)
		}
		// Invalid or oversized public fields must not break the connection.
		code = "internal"
	}
	if code != "" {
		c.Begin()
		if err := c.Field(protocol.ErrorCode, code, false); err != nil {
			return err
		}
		h.Flags |= protocol.FlagError
	}
	h.Type, h.Timeout = protocol.Response, 0
	return c.Seal(h)
}
