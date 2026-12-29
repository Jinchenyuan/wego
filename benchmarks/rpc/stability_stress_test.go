package rpcbench

import (
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/internal/rpctest"
)

func TestOrdersStress(t *testing.T) {
	if os.Getenv("WEGO_RPC_STRESS") != "1" {
		t.Skip("set WEGO_RPC_STRESS=1 for the full RPC stability suite")
	}
	stressMatrix(t, rpctest.CheckOrders)
}

func stressMatrix(t *testing.T, check func(*testing.T, int, int, time.Duration)) {
	for _, tc := range []struct{ workers, calls int }{
		{1, 10_000}, {4, 100_000}, {16, 100_000}, {32, 100_000}, {64, 1_000_000},
	} {
		t.Run(strconv.Itoa(tc.workers), func(t *testing.T) {
			check(t, tc.workers, tc.calls, 0)
		})
	}
	for round := range 3 {
		t.Run(fmt.Sprintf("sustained%d", round+1), func(t *testing.T) {
			check(t, 4, 0, time.Minute)
		})
	}
}
