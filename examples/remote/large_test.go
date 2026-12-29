package remoteexample_test

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	example "github.com/Jinchenyuan/wego/examples/remote"
	"github.com/Jinchenyuan/wego/internal/rpctest"
)

func TestDetailedOrder(t *testing.T) {
	orders := rpctest.NewClients(t, example.OrdersService{}).Details
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			want := rpctest.NewDetailedOrder()
			want.ID = fmt.Sprintf("order-%d", i)
			want.Items[i].Name = "带引号\"、转义\n和 <&>"
			got, err := orders.Preview(t.Context(), want)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("order %s mismatch, got %s, %d items, error %v", want.ID, got.ID, len(got.Items), err)
			}
		})
	}
	wg.Wait()
}
