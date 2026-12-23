package micro

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"go-micro.dev/v5/client"
	microerrors "go-micro.dev/v5/errors"
	"go-micro.dev/v5/metadata"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/server"
	"go-micro.dev/v5/transport"
	"go-micro.dev/v5/transport/headers"
)

// Call wrappers run after discovery and backoff. In go-micro v5.19.1
// ConnectionTimeout also closes the codec while Recv may still be reading.
// Send a shorter handler budget separately and let Call enforce ctx.Done().
func withCallDeadline(next client.CallFunc) client.CallFunc {
	return func(ctx context.Context, node *registry.Node, req client.Request, rsp any, opts client.CallOptions) error {
		if err := ctx.Err(); err != nil {
			return microerrors.Timeout("go.micro.client", "call timeout: %v", err)
		}
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return microerrors.Timeout("go.micro.client", "call timeout: %v", context.DeadlineExceeded)
			}
			if opts.DialTimeout < 0 {
				opts.DialTimeout = transport.DefaultDialTimeout
			}
			if opts.DialTimeout == 0 || opts.DialTimeout > remaining {
				opts.DialTimeout = remaining
			}
			limit := opts.ConnectionTimeout
			if limit == 0 {
				limit = client.DefaultConnectionTimeout
			}
			if remaining < limit {
				ctx = metadata.Set(ctx, budgetHeader, strconv.FormatInt(remaining.Nanoseconds(), 10))
			}
		}
		// Capture go-micro's default request deadline as well as explicit
		// caller deadlines. It is established inside the outer Call.
		if r, ok := req.(*rpcJSONRequest); ok {
			r.mu.Lock()
			r.ctx = ctx
			r.mu.Unlock()
		}
		err := next(ctx, node, req, rsp, opts)
		// The socket and the request timer may expire in either order.
		if err != nil {
			if d, ok := ctx.Deadline(); ok && !time.Now().Before(d) {
				return microerrors.Timeout("go.micro.client", "call timeout: %v", context.DeadlineExceeded)
			}
		}
		return err
	}
}

// Keep the go-micro v5.19.1 workarounds on inbound sockets only. ServeConn
// selects a pseudo-socket and schedules its timeout before calling the router.
type rpcTransport struct {
	transport.Transport
	// Start owns the listener until go-micro successfully starts its server.
	pending *rpcListener
}
type rpcListener struct {
	transport.Listener
	close func() error
}

func (l *rpcListener) Close() error { return l.close() }

type rpcSocket struct{ transport.Socket }

func (t *rpcTransport) Listen(addr string, opts ...transport.ListenOption) (transport.Listener, error) {
	l, err := listenRPC(t.Transport, addr, opts...)
	if err != nil {
		return nil, err
	}
	t.pending = &rpcListener{Listener: l, close: sync.OnceValue(l.Close)}
	return t.pending, nil
}

func (l *rpcListener) Accept(serve func(transport.Socket)) error {
	return l.Listener.Accept(func(s transport.Socket) { serve(rpcSocket{s}) })
}

func (s rpcSocket) Recv(msg *transport.Message) error {
	if err := s.Socket.Recv(msg); err != nil {
		return err
	}
	return prepareRPC(msg.Header)
}

func (s rpcSocket) Send(msg *transport.Message) error {
	// Router errors can echo the request headers without invoking a handler.
	h := msg.Header
	delete(h, deadlineHeader)
	// Normalizing the ID also makes go-micro emit a duplicate legacy
	// X-Micro-ID on unary replies. Keep only the current response ID.
	if id := h[headers.ID]; id != "" && h["X-"+headers.ID] == id &&
		len(h) == 3 && h[headers.ContentType] != "" {
		delete(h, "X-"+headers.ID)
	}
	return s.Socket.Send(msg)
}

const (
	budgetHeader   = "Wego-Rpc-Timeout"
	deadlineHeader = "Wego-Rpc-Deadline"
)

// A process-local origin preserves the monotonic clock across dispatch.
var rpcEpoch = time.Now()

// Match go-micro's stream, event and legacy codec selection in setupProtocol.
func isUnaryRPC(h map[string]string) bool {
	has := func(key, alias string) bool { return h[key] != "" || h[alias] != "" }
	switch {
	case has(headers.Stream, "X-Micro-Stream"), has(headers.Message, "X-Micro-Topic"):
		return false
	case has(headers.Protocol, "X-Micro-Protocol"):
		return true
	case has(headers.Target, "X-Micro-Target"):
		return false
	default:
		return has(headers.Request, "X-Micro-Service") || has(headers.Endpoint, "X-Micro-Endpoint") ||
			has(headers.Method, "X-Micro-Method")
	}
}

