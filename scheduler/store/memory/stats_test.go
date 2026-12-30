package memory

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

func TestStats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStore(t)
		ctx := t.Context()
		for _, id := range []string{"a", "b", "c", "later", "canceled"} {
			item := task(id, time.Now())
			if id == "later" {
				item.RunAt = item.RunAt.Add(time.Hour)
			}
			_, err := s.Create(ctx, item)
			check(t, err, nil)
		}
		check(t, s.Cancel(ctx, "orders", "canceled"), nil)
		r := request()
		r.Limit = 2
		claim(t, s, r, "a", "b")
		time.Sleep(time.Minute)
		want := scheduler.StoreStats{Pending: 2, Due: 1, Scheduled: 1, Running: 2, Expired: 2, OldestDueDelay: time.Minute}
		got, err := s.StoreStats(ctx, "orders")
		check(t, err, nil)
		if got != want {
			t.Fatal(got)
		}
		claim(t, s, request(), "a")
		want.Expired--
		got, err = s.StoreStats(ctx, "orders")
		check(t, err, nil)
		if got != want {
			t.Fatal(got)
		}
		got, err = s.StoreStats(ctx, "other")
		check(t, err, nil)
		if got != (scheduler.StoreStats{}) {
			t.Fatal(got)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, err = s.StoreStats(canceled, "orders")
		check(t, err, context.Canceled)
		check(t, s.Close(ctx), nil)
		_, err = s.StoreStats(ctx, "orders")
		check(t, err, scheduler.ErrStoreClosed)
	})
}
