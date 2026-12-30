package messaging_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

type consumer struct{}

func (*consumer) Receive(context.Context, int) ([]messaging.ReceivedMessage, error) { return nil, nil }
func (*consumer) Close(context.Context) error                                       { return nil }

type batchConsumer struct{ consumer }

func (*batchConsumer) AckBatch(context.Context, []messaging.Acknowledger) error { return nil }

type ack struct{}

func (*ack) Ack(context.Context) error                  { return nil }
func (*ack) Retry(context.Context, time.Duration) error { return nil }
func (*ack) DeadLetter(context.Context, string) error   { return nil }

type lease struct{ ack }

func (*lease) Extend(context.Context, time.Duration) error { return nil }

func TestConsumerCapabilities(t *testing.T) {
	caps := messaging.Capabilities{BatchAck: true}
	var missing *consumer
	if err := caps.ValidateConsumer(missing); !errors.Is(err, messaging.ErrInvalidConsumer) {
		t.Fatal(err)
	}
	if err := caps.ValidateConsumer(&consumer{}); !errors.Is(err, messaging.ErrUnsupportedCapability) {
		t.Fatal(err)
	}
	if err := caps.ValidateConsumer(&batchConsumer{}); err != nil {
		t.Fatal(err)
	}
}

func TestDeliveryContract(t *testing.T) {
	caps := messaging.Capabilities{AtLeastOnce: true, AtMostOnce: true}
	d := messaging.Delivery{
		Message: messaging.Message{MessageID: "msg-1", Data: []byte{0xff}, Headers: map[string]string{"key": "original"}},
		EntryID: "entry-1", Topic: "orders", Group: "billing", Attempt: 1, PublishedAt: time.Now(),
	}
	check := func(mode messaging.DeliveryMode, delivery messaging.Delivery, handle messaging.Acknowledger, want error) {
		t.Helper()
		err := caps.ValidateDelivery(mode, messaging.ReceivedMessage{Delivery: delivery, Ack: handle})
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
	}
	check(messaging.AtMostOnce, d, nil, nil)
	check(messaging.AtLeastOnce, d, nil, messaging.ErrInvalidDelivery)
	check(messaging.AtLeastOnce, d, (*ack)(nil), messaging.ErrInvalidDelivery)
	check(messaging.AtLeastOnce, d, &ack{}, nil)
	check(42, d, &ack{}, messaging.ErrInvalidDeliveryMode)
	for _, mutate := range []func(*messaging.Delivery){
		func(d *messaging.Delivery) { d.MessageID = "" },
		func(d *messaging.Delivery) { d.Attempt = 0 },
		func(d *messaging.Delivery) { d.Data = nil },
		func(d *messaging.Delivery) { d.PublishedAt = time.Time{} },
		func(d *messaging.Delivery) { d.Topic = " " },
	} {
		invalid := d.Clone()
		mutate(&invalid)
		check(messaging.AtLeastOnce, invalid, &ack{}, messaging.ErrInvalidDelivery)
	}
	caps.LeaseExtension = true
	check(messaging.AtLeastOnce, d, &ack{}, messaging.ErrUnsupportedCapability)
	check(messaging.AtLeastOnce, d, &lease{}, nil)

	retry := d.Clone()
	retry.EntryID = "entry-2"
	retry.Attempt++
	if err := messaging.HandlerFunc(func(_ context.Context, got *messaging.Delivery) error {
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
