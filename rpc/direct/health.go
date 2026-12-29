package direct

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
)

// CircuitState describes a client's local view of an instance or method.
type CircuitState uint8

const (
	Closed   = CircuitState(routing.Closed)   // normal admission
	Open     = CircuitState(routing.Open)     // waiting for RetryAt
	HalfOpen = CircuitState(routing.HalfOpen) // cooldown expired, probe slots may be occupied
)

// CircuitHealth is a point-in-time copy. Probes counts outstanding probes.
// Cooldown is the backoff before jitter. RetryAt includes jitter.
type CircuitHealth struct {
	State                       CircuitState
	Failures, Probes, Successes int
	RetryAt                     time.Time
	Cooldown                    time.Duration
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

func circuitHealth(b routing.CircuitHealth) CircuitHealth {
	return CircuitHealth{State: CircuitState(b.State), Failures: b.Failures, Probes: b.Probes,
		Successes: b.Successes, RetryAt: b.RetryAt, Cooldown: b.Cooldown}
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
	out := make([]InstanceHealth, s.routes.Len())
	for i := range out {
		h := s.routes.Health(i, method, now)
		out[i] = InstanceHealth{Instance: h.Instance, InFlight: h.InFlight,
			Transport: circuitHealth(h.Transport), Method: circuitHealth(h.Method),
			MethodTracked: h.MethodTracked, PeakEWMA: h.PeakEWMA, LastSample: h.LastSample}
	}
	return out, nil
}
