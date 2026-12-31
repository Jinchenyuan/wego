// Package streamtest checks the common Messaging stream contract.
// It has no dependency on a particular backend.
package streamtest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

// Run exercises each advertised delivery mode and, when available, named
// groups. Each factory call must provide an isolated, empty stream with
// room for at least two messages per group. Register backend cleanup with
// t.Cleanup. The suite closes the consumers it opens.
func Run(t *testing.T, factory func(*testing.T) messaging.Stream) {
	t.Helper()
	caps := factory(t).Capabilities()
	if !caps.AtLeastOnce && !caps.AtMostOnce {
		t.Fatal("stream must support a delivery mode")
	}
	run := func(name string, mode messaging.DeliveryMode, test func(*suite)) {
		t.Run(name, func(t *testing.T) {
			s := factory(t)
			if s.Capabilities() != caps {
				t.Fatal("inconsistent capabilities")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			test(&suite{T: t, ctx: ctx, stream: s, caps: caps, mode: mode})
		})
	}
	check := func(name string, mode messaging.DeliveryMode) {
		run(name+"/Delivery", mode, (*suite).delivery)
		run(name+"/RetainedDelivery", mode, (*suite).retainedDelivery)
		run(name+"/Receive", mode, (*suite).lifecycle)
		if caps.ConsumerGroups {
			run(name+"/Groups", mode, (*suite).groups)
		}
	}
	if caps.AtLeastOnce {
		check("AtLeastOnce", messaging.AtLeastOnce)
		run("AtLeastOnce/Retry", messaging.AtLeastOnce, (*suite).retry)
		run("AtLeastOnce/ConcurrentSettlement", messaging.AtLeastOnce, (*suite).concurrentSettlement)
		if caps.DelayedRetry {
			run("AtLeastOnce/DelayedRetry", messaging.AtLeastOnce, (*suite).delayedRetry)
		}
		if caps.DeadLetter {
			run("AtLeastOnce/DeadLetter", messaging.AtLeastOnce, (*suite).deadLetter)
		}
		if caps.LeaseExtension {
			run("AtLeastOnce/Extend", messaging.AtLeastOnce, (*suite).extend)
		}
	}
	if caps.AtMostOnce {
		check("AtMostOnce", messaging.AtMostOnce)
	}
}

func (s *suite) delayedRetry() {
	c := s.open("orders", "", "worker")
	s.publish("one")
	m := s.receive(c, "one", 1)
	const delay = 200 * time.Millisecond
	start := time.Now()
	s.ok(m.Ack.Retry(s.ctx, delay))
	next := s.receive(c, "one", 2)
	if time.Since(start) < delay || !next.Delivery.PublishedAt.Equal(m.Delivery.PublishedAt) {
		s.Fatal("delayed retry arrived early or changed publication time")
	}
	s.complete(next)
}

func (s *suite) deadLetter() {
	c := s.open("orders", "", "worker")
	s.publish("one")
	m := s.receive(c, "one", 1)
	s.ok(m.Ack.DeadLetter(s.ctx, "failed"))
	if err := m.Ack.Ack(s.ctx); !errors.Is(err, messaging.ErrAlreadySettled) {
		s.Fatalf("acknowledged a dead letter: %v", err)
	}
	s.empty(c)
}

func (s *suite) extend() {
	c := s.open("orders", "", "worker")
	s.publish("one")
	m := s.receive(c, "one", 1)
	lease := m.Ack.(messaging.LeaseExtender)
	s.ok(lease.Extend(s.ctx, time.Second))
	s.ok(lease.Extend(s.ctx, time.Second))
	s.complete(m)
	if err := lease.Extend(s.ctx, time.Second); !errors.Is(err, messaging.ErrAlreadySettled) {
		s.Fatalf("extended a settled delivery: %v", err)
	}
}

type suite struct {
	*testing.T
	ctx    context.Context
	stream messaging.Stream
	caps   messaging.Capabilities
	mode   messaging.DeliveryMode
}

func (s *suite) open(topic, group, name string) messaging.Consumer {
	s.Helper()
	c, err := s.stream.Subscribe(s.ctx, messaging.ConsumerConfig{
		Topic: topic, Group: group, Consumer: name, DeliveryMode: s.mode,
	})
	s.ok(err)
	s.ok(s.caps.ValidateConsumer(c))
	s.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.Close(ctx); err != nil {
			s.Errorf("close consumer: %v", err)
		}
	})
	return c
}

