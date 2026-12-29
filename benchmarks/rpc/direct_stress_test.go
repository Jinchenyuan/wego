package rpcbench

import (
	"bytes"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestDirectStress(t *testing.T) {
	if os.Getenv("WEGO_DIRECT_STRESS") != "1" {
		t.Skip("set WEGO_DIRECT_STRESS=1")
	}
	stressMatrix(t, func(t *testing.T, workers, total int, d time.Duration) {
		impl := rpctest.NewCheckedOrders(workers)
		clients := rpctest.DirectClients(t, impl, workers)
		rpctest.CheckDispatch(t, impl, func(i int) example.OrdersRemote { return rpctest.OrdersProxy(t, clients[i]) }, total, d)
	})
	for _, name := range []string{"raw", "pb", "details"} {
		t.Run(name, func(t *testing.T) {
			clients := rpctest.DirectClients(t, example.OrdersService{}, 8)
			var wg sync.WaitGroup
			for worker, c := range clients {
				wg.Go(func() {
					if name == "details" {
						rpctest.CheckDetails(t, c, worker, 1000)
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
