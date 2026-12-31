package wego

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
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
