package adaptive

import (
	"context"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

// Compile this file with healthy_test.go on the P0 tree for identical
// measurement code. Each mode runs in a fresh process.
func TestRoutingBaseline(t *testing.T) { runRouting(t) }

func runRouting(t *testing.T, opts ...direct.Option) {
	mode := os.Getenv("WEGO_ROUTING_BENCH")
	workers, calls := 32, 131072
	timeout := time.Second
	switch mode {
	case "healthy":
	case "slow":
		calls = 1024
	case "serial":
		workers, calls = 1, 64
	case "mixed":
		calls = 4000
	case "timeout":
		workers, calls, timeout = 8, 256, 10*time.Millisecond
	case "recovery":
		workers, calls = 8, 1024
	default:
		t.Skip("set WEGO_ROUTING_BENCH")
	}
	delayed := make([]bool, calls)
	if mode == "mixed" {
		// The same 5% of request IDs are delayed in every process.
		for _, i := range rand.New(rand.NewPCG(1, 2)).Perm(calls)[:calls/20] {
			delayed[i] = true
		}
	}
	var phase atomic.Bool
	var hits atomic.Int64
	handler := func(b bool) func(context.Context, *int) (*int, error) {
		return func(ctx context.Context, n *int) (*int, error) {
			if b {
				hits.Add(1)
			}
			if phase.Load() {
				var delay time.Duration
				if mode == "mixed" && *n >= 0 && delayed[*n] {
					delay = 5 * time.Millisecond
				}
				if b {
					switch mode {
					case "slow", "serial", "recovery":
						delay = 10 * time.Millisecond
					case "timeout":
						delay = 100 * time.Millisecond
					}
				}
				if delay > 0 {
					select {
					case <-time.After(delay):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
			return n, nil
		}
	}
	reg := new(discovery.Memory)
	start(t, reg, "a", handler(false))
	start(t, reg, "b", handler(true))
	c, err := direct.NewServiceClient(reg, opts...)
	check(t, err)
	defer c.Close()
	ctx := t.Context()
	limit := rpc.WithTimeout(timeout)
	var failed atomic.Int64
	run := func(latency []time.Duration, warm bool) {
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				for j := i; j < len(latency); j += workers {
					id := j
					if warm {
						id = -1
					}
					var got int
					begin := time.Now()
					err := c.Call(ctx, "orders", "get", id, &got, limit)
					latency[j] = time.Since(begin)
					if err != nil {
						if mode != "timeout" || direct.Status(err) != "deadline_exceeded" {
							t.Errorf("%d: %v", j, err)
							return
						}
						failed.Add(1)
					} else if got != id {
						t.Errorf("%d: invalid response %d", id, got)
						return
					}
				}
			})
		}
		wg.Wait()
	}
	run(make([]time.Duration, 128*workers), true)
	phase.Store(true)
	if mode != "healthy" && mode != "mixed" {
		run(make([]time.Duration, 2*workers), true)
	}
	samples := make([]time.Duration, calls)
	var before, after runtime.MemStats
	runtime.GC()
	hits.Store(0)
	failed.Store(0)
	runtime.ReadMemStats(&before)
	begin := time.Now()
	run(samples, false)
	elapsed := time.Since(begin)
	runtime.ReadMemStats(&after)
	bCount := hits.Load()
	var recovery time.Duration
	if mode == "recovery" {
		phase.Store(false)
		// Time until B receives at least 10% in a 256-call window.
		window := make([]time.Duration, 256)
		begin = time.Now()
		for {
			hits.Store(0)
			run(window, true)
			recovery = time.Since(begin)
			if hits.Load() >= 26 {
				break
			}
			if recovery > time.Minute {
				t.Fatal("B did not recover")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	slices.Sort(samples)
	pct := func(p int) float64 { return float64(samples[p*calls/100]) / 1e3 }
	t.Logf("routing %.0f,%.3f,%.3f,%.3f,%d,%d,%d,%.1f,%.2f,%.3f",
		float64(int64(calls)-failed.Load())/elapsed.Seconds(), pct(50), pct(95), pct(99), calls, bCount, failed.Load(),
		float64(after.TotalAlloc-before.TotalAlloc)/float64(calls), float64(after.Mallocs-before.Mallocs)/float64(calls), float64(recovery)/1e6)
}
