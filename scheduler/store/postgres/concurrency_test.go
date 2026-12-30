package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/postgres"
)

func TestConcurrentPools(t *testing.T) {
	d := isolated(t)
	s, _ := d.open(t)
	ctx := t.Context()
	check(t, s.Migrate(ctx), nil)
	const n = 64
	at := time.Now().Add(-time.Minute)
	for i := range n {
		item := task(fmt.Sprint(i))
		item.RunAt = at
		create(t, s, item)
	}
	start := make(chan struct{})
	ids := make(chan string, n*2)
	var wg sync.WaitGroup
	for i := range 8 {
		worker, _ := d.open(t)
		wg.Go(func() {
			<-start
			r := request()
			r.WorkerID = fmt.Sprint(i)
			r.Limit = 8
			cs, err := worker.ClaimDue(ctx, r)
			if err != nil {
				t.Error(err)
				return
			}
			for j, c := range cs {
				if c.Task.Attempt != 1 || (j > 0 && cs[j-1].Task.ID >= c.Task.ID) {
					t.Error("duplicate or out-of-order claim", c.Task.ID)
				}
				ids <- c.Task.ID
			}
		})
	}
	close(start)
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		if seen[id] {
			t.Error("overlapping leases", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Fatalf("claimed %d tasks, want %d", len(seen), n)
	}
}

func TestSkipLockedAndExpiryUnderLock(t *testing.T) {
	d := isolated(t)
	s, db := d.open(t)
	other, observer := d.open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	check(t, s.Migrate(ctx), nil)
	first := task("first")
	first.RunAt = first.RunAt.Add(-time.Hour)
	create(t, s, first)
	create(t, s, task("second"))
	tx, err := db.BeginTx(ctx, nil)
	check(t, err, nil)
	defer tx.Rollback()
	var pid int
	check(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM wego_scheduler_tasks WHERE task_key='first' FOR UPDATE`).Scan(&pid), nil)
	cs, err := other.ClaimDue(ctx, request())
	check(t, err, nil)
	if len(cs) != 1 || cs[0].Task.Key != "second" {
		t.Fatal("locked task did not get skipped")
	}
	check(t, tx.Rollback(), nil)

	r := request()
	r.LeaseDuration = 600 * time.Millisecond
	held := claim(t, other, r)
	if held.Task.Key != "first" {
		t.Fatal(held.Task)
	}
	tx, err = db.BeginTx(ctx, nil)
	check(t, err, nil)
	defer tx.Rollback()
	check(t, tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM wego_scheduler_tasks WHERE task_key='first' FOR UPDATE`).Scan(&pid), nil)
	completed := make(chan error, 1)
	go func() { completed <- held.Lease.Complete(ctx) }()
	// Observe an actual waiter before allowing the lease to expire.
	for {
		var blocked bool
		check(t, observer.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked), nil)
		if blocked {
			break
		}
		select {
		case err := <-completed:
			t.Fatalf("completion bypassed lock: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	time.Sleep(r.LeaseDuration)
	check(t, tx.Commit(), nil)
	check(t, <-completed, scheduler.ErrLeaseLost)
	fresh := claim(t, s, request())
	if fresh.Task.ID != held.Task.ID || fresh.Task.Attempt != 2 {
		t.Fatal(fresh.Task)
	}
	check(t, fresh.Lease.Complete(ctx), nil)
}

func TestAbandonedLease(t *testing.T) {
	d := isolated(t)
	a, _ := d.open(t)
	b, _ := d.open(t)
	ctx := t.Context()
	check(t, a.Migrate(ctx), nil)
	item := task("crash")
	item.Retry = scheduler.RetryPolicy{MaxAttempts: 1}
	create(t, a, item)
	r := request()
	r.LeaseDuration = 250 * time.Millisecond
	old := claim(t, a, r)
	check(t, old.Lease.Extend(ctx, 0), scheduler.ErrInvalidLease)
	check(t, old.Lease.Retry(ctx, time.Time{}, "bad"), scheduler.ErrInvalidTask)
	check(t, old.Lease.Extend(ctx, time.Millisecond), nil)
	time.Sleep(10 * time.Millisecond)
	cs, err := b.ClaimDue(ctx, r)
	check(t, err, nil)
	if len(cs) != 0 {
		t.Fatal("extension shortened the lease")
	}
	time.Sleep(r.LeaseDuration)
	fresh := claim(t, b, request())
	if fresh.Task.Attempt != 2 || fresh.Task.FailureCount != 0 || fresh.Task.ID != old.Task.ID {
		t.Fatal(fresh.Task)
	}
	check(t, old.Lease.Extend(ctx, time.Minute), scheduler.ErrLeaseLost)
	check(t, old.Lease.Retry(ctx, time.Now(), "old"), scheduler.ErrLeaseLost)
	check(t, old.Lease.Fail(ctx, "old"), scheduler.ErrLeaseLost)
	check(t, old.Lease.Release(ctx), scheduler.ErrLeaseLost)
	check(t, old.Lease.Complete(ctx), scheduler.ErrLeaseLost)
	check(t, fresh.Lease.Complete(ctx), nil)
}

func TestManagementRaces(t *testing.T) {
	d := isolated(t)
	a, _ := d.open(t)
	b, _ := d.open(t)
	ctx := t.Context()
	check(t, a.Migrate(ctx), nil)
	for i := range 20 {
		key := fmt.Sprint(i)
		create(t, a, task(key))
		start := make(chan struct{})
		changed := make(chan error, 1)
		go func() {
			<-start
			if i%2 == 0 {
				changed <- a.Cancel(ctx, "orders", key)
			} else {
				changed <- a.Reschedule(ctx, "orders", key, time.Now().Add(time.Hour))
			}
		}()
		close(start)
		cs, err := b.ClaimDue(ctx, request())
		changeErr := <-changed
		check(t, err, nil)
		if len(cs) == 0 {
			check(t, changeErr, nil)
		} else {
			check(t, changeErr, scheduler.ErrStateConflict)
			if cs[0].Task.Key != key {
				t.Fatal(cs)
			}
			check(t, cs[0].Lease.Complete(ctx), nil)
		}
	}
}

func TestWorkers(t *testing.T) {
	d := isolated(t)
	a, _ := d.open(t)
	b, _ := d.open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check(t, a.Migrate(ctx), nil)
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	const lease = 600 * time.Millisecond
	start := func(store *postgres.Store) *scheduler.Service {
		s, err := scheduler.New(scheduler.WithStore(store), scheduler.WithNamespace("orders"),
			scheduler.WithConcurrency(2), scheduler.WithPollInterval(20*time.Millisecond),
			scheduler.WithLeaseDuration(lease), scheduler.WithErrorHandler(func(e scheduler.RuntimeError) {
				if e.Operation != "handle" {
					t.Error(e)
				}
			}))
		check(t, err, nil)
		s.MustHandle("expire", scheduler.HandlerFunc(func(ctx context.Context, item *scheduler.Task) error {
			switch item.Key {
			case "slow":
				if item.Attempt != 1 {
					t.Error("duplicate slow execution")
					return nil
				}
				started <- struct{}{}
				select {
				case <-finish:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			case "retry":
				if item.Attempt > 1 {
					return nil
				}
			}
			return errors.New("failed")
		}))
		check(t, s.Start(ctx), nil)
		return s
	}
	create(t, a, task("slow"))
	first := start(a)
	defer first.Stop(ctx)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := start(b)
	defer second.Stop(ctx)
	for _, key := range []string{"retry", "fail"} {
		item := task(key)
		item.Retry = scheduler.RetryPolicy{MaxAttempts: 2, Backoff: []time.Duration{20 * time.Millisecond}}
		create(t, b, item)
	}
	stop := make(chan error, 1)
	go func() { stop <- first.Stop(ctx) }()
	time.Sleep(2 * lease)
	item, err := b.Get(ctx, "orders", "slow")
	check(t, err, nil)
	if item.Status != scheduler.StatusRunning || item.Attempt != 1 {
		t.Fatal(item)
	}
	close(finish)
	check(t, <-stop, nil)
	for _, tc := range []struct {
		key      string
		status   scheduler.Status
		failures int
	}{
		{"slow", scheduler.StatusSucceeded, 0}, {"retry", scheduler.StatusSucceeded, 1}, {"fail", scheduler.StatusFailed, 2},
	} {
		for {
			got, err := a.Get(ctx, "orders", tc.key)
			check(t, err, nil)
			if got.Status == tc.status {
				if got.FailureCount != tc.failures || got.CompletedAt.IsZero() {
					t.Fatal(got)
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	check(t, second.Stop(ctx), nil)
	check(t, b.Ping(ctx), nil)
}

func TestStopDuringPoll(t *testing.T) {
	s, _ := setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for range 40 {
		worker, err := scheduler.New(scheduler.WithStore(s), scheduler.WithPollInterval(time.Microsecond), scheduler.WithErrorHandler(func(e scheduler.RuntimeError) { t.Error(e) }))
		check(t, err, nil)
		worker.MustHandle("expire", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil }))
		check(t, worker.Start(ctx), nil)
		time.Sleep(time.Millisecond)
		check(t, worker.Stop(ctx), nil)
	}
}
