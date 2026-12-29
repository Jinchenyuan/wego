package direct

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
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
	services map[string]*serviceState  // nil after Close
	pools    map[*routing.Target]*Pool // includes draining pools with outstanding calls
}

type serviceState struct {
	ready       chan struct{}
	initialized bool
	routes      routing.State
	pools       []*Pool // indexed by current membership, rebuilt on discovery updates
	err         error
	failedAt    time.Time
}

func (c *ServiceClient) newService() *serviceState {
	return &serviceState{ready: make(chan struct{}), routes: routing.New(c.cfg.selector, c.cfg.outliers, c.cfg.routing != nil)}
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
	cfg.measureRTT = routing.Decay(cfg.selector) > 0
	ctx, cancel := context.WithCancel(context.Background())
	return &ServiceClient{resolver: resolver, cfg: cfg, ctx: ctx, cancel: cancel,
		services: make(map[string]*serviceState), pools: make(map[*routing.Target]*Pool)}, nil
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
		state = c.newService()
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
	next := routing.Membership(name, items)
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	var closePools []*Pool
	for _, old := range s.routes.Update(next) {
		if pool := c.pools[old]; pool != nil {
			delete(c.pools, old)
			closePools = append(closePools, pool)
		}
	}
	// Cache pool pointers in membership order so a call never hashes a
	// target. The client map also owns pools draining after replacement.
	if len(s.pools) != s.routes.Len() {
		s.pools = make([]*Pool, s.routes.Len())
	}
	for i := range s.pools {
		s.pools[i] = c.pools[s.routes.Target(i)]
	}
	s.err = nil
	s.signal()
	c.mu.Unlock()
	for _, p := range closePools {
		p.Close()
	}
}

func (c *ServiceClient) usable(s *serviceState) error {
	if c.services == nil {
		return ErrClosed
	}
	if s.err != nil {
		return s.checkStale(c.cfg.stale)
	}
	return nil
}

func (s *serviceState) checkStale(stale time.Duration) error {
	if s.routes.Len() == 0 || time.Since(s.failedAt) >= stale {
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
	return s.routes.Instances(), nil
}

func (c *ServiceClient) release(s *serviceState, n reservation, health routing.Outcome) []routing.Event {
	c.mu.Lock()
	events := s.routes.Release(&n.Reservation, health)
	retire := n.Drained()
	c.mu.Unlock()
	if retire {
		// Keep the pool visible to concurrent Close until its workers exit.
		n.pool.Close()
		c.mu.Lock()
		delete(c.pools, n.Target)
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
	var health routing.Outcome
	defer func() {
		for _, e := range c.release(s, n, health) {
			c.cfg.routing.emit(ctx, e)
		}
	}()
	health, err = n.pool.call(ctx, service, method, req, rsp, o, until, &n.RTT)
	return err
}

// Close stops every watch and interrupts I/O on current and retiring pools.
func (c *ServiceClient) Close() error {
	c.once.Do(func() {
		c.mu.Lock()
		c.cancel()
		pools := make([]*Pool, 0, len(c.pools))
		for _, p := range c.pools {
			pools = append(pools, p)
		}
		c.services = nil
		clear(c.pools)
		c.mu.Unlock()
		for _, p := range pools {
			p.Close()
		}
		c.workers.Wait()
	})
	return nil
}
