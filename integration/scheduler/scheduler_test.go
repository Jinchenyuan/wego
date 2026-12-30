package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	mesa "github.com/Jinchenyuan/wego/integration/scheduler"
	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

func check(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func start(t *testing.T, m *wego.Mesa) <-chan error {
	t.Helper()
	run := make(chan error, 1)
	go func() { run <- m.Run(t.Context()) }()
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	deadline := time.After(5 * time.Second)
	for m.State() != wego.StateRunning {
		select {
		case err := <-run:
			t.Fatalf("unexpected exit: %v", err)
		case <-deadline:
			t.Fatal("startup timeout")
		case <-time.After(time.Millisecond):
		}
	}
	return run
}

func await(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("handler timeout")
	}
}

func job(key string) scheduler.TaskSpec {
	return scheduler.TaskSpec{Key: key, Type: "expire", RunAt: time.Now()}
}

func noop(context.Context, *scheduler.Task) error { return nil }

func TestValidation(t *testing.T) {
	var typedNil *memory.Store
	var nilHandler scheduler.HandlerFunc
	h := scheduler.HandlerFunc(noop)
	for _, tc := range []struct {
		cfg  mesa.Config
		want error
	}{
		{mesa.Config{}, scheduler.ErrStoreRequired},
		{mesa.Config{Backend: mesa.FromStore(typedNil)}, scheduler.ErrStoreRequired},
		{mesa.Config{Backend: mesa.Memory(memory.WithCapacity(0))}, scheduler.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Name: " "}, scheduler.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Namespace: " "}, scheduler.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Options: []scheduler.Option{nil}}, scheduler.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Options: []scheduler.Option{scheduler.WithConcurrency(0)}}, scheduler.ErrInvalidOption},
		{mesa.Config{Backend: mesa.Memory(), Handlers: map[string]scheduler.Handler{"": h}}, scheduler.ErrInvalidTask},
		{mesa.Config{Backend: mesa.Memory(), Handlers: map[string]scheduler.Handler{"job": nil}}, scheduler.ErrHandlerRequired},
		{mesa.Config{Backend: mesa.Memory(), Handlers: map[string]scheduler.Handler{"job": nilHandler}}, scheduler.ErrHandlerRequired},
		{mesa.Config{Backend: mesa.Memory(), Handlers: map[string]scheduler.Handler{"job": h, " job ": h}}, scheduler.ErrDuplicateHandler},
		{mesa.Config{Backend: mesa.Memory(), ProducerOnly: true, Handlers: map[string]scheduler.Handler{"job": h}}, scheduler.ErrProducerOnly},
	} {
		opt := mesa.WithConfig(tc.cfg)
		_, err := wego.New(opt)
		for _, e := range []error{wego.ValidateOptions(opt), err} {
			check(t, e, tc.want)
			var field *wego.ConfigError
			if !errors.As(e, &field) {
				t.Fatalf("missing configuration field: %v", e)
			}
		}
	}
}

func TestRegistrationAndSnapshot(t *testing.T) {
	ctx := t.Context()
	other, err := memory.New()
	check(t, err, nil)
	defer other.Close(ctx)
	handled := make(chan struct{})
	var calls atomic.Int32
	opts := []scheduler.Option{scheduler.WithName("ignored"), scheduler.WithNamespace("ignored"), scheduler.WithStore(other),
		scheduler.WithProducerOnly(true), scheduler.WithErrorHandler(func(scheduler.RuntimeError) {})}
	handlers := map[string]scheduler.Handler{"expire": scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
		if calls.Add(1) == 1 {
			return errors.New("retry")
		}
		close(handled)
		return nil
	})}
	cfg := mesa.Config{Name: "worker", Namespace: "orders", Backend: mesa.Memory(), Options: opts, Handlers: handlers}
	option := mesa.WithConfig(cfg)
	clear(handlers)
	opts[0] = nil
	m, err := wego.New(option, mesa.WithConfig(mesa.Config{Backend: mesa.FromStore(other), ProducerOnly: true}))
	check(t, err, nil)
	s := mesa.MustGet(m, "worker")
	if s.Namespace() != "orders" || s.Name() != "worker" || !slices.Equal(s.Types(), []string{"expire"}) {
		t.Fatal(s.Types())
	}
	if _, ok := mesa.Get(m, "absent"); ok {
		t.Fatal("unexpected service")
	}
	if _, ok := mesa.Get(nil); ok {
		t.Fatal("unexpected nil Mesa lookup")
	}
	producer := mesa.MustGet(m)
	check(t, producer.Handle("bad", scheduler.HandlerFunc(noop)), scheduler.ErrProducerOnly)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := s.Handle(fmt.Sprint(i), scheduler.HandlerFunc(noop)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(s.Types()) != 9 {
		t.Fatal(s.Types())
	}
	run := start(t, m)
	status := m.Readiness(ctx)
	if !status.OK || !status.Checks["component.worker"].OK || !status.Checks["component.scheduler"].OK {
		t.Fatal(status)
	}
	check(t, s.Handle("late", scheduler.HandlerFunc(noop)), scheduler.ErrRuntimeStarted)
	spec := job("order")
	spec.Retry = scheduler.RetryPolicy{Backoff: []time.Duration{0}}
	_, err = s.Schedule(ctx, spec)
	check(t, err, nil)
	await(t, handled)
	_, err = other.Get(ctx, "orders", "order")
	check(t, err, scheduler.ErrNotFound)
	check(t, m.Shutdown(ctx), nil)
	check(t, <-run, nil)
	if m.Readiness(ctx).OK || calls.Load() != 2 {
		t.Fatal("unexpected readiness or retry count")
	}
	_, err = s.Get(ctx, "order")
	check(t, err, scheduler.ErrStoreClosed)
	_, err = producer.Schedule(ctx, job("after"))
	check(t, err, nil)
	defer func() {
		if recover() == nil {
			t.Error("MustGet did not panic")
		}
	}()
	mesa.MustGet(m, "absent")
}

