package memory_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
)

type retainingPublisher struct {
	*memory.Stream
	stored messaging.Message
}

func (s *retainingPublisher) Publish(_ context.Context, _ string, msg messaging.Message) (string, error) {
	s.stored = msg
	return msg.MessageID, nil
}

func TestPublishDoesNotBypassDecorator(t *testing.T) {
	s := &retainingPublisher{Stream: newStream(t)}
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	msg := messaging.Message{MessageID: "one", Data: []byte("original"), Headers: map[string]string{"a": "b"}}
	_, err = svc.Publish(t.Context(), "orders", msg)
	check(t, err, nil)
	msg.Data[0] = 'X'
	msg.Headers["a"] = "changed"
	if string(s.stored.Data) != "original" || s.stored.Headers["a"] != "b" {
		t.Fatal("decorator was bypassed or retained borrowed input")
	}
}

func TestConcurrentServicePublishCapacity(t *testing.T) {
	ctx := t.Context()
	s := newStream(t, memory.WithCapacity(1))
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	a := open(t, s, "a", messaging.AtLeastOnce)
	b := open(t, s, "b", messaging.AtLeastOnce)
	var wg sync.WaitGroup
	winners := make(chan string, 32)
	start := make(chan struct{})
	for i := range cap(winners) {
		wg.Go(func() {
			msg := messaging.Message{MessageID: fmt.Sprint(i), Data: make([]byte, 65536)}
			<-start
			id, err := svc.Publish(ctx, "orders", msg)
			if err == nil {
				winners <- id
			} else if !errors.Is(err, messaging.ErrStreamFull) {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("got %d successful writes", len(winners))
	}
	id := <-winners
	for _, c := range []messaging.Consumer{a, b} {
		check(t, receive(t, c, 1, id)[0].Ack.Ack(ctx), nil)
	}
}

func TestWorkerOwnsEachAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream := newStream(t)
	svc, err := messaging.New(messaging.WithStream(stream))
	check(t, err, nil)
	const count = 24
	sizes := [...]int{128, 4096, 32767, 32768, 65536, 65537}
	got := make(chan messaging.Delivery, 4*count)
	for _, group := range []string{"a", "b"} {
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: group, Concurrency: 8, Retry: messaging.RetryPolicy{MaxDeliver: 2},
			Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
				if d.Data[0] != 1 || d.Headers["h"] != "original" {
					t.Errorf("corrupt delivery %s/%s/%d", d.Group, d.MessageID, d.Attempt)
				}
				d.Data[0] = byte(d.Attempt + 2)
				d.Headers["h"] = d.Group
				got <- *d
				if d.Attempt == 1 {
					return errors.New("retry")
				}
				return nil
			}),
		})
	}
	check(t, svc.Start(ctx), nil)
	for i := range count {
		m := messaging.Message{MessageID: fmt.Sprint(i), Data: make([]byte, sizes[i%len(sizes)]), Headers: map[string]string{"h": "original"}}
		m.Data[0] = 1
		_, err = svc.Publish(ctx, "orders", m)
		check(t, err, nil)
		m.Data[0] = 2
		m.Headers["h"] = "caller"
	}
	var held []messaging.Delivery
	for range cap(got) {
		select {
		case d := <-got:
			held = append(held, d)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check(t, svc.Stop(ctx), nil)
	for _, d := range held {
		if d.Data[0] != byte(d.Attempt+2) || d.Headers["h"] != d.Group {
			t.Fatal("reused writable data after delivery")
		}
	}
}

// Use an explicit ID so ID generation is excluded from the allocation count.
func BenchmarkSkippedPublish(b *testing.B) {
	for _, scenario := range []string{"empty", "full", "closed", "rejected"} {
		b.Run(scenario, func(b *testing.B) {
			ctx := b.Context()
			s, err := memory.New(memory.WithCapacity(1))
			if err != nil {
				b.Fatal(err)
			}
			defer s.Close(ctx)
			opts := []messaging.Option{messaging.WithStream(s)}
			var want error
			switch scenario {
			case "full":
				_, err = s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders"})
				if err != nil {
					b.Fatal(err)
				}
				_, err = s.Publish(ctx, "orders", messaging.Message{MessageID: "1", Type: "event"})
				if err != nil {
					b.Fatal(err)
				}
				want = messaging.ErrStreamFull
			case "closed":
				s.Close(ctx)
				want = messaging.ErrStreamClosed
			case "rejected":
				want = errors.New("rejected")
				opts = append(opts, messaging.WithPublishMiddleware(func(ctx context.Context, _ messaging.OperationInfo) (context.Context, messaging.Finish, error) {
					return ctx, nil, want
				}))
			}
			svc, err := messaging.New(opts...)
			if err != nil {
				b.Fatal(err)
			}
			msg := messaging.Message{MessageID: "two", Data: make([]byte, 65536)}
			b.ReportAllocs()
			for b.Loop() {
				if _, err = svc.Publish(ctx, "orders", msg); err != want {
					b.Fatal(err)
				}
			}
		})
	}
}

// A copy slot must be returned before the handler starts, otherwise a group
// of handlers waiting on the same barrier can never use all its workers.
func TestLargeDeliveryDoesNotLimitHandlerConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := newStream(t)
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	const workers = 32
	arrived := make(chan struct{}, workers)
	release := make(chan struct{})
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Concurrency: workers,
		Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
			arrived <- struct{}{}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})})
	check(t, svc.Start(ctx), nil)
	msg := messaging.Message{Data: make([]byte, 65536)}
	for range workers {
		_, err = svc.Publish(ctx, "orders", msg)
		check(t, err, nil)
	}
	for range workers {
		select {
		case <-arrived:
		case <-ctx.Done():
			close(release)
			t.Fatal("copy slots blocked handler dispatch")
		}
	}
	close(release)
	check(t, svc.Stop(ctx), nil)
}

