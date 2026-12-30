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
)

type runtimeStore struct {
	scheduler.Store
	ping  func(context.Context) error
	claim func(context.Context, scheduler.ClaimRequest) ([]scheduler.Claim, error)
}

func (s *runtimeStore) Ping(ctx context.Context) error {
	if s.ping != nil {
		return s.ping(ctx)
	}
	return nil
}

func (s *runtimeStore) ClaimDue(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	if s.claim != nil {
		return s.claim(ctx, r)
	}
	return s.Store.ClaimDue(ctx, r)
}

type runtimeLease struct {
	scheduler.Lease
	extend   func(context.Context, time.Duration) error
	complete func(context.Context) error
}

func (l *runtimeLease) Extend(ctx context.Context, d time.Duration) error { return l.extend(ctx, d) }
func (l *runtimeLease) Complete(ctx context.Context) error                { return l.complete(ctx) }

func noWork(t *testing.T) scheduler.HandlerFunc {
	return func(context.Context, *scheduler.Task) error { t.Error("unexpected execution"); return nil }
}

func TestRuntimeStartup(t *testing.T) {
	ctx := t.Context()
	base := backend(t)
	bad := errors.New("ping error")
	store := &runtimeStore{Store: base, ping: func(context.Context) error { return bad }}
	s := service(t, store)
	s.MustHandle("job", noWork(t))
	check(t, s.Start(ctx), bad)
	check(t, s.CheckReady(ctx), scheduler.ErrRuntimeNotStarted)
	entered := make(chan struct{})
	store.ping = func(ctx context.Context) error { close(entered); <-ctx.Done(); return ctx.Err() }
	done := make(chan error)
	go func() { done <- s.Start(ctx) }()
	<-entered
	check(t, s.Stop(ctx), context.Canceled)
	check(t, <-done, context.Canceled)
	store.ping = nil
	s.MustHandle("another", noWork(t))
	check(t, s.Start(ctx), nil)
	check(t, s.Stop(ctx), nil)
	check(t, base.Close(ctx), nil)
	closed := service(t, base)
	closed.MustHandle("job", noWork(t))
	check(t, closed.Start(ctx), scheduler.ErrStoreClosed)
}

func TestRuntimeClaimErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transient := errors.New("offline")
		var calls int
		var reported int
		store := &runtimeStore{claim: func(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
			calls++
			if r.Namespace != "orders" || r.WorkerID == "" || r.Limit != 1 || len(r.Types) != 1 || r.Types[0] != "job" || r.LeaseDuration != 30*time.Second {
				t.Error(r)
			}
			if calls == 3 {
				return nil, nil
			}
			return nil, transient
		}}
		s := service(t, store, scheduler.WithNamespace("orders"), scheduler.WithErrorHandler(func(e scheduler.RuntimeError) { reported++ }))
		s.MustHandle("job", noWork(t))
		start := time.Now()
		check(t, s.Start(t.Context()), nil)
		check(t, s.Wait(t.Context()), transient)
		// Two retries, one empty poll, then four failures after reset.
		if calls != 7 || reported != 6 || time.Since(start) != 2*time.Second {
			t.Fatal(calls, reported, time.Since(start))
		}
		check(t, s.CheckReady(t.Context()), scheduler.ErrRuntimeFailed)
		var e *scheduler.RuntimeError
		if !errors.As(s.Stop(t.Context()), &e) || e.Operation != "claim" {
			t.Fatal(e)
		}
	})
}

func TestRuntimeInvalidClaims(t *testing.T) {
	for _, which := range []string{"too many", "mixed", "namespace", "type", "status", "policy", "nil lease", "duplicate", "closed"} {
		t.Run(which, func(t *testing.T) {
			base := backend(t)
			count := 0
			store := &runtimeStore{Store: base, claim: func(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
				count++
				batch, err := base.ClaimDue(ctx, r)
				if err != nil || len(batch) != 1 {
					return nil, scheduler.ErrStoreClosed
				}
				c := &batch[0]
				switch which {
				case "too many":
					batch = append(batch, *c, *c)
				case "mixed":
					err = errors.New("partial result")
				case "namespace":
					c.Task.Namespace = "another"
				case "type":
					c.Task.Type = "unknown"
				case "status":
					c.Task.Status = scheduler.StatusPending
				case "policy":
					c.Task.Retry.MaxAttempts = 0
				case "nil lease":
					c.Lease = (*runtimeLease)(nil)
				case "duplicate":
					batch = append(batch, *c)
				case "closed":
					return nil, scheduler.ErrStoreClosed
				}
				return batch, err
			}}
			s := service(t, store, scheduler.WithConcurrency(2), scheduler.WithErrorHandler(quiet))
			s.MustHandle("job", noWork(t))
			enqueue(t, s, "a", time.Now(), scheduler.RetryPolicy{})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			check(t, s.Start(ctx), nil)
			want := scheduler.ErrInvalidStoreResult
			if which == "closed" {
				want = scheduler.ErrStoreClosed
			}
			check(t, s.Wait(ctx), want)
			if count != 1 {
				t.Fatal(count)
			}
		})
	}
}

