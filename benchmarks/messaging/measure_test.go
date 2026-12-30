package messagingbench

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/observe"
	sdk "go.opentelemetry.io/otel/sdk/trace"
)

// Fixed storage per publisher, with 64 buckets per power of two. Report
// the lower edge of each bucket (less than 1.6% quantization error).
type histogram [64 * 60]uint64

func (h *histogram) add(d time.Duration) {
	n := uint64(max(d, 0))
	shift := max(0, bits.Len64(n)-7)
	h[shift*64+int(n>>shift)]++
}
func (h *histogram) quantiles() string {
	var total uint64
	for _, v := range h {
		total += v
	}
	at := func(percent uint64) uint64 {
		if total == 0 {
			return 0
		}
		target := (total*percent + 99) / 100
		for i, n := range h {
			if n >= target {
				shift := max(0, i/64-1)
				return uint64(i-shift*64) << shift
			}
			target -= n
		}
		panic("empty histogram")
	}
	return fmt.Sprintf("%d/%d/%d", at(50), at(95), at(99))
}

type scenario struct {
	name          string
	size, workers int
}

func TestMeasure(t *testing.T) {
	mode := os.Getenv("WEGO_MESSAGING_RUN")
	if mode == "" {
		t.Skip("use benchmarks/messaging/run.sh")
	}
	cases := []scenario{{"Ack", 128, 1}, {"Ack", 128, 8}}
	duration, periods := 500*time.Millisecond, 1
	switch mode {
	case "core":
	case "smoke":
		duration = 100 * time.Millisecond
	case "soak":
		cases = cases[1:]
		duration, periods = 10*time.Second, 60
	case "matrix":
		duration = 300 * time.Millisecond
		cases = nil
		for _, size := range []int{128, 1024, 65536} {
			for _, n := range []int{1, 8, 32, 128} {
				cases = append(cases, scenario{"Ack", size, n})
			}
		}
		for _, name := range []string{"AtMostOnce", "Fanout", "Compete", "Retry", "Metrics", "Tracing", "All"} {
			cases = append(cases, scenario{name, 128, 8})
		}
	default:
		t.Fatal("unknown WEGO_MESSAGING_RUN")
	}
	for _, name := range []string{"Memory", "Redis"} {
		work := cases
		if name == "Redis" && mode == "matrix" {
			work = append(work, scenario{"Delayed", 128, 8}, scenario{"DeadLetter", 128, 8})
		}
		for _, sc := range work {
			t.Run(fmt.Sprintf("%s/%s/%d/C%d", name, sc.name, sc.size, sc.workers), func(t *testing.T) {
				measure(t, open(t, name), sc, duration, periods)
			})
		}
	}
}

type completion struct {
	id         int
	group      string
	begin, end time.Time
}

type sample struct {
	count                       int
	publish, delivery, complete histogram
}

