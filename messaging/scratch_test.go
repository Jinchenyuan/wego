package messaging_test

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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
	sent  int
}

func (c *scratchConsumer) ReceiveInto(ctx context.Context, limit int, dst []messaging.ReceivedMessage, deferred bool, _ ownership.Token) ([]messaging.ReceivedMessage, error) {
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
	// Overflow the scratch space once, then check that the next reads
	// still get the original, cleared storage.
	n := 1
	if c.calls == 1 && limit > cap(dst) {
		n = limit
		dst = make([]messaging.ReceivedMessage, 0, n)
	}
	for range n {
		c.sent++
		m := delivery(1, nil)
		m.Delivery.MessageID = strconv.Itoa(c.sent)
		m.Delivery.Data = []byte{byte(c.sent)}
		m.Delivery.Headers = map[string]string{"id": m.Delivery.MessageID}
		dst = append(dst, m)
	}
	return dst, nil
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
				count := 3
				if limit > 128 {
					count = limit + 2
				}
				got := make(chan *messaging.Delivery, count)
				svc.MustSubscribe(messaging.Subscription{Topic: "orders", Concurrency: limit,
					Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error { got <- d; return nil })})
				wantErr(t, svc.Start(t.Context()), nil)
				synctest.Wait()
				wantErr(t, svc.Stop(t.Context()), nil)
				if len(got) != count || c.calls != 4 {
					t.Fatal(len(got), c.calls)
				}
				close(got)
				seen := make([]bool, count+1)
				for d := range got {
					n, err := strconv.Atoi(d.MessageID)
					if err != nil || n < 1 || n > count || seen[n] || d.Data[0] != byte(n) || d.Headers["id"] != d.MessageID {
						t.Fatalf("retained handler view changed: %+v", d)
					}
					seen[n] = true
				}
			})
		})
	}
}

// The first read claims a batch. Tests can hold its return until after Stop
// has canceled reads, or until forced shutdown has canceled work as well.
type deferredConsumer struct {
	runtimeConsumer
	batch    []messaging.ReceivedMessage
	readErr  error
	release  chan struct{}
	record   func(string, string)
	deferred bool
}

func (c *deferredConsumer) ReceiveInto(ctx context.Context, _ int, dst []messaging.ReceivedMessage, deferred bool, _ ownership.Token) ([]messaging.ReceivedMessage, error) {
	if c.batch == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c.deferred = deferred
	batch := c.batch
	c.batch = nil
	if c.release != nil {
		<-ctx.Done()
		<-c.release
	}
	return append(dst, batch...), c.readErr
}

func (c *deferredConsumer) FinishRead(m messaging.ReceivedMessage, deliver bool, _ ownership.Token) messaging.ReceivedMessage {
	if deliver {
		c.record(m.Delivery.MessageID, "copy")
		m.Delivery = m.Delivery.Clone()
	} else {
		c.record(m.Delivery.MessageID, "discard")
	}
	return m
}

func TestRuntimeDeferredRead(t *testing.T) {
	const large = ownership.WorkerCopySize
	readErr := errors.New("partial read")
	for _, tc := range []struct {
		name    string
		workers int
		sizes   []int
		readErr error
		invalid bool
		stop    string
		want    []string
	}{
		{name: "inline", workers: 1, sizes: []int{large}, want: []string{"handle ack"}},
		{name: "mixed", workers: 4, sizes: []int{large - 1, large, large + 1},
			want: []string{"handle ack", "copy handle ack", "copy handle ack"}},
		{name: "oversize", workers: 2, sizes: []int{large, large - 1, large},
			want: []string{"discard", "", "discard"}},
		{name: "partial", workers: 2, sizes: []int{large, large}, readErr: readErr,
			want: []string{"discard", "discard"}},
		{name: "validation", workers: 3, sizes: []int{large, large, large}, invalid: true,
			want: []string{"discard", "discard", "copy handle ack"}},
		{name: "drain", workers: 2, sizes: []int{large, large}, stop: "drain",
			want: []string{"copy handle ack", "copy handle ack"}},
		{name: "force", workers: 2, sizes: []int{large, large}, stop: "force",
			want: []string{"discard", "discard"}},
		// Two workers are copying. The reader is waiting for a free copy slot.
		{name: "forceDuringCopy", workers: 4, sizes: []int{large, large, large, large}, stop: "copy",
			want: []string{"copy", "copy", "discard", "discard"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				release := make(chan struct{})
				var mu sync.Mutex
				trace := make(map[string]string)
				record := func(id, event string) {
					if tc.stop == "copy" && event == "copy" {
						<-release
					}
					mu.Lock()
					defer mu.Unlock()
					if trace[id] != "" {
						trace[id] += " "
					}
					trace[id] += event
				}
				c := &deferredConsumer{record: record, readErr: tc.readErr}
				var closed int
				c.close = func() error { closed++; return nil }
				if tc.stop == "force" || tc.stop == "drain" {
					c.release = release
				}
				for i, size := range tc.sizes {
					id := strconv.Itoa(i)
					m := delivery(1, settlement(func(op string, _ time.Duration, _ string) error {
						record(id, op)
						return nil
					}))
					m.Delivery.MessageID = id
					m.Delivery.Data = make([]byte, size)
					c.batch = append(c.batch, m)
				}
				if tc.invalid {
					c.batch[0].Ack = nil
					c.batch[1].Delivery.Topic = "other"
				}
				svc := runtimeService(t, c, messaging.Subscription{Concurrency: tc.workers,
					Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
						record(d.MessageID, "handle")
						return nil
					})}, messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
				wantErr(t, svc.Start(ctx), nil)
				synctest.Wait()
				switch {
				case tc.invalid || tc.readErr != nil || len(tc.sizes) > tc.workers:
					err := svc.Wait(ctx)
					wantErr(t, err, messaging.ErrInvalidDelivery)
					if tc.readErr != nil {
						wantErr(t, err, tc.readErr)
					}
				case tc.stop == "force" || tc.stop == "copy":
					expired, cancel := context.WithCancel(ctx)
					cancel()
					wantErr(t, svc.Stop(expired), context.Canceled)
					close(release)
					wantErr(t, svc.Wait(ctx), nil)
				default:
					if c.release != nil {
						close(release)
					}
					wantErr(t, svc.Stop(ctx), nil)
				}
				if closed != 1 {
					t.Errorf("consumer closed %d times", closed)
				}
				if c.deferred != (tc.workers > 1) {
					t.Errorf("deferred = %v for %d workers", c.deferred, tc.workers)
				}
				for i, want := range tc.want {
					if got := trace[strconv.Itoa(i)]; got != want {
						t.Errorf("message %d: got %q, want %q", i, got, want)
					}
				}
			})
		})
	}
}
