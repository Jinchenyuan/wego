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
	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
	"github.com/Jinchenyuan/wego/remote"
	"github.com/Jinchenyuan/wego/telemetry"
	"github.com/Jinchenyuan/wego/transport/micro"
	goMicro "go-micro.dev/v5"
	"go-micro.dev/v5/client"
	microerrors "go-micro.dev/v5/errors"
	"go-micro.dev/v5/registry"
	"go-micro.dev/v5/selector"
	"go-micro.dev/v5/server"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func startMesa(t *testing.T, m *wego.Mesa) {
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

func ordersMesas(t *testing.T, endpoint string) func(string) *wego.Mesa {
	var reg registry.Registry
	if endpoint == "" {
		reg = registry.NewMemoryRegistry()
	}
	return func(name string) *wego.Mesa {
		t.Helper()
		scheme := micro.ServiceScheme{Name: name}
		var opts []wego.Options
		if endpoint != "" {
			opts = []wego.Options{wego.WithServiceScheme(scheme), wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})}
		} else {
			runtime, err := telemetry.New(t.Context(), telemetry.Config{})
			if err != nil {
				t.Fatal(err)
			}
			opts = []wego.Options{wego.WithServers(micro.NewMicroServer(micro.WithRegistry(reg), micro.WithServiceScheme(scheme), micro.WithTelemetry(runtime)))}
		}
		m, err := wego.New(opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := m.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		})
		return m
	}
}

