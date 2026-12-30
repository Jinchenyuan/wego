package scheduler_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

type producerStore struct {
	scheduler.Store
	pings  atomic.Int32
	claims atomic.Int32
}

func (s *producerStore) Ping(context.Context) error {
	if s.pings.Add(1) == 1 {
		return scheduler.ErrStoreClosed
	}
	return nil
}
func (s *producerStore) ClaimDue(context.Context, scheduler.ClaimRequest) ([]scheduler.Claim, error) {
	s.claims.Add(1)
	return nil, scheduler.ErrInvalidClaim
}

func TestProducerOnly(t *testing.T) {
	store := &producerStore{Store: backend(t)}
	s := service(t, store, scheduler.WithProducerOnly(true))
	ctx := t.Context()
	check(t, s.Handle("job", noWork(t)), scheduler.ErrProducerOnly)
	enqueue(t, s, "before", time.Now(), scheduler.RetryPolicy{})
	check(t, s.Start(ctx), scheduler.ErrStoreClosed)
	check(t, s.CheckReady(ctx), scheduler.ErrRuntimeNotStarted)
	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	check(t, s.Start(parent), nil)
	check(t, s.Handle("job", noWork(t)), scheduler.ErrProducerOnly)
	check(t, s.CheckReady(ctx), nil)
	check(t, s.Start(ctx), scheduler.ErrRuntimeStarted)
	enqueue(t, s, "after", time.Now(), scheduler.RetryPolicy{})
	check(t, s.Reschedule(ctx, "after", time.Now()), nil)
	check(t, s.Cancel(ctx, "before"), nil)
	page, err := s.List(ctx, scheduler.ListOptions{})
	check(t, err, nil)
	if len(page.Items) != 2 {
		t.Fatal(page)
	}
	wait, stop := context.WithCancel(ctx)
	stop()
	check(t, s.Wait(wait), context.Canceled)
	check(t, s.CheckReady(ctx), nil)
	cancel()
	check(t, s.Wait(ctx), nil)
	check(t, s.Stop(ctx), nil)
	check(t, s.CheckReady(ctx), scheduler.ErrRuntimeStopped)
	check(t, s.Start(ctx), scheduler.ErrRuntimeStarted)
	state(t, s, "after", scheduler.StatusPending)
	if store.pings.Load() != 2 || store.claims.Load() != 0 {
		t.Fatal("unexpected backend calls")
	}
	defer func() {
		err, ok := recover().(error)
		if !ok || !errors.Is(err, scheduler.ErrProducerOnly) {
			t.Fatal(err)
		}
	}()
	s.MustHandle("job", noWork(t))
}
