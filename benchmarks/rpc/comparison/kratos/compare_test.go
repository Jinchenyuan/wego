//go:build linux

package comparison

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	_ "github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kratos/internal/defaultselector"
	"github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kratos/pb"
	"github.com/Jinchenyuan/wego/benchmarks/rpc/internal/bench"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/direct"
	registry "github.com/go-kratos/kratos/contrib/registry/etcd/v3"
	"github.com/go-kratos/kratos/v3"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	kgrpc "github.com/go-kratos/kratos/v3/transport/grpc"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Both generated servers dispatch to these exact methods. Only the public
// application error needs a transport-specific representation.
type service struct {
	pb.UnimplementedOrdersServer
	kratos bool
}

func (*service) Get(_ context.Context, req *pb.ID) (*pb.Order, error) {
	if req.Value == "slow" {
		time.Sleep(5 * time.Millisecond)
	}
	return &pb.Order{Id: req.Value, Status: "accepted"}, nil
}
func (s *service) Cancel(_ context.Context, req *pb.ID) (*pb.Empty, error) {
	if req.Value == "" {
		if s.kratos {
			return nil, kerrors.BadRequest("invalid_argument", "order id is required")
		}
		return nil, rpc.NewError("invalid_argument", "order id is required")
	}
	return &pb.Empty{}, nil
}
func (*service) Preview(_ context.Context, req *pb.Order) (*pb.Order, error)  { return req, nil }
func (*service) Rows(_ context.Context, req *pb.Details) (*pb.Details, error) { return req, nil }
func (*service) Track(_ context.Context, req *pb.ID) (*pb.ID, error) {
	return &pb.ID{Value: "tracking-" + req.Value}, nil
}
func (*service) Echo(_ context.Context, req *pb.Label) (*pb.Label, error) { return req, nil }

// Remove the optional gRPC call arguments without copying the messages.
type kratosClient struct{ pb.OrdersClient }

