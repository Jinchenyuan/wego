package schedulerbench

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

func job(key string) scheduler.TaskSpec {
	return scheduler.TaskSpec{Key: key, Type: "job", RunAt: time.Now()}
}

func TestBurst(t *testing.T) {
	if testing.Short() {
		t.Skip("burst")
	}
	for _, name := range backends {
		t.Run(name, func(t *testing.T) {
			const n, workers = 4096, 32
			b := open(t, name, memory.WithCapacity(n))
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			services := []*scheduler.Service{service(t, b.Store, workers/2), service(t, b.Store, workers/2)}
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			var active, entered atomic.Int32
			for _, svc := range services {
				svc.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
					if active.Add(1) > workers || task.Attempt != 1 {
						t.Error("duplicate or excess concurrency", task.Key)
					}
					defer active.Add(-1)
					entered.Add(1)
					select {
					case <-gate:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}))
				start(t, svc)
			}
			defer release()
			var group sync.WaitGroup
			scheduled := make([]string, n)
			for lane := range workers {
				group.Go(func() {
					for i := lane; i < n; i += workers {
						item, err := services[lane%2].Schedule(ctx, job(strconv.Itoa(i)))
						if err != nil {
							t.Error(err)
							return
						}
						scheduled[i] = item.ID
					}
				})
			}
			group.Wait()
			if t.Failed() {
				return
			}
			waitFor(t, 10*time.Second, func() bool { return active.Load() == workers })
			stats, err := b.StoreStats(ctx, namespace)
			check(t, err)
			if stats.Running != workers || stats.Pending != n-workers || stats.Expired != 0 {
				t.Fatal(stats)
			}
			if name == "Memory" {
				if _, err := services[0].Schedule(ctx, job("overflow")); !errors.Is(err, scheduler.ErrStoreFull) {
					t.Fatal(err)
				}
			}
			release()
			waitFor(t, time.Minute, func() bool { return entered.Load() >= n })
			for _, s := range services {
				check(t, s.Stop(ctx))
			}
			drained(t, b)
			ids := make(map[string]string, n)
			for i, id := range scheduled {
				ids[strconv.Itoa(i)] = id
			}
			verifyIDs(t, b, ids, 1, 0, scheduler.StatusSucceeded)
		})
	}
}