func (s *suite) ok(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

func message(id string) messaging.Message {
	return messaging.Message{MessageID: id, Key: "key", Type: "event",
		Data: []byte{0xff, 0, 0x80}, Headers: map[string]string{"tenant": "one"}}
}

func (s *suite) publish(id string) {
	s.Helper()
	got, err := s.stream.Publish(s.ctx, "orders", message(id))
	s.ok(err)
	if got != id {
		s.Fatalf("Publish returned %q, want %q", got, id)
	}
}

func (s *suite) receive(c messaging.Consumer, id string, attempt int) messaging.ReceivedMessage {
	s.Helper()
	batch, err := c.Receive(s.ctx, 1)
	s.ok(err)
	if len(batch) != 1 {
		s.Fatalf("Receive(1) returned %d messages", len(batch))
	}
	m := batch[0]
	s.ok(s.caps.ValidateDelivery(s.mode, m))
	d := m.Delivery
	if d.Topic != "orders" || d.Attempt != attempt || !reflect.DeepEqual(d.Message, message(id)) {
		s.Fatalf("unexpected delivery for %q attempt %d: %+v", id, attempt, d)
	}
	return m
}

func (s *suite) complete(m messaging.ReceivedMessage) {
	s.Helper()
	if s.mode == messaging.AtLeastOnce {
		s.ok(m.Ack.Ack(s.ctx))
	}
}

func (s *suite) empty(c messaging.Consumer) {
	s.Helper()
	ctx, cancel := context.WithTimeout(s.ctx, 50*time.Millisecond)
	defer cancel()
	if batch, err := c.Receive(ctx, 1); len(batch) != 0 || !errors.Is(err, context.DeadlineExceeded) {
		s.Fatalf("expected empty queue until deadline, got %v, %v", batch, err)
	}
}

func (s *suite) delivery() {
	c := s.open("orders", "", "worker")
	other := s.open("other", "", "worker")
	s.publish("one")
	m := s.receive(c, "one", 1)
	if m.Delivery.Group != "" || m.Delivery.Consumer != "worker" {
		s.Fatalf("wrong subscription metadata: %+v", m.Delivery)
	}
	s.complete(m)
	s.empty(other)
	s.empty(c)
}

// Retain both views across settlement and a later read. A backend that
// recycles either the byte slice or the headers would couple the two.
func (s *suite) retainedDelivery() {
	c := s.open("orders", "", "worker")
	s.publish("one")
	first := s.receive(c, "one", 1)
	s.complete(first)
	first.Delivery.Data[0] = 1
	first.Delivery.Headers["tenant"] = "held"

	s.publish("two")
	second := s.receive(c, "two", 1)
	s.complete(second)
	if first.Delivery.Data[0] != 1 || first.Delivery.Headers["tenant"] != "held" {
		s.Fatal("a later receive overwrote a completed delivery")
	}
	first.Delivery.Data[0] = 2
	delete(first.Delivery.Headers, "tenant")
	if !reflect.DeepEqual(second.Delivery.Message, message("two")) {
		s.Fatal("modifying a completed delivery changed another delivery")
	}
}

func (s *suite) groups() {
	a := s.open("orders", "billing", "first")
	b := s.open("orders", "billing", "second")
	other := s.open("orders", "inventory", "third")
	s.publish("one")
	m := s.receive(a, "one", 1)
	if m.Delivery.Group != "billing" || m.Delivery.Consumer != "first" {
		s.Fatalf("wrong group metadata: %+v", m.Delivery)
	}
	m.Delivery.Data[0] = 0
	m.Delivery.Headers["tenant"] = "changed"
	s.complete(m)
	s.empty(b)
	inventory := s.receive(other, "one", 1)
	if inventory.Delivery.Group != "inventory" {
		s.Fatalf("wrong group: %q", inventory.Delivery.Group)
	}
	s.complete(inventory)
	s.publish("two")
	s.complete(s.receive(b, "two", 1))
	s.complete(s.receive(other, "two", 1))
	s.empty(a)
}

func (s *suite) retry() {
	var other messaging.Consumer
	group := ""
	if s.caps.ConsumerGroups {
		group = "billing"
		other = s.open("orders", "inventory", "second")
	}
	c := s.open("orders", group, "first")
	s.publish("one")
	m := s.receive(c, "one", 1)
	if other != nil {
		s.complete(s.receive(other, "one", 1))
	}
	m.Delivery.Data[0] = 0
	m.Delivery.Headers["tenant"] = "changed"
	if !s.caps.DelayedRetry && !errors.Is(m.Ack.Retry(s.ctx, time.Second), messaging.ErrUnsupportedCapability) {
		s.Fatal("unadvertised delayed retry did not return ErrUnsupportedCapability")
	}
	if !s.caps.DeadLetter && !errors.Is(m.Ack.DeadLetter(s.ctx, "test"), messaging.ErrUnsupportedCapability) {
		s.Fatal("unadvertised dead letter did not return ErrUnsupportedCapability")
	}
	s.ok(m.Ack.Retry(s.ctx, 0))
	next := s.receive(c, "one", 2)
	if !next.Delivery.PublishedAt.Equal(m.Delivery.PublishedAt) || next.Delivery.Group != group {
		s.Fatalf("retry changed timestamp or group: %+v", next.Delivery)
	}
	if err := m.Ack.Ack(s.ctx); !errors.Is(err, messaging.ErrAlreadySettled) {
		s.Fatalf("settled retry returned %v", err)
	}
	s.complete(next)
	if other != nil {
		s.empty(other)
	}
}

func (s *suite) concurrentSettlement() {
	c := s.open("orders", "", "worker")
	s.publish("one")
	m := s.receive(c, "one", 1)
	ack, retry := make(chan error, 1), make(chan error, 1)
	go func() { ack <- m.Ack.Ack(s.ctx) }()
	go func() { retry <- m.Ack.Retry(s.ctx, 0) }()
	a, r := <-ack, <-retry
	switch {
	case a == nil && errors.Is(r, messaging.ErrAlreadySettled):
	case r == nil && errors.Is(a, messaging.ErrAlreadySettled):
		s.complete(s.receive(c, "one", 2))
	default:
		s.Fatalf("expected exactly one settlement, ack=%v retry=%v", a, r)
	}
	s.empty(c)
}

func (s *suite) lifecycle() {
	c := s.open("orders", "", "worker")
	if _, err := c.Receive(s.ctx, 0); err == nil {
		s.Fatal("accepted zero receive limit")
	}
	ctx, cancel := context.WithCancel(s.ctx)
	cancel()
	if _, err := c.Receive(ctx, 1); !errors.Is(err, context.Canceled) {
		s.Fatalf("canceled Receive returned %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c.Receive(s.ctx, 1)
		done <- err
	}()
	s.ok(c.Close(s.ctx))
	select {
	case err := <-done:
		if err == nil || s.ctx.Err() != nil {
			s.Fatalf("Receive did not fail promptly on Close: %v", err)
		}
	case <-s.ctx.Done():
		s.Fatal("Close did not unblock Receive")
	}
	s.ok(c.Close(s.ctx))
}
