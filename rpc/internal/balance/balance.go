// Package balance shares built-in selection logic between the service client
// and standalone selectors.
package balance

import (
	"context"
	"math/rand/v2"
	"sync"

	"github.com/Jinchenyuan/wego/rpc/discovery"
)

type Policy uint8

const (
	RoundRobin Policy = iota
	Random
	WeightedRoundRobin
	LeastInFlight
)

// State belongs to one service in one client. The caller serializes access.
type State struct {
	cursor  uint64
	weights []weight
}

type weight struct {
	id      string
	value   uint16
	current int64
}

// Pick returns an index into a non-empty slice of eligible instances.
// Load is indexed in the same order when using LeastInFlight.
func (s *State) Pick(policy Policy, nodes []discovery.Instance, load []int) int {
	switch policy {
	case Random:
		return rand.IntN(len(nodes))
	case WeightedRoundRobin:
		return s.weighted(nodes)
	}
	start := int(s.cursor % uint64(len(nodes)))
	best := start
	if policy == LeastInFlight && len(load) > 0 {
		for j := 1; j < len(nodes) && load[best] > 0; j++ {
			i := (start + j) % len(nodes)
			if load[i] < load[best] {
				best = i
			}
		}
	}
	s.cursor = uint64(best) + 1
	return best
}

// Smooth weighted round robin. Reset accumulated credit when membership
// or weights change, including when a cooling instance returns.
func (s *State) weighted(nodes []discovery.Instance) int {
	changed := len(s.weights) != len(nodes)
	if !changed {
		for i, n := range nodes {
			if w := s.weights[i]; w.id != n.ID || w.value != n.Weight {
				changed = true
				break
			}
		}
	}
	if changed {
		s.weights = make([]weight, len(nodes))
		for i, n := range nodes {
			s.weights[i] = weight{id: n.ID, value: n.Weight}
		}
	}
	var total int64
	best := 0
	for i := range s.weights {
		w := &s.weights[i]
		value := int64(max(1, w.value))
		total += value
		w.current += value
		if w.current > s.weights[best].current {
			best = i
		}
	}
	s.weights[best].current -= total
	return best
}

// Builtin implements selector.Selector for standalone calls. ServiceClient
// uses its own State per service even when clients share a selector option.
type Builtin struct {
	Policy   Policy
	mu       sync.Mutex
	services map[string]*State
}

func (b *Builtin) Select(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
	if err := ctx.Err(); err != nil {
		return discovery.Instance{}, err
	}
	if len(nodes) == 0 {
		return discovery.Instance{}, discovery.ErrNoInstances
	}
	var load []int
	if b.Policy == LeastInFlight {
		load = make([]int, len(nodes))
		active := FromContext(ctx).Active
		for i, n := range nodes {
			load[i] = active[n.ID]
		}
	}
	name := nodes[0].Service
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.services == nil {
		b.services = make(map[string]*State)
	}
	s := b.services[name]
	if s == nil {
		s = &State{}
		b.services[name] = s
	}
	return nodes[s.Pick(b.Policy, nodes, load)], nil
}

// Route identifies a trusted read-only routing function that needs caller
// context but no per-node load or mutable policy state.
type Route struct {
	Name string
	Pick func(context.Context, []discovery.Instance) (int, error)
}

func (f Route) Select(ctx context.Context, nodes []discovery.Instance) (discovery.Instance, error) {
	i, err := f.Pick(ctx, nodes)
	if err != nil {
		return discovery.Instance{}, err
	}
	return nodes[i], nil
}

// Info is local to a single selection. It is never transmitted on the wire.
type Info struct {
	Method string
	Active map[string]int
}
type infoKey struct{}

func WithInfo(ctx context.Context, info Info) context.Context {
	return context.WithValue(ctx, infoKey{}, info)
}
func FromContext(ctx context.Context) Info {
	info, _ := ctx.Value(infoKey{}).(Info)
	return info
}
