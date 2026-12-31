// Package memory implements a bounded, non-durable, in-process Messaging stream.
// Open consumers before publishing. Named groups retain their backlog until
// the stream closes. Ungrouped subscriptions last only until consumer close.
package memory

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

var _ messaging.Stream = (*Stream)(nil)

// Stream is safe for concurrent use. Create it with New.
type Stream struct {
	mu sync.Mutex
	// A nil topics map marks a closed stream. One lock covers the capacity
	// check and enqueue across every group of a publish.
	topics       map[string]*queues
	capacity     int
	snapshots    snapshots
	nextEntry    uint64
	nextConsumer uint64
}

// Each ungrouped consumer gets a private queue, even if names coincide.
type groupKey struct {
	name    string
	private *consumer
}

// Publish scans the compact list twice (capacity, then commit).
// The index keeps subscribe and stats lookups independent of fanout.
type queues struct {
	byKey map[groupKey]*group
	list  []*group
}

// Queue order across groups is immaterial. Swap the last group into
// the vacant slot so a private subscription can close in constant time.
func (q *queues) remove(key groupKey) {
	i := q.byKey[key].slot
	last := len(q.list) - 1
	q.list[i] = q.list[last]
	q.list[i].slot = i
	q.list[last] = nil
	q.list = q.list[:last]
	delete(q.byKey, key)
}

type group struct {
	name           string
	slot           int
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
	original  *original
}

// Only queue records are recycled. A receipt belongs to one attempt
// forever, and requeue transfers the record without releasing it.
var entries = sync.Pool{New: func() any { return new(entry) }}

func newEntry(topic string, msg messaging.Message) *entry {
	d := entries.Get().(*entry)
	d.Message, d.Topic = msg, topic
	return d
}

func recycleEntry(d *entry) {
	*d = entry{}
	entries.Put(d)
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

// One receiver can take a batch. If work remains it wakes another reader.
func (g *group) signal() {
	select {
	case g.changed <- struct{}{}:
	default:
	}
}

func (g *group) broadcast() {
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
	return &Stream{topics: make(map[string]*queues), capacity: o.capacity}, nil
}

// Capabilities reports the guarantees available throughout the stream's lifetime.
func (*Stream) Capabilities() messaging.Capabilities {
	return messaging.Capabilities{ConsumerGroups: true, AtLeastOnce: true, AtMostOnce: true}
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func init() { ownership.Register((*Stream).publishBorrowed) }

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
	return s.enqueue(ctx, topic, msg, nil, nil)
}

// For smaller messages, a second trip through the queue lock costs
// more than copying before admission. Large messages get a preflight
// and a private, reusable original before we commit the publication.
func (s *Stream) publishBorrowed(ctx context.Context, topic string, msg messaging.Message, privateHeaders bool) (string, error) {
	n := len(msg.Data)
	var src *original
	if n >= ownership.WorkerCopySize {
		s.mu.Lock()
		groups, reliable, err := s.targets(ctx, topic)
		if err != nil || len(groups) == 0 {
			s.mu.Unlock()
			return publishResult(msg.MessageID, err)
		}
		reusable := reliable && n <= maxSnapshot
		if reusable {
			src = s.snapshots.reserve(n)
		}
		s.mu.Unlock()
		if reusable {
			src = copyOriginal(src, msg.Data)
			msg.Data = src.data
		}
	}
	if src == nil {
		msg.Data = slices.Clone(msg.Data)
	}
	if !privateHeaders {
		msg.Headers = maps.Clone(msg.Headers)
	}
	// Construct the common single-queue record before taking the lock.
	first := newEntry(topic, msg)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enqueue(ctx, topic, msg, src, first)
}

func publishResult(id string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return id, nil
}

// targets runs under the stream lock. Only AtLeastOnce queues pin the
// original. AtMostOnce may transfer a writable buffer to its sole consumer.
func (s *Stream) targets(ctx context.Context, topic string) ([]*group, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if s.topics == nil {
		return nil, false, messaging.ErrStreamClosed
	}
	q := s.topics[topic]
	if q == nil {
		return nil, false, nil
	}
	groups := q.list
	reliable := true
	for _, g := range groups {
		if g.ready+g.pending >= s.capacity {
			return nil, false, messaging.ErrStreamFull
		}
		reliable = reliable && g.mode == messaging.AtLeastOnce
	}
	return groups, reliable, nil
}

// Recheck membership and capacity after copying. The append is atomic
// across groups, including those that subscribed while the lock was free.
func (s *Stream) enqueue(ctx context.Context, topic string, msg messaging.Message, src *original, first *entry) (string, error) {
	groups, reliable, err := s.targets(ctx, topic)
	if err != nil || len(groups) == 0 {
		if first != nil {
			recycleEntry(first)
		}
		if src != nil && s.topics != nil {
			s.cache(src)
		}
		return publishResult(msg.MessageID, err)
	}
	if src != nil && reliable {
		src.refs.Store(int64(len(groups)))
	} else if src != nil {
		src = nil
		// An AtMostOnce group joined. Detach the buffer from the pool.
		msg.Data = msg.Data[:len(msg.Data):len(msg.Data)]
	}

	s.nextEntry++
	id := strconv.FormatUint(s.nextEntry, 10)
	now := time.Now()
	for i, g := range groups {
		d := first
		if i != 0 || d == nil {
			d = newEntry(topic, msg)
		} else {
			d.Data = msg.Data
		}
		d.original = src
		d.exclusive = len(groups) == 1
		d.EntryID = id
		d.Group = g.name
		d.PublishedAt = now
		g.enqueue(d)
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
		groups = &queues{byKey: make(map[groupKey]*group)}
		s.topics[topic] = groups
	}
	g := groups.byKey[c.key]
	if g == nil {
		g = &group{mode: cfg.DeliveryMode, name: c.key.name, slot: len(groups.list)}
		groups.list = append(groups.list, g)
		groups.byKey[c.key] = g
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
	topics := s.topics
	s.topics = nil // never recache originals while discarding
	if s.snapshots.timer != nil {
		s.snapshots.timer.Stop()
	}
	s.snapshots = snapshots{}
	for _, groups := range topics {
		for _, g := range groups.list {
			g.discard(s)
			g.broadcast()
		}
	}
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
	var g *group
	if q := s.topics[topic]; q != nil {
		g = q.byKey[groupKey{name: name}]
	}
	if g == nil {
		return messaging.GroupStats{}, messaging.ErrGroupNotFound
	}
	return messaging.GroupStats{Lag: int64(g.ready), Pending: int64(g.pending)}, nil
}
