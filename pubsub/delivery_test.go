package pubsub_test

import (
	"context"
	"errors"
	"testing"
	"time"

	ps "github.com/Jinchenyuan/wego/pubsub"
)

type consumer struct{}

func (*consumer) Receive(context.Context, int) ([]ps.ReceivedMessage, error) { return nil, nil }
func (*consumer) Close(context.Context) error                                { return nil }

type batchConsumer struct{ consumer }

func (*batchConsumer) AckBatch(context.Context, []ps.Acknowledger) error { return nil }

type ack struct{}

func (*ack) Ack(context.Context) error                  { return nil }
func (*ack) Retry(context.Context, time.Duration) error { return nil }
func (*ack) DeadLetter(context.Context, string) error   { return nil }

type lease struct{ ack }

func (*lease) Extend(context.Context, time.Duration) error { return nil }

func TestConsumerCapabilities(t *testing.T) {
	caps := ps.Capabilities{BatchAck: true}
	var missing *consumer
	if err := caps.ValidateConsumer(missing); !errors.Is(err, ps.ErrInvalidConsumer) {
		t.Fatal(err)
	}
	if err := caps.ValidateConsumer(&consumer{}); !errors.Is(err, ps.ErrUnsupportedCapability) {
		t.Fatal(err)
	}
	if err := caps.ValidateConsumer(&batchConsumer{}); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryContract(t *testing.T) {
	caps := ps.Capabilities{AtLeastOnce: true, AtMostOnce: true}
	d := ps.Delivery{
		Message: ps.Message{MessageID: "msg-1", Data: []byte{0xff}, Headers: map[string]string{"key": "original"}},
		EntryID: "entry-1", Topic: "orders", Group: "billing", Attempt: 1, PublishedAt: time.Now(),
	}
	check := func(mode ps.DeliveryMode, delivery ps.Delivery, handle ps.Acknowledger, want error) {
		t.Helper()
		err := caps.ValidateDelivery(mode, ps.ReceivedMessage{Delivery: delivery, Ack: handle})
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	check(ps.AtMostOnce, d, nil, nil)
	check(ps.AtLeastOnce, d, nil, ps.ErrInvalidDelivery)
	check(ps.AtLeastOnce, d, (*ack)(nil), ps.ErrInvalidDelivery)
	check(ps.AtLeastOnce, d, &ack{}, nil)
	check(42, d, &ack{}, ps.ErrInvalidDeliveryMode)
	for _, mutate := range []func(*ps.Delivery){
		func(d *ps.Delivery) { d.MessageID = "" },
		func(d *ps.Delivery) { d.Attempt = 0 },
		func(d *ps.Delivery) { d.Data = nil },
		func(d *ps.Delivery) { d.PublishedAt = time.Time{} },
		func(d *ps.Delivery) { d.Topic = " " },
	} {
		invalid := d.Clone()
		mutate(&invalid)
		check(ps.AtLeastOnce, invalid, &ack{}, ps.ErrInvalidDelivery)
	}
	caps.LeaseExtension = true
	check(ps.AtLeastOnce, d, &ack{}, ps.ErrUnsupportedCapability)
	check(ps.AtLeastOnce, d, &lease{}, nil)

	retry := d.Clone()
	retry.EntryID = "entry-2"
	retry.Attempt++
	if err := ps.HandlerFunc(func(_ context.Context, got *ps.Delivery) error {
		got.Data[0] = 0
		got.Headers["key"] = "modified"
		return nil
	}).Handle(t.Context(), &retry); err != nil {
		t.Fatal(err)
	}
	if retry.MessageID != d.MessageID || retry.PublishedAt != d.PublishedAt || retry.Group != d.Group ||
		d.Data[0] != 0xff || d.Headers["key"] != "original" || d.Attempt != 1 || d.EntryID != "entry-1" {
		t.Fatal("delivery clone lost metadata or shared mutable state")
	}
}
