package direct

import (
	"math"
	"math/rand/v2"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/balance"
)

// peakEWMA belongs to one method on one target generation. All access is
// serialized with selection under ServiceClient.mu. Values are nanoseconds.
type peakEWMA struct {
	value   float64
	updated time.Time
}

func (p *peakEWMA) observe(now time.Time, sample, decay time.Duration) {
	v := float64(sample)
	if v < p.value {
		w := math.Exp(-float64(now.Sub(p.updated)) / float64(decay))
		v += (p.value - v) * w
	}
	p.value, p.updated = v, now
}

// Decay even if traffic has stopped. Reads never modify the observation,
// so choosing an endpoint more often cannot accelerate its recovery.
func (p peakEWMA) score(now time.Time, decay time.Duration, active int) float64 {
	idle := float64(now.Sub(p.updated)) / float64(decay)
	return max(1, p.value*math.Exp(-idle)) * float64(active+1)
}

// pickPair only looks up the two sampled methods. No load vector or
// per-instance statistics are built while sampling a large candidate set.
func (c *ServiceClient) pickPair(nodes []*target, method string) *target {
	i, j := balance.Pair(len(nodes))
	a, b := nodes[i], nodes[j]
	if i == j {
		return a
	}
	if c.cfg.decay == 0 && c.cfg.outliers == nil {
		return lessBusy(a, b)
	}
	ma, mb := a.methods[method], b.methods[method]
	if c.cfg.outliers != nil {
		// eligible already enforced both the cooldown and probe limit.
		ap := !a.transport.retryAt.IsZero() || ma != nil && !ma.retryAt.IsZero()
		bp := !b.transport.retryAt.IsZero() || mb != nil && !mb.retryAt.IsZero()
		if ap != bp {
			if ap {
				return a
			}
			return b
		}
	}
	if c.cfg.decay == 0 {
		return lessBusy(a, b)
	}
	// Do not bias toward untracked names when all slots are occupied.
	if (ma == nil && len(a.methods) >= maxMethodCircuits) || (mb == nil && len(b.methods) >= maxMethodCircuits) {
		return lessBusy(a, b)
	}
	// Only a genuinely new endpoint gets first-sample priority. A peer
	// that keeps returning immediate rejections must not win every call.
	if ma == nil && mb != nil {
		return a
	}
	if mb == nil && ma != nil {
		return b
	}
	if ma == nil || ma.latency.value == 0 || mb.latency.value == 0 {
		if ma != nil {
			waitingA := ma.latency.value == 0 && ma.active > 0
			waitingB := mb.latency.value == 0 && mb.active > 0
			if waitingA != waitingB {
				if waitingA {
					return b
				}
				return a
			}
		}
		return lessBusy(a, b)
	}
	// The first entry of an ordered random pair is uniformly distributed.
	if rand.IntN(64) == 0 {
		return a
	}
	now := time.Now()
	if mb.latency.score(now, c.cfg.decay, b.active) < ma.latency.score(now, c.cfg.decay, a.active) {
		return b
	}
	return a
}

func lessBusy(a, b *target) *target {
	if b.active < a.active {
		return b
	}
	return a
}

func (r reservation) observe(decay time.Duration, health nodeHealth) {
	m := r.method
	if m == nil || r.rtt <= 0 || r.retired || r.nodeEpoch != r.transport.epoch || r.methodEpoch != m.epoch {
		return
	}
	switch health {
	case nodeReached:
		if !m.retryAt.IsZero() || !r.transport.retryAt.IsZero() {
			// A successful half-open probe establishes a new baseline.
			m.latency = peakEWMA{}
		}
	case methodTimeout:
		// A timed-out sample only gives a lower bound on actual latency.
		// Compare with the decayed score. A large but stale peak must
		// not hide a new timeout after a long idle interval.
		now := time.Now()
		m.latency = peakEWMA{value: max(float64(r.rtt), m.latency.score(now, decay, 0)), updated: now}
		return
	default:
		return
	}
	m.latency.observe(time.Now(), r.rtt, decay)
}
