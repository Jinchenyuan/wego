package memory

import (
	"container/heap"
	"context"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// The address of a live lease is the ownership token. Retaining an old
// handle cannot keep its payload alive after the store closes.
type lease struct {
	store   *Store
	id      string
	settled bool // protected by store.mu
}

// ClaimDue takes a single snapshot of time for the whole batch. Overdue
// leases count as new claims, independently of the failure budget.
func (s *Store) ClaimDue(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	s.mu.Lock()
	claims, err := s.claim(ctx, r)
	s.mu.Unlock()
	for i := range claims {
		claims[i].Task = claims[i].Task.Clone()
	}
	return claims, err
}

func (s *Store) claim(ctx context.Context, r scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	ns := s.spaces[r.Namespace]
	if ns == nil || len(r.Types) == 0 {
		return nil, nil
	}
	now := time.Now()
	queues := make([]*queue, 0, len(r.Types))
	for _, typ := range r.Types {
		if q := ns.byType[typ]; q != nil {
			q.recoverExpired(now)
			if len(q.ready) > 0 {
				queues = append(queues, q)
			}
		}
	}
	var result []scheduler.Claim
	for len(result) < r.Limit {
		q := nextDue(queues, now)
		if q == nil {
			break
		}
		e := heap.Pop(&q.ready).(*entry)
		e.owner = &lease{store: s, id: e.task.ID}
		e.at = now.Add(r.LeaseDuration)
		e.task.Status = scheduler.StatusRunning
		e.task.UpdatedAt = now.UTC()
		e.task.Attempt++
		heap.Push(&q.leased, e)
		result = append(result, scheduler.Claim{Task: e.task, Lease: e.owner})
	}
	return result, nil
}

func (l *lease) Extend(ctx context.Context, d time.Duration) error {
	return l.update(ctx, func(q *queue, e *entry, now time.Time) error {
		if d <= 0 {
			return scheduler.ErrInvalidLease
		}
		if until := now.Add(d); until.After(e.at) {
			e.at = until
			heap.Fix(&q.leased, e.index)
			e.task.UpdatedAt = now.UTC()
		}
		return nil
	})
}

// Ownership, expiry and the state transition share the same lock.
func (l *lease) update(ctx context.Context, apply func(*queue, *entry, time.Time) error) error {
	s := l.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	if l.settled {
		return scheduler.ErrAlreadySettled
	}
	e := s.byID[l.id]
	now := time.Now()
	if e == nil || e.owner != l || e.task.Status != scheduler.StatusRunning || !now.Before(e.at) {
		return scheduler.ErrLeaseLost
	}
	return apply(s.spaces[e.task.Namespace].byType[e.task.Type], e, now)
}

func (l *lease) Complete(ctx context.Context) error {
	return l.settle(ctx, func(t *scheduler.Task) {
		t.Status = scheduler.StatusSucceeded
		t.CompletedAt = t.UpdatedAt
		t.LastError = ""
	})
}

func (l *lease) Retry(ctx context.Context, at time.Time, reason string) error {
	if at.IsZero() {
		return scheduler.ErrInvalidTask
	}
	return l.settle(ctx, func(t *scheduler.Task) {
		t.Status = scheduler.StatusPending
		t.RunAt = at.UTC()
		t.LastError = reason
		t.FailureCount++
	})
}

func (l *lease) Fail(ctx context.Context, reason string) error {
	return l.settle(ctx, func(t *scheduler.Task) {
		t.Status = scheduler.StatusFailed
		t.CompletedAt = t.UpdatedAt
		t.LastError = reason
		t.FailureCount++
	})
}

func (l *lease) Release(ctx context.Context) error {
	return l.settle(ctx, func(t *scheduler.Task) {
		t.Status = scheduler.StatusPending
		t.Attempt--
	})
}

func (l *lease) settle(ctx context.Context, change func(*scheduler.Task)) error {
	return l.update(ctx, func(q *queue, e *entry, now time.Time) error {
		heap.Remove(&q.leased, e.index)
		l.settled = true
		e.owner = nil
		e.task.UpdatedAt = now.UTC()
		change(&e.task)
		if e.task.Status == scheduler.StatusPending {
			q.enqueue(e)
		}
		return nil
	})
}
