package memory_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	"github.com/Jinchenyuan/wego/messaging/streamtest"
)

func TestContract(t *testing.T) {
	streamtest.Run(t, func(t *testing.T) messaging.Stream { return newStream(t) })
}

func newStream(t *testing.T, opts ...memory.Option) *memory.Stream {
	t.Helper()
	s, err := memory.New(opts...)
	check(t, err, nil)
	t.Cleanup(func() { check(t, s.Close(context.Background()), nil) })
	return s
}

func check(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func open(t *testing.T, s *memory.Stream, group string, mode messaging.DeliveryMode) messaging.Consumer {
	t.Helper()
	c, err := s.Subscribe(t.Context(), messaging.ConsumerConfig{
		Topic: " Orders ", Group: group, Consumer: " worker ", DeliveryMode: mode,
	})
	check(t, err, nil)
	return c
}

func event(id string) messaging.Message {
	return messaging.Message{MessageID: id, Type: "created"}
}

func send(t *testing.T, s *memory.Stream, id string, want error) {
	t.Helper()
	got, err := s.Publish(t.Context(), "ORDERS", event(id))
	check(t, err, want)
	if (want != nil && got != "") || (want == nil && got != id) {
		t.Fatalf("Publish(%q) returned %q, %v", id, got, err)
	}
}

func receive(t *testing.T, c messaging.Consumer, limit int, ids ...string) []messaging.ReceivedMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	batch, err := c.Receive(ctx, limit)
	check(t, err, nil)
	if len(batch) != len(ids) {
		t.Fatalf("received %v, want %v", batch, ids)
	}
	for i, id := range ids {
		if batch[i].Delivery.MessageID != id {
			t.Fatalf("got %v, want %v", batch, ids)
		}
	}
	return batch
}

func TestValidation(t *testing.T) {
	for _, opt := range []memory.Option{nil, memory.WithCapacity(0), memory.WithCapacity(-1)} {
		_, err := memory.New(opt)
		check(t, err, messaging.ErrInvalidOption)
	}
	s := newStream(t)
	ctx := t.Context()
	if s.Capabilities() != (messaging.Capabilities{ConsumerGroups: true, AtLeastOnce: true, AtMostOnce: true}) {
		t.Fatal(s.Capabilities())
	}
	_, err := s.Publish(ctx, " ", event("id"))
	check(t, err, messaging.ErrInvalidTopic)
	for _, msg := range []messaging.Message{event(""), event(" "), {MessageID: "id"}} {
		_, err = s.Publish(ctx, "orders", msg)
		check(t, err, messaging.ErrInvalidMessage)
	}
	_, err = s.Subscribe(ctx, messaging.ConsumerConfig{})
	check(t, err, messaging.ErrInvalidTopic)
	_, err = s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", DeliveryMode: 42})
	check(t, err, messaging.ErrInvalidDeliveryMode)
	c := open(t, s, " Billing ", messaging.AtLeastOnce)
	_, err = c.Receive(ctx, -1)
	check(t, err, messaging.ErrInvalidReceiveLimit)
	cfg := messaging.ConsumerConfig{Topic: "ORDERS", Group: "billing", DeliveryMode: messaging.AtMostOnce}
	_, err = s.Subscribe(ctx, cfg)
	check(t, err, messaging.ErrInvalidDeliveryMode)
	check(t, c.Close(ctx), nil)
	_, err = s.Subscribe(ctx, cfg)
	check(t, err, messaging.ErrInvalidDeliveryMode)
}

