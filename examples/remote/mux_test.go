package remoteexample_test

import (
	"os"
	"sync"
	"testing"

	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
)

func TestMuxOrders(t *testing.T) {
	count := 8
	if os.Getenv("WEGO_MUX_STRESS") == "1" {
		count = 1000
	}
	p := rpctest.MuxPool(t, example.OrdersService{}, 1)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() { rpctest.CheckDetails(t, p, i, count) })
	}
	wg.Wait()
	if stats := p.Stats(); stats.Dials != 1 || stats.InFlight != 0 || stats.LateResponses != 0 {
		t.Fatal(stats)
	}
}