func TestConcurrentStop(t *testing.T) {
	b := open(t, "Memory")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const n = 32
	s := service(t, b.Store, n)
	ids := make(map[string]string, n)
	for i := range n {
		item, err := s.Schedule(ctx, job(strconv.Itoa(i)))
		check(t, err)
		ids[item.Key] = item.ID
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	var entered atomic.Int32
	s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error {
		entered.Add(1)
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	start(t, s)
	defer release()
	waitFor(t, 5*time.Second, func() bool { return entered.Load() == n })
	var group sync.WaitGroup
	var callers atomic.Int32
	for range 128 {
		group.Go(func() {
			callers.Add(1)
			if err := s.Stop(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	waitFor(t, 5*time.Second, func() bool { return callers.Load() == 128 && errors.Is(s.CheckReady(ctx), scheduler.ErrRuntimeStopped) })
	release()
	group.Wait()
	drained(t, b)
	verifyIDs(t, b, ids, 1, 0, scheduler.StatusSucceeded)
}

type lostReplyStore struct {
	scheduler.Store
	writes atomic.Int32
}

var lost = errors.New("response lost after commit")

func (s *lostReplyStore) ClaimDue(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	cs, err := s.Store.ClaimDue(ctx, r)
	for i := range cs {
		cs[i].Lease = lostReplyLease{cs[i].Lease, &s.writes}
	}
	return cs, err
}

type lostReplyLease struct {
	scheduler.Lease
	writes *atomic.Int32
}

func (l lostReplyLease) reply(err error) error {
	l.writes.Add(1)
	if err != nil {
		return err
	}
	return lost
}
func (l lostReplyLease) Complete(ctx context.Context) error { return l.reply(l.Lease.Complete(ctx)) }
func (l lostReplyLease) Retry(ctx context.Context, at time.Time, msg string) error {
	return l.reply(l.Lease.Retry(ctx, at, msg))
}
func (l lostReplyLease) Fail(ctx context.Context, msg string) error {
	return l.reply(l.Lease.Fail(ctx, msg))
}

func TestLostReply(t *testing.T) {
	for _, name := range backends {
		for _, test := range []struct {
			action   string
			status   scheduler.Status
			failures int
		}{{"complete", scheduler.StatusSucceeded, 0}, {"retry", scheduler.StatusPending, 1}, {"fail", scheduler.StatusFailed, 1}} {
			t.Run(name+"/"+test.action, func(t *testing.T) {
				b := open(t, name)
				store := &lostReplyStore{Store: b.Store}
				s := service(t, store, 1, scheduler.WithErrorHandler(func(scheduler.RuntimeError) {}))
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				spec := job("lost")
				if test.action == "fail" {
					spec.Retry.MaxAttempts = 1
				}
				item, err := s.Schedule(ctx, spec)
				check(t, err)
				s.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error {
					if test.action == "complete" {
						return nil
					}
					return errors.New("planned failure")
				}))
				check(t, s.Start(ctx))
				var runtimeErr *scheduler.RuntimeError
				if err := s.Wait(ctx); !errors.Is(err, lost) || !errors.As(err, &runtimeErr) || runtimeErr.Operation != test.action {
					t.Fatal(err)
				}
				if store.writes.Load() != 1 || !errors.Is(s.CheckReady(ctx), scheduler.ErrRuntimeFailed) {
					t.Fatal("unexpected retry or readiness")
				}
				verifyIDs(t, b, map[string]string{item.Key: item.ID}, 1, test.failures, test.status)
			})
		}
	}
}

func TestPoolExhaustion(t *testing.T) {
	b := open(t, "Postgres")
	b.db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Hold the single worker after settlement until the test has reserved
	// the connection. This makes the next WaitCount increment unambiguous.
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	s := service(t, b.Store, 1, scheduler.WithExecuteMiddleware(func(ctx context.Context, _ scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
		return ctx, func(scheduler.Result) { <-resume }, nil
	}))
	defer release()
	s.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
	task, err := s.Schedule(ctx, job("blocked"))
	check(t, err)
	hold, err := b.db.Conn(ctx)
	check(t, err)
	defer hold.Close()
	deadline, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if err := s.Start(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if b.pool().WaitCount == 0 || !errors.Is(s.CheckReady(ctx), scheduler.ErrRuntimeNotStarted) {
		t.Fatal("startup did not block on the pool")
	}
	check(t, hold.Close())
	start(t, s)
	waitFor(t, 5*time.Second, func() bool {
		item, err := s.Get(ctx, task.Key)
		check(t, err)
		return item.Status == scheduler.StatusSucceeded
	})
	// Also cancel an in-flight poll waiting for its only connection.
	hold, err = b.db.Conn(ctx)
	check(t, err)
	defer hold.Close()
	before := b.pool().WaitCount
	release()
	waitFor(t, 2*time.Second, func() bool { return b.pool().WaitCount > before })
	check(t, s.Stop(ctx))
	check(t, hold.Close())
	drained(t, b)
}

// A forced shutdown cancels the handler without writing a failure. An
// independent worker may recover the task only after lease expiry.
func TestForcedRecovery(t *testing.T) {
	for _, name := range backends {
		t.Run(name, func(t *testing.T) {
			b := open(t, name)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			first := service(t, b.Store, 1, scheduler.WithLeaseDuration(time.Second))
			entered := make(chan struct{})
			first.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}))
			spec := job("interrupted")
			spec.Retry.MaxAttempts = 1
			item, err := first.Schedule(ctx, spec)
			check(t, err)
			start(t, first)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			expired, stop := context.WithCancel(ctx)
			stop()
			if err := first.Stop(expired); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			check(t, first.Wait(ctx))
			got, err := first.Get(ctx, item.Key)
			check(t, err)
			if got.Status != scheduler.StatusRunning || got.FailureCount != 0 {
				t.Fatal("forced stop settled a task", got)
			}
			next := service(t, b.Store, 1)
			next.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
			start(t, next)
			waitFor(t, 5*time.Second, func() bool {
				stats, err := b.StoreStats(ctx, namespace)
				check(t, err)
				return stats.Running+stats.Pending == 0
			})
			check(t, next.Stop(ctx))
			drained(t, b)
			verifyIDs(t, b, map[string]string{item.Key: item.ID}, 2, 0, scheduler.StatusSucceeded)
		})
	}
}
