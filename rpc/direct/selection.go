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
	method  string
}

// Unaffected methods keep sharing one snapshot during partial outages.
// Retain at most one extra filtered slice pair regardless of method count.
func (s *serviceState) invalidate() {
	s.available, s.filtered = candidates{}, candidates{}
}

func (s *serviceState) recovered(name string) {
	s.isolated[name]--
	if s.isolated[name] == 0 {
		delete(s.isolated, name)
	}
}

// Rebuild only on membership/health changes or the earliest cooldown expiry.
// The cache is protected by c.mu. Callers copy slice headers before unlocking.
func (s *serviceState) eligible(method string, d *outlierConfig) *candidates {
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
		targets: make([]*target, 0, len(s.nodes)),
		nodes:   make([]discovery.Instance, 0, len(s.nodes)),
	}
	if filtered {
		set.method = method
	}
	for _, t := range s.nodes {
		if set.exclude(&t.transport, now, d) {
			continue
		}
		if filtered {
			if m := t.methods[method]; m != nil && set.exclude(&m.circuit, now, d) {
				continue
			}
		}
		set.targets = append(set.targets, t)
		set.nodes = append(set.nodes, t.instance)
	}
	return set
}

func (set *candidates) exclude(b *circuit, now time.Time, d *outlierConfig) bool {
	if !b.blocked(now, d) {
		return false
	}
	if now.Before(b.retryAt) && (set.expires.IsZero() || b.retryAt.Before(set.expires)) {
		set.expires = b.retryAt
	}
	return true
}

// reserve is called with c.mu held. It only creates an idle pool. Dialing
// happens outside the lock when the caller acquires a connection.
func (c *ServiceClient) reserve(s *serviceState, n *target, method string) reservation {
	if n.pool == nil {
		n.pool = newPool(n.instance.Address, c.cfg)
		c.pools[n.pool] = struct{}{}
		if c.cfg.outliers != nil {
			n.pool.onFailure = func(err error) func() { return c.connectionFailed(s, n, err) }
		}
	}
	n.active++
	r := reservation{target: n}
	if c.cfg.outliers != nil || c.cfg.decay > 0 {
		r.admit(s, method, c.cfg.outliers != nil)
	}
	return r
}

func (c *ServiceClient) pick(ctx context.Context, method string, s *serviceState) (reservation, error) {
	c.mu.Lock()
	if err := c.usable(s); err != nil {
		c.mu.Unlock()
		return reservation{}, err
	}
	if len(s.nodes) == 0 {
		c.mu.Unlock()
		return reservation{}, discovery.ErrNoInstances
	}
	set := s.eligible(method, c.cfg.outliers)
	targets, nodes := set.targets, set.nodes
	if len(nodes) == 0 {
		service := s.nodes[0].instance.Service
		c.mu.Unlock()
		if c.cfg.routing != nil {
			c.cfg.routing.emit(ctx, RoutingEvent{Kind: RouteNoEligible, Service: service, Method: method})
		}
		return reservation{}, discovery.ErrUnavailable
	}

	// Only the runtime's own context-free policies can run under the lock.
	// Least-in-flight observes and reserves capacity in one critical section.
	if _, ok := c.cfg.selector.(balance.Choices); ok {
		return c.assign(ctx, s, c.pickPair(targets, method), method), nil
	}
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
		return c.assign(ctx, s, targets[i], method), nil
	}
	var choice discovery.Instance
	var err error
	if route, ok := c.cfg.selector.(balance.Route); ok {
		// Built-in context routing only reads the immutable snapshot.
		c.mu.Unlock()
		choice, err = route.Select(ctx, nodes)
	} else {
		active := make(map[string]int, len(nodes))
		for i, n := range targets {
			active[nodes[i].ID] = n.active
		}
		c.mu.Unlock()
		choice, err = c.selectCustom(ctx, nodes, balance.Info{Method: method, Active: active})
	}
	if ctx.Err() != nil {
		return reservation{}, ctx.Err()
	}
	if c.ctx.Err() != nil {
		return reservation{}, ErrClosed
	}
	if err != nil {
		return reservation{}, err
	}
	i := slices.Index(nodes, choice)
	if i < 0 {
		return reservation{}, selector.ErrInvalidSelection
	}

	c.mu.Lock()
	if err := c.usable(s); err != nil {
		c.mu.Unlock()
		return reservation{}, err
	}
	n := targets[i]
	now := time.Now()
	if n.retired || n.instance != choice || n.transport.blocked(now, c.cfg.outliers) {
		c.mu.Unlock()
		return reservation{}, discovery.ErrUnavailable
	}
	if m := n.methods[method]; m != nil && m.blocked(now, c.cfg.outliers) {
		c.mu.Unlock()
		return reservation{}, discovery.ErrUnavailable
	}
	return c.assign(ctx, s, n, method), nil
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
