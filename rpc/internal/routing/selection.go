package routing

import (
	"context"
	"slices"
	"time"

	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/balance"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

// A snapshot keeps each immutable instance value paired with the exact
// target generation it came from. Never modify published slices in place.
type candidates struct {
	targets []*Target
	nodes   []discovery.Instance
	expires time.Time
	method  string
}

// Unaffected methods keep sharing one snapshot during partial outages.
// Retain at most one extra filtered slice pair regardless of method count.
func (s *State) invalidate() {
	s.available, s.filtered = candidates{}, candidates{}
}

func (s *State) recovered(name string) {
	s.isolated[name]--
	if s.isolated[name] == 0 {
		delete(s.isolated, name)
	}
}

// Rebuild only on membership/health changes or the earliest cooldown expiry.
// The client lock protects the cache. Prepare copies headers before unlocking.
func (s *State) eligible(method string) *candidates {
	set := &s.available
	filtered := len(s.isolated) > 0 && s.isolated[method] != 0
	if filtered {
		set = &s.filtered
	}
	if set.nodes != nil && (!filtered || set.method == method) && (set.expires.IsZero() || time.Now().Before(set.expires)) {
		return set
	}
	now := time.Now()
	*set = candidates{
		targets: make([]*Target, 0, len(s.nodes)),
		nodes:   make([]discovery.Instance, 0, len(s.nodes)),
	}
	if filtered {
		set.method = method
	}
	for _, t := range s.nodes {
		if set.exclude(&t.transport, now, s.outliers) {
			continue
		}
		if filtered {
			if m := t.methods[method]; m != nil && set.exclude(&m.circuit, now, s.outliers) {
				continue
			}
		}
		set.targets = append(set.targets, t)
		set.nodes = append(set.nodes, t.instance)
	}
	return set
}

func (set *candidates) exclude(b *circuit, now time.Time, d *Outliers) bool {
	if !b.blocked(now, d) {
		return false
	}
	if now.Before(b.retryAt) && (set.expires.IsZero() || b.retryAt.Before(set.expires)) {
		set.expires = b.retryAt
	}
	return true
}

// Pick resolves context-free policies immediately. A non-nil second result
// requires Prepare under the same lock, followed by Selection.Run outside it.
func (s *State) Pick(method string) (*Target, *candidates, error) {
	if len(s.nodes) == 0 {
		return nil, nil, discovery.ErrNoInstances
	}
	set := s.eligible(method)
	targets, nodes := set.targets, set.nodes
	if len(nodes) == 0 {
		return nil, nil, discovery.ErrUnavailable
	}
	// Only the runtime's own context-free policies can run under the lock.
	// Least-in-flight observes and reserves capacity in one critical section.
	if _, ok := s.policy.(balance.Choices); ok {
		return s.pickPair(targets, method), nil, nil
	}
	if policy, ok := s.policy.(*balance.Builtin); ok {
		if policy.Policy == balance.LeastInFlight {
			if cap(s.load) < len(nodes) {
				s.load = make([]int, len(nodes))
			}
			s.load = s.load[:len(nodes)]
			for i, n := range targets {
				s.load[i] = n.active
			}
		}
		i := s.selection.Pick(policy.Policy, nodes, s.load)
		return targets[i], nil, nil
	}

	return nil, set, nil
}

// Selection captures the original candidates and their generations.
// A custom selector gets its own input and a point-in-time load map.
type Selection struct {
	policy  selector.Selector
	targets []*Target
	nodes   []discovery.Instance
	info    balance.Info
}

func (s *State) Prepare(set *candidates, method string) Selection {
	p := Selection{policy: s.policy, targets: set.targets, nodes: set.nodes}
	if _, ok := s.policy.(balance.Route); !ok {
		active := make(map[string]int, len(set.nodes))
		for i, n := range set.targets {
			active[set.nodes[i].ID] = n.active
		}
		p.info = balance.Info{Method: method, Active: active}
	}
	return p
}

// Run never reads mutable target state. A selector can reenter the client,
// retain its input or block until either context is canceled.
func (p *Selection) Run(ctx, lifetime context.Context) (int, error) {
	if route, ok := p.policy.(balance.Route); ok {
		return route.Pick(ctx, p.nodes)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(lifetime, cancel)
	defer stop()
	defer cancel()
	choice, err := p.policy.Select(balance.WithInfo(ctx, p.info), slices.Clone(p.nodes))
	if err != nil {
		return -1, err
	}
	i := slices.Index(p.nodes, choice)
	if i < 0 {
		return -1, selector.ErrInvalidSelection
	}
	return i, nil
}

// Confirm rechecks identity and probe budgets after an unlocked selection.
func (s *State) Confirm(p *Selection, i int, method string) (*Target, error) {
	n := p.targets[i]
	now := time.Now()
	if n.retired || n.instance != p.nodes[i] || n.transport.blocked(now, s.outliers) {
		return nil, discovery.ErrUnavailable
	}
	if m := n.methods[method]; m != nil && m.blocked(now, s.outliers) {
		return nil, discovery.ErrUnavailable
	}
	return n, nil
}
