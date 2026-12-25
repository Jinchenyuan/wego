package direct

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/balance"
	"github.com/Jinchenyuan/wego/rpc/selector"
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
	RouteSelected   RoutingKind = "selected"
	RouteIsolated   RoutingKind = "isolated"
	RouteProbe      RoutingKind = "probe"
	RouteRecovered  RoutingKind = "recovered"
	RouteNoEligible RoutingKind = "no_eligible"
)

func (fn RoutingObserver) emit(ctx context.Context, e RoutingEvent) {
	defer func() { recover() }()
	fn(ctx, e)
}

func selectorName(s selector.Selector) string {
	switch v := s.(type) {
	case balance.Choices:
		if v.Decay > 0 {
			return "adaptive"
		}
		return "p2c"
	case *balance.Builtin:
		switch v.Policy {
		case balance.RoundRobin:
			return "round_robin"
		case balance.Random:
			return "random"
		case balance.WeightedRoundRobin:
			return "weighted_round_robin"
		case balance.LeastInFlight:
			return "least_in_flight"
		}
	case balance.Route:
		return v.Name
	}
	return "custom"
}

// assign reserves the chosen target under c.mu and unlocks before publishing.
// Copy all mutable fields before a discovery update can replace the instance.
func (c *ServiceClient) assign(ctx context.Context, s *serviceState, n *target, method string) reservation {
	r := c.reserve(s, n, method)
	if c.cfg.routing == nil {
		c.mu.Unlock()
		return r
	}
	e := RoutingEvent{Kind: RouteSelected, Service: n.instance.Service, Method: method,
		InstanceID: n.instance.ID, Selector: selectorName(c.cfg.selector),
		Probe: !n.transport.retryAt.IsZero() || r.method != nil && !r.method.retryAt.IsZero()}
	if c.cfg.decay > 0 && r.method != nil {
		e.PeakEWMA = r.method.estimate(time.Now(), c.cfg.decay)
	}
	c.mu.Unlock()
	c.cfg.routing.emit(ctx, e)
	return r
}

// Record transitions only for a completion accepted in the current epoch.
// A failed probe produces both a probe result and a new isolation.
func (n *target) transitions(events []RoutingEvent, method string, probing bool, b *circuit, health nodeHealth, reason string) []RoutingEvent {
	e := RoutingEvent{Service: n.instance.Service, InstanceID: n.instance.ID, Method: method, Scope: "transport"}
	if method != "" {
		e.Scope = "method"
	}
	if probing {
		e.Kind = RouteProbe
		switch health {
		case nodeReached:
			e.Result = "success"
		case methodTimeout, nodeFailed:
			e.Result = "failure"
		default:
			e.Result = "neutral"
		}
		events = append(events, e)
		e.Result = ""
	}
	if b.retryAt.IsZero() {
		e.Kind = RouteRecovered
	} else if health == methodTimeout || health == nodeFailed {
		e.Kind, e.Reason = RouteIsolated, reason
	} else {
		return events
	}
	return append(events, e)
}
