package messaging

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

func (p *subscriptionRunner) start() {
	n := p.sub.Concurrency
	p.receiver, _ = p.consumer.(ownership.Receiver[ReceivedMessage])
	p.deferred = p.receiver != nil && n > 1 && p.run.opts.mode == AtLeastOnce
	if p.deferred {
		// Let workers overlap copies, but don't put a whole large batch on
		// the scheduler's run queue. Slots cover copying only, never handlers.
		// Keep at least two copies eligible, and reserve scheduling room
		// for publishers and settlements at lower concurrency.
		limit := min(2*runtime.GOMAXPROCS(0), max(2, n/2))
		if n > limit {
			p.copySlots = make(chan struct{}, limit)
		}
	}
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
	finished := &completions{wake: make(chan struct{}, 1)}
	var workers sync.WaitGroup
	for i := range n {
		workers.Go(func() {
			var slot *leaseSlot
			if slots != nil {
				slot = &slots[i]
			}
			for msg := range jobs {
				p.process(msg, slot)
				finished.release()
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

// Workers return slots after settlement. Only the first release in a
// group needs to wake the receiver. Workers must never block during drain.
type completions struct {
	count atomic.Int64
	wake  chan struct{}
}

func (c *completions) release() {
	if c.count.Add(1) == 1 {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (p *subscriptionRunner) receive(jobs chan<- ReceivedMessage, finished *completions, inline *leaseSlot) {
	r := p.run
	free := p.sub.Concurrency
	failures := 0
	// Only the receiver goroutine owns these slots. Large one-off batches
	// may overflow the scratch space, but never raise the retention limit.
	var scratch []ReceivedMessage
	if p.receiver != nil {
		scratch = make([]ReceivedMessage, 0, min(free, 128))
	}
	for {
		if finished != nil {
			free += int(finished.count.Swap(0))
			if free == 0 {
				select {
				case <-r.reads.Done():
					return
				case <-finished.wake:
					// A coalesced notification may already have been counted.
					continue
				}
			}
		}
		if r.reads.Err() != nil {
			return
		}
		var start time.Time
		if r.opts.observer != nil {
			start = time.Now()
		}
		var batch []ReceivedMessage
		var err error
		if p.receiver != nil {
			batch, err = p.receiver.ReceiveInto(r.reads, free, scratch, p.deferred, ownership.Token{})
		} else {
			batch, err = p.consumer.Receive(r.reads, free)
		}
		if r.opts.observer != nil {
			r.opts.emit(Event{Kind: EventReceive, Topic: p.sub.Topic, Group: p.sub.Group, Duration: time.Since(start), Err: err})
		}
		if len(batch) > free || (len(batch) != 0 && err != nil) {
			for i := range batch {
				p.discardRead(batch[i])
			}
			if p.receiver != nil {
				clear(batch)
			}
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
				p.discardRead(msg)
				r.fail(p.failure("validate", d, err))
				continue
			}
			// Drain every accepted delivery even if Stop raced with Receive.
			if jobs == nil {
				p.process(msg, inline)
				free++
			} else {
				if p.copySlots != nil && len(d.Data) >= ownership.WorkerCopySize {
					p.copySlots <- struct{}{}
				}
				jobs <- msg
			}
		}
		// Workers received values. Do not retain payloads while idle.
		if p.receiver != nil {
			clear(batch)
		}
	}
}

func waitRead(ctx context.Context, delay time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
}

func (p *subscriptionRunner) discardRead(msg ReceivedMessage) {
	if p.deferred && len(msg.Delivery.Data) >= ownership.WorkerCopySize {
		p.receiver.FinishRead(msg, false, ownership.Token{})
	}
}

func (p *subscriptionRunner) process(msg ReceivedMessage, slot *leaseSlot) {
	r := p.run
	if p.deferred && len(msg.Delivery.Data) >= ownership.WorkerCopySize {
		msg = p.receiver.FinishRead(msg, r.work.Err() == nil, ownership.Token{})
		if p.copySlots != nil {
			<-p.copySlots
		}
	}
	// Forced shutdown may have canceled work while the copy was running.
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
