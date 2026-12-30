package memory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

func check(t testing.TB, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func newStore(t testing.TB, opts ...Option) *Store {
	t.Helper()
	s, err := New(opts...)
	check(t, err, nil)
	return s
}

func task(id string, at time.Time) scheduler.Task {
	return scheduler.Task{
		ID: id, Key: id, Namespace: "orders", Type: "expire", Status: scheduler.StatusPending,
		RunAt: at, Retry: scheduler.RetryPolicy{MaxAttempts: 1},
	}
}

func request() scheduler.ClaimRequest {
	return scheduler.ClaimRequest{Namespace: "orders", Types: []string{"expire"}, Limit: 1, WorkerID: "worker", LeaseDuration: time.Minute}
}

func claim(t testing.TB, s *Store, r scheduler.ClaimRequest, ids ...string) []scheduler.Claim {
	t.Helper()
	got, err := s.ClaimDue(t.Context(), r)
	check(t, err, nil)
	if len(got) != len(ids) {
		t.Fatalf("claims: got %v, want %v", got, ids)
	}
	for i, id := range ids {
		if got[i].Task.ID != id {
			t.Fatalf("claim %d: got %s, want %s", i, got[i].Task.ID, id)
		}
	}
	return got
}

func TestCapacity(t *testing.T) {
	for _, opt := range []Option{nil, WithCapacity(-1), WithCapacity(0)} {
		_, err := New(opt)
		check(t, err, scheduler.ErrInvalidOption)
	}
	s := newStore(t, WithCapacity(3))
	ctx := t.Context()
	now := time.Now()
	for _, id := range []string{"a", "b", "c"} {
		_, err := s.Create(ctx, task(id, now))
		check(t, err, nil)
	}
	check(t, s.Cancel(ctx, "orders", "c"), nil)
	check(t, claim(t, s, request(), "a")[0].Lease.Complete(ctx), nil)
	check(t, claim(t, s, request(), "b")[0].Lease.Fail(ctx, "failed"), nil)
	another := task("d", now)
	another.Namespace = "other"
	_, err := s.Create(ctx, another)
	check(t, err, scheduler.ErrStoreFull)
	another.ID = "a"
	_, err = s.Create(ctx, another)
	check(t, err, scheduler.ErrAlreadyExists)
	_, err = s.Create(ctx, task("c", now))
	check(t, err, scheduler.ErrAlreadyExists)
	page, err := s.List(ctx, "orders", scheduler.ListOptions{})
	check(t, err, nil)
	if len(page.Items) != 3 {
		t.Fatal("terminal history lost")
	}
	check(t, s.Reschedule(ctx, "orders", "b", now), nil)
	claim(t, s, request(), "b")
}

func TestClose(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	check(t, s.Close(canceled), context.Canceled)
	check(t, s.Ping(ctx), nil)
	now := time.Now()
	_, err := s.Create(ctx, task("a", now))
	check(t, err, nil)
	l := claim(t, s, request(), "a")[0].Lease
	check(t, s.Close(ctx), nil)
	check(t, s.Close(ctx), nil)
	if s.spaces != nil || s.byID != nil {
		t.Fatal("records retained after close")
	}
	want := scheduler.ErrStoreClosed
	check(t, s.Ping(ctx), want)
	_, err = s.Create(ctx, task("b", now))
	check(t, err, want)
	_, err = s.Get(ctx, "orders", "a")
	check(t, err, want)
	_, err = s.List(ctx, "orders", scheduler.ListOptions{})
	check(t, err, want)
	check(t, s.Cancel(ctx, "orders", "a"), want)
	check(t, s.Reschedule(ctx, "orders", "a", now), want)
	_, err = s.ClaimDue(ctx, request())
	check(t, err, want)
	check(t, l.Extend(ctx, time.Minute), want)
	check(t, l.Complete(ctx), want)
}

func TestInvalidInput(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	valid := task("a", time.Now())
	for _, change := range []func(*scheduler.Task){
		func(t *scheduler.Task) { t.Namespace = " a" },
		func(t *scheduler.Task) { t.ID = "" },
		func(t *scheduler.Task) { t.Type = "" },
		func(t *scheduler.Task) { t.Key = "" },
		func(t *scheduler.Task) { t.RunAt = time.Time{} },
		func(t *scheduler.Task) { t.Status = scheduler.StatusRunning },
		func(t *scheduler.Task) { t.FailureCount = 1 },
		func(t *scheduler.Task) { t.Attempt = 1 },
		func(t *scheduler.Task) { t.CompletedAt = time.Now() },
	} {
		bad := valid
		change(&bad)
		_, err := s.Create(ctx, bad)
		check(t, err, scheduler.ErrInvalidTask)
	}
	bad := valid
	bad.Retry.MaxAttempts = 0
	_, err := s.Create(ctx, bad)
	check(t, err, scheduler.ErrInvalidRetryPolicy)
	_, err = s.Get(ctx, "orders", " ")
	check(t, err, scheduler.ErrInvalidTask)
	_, err = s.List(ctx, "", scheduler.ListOptions{})
	check(t, err, scheduler.ErrInvalidTask)
	_, err = s.List(ctx, "orders", scheduler.ListOptions{Limit: -1})
	check(t, err, scheduler.ErrInvalidList)
	_, err = s.Create(ctx, valid)
	check(t, err, nil)
	check(t, s.Reschedule(ctx, "orders", "a", time.Time{}), scheduler.ErrInvalidTask)
	l := claim(t, s, request(), "a")[0].Lease
	check(t, l.Extend(ctx, 0), scheduler.ErrInvalidLease)
	check(t, l.Retry(ctx, time.Time{}, "err"), scheduler.ErrInvalidTask)
	check(t, l.Complete(ctx), nil)
}

func TestDeadlineAndRecoveryOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		at := time.Now().Add(time.Minute)
		for _, id := range []string{"c", "b", "a", "d"} {
			item := task(id, at)
			if id == "b" {
				item.Type = "pay"
			}
			_, err := s.Create(ctx, item)
			check(t, err, nil)
		}
		r := request()
		r.Types = []string{"pay", "expire", "expire"}
		r.Limit = math.MaxInt
		claim(t, s, r)
		time.Sleep(time.Minute)
		cs := claim(t, s, r, "a", "b", "c", "d")
		check(t, cs[0].Lease.Extend(ctx, 2*time.Minute), nil)
		check(t, cs[0].Lease.Extend(ctx, time.Second), nil)
		time.Sleep(time.Minute)
		check(t, cs[1].Lease.Complete(ctx), scheduler.ErrLeaseLost)
		r.Limit = 2
		second := claim(t, s, r, "b", "c")
		check(t, cs[3].Lease.Release(ctx), scheduler.ErrLeaseLost)
		check(t, s.Cancel(ctx, "orders", "d"), scheduler.ErrStateConflict)
		check(t, s.Reschedule(ctx, "orders", "d", at), scheduler.ErrStateConflict)
		check(t, second[1].Lease.Release(ctx), nil)
		next := claim(t, s, r, "c", "d")
		if next[0].Task.Attempt != 2 || next[1].Task.Attempt != 2 {
			t.Fatal("bad attempt after reclaim")
		}
		check(t, cs[2].Lease.Complete(ctx), scheduler.ErrLeaseLost)
		check(t, second[1].Lease.Complete(ctx), scheduler.ErrAlreadySettled)
		claim(t, s, r)
		time.Sleep(time.Minute)
		check(t, cs[0].Lease.Extend(ctx, time.Hour), scheduler.ErrLeaseLost)
		r.Limit = math.MaxInt
		claim(t, s, r, "a", "b", "c", "d")
	})
}

