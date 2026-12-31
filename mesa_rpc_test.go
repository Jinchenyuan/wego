package wego

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func TestMesaRPCConfig(t *testing.T) {
	for _, bad := range []RPCConfig{
		{ListenAddress: "localhost:invalid"},
		{Service: ServiceScheme{Port: -1}},
	} {
		if err := (Config{RPC: bad}).Validate(); err == nil {
			t.Fatal(bad)
		}
		if _, err := New(WithRPCConfig(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err := New(WithServiceScheme(ServiceScheme{Port: 9001})); !errors.Is(err, ErrEtcdNotConfigured) {
		t.Fatal(err)
	}
	if _, err := New(WithWegoRPCRegistry((*discovery.Memory)(nil))); !errors.Is(err, ErrWegoRPCNotConfigured) {
		t.Fatal(err)
	}
	plain, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Shutdown(context.Background())
	if _, err := plain.RPCClient(); !errors.Is(err, ErrWegoRPCNotConfigured) {
		t.Fatal(err)
	}
	if _, err := plain.RPCHealth(t.Context(), "orders", ""); !errors.Is(err, ErrWegoRPCNotConfigured) {
		t.Fatal(err)
	}
	if err := plain.RegisterRPC("orders", mesaEcho()); !errors.Is(err, ErrWegoRPCNotConfigured) {
		t.Fatal(err)
	}
	cfg := Config{RPC: RPCConfig{ListenAddress: "127.0.0.1:0"}}
	opts, err := cfg.Options()
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(append(opts, WithWegoRPCRegistry(&discovery.Memory{}))...)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(context.Background())
	if err := m.RegisterRPC("orders", mesaEcho()); err != nil {
		t.Fatal(err)
	}
	c, err := m.RPCClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.(*direct.ServiceClient).Instances(t.Context(), "orders"); err != nil {
		t.Fatal(err)
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), "orders", "echo", 1, new(int)); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := m.RPCHealth(t.Context(), "orders", "echo"); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
}

func mesaEcho() rpc.Method {
	return rpc.NewMethod("echo", codec.JSON, func(_ context.Context, v *int) (*int, error) { return v, nil })
}

func TestMesaNativeRollback(t *testing.T) {
	var reg discovery.Memory
	failure := errors.New("failed after Wego startup")
	m, err := New(WithWegoRPCRegistry(&reg), WithServiceScheme(ServiceScheme{InstanceID: "one"}), WithServers(&lifecycleServer{startErr: failure}))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterRPC("svc", mesaEcho()); err != nil {
		t.Fatal(err)
	}
	c, err := m.RPCClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.(*direct.ServiceClient).Instances(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	if err := m.Run(t.Context()); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err := c.Call(t.Context(), "svc", "echo", 1, new(int)); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
	addr := m.native.Addr().String()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal("listener leaked", err)
	}
	defer ln.Close()
	h, err := reg.Register(t.Context(), discovery.Instance{Service: "svc", ID: "one", Address: addr})
	if err != nil {
		t.Fatal("registration leaked", err)
	}
	defer h.Close(t.Context())
}

type blockingRPCRegistry struct {
	discovery.Memory
	entered chan struct{}
}

func (r *blockingRPCRegistry) Register(ctx context.Context, _ discovery.Instance) (discovery.Registration, error) {
	close(r.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestMesaNativeCancelStartup(t *testing.T) {
	reg := &blockingRPCRegistry{entered: make(chan struct{})}
	m, err := New(WithWegoRPCRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterRPC("svc", mesaEcho()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(t.Context()) }()
	select {
	case <-reg.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if m.State() != StateStopped {
		t.Fatal(m.State())
	}
}

func TestMesaNativeStopDeadline(t *testing.T) {
	m, err := New(WithWegoRPCRegistry(&discovery.Memory{}))
	if err != nil {
		t.Fatal(err)
	}
	entered, canceled := make(chan struct{}), make(chan struct{})
	release, closed := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	if err := m.OnCleanup(func() error { close(closed); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterRPC("svc", rpc.NewMethod("wait", codec.JSON, func(ctx context.Context, v *int) (*int, error) {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil, ctx.Err()
	})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(t.Context()) }()
	for m.State() != StateRunning {
		select {
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	c, err := m.RPCClient()
	if err != nil {
		t.Fatal(err)
	}
	call := make(chan error, 1)
	go func() { call <- c.Call(ctx, "svc", "wait", 1, new(int)) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stop, expire := context.WithTimeout(ctx, 10*time.Millisecond)
	defer expire()
	if err := m.Shutdown(stop); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := <-call; err == nil {
		t.Fatal("active call did not fail")
	}
	select {
	case <-closed:
		t.Fatal("resources released before RPC handler exited")
	case <-time.After(20 * time.Millisecond):
	}
	if m.State() != StateStopping {
		t.Fatal(m.State())
	}
	unblock()
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
