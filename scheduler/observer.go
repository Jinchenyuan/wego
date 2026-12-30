package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// Observer receives synchronous events. Implementations must be safe for
// concurrent use and return promptly. Errors may contain sensitive data.
type Observer interface{ Observe(Event) }

// EventKind identifies the operation or lifecycle event reported to an Observer.
type EventKind string

const (
	EventSchedule       EventKind = "schedule"
	EventClaim          EventKind = "claim"
	EventExecutionStart EventKind = "execution_start"
	EventExecutionEnd   EventKind = "execution_end"
	EventSettlement     EventKind = "settlement"
	EventLeaseExtension EventKind = "lease_extension"
	EventRuntimeError   EventKind = "runtime_error"
	EventStoreStats     EventKind = "store_stats"
)

// Event omits task identifiers, payloads and headers. Count is the number
// claimed. Delay measures lateness at execution start. ExecutionEnd reports
// handler duration and the overall result, including settlement errors.
type Event struct {
	Kind                                    EventKind
	Service, Namespace, TaskType, Operation string
	Duration, Delay                         time.Duration
	Count                                   int
	Err                                     error
	Stats                                   StoreStats
}

func (o *options) emit(e Event) {
	if o.observer == nil {
		return
	}
	e.Service, e.Namespace = o.name, o.namespace
	notify(o.observer, e)
	for _, other := range o.additional {
		notify(other, e)
	}
}

func notify(observer Observer, e Event) {
	defer func() {
		if recover() != nil {
			// Routing this through the observer would recurse.
			slog.Error("scheduler observer panicked", "service", e.Service, "event", e.Kind)
		}
	}()
	observer.Observe(e)
}

// StoreStats counts all active tasks in one namespace. Pending includes
// Due and Scheduled. Running includes Expired. OldestDueDelay is zero
// when there is no due pending task.
type StoreStats struct {
	Pending, Due, Scheduled, Running, Expired int64
	OldestDueDelay                            time.Duration
}

// StatsProvider is an optional Store extension. Implementations must honor
// cancellation and compute eligibility using their own clock.
type StatsProvider interface {
	StoreStats(context.Context, string) (StoreStats, error)
}

func (r *execution) collectStats() {
	o := &r.service.opts
	provider := o.store.(StatsProvider)
	ticker := time.NewTicker(o.statsInterval)
	defer ticker.Stop()
	for r.reads.Err() == nil {
		stats, err := readStats(r.reads, provider, o.namespace, min(5*time.Second, o.statsInterval))
		if r.reads.Err() != nil {
			return
		}
		o.emit(Event{Kind: EventStoreStats, Stats: stats, Err: err})
		select {
		case <-r.reads.Done():
			return
		case <-ticker.C:
		}
	}
}

func readStats(parent context.Context, provider StatsProvider, ns string, timeout time.Duration) (stats StoreStats, err error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("scheduler: store stats panic: %v", v)
		}
	}()
	return provider.StoreStats(ctx, ns)
}