func measure(t *testing.T, b backend, sc scenario, duration time.Duration, periods int) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(periods)*(duration+3*time.Second)+5*time.Second)
	defer cancel()
	n := sc.workers
	groups := 1
	if sc.name == "Fanout" {
		groups = 2
	}
	acks := make([]chan completion, n)
	for i := range acks {
		acks[i] = make(chan completion, groups)
	}
	mode, action := messaging.AtLeastOnce, "ack"
	retry := messaging.RetryPolicy{}
	switch sc.name {
	case "AtMostOnce":
		mode, action = messaging.AtMostOnce, ""
	case "Retry":
		retry.MaxDeliver = 2
	case "Delayed":
		retry.Backoff = []time.Duration{5 * time.Millisecond}
	case "DeadLetter":
		action = "dead_letter"
	}
	fail := func(err error) {
		t.Error(err)
		cancel()
	}
	// Finish runs after the backend transition. A handler notification would
	// otherwise count messages that have not been acknowledged.
	record := func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
		begin := time.Now()
		return ctx, func(r messaging.Result) {
			end := time.Now()
			if r.Settlement == "retry" && r.SettlementErr == nil && info.Attempt == 1 {
				return
			}
			id, err := strconv.Atoi(info.MessageID)
			expected := 1
			if sc.name == "Retry" || sc.name == "Delayed" {
				expected = 2
			}
			if err != nil || id < 0 || r.SettlementErr != nil || r.Settlement != action || info.Attempt != expected ||
				(r.HandlerErr != nil) != (action == "dead_letter") {
				fail(fmt.Errorf("unexpected completion %q attempt %d: %+v", info.MessageID, info.Attempt, r))
				return
			}
			select {
			case acks[id%n] <- completion{id, info.Group, begin, end}:
			default:
				fail(fmt.Errorf("duplicate completion %d", id))
			}
		}, nil
	}
	opts := []messaging.Option{messaging.WithStream(b.Stream), messaging.WithDeliveryMode(mode), messaging.WithConsumeMiddleware(record),
		messaging.WithErrorHandler(func(e messaging.RuntimeError) {
			if e.Operation != "handle" {
				fail(e)
			}
		})}
	if sc.name == "Metrics" || sc.name == "All" {
		opts = append(opts, messaging.WithObserver(observe.NewRegistry()))
	}
	if sc.name == "Tracing" || sc.name == "All" {
		tp := sdk.NewTracerProvider(sdk.WithSampler(sdk.AlwaysSample()))
		defer tp.Shutdown(context.Background())
		chain := []messaging.Middleware{observe.Tracing(tp)}
		if sc.name == "All" {
			chain = append(chain, observe.Logging(slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second))
		}
		opts = append(opts, messaging.WithPublishMiddleware(chain...), messaging.WithConsumeMiddleware(chain...))
	}
	rejected := errors.New("injected handler failure")
	sub := messaging.Subscription{Topic: "orders", Group: "g", Concurrency: n, Retry: retry, DeadLetter: action == "dead_letter",
		Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
			if len(d.Data) != sc.size {
				fail(errors.New("payload size changed"))
			}
			if subRetry := sc.name == "Retry" || sc.name == "Delayed"; (subRetry && d.Attempt == 1) || action == "dead_letter" {
				return rejected
			}
			return nil
		})}
	if sc.name == "Compete" {
		sub.Concurrency = n / 2
	}
	start := func() *messaging.Service {
		svc, err := messaging.New(opts...)
		check(t, err)
		svc.MustSubscribe(sub)
		if groups == 2 {
			second := sub
			second.Group = "h"
			svc.MustSubscribe(second)
		}
		check(t, svc.Start(ctx))
		return svc
	}
	svc := start()
	stop := func(s *messaging.Service) { check(t, s.Stop(context.Background())) }
	defer stop(svc)
	if sc.name == "Compete" {
		defer stop(start())
	}
	seq := make([]int, n)
	payload := make([]byte, sc.size)
	samples := make([]sample, n)
	for period := -1; period < periods; period++ {
		clear(samples)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		cmds := b.commands.count.Load()
		started := time.Now()
		until := started.Add(duration)
		if period < 0 {
			until = started.Add(60 * time.Millisecond)
		}
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				out := &samples[i]
				for time.Now().Before(until) && ctx.Err() == nil {
					id := seq[i]*n + i
					seq[i]++
					msg := messaging.Message{MessageID: strconv.Itoa(id), Data: payload}
					begin := time.Now()
					if _, err := svc.Publish(ctx, "orders", msg); err != nil {
						fail(err)
						return
					}
					out.publish.add(time.Since(begin))
					var first string
					var end time.Time
					for range groups {
						select {
						case <-ctx.Done():
							return
						case c := <-acks[i]:
							if c.id != id || c.group == first {
								fail(fmt.Errorf("out of sequence %d %s, want %d", c.id, c.group, id))
								return
							}
							first = c.group
							if c.end.After(end) {
								end = c.end
							}
							out.delivery.add(c.begin.Sub(begin))
						}
					}
					out.complete.add(end.Sub(begin))
					out.count++
				}
			})
		}
		var active messaging.GroupStats
		if periods > 1 && period >= 0 {
			select {
			case <-time.After(duration / 2):
				stats, err := b.Stream.(messaging.StatsProvider).GroupStats(ctx, "orders", "g")
				if err != nil {
					fail(err)
				}
				active = stats
			case <-ctx.Done():
			}
		}
		wg.Wait()
		elapsed := time.Since(started)
		cmds = b.commands.count.Load() - cmds
		runtime.ReadMemStats(&after)
		check(t, ctx.Err())
		if period < 0 {
			continue
		}
		var total sample
		for i := range samples {
			s := &samples[i]
			total.count += s.count
			for j := range s.publish {
				total.publish[j] += s.publish[j]
				total.delivery[j] += s.delivery[j]
				total.complete[j] += s.complete[j]
			}
		}
		if total.count == 0 {
			t.Fatal("no completed messages")
		}
		for _, g := range []string{"g", "h"}[:groups] {
			stats, err := b.Stream.(messaging.StatsProvider).GroupStats(ctx, "orders", g)
			check(t, err)
			if stats.Pending != 0 || stats.Lag > 0 || stats.Delayed != 0 {
				t.Fatalf("undrained %s: %+v", g, stats)
			}
		}
		if periods > 1 && b.redis != nil {
			_, err := b.redis.TrimBefore(ctx, "orders", time.Now())
			check(t, err)
		}
		count := float64(total.count)
		rate := count / elapsed.Seconds()
		delivered := rate * float64(groups)
		if sc.name == "Retry" || sc.name == "Delayed" {
			delivered *= 2
		}
		ackRate := rate * float64(groups)
		if action != "ack" {
			ackRate = 0
		}
		t.Logf("sample=%d count=%d publish_s=%.0f delivery_s=%.0f ack_s=%.0f pub_ns=%s deliver_ns=%s final_ns=%s bytes=%.1f allocs=%.2f cmds=%.3f heap=%d gc=%d goroutines=%d mid_lag=%d mid_pending=%d",
			period+1, total.count, rate, delivered, ackRate, total.publish.quantiles(), total.delivery.quantiles(), total.complete.quantiles(),
			float64(after.TotalAlloc-before.TotalAlloc)/count, float64(after.Mallocs-before.Mallocs)/count, float64(cmds)/count, after.HeapAlloc, after.NumGC-before.NumGC, runtime.NumGoroutine(), active.Lag, active.Pending)
	}
}
