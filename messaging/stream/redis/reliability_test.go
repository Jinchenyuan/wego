package redisstream

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

func TestDelayedBeyondIdleAndTrim(t *testing.T) {
	s := testStream(t, WithIdleTimeout(50*time.Millisecond), WithClaimInterval(10*time.Millisecond))
	first := open(t, s, "g")
	other := open(t, s, "elsewhere")
	ctx := t.Context()
	send(t, s, "late")
	orig := take(t, first, "late", 1)
	orig.Delivery.Data[0] = 0
	orig.Delivery.Headers["名字"] = "changed"
	start := time.Now()
	const delay = 500 * time.Millisecond
	check(t, orig.Ack.Retry(ctx, delay), nil)
	check(t, orig.Ack.Ack(ctx), messaging.ErrAlreadySettled)
	check(t, first.Close(ctx), nil)
	check(t, take(t, other, "late", 1).Ack.Ack(ctx), nil)
	n, err := s.TrimBefore(ctx, "orders", time.Now().Add(time.Hour))
	check(t, err, nil)
	if n != 0 {
		t.Fatal("trim discarded a scheduled entry")
	}
	// A different service instance can drain new work before the retry is due.
	s2, err := New(testClient(t, 2), WithPrefix(s.opts.prefix), WithIdleTimeout(50*time.Millisecond), WithClaimInterval(10*time.Millisecond))
	check(t, err, nil)
	second := open(t, s2, "g")
	send(t, s, "new")
	check(t, take(t, second, "new", 1).Ack.Ack(ctx), nil)
	check(t, take(t, other, "new", 1).Ack.Ack(ctx), nil)
	next := take(t, second, "late", 2)
	if time.Since(start) < delay || !next.Delivery.PublishedAt.Equal(orig.Delivery.PublishedAt) ||
		next.Delivery.EntryID != orig.Delivery.EntryID {
		t.Fatal("early retry or identity change")
	}
	check(t, next.Ack.Ack(ctx), nil)
	n, err = s.TrimBefore(ctx, "orders", time.Now().Add(time.Hour))
	check(t, err, nil)
	if n != 2 {
		t.Fatal(n)
	}
}

func TestDeadLetterPages(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c := open(t, s, " Team ")
	other := open(t, s, "other")
	var originals []messaging.Delivery
	for _, id := range []string{"one", "two", "three"} {
		send(t, s, id)
		check(t, take(t, other, id, 1).Ack.Ack(ctx), nil)
		m := take(t, c, id, 1)
		originals = append(originals, m.Delivery.Clone())
		m.Delivery.Data[0] = 0
		m.Delivery.Headers["名字"] = "mutated"
		check(t, m.Ack.DeadLetter(ctx, "failed "+id), nil)
		check(t, m.Ack.DeadLetter(ctx, "again"), messaging.ErrAlreadySettled)
	}
	n, err := s.TrimBefore(ctx, "orders", time.Now().Add(time.Hour))
	check(t, err, nil)
	if n != 3 {
		t.Fatal(n)
	}
	page, err := s.DeadLetters(ctx, " Orders ", "TEAM", "", 2)
	check(t, err, nil)
	if len(page) != 2 {
		t.Fatal(page)
	}
	next, err := s.DeadLetters(ctx, "orders", "team", page[1].ID, 2)
	check(t, err, nil)
	if len(next) != 1 {
		t.Fatal(next)
	}
	for i, item := range append(page, next...) {
		if !reflect.DeepEqual(item.Delivery, originals[i]) || item.ID == "" || item.FailedAt.IsZero() ||
			item.Reason != "failed "+originals[i].MessageID {
			t.Fatal(item)
		}
	}
	for _, q := range []struct{ group, cursor string }{{"team", next[0].ID}, {"other", ""}} {
		empty, err := s.DeadLetters(ctx, "orders", q.group, q.cursor, 10)
		check(t, err, nil)
		if len(empty) != 0 {
			t.Fatal(empty)
		}
	}
	_, err = s.DeadLetters(ctx, "orders", "team", "junk", 1)
	check(t, err, messaging.ErrInvalidOption)
	_, err = s.DeadLetters(ctx, "orders", "team", "", 0)
	check(t, err, messaging.ErrInvalidReceiveLimit)
	_, err = s.DeadLetters(ctx, " ", "team", "", 1)
	check(t, err, messaging.ErrInvalidTopic)
}

