//go:build linux

package remoteexample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/examples/remote/internal/bench"
	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
	"github.com/Jinchenyuan/wego/remote"
	clientv3 "go.etcd.io/etcd/client/v3"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Run via mesa-compare/run.py. Each process exercises one generated contract
// over Wego RPC with discovery, including on the first call.
func TestMesaCompare(t *testing.T) {
	transport := os.Getenv("WEGO_MESA_BENCH")
	if transport == "" {
		t.Skip("use mesa-compare/run.py")
	}
	if transport != "wego" {
		t.Fatalf("unsupported benchmark target %q", transport)
	}
	endpoint := os.Getenv("WEGO_TEST_ETCD")
	if endpoint == "" {
		t.Fatal("dedicated etcd endpoint required")
	}
	kind := os.Getenv("WEGO_SCENARIO")
	etcd := wego.WithEtcdConfig(clientv3.Config{Endpoints: []string{endpoint}})
	server, client := rpcMesa(t, etcd), rpcMesa(t, etcd)
	call := mesaWorkload(t, kind, server, client)
	startMesa(t, server)
	startMesa(t, client)
	for _, m := range []*wego.Mesa{server, client} {
		if ready := m.Readiness(t.Context()); !ready.OK {
			t.Fatal(ready)
		}
	}
	bench.Measure(t, kind, call)
}

func mesaWorkload(t *testing.T, kind string, server, client *wego.Mesa) func(int) error {
	ctx := context.Background()
	mismatch := errors.New("unexpected response")
	check := func(err error, ok bool) error {
		if err == nil && !ok {
			return mismatch
		}
		return err
	}
	switch kind {
	case "proto64", "raw64":
		if err := RegisterShippingRemote(server, shippingService{}); err != nil {
			t.Fatal(err)
		}
		s, err := NewShippingRemote(client)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "raw64" {
			payload := bytes.Repeat([]byte{0, 1, 128, 255}, 16<<10)
			return func(int) error {
				v, err := s.Label(ctx, payload)
				return check(err, bytes.Equal(v, payload))
			}
		}
		msg := wrapperspb.String(strings.Repeat("a", 64<<10))
		want := "tracking-" + msg.Value
		return func(int) error {
			v, err := s.Track(ctx, msg)
			return check(err, v.GetValue() == want)
		}
	case "rows":
		if err := detail.RegisterDetails(server, detailedOrders{}); err != nil {
			t.Fatal(err)
		}
		d, err := detail.NewDetails(client)
		if err != nil {
			t.Fatal(err)
		}
		order := detailedOrder()
		return func(int) error {
			v, err := d.Preview(ctx, order)
			return check(err, v.ID == order.ID && v.Status == order.Status && slices.Equal(v.Items, order.Items))
		}
	}
	if err := RegisterOrdersRemote(server, mixedOrders{}); err != nil {
		t.Fatal(err)
	}
	s, err := NewOrdersRemote(client)
	if err != nil {
		t.Fatal(err)
	}
	switch kind {
	case "get", "mixed", "paced", "steady":
		ids := make([]string, 1024)
		for i := range ids {
			ids[i] = fmt.Sprintf("order-%04d", i)
		}
		return func(i int) error {
			id := ids[i%len(ids)]
			if kind == "mixed" && i%20 == 0 {
				id = "slow"
			}
			v, err := s.Get(ctx, id)
			return check(err, v.ID == id && v.Status == "accepted")
		}
	case "cancel":
		return func(int) error { return s.Cancel(ctx, "order-1") }
	case "business":
		return func(int) error {
			err := s.Cancel(ctx, "")
			var app *remote.Error
			if errors.As(err, &app) && app.Code == "invalid_argument" {
				return nil
			}
			return check(err, false)
		}
	case "json64":
		order := Order{ID: strings.Repeat("a", 64<<10), Status: "accepted"}
		return func(int) error {
			v, err := s.Preview(ctx, order)
			return check(err, v == order)
		}
	}
	t.Fatalf("unknown scenario %q", kind)
	return nil
}
