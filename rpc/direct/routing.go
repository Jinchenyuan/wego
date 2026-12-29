package direct

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/routing"
)

// RoutingObserver receives synchronous notifications outside client and pool
// locks. It must be concurrent-safe, fast and never wait for I/O workers
// (including client Close). Socket failures may arrive without a caller span.
type RoutingObserver func(context.Context, RoutingEvent)

// WithRoutingObserver installs a local observer for a ServiceClient.
// Passing nil disables notifications. The last option wins.
func WithRoutingObserver(fn RoutingObserver) Option {
	return func(c *config) { c.routing = fn }
}

// RoutingEvent is a value snapshot. Transport transitions have an empty
// Method. InstanceID is for diagnostics only, never a metric label.
type RoutingEvent struct {
	Kind                        RoutingKind
	Service, Method, InstanceID string
	Scope, Reason, Result       string
	// The remaining fields are set only for RouteSelected.
	Selector string
	Probe    bool
	PeakEWMA time.Duration
}

// RoutingKind identifies the selection or circuit transition being observed.
type RoutingKind string

const (
	RouteSelected   = RoutingKind(routing.RouteSelected)
	RouteIsolated   = RoutingKind(routing.RouteIsolated)
	RouteProbe      = RoutingKind(routing.RouteProbe)
	RouteRecovered  = RoutingKind(routing.RouteRecovered)
	RouteNoEligible = RoutingKind(routing.RouteNoEligible)
)

func (fn RoutingObserver) emit(ctx context.Context, e routing.Event) {
	defer func() { recover() }()
	fn(ctx, RoutingEvent{
		Kind: RoutingKind(e.Kind), Service: e.Service, Method: e.Method, InstanceID: e.InstanceID,
		Scope: e.Scope, Reason: e.Reason, Result: e.Result, Selector: e.Selector,
		Probe: e.Probe, PeakEWMA: e.PeakEWMA,
	})
}
