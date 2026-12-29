package remoteexample_test

import (
	"testing"

	"github.com/Jinchenyuan/wego/internal/rpctest"
)

func TestOrdersConcurrent(t *testing.T) {
	rpctest.CheckOrders(t, 8, 512, 0)
}
