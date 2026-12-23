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
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
	"github.com/Jinchenyuan/wego/transport/micro"
	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/client"
	microjson "go-micro.dev/v5/codec/json"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/server"
)

type DetailedOrder = detail.DetailedOrder
type OrderItem = detail.OrderItem
type DetailedRequest = detail.DetailsPreviewRequest
type DetailedResponse = detail.DetailsPreviewResponse

type detailedOrders struct{}

func (detailedOrders) Preview(_ context.Context, order DetailedOrder) (DetailedOrder, error) {
	return order, nil
}

type nativeRegistrar struct{ goMicro.Service }

func (s nativeRegistrar) RegisterRemote(handler any) error { return s.Handle(handler) }

func detailsClient(orders OrdersRemote) (detail.Details, error) {
	return detail.NewDetails(provider{orders.(*_OrdersRemoteProxy).client})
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
	orders, err := detailsClient(wegoOrders(t, OrdersService{}))
	if err != nil {
		t.Fatal(err)
	}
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

// GC CPU time excludes marking on otherwise idle processors. Read outside
// the timed loop and normalize process-wide deltas by completed calls.
func gcWork() (float64, uint64) {
	s := []metrics.Sample{
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/gc/mark/idle:cpu-seconds"},
		{Name: "/gc/cycles/automatic:gc-cycles"},
	}
	metrics.Read(s)
	return s[0].Value.Float64() - s[1].Value.Float64(), s[2].Value.Uint64()
}

func TestOrdersLargeRetention(t *testing.T) {
	orders := baselineOrders(t)
	c := orders.(*_OrdersRemoteProxy).client
	tr := &countingTransport{Transport: c.Options().Transport}
	if err := c.Init(client.Transport(tr)); err != nil {
		t.Fatal(err)
	}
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
				t.Logf("calls=%d heap_bytes=%d open=%d dials=%d goroutines=%d", i, stats.HeapAlloc, tr.open.Load(), tr.dials.Load(), runtime.NumGoroutine())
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

// Swap one peer back to the original go-micro JSON codec. Exercise both
// directions with a generated proxy, alternating sizes on a pooled connection.
func TestOrdersLargeInterop(t *testing.T) {
	for _, mode := range []string{"native-client", "native-server", "wego"} {
		t.Run(mode, func(t *testing.T) {
			s := micro.NewMicroServer(micro.WithRegistry(registry.NewMemoryRegistry()),
				micro.WithServiceScheme(micro.ServiceScheme{Name: "orders"}))
			t.Cleanup(func() {
				if err := s.Stop(context.Background()); err != nil {
					t.Error(err)
				}
			})
			if err := s.RegisterHandler(func(svc goMicro.Service) error {
				opts := []server.Option{server.Address("127.0.0.1:0")}
				if mode == "native-client" {
					if err := svc.Client().Init(client.Codec("application/json", microjson.NewCodec)); err != nil {
						return err
					}
				}
				if mode == "native-server" {
					opts = append(opts, server.Codec("application/json", microjson.NewCodec))
				}
				return svc.Server().Init(opts...)
			}); err != nil {
				t.Fatal(err)
			}
			if err := RegisterOrdersRemote(s, OrdersService{}); err != nil {
				t.Fatal(err)
			}
			if err := detail.RegisterDetails(s, detailedOrders{}); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			orders, err := NewOrdersRemote(s)
			if err != nil {
				t.Fatal(err)
			}
			details, err := detail.NewDetails(s)
			if err != nil {
				t.Fatal(err)
			}
			wantDetail := detailedOrder()
			for _, name := range []string{"中文商品", "escaped \"<&>\n", "plain"} {
				wantDetail.Items[511].Name = name
				got, err := details.Preview(t.Context(), wantDetail)
				if err != nil || !reflect.DeepEqual(got, wantDetail) {
					t.Fatalf("details %q: %v", name, err)
				}
			}
			for _, id := range []string{"small", strings.Repeat("a", 64<<10), "again", strings.Repeat("文\n<&>", 4096), "last"} {
				want := Order{ID: id, Status: "accepted"}
				got, err := orders.Preview(t.Context(), want)
				if err != nil || got != want {
					t.Fatalf("round trip of %d bytes gave %d bytes, err %v", len(id), len(got.ID), err)
				}
			}
		})
	}
}

func TestGeneratedJSONStress(t *testing.T) {
	if os.Getenv("WEGO_RPC_STRESS") != "1" {
		t.Skip("set WEGO_RPC_STRESS=1 to exercise the generated codec")
	}
	c, err := detailsClient(wegoOrders(t, OrdersService{}))
	if err != nil {
		t.Fatal(err)
	}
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