func TestRuntimeStopDuringClaim(t *testing.T) {
	base := backend(t)
	claimed := make(chan struct{})
	store := &runtimeStore{Store: base, claim: func(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
		cs, err := base.ClaimDue(ctx, r)
		close(claimed)
		<-ctx.Done()
		return cs, err
	}}
	s := service(t, store, scheduler.WithConcurrency(3))
	s.MustHandle("job", noWork(t))
	for i := range 3 {
		enqueue(t, s, fmt.Sprint(i), time.Now(), scheduler.RetryPolicy{})
	}
	check(t, s.Start(t.Context()), nil)
	<-claimed
	check(t, s.Stop(t.Context()), nil)
	for i := range 3 {
		if got := state(t, s, fmt.Sprint(i), scheduler.StatusPending); got.Attempt != 0 {
			t.Fatal(got)
		}
	}
}

func wrapLeases(t *testing.T, wrap func(scheduler.Claim) scheduler.Lease) *runtimeStore {
	base := backend(t)
	return &runtimeStore{Store: base, claim: func(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
		cs, err := base.ClaimDue(ctx, r)
		for i, c := range cs {
			cs[i].Lease = wrap(c)
		}
		return cs, err
	}}
}

func TestRuntimeRenewalFailure(t *testing.T) {
	for _, lost := range []bool{true, false} {
		t.Run(fmt.Sprintf("lost=%v", lost), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var extensions atomic.Int32
				var reports atomic.Int32
				store := wrapLeases(t, func(c scheduler.Claim) scheduler.Lease {
					if c.Task.Key == "healthy" {
						return &runtimeLease{Lease: c.Lease, extend: func(ctx context.Context, d time.Duration) error {
							extensions.Add(1)
							return c.Lease.Extend(ctx, d)
						}, complete: c.Lease.Complete}
					}
					return &runtimeLease{Lease: c.Lease, extend: func(ctx context.Context, d time.Duration) error {
						if lost {
							return scheduler.ErrLeaseLost
						}
						<-ctx.Done()
						return ctx.Err()
					}, complete: func(context.Context) error { t.Error("stale settlement"); return nil }}
				})
				s := service(t, store, scheduler.WithConcurrency(2), scheduler.WithLeaseDuration(3*time.Second), scheduler.WithErrorHandler(func(e scheduler.RuntimeError) {
					if e.Operation != "extend" {
						t.Error(e)
					}
					reports.Add(1)
				}))
				for _, key := range []string{"broken", "healthy"} {
					enqueue(t, s, key, time.Now(), scheduler.RetryPolicy{})
				}
				s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
					if task.Key == "healthy" {
						time.Sleep(2500 * time.Millisecond)
					} else {
						<-ctx.Done()
					}
					return nil
				}))
				check(t, s.Start(t.Context()), nil)
				synctest.Wait()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if lost {
					check(t, s.CheckReady(t.Context()), nil)
				} else {
					check(t, s.CheckReady(t.Context()), scheduler.ErrRuntimeFailed)
				}
				if reports.Load() != 1 || extensions.Load() != 2 {
					t.Fatal(reports.Load(), extensions.Load())
				}
				if lost {
					check(t, s.Stop(t.Context()), nil)
				} else {
					check(t, s.Wait(t.Context()), context.DeadlineExceeded)
				}
				state(t, s, "healthy", scheduler.StatusSucceeded)
				state(t, s, "broken", scheduler.StatusRunning)
			})
		})
	}
}

