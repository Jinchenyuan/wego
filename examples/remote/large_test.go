package remoteexample

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
)

type DetailedOrder = detail.DetailedOrder
type OrderItem = detail.OrderItem
type DetailedRequest = detail.DetailsPreviewRequest
type DetailedResponse = detail.DetailsPreviewResponse

type detailedOrders struct{}

func (detailedOrders) Preview(_ context.Context, order DetailedOrder) (DetailedOrder, error) {
	return order, nil
}

func detailedOrder() DetailedOrder {
	v := DetailedOrder{ID: "order-1", Status: "accepted", Items: make([]OrderItem, 512)}
	for i := range v.Items {
		v.Items[i] = OrderItem{
			SKU: fmt.Sprintf("SKU-%05d", i), Name: strings.Repeat("item", 11),
			Quantity: i%10 + 1, Cents: 1000 + i, Available: i%3 != 0,
		}
	}
	return v
}

func TestDetailedOrder(t *testing.T) {
	orders := wegoOrders(t, OrdersService{}).details
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			want := detailedOrder()
			want.ID = fmt.Sprintf("order-%d", i)
			want.Items[i].Name = "带引号\"、转义\n和 <&>"
			got, err := orders.Preview(t.Context(), want)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("order %s mismatch, got %s, %d items, error %v", want.ID, got.ID, len(got.Items), err)
			}
		})
	}
	wg.Wait()
}

func TestOrdersLargeRetention(t *testing.T) {
	orders := baselineOrders(t)
	limit := 4000
	if os.Getenv("WEGO_RPC_LONG_HEAP") == "1" {
		limit = 32000
	}
	for _, tc := range serialWorkloads(orders) {
		if tc.name != "Large" && tc.name != "Multi" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			next := 1000
			for i := 1; i <= limit; i++ {
				if err := tc.call(); err != nil {
					t.Fatal(err)
				}
				if i != next {
					continue
				}
				next *= 2
				runtime.GC()
				runtime.GC()
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				t.Logf("calls=%d heap_bytes=%d goroutines=%d", i, stats.HeapAlloc, runtime.NumGoroutine())
			}
			runtime.KeepAlive(tc)
		})
	}
}

// These are isolated operations on the same pair of JSON frames. They
// exclude TCP, header parsing, connection setup and buffer pools.
func benchmarkFrameCosts[Req, Rsp any](b *testing.B, req Req, rsp Rsp) {
	frame := func(v any) []byte {
		data, err := json.Marshal(v)
		if err != nil {
			b.Fatal(err)
		}
		return append(data, '\n')
	}
	in, out := frame(req), frame(rsp)
	b.Run("Unmarshal", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var x Req
			var y Rsp
			if err := json.Unmarshal(in, &x); err != nil {
				b.Fatal(err)
			}
			if err := json.Unmarshal(out, &y); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ReadAll", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, p := range [][]byte{in, out} {
				if _, err := io.ReadAll(bytes.NewReader(p)); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	b.Run("BufferCopy", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			// One write buffer and one read buffer for each direction.
			for _, p := range [][]byte{in, out} {
				var send, recv bytes.Buffer
				send.Write(p)
				recv.Write(send.Bytes())
			}
		}
	})
}

func TestGeneratedJSONStress(t *testing.T) {
	if os.Getenv("WEGO_RPC_STRESS") != "1" {
		t.Skip("set WEGO_RPC_STRESS=1 to exercise the generated codec")
	}
	c := wegoOrders(t, OrdersService{}).details
	const workers, count = 8, 1000
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			v := detailedOrder()
			for i := range count {
				v.ID = fmt.Sprintf("order-%d-%d", worker, i)
				v.Items[0].Quantity = -i
				v.Items[511].Name = "中文商品" + v.ID
				if i%10 == 0 {
					v.Items[511].Name += "\n<&>"
				}
				got, err := c.Preview(t.Context(), v)
				if err != nil || got.ID != v.ID || got.Status != v.Status || !slices.Equal(got.Items, v.Items) {
					t.Errorf("mismatch on %s: %v", v.ID, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if !t.Failed() {
		t.Logf("%d workers, %d generated calls", workers, workers*count)
	}
}
