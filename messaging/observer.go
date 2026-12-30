package messaging

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Observer receives synchronous events. Implementations must be concurrency
// safe and return promptly. Treat application errors as potentially sensitive.
type Observer interface {
	Observe(Event)
}

// EventKind determines which measurements an Event carries.
type EventKind string

const (
	EventPublish        EventKind = "publish"
	EventReceive        EventKind = "receive"
	EventDeliveryStart  EventKind = "delivery_start"
	EventDeliveryEnd    EventKind = "delivery_end"
	EventSettlement     EventKind = "settlement"
	EventLeaseExtension EventKind = "lease_extension"
	EventRuntimeError   EventKind = "runtime_error"
	EventGroupStats     EventKind = "group_stats"
)

// Event describes one measurement. DeliveryStart carries the age of the
// message. DeliveryEnd reports the handler duration and processing error.
// Settlement and runtime errors identify the operation separately.
type Event struct {
	Kind                             EventKind
	Service, Topic, Group, Operation string
	Err                              error
	Duration, Delay                  time.Duration
	Stats                            GroupStats
}

func (o *options) emit(e Event) {
	if o.observer == nil {
		return
	}
	e.Service = o.name
	notifyObserver(o.observer, e)
	for _, observer := range o.additional {
		notifyObserver(observer, e)
	}
}

func notifyObserver(observer Observer, e Event) {
	defer func() {
		if recover() != nil {
			// Reporting through the observer could recurse indefinitely.
			slog.Error("messaging observer panicked", "service", e.Service, "event", e.Kind)
		}
	}()
	observer.Observe(e)
}

// GroupStats is a snapshot for a named group. A negative Lag means unknown.
// Delayed messages may be included in Pending.
type GroupStats struct {
	Lag, Pending, Delayed, DeadLetters int64
}

// StatsProvider is an optional Stream extension. Implementations must
// respect cancellation and support concurrent calls with consumption.
type StatsProvider interface {
	GroupStats(ctx context.Context, topic, group string) (GroupStats, error)
}

func (r *consumerRuntime) startStats(subs []Subscription) {
	interval := r.opts.statsInterval
	if interval == 0 {
		return
	}
	var groups []subscriptionKey
	for _, sub := range subs {
		if sub.Group != "" {
			groups = append(groups, subscriptionKey{sub.Topic, sub.Group})
		}
	}
	if len(groups) == 0 {
		return
	}
	provider := r.opts.stream.(StatsProvider)
	r.wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			for _, key := range groups {
				if r.reads.Err() != nil {
					return
				}
				stats, err := collectStats(r.reads, provider, key, min(interval, 5*time.Second))
				if r.reads.Err() != nil {
					return
				}
				r.opts.emit(Event{Kind: EventGroupStats, Topic: key.topic, Group: key.group, Stats: stats, Err: err})
			}
			select {
			case <-r.reads.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

// Keep a faulty optional stats provider isolated from message delivery.
func collectStats(parent context.Context, provider StatsProvider, key subscriptionKey, timeout time.Duration) (stats GroupStats, err error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("messaging: group stats panic: %v", v)
		}
	}()
	return provider.GroupStats(ctx, key.topic, key.group)
}
