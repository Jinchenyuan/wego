package wego

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/transport"
)

type shutdownProbe struct {
	name string
	stop func(context.Context) error
}

func (p *shutdownProbe) Name() string                   { return p.name }
func (p *shutdownProbe) Start(context.Context) error    { return nil }
func (p *shutdownProbe) Stop(ctx context.Context) error { return p.stop(ctx) }

func TestShutdownNotifiesEveryStopper(t *testing.T) {
	server := &lifecycleServer{}
	m, err := New(WithServers(server))
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	failure := errors.New("late stop error")
	first := &shutdownProbe{"first", func(ctx context.Context) error {
		calls.Add(1)
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Errorf("first stop context: %v", ctx.Err())
		}
		return failure
	}}
	last := &shutdownProbe{"last", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
	if err := m.RegisterComponent(first, last); err != nil {
		t.Fatal(err)
	}
	done := runMesa(t, m)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	err = <-done
	if calls.Load() != 1 || server.stopped.Load() != 1 || !errors.Is(err, failure) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first=%d server=%d Run=%v", calls.Load(), server.stopped.Load(), err)
	}
	if err := m.Shutdown(t.Context()); !errors.Is(err, failure) {
		t.Fatal(err)
	}
}

func TestShutdownBlockedStopKeepsResources(t *testing.T) {
	m, err := New()
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	entered, notified, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	if err := m.OnCleanup(func() error { close(closed); return nil }); err != nil {
		t.Fatal(err)
	}
	first := &shutdownProbe{"first", func(ctx context.Context) error { close(notified); return ctx.Err() }}
	last := &shutdownProbe{"last", func(context.Context) error { close(entered); <-release; return nil }}
	if err := m.RegisterComponent(first, last); err != nil {
		t.Fatal(err)
	}
	done := runMesa(t, m)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- m.Shutdown(ctx) }()
	timeout := time.After(2 * time.Second)
	select {
	case <-entered:
	case <-timeout:
		close(release)
		t.Fatal("stop not started")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Shutdown: %v", err)
		}
	case <-timeout:
		close(release)
		t.Fatal("Shutdown blocked on non-cooperative Stop")
	}
	select {
	case <-notified:
	case <-timeout:
		close(release)
		t.Fatal("remaining component not notified")
	}
	if m.State() != StateStopping {
		t.Error(m.State())
	}
	select {
	case <-closed:
		t.Error("resources released early")
	default:
	}
	select {
	case <-done:
		close(release)
		t.Fatal("Run returned before cleanup")
	default:
	}
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-closed:
	default:
		t.Fatal("missing cleanup")
	}
}

func TestMesaGracePeriod(t *testing.T) {
	for _, mode := range []string{"shutdown", "parent", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			blocked := make(chan struct{})
			defer close(blocked)
			server := &lifecycleServer{stopWait: blocked}
			servers := []transport.Server{server}
			failure := errors.New("failed startup")
			if mode == "rollback" {
				servers = append(servers, &lifecycleServer{startErr: failure})
			}
			m, err := New(WithShutdownTimeout(20*time.Millisecond), WithServers(servers...))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := make(chan error, 1)
			go func() { run <- m.Run(ctx) }()
			timeout := time.After(2 * time.Second)
			if mode != "rollback" {
				for m.State() != StateRunning {
					select {
					case <-timeout:
						t.Fatal("not running")
					case err := <-run:
						t.Fatal(err)
					case <-time.After(time.Millisecond):
					}
				}
				if err := m.Run(ctx); !errors.Is(err, ErrRuntimeStarted) {
					t.Fatal(err)
				}
				if mode == "parent" {
					cancel()
				} else {
					go func() { _ = m.Shutdown(context.Background()) }()
				}
			}
			select {
			case err := <-run:
				if !errors.Is(err, context.DeadlineExceeded) || (mode == "rollback" && !errors.Is(err, failure)) {
					t.Fatal(err)
				}
			case <-timeout:
				t.Fatal("no shutdown deadline")
			}
			if err := m.Shutdown(t.Context()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, failure) {
				t.Fatal(err)
			}
			if server.stopped.Load() != 1 || m.State() != StateStopped {
				t.Fatal("did not finish rollback")
			}
			if err := m.Run(t.Context()); !errors.Is(err, ErrRuntimeStarted) {
				t.Fatal(err)
			}
		})
	}
}

type drainingProbe struct {
	shutdownProbe
	waiting chan struct{}
	release chan struct{}
	err     error
}

func (p *drainingProbe) Wait(ctx context.Context) error {
	close(p.waiting)
	select {
	case <-p.release:
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestShutdownWaitsForAllWorkers(t *testing.T) {
	m, err := New()
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	cleanupErr := errors.New("cleanup")
	if err := m.OnCleanup(func() error { close(closed); return cleanupErr }); err != nil {
		t.Fatal(err)
	}
	var workers []*drainingProbe
	for _, name := range []string{"one", "two"} {
		p := &drainingProbe{
			shutdownProbe: shutdownProbe{name, func(ctx context.Context) error { return ctx.Err() }},
			waiting:       make(chan struct{}), release: make(chan struct{}), err: errors.New(name),
		}
		if err := m.RegisterComponent(p); err != nil {
			t.Fatal(err)
		}
		workers = append(workers, p)
	}
	done := runMesa(t, m)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, p := range workers {
		select {
		case <-p.waiting:
		case <-time.After(2 * time.Second):
			t.Fatal("missing Wait", p.name)
		}
		select {
		case <-closed:
			t.Fatal("early resource close")
		default:
		}
		close(p.release)
	}
	err = <-done
	for _, want := range []error{context.Canceled, workers[0].err, workers[1].err, cleanupErr} {
		if !errors.Is(err, want) {
			t.Fatalf("missing %v in %v", want, err)
		}
	}
}
