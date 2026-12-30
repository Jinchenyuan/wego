package scheduler_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

type observer func(scheduler.Event)

func (f observer) Observe(e scheduler.Event) { f(e) }

func TestObservationValidation(t *testing.T) {
	var nilObserver observer
	ok := observer(func(scheduler.Event) {})
	for _, opt := range []scheduler.Option{
		scheduler.WithStoreStats(-1), scheduler.WithStoreStats(time.Second),
		scheduler.WithObserver(nilObserver), scheduler.WithAdditionalObserver(nil),
		scheduler.WithScheduleMiddleware(nil), scheduler.WithExecuteMiddleware(nil),
	} {
		_, err := scheduler.New(scheduler.WithStore(backend(t)), opt)
		check(t, err, scheduler.ErrInvalidOption)
	}
	_, err := scheduler.New(scheduler.WithStore(&stub{}), scheduler.WithAdditionalObserver(ok), scheduler.WithStoreStats(time.Second))
	check(t, err, scheduler.ErrStatsUnsupported)
}

func TestObserveStartupFailure(t *testing.T) {
	failed := errors.New("offline")
	store := &runtimeStore{Store: backend(t), ping: func(context.Context) error { return failed }}
	var event scheduler.Event
	s := service(t, store, scheduler.WithProducerOnly(true), scheduler.WithObserver(observer(func(e scheduler.Event) { event = e })))
	check(t, s.Start(t.Context()), failed)
	if event.Kind != scheduler.EventRuntimeError || event.Operation != "ping" || !errors.Is(event.Err, failed) {
		t.Fatal(event)
	}
}

func TestScheduleChain(t *testing.T) {
	var order []int
	var reported error
	failure := errors.New("rejected")
	chain := make([]scheduler.Middleware, 4)
	for i := range chain {
		chain[i] = func(ctx context.Context, info scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
			order = append(order, i+1)
			if info.Operation != "schedule" || info.TaskID == "" || info.TaskType != "job" {
				t.Fatal(info)
			}
			var err error
			if i == 2 {
				err = failure
			}
			return ctx, func(r scheduler.Result) {
				order = append(order, -i-1)
				check(t, r.Err, failure)
				if i == 1 {
					panic("finish")
				}
			}, err
		}
	}
	opt := scheduler.WithScheduleMiddleware(chain...)
	clear(chain)
	s := service(t, backend(t), opt, scheduler.WithErrorHandler(func(e scheduler.RuntimeError) { reported = e }))
	_, err := s.Schedule(t.Context(), scheduler.TaskSpec{Key: "x", Type: "job", RunAt: time.Now()})
	check(t, err, failure)
	check(t, reported, scheduler.ErrMiddlewarePanic)
	if !slices.Equal(order, []int{1, 2, 3, -3, -2, -1}) {
		t.Fatal(order)
	}
	_, err = s.Get(t.Context(), "x")
	check(t, err, scheduler.ErrNotFound)
}

func TestExecutionChain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		var mu sync.Mutex
		counts := map[scheduler.EventKind]int{}
		seen := observer(func(e scheduler.Event) {
			mu.Lock()
			defer mu.Unlock()
			if e.Service != "scheduler" || e.Namespace != "default" {
				t.Error(e)
			}
			counts[e.Kind]++
		})
		var results []scheduler.Result
		hook := func(ctx context.Context, info scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
			if info.Operation == "schedule" {
				info.Headers["test"] = "injected"
				return ctx, nil, nil
			}
			if info.Headers["test"] != "injected" || info.Attempt != info.FailureCount+1 {
				t.Error(info)
			}
			info.Headers["test"] = "private"
			finish := func(r scheduler.Result) { results = append(results, r) }
			switch info.Attempt {
			case 1:
				return ctx, finish, errors.New("reject")
			case 2:
				return nil, finish, nil
			}
			return context.WithValue(ctx, key{}, true), finish, nil
		}
		s := service(t, backend(t), scheduler.WithScheduleMiddleware(hook),
			scheduler.WithExecuteMiddleware(hook, func(ctx context.Context, i scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
				if i.Attempt == 3 {
					panic("enter")
				}
				return ctx, nil, nil
			}), scheduler.WithLeaseDuration(3*time.Second),
			scheduler.WithObserver(observer(func(scheduler.Event) { panic("observer") })),
			scheduler.WithAdditionalObserver(seen), scheduler.WithErrorHandler(quiet))
		s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
			if task.Attempt != 4 || ctx.Value(key{}) != true || task.Headers["test"] != "injected" {
				t.Error(task)
			}
			time.Sleep(1500 * time.Millisecond)
			return nil
		}))
		original := map[string]string{"test": "original"}
		_, err := s.Schedule(t.Context(), scheduler.TaskSpec{Key: "a", Type: "job", RunAt: time.Now(), Headers: original, Retry: scheduler.RetryPolicy{MaxAttempts: 4, Backoff: []time.Duration{0}}})
		check(t, err, nil)
		if original["test"] != "original" {
			t.Fatal(original)
		}
		check(t, s.Start(t.Context()), nil)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		check(t, s.Stop(t.Context()), nil)
		state(t, s, "a", scheduler.StatusSucceeded)
		if len(results) != 4 || results[0].Settlement != "retry" || results[3].Settlement != "complete" || results[3].HandlerDuration != 1500*time.Millisecond {
			t.Fatal(results)
		}
		check(t, results[1].HandlerErr, scheduler.ErrInvalidOption)
		check(t, results[2].Err, scheduler.ErrMiddlewarePanic)
		for kind, n := range map[scheduler.EventKind]int{
			scheduler.EventSchedule: 1, scheduler.EventExecutionStart: 4, scheduler.EventExecutionEnd: 4,
			scheduler.EventSettlement: 4, scheduler.EventLeaseExtension: 1, scheduler.EventRuntimeError: 3,
		} {
			if counts[kind] != n {
				t.Fatalf("%v: %v", kind, counts)
			}
		}
		if counts[scheduler.EventClaim] < 4 {
			t.Fatal(counts)
		}
	})
}

func TestFinishAfterLostLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := wrapLeases(t, func(c scheduler.Claim) scheduler.Lease {
			return &runtimeLease{Lease: c.Lease, extend: func(context.Context, time.Duration) error { return scheduler.ErrLeaseLost }}
		})
		var result scheduler.Result
		s := service(t, store, scheduler.WithErrorHandler(quiet), scheduler.WithLeaseDuration(3*time.Second),
			scheduler.WithExecuteMiddleware(func(ctx context.Context, _ scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
				return ctx, func(r scheduler.Result) { result = r }, nil
			}))
		s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error { <-ctx.Done(); return ctx.Err() }))
		enqueue(t, s, "a", time.Now(), scheduler.RetryPolicy{})
		check(t, s.Start(t.Context()), nil)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		check(t, s.Stop(t.Context()), nil)
		check(t, result.Err, scheduler.ErrLeaseLost)
		if result.Settlement != "" {
			t.Fatal(result)
		}
	})
}

type statsStore struct {
	scheduler.Store
	read func(context.Context, string) (scheduler.StoreStats, error)
}

func (s statsStore) StoreStats(ctx context.Context, namespace string) (scheduler.StoreStats, error) {
	return s.read(ctx, namespace)
}

func TestStatsLifecycle(t *testing.T) {
	for _, producer := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			n := 0
			store := statsStore{backend(t), func(ctx context.Context, ns string) (scheduler.StoreStats, error) {
				if ns != "default" {
					t.Error(ns)
				}
				n++
				switch n {
				case 1:
					panic("broken")
				case 2:
					return scheduler.StoreStats{Pending: 1}, nil
				default:
					<-ctx.Done()
					return scheduler.StoreStats{}, ctx.Err()
				}
			}}
			snapshots := make(chan scheduler.Event, 5)
			s := service(t, store, scheduler.WithProducerOnly(producer), scheduler.WithStoreStats(time.Minute),
				scheduler.WithAdditionalObserver(observer(func(e scheduler.Event) {
					if e.Kind == scheduler.EventStoreStats {
						snapshots <- e
					}
				})))
			if !producer {
				s.MustHandle("job", noWork(t))
			}
			check(t, s.Start(t.Context()), nil)
			synctest.Wait()
			if len(snapshots) != 1 || (<-snapshots).Err == nil {
				t.Fatal(len(snapshots))
			}
			time.Sleep(125 * time.Second)
			synctest.Wait()
			if len(snapshots) != 2 || (<-snapshots).Stats.Pending != 1 {
				t.Fatal(len(snapshots))
			}
			check(t, (<-snapshots).Err, context.DeadlineExceeded)
			check(t, s.CheckReady(t.Context()), nil)
			time.Sleep(55 * time.Second)
			synctest.Wait()
			check(t, s.Stop(t.Context()), nil)
			time.Sleep(time.Minute)
			if n != 4 || len(snapshots) != 0 {
				t.Fatal(n, snapshots)
			}
		})
	}
}
