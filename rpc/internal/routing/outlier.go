package routing

import (
	"math/rand/v2"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

// Outliers configures transport and method isolation. A nil policy uses
// only the default transport cooldown.
type Outliers struct {
	Failures, Probes, Successes int
	Initial, Maximum            time.Duration
}

// All circuit operations run under the caller's lock. A zero retryAt is
// closed. Once retryAt passes, ordinary calls can reserve probe slots.
type circuit struct {
	retryAt                     time.Time
	cooldown                    time.Duration
	epoch                       uint64
	failures, probes, successes int
}

func (b *circuit) blocked(now time.Time, d *Outliers) bool {
	return now.Before(b.retryAt) || (d != nil && b.probes >= d.Probes)
}

func (b *circuit) trip(d *Outliers) {
	delay := d.Initial
	if b.cooldown > 0 {
		delay = b.cooldown + min(b.cooldown, d.Maximum-b.cooldown)
	}
	// Jitter only the actual deadline, never the exponential base.
	delta := delay / 5
	jitter := time.Duration(rand.Int64N(int64(2*delta)+1)) - delta
	until := time.Now().Add(delay + min(jitter, d.Maximum-delay))
	*b = circuit{epoch: b.epoch + 1, cooldown: delay, retryAt: until}
}

// finish returns whether the candidate cache must be invalidated. Opening
// or closing advances the epoch so older calls cannot undo that transition.
func (b *circuit) finish(d *Outliers, epoch uint64, health Outcome) bool {
	if epoch != b.epoch {
		return false
	}
	probing := !b.retryAt.IsZero()
	if probing {
		b.probes--
	}
	switch health {
	case Failed, Timeout:
		b.failures++
		if probing || health == Failed || b.failures >= d.Failures {
			b.trip(d)
			return true
		}
	case Reached:
		b.failures = 0
		if probing {
			b.successes++
			if b.successes >= d.Successes {
				*b = circuit{epoch: b.epoch + 1}
			}
		}
	}
	return probing
}

const maxMethodCircuits = 1024

type methodState struct {
	latency peakEWMA
	circuit
	name   string
	active int
}

func (n *Target) track(method string) *methodState {
	if m := n.methods[method]; m != nil {
		return m
	}
	if len(method) > protocol.MaxValue {
		return nil
	}
	if n.methods == nil {
		n.methods = make(map[string]*methodState)
	}
	if len(n.methods) >= maxMethodCircuits {
		for key, m := range n.methods {
			if m.active == 0 && m.failures == 0 && m.retryAt.IsZero() {
				delete(n.methods, key)
				break
			}
		}
		// Never merge unrelated methods or evict an outstanding probe.
		if len(n.methods) >= maxMethodCircuits {
			return nil
		}
	}
	m := &methodState{name: strings.Clone(method)}
	n.methods[m.name] = m
	return m
}

// A copy travels with each call. No request objects are retained by I/O workers.
type Reservation struct {
	*Target
	method                 *methodState
	nodeEpoch, methodEpoch uint64
	RTT                    time.Duration
}

func (r *Reservation) admit(s *State, method string) {
	r.nodeEpoch = r.transport.epoch
	if s.outliers != nil && !r.transport.retryAt.IsZero() {
		r.transport.probes++
		s.invalidate()
	}
	if m := r.track(method); m != nil {
		r.method, r.methodEpoch = m, m.epoch
		m.active++
		if !m.retryAt.IsZero() {
			m.probes++
			s.filtered = candidates{}
		}
	}
}

func (r Reservation) complete(s *State, d *Outliers, health Outcome, report bool) []Event {
	var events []Event
	nodeResult, methodResult := health, health
	if health == Timeout {
		nodeResult = Neutral
	}
	if health == Failed || r.nodeEpoch != r.transport.epoch {
		methodResult = Neutral
	}
	probing := !r.transport.retryAt.IsZero()
	if r.transport.finish(d, r.nodeEpoch, nodeResult) {
		s.invalidate()
		if report {
			events = r.transitions(events, "", probing, &r.transport, nodeResult, "transport_error")
		}
	}
	if m := r.method; m != nil {
		closed := m.retryAt.IsZero()
		if m.finish(d, r.methodEpoch, methodResult) && !r.retired {
			s.filtered = candidates{}
			if report {
				events = r.transitions(events, m.name, !closed, &m.circuit, methodResult, "timeout")
			}
			if closed {
				if s.isolated == nil {
					s.isolated = make(map[string]int)
				}
				s.isolated[m.name]++
			} else if m.retryAt.IsZero() {
				s.recovered(m.name)
			}
		}
	}
	return events
}
