package messaging

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// One slot per worker. Its lock serializes the final renewal with the
// handoff to settlement, without blocking handlers in other slots.
type leaseSlot struct {
	active   atomic.Bool // skip idle slots without taking their locks
	mu       sync.Mutex
	handle   LeaseExtender
	delivery Delivery
	cancel   context.CancelFunc
}

func (s *leaseSlot) begin(parent context.Context, msg ReceivedMessage) context.Context {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.handle = msg.Ack.(LeaseExtender) // checked by ValidateDelivery
	s.delivery = msg.Delivery
	s.cancel = cancel
	s.active.Store(true)
	s.mu.Unlock()
	return ctx
}

func (s *leaseSlot) finish(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	valid := ctx.Err() == nil
	s.cancel()
	s.active.Store(false)
	s.handle, s.delivery, s.cancel = nil, Delivery{}, nil
	return valid
}

// Renew until workers finish draining, even if reads have already stopped.
func (p *subscriptionRunner) renew(slots []leaseSlot, drained <-chan struct{}) {
	interval := max(p.leaseDuration/3, time.Nanosecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.run.work.Done():
			return
		case <-drained:
			return
		case <-ticker.C:
			p.renewActive(slots, interval)
		}
	}
}

func (s *leaseSlot) extend(parent context.Context, duration, timeout time.Duration) (Delivery, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == nil {
		return Delivery{}, false, nil
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	err := s.handle.Extend(ctx, duration)
	if err != nil && parent.Err() == nil {
		s.cancel()
		s.handle = nil
	}
	return s.delivery, true, err
}

func (p *subscriptionRunner) renewActive(slots []leaseSlot, interval time.Duration) {
	for i := range slots {
		if p.run.work.Err() != nil {
			return
		}
		if !slots[i].active.Load() {
			continue
		}
		d, attempted, err := slots[i].extend(p.run.work, p.leaseDuration, interval)
		if attempted && p.run.opts.observer != nil {
			p.run.opts.emit(Event{Kind: EventLeaseExtension, Topic: d.Topic, Group: d.Group, Err: err})
		}
		if err != nil && p.run.work.Err() == nil {
			p.run.fail(p.failure("extend", &d, err))
		}
	}
}
