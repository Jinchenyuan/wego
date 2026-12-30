// Package memory implements a bounded, non-durable, in-process Messaging stream.
// Open consumers before publishing. Named groups retain their backlog until
// the stream closes. Ungrouped subscriptions last only until consumer close.
package memory

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

var _ messaging.Stream = (*Stream)(nil)

// Stream is safe for concurrent use. Create it with New.
type Stream struct {
	mu sync.Mutex
	// A nil topics map marks a closed stream. One lock covers the capacity
	// check and enqueue across every group of a publish.
	topics       map[string]map[groupKey]*group
	capacity     int
	nextEntry    uint64
	nextConsumer uint64
}

// Each ungrouped consumer gets a private queue, even if names coincide.
type groupKey struct {
	name    string
	private *consumer
}

type group struct {
	mode           messaging.DeliveryMode
	head, tail     *entry
	first, last    *receipt // pending, in receive order
	ready, pending int
	changed        chan struct{}
}

// Keep links in the queue records themselves. Ready deliveries always leave
// at the head. Pending receipts can be settled out of order.
type entry struct {
	messaging.Delivery
	next      *entry
	exclusive bool
}

func (g *group) enqueue(d *entry) {
	if g.tail == nil {
		g.head = d
	} else {
		g.tail.next = d
	}
	g.tail = d
	g.ready++
}

// signal broadcasts to current waiters. A new channel is allocated only if
// a consumer actually needs to block again.
func (g *group) signal() {
	if g.changed != nil {
		close(g.changed)
		g.changed = nil
	}
}

type options struct{ capacity int }

// Option configures a new stream.
type Option func(*options)

// WithCapacity limits ready plus unacknowledged messages per group or
// ungrouped subscription. The default is 1024.
func WithCapacity(n int) Option {
	return func(o *options) { o.capacity = n }
}

// New creates an empty stream without starting any workers.
func New(opts ...Option) (*Stream, error) {
	o := options{capacity: 1024}
	for _, opt := range opts {
		if opt == nil {
			return nil, messaging.ErrInvalidOption
		}
		opt(&o)
	}
	if o.capacity <= 0 {
		return nil, messaging.ErrInvalidOption
	}
	return &Stream{topics: make(map[string]map[groupKey]*group), capacity: o.capacity}, nil
}

// Capabilities reports the guarantees available throughout the stream's lifetime.
func (*Stream) Capabilities() messaging.Capabilities {
	return messaging.Capabilities{ConsumerGroups: true, AtLeastOnce: true, AtMostOnce: true}
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// Publish takes ownership of msg and enqueues it for all existing groups
// or none. It succeeds without retaining history when no group exists.
func (s *Stream) Publish(ctx context.Context, topic string, msg messaging.Message) (string, error) {
	topic = normalize(topic)
	if topic == "" {
		return "", messaging.ErrInvalidTopic
	}
	if msg.MessageID == "" || msg.Validate() != nil {
		return "", messaging.ErrInvalidMessage
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.topics == nil {
		return "", messaging.ErrStreamClosed
	}
	groups := s.topics[topic]
	for _, g := range groups {
		if g.ready+g.pending >= s.capacity {
			return "", messaging.ErrStreamFull
		}
	}
	if len(groups) == 0 {
		return msg.MessageID, nil
	}
	s.nextEntry++
	id := strconv.FormatUint(s.nextEntry, 10)
	now := time.Now()
	for key, g := range groups {
		// Only a single at-most-once queue can transfer ownership at delivery.
		g.enqueue(&entry{exclusive: len(groups) == 1 && g.mode == messaging.AtMostOnce, Delivery: messaging.Delivery{
			Message: msg, EntryID: id, Topic: topic, Group: key.name, PublishedAt: now,
		}})
		g.signal()
	}
	return msg.MessageID, nil
}

// Subscribe opens a consumer. All members of a named group must use the
// same delivery mode, including when reconnecting after the group went idle.
func (s *Stream) Subscribe(ctx context.Context, cfg messaging.ConsumerConfig) (messaging.Consumer, error) {
	topic := normalize(cfg.Topic)
	if topic == "" {
		return nil, messaging.ErrInvalidTopic
	}
	if cfg.DeliveryMode != messaging.AtLeastOnce && cfg.DeliveryMode != messaging.AtMostOnce {
		return nil, messaging.ErrInvalidDeliveryMode
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.topics == nil {
		return nil, messaging.ErrStreamClosed
	}
	c := &consumer{stream: s, topic: topic, name: strings.TrimSpace(cfg.Consumer)}
	if c.name == "" {
		s.nextConsumer++
		c.name = "memory-" + strconv.FormatUint(s.nextConsumer, 10)
	}
	c.key.name = normalize(cfg.Group)
	if c.key.name == "" {
		c.key.private = c
	}
	groups := s.topics[topic]
	if groups == nil {
		groups = make(map[groupKey]*group)
		s.topics[topic] = groups
	}
	g := groups[c.key]
	if g == nil {
		g = &group{mode: cfg.DeliveryMode}
		groups[c.key] = g
	} else if g.mode != cfg.DeliveryMode {
		return nil, messaging.ErrInvalidDeliveryMode
	}
	c.group = g
	return c, nil
}

// Close discards all queues, invalidates outstanding receipts and wakes all
// receivers. Local cleanup always runs, even with a canceled context.
func (s *Stream) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, groups := range s.topics {
		for _, g := range groups {
			g.discard()
			g.signal()
		}
	}
	s.topics = nil
	return nil
}

// GroupStats returns a consistent snapshot of a named group's queues.
func (s *Stream) GroupStats(ctx context.Context, topic, name string) (messaging.GroupStats, error) {
	topic, name = normalize(topic), normalize(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return messaging.GroupStats{}, err
	}
	if s.topics == nil {
		return messaging.GroupStats{}, messaging.ErrStreamClosed
	}
	g := s.topics[topic][groupKey{name: name}]
	if g == nil {
		return messaging.GroupStats{}, messaging.ErrGroupNotFound
	}
	return messaging.GroupStats{Lag: int64(g.ready), Pending: int64(g.pending)}, nil
}
