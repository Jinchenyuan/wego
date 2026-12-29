package pubsub_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	ps "github.com/Jinchenyuan/wego/pubsub"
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

func leasedService(t *testing.T, duration time.Duration, ack ps.Acknowledger, handler ps.HandlerFunc, opts ...ps.Option) *ps.Service {
	t.Helper()
	c := &leasedConsumer{duration: duration}
	first := true
	c.read = func(ctx context.Context, limit int) ([]ps.ReceivedMessage, error) {
		if first {
			first = false
			return []ps.ReceivedMessage{delivery(1, ack)}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s := &runtimeStream{stream: stream{caps: ps.Capabilities{AtLeastOnce: true, LeaseExtension: true}},
		open: func(context.Context, ps.ConsumerConfig) (ps.Consumer, error) { return c, nil }}
	svc := service(t, s, append([]ps.Option{ps.WithErrorHandler(func(ps.RuntimeError) {})}, opts...)...)
	svc.MustSubscribe(ps.Subscription{Topic: "orders", Handler: handler, Concurrency: 2})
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
				return ps.ErrStaleDelivery
			},
		}
		var canceled error
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, d *ps.Delivery) error {
			<-ctx.Done()
			canceled = ctx.Err()
			return nil
		})
		checkCtx := t.Context()
		wantErr(t, svc.Start(checkCtx), nil)
		err := svc.Wait(checkCtx)
		wantErr(t, err, ps.ErrStaleDelivery)
		wantErr(t, canceled, context.Canceled)
		var failure *ps.RuntimeError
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
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, d *ps.Delivery) error {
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
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, d *ps.Delivery) error {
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
	wantErr(t, svc.Start(t.Context()), ps.ErrInvalidConsumer)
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
		svc := leasedService(t, 3*time.Second, ack, func(context.Context, *ps.Delivery) error {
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
		var result ps.Result
		var renewals, deliveries atomic.Int32
		observer := observeFunc(func(e ps.Event) {
			switch e.Kind {
			case ps.EventLeaseExtension:
				renewals.Add(1)
				if e.Err != ps.ErrStaleDelivery || e.Topic != "orders" {
					t.Error(e)
				}
			case ps.EventDeliveryStart:
				deliveries.Add(1)
			case ps.EventDeliveryEnd:
				deliveries.Add(-1)
			case ps.EventSettlement:
				t.Error("settled interrupted delivery")
			}
		})
		hook := func(ctx context.Context, info ps.OperationInfo) (context.Context, ps.Finish, error) {
			return ctx, func(r ps.Result) { result = r }, nil
		}
		ack := leasedAck{renew: func(context.Context, time.Duration) error { return ps.ErrStaleDelivery }}
		svc := leasedService(t, 3*time.Second, ack, func(ctx context.Context, _ *ps.Delivery) error {
			<-ctx.Done()
			return ctx.Err()
		}, ps.WithObserver(observer), ps.WithConsumeMiddleware(hook))
		wantErr(t, svc.Start(t.Context()), nil)
		wantErr(t, svc.Wait(t.Context()), ps.ErrStaleDelivery)
		if renewals.Load() != 1 || deliveries.Load() != 0 || result.Settlement != "" || !errors.Is(result.Err, context.Canceled) {
			t.Fatal(renewals.Load(), deliveries.Load(), result)
		}
	})
}
