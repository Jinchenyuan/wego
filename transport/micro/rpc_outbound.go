package micro

import (
	"context"
	"errors"
	"sync"

	"go-micro.dev/v5/client"
	"go-micro.dev/v5/transport"
)

// A generated proxy retains the client even after its Service has stopped.
// Close admission before waiting for calls that already entered the client.
type outboundState struct {
	mu       sync.Mutex
	stopping bool
	active   int
	drained  chan struct{}
	closed   bool
	conns    map[*outboundConn]struct{}
}

func (s *outboundState) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return false
	}
	s.active++
	return true
}

func (s *outboundState) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active--
	if s.active == 0 && s.drained != nil {
		close(s.drained)
	}
}

func (s *outboundState) stopAccepting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopping = true
	if s.active > 0 {
		s.drained = make(chan struct{})
	}
}

func (s *outboundState) shutdown(ctx context.Context) error {
	if s.drained != nil {
		select {
		case <-s.drained:
		case <-ctx.Done():
		}
	}
	s.mu.Lock()
	s.closed = true
	conns := s.conns
	s.conns = nil
	s.mu.Unlock()

	// Detaching the map makes it safe to iterate while go-micro also
	// releases sockets. A custom Close may block beyond the stop budget.
	if len(conns) == 0 {
		return ctx.Err()
	}
	done := make(chan error, len(conns))
	for conn := range conns {
		go func() { done <- conn.Close() }()
	}
	var err error
	for range conns {
		select {
		case e := <-done:
			err = errors.Join(err, e)
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		}
	}
	return err
}

// go-micro v5.19.1 has no public client Close method. Track physical
// connections at Dial, including those returned to its private idle pool.
type outboundTransport struct {
	transport.Transport
	owner *outboundState
}

func (tr *outboundTransport) Dial(addr string, opts ...transport.DialOption) (transport.Client, error) {
	s := tr.owner
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, ErrStopped
	}
	c, err := tr.Transport.Dial(addr, opts...)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.Join(ErrStopped, c.Close())
	}
	conn := &outboundConn{Client: c, owner: s, target: addr}
	if s.conns == nil {
		s.conns = make(map[*outboundConn]struct{})
	}
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
	return conn, nil
}

type outboundConn struct {
	transport.Client
	owner  *outboundState
	target string
	once   sync.Once
	err    error
}

// The pool looks up by Dial target and releases by Remote. A proxy or
// resolved hostname can otherwise put the socket under a different key.
func (c *outboundConn) Remote() string { return c.target }

func (c *outboundConn) Close() error {
	c.once.Do(func() {
		c.err = c.Client.Close()
		c.owner.mu.Lock()
		delete(c.owner.conns, c)
		c.owner.mu.Unlock()
	})
	return c.err
}

func (c *rpcClient) Stream(ctx context.Context, req client.Request, opts ...client.CallOption) (client.Stream, error) {
	if !c.begin() {
		return nil, ErrStopped
	}
	defer c.end()
	return c.Client.Stream(ctx, req, opts...)
}

func (c *rpcClient) Publish(ctx context.Context, msg client.Message, opts ...client.PublishOption) error {
	if !c.begin() {
		return ErrStopped
	}
	defer c.end()
	return c.Client.Publish(ctx, msg, opts...)
}
