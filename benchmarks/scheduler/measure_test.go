package schedulerbench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/observe"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

type workload struct {
	backend, scenario string
	bytes, workers    int
}

func TestMeasure(t *testing.T) {
	mode := os.Getenv("WEGO_SCHEDULER_RUN")
	for _, name := range backends {
		run := func(scenario string, size, workers int) {
			t.Run(fmt.Sprintf("%s/%s/%d/C%d", name, scenario, size, workers), func(t *testing.T) {
				w := workload{name, scenario, size, workers}
				n := 16384
				if name == "Postgres" {
					n = 256
				}
				if size >= 65536 {
					n = min(n, 512)
				}
				switch mode {
				case "smoke":
					n = 32
				case "profile":
					n *= 4
				}
				if scenario == "Renew" {
					n = workers
				}
				if scenario == "Delay" {
					n = 128
				}
				measure(t, w, n)
			})
		}
		switch mode {
		case "smoke", "core":
			for _, c := range []int{1, 8} {
				run("Immediate", 256, c)
			}
		case "profile":
			run("Immediate", 256, 8)
		case "matrix":
			for _, size := range []int{256, 1024, 65536} {
				for _, c := range []int{1, 8, 32, 128} {
					run("Immediate", size, c)
				}
			}
			for _, scenario := range []string{"Delay", "Retry", "Fail", "Renew", "Compete", "Metrics", "Tracing", "All"} {
				run(scenario, 256, 8)
			}
		default:
			t.Skip("use run.sh to select a workload")
		}
	}
}

type sample struct {
	id                     string
	schedule, delay, final int64
	attempts               atomic.Int32
	renewals               atomic.Int32
	settled                chan time.Time
}

// Time the actual successful store write without enabling Scheduler
// middleware in the disabled case. Retry is an intermediate settlement.
type measuredStore struct {
	scheduler.Store
	samples []sample
}

func (b measuredStore) ClaimDue(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	claims, err := b.Store.ClaimDue(ctx, r)
	for i := range claims {
		c := &claims[i]
		idx, err := strconv.Atoi(c.Task.Key)
		if err != nil || idx < 0 || idx >= len(b.samples) {
			return nil, scheduler.ErrInvalidStoreResult
		}
		c.Lease = &measuredLease{Lease: c.Lease, sample: &b.samples[idx]}
	}
	return claims, err
}

type measuredLease struct {
	scheduler.Lease
	*sample
}

func (l *measuredLease) Complete(ctx context.Context) error { return l.record(l.Lease.Complete(ctx)) }
func (l *measuredLease) Fail(ctx context.Context, reason string) error {
	return l.record(l.Lease.Fail(ctx, reason))
}
func (l *measuredLease) record(err error) error {
	if err == nil {
		select {
		case l.settled <- time.Now():
		default:
			return errors.New("duplicate settlement")
		}
	}
	return err
}
func (l *measuredLease) Extend(ctx context.Context, d time.Duration) error {
	err := l.Lease.Extend(ctx, d)
	if err == nil {
		l.renewals.Add(1)
	}
	return err
}

func instrumentation(t *testing.T, scenario string) []scheduler.Option {
	var opts []scheduler.Option
	if scenario == "Metrics" || scenario == "All" {
		opts = append(opts, scheduler.WithObserver(observe.NewRegistry()))
	}
	if scenario == "Tracing" || scenario == "All" {
		provider := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
		t.Cleanup(func() { check(t, provider.Shutdown(context.Background())) })
		chain := []scheduler.Middleware{observe.Tracing(provider)}
		if scenario == "All" {
			chain = append(chain, observe.Logging(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second))
		}
		opts = append(opts, scheduler.WithScheduleMiddleware(chain...), scheduler.WithExecuteMiddleware(chain...))
	}
	if scenario == "Renew" {
		opts = append(opts, scheduler.WithLeaseDuration(900*time.Millisecond))
	}
	return opts
}

