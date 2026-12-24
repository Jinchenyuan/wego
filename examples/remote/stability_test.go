package remoteexample

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Each worker issues synchronous requests in sequence. Check dispatch at the
// server as well as the echoed ID without retaining a map of every call.
type checkedOrders struct {
	OrdersService
	counts []atomic.Int64
}

func (s *checkedOrders) Get(ctx context.Context, id string) (Order, error) {
	n, err := strconv.Atoi(id)
	if err != nil || n < 0 {
		return Order{}, fmt.Errorf("invalid ID %q", id)
	}
	workers := len(s.counts)
	if seq := s.counts[n%workers].Add(1) - 1; seq != int64(n/workers) {
		return Order{}, fmt.Errorf("unexpected dispatch %d for ID %s", seq, id)
	}
	return s.OrdersService.Get(ctx, id)
}

func checkOrders(t *testing.T, workers, total int, duration time.Duration) {
	t.Helper()
	impl := &checkedOrders{counts: make([]atomic.Int64, workers)}
	orders := wegoOrders(t, impl)
	checkDispatch(t, impl, func(int) OrdersRemote { return orders }, total, duration)
}

func checkDispatch(t *testing.T, impl *checkedOrders, clientFor func(int) OrdersRemote, total int, duration time.Duration) {
	t.Helper()
	workers := len(impl.counts)
	start := time.Now()
	end := start.Add(duration)
	var wg sync.WaitGroup
	for worker := range workers {
		orders := clientFor(worker)
		wg.Go(func() {
			for n := worker; n < total || (duration > 0 && time.Now().Before(end)); n += workers {
				id := strconv.Itoa(n)
				order, err := orders.Get(t.Context(), id)
				if err != nil || order.ID != id || order.Status != "accepted" {
					t.Errorf("Get(%s) returned %+v, %v", id, order, err)
					return
				}
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	var calls int64
	for i := range impl.counts {
		calls += impl.counts[i].Load()
	}
	if calls == 0 || (total > 0 && calls != int64(total)) {
		t.Errorf("dispatched %d requests, expected %d", calls, total)
	}
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	t.Logf("%d workers, %d calls in %v, %.0f calls/s, live heap %.2f MiB, %d goroutines",
		workers, calls, elapsed, float64(calls)/elapsed.Seconds(), float64(stats.HeapAlloc)/(1<<20), runtime.NumGoroutine())
}

func TestOrdersConcurrent(t *testing.T) {
	checkOrders(t, 8, 512, 0)
}

func TestOrdersStress(t *testing.T) {
	if os.Getenv("WEGO_RPC_STRESS") != "1" {
		t.Skip("set WEGO_RPC_STRESS=1 for the full RPC stability suite")
	}
	stressMatrix(t, checkOrders)
}

func stressMatrix(t *testing.T, check func(*testing.T, int, int, time.Duration)) {
	for _, tc := range []struct{ workers, calls int }{
		{1, 10_000}, {4, 100_000}, {16, 100_000}, {32, 100_000}, {64, 1_000_000},
	} {
		t.Run(strconv.Itoa(tc.workers), func(t *testing.T) {
			check(t, tc.workers, tc.calls, 0)
		})
	}
	for round := range 3 {
		t.Run(fmt.Sprintf("sustained%d", round+1), func(t *testing.T) {
			check(t, 4, 0, time.Minute)
		})
	}
}
