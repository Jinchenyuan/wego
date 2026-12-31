package messaging

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

// A run is published before opening consumers so Stop can interrupt startup.
// Reads follow Start's context. Work already received has a separate lifetime
// so normal shutdown drains it before closing any consumer.
type consumerRuntime struct {
	opts options
	caps Capabilities

	reads     context.Context
	stopReads context.CancelFunc
	work      context.Context
	abort     context.CancelFunc
	done      chan struct{}

	started atomic.Bool
	failed  atomic.Bool
	wg      sync.WaitGroup
	mu      sync.Mutex
	result  error // published to waiters by closing done
}

type subscriptionRunner struct {
	run           *consumerRuntime
	sub           Subscription
	consumer      Consumer
	receiver      ownership.Receiver[ReceivedMessage]
	deferred      bool
	copySlots     chan struct{}
	leaseDuration time.Duration
}

// Start freezes registration and opens all consumers before launching workers.
// Canceling ctx initiates graceful shutdown. A failed start can be retried.
// A service that started successfully cannot be restarted.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.run != nil {
		s.mu.Unlock()
		return ErrRuntimeStarted
	}
	r := &consumerRuntime{opts: s.opts, caps: s.caps, done: make(chan struct{})}
	r.reads, r.stopReads = context.WithCancel(ctx)
	r.work, r.abort = context.WithCancel(context.WithoutCancel(ctx))
	s.run = r
	subs := s.subs // immutable until rollback
	s.mu.Unlock()

	runners, err := r.open(subs)
	if err != nil {
		r.stopReads()
		r.result = errors.Join(err, closeConsumers(runners))
		r.abort()
		s.mu.Lock()
		s.run = nil
		close(r.done)
		s.mu.Unlock()
		return r.result
	}
	r.started.Store(true)
	r.startStats(subs)
	for _, runner := range runners {
		runner.start()
	}
	go func() {
		<-r.reads.Done()
		r.wg.Wait()
		r.result = errors.Join(r.result, closeConsumers(runners))
		r.abort()
		close(r.done)
	}()
	return nil
}

func (r *consumerRuntime) open(subs []Subscription) ([]*subscriptionRunner, error) {
	runners := make([]*subscriptionRunner, 0, len(subs))
	for _, sub := range subs {
		if err := r.reads.Err(); err != nil {
			return runners, err
		}
		c, err := r.opts.stream.Subscribe(r.reads, ConsumerConfig{
			Topic: sub.Topic, Group: sub.Group, Consumer: sub.Consumer, DeliveryMode: r.opts.mode,
		})
		runner := &subscriptionRunner{run: r, sub: sub, consumer: c}
		if !isNil(c) {
			runners = append(runners, runner)
		}
		if err == nil {
			err = r.caps.ValidateConsumer(c)
		}
		if provider, ok := c.(LeaseProvider); err == nil && ok && r.caps.LeaseExtension && r.opts.mode == AtLeastOnce {
			runner.leaseDuration = provider.LeaseDuration()
			if runner.leaseDuration <= 0 {
				err = ErrInvalidConsumer
			}
		}
		if err != nil {
			r.opts.emit(Event{Kind: EventRuntimeError, Topic: sub.Topic, Group: sub.Group, Operation: "subscribe", Err: err})
			return runners, runner.failure("subscribe", nil, err)
		}
	}
	return runners, r.reads.Err()
}

func closeConsumers(runners []*subscriptionRunner) error {
	var result error
	for i := len(runners) - 1; i >= 0; i-- {
		runner := runners[i]
		if err := runner.consumer.Close(context.Background()); err != nil {
			e := runner.failure("close", nil, err)
			runner.run.report(e)
			result = errors.Join(result, e)
		}
	}
	return result
}

// CheckReady checks local runtime state without touching the backend. Failure
// is visible before draining completes. Wait returns the underlying error.
func (s *Service) CheckReady(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.RLock()
	r := s.run
	s.mu.RUnlock()
	if r == nil || !r.started.Load() {
		return ErrRuntimeNotStarted
	}
	if r.failed.Load() {
		return ErrRuntimeFailed
	}
	if r.reads.Err() != nil {
		return ErrRuntimeStopped
	}
	return nil
}

// Stop interrupts reads and awaits all accepted work and consumer cleanup.
// If ctx expires, in-flight handlers are canceled and cleanup continues.
// Stop is idempotent and never closes the caller-owned Stream.
func (s *Service) Stop(ctx context.Context) error {
	s.mu.RLock()
	r := s.run
	s.mu.RUnlock()
	if r == nil {
		return nil
	}
	r.stopReads()
	return r.wait(ctx, true)
}

// Wait returns the terminal runtime error, or nil after a clean shutdown.
// Canceling the wait does not affect consumption.
func (s *Service) Wait(ctx context.Context) error {
	s.mu.RLock()
	r := s.run
	s.mu.RUnlock()
	if r == nil {
		return ErrRuntimeNotStarted
	}
	return r.wait(ctx, false)
}

func (r *consumerRuntime) wait(ctx context.Context, force bool) error {
	// Prefer an already published result, even for an expired caller.
	select {
	case <-r.done:
		return r.result
	default:
	}
	select {
	case <-r.done:
		return r.result
	case <-ctx.Done():
		if force {
			r.abort()
		}
		return ctx.Err()
	}
}

func (p *subscriptionRunner) failure(op string, d *Delivery, err error) *RuntimeError {
	e := &RuntimeError{Operation: op, Topic: p.sub.Topic, Group: p.sub.Group, Consumer: p.sub.Consumer, Err: err}
	if d != nil {
		e.MessageID, e.Attempt = d.MessageID, d.Attempt
		if d.Consumer != "" {
			e.Consumer = d.Consumer
		}
	}
	return e
}

func (r *consumerRuntime) report(e *RuntimeError) {
	r.opts.report(e)
}

func (o *options) report(e *RuntimeError) {
	o.emit(Event{Kind: EventRuntimeError, Topic: e.Topic, Group: e.Group, Operation: e.Operation, Err: e.Err})
	if o.onError == nil {
		slog.Error("messaging runtime failure", "service", o.name, "error", e)
		return
	}
	defer func() {
		if v := recover(); v != nil {
			slog.Error("messaging error handler panicked", "panic", v, "error", e)
		}
	}()
	o.onError(*e)
}

func (r *consumerRuntime) fail(e *RuntimeError) {
	r.failed.Store(true)
	r.stopReads()
	r.mu.Lock()
	r.result = errors.Join(r.result, e)
	r.mu.Unlock()
	r.report(e)
}
