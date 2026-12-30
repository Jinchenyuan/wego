package scheduler_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

func backend(t *testing.T) *memory.Store {
	t.Helper()
	store, err := memory.New()
	check(t, err, nil)
	return store
}

func enqueue(t *testing.T, s *scheduler.Service, key string, at time.Time, policy scheduler.RetryPolicy) *scheduler.Task {
	t.Helper()
	task, err := s.Schedule(t.Context(), scheduler.TaskSpec{Type: "job", Key: key, RunAt: at, Retry: policy})
	check(t, err, nil)
	return task
}

func state(t *testing.T, s *scheduler.Service, key string, want scheduler.Status) *scheduler.Task {
	t.Helper()
	got, err := s.Get(t.Context(), key)
	check(t, err, nil)
	if got.Status != want {
		t.Fatalf("%s: got %+v, want %s", key, got, want)
	}
	return got
}

func quiet(scheduler.RuntimeError) {}

func TestRuntimeLifecycle(t *testing.T) {
	store := backend(t)
	for _, option := range []scheduler.Option{scheduler.WithConcurrency(0), scheduler.WithWorkerID(" "), scheduler.WithPollInterval(0), scheduler.WithLeaseDuration(-1), scheduler.WithHandlerTimeout(-1)} {
		_, err := scheduler.New(scheduler.WithStore(store), option)
		check(t, err, scheduler.ErrInvalidOption)
	}
	s := service(t, store)
	ctx := t.Context()
	check(t, s.Start(ctx), scheduler.ErrHandlerRequired)
	check(t, s.CheckReady(ctx), scheduler.ErrRuntimeNotStarted)
	check(t, s.Wait(ctx), scheduler.ErrRuntimeNotStarted)
	check(t, s.Stop(ctx), nil)
	h := scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil })
	s.MustHandle("job", h)
	expired, cancel := context.WithCancel(ctx)
	cancel()
	check(t, s.Start(expired), context.Canceled)
	parent, stop := context.WithCancel(ctx)
	defer stop()
	check(t, s.Start(parent), nil)
	check(t, s.Handle("another", h), scheduler.ErrRuntimeStarted)
	check(t, s.Start(ctx), scheduler.ErrRuntimeStarted)
	check(t, s.Wait(expired), context.Canceled)
	check(t, s.CheckReady(expired), context.Canceled)
	check(t, s.CheckReady(ctx), nil)
	stop()
	check(t, s.Wait(ctx), nil)
	check(t, s.CheckReady(ctx), scheduler.ErrRuntimeStopped)
	check(t, s.Start(ctx), scheduler.ErrRuntimeStarted)
	check(t, s.Stop(ctx), nil)
	check(t, s.Stop(ctx), nil)
	enqueue(t, s, "still writable", time.Now(), scheduler.RetryPolicy{})
	check(t, store.Ping(ctx), nil)
}

func TestRuntimePolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := backend(t)
		s := service(t, store, scheduler.WithPollInterval(time.Minute))
		other := service(t, store)
		s.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
		enqueue(t, s, "initial", time.Now(), scheduler.RetryPolicy{})
		check(t, s.Start(t.Context()), nil)
		defer s.Stop(t.Context())
		synctest.Wait()
		state(t, s, "initial", scheduler.StatusSucceeded)
		enqueue(t, s, "local", time.Now(), scheduler.RetryPolicy{})
		synctest.Wait()
		state(t, s, "local", scheduler.StatusSucceeded)
		enqueue(t, s, "later", time.Now().Add(time.Hour), scheduler.RetryPolicy{})
		synctest.Wait()
		state(t, s, "later", scheduler.StatusPending)
		check(t, s.Reschedule(t.Context(), "later", time.Now()), nil)
		synctest.Wait()
		state(t, s, "later", scheduler.StatusSucceeded)
		enqueue(t, other, "remote", time.Now().Add(time.Second), scheduler.RetryPolicy{})
		time.Sleep(30 * time.Second)
		synctest.Wait()
		state(t, s, "remote", scheduler.StatusPending)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		state(t, s, "remote", scheduler.StatusSucceeded)
	})
}

func TestRuntimeBoundedWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := backend(t)
		producer := service(t, store)
		for i := range 10 {
			enqueue(t, producer, fmt.Sprint(i), time.Now(), scheduler.RetryPolicy{})
		}
		gate := make(chan struct{})
		var calls atomic.Int32
		handler := scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
			if task.Attempt != 1 {
				t.Errorf("duplicate: %+v", task)
			}
			calls.Add(1)
			<-gate
			return nil
		})
		a := service(t, store, scheduler.WithConcurrency(3), scheduler.WithLeaseDuration(3*time.Second))
		b := service(t, store, scheduler.WithLeaseDuration(3*time.Second))
		a.MustHandle("job", handler)
		b.MustHandle("job", handler)
		check(t, a.Start(t.Context()), nil)
		check(t, b.Start(t.Context()), nil)
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		running, err := producer.List(t.Context(), scheduler.ListOptions{Statuses: []scheduler.Status{scheduler.StatusRunning}})
		check(t, err, nil)
		if len(running.Items) != 4 || calls.Load() != 4 {
			t.Errorf("claimed %d, started %d", len(running.Items), calls.Load())
		}
		gate <- struct{}{}
		synctest.Wait()
		if calls.Load() != 5 {
			t.Errorf("after returning one slot: %d", calls.Load())
		}
		close(gate)
		synctest.Wait()
		check(t, a.Stop(t.Context()), nil)
		check(t, b.Stop(t.Context()), nil)
		if calls.Load() != 10 {
			t.Fatal(calls.Load())
		}
		for i := range 10 {
			state(t, producer, fmt.Sprint(i), scheduler.StatusSucceeded)
		}
	})
}

func TestRuntimeRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := backend(t)
		var reports []scheduler.RuntimeError
		s := service(t, store, scheduler.WithWorkerID(" w "), scheduler.WithErrorHandler(func(e scheduler.RuntimeError) { reports = append(reports, e) }))
		job := enqueue(t, s, "retry", time.Now(), scheduler.RetryPolicy{MaxAttempts: 4, Backoff: []time.Duration{0, 2 * time.Second}})
		// A crashed worker has claimed this task but confirmed no failure.
		_, err := store.ClaimDue(t.Context(), scheduler.ClaimRequest{Namespace: s.Namespace(), WorkerID: "w", Types: []string{"job"}, LeaseDuration: time.Second, Limit: 1})
		check(t, err, nil)
		time.Sleep(time.Second)
		s.MustHandle("job", scheduler.HandlerFunc(func(_ context.Context, task *scheduler.Task) error {
			task.ID = "changed"
			task.Retry.MaxAttempts = 1
			task.Retry.Backoff[1] = time.Hour
			task.FailureCount = 100
			if task.Attempt == 2 {
				panic("boom")
			}
			return errors.New("busy")
		}))
		check(t, s.Start(t.Context()), nil)
		defer s.Stop(t.Context())
		synctest.Wait()
		got := state(t, s, "retry", scheduler.StatusPending)
		if got.Attempt != 3 || got.FailureCount != 2 || !got.RunAt.Equal(time.Now().Add(2*time.Second)) {
			t.Fatal(got)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		got = state(t, s, "retry", scheduler.StatusPending)
		if got.FailureCount != 3 || !got.RunAt.Equal(time.Now().Add(2*time.Second)) {
			t.Fatal(got)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		got = state(t, s, "retry", scheduler.StatusFailed)
		if got.Attempt != 5 || got.FailureCount != 4 || got.LastError != "busy" || len(reports) != 4 {
			t.Fatal(got, reports)
		}
		e := reports[0]
		check(t, e, scheduler.ErrHandlerPanic)
		if e.Operation != "handle" || e.TaskID != job.ID || e.WorkerID != "w" || e.Attempt != 2 || e.Type != "job" || e.Namespace != s.Namespace() {
			t.Fatal(e)
		}
		check(t, s.CheckReady(t.Context()), nil)
	})
}

func TestRuntimeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := service(t, backend(t), scheduler.WithHandlerTimeout(time.Second), scheduler.WithLeaseDuration(3*time.Second),
			scheduler.WithErrorHandler(func(e scheduler.RuntimeError) {
				if !errors.Is(e, context.DeadlineExceeded) {
					t.Error(e)
				}
				panic("callback")
			}))
		enqueue(t, s, "timeout", time.Now(), scheduler.RetryPolicy{MaxAttempts: 1})
		s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
			if task.Key == "timeout" {
				<-ctx.Done()
				time.Sleep(5 * time.Second)
			}
			return nil
		}))
		check(t, s.Start(t.Context()), nil)
		synctest.Wait()
		enqueue(t, s, "next", time.Now(), scheduler.RetryPolicy{})
		time.Sleep(4 * time.Second)
		synctest.Wait()
		state(t, s, "timeout", scheduler.StatusRunning)
		state(t, s, "next", scheduler.StatusPending)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		check(t, s.Stop(t.Context()), nil)
		state(t, s, "timeout", scheduler.StatusFailed)
		state(t, s, "next", scheduler.StatusSucceeded)
	})
}

func TestRuntimeStop(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("forced=%v", force), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := backend(t)
				s := service(t, store, scheduler.WithLeaseDuration(3*time.Second))
				enqueue(t, s, "running", time.Now(), scheduler.RetryPolicy{})
				s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error {
					if force {
						<-ctx.Done()
						time.Sleep(2 * time.Second)
					} else {
						time.Sleep(8 * time.Second)
						if ctx.Err() != nil {
							t.Error(ctx.Err())
						}
					}
					return nil
				}))
				check(t, s.Start(t.Context()), nil)
				synctest.Wait()
				enqueue(t, s, "unstarted", time.Now(), scheduler.RetryPolicy{})
				timeout := time.Minute
				if force {
					timeout = time.Second
				}
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				err := s.Stop(ctx)
				if force {
					check(t, err, context.DeadlineExceeded)
					check(t, s.Wait(t.Context()), nil)
					got := state(t, s, "running", scheduler.StatusRunning)
					if got.FailureCount != 0 {
						t.Fatal(got)
					}
					time.Sleep(4 * time.Second)
					cs, err := store.ClaimDue(t.Context(), scheduler.ClaimRequest{Namespace: s.Namespace(), WorkerID: "w", Types: []string{"job"}, LeaseDuration: time.Minute, Limit: 2})
					check(t, err, nil)
					if len(cs) != 2 {
						t.Fatal(cs)
					}
					return
				}
				check(t, err, nil)
				state(t, s, "running", scheduler.StatusSucceeded)
				state(t, s, "unstarted", scheduler.StatusPending)
			})
		})
	}
}
