package redisstream

import (
	"context"
	_ "embed"
	"reflect"
	"sync"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

//go:embed scripts/ack.lua
var ackSource string
var ackEntries = redis.NewScript(ackSource)

const maxAcks = 32

// Each consumer has at most one accumulating batch. A full batch can
// proceed immediately, even if an earlier command is still in flight.
type ackQueue struct {
	mu      sync.Mutex
	ctx     context.Context
	active  int
	pending *ackBatch
}

type ackBatch struct {
	start, done chan struct{}
	items       [maxAcks]*receipt
	n           int
	status      []int64
	err         error
}

// dispatch hands an immutable batch to its first caller. No background
// goroutine, flush timer or additional round trip on an idle consumer.
func (q *ackQueue) dispatch() {
	q.active++
	close(q.pending.start)
	q.pending = nil
}

func (q *ackQueue) complete() {
	q.mu.Lock()
	q.active--
	if q.pending != nil && (q.active == 0 || q.active == 1 && q.pending.n >= 2) {
		q.dispatch()
	} else if q.active == 0 {
		q.ctx = nil
	}
	q.mu.Unlock()
}

// The caller holds its own receipt mutex until its individual result is
// known. Other callers' mutexes must never be taken by the batch leader.
func (c *consumer) ack(ctx context.Context, r *receipt) error {
	q := &c.acks
	q.mu.Lock()
	last := false
	if r.remaining != nil {
		*r.remaining--
		last = *r.remaining == 0
		r.remaining = nil // count each delivery once, even after an error
	}
	if q.active == 0 {
		q.active, q.ctx = 1, ctx
		q.mu.Unlock()
		err := r.apply(ctx, "ack", 0, "")
		q.complete()
		return err
	}
	// Independent deadlines, cancellation and client hook values must
	// survive. A custom context need not even be comparable.
	if !reflect.ValueOf(ctx).Comparable() || ctx != q.ctx {
		q.mu.Unlock()
		return r.apply(ctx, "ack", 0, "")
	}
	if q.pending == nil {
		q.pending = &ackBatch{start: make(chan struct{}), done: make(chan struct{})}
	}
	b := q.pending
	i := b.n
	b.items[i] = r
	b.n++
	// While one command is in flight, overlap the next eight acks.
	// With two or more in flight, let the batch fill. The end of a
	// read and command completion still flush partial batches.
	if last || b.n == maxAcks || q.active == 1 && b.n >= 8 {
		q.dispatch()
	}
	q.mu.Unlock()

	if i == 0 {
		select {
		case <-b.start:
		case <-ctx.Done():
			q.flush(b)
		case <-c.life.Done():
			q.flush(b)
		}
		b.execute(ctx, c)
		q.complete()
		close(b.done)
	} else {
		<-b.done
	}
	if b.err != nil {
		return b.err
	}
	if b.status != nil && b.status[i] == 0 {
		return messaging.ErrStaleDelivery
	}
	return nil
}

// Cancellation can win the select even after dispatch. Detach only the
// caller's own batch, never a newer one that has taken its place.
func (q *ackQueue) flush(b *ackBatch) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == b {
		q.dispatch()
	}
}

func (b *ackBatch) execute(ctx context.Context, c *consumer) {
	if c.life.Err() != nil {
		b.err = messaging.ErrStaleDelivery
		return
	}
	if b.err = ctx.Err(); b.err != nil {
		return
	}
	if b.n == 1 {
		b.err = b.items[0].apply(ctx, "ack", 0, "")
		return
	}
	args := make([]any, 2+2*b.n)
	args[0], args[1] = c.group, c.owner
	for i, r := range b.items[:b.n] {
		args[2+2*i], args[3+2*i] = r.id, r.attempt
	}
	b.status, b.err = ackEntries.Run(ctx, c.stream.client, []string{c.key, c.keys[2]}, args...).Int64Slice()
	if b.err != nil {
		return
	}
	if len(b.status) != b.n {
		b.err = messaging.ErrInvalidDelivery
	}
	for _, result := range b.status {
		if result != 0 && result != 1 {
			b.err = messaging.ErrInvalidDelivery
		}
	}
}
