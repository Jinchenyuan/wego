package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

func TestStoreStats(t *testing.T) {
	s, db := setup(t)
	ctx := t.Context()
	empty, err := s.StoreStats(ctx, "orders")
	check(t, err, nil)
	if empty != (scheduler.StoreStats{}) {
		t.Fatal(empty)
	}
	create(t, s, task("failed"))
	check(t, claim(t, s, request()).Lease.Fail(ctx, "failed"), nil)
	create(t, s, task("canceled"))
	check(t, s.Cancel(ctx, "orders", "canceled"), nil)
	for _, key := range []string{"expired", "running"} {
		create(t, s, task(key))
		claim(t, s, request())
	}
	_, err = db.ExecContext(ctx, "UPDATE wego_scheduler_tasks SET lease_until=statement_timestamp()-interval '1 second' WHERE task_key='expired'")
	check(t, err, nil)
	create(t, s, task("due"))
	future := task("later")
	future.Type = "another"
	future.RunAt = time.Now().Add(time.Hour)
	create(t, s, future)
	other := task("other")
	other.Namespace = "elsewhere"
	create(t, s, other)
	got, err := s.StoreStats(ctx, "orders")
	check(t, err, nil)
	if got.Pending != 2 || got.Due != 1 || got.Scheduled != 1 || got.Running != 2 || got.Expired != 1 || got.OldestDueDelay < 59*time.Second || got.OldestDueDelay > 2*time.Minute {
		t.Fatal(got)
	}
	_, err = s.StoreStats(ctx, "")
	check(t, err, scheduler.ErrInvalidTask)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.StoreStats(canceled, "orders")
	check(t, err, context.Canceled)
}

func BenchmarkStoreStats(b *testing.B) {
	s, db := setup(b)
	seed(b, db, 1000)
	b.ReportAllocs()
	for b.Loop() {
		got, err := s.StoreStats(b.Context(), "orders")
		if err != nil || got.Due != 1000 {
			b.Fatal(got, err)
		}
	}
}
