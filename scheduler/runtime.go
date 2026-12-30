package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
)

// One execution owns all goroutines for a successful Start. The read
// context stops intake. Active handlers and lease renewals drain separately.
type execution struct {
	service   *Service
	reads     context.Context
	stopReads context.CancelFunc
	work      context.Context
	abort     context.CancelFunc
	wakeup    chan struct{}
	done      chan struct{}

	stats   sync.WaitGroup
	started atomic.Bool
	failed  atomic.Bool
	mu      sync.Mutex
	result  error // written under mu by workers, read by waiters after done
}

// Start checks store health and freezes registration. Producer-only services
// participate in the lifecycle without starting a poller or workers.
// A failed start can be retried. Canceling ctx initiates a graceful stop.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.run != nil {
		s.mu.Unlock()
		return ErrRuntimeStarted
	}
	if !s.opts.producerOnly && len(s.handlers) == 0 {
		s.mu.Unlock()
		return ErrHandlerRequired
	}
	r := &execution{service: s, wakeup: make(chan struct{}, 1), done: make(chan struct{})}
	r.reads, r.stopReads = context.WithCancel(ctx)
	r.work, r.abort = context.WithCancel(context.WithoutCancel(ctx))
	s.run = r
	s.mu.Unlock()

	// Publish the run before Ping so Stop can interrupt a slow startup.
	err := r.reads.Err()
	if health, ok := s.opts.store.(HealthChecker); ok && err == nil {
		if pingErr := health.Ping(r.reads); pingErr != nil {
			err = r.failure("ping", nil, pingErr)
			s.opts.emit(Event{Kind: EventRuntimeError, Operation: "ping", Err: pingErr})
		} else {
			err = r.reads.Err()
		}
	}
	if err != nil {
		r.stopReads()
		r.abort()
		r.result = err
		s.mu.Lock()
		s.run = nil
		close(r.done)
		s.mu.Unlock()
		return err
	}
	r.started.Store(true)
	if s.opts.statsInterval > 0 {
		r.stats.Go(r.collectStats)
	}
	if s.opts.producerOnly {
		context.AfterFunc(r.reads, r.finish)
	} else {
		go r.run()
	}
	return nil
}

// Keep the store alive until any in-flight snapshot has returned.
func (r *execution) finish() {
	r.stats.Wait()
	r.abort()
	close(r.done)
}

func (s *Service) current() *execution {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.run
}

// CheckReady reports local worker state without contacting the store.
func (s *Service) CheckReady(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r := s.current()
	switch {
	case r == nil || !r.started.Load():
		return ErrRuntimeNotStarted
	case r.failed.Load():
		return ErrRuntimeFailed
	case r.reads.Err() != nil:
		return ErrRuntimeStopped
	default:
		return nil
	}
}

// Stop stops intake and drains active attempts without closing the store.
// An expired ctx cancels active work. Use Wait to observe eventual cleanup.
func (s *Service) Stop(ctx context.Context) error {
	r := s.current()
	if r == nil {
		return nil
	}
	r.stopReads()
	return r.wait(ctx, true)
}

// Wait returns the terminal error. Canceling ctx only interrupts the wait.
func (s *Service) Wait(ctx context.Context) error {
	r := s.current()
	if r == nil {
		return ErrRuntimeNotStarted
	}
	return r.wait(ctx, false)
}

func (r *execution) wait(ctx context.Context, force bool) error {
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

// Coalesce writes made while polling or while all workers are occupied.
func (s *Service) wake() {
	if s.opts.producerOnly {
		return
	}
	if r := s.current(); r != nil {
		select {
		case r.wakeup <- struct{}{}:
		default:
		}
	}
}

func (r *execution) failure(op string, task *Task, err error) *RuntimeError {
	o := &r.service.opts
	e := &RuntimeError{Operation: op, WorkerID: o.workerID, Namespace: o.namespace, Err: err}
	if task != nil {
		e.TaskID, e.Type, e.Attempt = task.ID, task.Type, task.Attempt
	}
	return e
}

func (r *execution) fail(e *RuntimeError) {
	r.failed.Store(true)
	r.stopReads()
	r.mu.Lock()
	r.result = errors.Join(r.result, e)
	r.mu.Unlock()
	r.report(e)
}

func (r *execution) report(e *RuntimeError) {
	r.service.opts.report(e)
}

func (o *options) report(e *RuntimeError) {
	o.emit(Event{Kind: EventRuntimeError, Operation: e.Operation, TaskType: e.Type, Err: e.Err})
	if o.onError == nil {
		slog.Error("scheduler runtime failure", "service", o.name, "error", e)
		return
	}
	defer func() {
		if v := recover(); v != nil {
			slog.Error("scheduler error handler panicked", "panic", v, "error", e)
		}
	}()
	o.onError(*e)
}
