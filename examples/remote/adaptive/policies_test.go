package adaptive

import (
	"os"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

func TestRoutingPolicies(t *testing.T) {
	adaptive := selector.Adaptive()
	if os.Getenv("WEGO_ROUTING_BENCH") == "recovery" && os.Getenv("WEGO_ROUTING_DEFAULT_DECAY") != "1" {
		adaptive = selector.Adaptive(selector.WithDecay(100 * time.Millisecond))
	}
	for _, tc := range []struct {
		name   string
		policy selector.Selector
		detect bool
	}{
		{"rr", selector.RoundRobin(), false},
		{"least", selector.LeastInFlight(), false},
		{"p2c", selector.P2C(), false},
		{"adaptive", adaptive, false},
		{"both", adaptive, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := []direct.Option{direct.WithSelector(tc.policy)}
			if tc.detect {
				opts = append(opts, direct.WithOutlierDetection())
			}
			runRouting(t, opts...)
		})
	}
}