func TestFailedTransitionsLeavePending(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c := open(t, s, "g").(*consumer)
	send(t, s, "one")
	m := take(t, c, "one", 1)
	// A Redis script error does not roll back an earlier write.
	for _, idx := range []int{1, 2, 3} {
		key := c.keys[idx]
		check(t, s.client.Set(ctx, key, "wrong-type", 0).Err(), nil)
		var err error
		if idx == 1 {
			err = m.Ack.Retry(ctx, time.Minute)
		} else {
			err = m.Ack.DeadLetter(ctx, "poison")
		}
		if err == nil {
			t.Fatal("expected a wrong-type error")
		}
		p, err := s.client.XPending(ctx, c.key, c.group).Result()
		check(t, err, nil)
		if p.Count != 1 || p.Consumers[c.owner] != 1 {
			t.Fatal(p)
		}
		check(t, s.client.Del(ctx, key).Err(), nil)
	}
	check(t, m.Ack.DeadLetter(ctx, "recovered"), nil)
	page, err := s.DeadLetters(ctx, "orders", "g", "", 10)
	check(t, err, nil)
	if len(page) != 1 || page[0].Reason != "recovered" {
		t.Fatal(page)
	}
}

func TestDelayedPrivateCleanup(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c := open(t, s, "").(*consumer)
	send(t, s, "private")
	send(t, s, "retry")
	send(t, s, "active")
	check(t, take(t, c, "private", 1).Ack.DeadLetter(ctx, "reason"), nil)
	check(t, take(t, c, "retry", 1).Ack.Retry(ctx, time.Hour), nil)
	check(t, take(t, c, "active", 1).Ack.(messaging.LeaseExtender).Extend(ctx, time.Minute), nil)
	check(t, c.Close(ctx), nil)
	n, err := s.client.Exists(ctx, c.keys[1:3]...).Result()
	check(t, err, nil)
	if n != 0 {
		t.Fatal("leaked temporary schedule or lease")
	}
	page, err := s.DeadLetters(ctx, "orders", "", "", 10)
	check(t, err, nil)
	if len(page) != 1 || page[0].Delivery.Group != "" {
		t.Fatal(page)
	}
}

func TestConcurrentTerminalOperations(t *testing.T) {
	s := testStream(t)
	c := open(t, s, "g")
	ctx := t.Context()
	send(t, s, "one")
	m := take(t, c, "one", 1)
	check(t, m.Ack.(messaging.LeaseExtender).Extend(ctx, time.Second), nil)
	var wg sync.WaitGroup
	errs := make(chan error, 30)
	for i := range cap(errs) {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				errs <- m.Ack.Ack(ctx)
			case 1:
				errs <- m.Ack.Retry(ctx, time.Hour)
			case 2:
				errs <- m.Ack.DeadLetter(ctx, "failed")
			}
		})
	}
	wg.Wait()
	close(errs)
	success := 0
	for err := range errs {
		if err == nil {
			success++
		} else {
			check(t, err, messaging.ErrAlreadySettled)
		}
	}
	if success != 1 {
		t.Fatal(success)
	}
	keys := c.(*consumer).keys
	leases, err := s.client.HLen(ctx, keys[2]).Result()
	check(t, err, nil)
	if leases != 0 {
		t.Fatal(leases)
	}
}

