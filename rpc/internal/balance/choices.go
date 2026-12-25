package balance

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
)

// Choices is immutable. ServiceClient owns all feedback, so a selector can
// be shared by unrelated clients. Zero decay selects plain P2C.
type Choices struct {
	Decay time.Duration
}

// Pair samples an ordered pair without replacement. Preferring the first
// on a tie is therefore unbiased. The caller supplies at least one node.
func Pair(n int) (int, int) {
	if n == 1 {
		return 0, 0
	}
	a := rand.IntN(n)
	if n == 2 {
		return a, 1 - a
	}
	b := rand.IntN(n - 1)
	if b >= a {
		b++
	}
	return a, b
}

// Select has no response feedback outside ServiceClient. Use only the
// local in-flight snapshot, if supplied by a custom selector.
func (Choices) Select(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
	if err := ctx.Err(); err != nil {
		return discovery.Instance{}, err
	}
	if len(nodes) == 0 {
		return discovery.Instance{}, discovery.ErrNoInstances
	}
	a, b := Pair(len(nodes))
	active := FromContext(ctx).Active
	if active[nodes[b].ID] < active[nodes[a].ID] {
		a = b
	}
	return nodes[a], nil
}
