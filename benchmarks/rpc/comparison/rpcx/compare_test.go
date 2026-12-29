//go:build linux

package comparison

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kratos/pb"
	"github.com/Jinchenyuan/wego/benchmarks/rpc/internal/bench"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/server"
)

// Both engines invoke the same code. rpcx supplies the response object.
type Orders struct{}

func (Orders) Get(_ context.Context, req *pb.ID, out *pb.Order) error {
	if req.Value == "slow" {
		time.Sleep(5 * time.Millisecond)
	}
	out.Id, out.Status = req.Value, "accepted"
	return nil
}

func (Orders) Echo(_ context.Context, req *pb.Label, out *pb.Label) error {
	out.Data = req.Data
	return nil
}

func (Orders) Rows(_ context.Context, req *pb.Details, out *pb.Details) error {
	out.Id, out.Status, out.Items = req.Id, req.Status, req.Items
	return nil
}

func adapt[A, B any](f func(context.Context, *A, *B) error) func(context.Context, *A) (*B, error) {
	return func(ctx context.Context, in *A) (*B, error) {
		out := new(B)
		return out, f(ctx, in, out)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startWego(t *testing.T, connections int) *direct.Pool {
	s := direct.NewMuxServer()
	o := Orders{}
	must(t, direct.Register(s, "Orders", "Get", codec.Protobuf, adapt(o.Get)))
	must(t, direct.Register(s, "Orders", "Echo", codec.Protobuf, adapt(o.Echo)))
	must(t, direct.Register(s, "Orders", "Rows", codec.Protobuf, adapt(o.Rows)))
	must(t, s.Start(t.Context(), "127.0.0.1:0"))
	t.Cleanup(func() { must(t, s.Stop(context.Background())) })
	c, err := direct.DialPool(t.Context(), s.Addr().String(), direct.WithPoolSize(connections))
	must(t, err)
	t.Cleanup(func() { must(t, c.Close()) })
	return c
}

func startRPCX(t *testing.T, connections int, msgpack bool) []*client.Client {
	s := server.NewServer()
	s.DisableHTTPGateway, s.DisableJSONRPC = true, true
	must(t, s.RegisterName("Orders", new(Orders), ""))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	done := make(chan error, 1)
	go func() { done <- s.ServeListener("tcp", ln) }()
	select {
	case <-s.Started:
	case err := <-done:
		t.Fatalf("rpcx startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("rpcx startup timed out")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		must(t, s.Shutdown(ctx))
		if err := <-done; err != nil && err != server.ErrServerClosed {
			t.Error(err)
		}
	})
	opt := client.DefaultOption
	opt.Retries = 0
	if !msgpack {
		opt.SerializeType = protocol.ProtoBuffer
	}
	clients := make([]*client.Client, connections)
	for i := range clients {
		c := client.NewClient(opt)
		must(t, c.Connect("tcp", ln.Addr().String()))
		t.Cleanup(func() { must(t, c.Close()) })
		clients[i] = c
	}
	return clients
}

type caller struct {
	pool    *direct.Pool
	clients []*client.Client
}

func bind[T any](c caller, method string) func(context.Context, int, any) (*T, error) {
	if c.pool != nil {
		call := rpc.BindProtobuf[T](c.pool, "Orders", method)
		return func(ctx context.Context, _ int, in any) (*T, error) { return call(ctx, in) }
	}
	return func(ctx context.Context, i int, in any) (*T, error) {
		out := new(T)
		err := c.clients[i%len(c.clients)].Call(ctx, "Orders", method, in, out)
		return out, err
	}
}

func TestTransport(t *testing.T) {
	engine := os.Getenv("ENGINE")
	if engine == "" {
		t.Skip("run via compare.py")
	}
	n, err := strconv.Atoi(os.Getenv("CONNECTIONS"))
	if err != nil || n < 1 || n > 8 {
		t.Fatal("invalid connection count")
	}
	var c caller
	switch engine {
	case "wego":
		c.pool = startWego(t, n)
	case "rpcx", "msgpack":
		c.clients = startRPCX(t, n, engine == "msgpack")
	default:
		t.Fatal("unknown engine")
	}
	kind := os.Getenv("WEGO_SCENARIO")
	call := workload(t, c, kind)
	bench.Measure(t, kind, func(i int) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return call(ctx, i)
	})
	if c.pool != nil {
		stats := c.pool.Stats()
		if stats.Dials != uint64(n) || stats.Open != n {
			t.Fatalf("unexpected connections: %+v", stats)
		}
	}
}

func workload(t *testing.T, c caller, kind string) func(context.Context, int) error {
	check := func(err error, ok bool) error {
		if err == nil && !ok {
			return fmt.Errorf("unexpected %s response", kind)
		}
		return err
	}
	switch kind {
	case "get", "mixed", "paced", "steady":
		get := bind[pb.Order](c, "Get")
		ids := make([]*pb.ID, 1024)
		for i := range ids {
			ids[i] = &pb.ID{Value: fmt.Sprintf("order-%04d", i)}
		}
		slow := &pb.ID{Value: "slow"}
		return func(ctx context.Context, i int) error {
			req := ids[i%len(ids)]
			if kind == "mixed" && i%20 == 0 {
				req = slow
			}
			v, err := get(ctx, i, req)
			return check(err, v.GetId() == req.Value && v.GetStatus() == "accepted")
		}
	case "raw64":
		echo := bind[pb.Label](c, "Echo")
		req := &pb.Label{Data: bytes.Repeat([]byte{0, 1, 128, 255}, 16<<10)}
		return func(ctx context.Context, i int) error {
			v, err := echo(ctx, i, req)
			return check(err, bytes.Equal(v.GetData(), req.Data))
		}
	case "rows":
		rows := bind[pb.Details](c, "Rows")
		req := &pb.Details{Id: "order-1", Status: "accepted"}
		for i := range 512 {
			req.Items = append(req.Items, &pb.Item{Sku: fmt.Sprintf("SKU-%05d", i), Name: strings.Repeat("item", 11), Quantity: int32(i%10 + 1), Cents: int32(1000 + i), Available: i%3 != 0})
		}
		return func(ctx context.Context, i int) error {
			v, err := rows(ctx, i, req)
			if err != nil || v.GetId() != req.Id || v.GetStatus() != req.Status || len(v.GetItems()) != len(req.Items) {
				return check(err, false)
			}
			for j, item := range v.Items {
				w := req.Items[j]
				if item == nil || item.Sku != w.Sku || item.Name != w.Name || item.Quantity != w.Quantity || item.Cents != w.Cents || item.Available != w.Available {
					return check(nil, false)
				}
			}
			return nil
		}
	}
	t.Fatal("unknown scenario")
	return nil
}
