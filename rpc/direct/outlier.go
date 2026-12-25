package direct

import (
	"context"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
)

type outlierConfig struct {
	failures, probes, successes int
	initial, maximum            time.Duration
}

// OutlierOption configures a ServiceClient's local outlier detector.
type OutlierOption func(*outlierConfig)

// WithOutlierDetection enables transport isolation per instance and timeout
// isolation per method on that instance. No background probes or retries.
func WithOutlierDetection(opts ...OutlierOption) Option {
	d := outlierConfig{failures: 3, probes: 1, successes: 2, initial: 500 * time.Millisecond, maximum: 30 * time.Second}
	for _, opt := range opts {
		opt(&d)
	}
	d.initial = min(d.initial, d.maximum)
	return func(c *config) { c.outliers = &d }
}

// WithFailureThreshold sets consecutive response timeouts before isolation (default 3).
func WithFailureThreshold(n int) OutlierOption {
	return func(d *outlierConfig) {
		if n > 0 {
			d.failures = n
		}
	}
}

// WithInitialCooldown sets the first cooldown before jitter (default 500ms).
func WithInitialCooldown(v time.Duration) OutlierOption {
	return func(d *outlierConfig) {
		if v > 0 {
			d.initial = v
		}
	}
}

// WithMaxCooldown caps the cooldown including jitter (default 30s).
func WithMaxCooldown(v time.Duration) OutlierOption {
	return func(d *outlierConfig) {
		if v > 0 {
			d.maximum = v
		}
	}
}

// WithHalfOpenRequests limits concurrent probes per circuit (default 1).
func WithHalfOpenRequests(n int) OutlierOption {
	return func(d *outlierConfig) {
		if n > 0 {
			d.probes = n
		}
	}
}

// WithSuccessThreshold sets successful probes required for recovery (default 2).
func WithSuccessThreshold(n int) OutlierOption {
	return func(d *outlierConfig) {
		if n > 0 {
			d.successes = n
		}
	}
}

// All circuit operations run under ServiceClient.mu. A zero retryAt is
// closed. Once retryAt passes, ordinary calls can reserve probe slots.
type circuit struct {
	retryAt                     time.Time
	cooldown                    time.Duration
	epoch                       uint64
	failures, probes, successes int
}

func (b *circuit) blocked(now time.Time, d *outlierConfig) bool {
	return now.Before(b.retryAt) || (d != nil && b.probes >= d.probes)
}

func (b *circuit) trip(d *outlierConfig) {
	delay := d.initial
	if b.cooldown > 0 {
		delay = b.cooldown + min(b.cooldown, d.maximum-b.cooldown)
	}
	// Jitter only the actual deadline, never the exponential base.
	delta := delay / 5
	jitter := time.Duration(rand.Int64N(int64(2*delta)+1)) - delta
	until := time.Now().Add(delay + min(jitter, d.maximum-delay))
	*b = circuit{epoch: b.epoch + 1, cooldown: delay, retryAt: until}
}

// finish returns whether the candidate cache must be invalidated. Opening
// or closing advances the epoch so older calls cannot undo that transition.
func (b *circuit) finish(d *outlierConfig, epoch uint64, health nodeHealth) bool {
	if epoch != b.epoch {
		return false
	}
	probing := !b.retryAt.IsZero()
	if probing {
		b.probes--
	}
	switch health {
	case nodeFailed, methodTimeout:
		b.failures++
		if probing || health == nodeFailed || b.failures >= d.failures {
			b.trip(d)
			return true
		}
	case nodeReached:
		b.failures = 0
		if probing {
			b.successes++
			if b.successes >= d.successes {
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

func (n *target) track(method string) *methodState {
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
type reservation struct {
	*target
	method                 *methodState
	nodeEpoch, methodEpoch uint64
	rtt                    time.Duration
}

func (r *reservation) admit(s *serviceState, method string, detect bool) {
	r.nodeEpoch = r.transport.epoch
	if detect && !r.transport.retryAt.IsZero() {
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

func (r reservation) complete(s *serviceState, d *outlierConfig, health nodeHealth, report bool) []RoutingEvent {
	var events []RoutingEvent
	nodeResult, methodResult := health, health
	if health == methodTimeout {
		nodeResult = healthUnknown
	}
	if health == nodeFailed || r.nodeEpoch != r.transport.epoch {
		methodResult = healthUnknown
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

// Report a broken socket once, including idle heartbeat failures. Called
// before waking the session's callers. Never acquire Pool.mu under client.mu.
func (c *ServiceClient) connectionFailed(s *serviceState, n *target, err error) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n.retired || c.ctx.Err() != nil || time.Now().Before(n.transport.retryAt) {
		return nil
	}
	probing := n.transport.probes > 0
	n.transport.trip(c.cfg.outliers)
	s.invalidate()
	if c.cfg.routing == nil {
		return nil
	}
	reason := "disconnect"
	if err == ErrHeartbeat {
		reason = "heartbeat"
	}
	events := n.transitions(nil, "", probing, &n.transport, nodeFailed, reason)
	// stopLocked runs while holding the pool lock. Publish only after
	// releasing both locks and closing the failed socket.
	return func() {
		for _, e := range events {
			c.cfg.routing.emit(context.Background(), e)
		}
	}
}
