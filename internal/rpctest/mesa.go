// Package rpctest shares loopback fixtures between examples and RPC benchmarks.
package rpctest

import (
	"context"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest/detail"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func NewMesa(t testing.TB, opts ...wego.Options) *wego.Mesa {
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

type ShippingService struct{}

func (ShippingService) Track(_ context.Context, id *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
	return wrapperspb.String("tracking-" + id.Value), nil
}
func (ShippingService) Label(_ context.Context, data []byte) ([]byte, error) { return data, nil }

func StartMesa(t testing.TB, m *wego.Mesa) {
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

type Clients struct {
	example.OrdersRemote
	Details detail.Details
}

func NewClients(t testing.TB, impl example.OrdersRemote) Clients {
	t.Helper()
	m := NewMesa(t, wego.WithWegoRPCRegistry(&discovery.Memory{}))
	if err := example.RegisterOrdersRemote(m, impl); err != nil {
		t.Fatal(err)
	}
	if err := detail.RegisterDetails(m, DetailsService{}); err != nil {
		t.Fatal(err)
	}
	StartMesa(t, m)
	orders, err := example.NewOrdersRemote(m)
	if err != nil {
		t.Fatal(err)
	}
	details, err := detail.NewDetails(m)
	if err != nil {
		t.Fatal(err)
	}
	return Clients{orders, details}
}
