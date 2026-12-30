package messaging

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"sync"
	"time"
)

func (p *subscriptionRunner) start() {
	n := p.sub.Concurrency
	var slots []leaseSlot
	drained := make(chan struct{})
	if p.leaseDuration > 0 {
		slots = make([]leaseSlot, n)
		p.run.wg.Go(func() { p.renew(slots, drained) })
	}
	if n == 1 {
		// With one slot the receiver cannot read ahead during handling.
		// Run inline and keep the independent renewal loop alive.
		p.run.wg.Go(func() {
			var slot *leaseSlot
			if slots != nil {
				slot = &slots[0]
			}
			p.receive(nil, nil, slot)
			close(drained)
		})
		return
	}
	jobs := make(chan ReceivedMessage)
	finished := make(chan struct{}, n)
	var workers sync.WaitGroup
	for i := range n {
		workers.Go(func() {
			var slot *leaseSlot
			if slots != nil {
				slot = &slots[i]
			}
			for msg := range jobs {
				p.process(msg, slot)
				finished <- struct{}{}
			}
		})
	}
	p.run.wg.Go(func() {
		p.receive(jobs, finished, nil)
		close(jobs)
		workers.Wait()
		close(drained)
	})
}

// A single receiver owns the free-slot count. It reserves up to free slots
// per read. Workers return slots only after settlement, including during drain.
// The completion channel can hold every slot even after the receiver exits.
func (p *subscriptionRunner) receive(jobs chan<- ReceivedMessage, finished <-chan struct{}, inline *leaseSlot) {
	r := p.run
	free := p.sub.Concurrency
	failures := 0
	for {
		if free == 0 {
			select {
			case <-r.reads.Done():
				return
			case <-finished:
				free++
			}
		}
		for len(finished) > 0 {
			<-finished
			free++
		}
		if r.reads.Err() != nil {
			return
		}
		var start time.Time
		if r.opts.observer != nil {
			start = time.Now()
		}
		batch, err := p.consumer.Receive(r.reads, free)
		if r.opts.observer != nil {
			r.opts.emit(Event{Kind: EventReceive, Topic: p.sub.Topic, Group: p.sub.Group, Duration: time.Since(start), Err: err})
		}
		if len(batch) > free || (len(batch) != 0 && err != nil) {
			r.fail(p.failure("receive", nil, errors.Join(ErrInvalidDelivery, err)))
			return
		}
		if err != nil {
			if r.reads.Err() != nil && errors.Is(err, r.reads.Err()) {
				return
			}
			e := p.failure("receive", nil, err)
			if failures >= 3 || errors.Is(err, ErrStreamClosed) || errors.Is(err, ErrConsumerClosed) ||
				errors.Is(err, ErrInvalidDelivery) || errors.Is(err, ErrInvalidConsumer) {
				r.fail(e)
				return
			}
			r.report(e)
			waitRead(r.reads, 100*time.Millisecond<<failures)
			failures++
			continue
		}
		failures = 0
		if len(batch) == 0 {
			// A polling backend may time out without a message.
			waitRead(r.reads, 100*time.Millisecond)
			continue
		}
		free -= len(batch)
		for _, msg := range batch {
			d := &msg.Delivery
			err := r.caps.ValidateDelivery(r.opts.mode, msg)
			if err == nil && (d.Topic != p.sub.Topic || d.Group != p.sub.Group ||
				(p.sub.Consumer != "" && d.Consumer != p.sub.Consumer)) {
				err = fmt.Errorf("%w: subscription mismatch", ErrInvalidDelivery)
			}
			if err != nil {
				r.fail(p.failure("validate", d, err))
				continue
			}
			// Drain every accepted delivery even if Stop raced with Receive.
			if jobs == nil {
				p.process(msg, inline)
				free++
			} else {
				jobs <- msg
			}
		}
	}
}

func waitRead(ctx context.Context, delay time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
}

func (p *subscriptionRunner) process(msg ReceivedMessage, slot *leaseSlot) {
	r := p.run
	if r.work.Err() != nil {
		return
	}
	d := &msg.Delivery
	ctx := r.work
	if slot != nil {
		ctx = slot.begin(ctx, msg)
	}
	instrumented := r.opts.observer != nil || len(r.opts.consume) > 0
	var op operation
	if instrumented {
		op.start = time.Now()
		if r.opts.observer != nil {
			r.opts.emit(Event{Kind: EventDeliveryStart, Topic: d.Topic, Group: d.Group, Delay: max(0, op.start.Sub(d.PublishedAt))})
		}
	}
	err := p.handle(ctx, *d, &op)
	var elapsed time.Duration
	if instrumented {
		elapsed = time.Since(op.start)
	}
	if err != nil && ctx.Err() == nil {
		r.report(p.failure("handle", d, err))
	}
	var action string
	var settleErr error
	valid := slot == nil || slot.finish(ctx)
	if valid && r.opts.mode != AtMostOnce && r.work.Err() == nil {
		action, settleErr = p.settle(msg, err)
		if settleErr != nil {
			r.fail(p.failure(action, d, settleErr))
		}
		if r.opts.observer != nil {
			r.opts.emit(Event{Kind: EventSettlement, Topic: d.Topic, Group: d.Group, Operation: action, Err: settleErr})
		}
	}
	if instrumented {
		result := Result{Err: err, HandlerErr: err, HandlerDuration: elapsed, Settlement: action, SettlementErr: settleErr, Duration: time.Since(op.start)}
		if settleErr != nil {
			result.Err = errors.Join(err, settleErr)
		} else if !valid || (r.opts.mode == AtLeastOnce && action == "") {
			result.Err = errors.Join(err, context.Canceled)
		}
		r.opts.emit(Event{Kind: EventDeliveryEnd, Topic: d.Topic, Group: d.Group, Duration: elapsed, Err: err})
		op.finish(&r.opts, result)
	}
}

func (p *subscriptionRunner) settle(msg ReceivedMessage, err error) (string, error) {
	r, d := p.run, &msg.Delivery
	// Choose exactly one terminal operation. Its result may be ambiguous on
	// error, so never fall back to a different operation or repeat it here.
	switch {
	case err == nil:
		return "ack", msg.Ack.Ack(r.work)
	case d.Attempt < p.sub.Retry.MaxDeliver:
		var delay time.Duration
		if backoff := p.sub.Retry.Backoff; len(backoff) > 0 {
			delay = backoff[min(d.Attempt, len(backoff))-1]
		}
		return "retry", msg.Ack.Retry(r.work, delay)
	case p.sub.DeadLetter:
		return "dead_letter", msg.Ack.DeadLetter(r.work, err.Error())
	default:
		return "ack", msg.Ack.Ack(r.work)
	}
}

// Pass metadata by value so a handler cannot change the retry decision or
// the identity recorded on errors. The consumer already owns the payload copy.
func (p *subscriptionRunner) handle(ctx context.Context, d Delivery, op *operation) (err error) {
	if timeout := p.run.opts.handlerTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: %v\n%s", ErrHandlerPanic, v, debug.Stack())
		}
	}()
	if chain := p.run.opts.consume; len(chain) > 0 {
		op.info = OperationInfo{Operation: "consume", Service: p.run.opts.name, Topic: d.Topic, Group: d.Group, Consumer: d.Consumer,
			MessageID: d.MessageID, Attempt: d.Attempt, PublishedAt: d.PublishedAt, Headers: maps.Clone(d.Headers)}
		ctx, err = op.enter(ctx, chain)
		if err != nil {
			return err
		}
	}
	err = p.sub.Handler.Handle(ctx, &d)
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return errors.Join(err, ctx.Err())
	}
	return err
}