func TestFanoutAfterPrivateQueuesCloseOutOfOrder(t *testing.T) {
	ctx := t.Context()
	s := newStream(t)
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	a, b, c := open(t, s, "", messaging.AtLeastOnce), open(t, s, "", messaging.AtLeastOnce), open(t, s, "", messaging.AtLeastOnce)
	named := open(t, s, "named", messaging.AtLeastOnce)
	check(t, a.Close(ctx), nil)
	check(t, b.Close(ctx), nil)
	for i := range 2 {
		id := fmt.Sprint(i)
		_, err = svc.Publish(ctx, "orders", messaging.Message{MessageID: id, Data: make([]byte, 65536)})
		check(t, err, nil)
		if i == 0 {
			check(t, receive(t, c, 1, id)[0].Ack.Ack(ctx), nil)
			check(t, c.Close(ctx), nil)
		}
		stats, err := s.GroupStats(ctx, "orders", "named")
		check(t, err, nil)
		if stats.Lag != 1 || stats.Pending != 0 {
			t.Fatal(stats)
		}
		check(t, receive(t, named, 1, id)[0].Ack.Ack(ctx), nil)
	}
}

// Both groups lose their consumers while one is retrying and the other
// has handlers blocked on cancellation. Each group must recover its own copy.
func TestForcedStopMixedFanout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s := newStream(t, memory.WithCapacity(2))
		other := open(t, s, "other", messaging.AtLeastOnce)
		svc, err := messaging.New(messaging.WithStream(s))
		check(t, err, nil)
		started := make(chan struct{}, 2)
		svc.MustSubscribe(messaging.Subscription{
			Topic: "orders", Group: "workers", Concurrency: 2,
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				d.Data[0], d.Headers["id"] = 0, "worker"
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			}),
		})
		check(t, svc.Start(ctx), nil)
		want := map[string][]byte{"small": bytes.Repeat([]byte{1}, 128), "large": bytes.Repeat([]byte{2}, 65536)}
		for _, id := range []string{"small", "large"} {
			_, err := svc.Publish(ctx, "orders", messaging.Message{
				MessageID: id, Data: want[id], Headers: map[string]string{"id": id},
			})
			check(t, err, nil)
		}
		<-started
		<-started
		held := receive(t, other, 2, "small", "large")
		held[0].Delivery.Data[0], held[0].Delivery.Headers["id"] = 0, "other"
		closed := make(chan error, 1)
		go func() {
			retryErr := held[0].Ack.Retry(ctx, 0)
			closed <- errors.Join(retryErr, other.Close(ctx))
		}()
		stop, cancel := context.WithCancel(ctx)
		cancel()
		check(t, svc.Stop(stop), context.Canceled)
		check(t, svc.Wait(ctx), nil)
		check(t, <-closed, nil)
		check(t, held[1].Ack.Ack(ctx), messaging.ErrStaleDelivery)

		for _, group := range []string{"workers", "other"} {
			c := open(t, s, group, messaging.AtLeastOnce)
			for _, m := range receive(t, c, 2, "small", "large") {
				d := m.Delivery
				if d.Attempt != 2 || d.Headers["id"] != d.MessageID || !bytes.Equal(d.Data, want[d.MessageID]) {
					t.Fatalf("corrupt recovery in %s: id=%s attempt=%d", group, d.MessageID, d.Attempt)
				}
				check(t, m.Ack.Ack(ctx), nil)
			}
			stats, err := s.GroupStats(ctx, "orders", group)
			check(t, err, nil)
			if stats.Pending != 0 || stats.Lag != 0 {
				t.Fatalf("%s not drained: %+v", group, stats)
			}
			check(t, c.Close(ctx), nil)
		}
	})
}
