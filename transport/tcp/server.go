package tcp

import (
	"context"
	"errors"
	"log"
	"net"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/transport"
)

var ErrHandlerRequired = errors.New("tcp handler is required")
var ErrServerStarted = errors.New("tcp server already started")

type Handler func(context.Context, net.Conn)

// Server accepts connections for a single run. A failed bind can be retried.
type Server struct {
	opts     options
	mu       sync.Mutex
	handler  Handler
	listener *net.TCPListener
	conns    map[*net.TCPConn]struct{}
	cancel   context.CancelFunc
	unwatch  func() bool
	done     chan struct{}
	result   error
}

func NewTCPServer(opts ...Options) *Server {
	o := options{Type: transport.TCP}
	for _, opt := range opts {
		opt(&o)
	}
	if o.Type == 0 {
		o.Type = transport.TCP
	}
	return &Server{opts: o, handler: o.Handler, conns: make(map[*net.TCPConn]struct{})}
}

// SetHandler changes the handler for subsequent connections.
func (s *Server) SetHandler(handler Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = handler
}

func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *Server) GetType() transport.NetType { return s.opts.Type }

func (s *Server) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return ErrServerStarted
	}
	if s.handler == nil {
		return ErrHandlerRequired
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: s.opts.Host, Port: s.opts.Port})
	if err != nil {
		return err
	}
	run, cancel := context.WithCancel(ctx)
	s.listener = listener
	s.done = make(chan struct{})
	s.cancel = cancel
	s.unwatch = context.AfterFunc(ctx, s.shutdown)
	go s.acceptLoop(run, listener)
	return nil
}

func (s *Server) Stop(ctx context.Context) error {
	s.shutdown()
	return s.Wait(ctx)
}

// Wait observes the end of the accept loop and all handlers. It never
// changes their lifetime and is safe to call after a Stop timeout.
func (s *Server) Wait(ctx context.Context) error {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return s.result
	case <-ctx.Done():
		select {
		case <-done:
			return s.result
		default:
			return ctx.Err()
		}
	}
}

func (s *Server) shutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return
	}
	s.unwatch()
	s.cancel()
	if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		s.result = errors.Join(s.result, err)
	}
	s.listener = nil
	for c := range s.conns {
		_ = c.Close()
	}
}

func (s *Server) acceptLoop(ctx context.Context, listener *net.TCPListener) {
	var handlers sync.WaitGroup
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Temporary() && ctx.Err() == nil {
				select {
				case <-time.After(50 * time.Millisecond):
					continue
				case <-ctx.Done():
				}
			}
			s.mu.Lock()
			if s.listener != nil && ctx.Err() == nil {
				s.result = errors.Join(s.result, err)
			}
			s.mu.Unlock()
			break
		}
		// Register before Stop snapshots the connections, or reject the socket.
		s.mu.Lock()
		handler := s.handler
		if s.listener == nil || ctx.Err() != nil || handler == nil {
			s.mu.Unlock()
			conn.Close()
			continue
		}
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		handlers.Go(func() { s.handleConn(ctx, conn, handler) })
	}
	s.shutdown()
	handlers.Wait()
	close(s.done)
}

func (s *Server) handleConn(ctx context.Context, conn *net.TCPConn, handler Handler) {
	ctx, cancel := context.WithCancel(ctx)
	c := newConn(conn, &s.opts, cancel)
	defer func() {
		if v := recover(); v != nil {
			log.Printf("tcp handler panic: %v\n%s", v, debug.Stack())
		}
		_ = c.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	handler(ctx, c)
}
