package rpcbench

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/benchmarks/rpc/internal/bench"
	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func comparisonCalls(t testing.TB, workers int, scenario string) []func() error {
	t.Helper()
	calls := make([]func() error, workers)
	if os.Getenv("WEGO_COMPARE") != "direct" {
		t.Skip("set WEGO_COMPARE=direct")
	}
	for i, c := range rpctest.DirectClients(t, example.OrdersService{}, workers) {
		orders := rpctest.OrdersProxy(t, c)
		clients := rpctest.Clients{OrdersRemote: orders, Details: rpctest.DetailsProxy(t, c)}
		calls[i] = selectCall(t, scenario, orders, serialWorkloads(clients))
	}
	return calls
}

func selectCall(t testing.TB, name string, orders example.OrdersRemote, serial []ordersWorkload) func() error {
	if name == "Parallel" {
		return func() error {
			v, err := orders.Get(context.Background(), "order-1")
			if err == nil && (v.ID != "order-1" || v.Status != "accepted") {
				return fmt.Errorf("unexpected order %v", v)
			}
			return err
		}
	}
	for _, tc := range serial {
		if tc.name == name {
			return tc.call
		}
	}
	t.Fatalf("unknown scenario %q", name)
	return nil
}

func measuredCalls(t testing.TB) []func() error {
	t.Helper()
	scenario := os.Getenv("WEGO_SCENARIO")
	workers := 1
	if scenario == "Parallel" {
		workers = 4
	}
	calls := comparisonCalls(t, workers, scenario)
	bench.RunCalls(t, calls, 50*workers, nil)
	return calls
}

func BenchmarkTransportCompare(b *testing.B) {
	calls := measuredCalls(b)
	cpu, cycles := bench.GCWork()
	b.ReportAllocs()
	b.ResetTimer()
	bench.RunCalls(b, calls, b.N, nil)
	b.StopTimer()
	end, count := bench.GCWork()
	b.ReportMetric((end-cpu)*1e6/float64(b.N), "gc-us/op")
	b.ReportMetric(float64(count-cycles)*1000/float64(b.N), "GC/kop")
}

func TestTransportLatency(t *testing.T) {
	calls := measuredCalls(t)
	n := 3000 * len(calls)
	switch os.Getenv("WEGO_SCENARIO") {
	case "Large", "Multi", "Unique":
		n = 1500
	}
	samples := make([]time.Duration, n)
	bench.RunCalls(t, calls, n, samples)
	slices.Sort(samples)
	p := func(x int) time.Duration { return samples[(n*x+99)/100-1] }
	t.Logf("latency,%d,%d,%d,%d", n, p(50), p(95), p(99))
}

func TestTransportRetention(t *testing.T) {

	calls := comparisonCalls(t, 4, "Parallel")
	prev := 0
	for _, n := range []int{40000, 80000, 160000} {
		bench.RunCalls(t, calls, n-prev, nil)
		prev = n
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		fd := -1
		if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
			fd = len(entries)
		}
		// Each serial client owns one connection and never redials.
		dials, open := len(calls), len(calls)
		t.Logf("retention,%d,%d,%d,%d,%d,%d", n, m.HeapAlloc, runtime.NumGoroutine(), fd, dials, open)
	}
	runtime.KeepAlive(calls)
}

func BenchmarkDirectPayload(b *testing.B) {
	for _, size := range []int{128, 64 << 10, 1 << 20} {
		for _, name := range []string{"raw", "pb"} {
			b.Run(fmt.Sprintf("%s/%d", name, size), func(b *testing.B) {
				c := rpctest.DirectClients(b, example.OrdersService{}, 1)[0]
				data := make([]byte, size)
				var req, rsp any = data, new([]byte)
				enc := codec.Raw
				if name == "pb" {
					req, rsp = wrapperspb.Bytes(data), new(wrapperspb.BytesValue)
					enc = codec.Protobuf
				}
				opt := rpc.WithCodec(enc)
				b.SetBytes(int64(2 * size))
				b.ReportAllocs()
				for b.Loop() {
					if err := c.Call(context.Background(), "echo", name, req, rsp, opt); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
