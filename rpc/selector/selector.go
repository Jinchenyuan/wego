// Package selector chooses an eligible Wego RPC instance for a unary call.
package selector

import (
	"context"
	"errors"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/balance"
)

// Selector must be safe for concurrent calls, honor ctx and return one of
// the supplied instances unchanged. ServiceClient supplies an ID-sorted
// snapshot for one service, excluding nodes temporarily out of rotation.
type Selector interface {
	Select(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error)
}

// Func adapts a function to Selector.
type Func func(context.Context, []discovery.Instance) (discovery.Instance, error)

func (f Func) Select(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
	return f(ctx, nodes)
}

var ErrInvalidSelection = errors.New("rpc: selector returned an instance outside the candidate list")

// Method returns the RPC method being selected, or an empty string outside a call.
func Method(ctx context.Context) string { return balance.FromContext(ctx).Method }

// InFlight returns the number of calls already assigned to this instance
// by the service client at the time the snapshot was taken.
func InFlight(ctx context.Context, id string) int { return balance.FromContext(ctx).Active[id] }

// RoundRobin rotates through eligible instances. This is the default.
func RoundRobin() Selector { return &balance.Builtin{Policy: balance.RoundRobin} }

// Random selects uniformly among eligible instances.
func Random() Selector { return &balance.Builtin{Policy: balance.Random} }

// WeightedRoundRobin distributes calls smoothly in proportion to each
// instance's Weight. A zero or omitted weight counts as one.
func WeightedRoundRobin() Selector { return &balance.Builtin{Policy: balance.WeightedRoundRobin} }

// LeastInFlight favors the instance with the fewest assigned calls.
// Round robin breaks ties.
func LeastInFlight() Selector { return &balance.Builtin{Policy: balance.LeastInFlight} }

// P2C samples two eligible instances uniformly and selects the one with
// fewer in-flight calls. It ignores registry weights.
func P2C() Selector { return balance.Choices{} }

// AdaptiveOption configures the latency-aware two-choice selector.
type AdaptiveOption func(*adaptiveConfig)
type adaptiveConfig struct{ decay time.Duration }

// WithDecay sets the Peak EWMA time constant. Nonpositive values use 10s.
func WithDecay(decay time.Duration) AdaptiveOption {
	return func(c *adaptiveConfig) { c.decay = decay }
}

// Adaptive uses per-method Peak EWMA latency and instance load on a
// ServiceClient. Standalone Select falls back to P2C. Outlier detection
// is independent and can be enabled with direct.WithOutlierDetection.
func Adaptive(opts ...AdaptiveOption) Selector {
	var c adaptiveConfig
	for _, opt := range opts {
		opt(&c)
	}
	if c.decay <= 0 {
		c.decay = 10 * time.Second
	}
	return balance.Choices{Decay: c.decay}
}
