package messaging_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
)

func wantErr(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func backend(t *testing.T, opts ...memory.Option) *memory.Stream {
	t.Helper()
	s, err := memory.New(opts...)
	wantErr(t, err, nil)
	t.Cleanup(func() { s.Close(context.Background()) })
	return s
}

func publish(t *testing.T, svc *messaging.Service, id string) {
	t.Helper()
	_, err := svc.Publish(t.Context(), "Orders", messaging.Message{MessageID: id, Type: "created"})
	wantErr(t, err, nil)
}

func TestRuntimeRetryAndExhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := backend(t, memory.WithCapacity(1))
		failed := errors.New("temporary failure")
		var reports []messaging.RuntimeError
		svc := service(t, stream, messaging.WithRetryPolicy(messaging.RetryPolicy{MaxDeliver: 3}),
			messaging.WithErrorHandler(func(e messaging.RuntimeError) {
				reports = append(reports, e)
				if len(reports) == 1 {
					panic("broken callback")
				}
			}))
		var attempts []int
		svc.MustSubscribe(messaging.Subscription{
			Topic: " ORDERS ", Group: " Inventory ", Consumer: "worker",
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				attempts = append(attempts, d.Attempt)
				if d.MessageID == "next" {
					return nil
				}
				n := d.Attempt
				d.Attempt, d.MessageID, d.Topic = 100, "changed", "other"
				if n == 1 {
					panic("broken handler")
				}
				return failed
			}),
		})
		ctx := t.Context()
		wantErr(t, svc.Start(ctx), nil)
		publish(t, svc, "original")
		synctest.Wait()
		// The exhausted delivery must have freed its capacity slot.
		publish(t, svc, "next")
		synctest.Wait()
		wantErr(t, svc.Stop(ctx), nil)
		if !slices.Equal(attempts, []int{1, 2, 3, 1}) || len(reports) != 3 {
			t.Fatalf("attempts=%v, reports=%v", attempts, reports)
		}
		for i, report := range reports {
			if report.Operation != "handle" || report.MessageID != "original" || report.Topic != "orders" ||
				report.Group != "inventory" || report.Consumer != "worker" || report.Attempt != i+1 {
				t.Fatal(report)
			}
			if i == 0 {
				wantErr(t, report, messaging.ErrHandlerPanic)
			} else {
				wantErr(t, report, failed)
			}
		}
	})
}

func TestRuntimeConcurrencyAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := backend(t)
		svc := service(t, stream)
		const n = 12
		entered := make(chan string, n)
		fast := make(chan string, n)
		release := make(chan struct{})
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "slow", Concurrency: 3,
			Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
				entered <- d.MessageID
				<-release
				return nil
			})})
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "fast",
			Handler: messaging.HandlerFunc(func(_ context.Context, d *messaging.Delivery) error {
				fast <- d.MessageID
				return nil
			})})
		wantErr(t, svc.Start(t.Context()), nil)
		for i := range n {
			publish(t, svc, strconv.Itoa(i))
		}
		synctest.Wait()
		if len(entered) != 3 || len(fast) != n {
			t.Fatalf("slow=%d fast=%d", len(entered), len(fast))
		}
		release <- struct{}{}
		synctest.Wait()
		if len(entered) != 4 {
			t.Fatal("one free slot should admit exactly one extra message")
		}
		close(release)
		synctest.Wait()
		wantErr(t, svc.Stop(t.Context()), nil)
		if len(entered) != n {
			t.Fatal("slow group did not drain")
		}
	})
}

func TestRuntimeHandlerTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var reports []messaging.RuntimeError
		svc := service(t, backend(t), messaging.WithHandlerTimeout(time.Second),
			messaging.WithErrorHandler(func(e messaging.RuntimeError) { reports = append(reports, e) }))
		var attempts int
		release := make(chan struct{})
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Retry: messaging.RetryPolicy{MaxDeliver: 2},
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				attempts++
				if d.Attempt == 1 {
					<-ctx.Done()
					<-release // stay in the handler after its deadline
				}
				return nil
			})})
		wantErr(t, svc.Start(t.Context()), nil)
		publish(t, svc, "first")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if attempts != 1 || len(reports) != 0 {
			t.Fatal("timed-out handler was still running during retry")
		}
		close(release)
		synctest.Wait()
		wantErr(t, svc.Stop(t.Context()), nil)
		if attempts != 2 || len(reports) != 1 {
			t.Fatalf("attempts=%d, reports=%v", attempts, reports)
		}
		wantErr(t, reports[0], context.DeadlineExceeded)
	})
}

func TestRuntimeAtMostOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := service(t, backend(t), messaging.WithDeliveryMode(messaging.AtMostOnce))
		var attempts []int
		svc.MustSubscribe(messaging.Subscription{Topic: "orders",
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				attempts = append(attempts, d.Attempt)
				return errors.New("no retry")
			})})
		wantErr(t, svc.Start(t.Context()), nil)
		publish(t, svc, "one")
		publish(t, svc, "two")
		synctest.Wait()
		wantErr(t, svc.Stop(t.Context()), nil)
		if !slices.Equal(attempts, []int{1, 1}) {
			t.Fatal(attempts)
		}
	})
}

func TestRuntimeLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		stream := backend(t, memory.WithCapacity(1))
		_, err := messaging.New(messaging.WithStream(stream), messaging.WithHandlerTimeout(-1))
		wantErr(t, err, messaging.ErrInvalidOption)
		svc := service(t, stream)
		wantErr(t, svc.Wait(ctx), messaging.ErrRuntimeNotStarted)
		wantErr(t, svc.Stop(ctx), nil)
		var handlerErr error
		release := make(chan struct{})
		sub := messaging.Subscription{Topic: "orders", Group: "g",
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				<-release
				handlerErr = ctx.Err()
				return handlerErr
			})}
		svc.MustSubscribe(sub)
		parent, cancel := context.WithCancel(ctx)
		cancel()
		wantErr(t, svc.Start(parent), context.Canceled)
		wantErr(t, svc.Start(ctx), nil)
		wantErr(t, svc.Start(ctx), messaging.ErrRuntimeStarted)
		wantErr(t, svc.Subscribe(sub), messaging.ErrRuntimeStarted)
		wantErr(t, svc.Wait(parent), context.Canceled)
		publish(t, svc, "one")
		synctest.Wait()
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				if err := svc.Stop(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		close(release)
		wg.Wait()
		wantErr(t, handlerErr, nil)
		wantErr(t, svc.Wait(ctx), nil)
		wantErr(t, svc.Stop(ctx), nil)
		wantErr(t, svc.Start(ctx), messaging.ErrRuntimeStarted)
		publish(t, svc, "after-stop") // service does not own the stream
	})
}

func TestRuntimeForcedStopRequeues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := backend(t)
		svc := service(t, stream)
		release := make(chan struct{})
		entered := make(chan struct{})
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g",
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				close(entered)
				<-ctx.Done()
				<-release
				return nil
			})})
		ctx := t.Context()
		wantErr(t, svc.Start(ctx), nil)
		publish(t, svc, "one")
		<-entered
		stop, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		wantErr(t, svc.Stop(stop), context.DeadlineExceeded)
		wantErr(t, svc.Wait(stop), context.DeadlineExceeded)
		close(release)
		wantErr(t, svc.Wait(ctx), nil)
		c, err := stream.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "g"})
		wantErr(t, err, nil)
		defer c.Close(ctx)
		batch, err := c.Receive(ctx, 1)
		wantErr(t, err, nil)
		if batch[0].Delivery.Attempt != 2 || batch[0].Delivery.MessageID != "one" {
			t.Fatal(batch)
		}
		wantErr(t, batch[0].Ack.Ack(ctx), nil)
	})
}
