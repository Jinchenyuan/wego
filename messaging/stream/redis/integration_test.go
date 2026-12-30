package redisstream

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

func TestRuntimeRestart(t *testing.T) {
	s := testStream(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := func(id string) {
		t.Helper()
		reports := make(chan messaging.RuntimeError, 4)
		done := make(chan messaging.Delivery, 4)
		svc, err := messaging.New(messaging.WithStream(s), messaging.WithRetryPolicy(messaging.RetryPolicy{MaxDeliver: 2}),
			messaging.WithErrorHandler(func(e messaging.RuntimeError) { reports <- e }))
		check(t, err, nil)
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "inventory", Concurrency: 2,
			Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
				if d.Attempt == 1 {
					return errors.New("busy")
				}
				done <- *d
				return nil
			})})
		check(t, svc.Start(ctx), nil)
		select {
		case d := <-done:
			if d.MessageID != id || d.Attempt != 2 {
				t.Fatal(d)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		check(t, svc.Stop(ctx), nil)
		check(t, svc.Wait(ctx), nil)
		if len(reports) != 1 || (<-reports).Attempt != 1 || len(done) != 0 {
			t.Fatal("wrong retry count")
		}
		pending, err := s.client.XPending(ctx, s.key("orders"), "g:inventory").Result()
		check(t, err, nil)
		if pending.Count != 0 {
			t.Fatal(pending)
		}
	}
	send(t, s, "first")
	run("first")
	send(t, s, "offline")
	run("offline")
	check(t, s.Ping(ctx), nil)
}

func TestRetryIsScopedAndPrioritized(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	first := open(t, s, "g")
	other := open(t, s, "other")
	send(t, s, "one")
	send(t, s, "two")
	m := take(t, first, "one", 1)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	check(t, m.Ack.Ack(cancelled), context.Canceled)
	check(t, m.Ack.Retry(ctx, -1), messaging.ErrInvalidRetryPolicy)
	check(t, m.Ack.Retry(ctx, 0), nil)
	check(t, first.Close(ctx), nil)
	second := open(t, s, "g")
	check(t, take(t, second, "one", 2).Ack.Ack(ctx), nil)
	check(t, take(t, second, "two", 1).Ack.Ack(ctx), nil)
	b, err := other.Receive(ctx, 8)
	check(t, err, nil)
	if len(b) != 2 || b[0].Delivery.Attempt != 1 || b[1].Delivery.Attempt != 1 {
		t.Fatal(b)
	}
	for _, m := range b {
		check(t, m.Ack.Ack(ctx), nil)
	}
	n, err := s.client.XLen(ctx, s.key("orders")).Result()
	check(t, err, nil)
	if n != 2 {
		t.Fatalf("retry duplicated stream entry, length=%d", n)
	}
}

func TestConcurrentGroupMembers(t *testing.T) {
	s := testStream(t)
	other, err := New(testClient(t, 2), WithPrefix(s.opts.prefix))
	check(t, err, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const count = 40
	for i := range count {
		send(t, s, fmt.Sprint(i))
	}
	seen := make(chan string, count)
	var wg sync.WaitGroup
	for _, stream := range []*Stream{s, other} {
		c := open(t, stream, "competing")
		wg.Go(func() {
			for range count / 2 {
				b, err := c.Receive(ctx, 1)
				if err != nil {
					t.Error(err)
					return
				}
				if err = b[0].Ack.Ack(ctx); err != nil {
					t.Error(err)
					return
				}
				seen <- b[0].Delivery.MessageID
			}
		})
	}
	wg.Wait()
	close(seen)
	unique := map[string]bool{}
	for id := range seen {
		unique[id] = true
	}
	if len(unique) != count {
		t.Fatal(len(unique))
	}
}

func TestRecoveryCursor(t *testing.T) {
	s := testStream(t, WithIdleTimeout(time.Minute))
	ctx := t.Context()
	old := open(t, s, "g")
	for i := range 24 {
		send(t, s, fmt.Sprint(i))
	}
	b, err := old.Receive(ctx, 24)
	check(t, err, nil)
	if len(b) != 24 {
		t.Fatal(len(b))
	}
	// Only the last entry qualifies. COUNT 1 forces multiple cursor pages.
	last := b[len(b)-1].Delivery.EntryID
	check(t, s.client.Do(ctx, "XCLAIM", s.key("orders"), "g:g", "orphan", 0, last,
		"IDLE", 120000, "JUSTID").Err(), nil)
	recovered := take(t, open(t, s, "g"), "23", 2)
	check(t, recovered.Ack.Ack(ctx), nil)
	for _, m := range b[:23] {
		check(t, m.Ack.Ack(ctx), nil)
	}
}

func TestNoAckAndTimestampTrim(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c, err := s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "one", DeliveryMode: messaging.AtMostOnce})
	check(t, err, nil)
	defer c.Close(ctx)
	key := s.key("orders")
	// Use fixed Redis timestamps to verify the exact exclusive threshold.
	for _, id := range []string{"1000-1", "1000-10", "1001-0"} {
		check(t, s.client.XAdd(ctx, &redis.XAddArgs{Stream: key, ID: id, Values: []any{
			"id", id, "key", "", "type", "created", "data", "", "headers", "null", "published", time.Now().UnixNano(),
		}}).Err(), nil)
	}
	b, err := c.Receive(ctx, 3)
	check(t, err, nil)
	if len(b) != 3 || b[0].Ack != nil || b[0].Delivery.Consumer == "" {
		t.Fatal(b)
	}
	p, err := s.client.XPending(ctx, key, "g:one").Result()
	check(t, err, nil)
	if p.Count != 0 {
		t.Fatal(p)
	}
	n, err := s.TrimBefore(ctx, "orders", time.UnixMilli(1001))
	check(t, err, nil)
	if n != 2 {
		t.Fatalf("trimmed %d", n)
	}
}

