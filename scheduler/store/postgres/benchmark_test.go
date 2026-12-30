package postgres_test

import (
	"context"
	"database/sql"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// Preload batches outside the timed section. Each task has 256 payload bytes.
func seed(b testing.TB, db *sql.DB, n int) {
	b.Helper()
	_, err := db.ExecContext(b.Context(), `INSERT INTO wego_scheduler_tasks
		(id,namespace,task_key,task_type,payload,headers,run_at,retry_policy)
		SELECT i::text,'orders',i::text,'expire',repeat('x',256)::bytea,'{}',statement_timestamp(),
			'{"MaxAttempts":1,"Backoff":null}' FROM generate_series(1,$1::int) i`, n)
	check(b, err, nil)
}

func BenchmarkCreate(b *testing.B) {
	s, _ := setup(b)
	item := task("unused")
	item.Payload = make([]byte, 256)
	i := 0
	for b.Loop() {
		item.ID = strconv.Itoa(i)
		item.Key = item.ID
		if _, err := s.Create(b.Context(), item); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

func BenchmarkGet(b *testing.B) {
	s, db := setup(b)
	seed(b, db, 1000)
	for b.Loop() {
		if _, err := s.Get(b.Context(), "orders", "42"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClaimDue(b *testing.B) {
	for _, batch := range []int{1, 16} {
		b.Run(strconv.Itoa(batch), func(b *testing.B) {
			s, db := setup(b)
			seed(b, db, b.N*batch)
			req := request()
			req.Limit = batch
			b.ResetTimer()
			for range b.N {
				cs, err := s.ClaimDue(b.Context(), req)
				if err != nil || len(cs) != batch {
					b.Fatal(len(cs), err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(b.N*batch)/b.Elapsed().Seconds(), "tasks/s")
		})
	}
}

func BenchmarkExtend(b *testing.B) {
	s, db := setup(b)
	seed(b, db, 1)
	l := claim(b, s, request()).Lease
	for b.Loop() {
		if err := l.Extend(b.Context(), time.Minute); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkComplete(b *testing.B) {
	s, db := setup(b)
	seed(b, db, b.N)
	req := request()
	req.Limit = b.N
	cs, err := s.ClaimDue(b.Context(), req)
	check(b, err, nil)
	if len(cs) != b.N {
		b.Fatal(len(cs))
	}
	b.ResetTimer()
	for _, c := range cs {
		if err := c.Lease.Complete(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRuntime(b *testing.B) {
	for _, n := range []int{1, 8} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			s, db := setup(b)
			seed(b, db, b.N)
			svc, err := scheduler.New(scheduler.WithStore(s), scheduler.WithNamespace("orders"), scheduler.WithConcurrency(n))
			check(b, err, nil)
			ctx, cancel := context.WithTimeout(b.Context(), time.Minute)
			defer cancel()
			var count atomic.Int64
			svc.MustHandle("expire", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error {
				if count.Add(1) == int64(b.N) {
					cancel()
				}
				return nil
			}))
			b.ResetTimer()
			if err := svc.Start(ctx); err != nil {
				b.Fatal(err)
			}
			if err := svc.Wait(b.Context()); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if count.Load() != int64(b.N) {
				b.Fatal(count.Load())
			}
			var completed int
			check(b, db.QueryRowContext(b.Context(), `SELECT count(*) FROM wego_scheduler_tasks WHERE status='succeeded'`).Scan(&completed), nil)
			if completed != b.N {
				b.Fatal(completed)
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "tasks/s")
		})
	}
}
