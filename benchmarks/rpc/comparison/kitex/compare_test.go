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

	kit "github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kitex/kitex_gen/pb"
	"github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kitex/kitex_gen/pb/orders"
	pb "github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kratos/pb"
	"github.com/Jinchenyuan/wego/benchmarks/rpc/internal/bench"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/cloudwego/kitex/client"
	"github.com/cloudwego/kitex/pkg/connpool"
	"github.com/cloudwego/kitex/pkg/remote/trans/netpollmux"
	"github.com/cloudwego/kitex/server"
	"github.com/cloudwego/kitex/transport"
)

type kitService struct{ kit.Orders }

func get(id string) string {
	if id == "slow" {
		time.Sleep(5 * time.Millisecond)
	}
	return "accepted"
}

func (kitService) Get(_ context.Context, r *kit.ID) (*kit.Order, error) {
	return &kit.Order{Id: r.Value, Status: get(r.Value)}, nil
}
func (kitService) Echo(_ context.Context, r *kit.Label) (*kit.Label, error)     { return r, nil }
func (kitService) Rows(_ context.Context, r *kit.Details) (*kit.Details, error) { return r, nil }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type workload struct {
	address net.Addr
	query   func(context.Context, int) error
	echo    func(context.Context, int) error
	rows    func(context.Context, int) error
}