func TestManualLeaseAndRecovery(t *testing.T) {
	s := testStream(t, WithIdleTimeout(40*time.Millisecond), WithClaimInterval(10*time.Millisecond))
	first, second := open(t, s, "g"), open(t, s, "g")
	send(t, s, "leased")
	m := take(t, first, "leased", 1)
	ctx := t.Context()
	lease := m.Ack.(messaging.LeaseExtender)
	check(t, lease.Extend(ctx, 0), messaging.ErrInvalidOption)
	start := time.Now()
	const duration = 350 * time.Millisecond
	check(t, lease.Extend(ctx, duration), nil)
	check(t, lease.Extend(ctx, time.Millisecond), nil) // never shorten
	n := take(t, second, "leased", 2)
	if time.Since(start) < duration {
		t.Fatal("claimed an active lease")
	}
	check(t, lease.Extend(ctx, time.Second), messaging.ErrStaleDelivery)
	check(t, m.Ack.DeadLetter(ctx, "stale"), messaging.ErrStaleDelivery)
	check(t, m.Ack.Retry(ctx, time.Second), messaging.ErrStaleDelivery)
	check(t, n.Ack.Ack(ctx), nil)
	check(t, n.Ack.(messaging.LeaseExtender).Extend(ctx, time.Second), messaging.ErrAlreadySettled)
}

func TestRuntimeAutomaticRenewal(t *testing.T) {
	s := testStream(t, WithIdleTimeout(300*time.Millisecond), WithClaimInterval(20*time.Millisecond))
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})})
	check(t, svc.Start(ctx), nil)
	send(t, s, "slow")
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	other := open(t, s, "g")
	probe, stop := context.WithTimeout(ctx, 850*time.Millisecond)
	_, err = other.Receive(probe, 1)
	stop()
	close(release)
	stopErr := svc.Stop(ctx)
	check(t, err, context.DeadlineExceeded)
	check(t, stopErr, nil)
	p, err := s.client.XPending(ctx, s.key("orders"), "g:g").Result()
	check(t, err, nil)
	if p.Count != 0 {
		t.Fatal(p)
	}
}

func TestRuntimeRetryThenDeadLetter(t *testing.T) {
	s := testStream(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	svc, err := messaging.New(messaging.WithStream(s), messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
	check(t, err, nil)
	policy := messaging.RetryPolicy{Backoff: []time.Duration{100 * time.Millisecond}}
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Retry: policy, DeadLetter: true,
		Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
			if d.Attempt == 2 {
				cancel()
			}
			return errors.New("permanent")
		})})
	check(t, svc.Start(ctx), nil)
	send(t, s, "failed")
	check(t, svc.Wait(t.Context()), nil)
	page, err := s.DeadLetters(t.Context(), "orders", "g", "", 1)
	check(t, err, nil)
	if len(page) != 1 || page[0].Delivery.Attempt != 2 || page[0].Reason != "permanent" {
		t.Fatal(page)
	}
}

func TestRecoveryPriorityAndBatchLimit(t *testing.T) {
	s := testStream(t, WithIdleTimeout(100*time.Millisecond))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first := open(t, s, "g")
	for _, id := range []string{"idle", "due", "immediate", "fresh"} {
		send(t, s, id)
	}
	batch, err := first.Receive(ctx, 3)
	check(t, err, nil)
	if len(batch) != 3 {
		t.Fatal(len(batch))
	}
	check(t, batch[1].Ack.Retry(ctx, 10*time.Millisecond), nil)
	check(t, batch[2].Ack.Retry(ctx, 0), nil)
	check(t, first.Close(ctx), nil)
	time.Sleep(150 * time.Millisecond)
	next := open(t, s, "g")
	batch, err = next.Receive(ctx, 2)
	check(t, err, nil)
	if len(batch) != 2 || batch[0].Delivery.MessageID != "immediate" || batch[1].Delivery.MessageID != "due" {
		t.Fatalf("unexpected recovery order: %+v", batch)
	}
	for _, m := range batch {
		if m.Delivery.Attempt != 2 {
			t.Fatal(m.Delivery)
		}
		check(t, m.Ack.Ack(ctx), nil)
	}
	check(t, take(t, next, "idle", 2).Ack.Ack(ctx), nil)
	check(t, take(t, next, "fresh", 1).Ack.Ack(ctx), nil)
}
