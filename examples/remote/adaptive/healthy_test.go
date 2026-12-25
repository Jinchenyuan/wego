// Package adaptive exercises discovery and multiplexed TCP in one process.
package adaptive

import (
	"context"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, r *discovery.Memory, id string, get func(context.Context, *int) (*int, error)) {
	t.Helper()
	s := direct.NewMuxServer(direct.WithRegistry(r), direct.WithInstanceID(id))
	check(t, direct.Register(s, "orders", "get", codec.JSON, get))
	check(t, direct.Register(s, "orders", "ping", codec.JSON, echo))
	check(t, s.Start(t.Context(), "127.0.0.1:0"))
	t.Cleanup(func() { check(t, s.Stop(context.Background())) })
}

func echo(_ context.Context, n *int) (*int, error) { return n, nil }

func TestHealthy(t *testing.T) { measure(t) }

// Keep this file usable on the pre-isolation baseline. Print one CSV row
// per process: QPS, p99 in us, allocated bytes/call, allocations/call.
func measure(t *testing.T, opts ...direct.Option) {
	if os.Getenv("WEGO_OUTLIER_BENCH") != "1" {
		t.Skip("set WEGO_OUTLIER_BENCH=1")
	}
	r := new(discovery.Memory)
	start(t, r, "a", echo)
	start(t, r, "b", echo)
	c, err := direct.NewServiceClient(r, opts...)
	check(t, err)
	defer c.Close()
	const workers = 32
	run := func(latency []time.Duration) {
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				for j := i; j < len(latency); j += workers {
					var got int
					start := time.Now()
					err := c.Call(t.Context(), "orders", "get", j, &got)
					latency[j] = time.Since(start)
					if err != nil || got != j {
						t.Errorf("get %d: %d %v", j, got, err)
						return
					}
				}
			})
		}
		wg.Wait()
	}
	run(make([]time.Duration, 4096))
	const calls = 131072
	samples := make([]time.Duration, calls)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	startTime := time.Now()
	run(samples)
	elapsed := time.Since(startTime)
	runtime.ReadMemStats(&after)
	slices.Sort(samples)
	t.Logf("sample %.0f,%.3f,%.1f,%.2f", calls/elapsed.Seconds(), float64(samples[calls*99/100])/1e3, float64(after.TotalAlloc-before.TotalAlloc)/calls, float64(after.Mallocs-before.Mallocs)/calls)
}
