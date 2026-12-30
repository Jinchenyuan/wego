// This test runs in a separate application module with no Mesa dependency.
package consumer

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// A sequential test double for a producer and a worker sharing a backend.
// It records the requests and models only the transitions used in this test.
type fixture struct {
	tasks map[[2]string]scheduler.Task
	owner *receipt
}

var _ scheduler.Store = (*fixture)(nil)

func (f *fixture) Create(_ context.Context, task scheduler.Task) (*scheduler.Task, error) {
	k := [2]string{task.Namespace, task.Key}
	if _, ok := f.tasks[k]; ok {
		return nil, scheduler.ErrAlreadyExists
	}
	task.CreatedAt = time.Now()
	task.UpdatedAt = task.CreatedAt
	f.tasks[k] = task
	return &task, nil
}

func (f *fixture) Get(_ context.Context, ns, key string) (*scheduler.Task, error) {
	task, ok := f.tasks[[2]string{ns, key}]
	if !ok {
		return nil, scheduler.ErrNotFound
	}
	return &task, nil
}

func (f *fixture) List(_ context.Context, ns string, _ scheduler.ListOptions) (*scheduler.ListResult, error) {
	page := new(scheduler.ListResult)
	for _, task := range f.tasks {
		if task.Namespace == ns {
			page.Items = append(page.Items, task)
		}
	}
	return page, nil
}

func (f *fixture) Cancel(ctx context.Context, ns, key string) error {
	task, err := f.Get(ctx, ns, key)
	if err != nil {
		return err
	}
	if !task.Status.CanCancel() {
		return scheduler.ErrStateConflict
	}
	if task.Status != scheduler.StatusCanceled {
		task.Status = scheduler.StatusCanceled
		task.CanceledAt = time.Now()
		f.tasks[[2]string{ns, key}] = *task
	}
	return nil
}

func (f *fixture) Reschedule(ctx context.Context, ns, key string, at time.Time) error {
	task, err := f.Get(ctx, ns, key)
	if err != nil {
		return err
	}
	if !task.Status.CanReschedule() {
		return scheduler.ErrStateConflict
	}
	task.Status, task.RunAt = scheduler.StatusPending, at
	task.Attempt, task.FailureCount, task.LastError, task.CompletedAt = 0, 0, "", time.Time{}
	f.tasks[[2]string{ns, key}] = *task
	return nil
}

func (f *fixture) ClaimDue(_ context.Context, req scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	for k, task := range f.tasks {
		if task.Namespace == req.Namespace && slices.Contains(req.Types, task.Type) &&
			task.Status == scheduler.StatusPending && !task.RunAt.After(time.Now()) {
			task.Status = scheduler.StatusRunning
			task.Attempt++
			f.tasks[k] = task
			f.owner = &receipt{store: f, key: k}
			return []scheduler.Claim{{Task: task.Clone(), Lease: f.owner}}, nil
		}
	}
	return nil, nil
}

// Only completion is exercised. Unexpected lease operations fail the test.
type receipt struct {
	scheduler.Lease
	store   *fixture
	key     [2]string
	settled bool
}

func (r *receipt) Complete(context.Context) error {
	if r.settled {
		return scheduler.ErrAlreadySettled
	}
	task := r.store.tasks[r.key]
	if r.store.owner != r || task.Status != scheduler.StatusRunning {
		return scheduler.ErrLeaseLost
	}
	task.Status = scheduler.StatusSucceeded
	task.CompletedAt = time.Now()
	r.store.tasks[r.key] = task
	r.settled = true
	return nil
}

func TestExternalStore(t *testing.T) {
	ctx := t.Context()
	store := &fixture{tasks: make(map[[2]string]scheduler.Task)}
	newService := func(name, ns string) *scheduler.Service {
		svc, err := scheduler.New(scheduler.WithName(name), scheduler.WithNamespace(ns), scheduler.WithStore(store))
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}
	producer := newService("api", "orders")
	worker := newService("worker", "orders")
	other := newService("api", "inventory")
	spec := scheduler.TaskSpec{Key: "42", Type: "expire", RunAt: time.Now().Add(-time.Minute)}
	task, err := producer.Schedule(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = producer.Schedule(ctx, spec); !errors.Is(err, scheduler.ErrAlreadyExists) {
		t.Fatal(err)
	}
	if _, err = other.Get(ctx, "42"); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatal(err)
	}
	second, err := other.Schedule(ctx, spec)
	if err != nil || second.ID == task.ID {
		t.Fatal(second, err)
	}
	page, err := producer.List(ctx, scheduler.ListOptions{})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != task.ID {
		t.Fatal(page, err)
	}
	for range 2 {
		if err = other.Cancel(ctx, " 42 "); err != nil {
			t.Fatal(err)
		}
	}
	if err = other.Reschedule(ctx, "42", time.Now()); !errors.Is(err, scheduler.ErrStateConflict) {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Second)
	if err = producer.Reschedule(ctx, " 42 ", at); err != nil {
		t.Fatal(err)
	}
	got, err := worker.Get(ctx, "42")
	if err != nil || got.ID != task.ID || !got.RunAt.Equal(at) || got.Status != scheduler.StatusPending {
		t.Fatal(got, err)
	}

	claim := func(s *scheduler.Service) []scheduler.Claim {
		claims, err := store.ClaimDue(ctx, scheduler.ClaimRequest{
			Namespace: s.Namespace(), Types: s.Types(), WorkerID: "w1", Limit: 1, LeaseDuration: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		return claims
	}
	handler := scheduler.HandlerFunc(func(context.Context, *scheduler.Task) error { return nil })
	worker.MustHandle("invoice", handler)
	if len(claim(producer)) != 0 || len(claim(worker)) != 0 {
		t.Fatal("claimed without a matching handler")
	}
	worker.MustHandle("expire", handler)
	claims := claim(worker)
	if len(claims) != 1 || claims[0].Task.ID != task.ID {
		t.Fatal(claims)
	}
	if err = producer.Cancel(ctx, "42"); !errors.Is(err, scheduler.ErrStateConflict) {
		t.Fatal(err)
	}
	// Simulate expiry and reclamation by another worker with the same name.
	old := claims[0].Lease
	previous := claims[0].Task
	previous.Status = scheduler.StatusPending
	store.tasks[[2]string{"orders", "42"}] = previous
	claims = claim(worker)
	if len(claims) != 1 || claims[0].Task.Attempt != 2 || claims[0].Task.ID != task.ID {
		t.Fatal(claims)
	}
	if err = old.Complete(ctx); !errors.Is(err, scheduler.ErrLeaseLost) {
		t.Fatal(err)
	}
	if err = claims[0].Lease.Complete(ctx); err != nil {
		t.Fatal(err)
	}
	if err = claims[0].Lease.Complete(ctx); !errors.Is(err, scheduler.ErrAlreadySettled) {
		t.Fatal(err)
	}
	if err = producer.Reschedule(ctx, "42", at); !errors.Is(err, scheduler.ErrStateConflict) {
		t.Fatal(err)
	}
}
