package routing

import (
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/balance"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

// Event is a value snapshot. Transport transitions have an empty
// Method. InstanceID is for diagnostics only, never a metric label.
type Event struct {
	Kind                        Kind
	Service, Method, InstanceID string
	Scope, Reason, Result       string
	// The remaining fields are set only for RouteSelected.
	Selector string
	Probe    bool
	PeakEWMA time.Duration
}

// Kind identifies the selection or circuit transition being observed.
type Kind string

const (
	RouteSelected   Kind = "selected"
	RouteIsolated   Kind = "isolated"
	RouteProbe      Kind = "probe"
	RouteRecovered  Kind = "recovered"
	RouteNoEligible Kind = "no_eligible"
)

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

func (s *State) Selected(r *Reservation, method string) Event {
	e := Event{Kind: RouteSelected, Service: r.instance.Service, Method: method,
		InstanceID: r.instance.ID, Selector: selectorName(s.policy),
		Probe: !r.transport.retryAt.IsZero() || r.method != nil && !r.method.retryAt.IsZero()}
	if s.decay > 0 && r.method != nil {
		e.PeakEWMA = r.method.estimate(time.Now(), s.decay)
	}
	return e
}

func (s *State) NoEligible(method string) Event {
	return Event{Kind: RouteNoEligible, Service: s.nodes[0].instance.Service, Method: method}
}

// Record transitions only for a completion accepted in the current epoch.
// A failed probe produces both a probe result and a new isolation.
func (n *Target) transitions(events []Event, method string, probing bool, b *circuit, health Outcome, reason string) []Event {
	e := Event{Service: n.instance.Service, InstanceID: n.instance.ID, Method: method, Scope: "transport"}
	if method != "" {
		e.Scope = "method"
	}
	if probing {
		e.Kind = RouteProbe
		switch health {
		case Reached:
			e.Result = "success"
		case Timeout, Failed:
			e.Result = "failure"
		default:
			e.Result = "neutral"
		}
		events = append(events, e)
		e.Result = ""
	}
	if b.retryAt.IsZero() {
		e.Kind = RouteRecovered
	} else if health == Timeout || health == Failed {
		e.Kind, e.Reason = RouteIsolated, reason
	} else {
		return events
	}
	return append(events, e)
}
