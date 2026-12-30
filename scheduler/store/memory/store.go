// Package memory implements an in-process Scheduler store. All tasks,
// including terminal records, are retained until Close. There is no
// persistence, background polling or automatic execution.
package memory

import (
	"container/heap"
	"context"
	"sync"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
	"github.com/Jinchenyuan/wego/scheduler/internal/storeutil"
)

var (
	_ scheduler.Store         = (*Store)(nil)
	_ scheduler.HealthChecker = (*Store)(nil)
)

// Store is safe for concurrent use. Construct it with New.
type Store struct {
	mu       sync.RWMutex // covers both indexes, queue membership and lease ownership
	spaces   map[string]*namespace
	byID     map[string]*entry
	capacity int
}

type options struct{ capacity int }

// Option configures a new store.
type Option func(*options) error

// WithCapacity sets a positive store-wide record limit, including terminal tasks.
func WithCapacity(n int) Option {
	return func(o *options) error {
		if n <= 0 {
			return scheduler.ErrInvalidOption
		}
		o.capacity = n
		return nil
	}
}

// New creates an empty store. By default capacity is unlimited.
func New(opts ...Option) (*Store, error) {
	var o options
	for _, opt := range opts {
		if opt == nil {
			return nil, scheduler.ErrInvalidOption
		}
		if err := opt(&o); err != nil {
			return nil, err
		}
	}
	return &Store{spaces: make(map[string]*namespace), byID: make(map[string]*entry), capacity: o.capacity}, nil
}

// Close drops all records and invalidates outstanding leases. It is idempotent.
func (s *Store) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spaces == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.spaces = nil
	s.byID = nil
	return nil
}

// Ping reports whether the store is open.
func (s *Store) Ping(ctx context.Context) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.check(ctx)
}

func (s *Store) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.spaces == nil {
		return scheduler.ErrStoreClosed
	}
	return nil
}

// Create stores a fresh pending task. IDs are unique across this store.
func (s *Store) Create(ctx context.Context, t scheduler.Task) (*scheduler.Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := storeutil.ValidateNew(t); err != nil {
		return nil, err
	}
	t.RunAt = t.RunAt.UTC()
	t = t.Clone()
	s.mu.Lock()
	err := s.insert(ctx, &t)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	result := t.Clone()
	return &result, nil
}

func (s *Store) insert(ctx context.Context, t *scheduler.Task) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	ns := s.spaces[t.Namespace]
	if s.byID[t.ID] != nil || (ns != nil && ns.byKey[t.Key] != nil) {
		return scheduler.ErrAlreadyExists
	}
	if s.capacity > 0 && len(s.byID) >= s.capacity {
		return scheduler.ErrStoreFull
	}
	if ns == nil {
		ns = &namespace{byKey: make(map[string]*entry), byType: make(map[string]*queue)}
		s.spaces[t.Namespace] = ns
	}
	q := ns.byType[t.Type]
	if q == nil {
		q = &queue{}
		ns.byType[t.Type] = q
	}
	t.CreatedAt = time.Now().UTC()
	t.UpdatedAt = t.CreatedAt
	e := &entry{task: *t}
	s.byID[t.ID] = e
	ns.byKey[t.Key] = e
	q.enqueue(e)
	return nil
}

func (s *Store) lookup(ctx context.Context, space, key string) (*entry, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	if !storeutil.ValidName(space) || !storeutil.ValidName(key) {
		return nil, scheduler.ErrInvalidTask
	}
	if ns := s.spaces[space]; ns != nil {
		if e := ns.byKey[key]; e != nil {
			return e, nil
		}
	}
	return nil, scheduler.ErrNotFound
}

// Get returns an independent snapshot of the task.
func (s *Store) Get(ctx context.Context, space, key string) (*scheduler.Task, error) {
	s.mu.RLock()
	e, err := s.lookup(ctx, space, key)
	if err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	task := e.task
	s.mu.RUnlock()
	out := task.Clone()
	return &out, nil
}

// Cancel leaves already canceled tasks untouched.
func (s *Store) Cancel(ctx context.Context, space, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.lookup(ctx, space, key)
	if err != nil {
		return err
	}
	t := &e.task
	if !t.Status.CanCancel() {
		return scheduler.ErrStateConflict
	}
	if t.Status == scheduler.StatusCanceled {
		return nil
	}
	if t.Status == scheduler.StatusPending {
		heap.Remove(&s.spaces[space].byType[t.Type].ready, e.index)
	}
	t.Status = scheduler.StatusCanceled
	t.CanceledAt = time.Now().UTC()
	t.UpdatedAt = t.CanceledAt
	t.CompletedAt = time.Time{}
	return nil
}

// Reschedule resets a pending or failed task and its retry budget.
func (s *Store) Reschedule(ctx context.Context, space, key string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.lookup(ctx, space, key)
	if err != nil {
		return err
	}
	if at.IsZero() {
		return scheduler.ErrInvalidTask
	}
	t := &e.task
	if !t.Status.CanReschedule() {
		return scheduler.ErrStateConflict
	}
	q := s.spaces[space].byType[t.Type]
	t.Status = scheduler.StatusPending
	t.Attempt, t.FailureCount, t.LastError = 0, 0, ""
	t.CompletedAt, t.CanceledAt = time.Time{}, time.Time{}
	t.UpdatedAt = time.Now().UTC()
	t.RunAt = at.UTC()
	if e.index < 0 {
		q.enqueue(e)
	} else {
		e.at = t.RunAt
		heap.Fix(&q.ready, e.index)
	}
	return nil
}
