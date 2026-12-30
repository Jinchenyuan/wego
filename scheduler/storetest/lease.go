package storetest

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

func request() scheduler.ClaimRequest {
	return scheduler.ClaimRequest{Namespace: "orders", WorkerID: "worker", Types: []string{"expire"}, Limit: 1, LeaseDuration: time.Minute}
}

func (s suite) claims(r scheduler.ClaimRequest, count int) []scheduler.Claim {
	s.Helper()
	got, err := s.store.ClaimDue(s.ctx, r)
	s.check(err, nil)
	if len(got) != count {
		s.Fatalf("got %d claims, want %d", len(got), count)
	}
	for _, c := range got {
		if c.Lease == nil || c.Task.Namespace != r.Namespace || c.Task.Status != scheduler.StatusRunning || c.Task.Attempt < 1 {
			s.Fatalf("bad claim: %+v", c)
		}
	}
	return got
}

func (s suite) eligibility() {
	for _, key := range []string{"late", "early", "future", "ignored"} {
		task := s.task(key)
		switch key {
		case "early":
			task.Type = "pay"
			task.RunAt = s.due.Add(-time.Minute)
		case "future":
			task.RunAt = s.due.Add(time.Hour)
		case "ignored":
			task.Type = "ignored"
		}
		s.create(task)
	}
	r := request()
	r.Limit = 0
	_, err := s.store.ClaimDue(s.ctx, r)
	s.check(err, scheduler.ErrInvalidClaim)
	r.Limit = 1
	r.Types = nil
	s.claims(r, 0)
	r.Types = []string{"expire", "pay"}
	if c := s.claims(r, 1)[0]; c.Task.Key != "early" {
		s.Fatalf("claimed %s first", c.Task.Key)
	}
	r.Limit = 10
	if c := s.claims(r, 1)[0]; c.Task.Key != "late" {
		s.Fatalf("claimed %s second", c.Task.Key)
	}
	s.claims(r, 0)
}

func (s suite) rejectChanges(key string) {
	s.Helper()
	s.check(s.store.Cancel(s.ctx, "orders", key), scheduler.ErrStateConflict)
	s.check(s.store.Reschedule(s.ctx, "orders", key, s.due), scheduler.ErrStateConflict)
}

func (s suite) rejectLease(l scheduler.Lease, want error) {
	s.Helper()
	s.check(l.Extend(s.ctx, time.Minute), want)
	s.check(l.Complete(s.ctx), want)
	s.check(l.Retry(s.ctx, s.due, "old"), want)
	s.check(l.Fail(s.ctx, "old"), want)
	s.check(l.Release(s.ctx), want)
}

func (s suite) retryReleaseComplete() {
	original := s.create(s.task("a"))
	c := s.claims(request(), 1)[0]
	s.rejectChanges("a")
	at := s.due.Add(time.Second)
	s.check(c.Lease.Retry(s.ctx, at, "busy"), nil)
	s.rejectLease(c.Lease, scheduler.ErrAlreadySettled)
	checkPending := func() {
		got := s.get("a")
		if got.Status != scheduler.StatusPending || got.Attempt != 1 || got.FailureCount != 1 || got.LastError != "busy" ||
			!got.RunAt.Equal(at) || !got.CompletedAt.IsZero() || got.ID != original.ID {
			s.Fatalf("pending: %+v", got)
		}
	}
	checkPending()
	c = s.claims(request(), 1)[0]
	s.check(c.Lease.Release(s.ctx), nil)
	checkPending()
	next := s.claims(request(), 1)[0]
	s.rejectLease(c.Lease, scheduler.ErrAlreadySettled)
	if next.Task.Attempt != 2 || next.Task.ID != original.ID || next.Task.FailureCount != 1 {
		s.Fatalf("reclaimed: %+v", next)
	}
	s.check(next.Lease.Complete(s.ctx), nil)
	s.rejectLease(next.Lease, scheduler.ErrAlreadySettled)
	s.rejectChanges("a")
	got := s.get("a")
	if got.Status != scheduler.StatusSucceeded || got.LastError != "" || got.CompletedAt.IsZero() || got.FailureCount != 1 {
		s.Fatalf("success: %+v", got)
	}
	s.claims(request(), 0)
}

func (s suite) failRescheduleCancel() {
	created := s.create(s.task("a"))
	fail := func() {
		c := s.claims(request(), 1)[0]
		s.check(c.Lease.Fail(s.ctx, "bad"), nil)
		got := s.get("a")
		if got.Status != scheduler.StatusFailed || got.LastError != "bad" || got.CompletedAt.IsZero() || got.FailureCount != 1 {
			s.Fatalf("failure: %+v", got)
		}
		s.claims(request(), 0)
	}
	fail()
	at := s.due.Add(time.Hour)
	s.check(s.store.Reschedule(s.ctx, "orders", "a", at), nil)
	got := s.get("a")
	if got.ID != created.ID || !got.CreatedAt.Equal(created.CreatedAt) || !got.RunAt.Equal(at) ||
		got.Status != scheduler.StatusPending || got.Attempt != 0 || got.FailureCount != 0 || got.LastError != "" ||
		!got.CompletedAt.IsZero() || !got.CanceledAt.IsZero() {
		s.Fatalf("rescheduled: %+v", got)
	}
	s.claims(request(), 0)
	s.check(s.store.Reschedule(s.ctx, "orders", "a", s.due), nil)
	fail()
	s.check(s.store.Cancel(s.ctx, "orders", "a"), nil)
	first := s.get("a")
	s.check(s.store.Cancel(s.ctx, "orders", "a"), nil)
	second := s.get("a")
	if second.Status != scheduler.StatusCanceled || second.CanceledAt.IsZero() || !second.CanceledAt.Equal(first.CanceledAt) {
		s.Fatalf("canceled: %+v", second)
	}
	s.check(s.store.Reschedule(s.ctx, "orders", "a", at), scheduler.ErrStateConflict)
}

