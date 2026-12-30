package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"time"
)

func (r *execution) process(job assignment) {
	c := job.claim
	interval := max(r.service.opts.leaseDuration/3, time.Nanosecond)
	// Store time may differ from local wall time. Use the request's
	// monotonic start as a conservative bound on the age of the lease.
	if r.reads.Err() == nil && time.Since(job.requested) >= interval {
		if err := r.extend(c.Lease, c.Task.Type, interval); err != nil {
			r.leaseError("extend", &c.Task, err)
			return
		}
	}
	if r.reads.Err() != nil {
		// This handler never ran. Even a forced stop can safely release it.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.work), r.service.opts.leaseDuration)
		defer cancel()
		err := c.Lease.Release(ctx)
		r.service.opts.emit(Event{Kind: EventSettlement, Operation: "release", TaskType: c.Task.Type, Err: err})
		r.leaseError("release", &c.Task, err)
		return
	}

	ctx, cancel := context.WithCancelCause(r.work)
	defer cancel(nil)
	finished := make(chan struct{})
	renewed := make(chan struct{})
	// Short attempts finish before the first renewal. Only start a
	// renewal goroutine for handlers still running at that point.
	timer := time.AfterFunc(interval, func() {
		defer close(renewed)
		r.renew(c, interval, cancel, finished)
	})
	o := &r.service.opts
	instrumented := o.observer != nil || len(o.execute) > 0
	var op operation
	if instrumented {
		op.start = time.Now()
		o.emit(Event{Kind: EventExecutionStart, TaskType: c.Task.Type, Delay: max(0, op.start.Sub(c.Task.RunAt))})
	}
	err := r.handle(ctx, c.Task, &op)
	if !timer.Stop() {
		// The callback may be starting or already inside Extend. Join it
		// before checking ownership or attempting settlement.
		close(finished)
		<-renewed
	}
	var action string
	var settleErr error
	cause := context.Cause(ctx)
	if cause == nil {
		action, settleErr = r.settle(c, err)
		o.emit(Event{Kind: EventSettlement, Operation: action, TaskType: c.Task.Type, Err: settleErr})
		r.leaseError(action, &c.Task, settleErr)
		if err != nil {
			r.report(r.failure("handle", &c.Task, err))
		}
	}
	if instrumented {
		result := Result{Err: err, HandlerErr: err, HandlerDuration: op.handlerDuration, Settlement: action, SettlementErr: settleErr, Duration: time.Since(op.start)}
		if cause != nil || settleErr != nil {
			result.Err = errors.Join(err, cause, settleErr)
		}
		o.emit(Event{Kind: EventExecutionEnd, TaskType: c.Task.Type, Duration: op.handlerDuration, Err: result.Err})
		op.finish(o, result)
	}
}

// An attempt owns its own renewal loop. A slow Extend cannot block other
// leases. Handler timeouts do not end renewal while the handler unwinds.
func (r *execution) renew(c Claim, interval time.Duration, cancelHandler context.CancelCauseFunc, finished <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-finished:
			return
		case <-r.work.Done():
			return
		default:
		}
		if err := r.extend(c.Lease, c.Task.Type, interval); err != nil {
			cancelHandler(err)
			r.leaseError("extend", &c.Task, err)
			return
		}
		select {
		case <-finished:
			return
		case <-r.work.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *execution) extend(l Lease, typ string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(r.work, timeout)
	defer cancel()
	o := &r.service.opts
	if o.observer == nil {
		return l.Extend(ctx, o.leaseDuration)
	}
	start := time.Now()
	err := l.Extend(ctx, o.leaseDuration)
	o.emit(Event{Kind: EventLeaseExtension, TaskType: typ, Duration: time.Since(start), Err: err})
	return err
}

func (r *execution) leaseError(op string, t *Task, err error) {
	if err == nil || (r.work.Err() != nil && errors.Is(err, r.work.Err())) {
		return
	}
	e := r.failure(op, t, err)
	if errors.Is(err, ErrLeaseLost) {
		r.report(e)
		return
	}
	r.fail(e)
}

func (r *execution) handle(ctx context.Context, task Task, op *operation) (err error) {
	if d := r.service.opts.handlerTimeout; d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v\n%s", ErrHandlerPanic, v, debug.Stack())
		}
	}()
	if chain := r.service.opts.execute; len(chain) > 0 {
		headers := maps.Clone(task.Headers)
		if headers == nil {
			headers = make(map[string]string)
		}
		op.info = r.service.opts.info("execute", &task, headers)
		ctx, err = op.enter(ctx, chain)
		if err != nil {
			return err
		}
	}
	// The handler must not be able to change the stored retry policy, the
	// settlement decision or the identity attached to runtime errors.
	snapshot := task.Clone()
	if !op.start.IsZero() {
		start := time.Now()
		defer func() { op.handlerDuration = time.Since(start) }()
	}
	err = r.service.handlers[task.Type].Handle(ctx, &snapshot)
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return errors.Join(err, ctx.Err())
	}
	return err
}

// Never repeat a terminal operation after an ambiguous store error.
func (r *execution) settle(c Claim, err error) (string, error) {
	if err == nil {
		return "complete", c.Lease.Complete(r.work)
	}
	t := &c.Task
	if t.FailureCount+1 >= t.Retry.MaxAttempts {
		return "fail", c.Lease.Fail(r.work, err.Error())
	}
	var delay time.Duration
	if backoff := t.Retry.Backoff; len(backoff) > 0 {
		delay = backoff[min(t.FailureCount, len(backoff)-1)]
	}
	return "retry", c.Lease.Retry(r.work, time.Now().Add(delay).UTC(), err.Error())
}
