package observe

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/store/memory"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Match BenchmarkRuntime/Single in the core module. Scheduling and setup
// are untimed, but the worker extracts real trace headers when enabled.
func BenchmarkObservation(b *testing.B) {
	noop := func(ctx context.Context, _ scheduler.OperationInfo) (context.Context, scheduler.Finish, error) {
		return ctx, func(scheduler.Result) {}, nil
	}
	for _, tc := range []struct {
		name    string
		metrics bool
		sampler sdktrace.Sampler
	}{
		{"Disabled", false, nil},
		{"Middleware", false, nil},
		{"Metrics", true, nil},
		{"NeverSample", false, sdktrace.NeverSample()},
		{"AlwaysSample", false, sdktrace.AlwaysSample()},
		{"MetricsAndAlwaysSample", true, sdktrace.AlwaysSample()},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.StopTimer()
			b.ReportAllocs()
			opts := []scheduler.Option{scheduler.WithConcurrency(1)}
			if tc.metrics {
				opts = append(opts, scheduler.WithObserver(NewRegistry()))
			}
			if tc.name == "Middleware" {
				opts = append(opts, scheduler.WithExecuteMiddleware(noop))
			}
			if tc.sampler != nil {
				provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(tc.sampler))
				defer provider.Shutdown(context.Background())
				mw := Tracing(provider)
				opts = append(opts, scheduler.WithScheduleMiddleware(mw), scheduler.WithExecuteMiddleware(mw))
			}
			for remaining := b.N; remaining > 0; {
				n := min(remaining, 512)
				store, err := memory.New()
				if err != nil {
					b.Fatal(err)
				}
				s, err := scheduler.New(append(opts, scheduler.WithStore(store))...)
				if err != nil {
					b.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(b.Context(), 10*time.Second)
				var count atomic.Int32
				s.MustHandle("job", scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error {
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
