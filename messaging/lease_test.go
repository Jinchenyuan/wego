package messaging_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

type leasedConsumer struct {
	runtimeConsumer
	duration time.Duration
}

func (c *leasedConsumer) LeaseDuration() time.Duration { return c.duration }

type leasedAck struct {
	settlement
	renew func(context.Context, time.Duration) error
}

func (a leasedAck) Extend(ctx context.Context, d time.Duration) error { return a.renew(ctx, d) }

func leasedService(t *testing.T, duration time.Duration, ack messaging.Acknowledger, handler messaging.HandlerFunc, opts ...messaging.Option) *messaging.Service {
	t.Helper()
	c := &leasedConsumer{duration: duration}
	first := true
	c.read = func(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
		if first {
			first = false
			return []messaging.ReceivedMessage{delivery(1, ack)}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s := &runtimeStream{stream: stream{caps: messaging.Capabilities{AtLeastOnce: true, LeaseExtension: true}},
		open: func(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) { return c, nil }}
	svc := service(t, s, append([]messaging.Option{messaging.WithErrorHandler(func(messaging.RuntimeError) {})}, opts...)...)
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Handler: handler, Concurrency: 2})
	return svc
}

func TestLeaseFailureCancelsHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		ack := leasedAck{
			settlement: func(string, time.Duration, string) error { t.Error("settled after renewal failure"); return nil },
			renew: func(ctx context.Context, d time.Duration) error {
				if d != 3*time.Second {
					t.Error(d)
				}
				calls.Add(1)
				return messaging.ErrStaleDelivery
			},
		}
		var canceled error
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, d *messaging.Delivery) error {
			<-ctx.Done()
			canceled = ctx.Err()
			return nil
		})
		checkCtx := t.Context()
		wantErr(t, svc.Start(checkCtx), nil)
		err := svc.Wait(checkCtx)
		wantErr(t, err, messaging.ErrStaleDelivery)
		wantErr(t, canceled, context.Canceled)
		var failure *messaging.RuntimeError
		if calls.Load() != 1 || !errors.As(err, &failure) || failure.Operation != "extend" || failure.MessageID != "event" {
			t.Fatal(err)
		}
	})
}

func TestLeaseWhileDraining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var acked, renewed atomic.Int32
		ack := leasedAck{
			settlement: func(string, time.Duration, string) error { acked.Add(1); return nil },
			renew:      func(ctx context.Context, d time.Duration) error { renewed.Add(1); return nil },
		}
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, d *messaging.Delivery) error {
			<-release
			return ctx.Err()
		})
		parent, cancel := context.WithCancel(t.Context())
		wantErr(t, svc.Start(parent), nil)
		synctest.Wait()
		cancel()
		time.Sleep(4500 * time.Millisecond)
		synctest.Wait()
		if renewed.Load() != 4 {
			t.Fatal(renewed.Load())
		}
		close(release)
		wantErr(t, svc.Wait(t.Context()), nil)
		time.Sleep(5 * time.Second)
		if renewed.Load() != 4 || acked.Load() != 1 {
			t.Fatal("incorrect drain")
		}
	})
}

func TestLeaseForcedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var renewed atomic.Int32
		ack := leasedAck{
			settlement: func(string, time.Duration, string) error { t.Error("unexpected settlement"); return nil },
			renew:      func(ctx context.Context, d time.Duration) error { renewed.Add(1); return nil },
		}
		release := make(chan struct{})
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, d *messaging.Delivery) error {
			<-ctx.Done()
			<-release
			return nil
		})
		wantErr(t, svc.Start(t.Context()), nil)
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		wantErr(t, svc.Stop(ctx), context.DeadlineExceeded)
		time.Sleep(6 * time.Second)
		close(release)
		wantErr(t, svc.Wait(t.Context()), nil)
		if renewed.Load() != 1 {
			t.Fatal(renewed.Load())
		}
	})
}

func TestInvalidLeaseDuration(t *testing.T) {
	svc := leasedService(t, 0, nil, handle)
	wantErr(t, svc.Start(t.Context()), messaging.ErrInvalidConsumer)
}

func TestLeaseRenewalHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inFlight := make(chan struct{})
		returning := make(chan struct{})
		release := make(chan struct{})
		var extended atomic.Bool
		var acknowledged atomic.Bool
		ack := leasedAck{
			settlement: func(string, time.Duration, string) error {
				if !extended.Load() {
					t.Error("settled during active extension")
				}
				acknowledged.Store(true)
				return nil
			},
			renew: func(context.Context, time.Duration) error {
				close(inFlight)
				<-release
				extended.Store(true)
				return nil
			},
		}
		svc := leasedService(t, 3*time.Second, ack, func(context.Context, *messaging.Delivery) error {
			<-inFlight
			close(returning)
			return nil
		})
		wantErr(t, svc.Start(t.Context()), nil)
		// Mutex waits do not count as durably blocked in synctest.
		<-returning
		close(release)
		synctest.Wait()
		wantErr(t, svc.Stop(t.Context()), nil)
		if !acknowledged.Load() {
			t.Fatal("successful extension prevented settlement")
		}
	})
}

func TestObserverInterruptedLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var result messaging.Result
		var renewals, deliveries atomic.Int32
		observer := observeFunc(func(e messaging.Event) {
			switch e.Kind {
			case messaging.EventLeaseExtension:
				renewals.Add(1)
				if e.Err != messaging.ErrStaleDelivery || e.Topic != "orders" {
					t.Error(e)
				}
			case messaging.EventDeliveryStart:
				deliveries.Add(1)
			case messaging.EventDeliveryEnd:
				deliveries.Add(-1)
			case messaging.EventSettlement:
				t.Error("settled interrupted delivery")
			}
		})
		hook := func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
			return ctx, func(r messaging.Result) { result = r }, nil
		}
		ack := leasedAck{renew: func(context.Context, time.Duration) error { return messaging.ErrStaleDelivery }}
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, _ *messaging.Delivery) error {
			<-ctx.Done()
			return ctx.Err()
		}, messaging.WithObserver(observer), messaging.WithConsumeMiddleware(hook))
		wantErr(t, svc.Start(t.Context()), nil)
		wantErr(t, svc.Wait(t.Context()), messaging.ErrStaleDelivery)
		if renewals.Load() != 1 || deliveries.Load() != 0 || result.Settlement != "" || !errors.Is(result.Err, context.Canceled) {
			t.Fatal(renewals.Load(), deliveries.Load(), result)
		}
	})
}