func TestIndependentMemory(t *testing.T) {
	ctx := t.Context()
	options := []memory.Option{memory.WithCapacity(1)}
	backend := mesa.Memory(options...)
	options[0] = nil
	opt := mesa.WithConfig(mesa.Config{Backend: backend, ProducerOnly: true})
	for range 2 {
		m, err := wego.New(opt, mesa.WithConfig(mesa.Config{Backend: backend, Name: "two", ProducerOnly: true}))
		check(t, err, nil)
		a, b := mesa.MustGet(m), mesa.MustGet(m, "two")
		for _, s := range []*scheduler.Service{a, b} {
			_, err = s.Schedule(ctx, job("one"))
			check(t, err, nil)
			_, err = s.Schedule(ctx, job("two"))
			check(t, err, scheduler.ErrStoreFull)
		}
		check(t, m.Shutdown(ctx), nil)
		for _, s := range []*scheduler.Service{a, b} {
			_, err = s.Get(ctx, "one")
			check(t, err, scheduler.ErrStoreClosed)
		}
	}
}

func TestRollback(t *testing.T) {
	owned, err := memory.New()
	check(t, err, nil)
	backend := mesa.FromStore(owned)
	opens := 0
	backend.Open = func(m *wego.Mesa) (scheduler.Store, error) {
		opens++
		return owned, m.OnCleanup(func() error { return owned.Close(context.Background()) })
	}
	opt := mesa.WithConfig(mesa.Config{Backend: backend, ProducerOnly: true})
	check(t, wego.ValidateOptions(opt), nil)
	if opens != 0 {
		t.Fatal("preflight opened a backend")
	}
	_, err = wego.New(opt, mesa.WithConfig(mesa.Config{Backend: mesa.Memory()}))
	check(t, err, wego.ErrComponentExists)
	check(t, owned.Ping(t.Context()), scheduler.ErrStoreClosed)
	m, err := wego.New(mesa.WithConfig(mesa.Config{Backend: mesa.Memory(), ProducerOnly: true}),
		mesa.WithConfig(mesa.Config{Name: "empty", Backend: mesa.Memory()}))
	check(t, err, nil)
	s := mesa.MustGet(m)
	check(t, m.Run(t.Context()), scheduler.ErrHandlerRequired)
	check(t, s.CheckReady(t.Context()), scheduler.ErrRuntimeStopped)
	_, err = s.Schedule(t.Context(), job("closed"))
	check(t, err, scheduler.ErrStoreClosed)
}

func TestReadinessFailure(t *testing.T) {
	store, err := memory.New()
	check(t, err, nil)
	m, err := wego.New(mesa.WithConfig(mesa.Config{Backend: mesa.FromStore(store), Options: []scheduler.Option{
		scheduler.WithPollInterval(5 * time.Millisecond), scheduler.WithErrorHandler(func(scheduler.RuntimeError) {})}}))
	check(t, err, nil)
	s := mesa.MustGet(m)
	s.MustHandle("expire", scheduler.HandlerFunc(noop))
	run := start(t, m)
	check(t, store.Close(t.Context()), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	check(t, s.Wait(ctx), scheduler.ErrStoreClosed)
	status := m.Readiness(ctx)
	if status.OK || status.Checks["component.scheduler"].Error != scheduler.ErrRuntimeFailed.Error() || !m.Liveness().OK {
		t.Fatal(status)
	}
	check(t, m.Shutdown(ctx), scheduler.ErrStoreClosed)
	check(t, <-run, scheduler.ErrStoreClosed)
}

func TestForcedStop(t *testing.T) {
	m, err := wego.New(mesa.WithConfig(mesa.Config{Backend: mesa.Memory()}))
	check(t, err, nil)
	s := mesa.MustGet(m)
	entered, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	s.MustHandle("expire", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error {
		close(entered)
		<-ctx.Done()
		close(canceled)
		<-release
		return ctx.Err()
	}))
	run := start(t, m)
	_, err = s.Schedule(t.Context(), job("work"))
	check(t, err, nil)
	await(t, entered)
	stop, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	check(t, m.Shutdown(stop), context.DeadlineExceeded)
	await(t, canceled)
	if m.State() != wego.StateStopping {
		t.Fatal(m.State())
	}
	_, err = s.Get(t.Context(), "work")
	check(t, err, nil)
	unblock()
	check(t, <-run, context.DeadlineExceeded)
	_, err = s.Get(t.Context(), "work")
	check(t, err, scheduler.ErrStoreClosed)
}
