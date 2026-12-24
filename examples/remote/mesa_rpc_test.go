package remoteexample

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
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/selector"
	"github.com/Jinchenyuan/wego/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func rpcMesa(t testing.TB, opts ...wego.Options) *wego.Mesa {
	t.Helper()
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

type shippingService struct{}

func (shippingService) Track(_ context.Context, id *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	return wrapperspb.String("tracking-" + id.Value), nil
}
func (shippingService) Label(_ context.Context, data []byte) ([]byte, error) { return data, nil }

func TestMesaUnifiedNative(t *testing.T) {
	var reg discovery.Memory
	options := []wego.Options{wego.WithWegoRPCRegistry(&reg)}
	provider := rpcMesa(t, append(options, wego.WithServiceScheme(wego.ServiceScheme{InstanceID: "orders-one"}))...)
	caller := rpcMesa(t, append(options, wego.WithWegoRPCOptions(direct.WithSelector(selector.ByID())))...)
	if err := RegisterOrdersRemote(provider, OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterOrdersRemote(provider, OrdersService{}); !errors.Is(err, rpc.ErrRegistration) {
		t.Fatal(err)
	}
	proxy, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	startMesa(t, provider)
	startMesa(t, caller)
	if caller.GetServerByType(transport.WEGO_RPC).(interface{ Addr() net.Addr }).Addr() != nil {
		t.Fatal("caller opened a listener")
	}
	if err := RegisterOrdersRemote(provider, OrdersService{}); !errors.Is(err, wego.ErrRuntimeStarted) {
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
	standalone, err := NewOrdersRemoteRPC(c)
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
	if _, err := NewOrdersRemote(caller); !errors.Is(err, direct.ErrClosed) {
		t.Fatal(err)
	}
}

func TestMesaMultipleServices(t *testing.T) {
	var reg discovery.Memory
	opt := wego.WithWegoRPCRegistry(&reg)
	exerciseServices(t, rpcMesa(t, opt), rpcMesa(t, opt))
}

func exerciseServices(t *testing.T, provider, caller *wego.Mesa) {
	t.Helper()
	ctx := t.Context()
	if err := RegisterOrdersRemote(provider, OrdersService{}); err != nil {
		t.Fatal(err)
	}
	if err := RegisterShippingRemote(provider, shippingService{}); err != nil {
		t.Fatal(err)
	}
	orders, err := NewOrdersRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	shipping, err := NewShippingRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	startMesa(t, provider)
	startMesa(t, caller)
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
	provider := rpcMesa(t, etcd)
	caller := rpcMesa(t, etcd)
	exerciseServices(t, provider, caller)
}

func TestMesaNativeGracefulStop(t *testing.T) {
	var r discovery.Memory
	opts := []wego.Options{wego.WithWegoRPCRegistry(&r)}
	provider, caller := rpcMesa(t, opts...), rpcMesa(t, opts...)
	entered, resume := make(chan struct{}), make(chan struct{})
	if err := RegisterOrdersRemote(provider, slowOrders{entered: entered, resume: resume}); err != nil {
		t.Fatal(err)
	}
	startMesa(t, provider)
	p, err := NewOrdersRemote(caller)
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
	OrdersService
	entered, resume chan struct{}
}

func (s slowOrders) Get(ctx context.Context, id string) (Order, error) {
	close(s.entered)
	select {
	case <-ctx.Done():
		return Order{}, ctx.Err()
	case <-s.resume:
		return Order{ID: id}, nil
	}
}

func TestEtcdMesaDefaultTransport(t *testing.T) {
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Skip("set WEGO_TEST_ETCD to an isolated host:port")
	}
	etcd := wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})
	provider := rpcMesa(t, etcd)
	caller := rpcMesa(t, etcd)
	if err := RegisterShippingRemote(provider, shippingService{}); err != nil {
		t.Fatal(err)
	}
	proxy, err := NewShippingRemote(caller)
	if err != nil {
		t.Fatal(err)
	}
	startMesa(t, provider)
	startMesa(t, caller)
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
