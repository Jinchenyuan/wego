// Package direct provides unary RPC over TCP, with either a
// serial connection or a multiplexed connection pool. Calls are never retried.
package direct

import (
	"errors"
	"time"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/discovery"
	"github.com/Jinchenyuan/wego/rpc/internal/protocol"
	"github.com/Jinchenyuan/wego/rpc/internal/routing"
	"github.com/Jinchenyuan/wego/rpc/selector"
)

var (
	ErrClosed       = errors.New("rpc: closed")
	ErrResponse     = errors.New("rpc: mismatched response")
	ErrBusy         = errors.New("rpc: connection pool saturated")
	ErrDraining     = errors.New("rpc: connection draining")
	ErrHeartbeat    = errors.New("rpc: heartbeat timeout")
	ErrRegistration = rpc.ErrRegistration
	ErrStarted      = errors.New("rpc: server already started")
)

// Error is a public framework error received in a complete response.
// Typed business errors belong in the response body.
type Error struct{ Code, Message string }

func (e *Error) Error() string {
	if e.Message == "" {
		return "rpc: " + e.Code
	}
	return "rpc: " + e.Code + ": " + e.Message
}

type config struct {
	routing                               RoutingObserver
	measureRTT                            bool // Only service clients with latency feedback need wire timestamps.
	outliers                              *routing.Outliers
	clientChain, serverChain              []rpc.Interceptor
	selector                              selector.Selector
	selectorSet                           bool
	weight                                uint16
	registry                              discovery.Registry
	registrySet                           bool
	instanceID, advertise                 string
	stale                                 time.Duration
	dial, request, idle                   time.Duration
	maxConnections                        int
	poolSize, inFlight, waiters, handlers int
	heartbeat, pongTimeout                time.Duration
	limits                                protocol.Limits
}

// Option configures a client or server. Nonpositive values select defaults.
type Option func(*config)

func WithDialTimeout(d time.Duration) Option    { return func(c *config) { c.dial = d } }
func WithRequestTimeout(d time.Duration) Option { return func(c *config) { c.request = d } }
func WithIdleTimeout(d time.Duration) Option    { return func(c *config) { c.idle = d } }
func WithMaxConnections(n int) Option           { return func(c *config) { c.maxConnections = n } }
func WithLimits(metadata uint16, body uint32) Option {
	return func(c *config) { c.limits = protocol.Limits{MaxMetadata: metadata, MaxBody: body} }
}

func configure(opts []Option) config {
	c := config{heartbeat: 15 * time.Second}
	for _, opt := range opts {
		opt(&c)
	}
	if c.stale <= 0 {
		c.stale = 30 * time.Second
	}
	if c.dial <= 0 {
		c.dial = 3 * time.Second
	}
	if c.request <= 0 {
		c.request = 5 * time.Second
	}
	if c.idle <= 0 {
		c.idle = time.Minute
	}
	if c.maxConnections <= 0 {
		c.maxConnections = 1024
	}
	if c.poolSize <= 0 {
		c.poolSize = 2
	}
	if c.inFlight <= 0 {
		c.inFlight = 64
	}
	if c.waiters <= 0 {
		c.waiters = 256
	}
	if c.handlers <= 0 {
		c.handlers = 1024
	}
	if c.pongTimeout <= 0 {
		c.pongTimeout = 5 * time.Second
	}
	return c
}

// WithPoolSize bounds the TCP connections to one address. DialPool opens
// the first eagerly and adds others only on concurrent demand.
func WithPoolSize(n int) Option { return func(c *config) { c.poolSize = n } }

// WithMaxInFlight limits concurrent requests per multiplexed connection.
func WithMaxInFlight(n int) Option { return func(c *config) { c.inFlight = n } }

// WithMaxWaiters bounds callers waiting for a pool slot.
func WithMaxWaiters(n int) Option { return func(c *config) { c.waiters = n } }

// WithMaxHandlers bounds dispatch across all connections to a mux server.
func WithMaxHandlers(n int) Option { return func(c *config) { c.handlers = n } }

// WithHeartbeat configures client Ping/Pong. A nonpositive interval disables probes.
func WithHeartbeat(interval, timeout time.Duration) Option {
	return func(c *config) { c.heartbeat = interval; c.pongTimeout = timeout }
}

// WithRegistry publishes all services of a multiplexed server after binding.
func WithRegistry(r discovery.Registry) Option {
	return func(c *config) { c.registry, c.registrySet = r, true }
}

// WithInstanceID sets a stable ID. Otherwise each server generates one.
func WithInstanceID(id string) Option { return func(c *config) { c.instanceID = id } }

// WithAdvertiseAddress overrides the listener's address for discovery.
// A port of zero uses the actual bound port.
func WithAdvertiseAddress(addr string) Option { return func(c *config) { c.advertise = addr } }

// WithStaleTimeout bounds use of the last snapshot after a resolver failure.
func WithStaleTimeout(d time.Duration) Option { return func(c *config) { c.stale = d } }

// WithSelector sets the selection policy for a ServiceClient. The default
// is round robin. Custom selectors may run concurrently across services.
func WithSelector(s selector.Selector) Option {
	return func(c *config) { c.selector, c.selectorSet = s, true }
}

// WithWeight publishes a server's relative weight for weighted round robin.
// Zero uses the default weight of one.
func WithWeight(weight uint16) Option {
	return func(c *config) { c.weight = weight }
}
