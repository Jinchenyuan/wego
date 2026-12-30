// Package storetest checks the public Scheduler storage and lease contracts.
package storetest

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

// Run exercises a store through its public interfaces. For each subtest,
// factory must return a fresh, isolated store with room for at least 16 tasks
// and register any cleanup with t.Cleanup. Tests use real lease deadlines.
func Run(t *testing.T, factory func(*testing.T) scheduler.Store) {
	t.Helper()
	for _, tc := range []struct {
		name string
		run  func(suite)
	}{
		{"Snapshots", suite.snapshots},
		{"NamespaceAndKeys", suite.namespaceAndKeys},
		{"Pagination", suite.pagination},
		{"Eligibility", suite.eligibility},
		{"RetryReleaseComplete", suite.retryReleaseComplete},
		{"FailRescheduleCancel", suite.failRescheduleCancel},
		{"Cancellation", suite.cancellation},
		{"LeaseExpiry", suite.leaseExpiry},
		{"ConcurrentClaims", suite.concurrentClaims},
		{"ConcurrentSettlement", suite.concurrentSettlement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := factory(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			tc.run(suite{t, ctx, store, time.Now().UTC().Truncate(time.Second).Add(-time.Minute)})
		})
	}
}

type suite struct {
	*testing.T
	ctx   context.Context
	store scheduler.Store
	due   time.Time
}

func (s suite) check(err, want error) {
	s.Helper()
	if !errors.Is(err, want) {
		s.Fatalf("got error %v, want %v", err, want)
	}
}

func (s suite) task(key string) scheduler.Task {
	return scheduler.Task{
		ID: rand.Text(), Namespace: "orders", Key: key, Type: "expire", RunAt: s.due,
		Status: scheduler.StatusPending, Retry: scheduler.RetryPolicy{MaxAttempts: 2, Backoff: []time.Duration{time.Minute}},
		Payload: []byte{0, 255}, Headers: map[string]string{"source": "api"},
	}
}

func (s suite) create(task scheduler.Task) *scheduler.Task {
	s.Helper()
	got, err := s.store.Create(s.ctx, task)
	s.check(err, nil)
	if got == nil || got.ID != task.ID || got.Key != task.Key || got.Namespace != task.Namespace ||
		got.Status != scheduler.StatusPending || got.CreatedAt.IsZero() || got.UpdatedAt.Before(got.CreatedAt) {
		s.Fatalf("unexpected creation result: %+v", got)
	}
	return got
}

func (s suite) get(key string) *scheduler.Task {
	s.Helper()
	got, err := s.store.Get(s.ctx, "orders", key)
	s.check(err, nil)
	if got == nil || got.Key != key || got.Namespace != "orders" {
		s.Fatalf("unexpected task: %+v", got)
	}
	return got
}

func (s suite) snapshots() {
	task := s.task("a")
	checkAndMutate := func(got *scheduler.Task) {
		s.Helper()
		if !slices.Equal(got.Payload, []byte{0, 255}) || got.Headers["source"] != "api" ||
			!slices.Equal(got.Retry.Backoff, []time.Duration{time.Minute}) {
			s.Fatalf("snapshot aliases another result: %+v", got)
		}
		got.Payload[0] = 9
		got.Headers["source"] = "mutated"
		got.Retry.Backoff[0] = 0
	}
	created := s.create(task)
	checkAndMutate(&task)
	checkAndMutate(created)
	checkAndMutate(s.get("a"))
	page, err := s.store.List(s.ctx, "orders", scheduler.ListOptions{})
	s.check(err, nil)
	if page == nil || len(page.Items) != 1 {
		s.Fatalf("unexpected page: %+v", page)
	}
	checkAndMutate(&page.Items[0])
	claim := s.claims(request(), 1)[0]
	checkAndMutate(&claim.Task)
	checkAndMutate(s.get("a"))
	s.check(claim.Lease.Complete(s.ctx), nil)
	if created.Status != scheduler.StatusPending || claim.Task.Status != scheduler.StatusRunning {
		s.Fatal("earlier snapshots changed")
	}
}

func (s suite) namespaceAndKeys() {
	_, err := s.store.Get(s.ctx, "orders", "a")
	s.check(err, scheduler.ErrNotFound)
	s.check(s.store.Cancel(s.ctx, "orders", "a"), scheduler.ErrNotFound)
	s.check(s.store.Reschedule(s.ctx, "orders", "a", s.due), scheduler.ErrNotFound)
	s.create(s.task("a"))
	other := s.task("a")
	other.Namespace = "other"
	s.create(other)
	for i := range 2 {
		if i == 1 {
			s.check(s.store.Cancel(s.ctx, "orders", "a"), nil)
		}
		_, err = s.store.Create(s.ctx, s.task("a"))
		s.check(err, scheduler.ErrAlreadyExists)
	}
	got, err := s.store.Get(s.ctx, "other", "a")
	s.check(err, nil)
	if got == nil || got.ID != other.ID || got.Status != scheduler.StatusPending {
		s.Fatalf("namespace leak: %+v", got)
	}
	s.claims(request(), 0)
}

func (s suite) pagination() {
	a, b, c := s.task("a"), s.task("b"), s.task("c")
	c.RunAt = s.due.Add(time.Second)
	for _, task := range []scheduler.Task{c, b, a} {
		s.create(task)
	}
	s.create(s.task("canceled"))
	s.check(s.store.Cancel(s.ctx, "orders", "canceled"), nil)
	for i, task := range []scheduler.Task{a, b, a, b} {
		task.Key, task.ID = rand.Text(), rand.Text()
		switch i {
		case 0:
			task.Namespace = "other"
		case 1:
			task.Type = "other"
		case 2:
			task.RunAt = s.due.Add(-time.Second)
		case 3:
			task.RunAt = c.RunAt.Add(time.Second)
		}
		s.create(task)
	}
	o := scheduler.ListOptions{Type: "expire", Statuses: []scheduler.Status{scheduler.StatusPending}, RunFrom: s.due, RunTo: c.RunAt, Limit: 1}
	page, err := s.store.List(s.ctx, "orders", o)
	s.check(err, nil)
	if page == nil || len(page.Items) != 1 || page.Items[0].ID != min(a.ID, b.ID) || page.NextCursor == "" {
		s.Fatalf("first page: %+v", page)
	}
	o.Cursor = page.NextCursor
	_, err = s.store.List(s.ctx, "other", o)
	s.check(err, scheduler.ErrInvalidList)
	changed := o
	changed.Type = "other"
	_, err = s.store.List(s.ctx, "orders", changed)
	s.check(err, scheduler.ErrInvalidList)
	o.Limit = 2
	page, err = s.store.List(s.ctx, "orders", o)
	s.check(err, nil)
	if page == nil || len(page.Items) != 2 || page.Items[0].ID != max(a.ID, b.ID) || page.Items[1].ID != c.ID || page.NextCursor != "" {
		s.Fatalf("last page: %+v", page)
	}
	o.Cursor = "!bad cursor!"
	_, err = s.store.List(s.ctx, "orders", o)
	s.check(err, scheduler.ErrInvalidList)
}
