package rpctest

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	example "github.com/Jinchenyuan/wego/examples/remote"
)

// Each worker issues synchronous requests in sequence. Check dispatch at the
// server as well as the echoed ID without retaining a map of every call.
type CheckedOrders struct {
	example.OrdersService
	counts []atomic.Int64
}

func NewCheckedOrders(workers int) *CheckedOrders {
	return &CheckedOrders{counts: make([]atomic.Int64, workers)}
}

func (s *CheckedOrders) Get(ctx context.Context, id string) (example.Order, error) {
	n, err := strconv.Atoi(id)
	if err != nil || n < 0 {
		return example.Order{}, fmt.Errorf("invalid ID %q", id)
	}
	workers := len(s.counts)
	if seq := s.counts[n%workers].Add(1) - 1; seq != int64(n/workers) {
		return example.Order{}, fmt.Errorf("unexpected dispatch %d for ID %s", seq, id)
	}
	return s.OrdersService.Get(ctx, id)
}

func CheckOrders(t *testing.T, workers, total int, duration time.Duration) {
	t.Helper()
	impl := NewCheckedOrders(workers)
	orders := NewClients(t, impl)
	CheckDispatch(t, impl, func(int) example.OrdersRemote { return orders }, total, duration)
}

func CheckDispatch(t *testing.T, impl *CheckedOrders, clientFor func(int) example.OrdersRemote, total int, duration time.Duration) {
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
