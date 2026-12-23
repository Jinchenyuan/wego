package micro

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/client"
	microerrors "go-micro.dev/v5/errors"
	"go-micro.dev/v5/metadata"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/selector"
	"go-micro.dev/v5/server"
	"go-micro.dev/v5/transport"
	"go-micro.dev/v5/transport/headers"
)

type slowDiscovery struct {
	registry.Registry
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *slowDiscovery) GetService(name string, opts ...registry.GetOption) ([]*registry.Service, error) {
	r.once.Do(func() {
		close(r.entered)
		<-r.release
	})
	return r.Registry.GetService(name, opts...)
}

type markedSelector struct {
	selector.Selector
	marked chan error
}

func (s *markedSelector) Mark(_ string, _ *registry.Node, err error) {
	s.marked <- err
}

func TestRPCBudgetDiscovery(t *testing.T) {
	for _, mode := range []string{"context", "request", "shorter-request"} {
		t.Run(mode, func(t *testing.T) {
			s, probe := startRPCProbe(t)
			reg := &slowDiscovery{Registry: s.opts.reg, entered: make(chan struct{}), release: make(chan struct{})}
			caller := NewMicroServer(WithRegistry(reg))
			defer caller.Stop(context.Background())
			release := sync.OnceFunc(func() { close(reg.release) })
			defer release()
			c, err := caller.RemoteClient()
			if err != nil {
				t.Fatal(err)
			}
			marked := make(chan error, 2)
			if mode == "shorter-request" {
				// Replacing the selector must preserve the budget. Mark also
				// tells us when the timed-out worker has finished.
				if err := c.Init(client.Selector(&markedSelector{c.Options().Selector, marked})); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			const short = 50 * time.Millisecond
			timeout := short
			if mode != "request" {
				limit := 3 * time.Second
				if mode == "context" {
					timeout, limit = limit, short
				}
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, limit)
				defer cancel()
			}
			applied := 0
			call := func(ctx context.Context) error {
				req := c.NewRequest("probe", "RPCProbe.Echo", "ok", client.WithContentType("application/json"))
				return c.Call(ctx, req, new(string), client.WithRetries(0), func(o *client.CallOptions) {
					applied++
					o.RequestTimeout = timeout
				})
			}
			result := make(chan error, 1)
			go func() { result <- call(ctx) }()
			select {
			case <-reg.entered:
			case <-time.After(time.Second):
				t.Fatal("discovery never started")
			}
			select {
			case err := <-result:
				if err == nil || microerrors.FromError(err).Code != 408 || applied != 1 {
					t.Fatalf("discovery returned %v, option applied %d times", err, applied)
				}
			case <-time.After(time.Second):
				t.Fatal("call still waiting for discovery after its deadline")
			}
			release()
			if mode == "shorter-request" {
				select {
				case err := <-marked:
					if err == nil || microerrors.FromError(err).Code != 408 {
						t.Fatalf("late attempt: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("late discovery worker did not finish")
				}
			}
			timeout = 2 * time.Second
			if err := call(t.Context()); err != nil || len(probe.calls) != 1 {
				t.Fatalf("recovery: %v, dispatched %d calls", err, len(probe.calls))
			}
		})
	}
}

type delayedDial struct {
	transport.Transport
	timeout time.Duration
}

func (d *delayedDial) Dial(addr string, opts ...transport.DialOption) (transport.Client, error) {
	var o transport.DialOptions
	for _, opt := range opts {
		opt(&o)
	}
	d.timeout = o.Timeout
	time.Sleep(10 * time.Millisecond)
	return d.Transport.Dial(addr, opts...)
}

type delayedJSON struct {
	deadline  time.Time
	remaining time.Duration
}

func (v *delayedJSON) MarshalJSON() ([]byte, error) {
	time.Sleep(10 * time.Millisecond)
	v.remaining = time.Until(v.deadline)
	return []byte(`"encoded"`), nil
}

func TestRPCBudgetDialAndEncode(t *testing.T) {
	s, probe := startRPCProbe(t)
	c := s.service.Client()
	tr := &delayedDial{Transport: c.Options().Transport}
	if err := c.Init(client.Transport(tr)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	value := &delayedJSON{deadline: deadline}
	req := c.NewRequest("probe", "RPCProbe.Echo", value, client.WithContentType("application/json"))
	var got string
	before := time.Until(deadline)
	if err := c.Call(ctx, req, &got, client.WithRetries(0), client.WithDialTimeout(10*time.Second)); err != nil || got != "encoded" {
		t.Fatalf("call: %q %v", got, err)
	}
	md, _ := metadata.FromContext(<-probe.calls)
	ns, err := strconv.ParseInt(md["Timeout"], 10, 64)
	if tr.timeout <= 0 || tr.timeout > before || err != nil || ns <= 0 || time.Duration(ns) > value.remaining {
		t.Fatalf("before call %v, dial %v, after encoding %v, handler %v", before, tr.timeout, value.remaining, md)
	}
}

type slowDeregister struct {
	registry.Registry
	entered chan context.Context
	release chan struct{}
	done    chan error
}

func (r *slowDeregister) Deregister(s *registry.Service, opts ...registry.DeregisterOption) error {
	var o registry.DeregisterOptions
	for _, opt := range opts {
		opt(&o)
	}
	r.entered <- o.Context
	<-r.release // Emulate a registry that ignores cancellation.
	err := r.Registry.Deregister(s, opts...)
	r.done <- err
	return err
}

func TestRPCBudgetStop(t *testing.T) {
	reg := &slowDeregister{registry.NewMemoryRegistry(), make(chan context.Context, 1), make(chan struct{}), make(chan error, 1)}
	s := NewMicroServer(WithRegistry(reg), WithServiceScheme(ServiceScheme{Name: "slow-stop"}))
	if err := s.RegisterHandler(func(svc goMicro.Service) error {
		return svc.Server().Init(server.Address("127.0.0.1:0"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { close(reg.release) })
	defer release()
	addr := s.service.Server().Options().Address
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(ctx) }()
	select {
	case received := <-reg.entered:
		if received != ctx {
			t.Fatal("registry did not receive shutdown context")
		}
	case <-time.After(time.Second):
		t.Fatal("deregistration did not start")
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stop still waiting for registry")
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	release()
	select {
	case err := <-reg.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deregistration did not finish")
	}
}

type deadlineRecorder struct {
	net.Conn
	deadlines []time.Time
}

func (c *deadlineRecorder) SetDeadline(d time.Time) error {
	c.deadlines = append(c.deadlines, d)
	return nil
}

func TestRPCBudgetHTTPReuse(t *testing.T) {
	const response = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"
	conn := new(deadlineRecorder)
	c := &rpcHTTPClient{
		conn: conn, addr: "localhost",
		reader: bufio.NewReader(strings.NewReader(response + response)),
		writer: rpcRequestWriter{bufio.NewWriter(io.Discard)},
	}
	h := map[string]string{headers.Method: "Echo", budgetHeader: "50000000"}
	before := time.Now()
	for range 2 {
		if err := c.Send(&transport.Message{Header: h}); err != nil {
			t.Fatal(err)
		}
		if err := c.Recv(new(transport.Message)); err != nil {
			t.Fatal(err)
		}
		delete(h, budgetHeader)
	}
	d := conn.deadlines
	if len(d) != 3 || d[0].Before(before.Add(50*time.Millisecond)) || d[0].After(time.Now().Add(50*time.Millisecond)) ||
		!d[0].Equal(d[1]) || !d[2].IsZero() {
		t.Fatalf("expected a shared write/read deadline, then a reset before reuse, got %v", d)
	}
}
