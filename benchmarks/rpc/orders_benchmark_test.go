package rpcbench

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/benchmarks/rpc/internal/bench"
	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/internal/rpctest/detail"
)

func BenchmarkOrders(b *testing.B) {
	benchmarkOrders(b, rpctest.NewClients(b, example.OrdersService{}))
}

type ordersWorkload struct {
	name string
	call func() error
}

func serialWorkloads(orders rpctest.Clients) []ordersWorkload {
	details := orders.Details
	ctx := context.Background()
	small := example.Order{ID: "order-1", Status: "accepted"}
	large := example.Order{ID: strings.Repeat("a", 64<<10), Status: "accepted"}
	multi := rpctest.NewDetailedOrder()
	unique := rpctest.NewDetailedOrder()
	for i := range unique.Items {
		unique.Items[i].Name = fmt.Sprintf("订单商品编号%05d，限时配送", i)
	}
	preview := func(v detail.DetailedOrder) func() error {
		return func() error {
			_, err := details.Preview(ctx, v)
			return err
		}
	}
	return []ordersWorkload{
		{"Simple", func() error { return orders.Cancel(ctx, small.ID) }},
		{"Struct", func() error { _, err := orders.Preview(ctx, small); return err }},
		{"Large", func() error { _, err := orders.Preview(ctx, large); return err }},
		{"Multi", preview(multi)},
		{"Unique", preview(unique)},
	}
}

func benchmarkOrders(b *testing.B, orders rpctest.Clients) {
	for _, tc := range serialWorkloads(orders) {
		if !b.Run(tc.name, func(b *testing.B) {
			startCPU, startGC := bench.GCWork()
			for b.Loop() {
				if err := tc.call(); err != nil {
					b.Fatal(err)
				}
			}
			endCPU, endGC := bench.GCWork()
			b.ReportMetric((endCPU-startCPU)*1e6/float64(b.N), "gc-us/op")
			b.ReportMetric(float64(endGC-startGC)*1000/float64(b.N), "GC/kop")
		}) {
			b.Fatalf("%s RPC benchmark failed", tc.name)
		}
	}
	// Propagate failures even when a later benchmark repetition fails.
	ctx := context.Background()
	if !b.Run("Parallel", func(b *testing.B) {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := orders.Get(ctx, "order-1"); err != nil {
					b.Error(err)
					return
				}
			}
		})
	}) {
		b.Fatal("parallel RPC benchmark failed")
	}
}