func (c kratosClient) Get(ctx context.Context, r *pb.ID) (*pb.Order, error) {
	return c.OrdersClient.Get(ctx, r)
}
func (c kratosClient) Cancel(ctx context.Context, r *pb.ID) (*pb.Empty, error) {
	return c.OrdersClient.Cancel(ctx, r)
}
func (c kratosClient) Preview(ctx context.Context, r *pb.Order) (*pb.Order, error) {
	return c.OrdersClient.Preview(ctx, r)
}
func (c kratosClient) Rows(ctx context.Context, r *pb.Details) (*pb.Details, error) {
	return c.OrdersClient.Rows(ctx, r)
}
func (c kratosClient) Track(ctx context.Context, r *pb.ID) (*pb.ID, error) {
	return c.OrdersClient.Track(ctx, r)
}
func (c kratosClient) Echo(ctx context.Context, r *pb.Label) (*pb.Label, error) {
	return c.OrdersClient.Echo(ctx, r)
}

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startKratos(t *testing.T, cfg clientv3.Config) func() OrdersRemote {
	newRegistry := func() *registry.Registry {
		c, err := clientv3.New(cfg)
		require(t, err)
		t.Cleanup(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		return registry.New(c)
	}
	provider, resolver := newRegistry(), newRegistry()
	server := kgrpc.NewServer(kgrpc.Address("127.0.0.1:0"))
	pb.RegisterOrdersServer(server, &service{kratos: true})
	ready := make(chan struct{})
	app := kratos.New(kratos.Name("orders"), kratos.Server(server), kratos.Registrar(provider),
		kratos.StopTimeout(5*time.Second), kratos.AfterStart(func(context.Context) error { close(ready); return nil }))
	done := make(chan error, 1)
	go func() { done <- app.Run() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("startup exited: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("startup timed out")
	}
	t.Cleanup(func() {
		if err := app.Stop(); err != nil {
			t.Error(err)
			return
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	nodes, err := resolver.GetService(t.Context(), "orders")
	require(t, err)
	if len(nodes) != 1 || nodes[0].ID != app.ID() {
		t.Fatal("unexpected etcd registration")
	}
	return func() OrdersRemote {
		conn, err := kgrpc.NewClient(t.Context(), kgrpc.WithEndpoint("discovery:///orders"), kgrpc.WithDiscovery(resolver))
		require(t, err)
		t.Cleanup(func() {
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
		})
		return kratosClient{pb.NewOrdersClient(conn)}
	}
}

func startWego(t *testing.T, cfg clientv3.Config, tr string) OrdersRemote {
	opts := []wego.Options{wego.WithEtcdConfig(cfg)}
	if tr == "wego-1" || tr == "wego-1x128" {
		opts = append(opts, wego.WithWegoRPCOptions(direct.WithPoolSize(1)))
	}
	if tr == "wego-1x128" {
		opts = append(opts, wego.WithWegoRPCOptions(direct.WithMaxInFlight(128)))
	}
	newMesa := func() *wego.Mesa {
		m, err := wego.New(opts...)
		require(t, err)
		t.Cleanup(func() {
			if err := m.Shutdown(context.Background()); err != nil {
				t.Error(err)
			}
		})
		return m
	}
	server, caller := newMesa(), newMesa()
	require(t, RegisterOrdersRemoteRPC(server, &service{}))
	c, err := caller.RPCClient()
	require(t, err)
	proxy, err := NewOrdersRemoteRPC(c)
	require(t, err)
	for _, m := range []*wego.Mesa{server, caller} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		limit := time.After(10 * time.Second)
		for m.State() != wego.StateRunning {
			select {
			case <-limit:
				t.Fatal("startup timed out")
			case <-time.After(time.Millisecond):
			}
		}
		if status := m.Readiness(t.Context()); !status.OK {
			t.Fatal(status)
		}
	}
	return proxy
}

func TestMesaCompare(t *testing.T) {
	tr := os.Getenv("WEGO_MESA_BENCH")
	if tr == "" {
		t.Skip("run via run.py")
	}
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Fatal("dedicated etcd endpoint required")
	}
	cfg := clientv3.Config{Endpoints: []string{endpoint}}
	kind := os.Getenv("WEGO_SCENARIO")
	var call func(int) error
	switch tr {
	case "kratos", "kratos-2":
		dial := startKratos(t, cfg)
		call = workload(t, dial(), kind, "kratos")
		if tr == "kratos-2" {
			// Two independent gRPC channels, same server and discovery client.
			// Alternate request indices without adding a shared lock.
			a, b := call, workload(t, dial(), kind, "kratos")
			call = func(i int) error {
				if i%2 == 0 {
					return a(i)
				}
				return b(i)
			}
		}
	case "wego-pb", "wego-1", "wego-1x128":
		call = workload(t, startWego(t, cfg, tr), kind, tr)
	default:
		t.Fatal("unknown transport")
	}
	bench.Measure(t, kind, call)
}

func workload(t *testing.T, c OrdersRemote, kind, tr string) func(int) error {
	ctx := context.Background()
	mismatch := errors.New("unexpected response")
	check := func(err error, ok bool) error {
		if err == nil && !ok {
			return mismatch
		}
		return err
	}
	switch kind {
	case "get", "mixed", "steady", "paced":
		ids := make([]*pb.ID, 1024)
		for i := range ids {
			ids[i] = &pb.ID{Value: fmt.Sprintf("order-%04d", i)}
		}
		slow := &pb.ID{Value: "slow"}
		return func(i int) error {
			req := ids[i%len(ids)]
			if kind == "mixed" && i%20 == 0 {
				req = slow
			}
			v, err := c.Get(ctx, req)
			return check(err, v.GetId() == req.Value && v.GetStatus() == "accepted")
		}
	case "cancel":
		req := &pb.ID{Value: "order-1"}
		return func(int) error { v, err := c.Cancel(ctx, req); return check(err, v != nil) }
	case "business":
		req := &pb.ID{}
		return func(int) error {
			_, err := c.Cancel(ctx, req)
			var app *rpc.Error
			if tr == "kratos" {
				if err != nil && kerrors.Reason(err) == "invalid_argument" {
					return nil
				}
			} else if errors.As(err, &app) && app.Code == "invalid_argument" {
				return nil
			}
			return check(err, false)
		}
	case "json64":
		req := &pb.Order{Id: strings.Repeat("a", 64<<10), Status: "accepted"}
		return func(int) error {
			v, err := c.Preview(ctx, req)
			return check(err, v.GetId() == req.Id && v.GetStatus() == req.Status)
		}
	case "proto64":
		req := &pb.ID{Value: strings.Repeat("a", 64<<10)}
		want := "tracking-" + req.Value
		return func(int) error { v, err := c.Track(ctx, req); return check(err, v.GetValue() == want) }
	case "raw64":
		req := &pb.Label{Data: bytes.Repeat([]byte{0, 1, 128, 255}, 16<<10)}
		return func(int) error { v, err := c.Echo(ctx, req); return check(err, bytes.Equal(v.GetData(), req.Data)) }
	case "rows":
		req := detailsRequest()
		return func(int) error {
			v, err := c.Rows(ctx, req)
			if err != nil {
				return err
			}
			if v.GetId() != req.Id || v.Status != req.Status || len(v.Items) != len(req.Items) {
				return mismatch
			}
			for i, item := range v.Items {
				w := req.Items[i]
				if item == nil || item.Sku != w.Sku || item.Name != w.Name || item.Quantity != w.Quantity || item.Cents != w.Cents || item.Available != w.Available {
					return mismatch
				}
			}
			return nil
		}
	}
	t.Fatal("unknown scenario")
	return nil
}

func detailsRequest() *pb.Details {
	req := &pb.Details{Id: "order-1", Status: "accepted"}
	for i := range 512 {
		req.Items = append(req.Items, &pb.Item{Sku: fmt.Sprintf("SKU-%05d", i), Name: strings.Repeat("item", 11), Quantity: int32(i%10 + 1), Cents: int32(1000 + i), Available: i%3 != 0})
	}
	return req
}
