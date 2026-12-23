package remoteexample

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/transport/micro"
	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/client"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/server"
	"go-micro.dev/v5/transport"
)

// Model a CONNECT tunnel even on hosts without a proxy configured.
type tunnelTransport struct{ transport.Transport }
type tunnelConn struct{ transport.Client }

func (c tunnelConn) Remote() string { return "proxy.invalid:8080" }

func (tr tunnelTransport) Dial(addr string, opts ...transport.DialOption) (transport.Client, error) {
	c, err := tr.Transport.Dial(addr, opts...)
	if err != nil {
		return nil, err
	}
	return tunnelConn{c}, nil
}

func TestOrdersClientShutdown(t *testing.T) {
	newMesa := ordersMesas(t, "")
	provider := newMesa("orders")
	if err := RegisterOrdersRemote(provider, OrdersService{}); err != nil {
		t.Fatal(err)
	}
	startMesa(t, provider)
	for _, mode := range []string{"running", "client-only"} {
		t.Run(mode, func(t *testing.T) {
			caller := newMesa("gateway")
			c, err := caller.RemoteClient()
			if err != nil {
				t.Fatal(err)
			}
			tr := &countingTransport{Transport: c.Options().Transport}
			if mode == "client-only" {
				tr.Transport = tunnelTransport{tr.Transport}
			}
			if err := c.Init(client.Transport(tr)); err != nil {
				t.Fatal(err)
			}
			proxy, err := NewOrdersRemote(caller)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "running" {
				startMesa(t, caller)
			}
			for range 2 {
				if _, err := proxy.Get(t.Context(), "before"); err != nil {
					t.Fatal(err)
				}
			}
			if tr.open.Load() != 1 || tr.dials.Load() != 1 {
				t.Fatalf("expected one reused connection, open=%d dials=%d", tr.open.Load(), tr.dials.Load())
			}
			if err := caller.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := proxy.Get(t.Context(), "after"); !errors.Is(err, micro.ErrStopped) {
				t.Fatalf("cached proxy: %v", err)
			}
			if err := c.Init(); !errors.Is(err, micro.ErrStopped) {
				t.Fatalf("client reinitialization: %v", err)
			}
			if _, err := c.Stream(t.Context(), nil); !errors.Is(err, micro.ErrStopped) {
				t.Fatalf("new stream: %v", err)
			}
			if tr.open.Load() != 0 || tr.dials.Load() != 1 {
				t.Fatalf("after stop: open=%d dials=%d", tr.open.Load(), tr.dials.Load())
			}
		})
	}
}

func TestOrdersClientStopDuringDial(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	if err := reg.Register(&registry.Service{Name: "orders", Nodes: []*registry.Node{{Id: "test", Address: "127.0.0.1:1"}}}); err != nil {
		t.Fatal(err)
	}
	s := micro.NewMicroServer(micro.WithRegistry(reg))
	defer s.Stop(context.Background())
	c, err := s.RemoteClient()
	if err != nil {
		t.Fatal(err)
	}
	d := &blockedDial{Transport: c.Options().Transport, started: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	release := sync.OnceFunc(func() { close(d.release) })
	defer release()
	if err := c.Init(client.Transport(d)); err != nil {
		t.Fatal(err)
	}
	p, err := NewOrdersRemote(s)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := p.Get(t.Context(), "blocked"); done <- err }()
	select {
	case <-d.started:
	case <-time.After(time.Second):
		t.Fatal("dial did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := s.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stop: %v", err)
	}
	release()
	select {
	case err := <-done:
		if err == nil || d.sent.Load() != 0 {
			t.Fatalf("late dial: %v, sends=%d", err, d.sent.Load())
		}
	case <-time.After(time.Second):
		t.Fatal("call did not exit")
	}
	select {
	case <-d.closed:
	default:
		t.Fatal("late connection not released")
	}
}

func TestMesaRPCReadiness(t *testing.T) {
	reg := registry.NewMemoryRegistry()
	newServer := func(id string) *micro.Service {
		return micro.NewMicroServer(micro.WithRegistry(reg), micro.WithServiceScheme(micro.ServiceScheme{
			Name: "orders", Version: "v1", InstanceID: id,
		}))
	}
	first, second := newServer("one"), newServer("two")
	var native server.Server
	if err := second.RegisterHandler(func(s goMicro.Service) error {
		native = s.Server()
		return native.Init(server.RegisterCheck(func(context.Context) error { return errors.New("unavailable") }))
	}); err != nil {
		t.Fatal(err)
	}
	m, err := wego.New(wego.WithServers(first, second))
	if err != nil {
		t.Fatal(err)
	}
	startMesa(t, m)
	check := func(want bool) {
		t.Helper()
		ready := m.Readiness(t.Context())
		if !m.Liveness().OK || !ready.Checks["rpc"].OK || ready.Checks["rpc.2"].OK != want || ready.OK != want {
			t.Fatalf("want second instance ready=%v, got %+v", want, ready)
		}
	}
	check(false)
	if err := native.(interface{ Register() error }).Register(); err != nil {
		t.Fatal(err)
	}
	check(true)
	// Simulate losing just this lease without notifying the registrar.
	node := &registry.Service{Name: "orders", Version: "v1", Nodes: []*registry.Node{{Id: "orders-two", Address: native.Options().Advertise}}}
	if err := reg.Deregister(node); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := reg.Register(node); err != nil {
		t.Fatal(err)
	}
	check(true)
}
