package routing

import "time"

// Outcome is classified by the transport before submitting feedback.
// Cancellation, local failures and overload rejections are neutral.
type Outcome uint8

const (
	Neutral Outcome = iota
	Reached
	Failed
	Timeout
)

// Reserve must run in the same critical section as choice or revalidation.
func (s *State) Reserve(n *Target, method string) Reservation {
	n.active++
	r := Reservation{Target: n}
	if s.trackMethods {
		r.admit(s, method)
	}
	return r
}

// Release accounts for a single call and snapshots any transitions.
func (s *State) Release(n *Reservation, health Outcome) []Event {
	var events []Event
	n.active--
	if n.method != nil {
		n.method.active--
		if s.decay > 0 {
			n.observe(s.decay, health)
		}
	}
	report := s.report && !n.retired
	if d := s.outliers; d != nil {
		events = n.complete(s, d, health, report)
	} else if health == Failed {
		if report && !time.Now().Before(n.transport.retryAt) {
			events = append(events, Event{Kind: RouteIsolated, Service: n.instance.Service, InstanceID: n.instance.ID, Scope: "transport", Reason: "transport_error"})
		}
		s.available = candidates{}
		n.transport.cooldown = min(3*time.Second, max(100*time.Millisecond, 2*n.transport.cooldown))
		n.transport.retryAt = time.Now().Add(n.transport.cooldown)
	} else if health == Reached && !n.transport.retryAt.IsZero() {
		s.available = candidates{}
		n.transport.cooldown = 0
		n.transport.retryAt = time.Time{}
		if report {
			events = n.transitions(events, "", false, &n.transport, health, "")
		}
	}

	return events
}

// Disconnect accounts for one failed connection before its waiters wake.
// Advancing the epoch keeps their feedback from tripping the circuit again.
func (s *State) Disconnect(n *Target, reason string) []Event {
	if s.outliers == nil || n.retired || time.Now().Before(n.transport.retryAt) {
		return nil
	}
	probing := n.transport.probes > 0
	n.transport.trip(s.outliers)
	s.invalidate()
	if !s.report {
		return nil
	}
	return n.transitions(nil, "", probing, &n.transport, Failed, reason)
}
