package remoteexample

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-micro.dev/v5/client"
	microerrors "go-micro.dev/v5/errors"
	"go-micro.dev/v5/transport"
)

func baselineOrders(t *testing.T) OrdersRemote {
	t.Helper()
	if os.Getenv("WEGO_RPC_BASELINE") != "1" {
		t.Skip("run examples/remote/baseline.sh for the opt-in RPC measurements")
	}
	if os.Getenv("WEGO_BENCH_NATIVE") == "1" {
		return benchmarkClient(t)
	}
	return wegoOrders(t, OrdersService{})
}

// Use the same closed-loop calls as the throughput benchmark. Each worker
// owns its part of the sample array, so there is no lock in the timing path.
func TestOrdersLatency(t *testing.T) {
	orders := baselineOrders(t)
	workloads := append(serialWorkloads(orders), ordersWorkload{"Parallel", func() error {
		_, err := orders.Get(context.Background(), "order-1")
		return err
	}})
	for _, tc := range workloads {
		t.Run(tc.name, func(t *testing.T) {
			workers, count := 1, 3000
			switch tc.name {
			case "Large", "Multi", "Unique":
				count = 1500
			case "Parallel":
				workers = runtime.GOMAXPROCS(0)
			}
			samples := make([]time.Duration, workers*count)
			var ready, done sync.WaitGroup
			ready.Add(workers)
			for i := range workers {
				done.Go(func() {
					for range 50 {
						if err := tc.call(); err != nil {
							t.Errorf("warmup: %v", err)
							break
						}
					}
					ready.Done()
					ready.Wait()
					for j := range count {
						start := time.Now()
						err := tc.call()
						samples[i*count+j] = time.Since(start)
						if err != nil {
							t.Errorf("worker %d, sample %d: %v", i, j, err)
							return
						}
					}
				})
			}
			done.Wait()
			if t.Failed() {
				return
			}
			slices.Sort(samples)
			percentile := func(p int) time.Duration {
				return samples[(len(samples)*p+99)/100-1]
			}
			t.Logf("calls=%d p50_ns=%d p95_ns=%d p99_ns=%d", len(samples), percentile(50), percentile(95), percentile(99))
		})
	}
}

// Install counters only in the retention experiment. Count physical dials
// and closes underneath go-micro's client pool, excluding broker traffic.
type countingTransport struct {
	transport.Transport
	open  atomic.Int64
	dials atomic.Int64
}

type countedConnection struct {
	transport.Client
	owner *countingTransport
	once  sync.Once
}

func (tr *countingTransport) Dial(addr string, opts ...transport.DialOption) (transport.Client, error) {
	c, err := tr.Transport.Dial(addr, opts...)
	if err != nil {
		return nil, err
	}
	tr.open.Add(1)
	tr.dials.Add(1)
	return &countedConnection{Client: c, owner: tr}, nil
}

func (c *countedConnection) Close() error {
	err := c.Client.Close()
	if err == nil {
		c.once.Do(func() { c.owner.open.Add(-1) })
	}
	return err
}

// Keep the same service, proxy and pool alive across all three checkpoints.
// Snapshot before cleanup so retained request state stays visible to pprof.
func TestOrdersRetention(t *testing.T) {
	orders := baselineOrders(t)
	c := orders.(*_OrdersRemoteProxy).client
	tr := &countingTransport{Transport: c.Options().Transport}
	if err := c.Init(client.Transport(tr)); err != nil {
		t.Fatal(err)
	}
	workers := runtime.GOMAXPROCS(0)
	var timeouts atomic.Int64
	var aborted atomic.Bool
	previous := 0
	for _, count := range []int{40000, 80000, 160000} {
		var wg sync.WaitGroup
		for worker := range workers {
			wg.Go(func() {
				for i := previous + worker; i < count; i += workers {
					order, err := orders.Get(context.Background(), "order-1")
					if err != nil || order.ID != "order-1" || order.Status != "accepted" {
						t.Errorf("Get %d: %+v, %v", i, order, err)
						// Keep the run failed. A 408 can replace a pooled connection.
						// Record later checkpoints too, without retrying the call.
						if err != nil && microerrors.FromError(err).Code == 408 && timeouts.Add(1) <= 5 {
							continue
						}
						aborted.Store(true)
						return
					}
				}
			})
		}
		wg.Wait()
		if aborted.Load() {
			return
		}
		previous = count
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		t.Logf("calls=%d heap_bytes=%d open=%d dials=%d goroutines=%d timeouts=%d", count, stats.HeapAlloc, tr.open.Load(), tr.dials.Load(), runtime.NumGoroutine(), timeouts.Load())
		if prefix := os.Getenv("WEGO_HEAP_PREFIX"); prefix != "" {
			f, err := os.Create(fmt.Sprintf("%s-%d.mem", prefix, count))
			if err != nil {
				t.Fatal(err)
			}
			err = pprof.WriteHeapProfile(f)
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("heap profile: write=%v close=%v", err, closeErr)
			}
		}
		runtime.KeepAlive(orders)
	}
}
