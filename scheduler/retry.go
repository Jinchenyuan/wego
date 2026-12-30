package scheduler

import (
	"slices"
	"time"
)

// RetryPolicy limits confirmed failures, counting the initial execution.
// Lost leases do not spend this budget. A zero policy inherits the
// service default. Set MaxAttempts to 1 to disable retries.
// With only Backoff supplied each delay adds one retry. Extra attempts
// repeat the last delay. A zero delay permits an immediate retry.
// MaxAttempts alone inherits available delays from the default policy.
// If there are no such delays, retries are immediate.
type RetryPolicy struct {
	MaxAttempts int
	Backoff     []time.Duration
}

func (p RetryPolicy) clone() RetryPolicy {
	p.Backoff = slices.Clone(p.Backoff)
	return p
}

func (p RetryPolicy) resolve(fallback RetryPolicy) (RetryPolicy, error) {
	if p.MaxAttempts == 0 && len(p.Backoff) == 0 {
		return fallback.clone(), nil
	}
	if p.MaxAttempts == 0 {
		p.MaxAttempts = len(p.Backoff) + 1
	}
	if err := p.Validate(); err != nil {
		return RetryPolicy{}, err
	}
	if len(p.Backoff) == 0 && p.MaxAttempts > 1 {
		p.Backoff = fallback.Backoff[:min(len(fallback.Backoff), p.MaxAttempts-1)]
	}
	return p.clone(), nil
}

// Validate checks a resolved policy, as passed to Store.Create.
func (p RetryPolicy) Validate() error {
	if p.MaxAttempts < 1 || len(p.Backoff) >= p.MaxAttempts {
		return ErrInvalidRetryPolicy
	}
	for _, d := range p.Backoff {
		if d < 0 {
			return ErrInvalidRetryPolicy
		}
	}
	return nil
}
