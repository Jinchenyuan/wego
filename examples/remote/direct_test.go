package remoteexample_test

import (
	"errors"
	"testing"

	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
	"github.com/Jinchenyuan/wego/rpc"
)

func TestDirectOrders(t *testing.T) {
	c := rpctest.DirectClients(t, example.OrdersService{}, 1)[0]
	var public *rpc.Error
	if err := rpctest.OrdersProxy(t, c).Cancel(t.Context(), ""); !errors.As(err, &public) || public.Code != "invalid_argument" {
		t.Fatal(err)
	}
	rpctest.CheckDetails(t, c, 0, 12)
}