func prepareRPC(h map[string]string) error {
	unary := isUnaryRPC(h)
	// HTTP canonicalizes Micro-ID to Micro-Id. ServeConn uses the exact
	// Micro-ID key and can otherwise route unrelated calls to the same socket.
	var id string
	var budget string
	for k, v := range h {
		switch {
		case len(k) == len(deadlineHeader) && strings.EqualFold(k, deadlineHeader):
			delete(h, k)
		case unary && len(k) == len(budgetHeader) && strings.EqualFold(k, budgetHeader):
			if v == "" || (budget != "" && budget != v) {
				return errors.New("invalid or conflicting RPC budget")
			}
			budget = v
			delete(h, k)
		case unary && len(k) == len(headers.ID) && strings.EqualFold(k, headers.ID):
			if strings.TrimSpace(v) == "" || (id != "" && id != v) {
				return errors.New("invalid or conflicting RPC request ID")
			}
			id = v
			if k != headers.ID {
				delete(h, k)
			}
		}
	}
	if !unary {
		return nil
	}
	if id == "" {
		return errors.New("missing RPC request ID")
	}
	h[headers.ID] = id

	// ServeConn defers cancellation until the connection closes. Move the
	// timer to the handler but charge dispatch and decoding to its budget.
	raw, hasTimeout := h["Timeout"]
	if hasTimeout || budget != "" {
		limit, err := strconv.ParseUint(raw, 10, 63)
		if hasTimeout && err != nil {
			return errors.New("invalid RPC timeout")
		}
		if budget != "" {
			ns, err := strconv.ParseUint(budget, 10, 63)
			if err != nil {
				return errors.New("invalid RPC budget")
			}
			if !hasTimeout || ns < limit {
				raw = budget
			}
		}
		delete(h, "Timeout")
		var buf [20]byte
		start := strconv.AppendInt(buf[:0], time.Since(rpcEpoch).Nanoseconds(), 10)
		h[deadlineHeader] = string(start) + ":" + raw
	}
	return nil
}

// Keep this state separate from Service. A server connection can outlive
// the listener, and must not keep the service's own client pool reachable.
type rpcHandlers struct {
	mu      sync.Mutex
	stopped bool
	active  map[context.Context]context.CancelFunc
	drained chan struct{}
}

func (s *rpcHandlers) stopAccepting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if len(s.active) > 0 {
		s.drained = make(chan struct{})
	}
}

func (s *rpcHandlers) wait(ctx context.Context) error {
	if s.drained == nil {
		return nil
	}
	select {
	case <-s.drained:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, cancel := range s.active {
			cancel()
		}
		return ctx.Err()
	}
}

// Stream contexts belong to go-micro. Track unary handlers until they return
// so Mesa can keep their dependencies alive while shutting down.
func (s *rpcHandlers) withRPCDeadline(next server.HandlerFunc) server.HandlerFunc {
	return func(ctx context.Context, req server.Request, rsp any) error {
		if req.Stream() {
			s.mu.Lock()
			stopped := s.stopped
			s.mu.Unlock()
			if stopped {
				return ErrStopped
			}
			return next(ctx, req, rsp)
		}
		ctx, cancel, err := requestContext(ctx, req.Header())
		if err != nil {
			return err
		}
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			cancel()
			return ErrStopped
		}
		if s.active == nil {
			s.active = make(map[context.Context]context.CancelFunc)
		}
		s.active[ctx] = cancel
		s.mu.Unlock()
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.active, ctx)
			if s.drained != nil && len(s.active) == 0 {
				close(s.drained)
			}
			s.mu.Unlock()
		}()
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return microerrors.Timeout("wego.rpc", "%v", err)
			}
			return err
		}
		return next(ctx, req, rsp)
	}
}

func requestContext(ctx context.Context, h map[string]string) (context.Context, context.CancelFunc, error) {
	value, ok := h[deadlineHeader]
	if !ok {
		ctx, cancel := context.WithCancel(ctx)
		return ctx, cancel, nil
	}
	start, raw, _ := strings.Cut(value, ":")
	elapsed, err := strconv.ParseUint(start, 10, 63)
	if err != nil {
		return nil, nil, err
	}
	ns, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return nil, nil, err
	}
	delete(h, deadlineHeader)
	h["Timeout"] = raw
	// ServeConn copies the headers into a separate metadata map.
	if md, ok := metadata.FromContext(ctx); ok {
		delete(md, deadlineHeader)
		md["Timeout"] = raw
		ctx = metadata.NewContext(ctx, md)
	}

	deadline := rpcEpoch.Add(time.Duration(elapsed)).Add(time.Duration(ns))
	ctx, cancel := context.WithDeadline(ctx, deadline)
	return ctx, cancel, nil
}
