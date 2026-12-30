package messaging

import (
	"slices"
	"strings"
	"time"
)

type options struct {
	publish, consume []Middleware
	observer         Observer
	additional       []Observer
	statsInterval    time.Duration
	stream           Stream
	name             string
	mode             DeliveryMode
	retry            RetryPolicy
	handlerTimeout   time.Duration
	onError          func(RuntimeError)
}

// Option configures a Service. Middleware options append. Other settings use the last value.
type Option func(*options)

// WithStream supplies the required, caller-owned backend.
func WithStream(stream Stream) Option {
	return func(o *options) { o.stream = stream }
}

// WithName sets the service name. The default is "messaging".
func WithName(name string) Option {
	return func(o *options) { o.name = strings.TrimSpace(name) }
}

// WithDeliveryMode selects a single delivery mode for this service.
func WithDeliveryMode(mode DeliveryMode) Option {
	return func(o *options) { o.mode = mode }
}

// WithRetryPolicy sets the default retry policy for new subscriptions.
func WithRetryPolicy(policy RetryPolicy) Option {
	policy = policy.clone()
	return func(o *options) { o.retry = policy }
}

// WithHandlerTimeout sets a cooperative deadline for each handler call.
// Zero disables the deadline. The worker always waits for the handler to exit.
func WithHandlerTimeout(d time.Duration) Option {
	return func(o *options) { o.handlerTimeout = d }
}

// WithErrorHandler receives failures synchronously from runtime goroutines.
// The callback must be concurrency-safe and must not block or wait for the
// service to stop. A nil callback uses the default slog logger.
func WithErrorHandler(fn func(RuntimeError)) Option {
	return func(o *options) { o.onError = fn }
}

// WithPublishMiddleware appends hooks in registration order.
func WithPublishMiddleware(chain ...Middleware) Option {
	chain = slices.Clone(chain)
	return func(o *options) { o.publish = append(o.publish, chain...) }
}

// WithConsumeMiddleware appends hooks run on each delivery attempt.
func WithConsumeMiddleware(chain ...Middleware) Option {
	chain = slices.Clone(chain)
	return func(o *options) { o.consume = append(o.consume, chain...) }
}

// WithObserver installs an optional runtime observer.
func WithObserver(observer Observer) Option {
	return func(o *options) { o.observer = observer }
}

// WithAdditionalObserver appends an independent observer without replacing
// one installed by WithObserver. Each observer has its own panic boundary.
func WithAdditionalObserver(observer Observer) Option {
	return func(o *options) { o.additional = append(o.additional, observer) }
}

// WithGroupStats requests immediate and periodic named group snapshots.
// Zero selects 15 seconds. Collection requires an Observer and StatsProvider.
func WithGroupStats(interval time.Duration) Option {
	if interval == 0 {
		interval = 15 * time.Second
	}
	return func(o *options) { o.statsInterval = interval }
}
