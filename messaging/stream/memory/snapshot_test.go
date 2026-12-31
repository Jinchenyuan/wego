package memory_test

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/Jinchenyuan/wego/messaging"
)

func TestPayloadIsolationAcrossAttempts(t *testing.T) {
	for _, size := range []int{1023, 1024, 1025, 4096, 65535, 65536, 65537, 131072, 131073, 262144, 262145} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			ctx := t.Context()
			s := newStream(t)
			svc, err := messaging.New(messaging.WithStream(s))
			check(t, err, nil)
			c := open(t, s, "g", messaging.AtLeastOnce)
			input := messaging.Message{MessageID: "id", Data: bytes.Repeat([]byte("a"), size), Headers: map[string]string{"k": "v"}}
			_, err = svc.Publish(ctx, "orders", input)
			check(t, err, nil)
			input.Data[0], input.Headers["k"] = 'x', "changed"

			var retained [][]byte
			for attempt := 1; attempt <= 3; attempt++ {
				m := receive(t, c, 1, "id")[0]
				d := m.Delivery
				if d.Attempt != attempt || d.Headers["k"] != "v" || !bytes.Equal(d.Data, bytes.Repeat([]byte("a"), size)) {
					t.Fatalf("attempt %d saw another owner's changes", attempt)
				}
				d.Data[0], d.Headers["k"] = byte(attempt), "consumer"
				retained = append(retained, d.Data)
				switch attempt {
				case 1:
					check(t, m.Ack.Retry(ctx, 0), nil)
				case 2:
					check(t, c.Close(ctx), nil)
					c = open(t, s, "g", messaging.AtLeastOnce)
					check(t, m.Ack.Ack(ctx), messaging.ErrStaleDelivery)
				case 3:
					check(t, m.Ack.Ack(ctx), nil)
				}
			}
			// Reuse the same size class. Even a settled delivery belongs to
			// its consumer and must never be recycled into another message.
			for range 12 {
				_, err = svc.Publish(ctx, "orders", input)
				check(t, err, nil)
				check(t, receive(t, c, 1, "id")[0].Ack.Ack(ctx), nil)
			}
			for i, data := range retained {
				if data[0] != byte(i+1) {
					t.Fatal("reused a consumer's writable payload")
				}
			}
		})
	}
}

func TestMixedRetryAndFanoutBatch(t *testing.T) {
	ctx := t.Context()
	s := newStream(t)
	a := open(t, s, "a", messaging.AtLeastOnce)
	publish := func(id string) {
		_, err := s.Publish(ctx, "orders", messaging.Message{MessageID: id, Data: make([]byte, 4096)})
		check(t, err, nil)
	}
	publish("solo")
	b := open(t, s, "b", messaging.AtMostOnce)
	publish("shared")
	for _, m := range receive(t, a, 2, "solo", "shared") {
		m.Delivery.Data[0] = 1
		check(t, m.Ack.Retry(ctx, 0), nil)
	}
	receive(t, b, 1, "shared")[0].Delivery.Data[0] = 2
	for _, m := range receive(t, a, 2, "solo", "shared") {
		if m.Delivery.Data[0] != 0 {
			t.Fatal("retry leaked a previous change")
		}
		check(t, m.Ack.Ack(ctx), nil)
	}
}

func TestRequeuedPayloadInLargeBatch(t *testing.T) {
	ctx := t.Context()
	s := newStream(t)
	c := open(t, s, "g", messaging.AtLeastOnce)
	publish := func(id string) {
		_, err := s.Publish(ctx, "orders", messaging.Message{MessageID: id, Data: make([]byte, 32769)})
		check(t, err, nil)
	}
	publish("retry")
	first := receive(t, c, 1, "retry")[0]
	check(t, first.Ack.Retry(ctx, 0), nil)
	ids := []string{"retry"}
	for i := range 12 {
		id := strconv.Itoa(i)
		publish(id)
		ids = append(ids, id)
	}
	batch := receive(t, c, len(ids), ids...)
	for _, m := range batch {
		m.Delivery.Data[0] = 'x'
	}
	check(t, c.Close(ctx), nil)
	c = open(t, s, "g", messaging.AtLeastOnce)
	for _, id := range ids {
		m := receive(t, c, 1, id)[0]
		if m.Delivery.Data[0] != 0 || cap(m.Delivery.Data) != len(m.Delivery.Data) {
			t.Fatal("requeued payload exposed consumer changes or unused cache capacity")
		}
		check(t, m.Ack.Ack(ctx), nil)
	}
}
