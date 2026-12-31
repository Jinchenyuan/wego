package messaging_test

import (
	"context"
	"reflect"
	"strconv"
	"testing"
	"testing/synctest"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

// Check the runtime side of the private protocol independently of Memory.
type scratchConsumer struct {
	runtimeConsumer
	t     *testing.T
	limit int
	first *messaging.ReceivedMessage
	calls int
}

func (c *scratchConsumer) ReceiveInto(ctx context.Context, _ int, dst []messaging.ReceivedMessage, deferred bool, _ ownership.Token) ([]messaging.ReceivedMessage, error) {
	if deferred || len(dst) != 0 || cap(dst) != min(c.limit, 128) {
		c.t.Errorf("unexpected scratch state %d/%d, deferred=%v", len(dst), cap(dst), deferred)
		return nil, messaging.ErrInvalidDelivery
	}
	slots := dst[:cap(dst)]
	if c.first == nil {
		c.first = &slots[0]
	} else if c.first != &slots[0] {
		c.t.Error("scratch storage was replaced")
	}
	for i := range slots {
		if !reflect.DeepEqual(slots[i], messaging.ReceivedMessage{}) {
			c.t.Errorf("scratch slot %d retained a delivery", i)
		}
	}
	c.calls++
	if c.calls > 3 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	m := delivery(1, nil)
	m.Delivery.Data = []byte{byte(c.calls)}
	m.Delivery.Headers = map[string]string{"id": strconv.Itoa(c.calls)}
	return append(dst, m), nil
}

func (*scratchConsumer) FinishRead(messaging.ReceivedMessage, bool, ownership.Token) messaging.ReceivedMessage {
	panic("AtMostOnce must not defer copying")
}

func TestRuntimeScratchLifetime(t *testing.T) {
	for _, limit := range []int{1, 8, 257} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &scratchConsumer{t: t, limit: limit}
				s := &runtimeStream{stream: stream{caps: messaging.Capabilities{AtMostOnce: true}},
					open: func(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) { return c, nil }}
				svc := service(t, s, messaging.WithDeliveryMode(messaging.AtMostOnce))
				got := make(chan *messaging.Delivery, 3)
				svc.MustSubscribe(messaging.Subscription{Topic: "orders", Concurrency: limit,
					Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error { got <- d; return nil })})
				wantErr(t, svc.Start(t.Context()), nil)
				synctest.Wait()
				wantErr(t, svc.Stop(t.Context()), nil)
				if len(got) != 3 || c.calls != 4 {
					t.Fatal(len(got), c.calls)
				}
				close(got)
				var seen [4]bool
				for d := range got {
					n := int(d.Data[0])
					if n < 1 || n > 3 || seen[n] || d.Headers["id"] != strconv.Itoa(n) {
						t.Fatalf("retained handler view changed: %+v", d)
					}
					seen[n] = true
				}
			})
		})
	}
}
