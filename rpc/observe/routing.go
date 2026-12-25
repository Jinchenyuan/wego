package observe

import (
	"context"

	"github.com/Jinchenyuan/wego/rpc/direct"
	"github.com/Jinchenyuan/wego/rpc/internal/tracefields"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// RoutingRecorder is implemented by telemetry.Registry. There is deliberately
// no instance ID, address or error text in the metric interface.
type RoutingRecorder interface {
	RecordRPCRouting(service, method, kind, scope, reason, result string)
}

// Routing counts routing events and annotates recorded client spans started
// by Tracing. A nil registry enables just the annotations.
func Routing(registry RoutingRecorder) direct.RoutingObserver {
	return func(ctx context.Context, e direct.RoutingEvent) {
		if registry != nil && e.Kind != direct.RouteSelected {
			registry.RecordRPCRouting(e.Service, e.Method, string(e.Kind), e.Scope, e.Reason, e.Result)
		}
		span := trace.SpanFromContext(ctx)
		if !span.IsRecording() || tracefields.Outgoing(ctx) == nil {
			return
		}
		switch e.Kind {
		case direct.RouteSelected:
			span.SetAttributes(attribute.String("wego.rpc.instance.id", e.InstanceID),
				attribute.String("wego.rpc.selector", e.Selector),
				attribute.Bool("wego.rpc.probe", e.Probe))
			if e.PeakEWMA > 0 {
				span.SetAttributes(attribute.Float64("wego.rpc.peak_ewma_ms", float64(e.PeakEWMA)/1e6))
			}
		case direct.RouteIsolated, direct.RouteRecovered:
			span.AddEvent("wego.rpc."+string(e.Kind), trace.WithAttributes(
				attribute.String("wego.rpc.scope", e.Scope), attribute.String("wego.rpc.reason", e.Reason)))
		case direct.RouteNoEligible:
			span.AddEvent("wego.rpc.no_eligible")
		}
	}
}
