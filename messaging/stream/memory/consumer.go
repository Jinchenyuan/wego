package memory

import (
	"context"
	"maps"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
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
	return c.ReceiveInto(ctx, limit, nil, false, ownership.Token{})
}

func (c *consumer) ReceiveInto(ctx context.Context, limit int, dst []messaging.ReceivedMessage, deferred bool, _ ownership.Token) ([]messaging.ReceivedMessage, error) {
	if limit <= 0 {
		return nil, messaging.ErrInvalidReceiveLimit
	}
	s, g := c.stream, c.group
	for {
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			// Pass along a notification consumed concurrently with cancellation.
			if g.ready > 0 {
				g.signal()
			}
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
			// Bound the time before the first delivery can run while copying
			// large batches. Estimate from the head without scanning the queue.
			if size := len(g.head.Data); !deferred && g.mode == messaging.AtLeastOnce && size >= ownership.WorkerCopySize {
				n = min(n, max(1, (512<<10)/size))
			}
			if cap(dst) < n {
				dst = make([]messaging.ReceivedMessage, n)
			}
			batch := dst[:n]
			owned := c.take(batch)
			if g.ready > 0 {
				g.signal()
			}
			s.mu.Unlock()
			c.prepare(batch, owned, deferred)
			return batch, nil
		}
		if g.changed == nil {
			g.changed = make(chan struct{}, 1)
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
func (c *consumer) take(batch []messaging.ReceivedMessage) int {
	g := c.group
	owned := 0 // writable deliveries anywhere in the batch
	for i := range batch {
		d := g.head
		g.head, d.next = d.next, nil
		d.Attempt++
		d.Consumer = c.name
		batch[i] = messaging.ReceivedMessage{Delivery: d.Delivery}
		if g.mode == messaging.AtLeastOnce {
			r := &receipt{owner: c, delivery: d, prev: g.last}
			if d.original != nil {
				r.pin = d.original
				r.pin.refs.Add(1)
			} else if d.exclusive && len(d.Data) >= minSnapshot && len(d.Data) < ownership.WorkerCopySize {
				// A replacement reader must clone the entry if Close requeues
				// it before detach finishes reading these bytes.
				d.exclusive = false
				r.detach = true
				r.pin = c.stream.snapshots.reserve(len(d.Data))
				owned++
			}
			if g.last == nil {
				g.first = r
			} else {
				g.last.next = r
			}
			g.last = r
			g.pending++
			batch[i].Ack = r
		} else {
			if d.exclusive {
				owned++
			} else {
				batch[i].Ack = sharedDelivery
			}
			recycleEntry(d)
		}
	}
	g.ready -= len(batch)
	if g.head == nil {
		g.tail = nil
	}
	return owned
}

// AtMostOnce has no receipts. Mark only shared messages until prepare
// copies them outside the lock. The marker never reaches a consumer.
var sharedDelivery = &receipt{}

func (c *consumer) prepare(batch []messaging.ReceivedMessage, owned int, deferred bool) {
	if c.group.mode == messaging.AtMostOnce {
		if owned != len(batch) {
			for i := range batch {
				if batch[i].Ack != nil {
					cloneDelivery(&batch[i].Delivery.Message)
					batch[i].Ack = nil
				}
			}
		}
		return
	}
	if owned == 0 {
		for i := range batch {
			prepareRead(&batch[i], deferred)
		}
		return
	}
	c.detach(batch, owned == len(batch), deferred)
}

func prepareRead(msg *messaging.ReceivedMessage, deferred bool) {
	if deferred && len(msg.Delivery.Data) >= ownership.WorkerCopySize {
		return
	}
	cloneDelivery(&msg.Delivery.Message)
	msg.Ack.(*receipt).unpin()
}

// On the first delivery of a smaller, exclusive message the existing
// publish copy is already suitable for the handler. Install a private
// original instead, retaining it across all subsequent attempts.
func (c *consumer) detach(batch []messaging.ReceivedMessage, all, deferred bool) {
	for i := range batch {
		m := &batch[i].Delivery.Message
		r := batch[i].Ack.(*receipt)
		if !all && !r.detach {
			prepareRead(&batch[i], deferred)
			continue
		}
		r.pin = copyOriginal(r.pin, m.Data)
		m.Headers = maps.Clone(m.Headers)
	}
	c.stream.mu.Lock()
	for i := range batch {
		r := batch[i].Ack.(*receipt)
		if !all && !r.detach {
			continue
		}
		src := r.pin
		r.pin = nil
		if r.done == nil {
			src.refs.Store(1)
			r.delivery.original = src
			r.delivery.Data = src.data
		} else {
			// The earlier copy might already be in a replacement delivery.
			batch[i].Delivery.Data = src.data[:len(src.data):len(src.data)]
		}
	}
	c.stream.mu.Unlock()
}

func cloneDelivery(m *messaging.Message) {
	*m = m.Clone()
	m.Data = m.Data[:len(m.Data):len(m.Data)]
}

// FinishRead runs in the worker before middleware sees any writable fields.
func (c *consumer) FinishRead(msg messaging.ReceivedMessage, deliver bool, _ ownership.Token) messaging.ReceivedMessage {
	if deliver {
		cloneDelivery(&msg.Delivery.Message)
	}
	msg.Ack.(*receipt).unpin()
	return msg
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
		g.discard(s)
		groups := s.topics[c.topic]
		groups.remove(c.key)
		if len(groups.list) == 0 {
			delete(s.topics, c.topic)
		}
	} else {
		// Only reclaim this consumer's deliveries, in receive order.
		for r := g.first; r != nil; {
			next := r.next
			if r.owner == c {
				r.requeue()
				r.finish(messaging.ErrStaleDelivery)
			}
			r = next
		}
	}
	g.broadcast()
	return nil
}

func (g *group) discard(s *Stream) {
	for d := g.head; d != nil; {
		next := d.next
		s.release(d.original)
		recycleEntry(d)
		d = next
	}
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
	pin        *original
	prev, next *receipt
	done       error
	detach     bool // reserved a replacement original on this attempt
}

func (r *receipt) requeue() {
	r.owner.group.enqueue(r.delivery)
	r.delivery = nil // transfer the existing reference to the queue
}

func (r *receipt) finish(reason error) {
	if r.delivery != nil {
		r.owner.stream.release(r.delivery.original)
		recycleEntry(r.delivery)
	}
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
		r.requeue()
		g.signal()
	}
	r.finish(messaging.ErrAlreadySettled)
	return nil
}
