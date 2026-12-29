package selector

import (
	"context"
	"errors"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/balance"
	"github.com/cespare/xxhash/v2"
)

var (
	ErrMissingHashKey = errors.New("rpc: missing routing hash key")
	ErrMissingTarget  = errors.New("rpc: missing target instance ID")
)

type hashKey struct{}
type targetKey struct{}

// WithHashKey attaches a local affinity key such as a player ID.
func WithHashKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, hashKey{}, key)
}

// HashKey returns the caller's affinity key.
func HashKey(ctx context.Context) string {
	key, _ := ctx.Value(hashKey{}).(string)
	return key
}

// WithTarget supplies the required instance ID for ByID.
func WithTarget(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, targetKey{}, id)
}

// Target returns the caller's target instance ID.
func Target(ctx context.Context) string {
	id, _ := ctx.Value(targetKey{}).(string)
	return id
}

// ByID routes only to the target specified by WithTarget. It never falls
// back to another instance when the requested node is missing or unhealthy.
func ByID() Selector { return balance.Route{Name: "by_id", Pick: byID} }

func byID(ctx context.Context, nodes []discovery.Instance) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if len(nodes) == 0 {
		return -1, discovery.ErrNoInstances
	}
	id := Target(ctx)
	if id == "" {
		return -1, ErrMissingTarget
	}
	for i, n := range nodes {
		if n.ID == id {
			return i, nil
		}
	}
	return -1, discovery.ErrUnavailable
}

// ConsistentHash uses rendezvous hashing of the key from WithHashKey and
// the stable instance ID. Removing a node remaps only its own keys.
func ConsistentHash() Selector { return balance.Route{Name: "consistent_hash", Pick: consistentHash} }

func consistentHash(ctx context.Context, nodes []discovery.Instance) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if len(nodes) == 0 {
		return -1, discovery.ErrNoInstances
	}
	key := HashKey(ctx)
	if key == "" {
		return -1, ErrMissingHashKey
	}
	var prefix xxhash.Digest
	prefix.Reset()
	prefix.WriteString(key)
	prefix.WriteString("\x00")
	var best int
	var highest uint64
	for i, n := range nodes {
		h := prefix
		h.WriteString(n.ID)
		score := h.Sum64()
		if i == 0 || score > highest || score == highest && n.ID < nodes[best].ID {
			best, highest = i, score
		}
	}
	return best, nil
}
