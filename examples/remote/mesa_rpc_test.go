package remoteexample_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
	"github.com/Jinchenyuan/wego/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestMesaUnifiedNative(t *testing.T) {
	var reg discovery.Memory
	options := []wego.Options{wego.WithWegoRPCRegistry(&reg)}
	provider := rpctest.NewMesa(t, append(options, wego.WithServiceScheme(wego.ServiceScheme{InstanceID: "orders-one"}))...)
	caller := rpctest.NewMesa(t, append(options, wego.WithWegoRPCOptions(direct.WithSelector(selector.ByID())))...)
	if err := example.RegisterOrdersRemote(provider, example.OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := example.RegisterOrdersRemote(provider, example.OrdersService{}); !errors.Is(err, rpc.ErrRegistration) {
		t.Fatal(err)
	}
	proxy, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, provider)
	rpctest.StartMesa(t, caller)
	if caller.GetServerByType(transport.WEGO_RPC).(interface{ Addr() net.Addr }).Addr() != nil {
		t.Fatal("caller opened a listener")
	}
	if err := example.RegisterOrdersRemote(provider, example.OrdersService{}); !errors.Is(err, wego.ErrRuntimeStarted) {
		t.Fatal(err)
	}
	if _, err := proxy.Get(t.Context(), "x"); !errors.Is(err, selector.ErrMissingTarget) {
		t.Fatal(err)
	}
	ctx := selector.WithTarget(t.Context(), "orders-one")
	if got, err := proxy.Get(ctx, "one"); err != nil || got.ID != "one" {
		t.Fatal(got, err)
	}
	var app *rpc.Error
	if err := proxy.Cancel(ctx, ""); !errors.As(err, &app) || app.Code != "invalid_argument" {
		t.Fatal(err)
	}
	// The standalone native proxy and default generator share the wire format.
	c, err := caller.RPCClient()
	if err != nil {
		t.Fatal(err)
	}
	standalone, err := example.NewOrdersRemoteRPC(c)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := standalone.Get(ctx, "two"); err != nil || got.ID != "two" {
		t.Fatal(got, err)
	}
	for side, m := range map[string]*wego.Mesa{"client": caller, "server": provider} {
		w := httptest.NewRecorder()
		m.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if !strings.Contains(w.Body.String(), `wego_rpc_`+side+`_requests_total{method="OrdersRemoteHandler.Cancel",service="orders",status="application_error"} 1`) {
			t.Fatal(w.Body.String())
		}
	}
	if err := caller.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.Get(ctx, "later"); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := example.NewOrdersRemote(caller); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
}

func TestMesaMultipleServices(t *testing.T) {
	var reg discovery.Memory
	opt := wego.WithWegoRPCRegistry(&reg)
	exerciseServices(t, rpctest.NewMesa(t, opt), rpctest.NewMesa(t, opt))
}

func exerciseServices(t *testing.T, provider, caller *wego.Mesa) {
	t.Helper()
	ctx := t.Context()
	if err := example.RegisterOrdersRemote(provider, example.OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := example.RegisterShippingRemote(provider, rpctest.ShippingService{}); err != nil {
		t.Fatal(err)
	}
	orders, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	shipping, err := example.NewShippingRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, provider)
	rpctest.StartMesa(t, caller)
	if ready := provider.Readiness(ctx); !ready.OK || !ready.Checks["rpc"].OK {
		t.Fatal(ready)
	}
	if got, err := orders.Get(ctx, "order"); err != nil || got.ID != "order" {
		t.Fatal(got, err)
	}
	if got, err := shipping.Track(ctx, wrapperspb.String("id")); err != nil || got.Value != "tracking-id" {
		t.Fatal(got, err)
	}
	raw := []byte{1, 2, 0, 255}
	if got, err := shipping.Label(ctx, raw); err != nil || !bytes.Equal(got, raw) {
		t.Fatal(got, err)
	}
	native, err := caller.RPCClient()
	if err != nil {
		t.Fatal(err)
	}
	// Check the raw codec and discovery of a missing service independently.
	if err := native.Call(ctx, "shipping", "ShippingRemoteHandler.Label", raw, new([]byte), rpc.WithCodec(codec.Raw)); err != nil {
		t.Fatal(err)
	}
	if err := native.Call(ctx, "missing", "OrdersRemoteHandler.Get", 1, new(int)); !errors.Is(err, discovery.ErrNoInstances) {
		t.Fatal(err)
	}
	if err := caller.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := orders.Get(ctx, "late"); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
	if _, err := shipping.Label(ctx, raw); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
}

func TestEtcdMesaMultipleServices(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	etcd := wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})
	provider := rpctest.NewMesa(t, etcd)
	caller := rpctest.NewMesa(t, etcd)
	exerciseServices(t, provider, caller)
}

