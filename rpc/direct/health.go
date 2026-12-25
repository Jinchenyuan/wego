package direct

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
)

// CircuitState describes a client's local view of an instance or method.
type CircuitState uint8

const (
	Closed   CircuitState = iota // normal admission
	Open                         // waiting for RetryAt
	HalfOpen                     // cooldown expired, probe slots may be occupied
)

// CircuitHealth is a point-in-time copy. Probes counts outstanding probes.
// Cooldown is the backoff before jitter. RetryAt includes jitter.
type CircuitHealth struct {
	State                       CircuitState
	Failures, Probes, Successes int
	RetryAt                     time.Time
	Cooldown                    time.Duration
}

func (b *circuit) snapshot(now time.Time) CircuitHealth {
	state := Closed
	if now.Before(b.retryAt) {
		state = Open
	} else if !b.retryAt.IsZero() {
		state = HalfOpen
	}
	return CircuitHealth{State: state, Failures: b.failures, Probes: b.probes,
		Successes: b.successes, RetryAt: b.retryAt, Cooldown: b.cooldown}
}

// InstanceHealth describes one current provider. A zero LastSample means
// there is no latency estimate. InFlight covers all methods on this client.
type InstanceHealth struct {
	Instance          discovery.Instance
	InFlight          int
	Transport, Method CircuitHealth
	MethodTracked     bool
	PeakEWMA          time.Duration
	LastSample        time.Time
}

func (m *methodState) estimate(now time.Time, decay time.Duration) time.Duration {
	if m == nil || m.latency.value == 0 || decay <= 0 {
		return 0
	}
	return time.Duration(m.latency.score(now, decay, 0))
}

// HealthSnapshot watches service as Instances does and returns an owned,
// ID-sorted copy. An empty method requests only instance-level information.
// Reading a snapshot never reserves probes or creates method state.
func (c *ServiceClient) HealthSnapshot(ctx context.Context, service, method string) ([]InstanceHealth, error) {
	s, err := c.lookup(ctx, service)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usable(s); err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]InstanceHealth, len(s.nodes))
	for i, n := range s.nodes {
		h := &out[i]
		h.Instance, h.InFlight, h.Transport = n.instance, n.active, n.transport.snapshot(now)
		if method != "" {
			if m := n.methods[method]; m != nil {
				h.MethodTracked = true
				h.Method = m.snapshot(now)
				h.PeakEWMA, h.LastSample = m.estimate(now, c.cfg.decay), m.latency.updated
			}
		}
	}
	return out, nil
}
