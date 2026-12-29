package adaptive

import (
	"context"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/observe"
	"github.com/Jinchenyuan/wego/telemetry"
)

func TestScale(t *testing.T) {
	runScale(t, func(events *scaleEvents) direct.Option {
		report := observe.Routing(telemetry.NewRegistry())
		return direct.WithRoutingObserver(func(ctx context.Context, e direct.RoutingEvent) {
			events.record(e)
			report(ctx, e)
		})
	})
}

func (s *scaleEvents) record(e direct.RoutingEvent) {
	switch e.Kind {
	case direct.RouteIsolated:
		if s.isolations.Add(1) == 1 {
			now := time.Now()
			s.first.Store(&now)
		}
	case direct.RouteProbe:
		s.probes.Add(1)
	}
}