func (s suite) cancellation() {
	ctx, cancel := context.WithCancel(s.ctx)
	cancel()
	task := s.task("a")
	_, err := s.store.Create(ctx, task)
	s.check(err, context.Canceled)
	s.create(task)
	_, err = s.store.Get(ctx, "orders", "a")
	s.check(err, context.Canceled)
	_, err = s.store.List(ctx, "orders", scheduler.ListOptions{})
	s.check(err, context.Canceled)
	s.check(s.store.Cancel(ctx, "orders", "a"), context.Canceled)
	s.check(s.store.Reschedule(ctx, "orders", "a", s.due.Add(time.Hour)), context.Canceled)
	_, err = s.store.ClaimDue(ctx, request())
	s.check(err, context.Canceled)
	l := s.claims(request(), 1)[0].Lease
	s.check(l.Extend(ctx, time.Minute), context.Canceled)
	s.check(l.Complete(ctx), context.Canceled)
	s.check(l.Retry(ctx, s.due, "busy"), context.Canceled)
	s.check(l.Fail(ctx, "bad"), context.Canceled)
	s.check(l.Release(ctx), context.Canceled)
	s.check(l.Complete(s.ctx), nil)
}

func (s suite) leaseExpiry() {
	for _, key := range []string{"renew", "expire"} {
		task := s.task(key)
		task.Retry = scheduler.RetryPolicy{MaxAttempts: 1}
		s.create(task)
	}
	r := request()
	r.Limit = 2
	r.LeaseDuration = 250 * time.Millisecond
	cs := s.claims(r, 2)
	renew, expire := cs[0], cs[1]
	s.check(renew.Lease.Extend(s.ctx, time.Minute), nil)
	time.Sleep(r.LeaseDuration + 30*time.Millisecond)
	s.rejectLease(expire.Lease, scheduler.ErrLeaseLost)
	fresh := s.claims(request(), 1)[0]
	if fresh.Task.ID != expire.Task.ID || fresh.Task.Attempt != 2 || fresh.Task.FailureCount != 0 {
		s.Fatalf("reclaimed: %+v", fresh)
	}
	s.rejectLease(expire.Lease, scheduler.ErrLeaseLost)
	s.claims(request(), 0)
	s.check(fresh.Lease.Complete(s.ctx), nil)
	s.check(renew.Lease.Complete(s.ctx), nil)
}

func (s suite) concurrentClaims() {
	const workers = 8
	for i := range workers * 2 {
		s.create(s.task(strconv.Itoa(i)))
	}
	type result struct {
		claims []scheduler.Claim
		err    error
	}
	start := make(chan struct{})
	results := make(chan result, workers)
	for i := range workers {
		go func() {
			<-start
			r := request()
			r.WorkerID = strconv.Itoa(i)
			r.Limit = 3
			cs, err := s.store.ClaimDue(s.ctx, r)
			results <- result{cs, err}
		}()
	}
	close(start)
	seen := map[string]bool{}
	for range workers {
		res := <-results
		if res.err != nil || len(res.claims) > 3 {
			s.Errorf("claimed %d: %v", len(res.claims), res.err)
		}
		for _, c := range res.claims {
			if seen[c.Task.ID] || c.Task.Attempt != 1 {
				s.Errorf("duplicate claim: %+v", c.Task)
			}
			seen[c.Task.ID] = true
		}
	}
	if len(seen) != workers*2 {
		s.Fatalf("claimed %d distinct tasks", len(seen))
	}
}

func (s suite) concurrentSettlement() {
	s.create(s.task("a"))
	l := s.claims(request(), 1)[0].Lease
	start := make(chan struct{})
	results := make(chan error, 4)
	for _, fn := range []func(context.Context) error{l.Complete, l.Release,
		func(ctx context.Context) error { return l.Fail(ctx, "bad") },
		func(ctx context.Context) error { return l.Retry(ctx, s.due, "busy") },
	} {
		go func() { <-start; results <- fn(s.ctx) }()
	}
	close(start)
	wins := 0
	for range 4 {
		if err := <-results; err == nil {
			wins++
		} else if !errors.Is(err, scheduler.ErrAlreadySettled) {
			s.Errorf("settlement: %v", err)
		}
	}
	if wins != 1 {
		s.Fatalf("got %d successful settlements", wins)
	}
}
