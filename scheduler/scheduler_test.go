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

	"github.com/Jinchenyuan/wego/scheduler"
)

// Unexpected calls (including calls during construction) fail the test.
type stub struct {
	scheduler.Store
	create func(scheduler.Task) (*scheduler.Task, error)
	get    func(string, string) (*scheduler.Task, error)
	list   func(string, scheduler.ListOptions) (*scheduler.ListResult, error)
}

func (s *stub) Create(_ context.Context, task scheduler.Task) (*scheduler.Task, error) {
	return s.create(task)
}
func (s *stub) Get(_ context.Context, ns, key string) (*scheduler.Task, error) {
	return s.get(ns, key)
}
func (s *stub) List(_ context.Context, ns string, opts scheduler.ListOptions) (*scheduler.ListResult, error) {
	return s.list(ns, opts)
}

func check(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func service(t *testing.T, store scheduler.Store, opts ...scheduler.Option) *scheduler.Service {
	t.Helper()
	s, err := scheduler.New(append([]scheduler.Option{scheduler.WithStore(store)}, opts...)...)
	check(t, err, nil)
	return s
}

func TestOptions(t *testing.T) {
	var missing *stub
	for _, opts := range [][]scheduler.Option{nil, {scheduler.WithStore(nil)}, {scheduler.WithStore(missing)}} {
		_, err := scheduler.New(opts...)
		check(t, err, scheduler.ErrStoreRequired)
	}
	for _, opt := range []scheduler.Option{nil, scheduler.WithName(" "), scheduler.WithNamespace(" ")} {
		_, err := scheduler.New(scheduler.WithStore(&stub{}), opt)
		check(t, err, scheduler.ErrInvalidOption)
	}
	s := service(t, &stub{})
	if s.Name() != "scheduler" || s.Namespace() != "default" {
		t.Fatal(s.Name(), s.Namespace())
	}
	s = service(t, &stub{}, scheduler.WithName(" old "), scheduler.WithName(" Producer "), scheduler.WithNamespace(" Orders "))
	if s.Name() != "Producer" || s.Namespace() != "Orders" {
		t.Fatal(s.Name(), s.Namespace())
	}
}

func TestScheduleAndSnapshots(t *testing.T) {
	ctx := t.Context()
	var record scheduler.Task
	backend := &stub{
		create: func(task scheduler.Task) (*scheduler.Task, error) { record = task; return &record, nil },
		get: func(ns, key string) (*scheduler.Task, error) {
			if ns != "orders" || key != "Pay-1" {
				t.Fatal(ns, key)
			}
			return &record, nil
		},
		list: func(ns string, opts scheduler.ListOptions) (*scheduler.ListResult, error) {
			if ns != "orders" || opts.Limit != 50 {
				t.Fatal(ns, opts)
			}
			return &scheduler.ListResult{Items: []scheduler.Task{record}}, nil
		},
	}
	s := service(t, backend, scheduler.WithNamespace("orders"))
	spec := scheduler.TaskSpec{
		Key: " Pay-1 ", Type: " Pay ", RunAt: time.Now().Add(-time.Hour),
		Payload: []byte{0xff, 0}, Headers: map[string]string{"a": "b"},
		Retry: scheduler.RetryPolicy{Backoff: []time.Duration{time.Second}},
	}
	got, err := s.Schedule(ctx, spec)
	check(t, err, nil)
	if got.ID == "" || got.Key != "Pay-1" || got.Type != "Pay" || got.Namespace != "orders" ||
		got.Status != scheduler.StatusPending || got.Attempt != 0 || !got.RunAt.Equal(spec.RunAt) || got.Retry.MaxAttempts != 2 {
		t.Fatal(got)
	}
	spec.Payload[0], spec.Headers["a"], spec.Retry.Backoff[0] = 1, "c", 0
	snapshot, err := s.Get(ctx, " Pay-1 ")
	check(t, err, nil)
	page, err := s.List(ctx, scheduler.ListOptions{})
	check(t, err, nil)
	for _, task := range []*scheduler.Task{got, snapshot, &page.Items[0], &record} {
		if task.Payload[0] != 0xff || task.Headers["a"] != "b" || task.Retry.Backoff[0] != time.Second {
			t.Fatal("aliased task", task)
		}
		task.Payload[0], task.Headers["a"], task.Retry.Backoff[0] = 2, "d", 0
	}
}

func TestRetryPolicy(t *testing.T) {
	store := &stub{create: func(task scheduler.Task) (*scheduler.Task, error) { return &task, nil }}
	spec := scheduler.TaskSpec{Key: "k", Type: "t", RunAt: time.Now()}
	s := service(t, store)
	task, err := s.Schedule(t.Context(), spec)
	check(t, err, nil)
	if task.Retry.MaxAttempts != 3 || !slices.Equal(task.Retry.Backoff, []time.Duration{time.Minute, 5 * time.Minute}) {
		t.Fatal(task.Retry)
	}
	task.Retry.Backoff[0] = 0
	again, err := s.Schedule(t.Context(), spec)
	check(t, err, nil)
	if again.Retry.Backoff[0] != time.Minute || again.ID == task.ID {
		t.Fatal(again)
	}
	delays := []time.Duration{time.Second, 2 * time.Second}
	opt := scheduler.WithRetryPolicy(scheduler.RetryPolicy{Backoff: delays})
	delays[0] = 99
	s = service(t, store, opt)
	for _, tc := range []struct {
		policy   scheduler.RetryPolicy
		attempts int
		delays   []time.Duration
	}{
		{scheduler.RetryPolicy{}, 3, []time.Duration{time.Second, 2 * time.Second}},
		{scheduler.RetryPolicy{MaxAttempts: 1}, 1, nil},
		{scheduler.RetryPolicy{MaxAttempts: 2}, 2, []time.Duration{time.Second}},
		{scheduler.RetryPolicy{MaxAttempts: 5, Backoff: []time.Duration{0}}, 5, []time.Duration{0}},
	} {
		spec.Retry = tc.policy
		got, err := s.Schedule(t.Context(), spec)
		check(t, err, nil)
		if got.Retry.MaxAttempts != tc.attempts || !slices.Equal(got.Retry.Backoff, tc.delays) {
			t.Fatal(got.Retry)
		}
	}
	for _, p := range []scheduler.RetryPolicy{{MaxAttempts: -1}, {Backoff: []time.Duration{-1}}, {MaxAttempts: 1, Backoff: []time.Duration{time.Second}}} {
		_, err := scheduler.New(scheduler.WithStore(store), scheduler.WithRetryPolicy(p))
		check(t, err, scheduler.ErrInvalidRetryPolicy)
		spec.Retry = p
		_, err = s.Schedule(t.Context(), spec)
		check(t, err, scheduler.ErrInvalidRetryPolicy)
	}
}

func TestValidationAndCancellation(t *testing.T) {
	ctx := t.Context()
	s := service(t, &stub{})
	now := time.Now()
	for _, spec := range []scheduler.TaskSpec{{Key: " ", Type: "a", RunAt: now}, {Key: "k", Type: " ", RunAt: now}, {Key: "k", Type: "t"}} {
		_, err := s.Schedule(ctx, spec)
		check(t, err, scheduler.ErrInvalidTask)
	}
	_, err := s.Get(ctx, " ")
	check(t, err, scheduler.ErrInvalidTask)
	check(t, s.Cancel(ctx, ""), scheduler.ErrInvalidTask)
	check(t, s.Reschedule(ctx, "k", time.Time{}), scheduler.ErrInvalidTask)
	check(t, s.Reschedule(ctx, " ", now), scheduler.ErrInvalidTask)
	for _, opts := range []scheduler.ListOptions{{Limit: -1}, {Statuses: []scheduler.Status{"bogus"}}, {RunFrom: now, RunTo: now.Add(-time.Second)}} {
		_, err = s.List(ctx, opts)
		check(t, err, scheduler.ErrInvalidList)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.Schedule(canceled, scheduler.TaskSpec{Key: "k", Type: "t", RunAt: now})
	check(t, err, context.Canceled)
	_, err = s.Get(canceled, "k")
	check(t, err, context.Canceled)
	_, err = s.List(canceled, scheduler.ListOptions{})
	check(t, err, context.Canceled)
	check(t, s.Cancel(canceled, "k"), context.Canceled)
	check(t, s.Reschedule(canceled, "k", now), context.Canceled)
}

func TestListFilters(t *testing.T) {
	now := time.Now()
	opts := scheduler.ListOptions{Type: " Pay ", Statuses: []scheduler.Status{scheduler.StatusPending, scheduler.StatusFailed}, RunFrom: now, RunTo: now, Limit: 500, Cursor: "page2"}
	s := service(t, &stub{list: func(ns string, got scheduler.ListOptions) (*scheduler.ListResult, error) {
		if ns != "default" || got.Type != "Pay" || got.Limit != 200 || got.Cursor != "page2" ||
			!slices.Equal(got.Statuses, opts.Statuses) || !got.RunFrom.Equal(now) || !got.RunTo.Equal(now) {
			t.Fatal(ns, got)
		}
		got.Statuses[0] = scheduler.StatusCanceled
		return &scheduler.ListResult{NextCursor: "page3"}, nil
	}})
	page, err := s.List(t.Context(), opts)
	check(t, err, nil)
	if page.NextCursor != "page3" || opts.Statuses[0] != scheduler.StatusPending {
		t.Fatal(page, opts)
	}
}

func TestStoreFailures(t *testing.T) {
	ctx := t.Context()
	spec := scheduler.TaskSpec{Key: "k", Type: "t", RunAt: time.Now()}
	cause := errors.New("unavailable")
	resultErr := fmt.Errorf("store: %w", cause)
	var wrong *scheduler.Task
	store := &stub{
		create: func(task scheduler.Task) (*scheduler.Task, error) { return wrong, resultErr },
		get:    func(string, string) (*scheduler.Task, error) { return wrong, resultErr },
		list: func(string, scheduler.ListOptions) (*scheduler.ListResult, error) {
			if wrong == nil {
				return nil, resultErr
			}
			return &scheduler.ListResult{Items: []scheduler.Task{*wrong}}, nil
		},
	}
	s := service(t, store)
	verify := func(want error) {
		_, err := s.Schedule(ctx, spec)
		check(t, err, want)
		_, err = s.Get(ctx, "k")
		check(t, err, want)
		_, err = s.List(ctx, scheduler.ListOptions{})
		check(t, err, want)
	}
	verify(cause)
	resultErr = nil
	verify(scheduler.ErrInvalidStoreResult)
	wrong = &scheduler.Task{ID: "wrong", Namespace: "other", Key: "k", Type: "t", Status: scheduler.StatusPending, RunAt: spec.RunAt}
	verify(scheduler.ErrInvalidStoreResult)
}

func TestHandlerRegistration(t *testing.T) {
	s := service(t, &stub{})
	var fn scheduler.HandlerFunc
	check(t, s.Handle("type", fn), scheduler.ErrHandlerRequired)
	check(t, s.Handle("type", nil), scheduler.ErrHandlerRequired)
	fn = func(context.Context, *scheduler.Task) error { return scheduler.ErrStateConflict }
	check(t, fn.Handle(t.Context(), &scheduler.Task{}), scheduler.ErrStateConflict)
	check(t, s.Handle(" ", fn), scheduler.ErrInvalidTask)
	s.MustHandle(" Job ", fn)
	var wg sync.WaitGroup
	var registered atomic.Int32
	for range 32 {
		wg.Go(func() {
			err := s.Handle("job", fn)
			if err == nil {
				registered.Add(1)
			} else if !errors.Is(err, scheduler.ErrDuplicateHandler) {
				t.Error(err)
			}
			types := s.Types()
			types[0] = "mutated"
		})
	}
	wg.Wait()
	if registered.Load() != 1 || !slices.Equal(s.Types(), []string{"Job", "job"}) {
		t.Fatal(registered.Load(), s.Types())
	}
	defer func() {
		if err, ok := recover().(error); !ok || !errors.Is(err, scheduler.ErrDuplicateHandler) {
			t.Errorf("unexpected panic: %v", err)
		}
	}()
	s.MustHandle("Job", fn)
}
