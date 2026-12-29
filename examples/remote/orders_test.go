package remoteexample_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func ordersMesas(t *testing.T, endpoint string) func() *wego.Mesa {
	var reg discovery.Memory
	store := wego.WithWegoRPCRegistry(&reg)
	if endpoint != "" {
		store = wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})
	}
	return func() *wego.Mesa {
		return rpctest.NewMesa(t, store)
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
	if err := example.RegisterOrdersRemote(server, example.OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := example.RegisterOrdersRemote(server, example.OrdersService{}); !errors.Is(err, rpc.ErrRegistration) {
		t.Fatalf("duplicate: %v", err)
	}
	orders, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, server)
	rpctest.StartMesa(t, caller)
	for _, m := range []*wego.Mesa{server, caller} {
		if health := m.Readiness(t.Context()); !health.OK || health.Checks["rpc"].OK != (m == server) {
			t.Fatalf("RPC registration: %+v", health)
		}
	}
	if err := example.RegisterOrdersRemote(server, example.OrdersService{}); !errors.Is(err, wego.ErrRuntimeStarted) {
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
	var public *rpc.Error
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
	rpctest.StartMesa(t, caller)
	orders, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	waitInstances(t, caller, 0)
	for _, id := range []string{"initial", "replacement"} {
		m := newMesa()
		if err := example.RegisterOrdersRemote(m, example.OrdersService{}); err != nil {
			t.Fatal(err)
		}
		rpctest.StartMesa(t, m)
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

type deadlineOrders struct {
	example.OrdersService
	budgets  chan time.Duration
	finished chan error
}

func (s *deadlineOrders) Get(ctx context.Context, id string) (example.Order, error) {
	d, ok := ctx.Deadline()
	if !ok {
		return example.Order{}, errors.New("missing server deadline")
	}
	s.budgets <- time.Until(d)
	if id == "slow" {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		s.finished <- ctx.Err()
		return example.Order{}, ctx.Err()
	}
	return s.OrdersService.Get(ctx, id)
}

func TestOrdersDeadline(t *testing.T) {
	impl := &deadlineOrders{budgets: make(chan time.Duration, 8), finished: make(chan error, 1)}
	orders := rpctest.NewClients(t, impl)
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
		if err := example.RegisterOrdersRemote(m, example.OrdersService{}); err != nil {
			t.Fatal(err)
		}
		rpctest.StartMesa(t, m)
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
			rpctest.StartMesa(t, m)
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