func startKitex(t *testing.T, engine string, n int) workload {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	exit := make(chan error)
	ready := make(chan struct{})
	opts := []server.Option{server.WithListener(ln), server.WithExitWaitTime(time.Second), server.WithExitSignal(func() <-chan error { close(ready); return exit })}
	copts := []client.Option{client.WithHostPorts(ln.Addr().String()), client.WithRPCTimeout(5 * time.Second)}
	var muxPool *netpollmux.MuxPool
	switch engine {
	case "kitex":
		copts = append(copts, client.WithLongConnection(connpool.IdleConfig{MaxIdlePerAddress: 256}))
	case "grpc":
		copts = append(copts, client.WithTransportProtocol(transport.GRPC), client.WithGRPCConnPoolSize(uint32(n)))
	case "mux":
		// Legacy Kitex netpollmux is included only as a separate control.
		opts = append(opts, server.WithMuxTransport())
		// Equivalent to WithMuxConnection, retaining the pool to close it before the server.
		muxPool = netpollmux.NewMuxConnPool(n)
		copts = append(copts, client.WithConnPool(muxPool),
			client.WithTransHandlerFactory(netpollmux.NewCliTransHandlerFactory()),
			client.WithTransportProtocol(transport.TTHeader))
	default:
		t.Fatal(engine)
	}
	s := orders.NewServer(&kitService{}, opts...)
	done := make(chan error, 1)
	go func() { done <- s.Run() }()
	select {
	case err := <-done:
		t.Fatalf("server exited: %v", err)
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("server startup timeout")
	}
	t.Cleanup(func() { close(exit); must(t, <-done) })
	if muxPool != nil {
		t.Cleanup(func() {
			must(t, muxPool.Close())
			// Wait for netpoll to process the disconnects before Kitex sends
			// shutdown control frames. This runs outside the measurement.
			deadline := time.Now().Add(2 * time.Second)
			for serverSockets(t, ln.Addr(), true) != 0 {
				if time.Now().After(deadline) {
					t.Fatal("mux connections still closing")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	c, err := orders.NewClient("Orders", copts...)
	must(t, err)
	ids := make([]*kit.ID, 1024)
	for i := range ids {
		ids[i] = &kit.ID{Value: fmt.Sprintf("order-%04d", i)}
	}
	slow := &kit.ID{Value: "slow"}
	label := &kit.Label{Data: bytes.Repeat([]byte{0, 1, 128, 255}, 16<<10)}
	details := &kit.Details{Id: "order-1", Status: "accepted"}
	for i := range 512 {
		details.Items = append(details.Items, &kit.Item{Sku: fmt.Sprintf("SKU-%05d", i), Name: strings.Repeat("item", 11), Quantity: int32(i%10 + 1), Cents: int32(1000 + i), Available: i%3 != 0})
	}
	return workload{address: ln.Addr(),
		query: func(ctx context.Context, i int) error {
			r := slow
			if i >= 0 {
				r = ids[i%len(ids)]
			}
			v, err := c.Get(ctx, r)
			return check(err, v.GetId() == r.Value && v.GetStatus() == "accepted")
		},
		echo: func(ctx context.Context, _ int) error {
			v, err := c.Echo(ctx, label)
			return check(err, bytes.Equal(v.GetData(), label.Data))
		},
		rows: func(ctx context.Context, _ int) error {
			v, err := c.Rows(ctx, details)
			if err != nil || v.GetId() != details.Id || v.GetStatus() != details.Status || len(v.GetItems()) != len(details.Items) {
				return check(err, false)
			}
			for j, x := range v.Items {
				w := details.Items[j]
				if x == nil || x.Sku != w.Sku || x.Name != w.Name || x.Quantity != w.Quantity || x.Cents != w.Cents || x.Available != w.Available {
					return check(nil, false)
				}
			}
			return nil
		}}
}

func check(err error, ok bool) error {
	if err == nil && !ok {
		return fmt.Errorf("unexpected response")
	}
	return err
}

func startWego(t *testing.T, n int) workload {
	s := direct.NewMuxServer()
	must(t, direct.Register(s, "Orders", "Get", codec.Protobuf, func(_ context.Context, r *pb.ID) (*pb.Order, error) {
		return &pb.Order{Id: r.Value, Status: get(r.Value)}, nil
	}))
	must(t, direct.Register(s, "Orders", "Echo", codec.Protobuf, func(_ context.Context, r *pb.Label) (*pb.Label, error) { return r, nil }))
	must(t, direct.Register(s, "Orders", "Rows", codec.Protobuf, func(_ context.Context, r *pb.Details) (*pb.Details, error) { return r, nil }))
	must(t, s.Start(t.Context(), "127.0.0.1:0"))
	t.Cleanup(func() { must(t, s.Stop(context.Background())) })
	pool, err := direct.DialPool(t.Context(), s.Addr().String(), direct.WithPoolSize(n))
	must(t, err)
	t.Cleanup(func() { must(t, pool.Close()) })
	query := rpc.BindProtobuf[pb.Order](pool, "Orders", "Get")
	echo := rpc.BindProtobuf[pb.Label](pool, "Orders", "Echo")
	rows := rpc.BindProtobuf[pb.Details](pool, "Orders", "Rows")
	ids := make([]*pb.ID, 1024)
	for i := range ids {
		ids[i] = &pb.ID{Value: fmt.Sprintf("order-%04d", i)}
	}
	slow := &pb.ID{Value: "slow"}
	label := &pb.Label{Data: bytes.Repeat([]byte{0, 1, 128, 255}, 16<<10)}
	details := &pb.Details{Id: "order-1", Status: "accepted"}
	for i := range 512 {
		details.Items = append(details.Items, &pb.Item{Sku: fmt.Sprintf("SKU-%05d", i), Name: strings.Repeat("item", 11), Quantity: int32(i%10 + 1), Cents: int32(1000 + i), Available: i%3 != 0})
	}
	return workload{address: s.Addr(),
		query: func(ctx context.Context, i int) error {
			r := slow
			if i >= 0 {
				r = ids[i%len(ids)]
			}
			v, err := query(ctx, r)
			return check(err, v.GetId() == r.Value && v.GetStatus() == "accepted")
		},
		echo: func(ctx context.Context, _ int) error {
			v, err := echo(ctx, label)
			return check(err, bytes.Equal(v.GetData(), label.Data))
		},
		rows: func(ctx context.Context, _ int) error {
			v, err := rows(ctx, details)
			if err != nil || v.GetId() != details.Id || v.GetStatus() != details.Status || len(v.GetItems()) != len(details.Items) {
				return check(err, false)
			}
			for j, x := range v.Items {
				w := details.Items[j]
				if x == nil || x.Sku != w.Sku || x.Name != w.Name || x.Quantity != w.Quantity || x.Cents != w.Cents || x.Available != w.Available {
					return check(nil, false)
				}
			}
			return nil
		}}
}

// Count server-side sockets outside the timed window.
func serverSockets(t *testing.T, addr net.Addr, includeCloseWait bool) int {
	suffix := fmt.Sprintf(":%04X", addr.(*net.TCPAddr).Port)
	data, err := os.ReadFile("/proc/self/net/tcp")
	must(t, err)
	count := 0
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 3 && strings.HasSuffix(fields[1], suffix) &&
			(fields[3] == "01" || includeCloseWait && fields[3] == "08") {
			count++
		}
	}
	return count
}

func TestTransport(t *testing.T) {
	engine := os.Getenv("ENGINE")
	if engine == "" {
		t.Skip("run via compare.py")
	}
	n, err := strconv.Atoi(os.Getenv("CONNECTIONS"))
	must(t, err)
	if engine == "kitex" && n != 0 || engine != "kitex" && (n < 1 || n > 8) {
		t.Fatal("invalid connection count")
	}
	var w workload
	if engine == "wego" {
		w = startWego(t, n)
	} else {
		w = startKitex(t, engine, n)
	}
	kind := os.Getenv("WEGO_SCENARIO")
	call := w.query
	switch kind {
	case "get", "paced", "steady", "mixed":
	case "raw64":
		call = w.echo
	case "rows":
		call = w.rows
	default:
		t.Fatal(kind)
	}
	invoke := func(i int) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if kind == "mixed" && i%20 == 0 {
			i = -1
		}
		return call(ctx, i)
	}
	// The deprecated MuxPool can race when concurrent calls fill empty slots.
	// Fill them sequentially, before the shared concurrent warmup.
	if engine == "mux" {
		for i := range n {
			must(t, invoke(i))
		}
		if serverSockets(t, w.address, false) != n {
			t.Fatal("incomplete mux warmup")
		}
	}
	bench.Measure(t, kind, invoke)
	open := serverSockets(t, w.address, false)
	fmt.Println("OPEN_TCP", open)
	if open < 1 || engine != "kitex" && open != n {
		t.Fatalf("%s: got %d connections, setting %d", engine, open, n)
	}
}
