package rpctest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest/detail"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func OrdersProxy(t testing.TB, c rpc.Client) example.OrdersRemote {
	t.Helper()
	proxy, err := example.NewOrdersRemoteRPC(c)
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

func DetailsProxy(t testing.TB, c rpc.Client) detail.Details {
	t.Helper()
	proxy, err := detail.NewDetailsRPC(c)
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

func echoPayload[T any](_ context.Context, v *T) (*T, error) { return v, nil }

func startDirectServer(t testing.TB, s *direct.Server, impl example.OrdersRemote) {
	t.Helper()
	if err := errors.Join(example.RegisterOrdersRemoteRPC(s, impl), detail.RegisterDetailsRPC(s, DetailsService{}),
		direct.Register(s, "echo", "raw", codec.Raw, echoPayload[[]byte]),
		direct.Register(s, "echo", "pb", codec.Protobuf, echoPayload[wrapperspb.BytesValue])); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background(), "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

func DirectClients(t testing.TB, impl example.OrdersRemote, workers int) []*direct.Client {
	t.Helper()
	s := direct.NewServer()
	startDirectServer(t, s, impl)
	clients := make([]*direct.Client, workers)
	for i := range clients {
		c, err := direct.Dial(t.Context(), s.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		clients[i] = c
	}
	return clients
}

func CheckDetails(t *testing.T, c rpc.Client, id, count int) {
	proxy := DetailsProxy(t, c)
	v := NewDetailedOrder()
	for i := range count {
		v.ID = fmt.Sprintf("%d-%d", id, i)
		v.Items[511].Name = v.ID
		if i%10 == 0 {
			v.Items[511].Name += "<中文>\n\""
		}
		out, err := proxy.Preview(t.Context(), v)
		if err != nil || !reflect.DeepEqual(out, v) {
			t.Errorf("preview %s: %v", v.ID, err)
			return
		}
	}
}

func MuxPool(t testing.TB, impl example.OrdersRemote, size int) *direct.Pool {
	t.Helper()
	s := direct.NewMuxServer()
	startDirectServer(t, s, impl)
	p, err := direct.DialPool(t.Context(), s.Addr().String(), direct.WithPoolSize(size))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	return p
}
