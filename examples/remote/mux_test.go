package remoteexample

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/examples/remote/internal/bench"
	"github.com/Jinchenyuan/wego/rpc/direct"
)

func muxOrders(t testing.TB, impl OrdersRemote, size int) *direct.Pool {
	t.Helper()
	s := direct.NewMuxServer()
	startDirectServer(t, s, impl)
	p, err := direct.DialPool(t.Context(), s.Addr().String(), direct.WithPoolSize(size))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestMuxOrders(t *testing.T) {
	count := 8
	if os.Getenv("WEGO_MUX_STRESS") == "1" {
		count = 1000
	}
	p := muxOrders(t, OrdersService{}, 1)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() { checkDetails(t, p, i, count) })
	}
	wg.Wait()
	if stats := p.Stats(); stats.Dials != 1 || stats.InFlight != 0 || stats.LateResponses != 0 {
		t.Fatal(stats)
	}
}

func TestMuxStress(t *testing.T) {
	if os.Getenv("WEGO_MUX_STRESS") != "1" {
		t.Skip("set WEGO_MUX_STRESS=1")
	}
	for _, tc := range []struct {
		size, workers, calls int
		duration             time.Duration
	}{
		{1, 64, 1_000_000, 0},
		{2, 64, 1_000_000, 0},
		{1, 64, 0, time.Minute},
		{2, 32, 0, time.Minute},
		{2, 4, 0, time.Minute},
	} {
		t.Run(fmt.Sprintf("connections%d-workers%d-%s", tc.size, tc.workers, tc.duration), func(t *testing.T) {
			impl := &checkedOrders{counts: make([]atomic.Int64, tc.workers)}
			p := muxOrders(t, impl, tc.size)
			orders := generatedOrders(t, p)
			checkDispatch(t, impl, func(int) OrdersRemote { return orders }, tc.calls, tc.duration)
			stats := p.Stats()
			t.Logf("pool %+v", stats)
			if stats.Dials != uint64(tc.size) || stats.InFlight != 0 || stats.Waiting != 0 || stats.LateResponses != 0 || stats.DialErrors != 0 {
				t.Fatal("unexpected pool activity")
			}
		})
	}
}

type mixedOrders struct{ OrdersService }

func (m mixedOrders) Get(ctx context.Context, id string) (Order, error) {
	if id == "slow" {
		time.Sleep(5 * time.Millisecond)
	}
	return m.OrdersService.Get(ctx, id)
}

// TestMuxMeasure uses fixed work per caller. In the mixed case exactly 5%
// of calls sleep in the handler. Report latency only for the other 95%.
func TestMuxMeasure(t *testing.T) {
	engine := os.Getenv("WEGO_MUX_ENGINE")
	if engine == "" {
		t.Skip("run mux/compare.sh")
	}
	workers, _ := strconv.Atoi(os.Getenv("WEGO_MUX_WORKERS"))
	size, _ := strconv.Atoi(os.Getenv("WEGO_MUX_SIZE"))
	mixed := os.Getenv("WEGO_MUX_MIXED") == "1"
	if workers < 1 || size < 1 || size > workers {
		t.Fatal("invalid comparison parameters")
	}
	orders := make([]OrdersRemote, workers)
	var p *direct.Pool
	switch engine {
	case "serial":
		clients := directClients(t, mixedOrders{}, size)
		for i := range orders {
			orders[i] = generatedOrders(t, clients[i%size])
		}
	case "mux":
		p = muxOrders(t, mixedOrders{}, size)
		proxy := generatedOrders(t, p)
		for i := range orders {
			orders[i] = proxy
		}
	default:
		t.Fatal(engine)
	}
	n := 32000
	if mixed {
		n = 3200
	}
	calls := make([]func() error, workers)
	slow := make([]bool, n)
	for i, o := range orders {
		j := i
		calls[i] = func() error {
			id := "fast"
			if mixed && (j/workers+i)%20 == 0 {
				id = "slow"
				slow[j] = true
			}
			j += workers
			v, err := o.Get(context.Background(), id)
			if err == nil && (v.ID != id || v.Status != "accepted") {
				return fmt.Errorf("wrong result %+v", v)
			}
			return err
		}
	}
	// Warm the same connections without collecting samples.
	warmup := make([]func() error, workers)
	for i, o := range orders {
		warmup[i] = func() error { _, err := o.Get(context.Background(), "fast"); return err }
	}
	bench.RunCalls(t, warmup, 20*workers, nil)
	samples := make([]time.Duration, n)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	bench.RunCalls(t, calls, n, samples)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	if p != nil {
		if stats := p.Stats(); stats.Dials != uint64(size) || stats.InFlight != 0 || stats.LateResponses != 0 {
			t.Fatal(stats)
		}
	}
	fast := samples[:0]
	for i, v := range samples {
		if !slow[i] {
			fast = append(fast, v)
		}
	}
	if mixed && len(fast)*20 != n*19 {
		t.Fatal("unexpected sample count", len(fast))
	}
	slices.Sort(fast)
	pct := func(k int) time.Duration { return fast[(k*len(fast)+99)/100-1] }
	t.Logf("sample,%d,%.0f,%d,%d,%d,%.1f,%.1f", n, float64(n)/elapsed.Seconds(), pct(50), pct(95), pct(99),
		float64(after.TotalAlloc-before.TotalAlloc)/float64(n), float64(after.Mallocs-before.Mallocs)/float64(n))
}