func TestCapacityAndAtomicFanout(t *testing.T) {
	s := newStream(t, memory.WithCapacity(2), memory.WithCapacity(1))
	ctx := t.Context()
	slow := open(t, s, "slow", messaging.AtLeastOnce)
	fast := open(t, s, "fast", messaging.AtMostOnce)
	send(t, s, "one", nil)
	if m := receive(t, fast, 1, "one")[0]; m.Ack != nil {
		t.Fatal("unexpected at-most-once receipt")
	}
	send(t, s, "rejected-ready", messaging.ErrStreamFull)
	m := receive(t, slow, 1, "one")[0]
	send(t, s, "rejected-pending", messaging.ErrStreamFull)
	check(t, m.Ack.Retry(ctx, 0), nil)
	check(t, receive(t, slow, 1, "one")[0].Ack.Ack(ctx), nil)
	send(t, s, "two", nil)
	receive(t, fast, 1, "two")
	check(t, slow.Close(ctx), nil)
	send(t, s, "rejected-offline", messaging.ErrStreamFull)
	slow = open(t, s, "slow", messaging.AtLeastOnce)
	check(t, receive(t, slow, 1, "two")[0].Ack.Ack(ctx), nil)
	send(t, s, "three", nil)
	receive(t, fast, 1, "three")
}

func TestDefaultCapacity(t *testing.T) {
	s := newStream(t)
	open(t, s, "", messaging.AtMostOnce)
	for range 1024 {
		send(t, s, "same", nil)
	}
	send(t, s, "overflow", messaging.ErrStreamFull)
}

func TestCloseAndReconnect(t *testing.T) {
	s := newStream(t)
	ctx := t.Context()
	send(t, s, "before", nil)
	a := open(t, s, " Billing ", messaging.AtLeastOnce)
	b := open(t, s, "billing", messaging.AtLeastOnce)
	for _, id := range []string{"1", "2", "3", "4"} {
		send(t, s, id, nil)
	}
	first := receive(t, a, 2, "1", "2")
	third := receive(t, b, 1, "3")[0]
	check(t, a.Close(ctx), nil)
	check(t, a.Close(ctx), nil)
	check(t, third.Ack.Ack(ctx), nil)
	check(t, b.Close(ctx), nil)
	send(t, s, "offline", nil)
	c := open(t, s, "BILLING", messaging.AtLeastOnce)
	batch := receive(t, c, 10, "4", "1", "2", "offline")
	for i, old := range first {
		d := batch[i+1].Delivery
		if d.Attempt != 2 || d.EntryID != old.Delivery.EntryID ||
			!d.PublishedAt.Equal(old.Delivery.PublishedAt) || d.Consumer != "worker" ||
			d.Topic != "orders" || d.Group != "billing" {
			t.Fatalf("invalid redelivery: %+v", d)
		}
		check(t, old.Ack.Ack(ctx), messaging.ErrStaleDelivery)
		check(t, old.Ack.Retry(ctx, 0), messaging.ErrStaleDelivery)
	}
	for _, m := range batch {
		check(t, m.Ack.Ack(ctx), nil)
		check(t, m.Ack.Ack(ctx), messaging.ErrAlreadySettled)
	}
}

func TestUngroupedAndServicePublish(t *testing.T) {
	s := newStream(t, memory.WithCapacity(1))
	ctx := t.Context()
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	a := open(t, s, "", messaging.AtLeastOnce)
	b := open(t, s, "  ", messaging.AtMostOnce)
	msg := messaging.Message{Data: []byte{0xff, 0, 0x80}, Headers: map[string]string{"x": "initial"}}
	id, err := svc.Publish(ctx, " orders ", msg)
	check(t, err, nil)
	msg.Data[0], msg.Headers["x"] = 0, "caller"
	first := receive(t, a, 10, id)[0]
	first.Delivery.Data[0], first.Delivery.Headers["x"] = 1, "consumer"
	second := receive(t, b, 10, id)[0]
	d := second.Delivery
	if d.Data[0] != 0xff || d.Headers["x"] != "initial" || d.Group != "" ||
		d.EntryID == "" || d.EntryID != first.Delivery.EntryID || !d.PublishedAt.Equal(first.Delivery.PublishedAt) {
		t.Fatalf("invalid fanout: %+v", d)
	}
	check(t, a.Close(ctx), nil)
	check(t, first.Ack.Ack(ctx), messaging.ErrStaleDelivery)
	send(t, s, "discard", nil)
	check(t, b.Close(ctx), nil)
	c := open(t, s, "", messaging.AtMostOnce)
	send(t, s, "new", nil)
	receive(t, c, 1, "new")
}

