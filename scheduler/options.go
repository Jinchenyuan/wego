package scheduler

import (
	"reflect"
	"slices"
	"strings"
	"time"
)

type options struct {
	name              string
	namespace         string
	store             Store
	retry             RetryPolicy
	workerID          string
	producerOnly      bool
	concurrency       int
	pollInterval      time.Duration
	leaseDuration     time.Duration
	handlerTimeout    time.Duration
	onError           func(RuntimeError)
	schedule, execute []Middleware
	observer          Observer
	additional        []Observer
	statsInterval     time.Duration
}

// Option configures a service. Middleware and additional observers append.
// Later options override earlier settings for other fields.
type Option func(*options)

// WithStore supplies a required, application-owned store.
func WithStore(store Store) Option {
	return func(o *options) { o.store = store }
}

// WithName sets the service name. Naming a service does not change which
// tasks it can access. Use WithNamespace to isolate tasks.
func WithName(name string) Option {
	return func(o *options) { o.name = strings.TrimSpace(name) }
}

// WithNamespace sets the case-sensitive task namespace, defaulting to "default".
func WithNamespace(namespace string) Option {
	return func(o *options) { o.namespace = strings.TrimSpace(namespace) }
}

// WithRetryPolicy sets the default policy for newly scheduled tasks.
func WithRetryPolicy(policy RetryPolicy) Option {
	policy = policy.clone()
	return func(o *options) { o.retry = policy }
}

// WithProducerOnly makes Start check store readiness without polling or
// running workers. Such a service rejects handler registration. Scheduling
// and task management remain available without calling Start.
func WithProducerOnly(enabled bool) Option {
	return func(o *options) { o.producerOnly = enabled }
}

// WithConcurrency sets the maximum number of active claims. The default is one.
func WithConcurrency(n int) Option {
	return func(o *options) { o.concurrency = n }
}

// WithWorkerID identifies this service in claim requests. The default is random.
func WithWorkerID(id string) Option {
	return func(o *options) { o.workerID = strings.TrimSpace(id) }
}

// WithPollInterval sets the delay after an empty claim. The default is one second.
func WithPollInterval(d time.Duration) Option {
	return func(o *options) { o.pollInterval = d }
}

// WithLeaseDuration sets the initial and renewed lease. The default is 30 seconds.
func WithLeaseDuration(d time.Duration) Option {
	return func(o *options) { o.leaseDuration = d }
}

// WithHandlerTimeout sets a cooperative deadline per attempt. Zero disables it.
func WithHandlerTimeout(d time.Duration) Option {
	return func(o *options) { o.handlerTimeout = d }
}

// WithErrorHandler replaces slog error reporting. The callback may run
// concurrently and must not wait for Stop or Wait.
func WithErrorHandler(fn func(RuntimeError)) Option {
	return func(o *options) { o.onError = fn }
}

// A Store or Handler can hold a typed nil, including a nil HandlerFunc.
func isNil(v any) bool {
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

// WithScheduleMiddleware appends hooks for validated tasks before creation.
func WithScheduleMiddleware(chain ...Middleware) Option {
	chain = slices.Clone(chain)
	return func(o *options) { o.schedule = append(o.schedule, chain...) }
}

// WithExecuteMiddleware appends hooks invoked on each execution attempt.
func WithExecuteMiddleware(chain ...Middleware) Option {
	chain = slices.Clone(chain)
	return func(o *options) { o.execute = append(o.execute, chain...) }
}

// WithObserver sets the primary observer. Passing nil clears it.
func WithObserver(observer Observer) Option {
	return func(o *options) { o.observer = observer }
}

// WithAdditionalObserver preserves observers installed by the caller.
func WithAdditionalObserver(observer Observer) Option {
	return func(o *options) { o.additional = append(o.additional, observer) }
}

// WithStoreStats enables periodic namespace snapshots after Start. Zero
// disables collection. A positive interval requires an observer and StatsProvider.
func WithStoreStats(interval time.Duration) Option {
	return func(o *options) { o.statsInterval = interval }
}

func (o *options) validateObservation() error {
	for _, chain := range [][]Middleware{o.schedule, o.execute} {
		for _, hook := range chain {
			if hook == nil {
				return ErrInvalidOption
			}
		}
	}
	for _, observer := range o.additional {
		if isNil(observer) {
			return ErrInvalidOption
		}
	}
	if o.observer == nil && len(o.additional) > 0 {
		o.observer, o.additional = o.additional[0], o.additional[1:]
	}
	if o.statsInterval < 0 || (o.observer != nil || o.statsInterval > 0) && isNil(o.observer) {
		return ErrInvalidOption
	}
	if _, ok := o.store.(StatsProvider); o.statsInterval > 0 && !ok {
		return ErrStatsUnsupported
	}
	return nil
}
