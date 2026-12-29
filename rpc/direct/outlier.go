package direct

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/rpc/internal/routing"
)

type outlierConfig routing.Outliers

// OutlierOption configures a ServiceClient's local outlier detector.
type OutlierOption func(*outlierConfig)

// WithOutlierDetection enables transport isolation per instance and timeout
// isolation per method on that instance. No background probes or retries.
func WithOutlierDetection(opts ...OutlierOption) Option {
	d := outlierConfig{Failures: 3, Probes: 1, Successes: 2, Initial: 500 * time.Millisecond, Maximum: 30 * time.Second}
	for _, opt := range opts {
		opt(&d)
	}
	d.Initial = min(d.Initial, d.Maximum)
	return func(c *config) { c.outliers = (*routing.Outliers)(&d) }
}

// WithFailureThreshold sets consecutive response timeouts before isolation (default 3).
func WithFailureThreshold(n int) OutlierOption {
	return func(d *outlierConfig) {
		if n > 0 {
			d.Failures = n
		}
	}
}

// WithInitialCooldown sets the first cooldown before jitter (default 500ms).
func WithInitialCooldown(v time.Duration) OutlierOption {
	return func(d *outlierConfig) {
		if v > 0 {
			d.Initial = v
		}
	}
}

// WithMaxCooldown caps the cooldown including jitter (default 30s).
func WithMaxCooldown(v time.Duration) OutlierOption {
	return func(d *outlierConfig) {
		if v > 0 {
			d.Maximum = v
		}
	}
}

// WithHalfOpenRequests limits concurrent probes per circuit (default 1).
func WithHalfOpenRequests(n int) OutlierOption {
	return func(d *outlierConfig) {
		if n > 0 {
			d.Probes = n
		}
	}
}

// WithSuccessThreshold sets successful probes required for recovery (default 2).
func WithSuccessThreshold(n int) OutlierOption {
	return func(d *outlierConfig) {
		if n > 0 {
			d.Successes = n
		}
	}
}

// A failed socket is reported before waking callers. The session invokes
// the returned notification only after releasing its lock and closing I/O.
func (c *ServiceClient) connectionFailed(s *serviceState, n *routing.Target, err error) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return nil
	}
	reason := "disconnect"
	if err == ErrHeartbeat {
		reason = "heartbeat"
	}
	events := s.routes.Disconnect(n, reason)
	if len(events) == 0 {
		return nil
	}
	return func() {
		for _, e := range events {
			c.cfg.routing.emit(context.Background(), e)
		}
	}
}
