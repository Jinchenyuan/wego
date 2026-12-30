package memory

import (
	"context"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

type consumer struct {
	stream *Stream
	topic  string
	key    groupKey
	name   string
	group  *group
	closed bool
}

func (c *consumer) Receive(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
	if limit <= 0 {
		return nil, messaging.ErrInvalidReceiveLimit
	}
	s, g := c.stream, c.group
	for {
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if s.topics == nil {
			s.mu.Unlock()
			return nil, messaging.ErrStreamClosed
		}
		if c.closed {
			s.mu.Unlock()
			return nil, messaging.ErrConsumerClosed
		}
		if n := min(limit, g.ready); n > 0 {
			batch, exclusive := c.take(n)
			s.mu.Unlock()
			// Only a single at-most-once subscriber can take ownership
			// without sharing with another queue or a future retry.
			if !exclusive {
				for i := range batch {
					batch[i].Delivery.Message = batch[i].Delivery.Message.Clone()
				}
			}
			return batch, nil
		}
		if g.changed == nil {
			g.changed = make(chan struct{})
		}
		changed := g.changed
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// take runs under the stream lock. Moving a message to pending keeps its
// capacity slot reserved, so even a full group can accept its own retries.
func (c *consumer) take(n int) ([]messaging.ReceivedMessage, bool) {
	g := c.group
	exclusive := true
	batch := make([]messaging.ReceivedMessage, n)
	for i := range batch {
		d := g.head
		g.head, d.next = d.next, nil
		exclusive = exclusive && d.exclusive
		d.Attempt++
		d.Consumer = c.name
		batch[i].Delivery = d.Delivery
		if g.mode == messaging.AtLeastOnce {
			r := &receipt{owner: c, delivery: d, prev: g.last}
			if g.last == nil {
				g.first = r
			} else {
				g.last.next = r
			}
			g.last = r
			g.pending++
			batch[i].Ack = r
		}
	}
	g.ready -= n
	if g.head == nil {
		g.tail = nil
	}
	return batch, exclusive
}

func (c *consumer) Close(context.Context) error {
	s, g := c.stream, c.group
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.closed || s.topics == nil {
		return nil
	}
	c.closed = true
	if c.key.private != nil {
		g.discard()
		groups := s.topics[c.topic]
		delete(groups, c.key)
		if len(groups) == 0 {
			delete(s.topics, c.topic)
		}
	} else {
		// Only reclaim this consumer's deliveries, in receive order.
		for r := g.first; r != nil; {
			next := r.next
			if r.owner == c {
				g.enqueue(r.delivery)
				r.finish(messaging.ErrStaleDelivery)
			}
			r = next
		}
	}
	g.signal()
	return nil
}

func (g *group) discard() {
	g.head, g.tail, g.ready = nil, nil, 0
	for g.first != nil {
		g.first.finish(messaging.ErrStaleDelivery)
	}
}

// Each attempt has a distinct receipt. Neither a reused consumer name nor
// the same EntryID grants ownership of a subsequent delivery.
type receipt struct {
	owner      *consumer
	delivery   *entry
	prev, next *receipt
	done       error
}

func (r *receipt) finish(reason error) {
	g := r.owner.group
	if r.prev == nil {
		g.first = r.next
	} else {
		r.prev.next = r.next
	}
	if r.next == nil {
		g.last = r.prev
	} else {
		r.next.prev = r.prev
	}
	g.pending--
	r.delivery, r.prev, r.next, r.done = nil, nil, nil, reason
}

func (r *receipt) Ack(ctx context.Context) error {
	return r.settle(ctx, false)
}

func (r *receipt) Retry(ctx context.Context, delay time.Duration) error {
	if delay < 0 {
		return messaging.ErrInvalidRetryPolicy
	}
	if delay > 0 {
		return messaging.ErrUnsupportedCapability
	}
	return r.settle(ctx, true)
}

func (*receipt) DeadLetter(context.Context, string) error {
	return messaging.ErrUnsupportedCapability
}

func (r *receipt) settle(ctx context.Context, retry bool) error {
	s := r.owner.stream
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.done != nil {
		return r.done
	}
	if retry {
		g := r.owner.group
		g.enqueue(r.delivery)
		g.signal()
	}
	r.finish(messaging.ErrAlreadySettled)
	return nil
}