func TestRetryGoesToTail(t *testing.T) {
	s := newStream(t)
	c := open(t, s, "g", messaging.AtLeastOnce)
	send(t, s, "same", nil)
	send(t, s, "same", nil)
	m := receive(t, c, 1, "same")[0]
	check(t, m.Ack.Retry(t.Context(), 0), nil)
	batch := receive(t, c, 2, "same", "same")
	if batch[0].Delivery.EntryID == m.Delivery.EntryID || batch[0].Delivery.Attempt != 1 ||
		batch[1].Delivery.EntryID != m.Delivery.EntryID || batch[1].Delivery.Attempt != 2 {
		t.Fatal(batch)
	}
}

func TestCancellationAndShutdown(t *testing.T) {
	s := newStream(t, memory.WithCapacity(1))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := messaging.ConsumerConfig{Topic: "orders", Group: "g"}
	_, err := s.Subscribe(ctx, cfg)
	check(t, err, context.Canceled)
	_, err = s.Publish(ctx, "orders", event("canceled"))
	check(t, err, context.Canceled)
	c, err := s.Subscribe(t.Context(), cfg)
	check(t, err, nil)
	send(t, s, "one", nil)
	_, err = c.Receive(ctx, 1)
	check(t, err, context.Canceled)
	m := receive(t, c, 1, "one")[0]
	if m.Delivery.Consumer == "" {
		t.Fatal("empty generated consumer name")
	}
	check(t, m.Ack.Ack(ctx), context.Canceled)
	check(t, m.Ack.Retry(ctx, 0), context.Canceled)
	check(t, m.Ack.Retry(t.Context(), -1), messaging.ErrInvalidRetryPolicy)
	send(t, s, "two", messaging.ErrStreamFull)
	check(t, s.Close(ctx), nil)
	check(t, s.Close(t.Context()), nil)
	check(t, m.Ack.Ack(t.Context()), messaging.ErrStaleDelivery)
	send(t, s, "three", messaging.ErrStreamClosed)
	_, err = s.Subscribe(t.Context(), cfg)
	check(t, err, messaging.ErrStreamClosed)
	_, err = c.Receive(t.Context(), 1)
	check(t, err, messaging.ErrStreamClosed)
	check(t, c.Close(ctx), nil)
}

func TestWakeups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStream(t)
		a := open(t, s, "g", messaging.AtLeastOnce)
		b := open(t, s, "g", messaging.AtLeastOnce)
		wait := func(ctx context.Context, c messaging.Consumer) <-chan error {
			ch := make(chan error, 1)
			go func() {
				_, err := c.Receive(ctx, 1)
				ch <- err
			}()
			synctest.Wait() // Receive has reached the blocking select.
			return ch
		}
		ctx, cancel := context.WithCancel(t.Context())
		one := wait(ctx, a)
		two := wait(t.Context(), a)
		three := wait(t.Context(), b)
		cancel()
		check(t, <-one, context.Canceled)
		check(t, a.Close(t.Context()), nil)
		check(t, <-two, messaging.ErrConsumerClosed)
		send(t, s, "one", nil)
		check(t, <-three, nil)
		four := wait(t.Context(), b)
		check(t, s.Close(t.Context()), nil)
		check(t, <-four, messaging.ErrStreamClosed)
	})
}

