package remoteexample

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/examples/remote/internal/bench"
	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
	"github.com/Jinchenyuan/wego/remote"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func startMesa(t testing.TB, m *wego.Mesa) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Mesa shutdown timed out")
		}
	})
	timeout := time.After(10 * time.Second)
	for m.State() != wego.StateRunning {
		select {
		case err := <-done:
			t.Fatalf("Mesa exited during startup: %v", err)
		case <-timeout:
			t.Fatal("Mesa startup timed out")
		case <-time.After(time.Millisecond):
		}
	}
}

func ordersMesas(t *testing.T, endpoint string) func() *wego.Mesa {
	var reg discovery.Memory
	store := wego.WithWegoRPCRegistry(&reg)
	if endpoint != "" {
		store = wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})
	}
	return func() *wego.Mesa {
		return rpcMesa(t, store)
	}
}

func waitInstances(t *testing.T, caller *wego.Mesa, n int) {
	t.Helper()
	client, err := caller.RPCClient()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		nodes, err := client.(*direct.ServiceClient).Instances(ctx, "orders")
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) == n {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("want %d instances, got %v", n, nodes)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func testOrders(t *testing.T, endpoint string) {
	newMesa := ordersMesas(t, endpoint)
	server, caller := newMesa(), newMesa()
	if err := RegisterOrdersRemote(server, OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterOrdersRemote(server, OrdersService{}); !errors.Is(err, rpc.ErrRegistration) {
		t.Fatalf("duplicate: %v", err)
	}
	orders, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	startMesa(t, server)
	startMesa(t, caller)
	for _, m := range []*wego.Mesa{server, caller} {
		if health := m.Readiness(t.Context()); !health.OK || health.Checks["rpc"].OK != (m == server) {
			t.Fatalf("RPC registration: %+v", health)
		}
	}
	if err := RegisterOrdersRemote(server, OrdersService{}); !errors.Is(err, wego.ErrRuntimeStarted) {
		t.Fatalf("late registration: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	order, err := orders.Get(ctx, "order-1")
	if err != nil || order.ID != "order-1" || order.Status != "accepted" {
		t.Fatalf("Get: %+v, %v", order, err)
	}
	if out, err := orders.Preview(ctx, order); err != nil || out != order {
		t.Fatalf("Preview: %+v, %v", out, err)
	}
	if err := orders.Cancel(ctx, order.ID); err != nil {
		t.Fatal(err)
	}
	var public *remote.Error
	if err := orders.Cancel(ctx, ""); !errors.As(err, &public) || public.Code != "invalid_argument" {
		t.Fatalf("Cancel: %v", err)
	}
	cancel()
	if _, err := orders.Get(ctx, "1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}

func TestOrdersThroughMesa(t *testing.T) { testOrders(t, "") }
func TestOrdersEtcd(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	testOrders(t, endpoint)
}

func TestOrdersEtcdRecovery(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	newMesa := ordersMesas(t, endpoint)
	caller := newMesa()
	startMesa(t, caller)
	orders, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	waitInstances(t, caller, 0)
	for _, id := range []string{"initial", "replacement"} {
		m := newMesa()
		if err := RegisterOrdersRemote(m, OrdersService{}); err != nil {
			t.Fatal(err)
		}
		startMesa(t, m)
		waitInstances(t, caller, 1)
		if got, err := orders.Get(t.Context(), id); err != nil || got.ID != id {
			t.Fatalf("Get(%q): %+v, %v", id, got, err)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		waitInstances(t, caller, 0)
	}
}

type ordersClients struct {
	OrdersRemote
	details detail.Details
}

func wegoOrders(t testing.TB, impl OrdersRemote) ordersClients {
	t.Helper()
	m := rpcMesa(t, wego.WithWegoRPCRegistry(&discovery.Memory{}))
	if err := RegisterOrdersRemote(m, impl); err != nil {
		t.Fatal(err)
	}
	if err := detail.RegisterDetails(m, detailedOrders{}); err != nil {
		t.Fatal(err)
	}
	startMesa(t, m)
	orders, err := NewOrdersRemote(m)
	if err != nil {
		t.Fatal(err)
	}
	details, err := detail.NewDetails(m)
	if err != nil {
		t.Fatal(err)
	}
	return ordersClients{orders, details}
}

func BenchmarkOrders(b *testing.B) {
	benchmarkOrders(b, wegoOrders(b, OrdersService{}))
}

type ordersWorkload struct {
	name string
	call func() error
}

func serialWorkloads(orders ordersClients) []ordersWorkload {
	details := orders.details
	ctx := context.Background()
	small := Order{ID: "order-1", Status: "accepted"}
	large := Order{ID: strings.Repeat("a", 64<<10), Status: "accepted"}
	multi := detailedOrder()
	unique := detailedOrder()
	for i := range unique.Items {
		unique.Items[i].Name = fmt.Sprintf("订单商品编号%05d，限时配送", i)
	}
	preview := func(v DetailedOrder) func() error {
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

func benchmarkOrders(b *testing.B, orders ordersClients) {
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

type deadlineOrders struct {
	OrdersService
	budgets  chan time.Duration
	finished chan error
}

func (s *deadlineOrders) Get(ctx context.Context, id string) (Order, error) {
	d, ok := ctx.Deadline()
	if !ok {
		return Order{}, errors.New("missing server deadline")
	}
	s.budgets <- time.Until(d)
	if id == "slow" {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		s.finished <- ctx.Err()
		return Order{}, ctx.Err()
	}
	return s.OrdersService.Get(ctx, id)
}

func TestOrdersDeadline(t *testing.T) {
	impl := &deadlineOrders{budgets: make(chan time.Duration, 8), finished: make(chan error, 1)}
	orders := wegoOrders(t, impl)
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	if _, err := orders.Get(expired, "expired"); !errors.Is(err, context.DeadlineExceeded) || len(impl.budgets) != 0 {
		t.Fatalf("expired call: %v", err)
	}
	for _, budget := range []time.Duration{0, 500 * time.Millisecond, 8 * time.Second, 0} {
		ctx := t.Context()
		want := 5 * time.Second
		if budget > 0 {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, budget)
			defer stop()
			want = min(want, budget)
		}
		if _, err := orders.Get(ctx, "fast"); err != nil {
			t.Fatal(err)
		}
		if got := <-impl.budgets; got <= 0 || got > want+time.Millisecond || got < want/2 {
			t.Errorf("caller budget %v: handler got %v, want up to %v", budget, got, want)
		}
	}
	short, stop := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer stop()
	if _, err := orders.Get(short, "slow"); err == nil {
		t.Fatal("slow call unexpectedly succeeded")
	} else if direct.Status(err) != "deadline_exceeded" {
		t.Fatalf("unexpected timeout error: %v", err)
	}
	select {
	case err := <-impl.finished:
		if (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled)) || len(impl.budgets) != 1 {
			t.Fatalf("slow call: handler error %v, dispatched %d times", err, len(impl.budgets))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow handler did not exit")
	}
}

func TestOrdersEtcdSameName(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	newMesa := ordersMesas(t, endpoint)
	first, second := newMesa(), newMesa()
	for _, m := range []*wego.Mesa{first, second} {
		if err := RegisterOrdersRemote(m, OrdersService{}); err != nil {
			t.Fatal(err)
		}
		startMesa(t, m)
	}
	observer := newMesa()
	waitInstances(t, observer, 2)
	if err := first.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitInstances(t, observer, 1)
	if err := second.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitInstances(t, observer, 0)
}

func TestOrdersEtcdLifecycle(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			m := ordersMesas(t, endpoint)()
			startMesa(t, m)
			c, err := m.RPCClient()
			if err != nil {
				t.Fatal(err)
			}
			waitInstances(t, m, 0)
			if err := m.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := c.(*direct.ServiceClient).Instances(t.Context(), "orders"); !errors.Is(err, direct.ErrClosed) {
				t.Fatal(err)
			}
		})
	}
}
