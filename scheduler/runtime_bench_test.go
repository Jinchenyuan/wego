package scheduler_test

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
)

// Bound retained task history by preparing a fresh store every 512 tasks.
// Measure startup, claims, all handler attempts, settlement and shutdown.
// Exclude task creation and store disposal.
func BenchmarkRuntime(b *testing.B) {
	for _, tc := range []struct {
		name    string
		workers int
		retry   bool
	}{
		{"Single", 1, false}, {"Parallel", 8, false}, {"RetryOnce", 1, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for remaining := b.N; remaining > 0; {
				b.StopTimer()
				n := min(remaining, 512)
				store, err := memory.New()
				if err != nil {
					b.Fatal(err)
				}
				s, err := scheduler.New(scheduler.WithStore(store), scheduler.WithConcurrency(tc.workers), scheduler.WithErrorHandler(quiet))
				if err != nil {
					b.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
				var count atomic.Int32
				s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, t *scheduler.Task) error {
					if tc.retry && t.Attempt == 1 {
						return context.DeadlineExceeded
					}
					if count.Add(1) == int32(n) {
						cancel()
					}
					return nil
				}))
				spec := scheduler.TaskSpec{Type: "job", RunAt: time.Now(), Payload: make([]byte, 256), Retry: scheduler.RetryPolicy{MaxAttempts: 2, Backoff: []time.Duration{0}}}
				for i := range n {
					spec.Key = strconv.Itoa(i)
					if _, err := s.Schedule(ctx, spec); err != nil {
						cancel()
						b.Fatal(err)
					}
				}
				b.StartTimer()
				if err := s.Start(ctx); err != nil {
					cancel()
					b.Fatal(err)
				}
				err = s.Wait(b.Context())
				b.StopTimer()
				cancel()
				if err != nil || count.Load() != int32(n) {
					b.Fatal(count.Load(), err)
				}
				store.Close(b.Context())
				remaining -= n
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "tasks/s")
		})
	}
}

// Wait for an actual successful renewal per task. The measured time includes
// the 10 ms renewal interval and is intentionally dominated by that wait.
func BenchmarkRuntimeRenewal(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		store, err := memory.New()
		if err != nil {
			b.Fatal(err)
		}
		renewed := make(chan struct{}, 1)
		wrapped := &runtimeStore{Store: store, claim: func(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
			cs, err := store.ClaimDue(ctx, r)
			for i := range cs {
				l := cs[i].Lease
				cs[i].Lease = &runtimeLease{Lease: l, complete: l.Complete, extend: func(ctx context.Context, d time.Duration) error {
					if err := l.Extend(ctx, d); err != nil {
						return err
					}
					select {
					case renewed <- struct{}{}:
					default:
					}
					return nil
				}}
			}
			return cs, err
		}}
		s, err := scheduler.New(scheduler.WithStore(wrapped), scheduler.WithLeaseDuration(30*time.Millisecond))
		if err != nil {
			b.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(b.Context(), time.Second)
		s.MustHandle("job", scheduler.HandlerFunc(func(ctx context.Context, _ *scheduler.Task) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-renewed:
				cancel()
				return nil
			}
		}))
		if _, err := s.Schedule(ctx, scheduler.TaskSpec{Key: "task", Type: "job", RunAt: time.Now()}); err != nil {
			cancel()
			b.Fatal(err)
		}
		b.StartTimer()
		if err := s.Start(ctx); err != nil {
			cancel()
			b.Fatal(err)
		}
		err = s.Wait(b.Context())
		b.StopTimer()
		cancel()
		if err != nil {
			b.Fatal(err)
		}
		got, err := s.Get(b.Context(), "task")
		if err != nil || got.Status != scheduler.StatusSucceeded {
			b.Fatal(got, err)
		}
		store.Close(b.Context())
		b.StartTimer()
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "tasks/s")
}