func TestConcurrentCompetition(t *testing.T) {
	const count = 400
	s := newStream(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	results := make(chan string, count)
	var workers sync.WaitGroup
	for range 8 {
		c := open(t, s, "shared", messaging.AtLeastOnce)
		workers.Go(func() {
			for {
				batch, err := c.Receive(ctx, 7)
				if err != nil {
					if ctx.Err() == nil {
						t.Error(err)
					}
					return
				}
				for _, m := range batch {
					if err := m.Ack.Ack(ctx); err != nil {
						t.Error(err)
						return
					}
					results <- m.Delivery.MessageID
				}
			}
		})
	}
	var publishers sync.WaitGroup
	for p := range 4 {
		publishers.Go(func() {
			for i := p; i < count; i += 4 {
				if _, err := s.Publish(ctx, "orders", event(strconv.Itoa(i))); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	publishers.Wait()
	seen := make(map[string]bool)
	for range count {
		select {
		case id := <-results:
			if seen[id] {
				t.Errorf("duplicate message %q", id)
			}
			seen[id] = true
		case <-ctx.Done():
			workers.Wait()
			t.Fatalf("received %d unique messages", len(seen))
		}
	}
	cancel()
	workers.Wait()
	if len(results) > 0 {
		t.Fatal("unexpected additional deliveries")
	}
}

func TestCloseRacesWithSettlement(t *testing.T) {
	s := newStream(t)
	ctx := t.Context()
	for range 50 {
		c := open(t, s, "g", messaging.AtLeastOnce)
		send(t, s, "event", nil)
		m := receive(t, c, 1, "event")[0]
		var ack, retry, closeErr error
		var wg sync.WaitGroup
		wg.Go(func() { ack = m.Ack.Ack(ctx) })
		wg.Go(func() { retry = m.Ack.Retry(ctx, 0) })
		wg.Go(func() { closeErr = c.Close(ctx) })
		wg.Wait()
		check(t, closeErr, nil)
		switch {
		case ack == nil:
			check(t, retry, messaging.ErrAlreadySettled)
		case retry == nil:
			check(t, ack, messaging.ErrAlreadySettled)
		default:
			check(t, ack, messaging.ErrStaleDelivery)
			check(t, retry, messaging.ErrStaleDelivery)
		}
		next := open(t, s, "g", messaging.AtLeastOnce)
		send(t, s, "marker", nil)
		if ack != nil {
			d := receive(t, next, 1, "event")[0]
			if d.Delivery.Attempt != 2 {
				t.Fatal(d.Delivery)
			}
			check(t, d.Ack.Ack(ctx), nil)
		}
		check(t, receive(t, next, 1, "marker")[0].Ack.Ack(ctx), nil)
		check(t, next.Close(ctx), nil)
	}
}

func TestGroupStats(t *testing.T) {
	s := newStream(t)
	c := open(t, s, " G ", messaging.AtLeastOnce)
	open(t, s, "", messaging.AtLeastOnce)
	send(t, s, "one", nil)
	send(t, s, "two", nil)
	ack := receive(t, c, 1, "one")[0].Ack
	ctx := t.Context()
	stats, err := s.GroupStats(ctx, " Orders ", " G ")
	check(t, err, nil)
	if stats != (messaging.GroupStats{Lag: 1, Pending: 1}) {
		t.Fatal(stats)
	}
	check(t, ack.Retry(ctx, 0), nil)
	stats, err = s.GroupStats(ctx, "orders", "g")
	check(t, err, nil)
	if stats != (messaging.GroupStats{Lag: 2}) {
		t.Fatal(stats)
	}
	_, err = s.GroupStats(ctx, "orders", "")
	check(t, err, messaging.ErrGroupNotFound)
	check(t, s.Close(ctx), nil)
	_, err = s.GroupStats(ctx, "orders", "g")
	check(t, err, messaging.ErrStreamClosed)
}

func TestAtMostOnceMixedOwnership(t *testing.T) {
	s := newStream(t)
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	first := open(t, s, "first", messaging.AtMostOnce)
	publish := func(id string) {
		m := messaging.Message{MessageID: id, Data: []byte("x"), Headers: map[string]string{"key": "v"}}
		_, err := svc.Publish(t.Context(), "orders", m)
		check(t, err, nil)
		m.Data[0], m.Headers["key"] = 'y', "changed"
	}
	publish("solo")
	second := open(t, s, "second", messaging.AtMostOnce)
	publish("shared")
	for _, msg := range receive(t, first, 2, "solo", "shared") {
		d := msg.Delivery
		if string(d.Data) != "x" || d.Headers["key"] != "v" {
			t.Fatal(d)
		}
		d.Data[0], d.Headers["key"] = 'z', "modified"
	}
	d := receive(t, second, 1, "shared")[0].Delivery
	if string(d.Data) != "x" || d.Headers["key"] != "v" {
		t.Fatal(d)
	}
}
