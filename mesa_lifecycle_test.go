package wego

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/test/bufconn"
)

// runMesa waits for a real transition to Running, including all Start calls.
func runMesa(t *testing.T, m *Mesa) <-chan error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	for m.State() != StateRunning {
		select {
		case err := <-done:
			t.Fatalf("Run exited during startup: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	return done
}

type recordedItem struct {
	name              string
	stopped           *[]string
	startErr, stopErr error
}

func (s *recordedItem) Name() string                { return s.name }
func (s *recordedItem) GetType() transport.NetType  { return transport.TCP }
func (s *recordedItem) Start(context.Context) error { return s.startErr }
func (s *recordedItem) Stop(context.Context) error {
	*s.stopped = append(*s.stopped, s.name)
	return s.stopErr
}

func TestMesaStopOrder(t *testing.T) {
	for _, mode := range []string{"before-run", "running", "server-failure", "component-failure"} {
		t.Run(mode, func(t *testing.T) {
			var stopped []string
			item := func(name string) *recordedItem { return &recordedItem{name: name, stopped: &stopped} }
			a, b, c, d := item("A"), item("B"), item("C"), item("D")
			startErr := errors.New("start failed")
			switch mode {
			case "server-failure":
				b.startErr = startErr
			case "component-failure":
				d.startErr = startErr
			}
			m, err := New(WithServers(a, b), WithWegoRPCRegistry(&discovery.Memory{}))
			if err != nil {
				t.Fatal(err)
			}
			if err := m.RegisterComponent(c, d); err != nil {
				t.Fatal(err)
			}
			client, err := m.RPCClient()
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			switch mode {
			case "running":
				done := runMesa(t, m)
				if err := m.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				want = []string{"D", "C", "B", "A"}
			case "server-failure", "component-failure":
				if err := m.Run(t.Context()); !errors.Is(err, startErr) {
					t.Fatalf("Run: %v", err)
				}
				want = []string{"A"}
				if mode == "component-failure" {
					want = []string{"C", "B", "A"}
				}
			}
			if err := m.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(stopped, want) {
				t.Fatalf("stopped %v, want %v", stopped, want)
			}
			if err := client.Call(t.Context(), "svc", "echo", 1, new(int)); !errors.Is(err, direct.ErrClosed) {
				t.Fatalf("shared client still open: %v", err)
			}
		})
	}
}

func TestMesaReportsRollbackErrors(t *testing.T) {
	var stopped []string
	first, second, failure := errors.New("first stop"), errors.New("second stop"), errors.New("startup")
	m, err := New(WithServers(
		&recordedItem{name: "A", stopped: &stopped, stopErr: first},
		&recordedItem{name: "B", stopped: &stopped, stopErr: second},
		&recordedItem{name: "C", stopped: &stopped, startErr: failure},
	))
	if err != nil {
		t.Fatal(err)
	}
	runErr := m.Run(t.Context())
	closeErr := m.Shutdown(t.Context())
	if !errors.Is(runErr, failure) || errors.Is(closeErr, failure) {
		t.Fatalf("Run=%v, Shutdown=%v", runErr, closeErr)
	}
	for _, want := range []error{first, second} {
		if !errors.Is(runErr, want) || !errors.Is(closeErr, want) {
			t.Fatalf("missing %v in Run=%v, Shutdown=%v", want, runErr, closeErr)
		}
	}
}

type observedConn struct {
	net.Conn
	closed chan struct{}
}

func (c *observedConn) Close() error {
	select {
	case c.closed <- struct{}{}:
	default:
	}
	return c.Conn.Close()
}

func TestFailedNewReleasesEtcdAndKeepsGlobals(t *testing.T) {
	ln := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	defer server.Stop()
	go server.Serve(ln)
	closed := make(chan struct{}, 1)
	cfg := clientv3.Config{
		Endpoints: []string{"localhost:2379"},
		DialOptions: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			conn, err := ln.DialContext(ctx)
			if err != nil {
				return nil, err
			}
			return &observedConn{Conn: conn, closed: closed}, nil
		})},
	}
	prev, logger := GetGlobalMesa(), GetGlobalLogger()
	_, err := New(WithProfile(Profile{Name: t.Name()}), WithEtcdConfig(cfg), WithWegoRPCOptions(direct.WithSelector(nil)))
	if !errors.Is(err, rpc.ErrInvalidClient) {
		t.Fatalf("expected invalid selector, got %v", err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("failed New left the etcd connection open")
	}
	if GetGlobalMesa() != prev || GetGlobalLogger() != logger {
		t.Fatal("failed initialization replaced globals")
	}
}

func TestMesaResourceCleanup(t *testing.T) {
	m, err := New()
	if err != nil {
		t.Fatal(err)
	}
	first, second := errors.New("first close"), errors.New("second close")
	var order []string
	m.own(func() error {
		order = append(order, "first")
		return first
	})
	m.own(func() error {
		if m.State() != StateStopping {
			t.Error("cleanup outside stopping state")
		}
		order = append(order, "second")
		return second
	})
	for range 2 {
		err := m.Shutdown(t.Context())
		if !errors.Is(err, first) || !errors.Is(err, second) {
			t.Fatalf("incomplete cleanup error: %v", err)
		}
	}
	if !slices.Equal(order, []string{"second", "first"}) {
		t.Fatalf("close order %v", order)
	}
}

type lastServer struct {
	lifecycleServer
	enter chan struct{}
}

func (s *lastServer) Start(ctx context.Context) error {
	close(s.enter)
	<-ctx.Done()
	return nil
}

func TestCancelLastStart(t *testing.T) {
	s := &lastServer{enter: make(chan struct{})}
	m, err := New(WithServers(s))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	select {
	case <-s.enter:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := m.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) || s.stopped.Load() != 1 || m.State() != StateStopped {
		t.Fatalf("Run=%v Stop=%d state=%v", err, s.stopped.Load(), m.State())
	}
}

type blockedRegistrationCheck struct {
	lifecycleServer
	entered, release chan struct{}
}

func (s *blockedRegistrationCheck) CheckRegistration(ctx context.Context) error {
	close(s.entered)
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestReadinessOverlapsShutdown(t *testing.T) {
	s := &blockedRegistrationCheck{entered: make(chan struct{}), release: make(chan struct{})}
	m, err := New(WithServers(s))
	if err != nil {
		t.Fatal(err)
	}
	run := runMesa(t, m)
	checked := make(chan HealthStatus, 1)
	go func() { checked <- m.Readiness(t.Context()) }()
	select {
	case <-s.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("readiness probe never started")
	}
	if err := m.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	close(s.release)
	if status := <-checked; status.OK || status.State != StateStopped || !status.Checks["rpc"].OK {
		t.Fatalf("stale status %+v", status)
	}
	if err := <-run; err != nil {
		t.Fatal(err)
	}
}

type namingComponent struct {
	*testComponent
	name func() string
}

func (c namingComponent) Name() string { return c.name() }

func TestRegistrationDuringShutdown(t *testing.T) {
	m, err := New()
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	c := namingComponent{&testComponent{}, func() string {
		close(entered)
		<-release
		return "late"
	}}
	result := make(chan error, 1)
	go func() { result <- m.RegisterComponent(c) }()
	<-entered
	shutdown := make(chan error, 1)
	go func() { shutdown <- m.Shutdown(t.Context()) }()
	select {
	case err := <-shutdown:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Name held lifecycle lock")
	}
	release <- struct{}{}
	if err := <-result; !errors.Is(err, ErrRuntimeStarted) || len(m.Components()) != 0 {
		t.Fatal("registration crossed shutdown", err)
	}
}