func testOrders(t *testing.T, endpoint string) {
	newMesa := ordersMesas(t, endpoint)
	server, caller := newMesa("orders"), newMesa("gateway")
	if err := RegisterOrdersRemote(server, OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterOrdersRemote(server, OrdersService{}); err == nil || !strings.Contains(err.Error(), "OrdersRemoteHandler") {
		t.Fatalf("duplicate: %v", err)
	}
	orders, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	startMesa(t, server)
	startMesa(t, caller)
	for _, m := range []*wego.Mesa{server, caller} {
		if health := m.Readiness(t.Context()); !health.OK || !health.Checks["rpc"].OK {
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
	caller := newMesa("gateway")
	startMesa(t, caller)
	orders, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	c, err := caller.RemoteClient()
	if err != nil {
		t.Fatal(err)
	}
	sel := c.Options().Selector
	// Poll discovery only. Never retry the business call. v5.19.1 can rate
	// limit refreshes for five seconds following an empty registry lookup.
	waitForProvider := func(want bool) {
		t.Helper()
		until := time.Now().Add(8 * time.Second)
		for {
			_, err := sel.Select("orders")
			if (want && err == nil) || (!want && errors.Is(err, selector.ErrNotFound)) {
				return
			}
			if (err != nil && !errors.Is(err, selector.ErrNotFound)) || time.Now().After(until) {
				t.Fatalf("expected provider available=%v, select: %v", want, err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if _, err := sel.Select("orders"); !errors.Is(err, selector.ErrNotFound) {
		t.Fatalf("expected an empty registry, got %v", err)
	}
	for _, id := range []string{"initial", "replacement"} {
		m := newMesa("orders")
		if err := RegisterOrdersRemote(m, OrdersService{}); err != nil {
			t.Fatal(err)
		}
		startMesa(t, m)
		waitForProvider(true)
		if got, err := orders.Get(t.Context(), id); err != nil || got.ID != id {
			t.Fatalf("Get(%q): %+v, %v", id, got, err)
		}
		if err := m.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		waitForProvider(false)
	}
}

type provider struct{ c client.Client }

func (p provider) RemoteClient() (client.Client, error) { return p.c, nil }

// Keep the same loopback transport and memory registry as the original benchmark.
func benchmarkClient(t testing.TB) OrdersRemote {
	t.Helper()
	reg := registry.NewMemoryRegistry()
	sel := selector.NewSelector(selector.Registry(reg))
	t.Cleanup(func() { _ = sel.Close() })
	service := goMicro.New("orders", goMicro.Address("127.0.0.1:0"), goMicro.Selector(sel), goMicro.Registry(reg))
	if err := service.Handle(&OrdersRemoteHandler{impl: OrdersService{}}); err != nil {
		t.Fatal(err)
	}
	if err := detail.RegisterDetails(nativeRegistrar{service}, detailedOrders{}); err != nil {
		t.Fatal(err)
	}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Stop() })
	orders, err := NewOrdersRemote(provider{service.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return orders
}

func wegoOrders(t testing.TB, impl OrdersRemote, extra ...micro.Options) OrdersRemote {
	t.Helper()
	opts := []micro.Options{micro.WithRegistry(registry.NewMemoryRegistry()),
		micro.WithServiceScheme(micro.ServiceScheme{Name: "orders"})}
	s := micro.NewMicroServer(append(opts, extra...)...)
	t.Cleanup(func() {
		if err := s.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := s.RegisterHandler(func(svc goMicro.Service) error {
		return svc.Server().Init(server.Address("127.0.0.1:0"))
	}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterOrdersRemote(s, impl); err != nil {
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
	return orders
}

func BenchmarkOrdersNative(b *testing.B) {
	if os.Getenv("WEGO_BENCH_NATIVE") != "1" {
		b.Skip("set WEGO_BENCH_NATIVE=1 to reproduce the phase 2.1 baseline")
	}
	benchmarkOrders(b, benchmarkClient(b))
}

func BenchmarkOrders(b *testing.B) {
	benchmarkOrders(b, wegoOrders(b, OrdersService{}))
}

// Include the disabled telemetry runtime installed by Mesa in production.
func BenchmarkOrdersTracingDisabled(b *testing.B) {
	rt, err := telemetry.New(b.Context(), telemetry.Config{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = rt.Shutdown(context.Background()) })
	orders := wegoOrders(b, OrdersService{}, micro.WithTelemetry(rt))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := orders.Get(context.Background(), "order-1"); err != nil {
			b.Fatal(err)
		}
	}
}

type ordersWorkload struct {
	name string
	call func() error
}

func serialWorkloads(orders OrdersRemote) []ordersWorkload {
	ctx := context.Background()
	small := Order{ID: "order-1", Status: "accepted"}
	large := Order{ID: strings.Repeat("a", 64<<10), Status: "accepted"}
	multi := detailedOrder()
	unique := detailedOrder()
	for i := range unique.Items {
		unique.Items[i].Name = fmt.Sprintf("订单商品编号%05d，限时配送", i)
	}
	details, initErr := detailsClient(orders)
	preview := func(v DetailedOrder) func() error {
		return func() error {
			if initErr != nil {
				return initErr
			}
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

func benchmarkOrders(b *testing.B, orders OrdersRemote) {
	for _, tc := range serialWorkloads(orders) {
		if !b.Run(tc.name, func(b *testing.B) {
			startCPU, startGC := gcWork()
			for b.Loop() {
				if err := tc.call(); err != nil {
					b.Fatal(err)
				}
			}
			endCPU, endGC := gcWork()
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
		want := client.DefaultConnectionTimeout
		if budget > 0 {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, budget)
			defer stop()
			want = min(want, budget)
		}
		if _, err := orders.Get(ctx, "fast"); err != nil {
			t.Fatal(err)
		}
		if got := <-impl.budgets; got <= 0 || got > want || got < want/2 {
			t.Errorf("caller budget %v: handler got %v, want up to %v", budget, got, want)
		}
	}
	short, stop := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer stop()
	if _, err := orders.Get(short, "slow"); err == nil {
		t.Fatal("slow call unexpectedly succeeded")
	} else if microerrors.FromError(err).Code != 408 {
		var public *remote.Error
		if !errors.As(err, &public) || public.Code != "deadline_exceeded" {
			t.Fatalf("unexpected timeout error: %v", err)
		}
	}
	select {
	case err := <-impl.finished:
		if !errors.Is(err, context.DeadlineExceeded) || len(impl.budgets) != 1 {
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
	first, second := newMesa("orders-pair"), newMesa("orders-pair")
	startMesa(t, first)
	startMesa(t, second)
	c, err := newMesa("observer").RemoteClient()
	if err != nil {
		t.Fatal(err)
	}
	reg := c.Options().Registry
	check := func(n int) {
		t.Helper()
		versions, err := reg.GetService("orders-pair")
		if n == 0 && errors.Is(err, registry.ErrNotFound) {
			return
		}
		if err != nil || len(versions) != 1 || len(versions[0].Nodes) != n {
			t.Fatalf("want %d nodes: %v, %v", n, versions, err)
		}
	}
	check(2)
	if err := first.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := second.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(0)
}

// A watch created directly against the registry is independent of the
// selector. It must terminate when Mesa closes the underlying client.
func TestOrdersEtcdLifecycle(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			m := ordersMesas(t, endpoint)("lifecycle")
			startMesa(t, m)
			c, err := m.RemoteClient()
			if err != nil {
				t.Fatal(err)
			}
			w, err := c.Options().Registry.Watch(registry.WatchService("lifecycle-unused"))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Stop()
			done := make(chan error, 1)
			go func() { _, err := w.Next(); done <- err }()
			if err := m.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("unexpected service event")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("registry watch still active after shutdown")
			}
		})
	}
}