func TestRuntimeSettlement(t *testing.T) {
	for _, lost := range []bool{true, false} {
		t.Run(fmt.Sprintf("lost=%v", lost), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ambiguous := errors.New("response lost")
				var completing atomic.Bool
				var calls atomic.Int32
				var extending atomic.Bool
				store := wrapLeases(t, func(c scheduler.Claim) scheduler.Lease {
					return &runtimeLease{
						extend: func(ctx context.Context, d time.Duration) error {
							extending.Store(true)
							defer extending.Store(false)
							time.Sleep(500 * time.Millisecond)
							return c.Lease.Extend(ctx, d)
						},
						complete: func(ctx context.Context) error {
							if extending.Load() {
								t.Error("settlement overlapped Extend")
							}
							completing.Store(true)
							calls.Add(1)
							if lost {
								return scheduler.ErrLeaseLost
							}
							if err := c.Lease.Complete(ctx); err != nil {
								t.Error(err)
							}
							return ambiguous
						},
					}
				})
				s := service(t, store, scheduler.WithLeaseDuration(3*time.Second), scheduler.WithErrorHandler(quiet))
				enqueue(t, s, "a", time.Now(), scheduler.RetryPolicy{})
				s.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { time.Sleep(1200 * time.Millisecond); return nil }))
				check(t, s.Start(t.Context()), nil)
				synctest.Wait()
				time.Sleep(1300 * time.Millisecond)
				synctest.Wait()
				if completing.Load() {
					t.Fatal("settlement started early")
				}
				time.Sleep(300 * time.Millisecond)
				synctest.Wait()
				if lost {
					check(t, s.CheckReady(t.Context()), nil)
					check(t, s.Stop(t.Context()), nil)
				} else {
					check(t, s.Wait(t.Context()), ambiguous)
					state(t, s, "a", scheduler.StatusSucceeded)
				}
				if calls.Load() != 1 {
					t.Fatal(calls.Load())
				}
			})
		})
	}
}

func TestRuntimeFirstRenewalBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Handler completion and the first timer callback become runnable
		// together. Either can win, but settlement must be the last write.
		store := wrapLeases(t, func(c scheduler.Claim) scheduler.Lease {
			var settled atomic.Bool
			return &runtimeLease{Lease: c.Lease,
				extend: func(ctx context.Context, d time.Duration) error {
					if settled.Load() {
						t.Error("renewal after settlement")
					}
					return c.Lease.Extend(ctx, d)
				},
				complete: func(ctx context.Context) error {
					settled.Store(true)
					return c.Lease.Complete(ctx)
				},
			}
		})
		const n = 32
		s := service(t, store, scheduler.WithConcurrency(n), scheduler.WithLeaseDuration(3*time.Second))
		s.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error {
			time.Sleep(time.Second)
			return nil
		}))
		for i := range n {
			enqueue(t, s, fmt.Sprint(i), time.Now(), scheduler.RetryPolicy{})
		}
		check(t, s.Start(t.Context()), nil)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		check(t, s.Stop(t.Context()), nil)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		for i := range n {
			state(t, s, fmt.Sprint(i), scheduler.StatusSucceeded)
		}
	})
}

func TestRuntimeSlowClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		base := backend(t)
		first := true
		store := &runtimeStore{Store: base, claim: func(ctx context.Context, req scheduler.ClaimRequest) ([]scheduler.Claim, error) {
			cs, err := base.ClaimDue(ctx, req)
			if first {
				first = false
				time.Sleep(req.LeaseDuration)
			}
			return cs, err
		}}
		var lost int
		s := service(t, store, scheduler.WithErrorHandler(func(e scheduler.RuntimeError) {
			if !errors.Is(e, scheduler.ErrLeaseLost) || e.Operation != "extend" {
				t.Error(e)
			}
			lost++
		}))
		enqueue(t, s, "slow", time.Now(), scheduler.RetryPolicy{MaxAttempts: 1})
		s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
			if task.Attempt != 2 {
				t.Errorf("ran stale attempt %d", task.Attempt)
			}
			return nil
		}))
		check(t, s.Start(t.Context()), nil)
		synctest.Wait()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		check(t, s.Stop(t.Context()), nil)
		if lost != 1 {
			t.Fatal(lost)
		}
		state(t, s, "slow", scheduler.StatusSucceeded)
	})
}
