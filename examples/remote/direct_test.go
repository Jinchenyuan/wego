package remoteexample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/examples/remote/internal/detail"
	"github.com/Jinchenyuan/wego/remote"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func generatedOrders(t testing.TB, c rpc.Client) OrdersRemote {
	t.Helper()
	proxy, err := NewOrdersRemoteRPC(c)
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

func generatedDetails(t testing.TB, c rpc.Client) detail.Details {
	t.Helper()
	proxy, err := detail.NewDetailsRPC(c)
	if err != nil {
		t.Fatal(err)
	}
	return proxy
}

func echoPayload[T any](_ context.Context, v *T) (*T, error) { return v, nil }

func startDirectServer(t testing.TB, s *direct.Server, impl OrdersRemote) {
	t.Helper()
	if err := errors.Join(RegisterOrdersRemoteRPC(s, impl), detail.RegisterDetailsRPC(s, detailedOrders{}),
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

func directClients(t testing.TB, impl OrdersRemote, workers int) []*direct.Client {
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

func TestDirectOrders(t *testing.T) {
	c := directClients(t, OrdersService{}, 1)[0]
	var public *remote.Error
	if err := generatedOrders(t, c).Cancel(t.Context(), ""); !errors.As(err, &public) || public.Code != "invalid_argument" {
		t.Fatal(err)
	}
	checkDetails(t, c, 0, 12)
}

func checkDetails(t *testing.T, c rpc.Client, id, count int) {
	proxy := generatedDetails(t, c)
	v := detailedOrder()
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

func TestDirectStress(t *testing.T) {
	if os.Getenv("WEGO_DIRECT_STRESS") != "1" {
		t.Skip("set WEGO_DIRECT_STRESS=1")
	}
	stressMatrix(t, func(t *testing.T, workers, total int, d time.Duration) {
		impl := &checkedOrders{counts: make([]atomic.Int64, workers)}
		clients := directClients(t, impl, workers)
		checkDispatch(t, impl, func(i int) OrdersRemote { return generatedOrders(t, clients[i]) }, total, d)
	})
	for _, name := range []string{"raw", "pb", "details"} {
		t.Run(name, func(t *testing.T) {
			clients := directClients(t, OrdersService{}, 8)
			var wg sync.WaitGroup
			for worker, c := range clients {
				wg.Go(func() {
					if name == "details" {
						checkDetails(t, c, worker, 1000)
						return
					}
					for i := range 12500 {
						input := []byte(fmt.Sprintf("%d-%d", worker, i))
						var out []byte
						var err error
						if name == "raw" {
							err = c.Call(t.Context(), "echo", name, input, &out, rpc.WithCodec(codec.Raw))
						} else {
							var v wrapperspb.BytesValue
							err = c.Call(t.Context(), "echo", name, wrapperspb.Bytes(input), &v, rpc.WithCodec(codec.Protobuf))
							out = v.Value
						}
						if err != nil || !bytes.Equal(out, input) {
							t.Errorf("%s: %v", input, err)
							return
						}
					}
				})
			}
			wg.Wait()
		})
	}
}