func TestMesaNativeGracefulStop(t *testing.T) {
	var r discovery.Memory
	opts := []wego.Options{wego.WithWegoRPCRegistry(&r)}
	provider, caller := rpctest.NewMesa(t, opts...), rpctest.NewMesa(t, opts...)
	entered, resume := make(chan struct{}), make(chan struct{})
	if err := example.RegisterOrdersRemote(provider, slowOrders{entered: entered, resume: resume}); err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, provider)
	p, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	call := make(chan error, 1)
	go func() { _, err := p.Get(ctx, "one"); call <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stopped := make(chan error, 1)
	go func() { stopped <- provider.Shutdown(ctx) }()
	c, _ := caller.RPCClient()
	for {
		ns, err := c.(*direct.ServiceClient).Instances(ctx, "orders")
		if err != nil {
			t.Fatal(err)
		}
		if len(ns) == 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(resume)
	if err := <-call; err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

type slowOrders struct {
	example.OrdersService
	entered, resume chan struct{}
}

func (s slowOrders) Get(ctx context.Context, id string) (example.Order, error) {
	close(s.entered)
	select {
	case <-ctx.Done():
		return example.Order{}, ctx.Err()
	case <-s.resume:
		return example.Order{ID: id}, nil
	}
}

func TestEtcdMesaDefaultTransport(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	etcd := wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})
	provider := rpctest.NewMesa(t, etcd)
	caller := rpctest.NewMesa(t, etcd)
	if err := example.RegisterShippingRemote(provider, rpctest.ShippingService{}); err != nil {
		t.Fatal(err)
	}
	proxy, err := example.NewShippingRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, provider)
	rpctest.StartMesa(t, caller)
	if status := provider.Readiness(t.Context()); !status.OK || !status.Checks["rpc"].OK {
		t.Fatal(status)
	}
	status := caller.Readiness(t.Context())
	if _, registered := status.Checks["rpc"]; !status.OK || registered {
		t.Fatalf("client-only Mesa should be ready without an RPC registration check: %+v", status)
	}
	if got, err := proxy.Track(t.Context(), wrapperspb.String("one")); err != nil || got.GetValue() != "tracking-one" {
		t.Fatal(got, err)
	}
	if got, err := proxy.Label(t.Context(), []byte{255, 0, 42}); err != nil || !bytes.Equal(got, []byte{255, 0, 42}) {
		t.Fatal(got, err)
	}
}

func TestMesaMethodIsolation(t *testing.T) {
	registry := wego.WithWegoRPCRegistry(&discovery.Memory{})
	timeout := func(ctx context.Context, info rpc.CallInfo) (context.Context, rpc.Finish, error) {
		if strings.HasSuffix(info.Method, ".Get") {
			return ctx, nil, context.DeadlineExceeded
		}
		return ctx, nil, nil
	}
	provider := rpctest.NewMesa(t, registry, wego.WithWegoRPCOptions(direct.WithServerInterceptor(timeout)))
	if err := example.RegisterOrdersRemote(provider, example.OrdersService{}); err != nil {
		t.Fatal(err)
	}
	rpctest.StartMesa(t, provider)
	detect := direct.WithOutlierDetection(direct.WithFailureThreshold(1), direct.WithInitialCooldown(time.Minute))
	caller := rpctest.NewMesa(t, registry, wego.WithWegoRPCOptions(detect), wego.WithWegoRPCRoutingTelemetry())
	proxy, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.Get(t.Context(), "one"); direct.Status(err) != "deadline_exceeded" {
		t.Fatal(err)
	}
	if err := proxy.Cancel(t.Context(), "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.Get(t.Context(), "two"); !errors.Is(err, discovery.ErrUnavailable) {
		t.Fatal(err)
	}
	ns, err := caller.RPCHealth(t.Context(), "orders", "OrdersRemoteHandler.Get")
	if err != nil || len(ns) != 1 || ns[0].Method.State != direct.Open || ns[0].Transport.State != direct.Closed {
		t.Fatal(ns, err)
	}
	w := httptest.NewRecorder()
	caller.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(w.Body.String(), `wego_rpc_client_isolations_total{method="OrdersRemoteHandler.Get",reason="timeout",scope="method",service="orders"} 1`) {
		t.Fatal(w.Body.String())
	}
}

type delayedOrders struct{ example.OrdersService }

func (delayedOrders) Get(ctx context.Context, id string) (example.Order, error) {
	select {
	case <-ctx.Done():
		return example.Order{}, ctx.Err()
	case <-time.After(15 * time.Millisecond):
		return example.Order{ID: id, Status: "slow"}, nil
	}
}

func TestMesaAdaptiveOrders(t *testing.T) {
	registry := wego.WithWegoRPCRegistry(&discovery.Memory{})
	for _, provider := range []example.OrdersRemote{example.OrdersService{}, delayedOrders{}} {
		m := rpctest.NewMesa(t, registry)
		if err := example.RegisterOrdersRemote(m, provider); err != nil {
			t.Fatal(err)
		}
		rpctest.StartMesa(t, m)
	}
	caller := rpctest.NewMesa(t, registry, wego.WithWegoRPCOptions(
		direct.WithSelector(selector.Adaptive()), direct.WithOutlierDetection()))
	proxy, err := example.NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	waitInstances(t, caller, 2)
	// Both endpoints must be sampled even with one caller. After warmup,
	// favor the lower latency endpoint with no timeouts or exclusions.
	slow := 0
	for i := range 130 {
		got, err := proxy.Get(t.Context(), "one")
		if err != nil || got.ID != "one" {
			t.Fatal(got, err)
		}
		if got.Status == "slow" {
			slow++
		}
		if i == 1 && slow != 1 {
			t.Fatal("cold start skipped an endpoint")
		}
	}
	if slow-1 > 12 {
		t.Fatalf("slow provider received %d/128 calls after warmup", slow-1)
	}
}