func measure(t *testing.T, w workload, n int) {
	b := open(t, w.backend)
	samples := make([]sample, n)
	for i := range samples {
		samples[i].settled = make(chan time.Time, 1)
	}
	store := measuredStore{b.Store, samples}
	opts := instrumentation(t, w.scenario)
	instances := 1
	if w.scenario == "Compete" {
		instances = 2
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	fail := func(err error) { t.Error(err); cancel() }
	rejected := errors.New("planned failure")
	handler := scheduler.HandlerFunc(func(ctx context.Context, task *scheduler.Task) error {
		now := time.Now()
		i, err := strconv.Atoi(task.Key)
		if err != nil || i < 0 || i >= n || len(task.Payload) != w.bytes || samples[i].attempts.Add(1) != int32(task.Attempt) {
			fail(errors.New("unexpected delivery"))
			return rejected
		}
		if task.Attempt == 1 {
			samples[i].delay = now.Sub(task.RunAt).Nanoseconds()
			if samples[i].delay < 0 {
				fail(errors.New("early delivery"))
			}
		}
		switch w.scenario {
		case "Renew":
			select {
			case <-time.After(1100 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		case "Fail":
			return rejected
		case "Retry":
			if task.Attempt == 1 {
				return rejected
			}
		}
		return nil
	})
	services := make([]*scheduler.Service, instances)
	for i := range services {
		svc := service(t, store, w.workers/instances, opts...)
		svc.MustHandle("job", handler)
		start(t, svc)
		services[i] = svc
	}
	attempts, failures, status := 1, 0, scheduler.StatusSucceeded
	if w.scenario == "Retry" {
		attempts, failures = 2, 1
	}
	if w.scenario == "Fail" {
		failures, status = 1, scheduler.StatusFailed
	}
	policy := scheduler.RetryPolicy{MaxAttempts: attempts}
	if attempts > 1 {
		policy.Backoff = []time.Duration{0}
	}
	payload := make([]byte, w.bytes)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	pool := b.pool()
	var wg sync.WaitGroup
	startTime := time.Now()
	// Closed loop. Each submitter keeps at most one task outstanding.
	for lane := range w.workers {
		wg.Go(func() {
			for i := lane; i < n; i += w.workers {
				spec := scheduler.TaskSpec{Type: "job", Key: strconv.Itoa(i), Payload: payload, Retry: policy}
				at := time.Now()
				spec.RunAt = at
				if w.scenario == "Delay" {
					spec.RunAt = at.Add(20 * time.Millisecond)
				}
				task, err := services[lane%instances].Schedule(ctx, spec)
				if err != nil {
					fail(err)
					return
				}
				samples[i].schedule = time.Since(at).Nanoseconds()
				samples[i].id = task.ID
				select {
				case end := <-samples[i].settled:
					samples[i].final = end.Sub(at).Nanoseconds()
				case <-ctx.Done():
					return
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(startTime)
	waits := b.pool().WaitCount - pool.WaitCount
	runtime.ReadMemStats(&after)
	check(t, ctx.Err())
	for _, svc := range services {
		check(t, svc.Stop(ctx))
	}
	drained(t, b)
	ids := make(map[string]string, n)
	sched, delay, final := make([]int64, n), make([]int64, n), make([]int64, n)
	for i := range samples {
		rec := &samples[i]
		if int(rec.attempts.Load()) != attempts || (w.scenario == "Renew" && rec.renewals.Load() == 0) {
			t.Fatal("attempt or renewal mismatch", i)
		}
		ids[strconv.Itoa(i)] = rec.id
		sched[i], delay[i], final[i] = rec.schedule, rec.delay, rec.final
	}
	verifyIDs(t, b, ids, attempts, failures, status)
	rate := float64(n) / elapsed.Seconds()
	t.Logf("RESULT,%s,%s,%d,%d,%d,%.1f,%.1f,%.1f,%s,%s,%s,%d,%d,%d,%d,%d", w.backend, w.scenario, w.bytes, w.workers, n, rate, rate*float64(attempts), rate*float64(attempts), percentiles(sched), percentiles(delay), percentiles(final), (after.TotalAlloc-before.TotalAlloc)/uint64(n), (after.Mallocs-before.Mallocs)/uint64(n), after.HeapAlloc, after.NumGC-before.NumGC, waits)
}

func percentiles(vals []int64) string {
	slices.Sort(vals)
	p := func(q int) int64 { return vals[(len(vals)*q+99)/100-1] }
	return fmt.Sprintf("%d,%d,%d", p(50), p(95), p(99))
}