func TestCloseAndConnectionFailure(t *testing.T) {
	s := testStream(t, WithBlock(time.Second))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	c := open(t, s, "g")
	done := make(chan error, 1)
	go func() { _, err := c.Receive(ctx, 1); done <- err }()
	// Wait for the consumer to be registered by XREADGROUP on the server.
	for {
		members, err := s.client.XInfoConsumers(ctx, s.key("orders"), "g:g").Result()
		check(t, err, nil)
		if len(members) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	check(t, c.Close(ctx), nil)
	check(t, <-done, messaging.ErrConsumerClosed)
	check(t, c.Close(ctx), nil)
	_, err := c.Receive(ctx, 1)
	check(t, err, messaging.ErrConsumerClosed)
	client := testClient(t, 3)
	disconnected, err := New(client, WithPrefix(s.opts.prefix))
	check(t, err, nil)
	c, err = disconnected.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "g"})
	check(t, err, nil)
	send(t, s, "one")
	b, err := c.Receive(ctx, 1)
	check(t, err, nil)
	check(t, client.Close(), nil)
	if b[0].Ack.Ack(ctx) == nil {
		t.Fatal("acknowledged after disconnect")
	}
	if _, err = c.Receive(ctx, 1); err == nil {
		t.Fatal("read after disconnect")
	}
	if _, err = disconnected.Publish(ctx, "orders", event("two")); err == nil {
		t.Fatal("published after disconnect")
	}
	if c.Close(ctx) == nil {
		t.Fatal("expected cleanup failure")
	}
	p, err := s.client.XPending(ctx, s.key("orders"), "g:g").Result()
	check(t, err, nil)
	if p.Count != 1 {
		t.Fatal("unconfirmed entry lost")
	}
}

func TestMalformedEntryAndKeyIsolation(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	if strings.Count(s.key("a}{b"), "{") != 1 || s.key("a}{b") == s.key("ab") {
		t.Fatal("unsafe topic encoding")
	}
	c := open(t, s, "g")
	check(t, s.client.XAdd(ctx, &redis.XAddArgs{Stream: s.key("orders"), Values: []any{"id", "invalid"}}).Err(), nil)
	_, err := c.Receive(ctx, 1)
	check(t, err, messaging.ErrInvalidDelivery)
	p, err := s.client.XPending(ctx, s.key("orders"), "g:g").Result()
	check(t, err, nil)
	if p.Count != 1 {
		t.Fatal(p)
	}
}

// Lua numbers lose precision beyond 2^53. Two pending boundaries can differ
// by just one sequence number and belong to different groups.
func TestTrimProtectsLargeSequenceIDs(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	key := s.key("orders")
	for _, id := range []string{"1000-1", "1000-9007199254740992", "1000-9007199254740993"} {
		check(t, s.client.XAdd(ctx, &redis.XAddArgs{Stream: key, ID: id, Values: []any{
			"id", id, "key", "", "type", "created", "data", "", "headers", "null", "published", time.Now().UnixNano(),
		}}).Err(), nil)
	}
	for i, group := range []string{"a", "b"} {
		c := open(t, s, group)
		batch, err := c.Receive(ctx, 3)
		check(t, err, nil)
		if len(batch) != 3 {
			t.Fatal(len(batch))
		}
		for j, m := range batch {
			if j != 2-i {
				check(t, m.Ack.Ack(ctx), nil)
			}
		}
	}
	n, err := s.TrimBefore(ctx, "orders", time.UnixMilli(1001))
	check(t, err, nil)
	if n != 1 {
		t.Fatalf("trim crossed pending boundary: %d", n)
	}
}

func TestTypeOnlyMessageAndCanceledRead(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c := open(t, s, "g")
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	id, err := svc.Publish(ctx, "Orders", messaging.Message{Type: "started"})
	check(t, err, nil)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.Receive(cancelled, 1)
	check(t, err, context.Canceled)
	b, err := c.Receive(ctx, 1)
	check(t, err, nil)
	if len(b) != 1 || b[0].Delivery.MessageID != id || b[0].Delivery.Type != "started" || len(b[0].Delivery.Data) != 0 {
		t.Fatal(b)
	}
	check(t, b[0].Ack.Ack(ctx), nil)
}