func TestPagination(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	now := time.Now()
	for i := range 431 {
		_, err := s.Create(ctx, task(fmt.Sprintf("%03d", i), now))
		check(t, err, nil)
	}
	o := scheduler.ListOptions{Limit: 500, Statuses: []scheduler.Status{scheduler.StatusRunning, scheduler.StatusPending, scheduler.StatusRunning}}
	first, err := s.List(ctx, "orders", o)
	check(t, err, nil)
	if len(first.Items) != 200 || first.NextCursor == "" || o.Statuses[0] != scheduler.StatusRunning {
		t.Fatal("limit or filter mutation")
	}
	check(t, s.Cancel(ctx, "orders", "199"), nil)
	o.Statuses = []scheduler.Status{scheduler.StatusPending}
	o.Cursor = first.NextCursor
	_, err = s.List(ctx, "orders", o)
	check(t, err, scheduler.ErrInvalidList)
	o.Statuses = append(o.Statuses, scheduler.StatusRunning)
	o.Limit = 0
	for start := 200; start < 431; start += 50 {
		page, err := s.List(ctx, "orders", o)
		check(t, err, nil)
		if len(page.Items) != min(50, 431-start) {
			t.Fatalf("page size %d", len(page.Items))
		}
		for i, item := range page.Items {
			if item.ID != fmt.Sprintf("%03d", start+i) {
				t.Fatalf("item %d: %s", start+i, item.ID)
			}
		}
		o.Cursor = page.NextCursor
	}
	if o.Cursor != "" {
		t.Fatal("unexpected next page")
	}
}

func TestRaceCancelClaim(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	for i := range 100 {
		key := fmt.Sprint(i)
		_, err := s.Create(ctx, task(key, time.Now()))
		check(t, err, nil)
		result := make(chan error)
		go func() { result <- s.Cancel(ctx, "orders", key) }()
		cs, err := s.ClaimDue(ctx, request())
		cancelErr := <-result
		check(t, err, nil)
		if len(cs) == 0 {
			check(t, cancelErr, nil)
			continue
		}
		check(t, cancelErr, scheduler.ErrStateConflict)
		check(t, cs[0].Lease.Complete(ctx), nil)
	}
}

func TestExpiredLastRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		item := task("job", time.Now())
		item.Retry.MaxAttempts = 2
		_, err := s.Create(ctx, item)
		check(t, err, nil)
		r := request()
		first := claim(t, s, r, "job")[0]
		check(t, first.Lease.Retry(ctx, time.Now().Add(time.Second), "busy"), nil)
		claim(t, s, r)
		time.Sleep(time.Second)
		last := claim(t, s, r, "job")[0]
		time.Sleep(r.LeaseDuration)
		recovered := claim(t, s, r, "job")[0]
		if recovered.Task.Attempt != 3 || recovered.Task.FailureCount != 1 || recovered.Task.LastError != "busy" {
			t.Fatalf("retry budget changed on expiry: %+v", recovered.Task)
		}
		check(t, last.Lease.Fail(ctx, "late"), scheduler.ErrLeaseLost)
		check(t, recovered.Lease.Fail(ctx, "failed"), nil)
		got, err := s.Get(ctx, "orders", "job")
		check(t, err, nil)
		if got.Status != scheduler.StatusFailed || got.FailureCount != 2 || got.LastError != "failed" {
			t.Fatalf("final failure: %+v", got)
		}
	})
}
