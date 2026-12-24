package direct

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
	targets []*target
	nodes   []discovery.Instance
	expires time.Time
}

// Rebuild only on membership/health changes or the earliest cooldown expiry.
// Both selection and cache invalidation are protected by c.mu.
func (s *serviceState) eligible() candidates {
	cached := s.available
	if cached.nodes != nil && (cached.expires.IsZero() || time.Now().Before(cached.expires)) {
		return cached
	}
	now := time.Now()
	next := candidates{
		targets: make([]*target, 0, len(s.nodes)),
		nodes:   make([]discovery.Instance, 0, len(s.nodes)),
	}
	for _, t := range s.nodes {
		if now.Before(t.retryAt) {
			if next.expires.IsZero() || t.retryAt.Before(next.expires) {
				next.expires = t.retryAt
			}
			continue
		}
		next.targets = append(next.targets, t)
		next.nodes = append(next.nodes, t.instance)
	}
	s.available = next
	return next
}

// reserve is called with c.mu held. It only creates an idle pool. Dialing
// happens outside the lock when the caller acquires a connection.
func (c *ServiceClient) reserve(n *target) *target {
	if n.pool == nil {
		n.pool = newPool(n.instance.Address, c.cfg)
		c.pools[n.pool] = struct{}{}
	}
	n.active++
	return n
}

func (c *ServiceClient) pick(ctx context.Context, method string, s *serviceState) (*target, error) {
	c.mu.Lock()
	if err := c.usable(s); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	if len(s.nodes) == 0 {
		c.mu.Unlock()
		return nil, discovery.ErrNoInstances
	}
	set := s.eligible()
	targets, nodes := set.targets, set.nodes
	if len(nodes) == 0 {
		c.mu.Unlock()
		return nil, discovery.ErrUnavailable
	}

	// Only the runtime's own context-free policies can run under the lock.
	// Least-in-flight observes and reserves capacity in one critical section.
	if policy, ok := c.cfg.selector.(*balance.Builtin); ok {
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
		n := c.reserve(targets[i])
		c.mu.Unlock()
		return n, nil
	}
	var choice discovery.Instance
	var err error
	if route, ok := c.cfg.selector.(balance.Route); ok {
		// Built-in context routing only reads the immutable snapshot.
		c.mu.Unlock()
		choice, err = route(ctx, nodes)
	} else {
		active := make(map[string]int, len(nodes))
		for i, n := range targets {
			active[nodes[i].ID] = n.active
		}
		c.mu.Unlock()
		choice, err = c.selectCustom(ctx, nodes, balance.Info{Method: method, Active: active})
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.ctx.Err() != nil {
		return nil, ErrClosed
	}
	if err != nil {
		return nil, err
	}
	i := slices.Index(nodes, choice)
	if i < 0 {
		return nil, selector.ErrInvalidSelection
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usable(s); err != nil {
		return nil, err
	}
	n := targets[i]
	if n.retired || n.instance != choice || time.Now().Before(n.retryAt) {
		return nil, discovery.ErrUnavailable
	}
	return c.reserve(n), nil
}

// A custom selector may call Instances, block, sort its input or retain it.
// Cancel its context on client close and keep the original list private.
func (c *ServiceClient) selectCustom(ctx context.Context, nodes []discovery.Instance, info balance.Info) (discovery.Instance, error) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return c.cfg.selector.Select(balance.WithInfo(ctx, info), slices.Clone(nodes))
}
