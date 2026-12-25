package direct

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/balance"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

var _ rpc.Client = (*ServiceClient)(nil)

// ServiceClient shares one watch per service and one lazy TCP pool per
// instance. It does not own the resolver. Calls select exactly one node.
type ServiceClient struct {
	resolver discovery.Resolver
	cfg      config
	ctx      context.Context
	cancel   context.CancelFunc
	once     sync.Once
	workers  sync.WaitGroup

	mu       sync.Mutex
	services map[string]*serviceState
	pools    map[*Pool]struct{} // includes draining pools with outstanding calls
}

type serviceState struct {
	ready       chan struct{}
	initialized bool
	nodes       []*target
	available   candidates
	filtered    candidates
	isolated    map[string]int // number of open method circuits among current targets
	selection   balance.State
	load        []int
	err         error
	failedAt    time.Time
}

type target struct {
	instance  discovery.Instance
	pool      *Pool
	active    int
	retired   bool
	transport circuit
	methods   map[string]*methodState
}

func NewServiceClient(resolver discovery.Resolver, opts ...Option) (*ServiceClient, error) {
	if rpc.IsNil(resolver) {
		return nil, rpc.ErrInvalidClient
	}
	cfg := configure(opts)
	if !cfg.selectorSet {
		cfg.selector = selector.RoundRobin()
	}
	if rpc.IsNil(cfg.selector) {
		return nil, rpc.ErrInvalidClient
	}
	if choices, ok := cfg.selector.(balance.Choices); ok {
		cfg.decay = choices.Decay
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ServiceClient{resolver: resolver, cfg: cfg, ctx: ctx, cancel: cancel,
		services: make(map[string]*serviceState), pools: make(map[*Pool]struct{})}, nil
}

// lookup starts at most one long-lived watch, independent of any one call.
func (c *ServiceClient) lookup(ctx context.Context, service string) (*serviceState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !discovery.ValidName(service) {
		return nil, discovery.ErrInvalidInstance
	}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	state := c.services[service]
	if state == nil {
		state = &serviceState{ready: make(chan struct{})}
		c.services[service] = state
		c.workers.Go(func() { c.follow(service, state) })
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, ErrClosed
	case <-state.ready:
		return state, nil
	}
}

func (s *serviceState) signal() {
	if !s.initialized {
		close(s.ready)
		s.initialized = true
	}
}

func (c *ServiceClient) follow(name string, s *serviceState) {
	delay := 20 * time.Millisecond
	for c.ctx.Err() == nil {
		err := c.resolver.Watch(c.ctx, name, func(items []discovery.Instance) {
			c.update(name, s, items)
			delay = 20 * time.Millisecond
		})
		if c.ctx.Err() != nil {
			return
		}
		if err == nil {
			err = io.EOF
		}
		c.mu.Lock()
		if s.err == nil {
			s.failedAt = time.Now()
		}
		s.err = err
		s.signal()
		c.mu.Unlock()
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(time.Second, 2*delay)
	}
}

// update publishes the whole replacement before closing obsolete sockets.
// A change of address for the same ID creates a new pool generation.
func (c *ServiceClient) update(name string, s *serviceState, items []discovery.Instance) {
	next := make(map[string]discovery.Instance, len(items))
	for _, n := range items {
		if n.Service == name && n.Validate() == nil {
			next[n.ID] = n
		}
	}
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	nodes := make([]*target, 0, len(next))
	var closePools []*Pool
	for _, old := range s.nodes {
		n := old.instance
		if replacement, ok := next[n.ID]; ok && replacement.Address == n.Address {
			// Weight-only updates preserve the connection pool and health history.
			old.instance = replacement
			nodes = append(nodes, old)
			delete(next, n.ID)
			continue
		}
		old.retired = true
		for name, m := range old.methods {
			if !m.retryAt.IsZero() {
				s.recovered(name)
			}
		}
		if old.active == 0 && old.pool != nil {
			delete(c.pools, old.pool)
			closePools = append(closePools, old.pool)
		}
	}
	for _, n := range next {
		nodes = append(nodes, &target{instance: n})
	}
	slices.SortFunc(nodes, func(a, b *target) int { return strings.Compare(a.instance.ID, b.instance.ID) })
	s.nodes = nodes
	s.invalidate()
	s.load = nil
	s.err = nil
	s.signal()
	c.mu.Unlock()
	for _, p := range closePools {
		p.Close()
	}
}

func (c *ServiceClient) usable(s *serviceState) error {
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	if s.err != nil && (len(s.nodes) == 0 || time.Since(s.failedAt) >= c.cfg.stale) {
		return fmt.Errorf("%w: %w", discovery.ErrUnavailable, s.err)
	}
	return nil
}

// Instances subscribes if necessary and returns an owned, ID-sorted snapshot.
// An empty snapshot is valid and keeps watching for providers.
func (c *ServiceClient) Instances(ctx context.Context, service string) ([]discovery.Instance, error) {
	s, err := c.lookup(ctx, service)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usable(s); err != nil {
		return nil, err
	}
	out := make([]discovery.Instance, len(s.nodes))
	for i, n := range s.nodes {
		out[i] = n.instance
	}
	return out, nil
}

func (c *ServiceClient) release(s *serviceState, n reservation, health nodeHealth) []RoutingEvent {
	var events []RoutingEvent
	c.mu.Lock()
	n.active--
	if n.method != nil {
		n.method.active--
		if c.cfg.decay > 0 {
			n.observe(c.cfg.decay, health)
		}
	}
	report := c.cfg.routing != nil && !n.retired
	if d := c.cfg.outliers; d != nil {
		events = n.complete(s, d, health, report)
	} else if health == nodeFailed {
		if report && !time.Now().Before(n.transport.retryAt) {
			events = append(events, RoutingEvent{Kind: RouteIsolated, Service: n.instance.Service, InstanceID: n.instance.ID, Scope: "transport", Reason: "transport_error"})
		}
		s.available = candidates{}
		n.transport.cooldown = min(3*time.Second, max(100*time.Millisecond, 2*n.transport.cooldown))
		n.transport.retryAt = time.Now().Add(n.transport.cooldown)
	} else if health == nodeReached && !n.transport.retryAt.IsZero() {
		s.available = candidates{}
		n.transport.cooldown = 0
		n.transport.retryAt = time.Time{}
		if report {
			events = n.transitions(events, "", false, &n.transport, health, "")
		}
	}
	retire := n.retired && n.active == 0
	c.mu.Unlock()
	if retire {
		// Keep the pool visible to concurrent Close until its workers exit.
		n.pool.Close()
		c.mu.Lock()
		delete(c.pools, n.pool)
		c.mu.Unlock()
	}
	return events
}

func (c *ServiceClient) Call(ctx context.Context, service, method string, req, rsp any, opts ...rpc.CallOption) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	o, until := c.cfg.callOptions(ctx, opts)
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	if len(c.cfg.clientChain) != 0 {
		var done completions
		ctx, done, err = begin(ctx, rpc.CallInfo{Service: service, Method: method, Codec: o.Codec}, c.cfg.clientChain)
		defer done.finishClient(&err, rsp)
		if err != nil {
			return err
		}
		until = callDeadline(ctx, until)
	}
	s, err := c.lookup(ctx, service)
	if err != nil {
		return err
	}
	n, err := c.pick(ctx, method, s)
	if err != nil {
		return err
	}
	var health nodeHealth
	defer func() {
		for _, e := range c.release(s, n, health) {
			c.cfg.routing.emit(ctx, e)
		}
	}()
	health, err = n.pool.call(ctx, service, method, req, rsp, o, until, &n.rtt)
	return err
}

// Close stops every watch and interrupts I/O on current and retiring pools.
func (c *ServiceClient) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.cancel()
		pools := make([]*Pool, 0, len(c.pools))
		for p := range c.pools {
			pools = append(pools, p)
		}
		clear(c.services)
		clear(c.pools)
		c.mu.Unlock()
		for _, p := range pools {
			p.Close()
		}
		c.workers.Wait()
	})
	return nil
}
