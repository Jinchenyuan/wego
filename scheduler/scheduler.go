package scheduler

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// Service manages tasks in one namespace. Its methods are concurrency-safe.
type Service struct {
	opts     options
	mu       sync.RWMutex
	handlers map[string]Handler
	run      *execution
}

// New validates the final options without touching the store or starting workers.
func New(opts ...Option) (*Service, error) {
	o := options{
		name: "scheduler", namespace: "default", workerID: rand.Text(),
		concurrency: 1, pollInterval: time.Second, leaseDuration: 30 * time.Second,
	}
	for _, opt := range opts {
		if opt == nil {
			return nil, ErrInvalidOption
		}
		opt(&o)
	}
	if isNil(o.store) {
		return nil, ErrStoreRequired
	}
	if o.name == "" || o.namespace == "" {
		return nil, fmt.Errorf("%w: empty name or namespace", ErrInvalidOption)
	}
	if o.workerID == "" || o.concurrency <= 0 || o.pollInterval <= 0 || o.leaseDuration <= 0 || o.handlerTimeout < 0 {
		return nil, fmt.Errorf("%w: invalid worker configuration", ErrInvalidOption)
	}
	policy, err := o.retry.resolve(RetryPolicy{MaxAttempts: 3, Backoff: []time.Duration{time.Minute, 5 * time.Minute}})
	if err != nil {
		return nil, err
	}
	if err := o.validateObservation(); err != nil {
		return nil, err
	}
	o.retry = policy
	return &Service{opts: o, handlers: make(map[string]Handler)}, nil
}

// Name returns the service name, defaulting to "scheduler".
func (s *Service) Name() string { return s.opts.name }

// Namespace returns the scope used by all task operations.
func (s *Service) Namespace() string { return s.opts.namespace }

// Schedule creates a task without requiring a local handler. A past RunAt
// makes the task eligible immediately. Callers may reuse spec after return.
func (s *Service) Schedule(ctx context.Context, spec TaskSpec) (*Task, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key, typ := strings.TrimSpace(spec.Key), strings.TrimSpace(spec.Type)
	if key == "" || typ == "" || spec.RunAt.IsZero() {
		return nil, ErrInvalidTask
	}
	policy, err := spec.Retry.resolve(s.opts.retry)
	if err != nil {
		return nil, err
	}
	task := Task{
		ID: rand.Text(), Namespace: s.opts.namespace, Key: key, Type: typ,
		Payload: slices.Clone(spec.Payload), Headers: maps.Clone(spec.Headers),
		RunAt: spec.RunAt.UTC(), Status: StatusPending, Retry: policy,
	}
	o := &s.opts
	if len(o.schedule) == 0 && o.observer == nil {
		return s.create(ctx, task)
	}
	op := operation{start: time.Now()}
	if len(o.schedule) > 0 {
		if task.Headers == nil {
			task.Headers = make(map[string]string)
		}
		op.info = o.info("schedule", &task, task.Headers)
		ctx, err = op.enter(ctx, o.schedule)
	}
	var result *Task
	if err == nil {
		result, err = s.create(ctx, task)
	}
	elapsed := time.Since(op.start)
	o.emit(Event{Kind: EventSchedule, TaskType: task.Type, Duration: elapsed, Err: err})
	op.finish(o, Result{Duration: elapsed, Err: err})
	return result, err
}

func (s *Service) create(ctx context.Context, task Task) (*Task, error) {
	created, err := s.opts.store.Create(ctx, task)
	if err != nil {
		return nil, err
	}
	if created == nil || created.ID != task.ID || created.Type != task.Type || created.Status != StatusPending {
		return nil, ErrInvalidStoreResult
	}
	result, err := s.snapshot(created, task.Key)
	if err == nil {
		s.wake()
	}
	return result, err
}

// Get returns a caller-owned snapshot for key.
func (s *Service) Get(ctx context.Context, key string) (*Task, error) {
	key, err := prepareKey(ctx, key)
	if err != nil {
		return nil, err
	}
	task, err := s.opts.store.Get(ctx, s.opts.namespace, key)
	if err != nil {
		return nil, err
	}
	return s.snapshot(task, key)
}

func (s *Service) validResult(task *Task) bool {
	return task != nil && task.Namespace == s.opts.namespace && task.ID != "" &&
		task.Key != "" && task.Type != "" && !task.RunAt.IsZero() && task.Status.Valid()
}

func (s *Service) snapshot(task *Task, key string) (*Task, error) {
	if !s.validResult(task) || task.Key != key {
		return nil, ErrInvalidStoreResult
	}
	snapshot := task.Clone()
	return &snapshot, nil
}

// List returns one page of tasks. Limit defaults to 50 and is capped at 200.
func (s *Service) List(ctx context.Context, opts ListOptions) (*ListResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	opts, err := opts.Prepare()
	if err != nil {
		return nil, err
	}
	page, err := s.opts.store.List(ctx, s.opts.namespace, opts)
	if err != nil {
		return nil, err
	}
	if page == nil || len(page.Items) > opts.Limit {
		return nil, ErrInvalidStoreResult
	}
	out := &ListResult{Items: make([]Task, len(page.Items)), NextCursor: page.NextCursor}
	for i := range page.Items {
		task := &page.Items[i]
		if !s.validResult(task) {
			return nil, ErrInvalidStoreResult
		}
		out.Items[i] = task.Clone()
	}
	return out, nil
}

// Cancel atomically cancels pending or failed work. Repeated cancellation succeeds.
func (s *Service) Cancel(ctx context.Context, key string) error {
	key, err := prepareKey(ctx, key)
	if err != nil {
		return err
	}
	return s.opts.store.Cancel(ctx, s.opts.namespace, key)
}

// Reschedule resets a pending or failed task for execution at runAt.
func (s *Service) Reschedule(ctx context.Context, key string, runAt time.Time) error {
	key, err := prepareKey(ctx, key)
	if err != nil {
		return err
	}
	if runAt.IsZero() {
		return ErrInvalidTask
	}
	if err := s.opts.store.Reschedule(ctx, s.opts.namespace, key, runAt.UTC()); err != nil {
		return err
	}
	s.wake()
	return nil
}

func prepareKey(ctx context.Context, key string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", ErrInvalidTask
	}
	return key, nil
}
