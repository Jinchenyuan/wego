package adaptive

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

// Keep the measurement loop buildable with healthy_test.go on the P1 tree.
func TestScaleBaseline(t *testing.T) {
	if os.Getenv("WEGO_SCALE") != "healthy" || os.Getenv("WEGO_POLICY") != "both" {
		t.Skip("the P1 baseline measures healthy adaptive routing with isolation")
	}
	runScale(t, nil)
}

type scaleEvents struct {
	first              atomic.Pointer[time.Time]
	isolations, probes atomic.Int64
}

func (e *scaleEvents) firstMillis(start time.Time) float64 {
	if first := e.first.Load(); first != nil {
		return float64(first.Sub(start)) / 1e6
	}
	return 0
}

func runScale(t *testing.T, instrument func(*scaleEvents) direct.Option) {
	mode := os.Getenv("WEGO_SCALE")
	if mode == "" {
		t.Skip("set WEGO_SCALE via scale.py")
	}
	count, err := strconv.Atoi(os.Getenv("WEGO_NODES"))
	check(t, err)
	if count != 4 && count != 8 && count != 32 {
		t.Fatal(count)
	}
	const workers = 32
	bad, calls := count/4, 1024
	delay, deadline := 10*time.Millisecond, time.Second
	decay := 10 * time.Second
	switch mode {
	case "healthy":
		bad, calls = 0, 131072
	case "slow25", "slow50":
	case "timeout25", "timeout50":
		delay, deadline = 100*time.Millisecond, 10*time.Millisecond
	case "recovery":
		decay, err = time.ParseDuration(os.Getenv("WEGO_DECAY"))
		check(t, err)
	default:
		t.Fatal(mode)
	}
	if strings.HasSuffix(mode, "50") {
		bad = count / 2
	}
	var events scaleEvents
	var opts []direct.Option
	switch name := os.Getenv("WEGO_POLICY"); name {
	case "rr":
		opts = append(opts, direct.WithSelector(selector.RoundRobin()))
	case "least":
		opts = append(opts, direct.WithSelector(selector.LeastInFlight()))
	case "p2c":
		opts = append(opts, direct.WithSelector(selector.P2C()))
	case "adaptive", "both", "observed":
		opts = append(opts, direct.WithSelector(selector.Adaptive(selector.WithDecay(decay))))
		if name != "adaptive" {
			opts = append(opts, direct.WithOutlierDetection())
		}
		if name == "observed" || (name == "both" && mode != "healthy") {
			opts = append(opts, instrument(&events))
		}
	default:
		t.Fatal(name)
	}
	var inject atomic.Bool
	reg := new(discovery.Memory)
	hits := make([]atomic.Int64, count)
	for i := range count {
		start(t, reg, fmt.Sprintf("n%02d", i), func(ctx context.Context, n *int) (*int, error) {
			hits[i].Add(1)
			if i < bad && inject.Load() {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return n, nil
		})
	}
	c, err := direct.NewServiceClient(reg, opts...)
	check(t, err)
	defer c.Close()
	ctx := t.Context()
	var failed atomic.Int64
	run := func(samples []time.Duration, timeout time.Duration) {
		limit := rpc.WithTimeout(timeout)
		var wg sync.WaitGroup
		for i := range workers {
			wg.Go(func() {
				for j := i; j < len(samples); j += workers {
					var got int
					begin := time.Now()
					err := c.Call(ctx, "orders", "get", j, &got, limit)
					samples[j] = time.Since(begin)
					if err != nil {
						if timeout != 10*time.Millisecond || direct.Status(err) != "deadline_exceeded" {
							t.Errorf("%d: %v", j, err)
							return
						}
						failed.Add(1)
					} else if got != j {
						t.Errorf("bad echo %d", got)
						return
					}
				}
			})
		}
		wg.Wait()
	}
	run(make([]time.Duration, 4096), time.Second)
	samples := make([]time.Duration, calls)
	var before, after runtime.MemStats
	runtime.GC()
	for i := range hits {
		hits[i].Store(0)
	}
	runtime.ReadMemStats(&before)
	inject.Store(true)
	started := time.Now()
	run(samples, deadline)
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	inject.Store(false)
	distribution := make([]string, count)
	var slow int64
	for i := range hits {
		n := hits[i].Load()
		distribution[i] = strconv.FormatInt(n, 10)
		if i < bad {
			slow += n
		}
	}
	var recovery time.Duration
	if mode == "recovery" {
		window := make([]time.Duration, 512)
		begin := time.Now()
		for {
			for i := range bad {
				hits[i].Store(0)
			}
			run(window, time.Second)
			recovery = time.Since(begin)
			var recovered int64
			for i := range bad {
				recovered += hits[i].Load()
			}
			if recovered >= 52 {
				break
			}
			if recovery > time.Minute {
				t.Fatal("failed to recover")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	slices.Sort(samples)
	pct := func(p int) float64 { return float64(samples[calls*p/100]) / 1e3 }
	t.Logf("scale %.0f,%.3f,%.3f,%.3f,%d,%d,%d,%.1f,%.2f,%.3f,%d,%d,%.3f,%s",
		float64(int64(calls)-failed.Load())/elapsed.Seconds(), pct(50), pct(95), pct(99), calls, failed.Load(), slow,
		float64(after.TotalAlloc-before.TotalAlloc)/float64(calls), float64(after.Mallocs-before.Mallocs)/float64(calls),
		events.firstMillis(started), events.isolations.Load(), events.probes.Load(), float64(recovery)/1e6, strings.Join(distribution, ";"))
}
