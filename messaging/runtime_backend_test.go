package messaging_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

type runtimeStream struct {
	stream
	open func(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error)
}

func (s *runtimeStream) Subscribe(ctx context.Context, cfg messaging.ConsumerConfig) (messaging.Consumer, error) {
	return s.open(ctx, cfg)
}

type runtimeConsumer struct {
	read  func(context.Context, int) ([]messaging.ReceivedMessage, error)
	close func() error
}

func (c *runtimeConsumer) Receive(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
	if c.read == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.read(ctx, limit)
}

func (c *runtimeConsumer) Close(context.Context) error {
	if c.close != nil {
		return c.close()
	}
	return nil
}

type settlement func(string, time.Duration, string) error

func (f settlement) Ack(context.Context) error                          { return f("ack", 0, "") }
func (f settlement) Retry(_ context.Context, delay time.Duration) error { return f("retry", delay, "") }
func (f settlement) DeadLetter(_ context.Context, reason string) error {
	return f("dead_letter", 0, reason)
}

func delivery(n int, ack messaging.Acknowledger) messaging.ReceivedMessage {
	return messaging.ReceivedMessage{Ack: ack, Delivery: messaging.Delivery{
		Message: messaging.Message{MessageID: "event", Type: "ready"},
		Topic:   "orders", Attempt: n, PublishedAt: time.Now(),
	}}
}

func runtimeService(t *testing.T, c messaging.Consumer, sub messaging.Subscription, opts ...messaging.Option) *messaging.Service {
	t.Helper()
	s := &runtimeStream{stream: stream{caps: messaging.Capabilities{AtLeastOnce: true, DelayedRetry: true, DeadLetter: true}},
		open: func(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) { return c, nil }}
	svc := service(t, s, opts...)
	sub.Topic = "orders"
	if sub.Handler == nil {
		sub.Handler = valueHandler{}
	}
	svc.MustSubscribe(sub)
	return svc
}

func TestRuntimeRollback(t *testing.T) {
	openErr, closeErr := errors.New("open"), errors.New("close")
	var closed []string
	fail := true
	s := &runtimeStream{stream: stream{caps: messaging.Capabilities{AtLeastOnce: true, ConsumerGroups: true}}}
	s.open = func(ctx context.Context, cfg messaging.ConsumerConfig) (messaging.Consumer, error) {
		if cfg.Consumer != "worker" || cfg.Group != "g" || cfg.DeliveryMode != messaging.AtLeastOnce {
			t.Fatal(cfg)
		}
		if fail && cfg.Topic == "third" {
			return nil, openErr
		}
		return &runtimeConsumer{close: func() error {
			closed = append(closed, cfg.Topic)
			if fail && cfg.Topic == "second" {
				return closeErr
			}
			return nil
		}}, nil
	}
	svc := service(t, s)
	for _, topic := range []string{"first", "second", "third"} {
		svc.MustSubscribe(messaging.Subscription{Topic: topic, Group: " G ", Consumer: " worker ", Handler: valueHandler{}})
	}
	ctx := t.Context()
	err := svc.Start(ctx)
	wantErr(t, err, openErr)
	wantErr(t, err, closeErr)
	if !slices.Equal(closed, []string{"second", "first"}) {
		t.Fatal(closed)
	}
	fail = false
	closed = nil
	wantErr(t, svc.Start(ctx), nil)
	wantErr(t, svc.Stop(ctx), nil)
	if !slices.Equal(closed, []string{"third", "second", "first"}) {
		t.Fatal(closed)
	}
}

func TestRuntimeStopDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &runtimeStream{stream: stream{caps: messaging.Capabilities{AtLeastOnce: true}}}
		s.open = func(ctx context.Context, cfg messaging.ConsumerConfig) (messaging.Consumer, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		svc := service(t, s)
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Handler: valueHandler{}})
		started := make(chan error, 1)
		go func() { started <- svc.Start(t.Context()) }()
		synctest.Wait()
		wantErr(t, svc.Stop(t.Context()), context.Canceled)
		wantErr(t, <-started, context.Canceled)
		s.open = func(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) {
			return (*runtimeConsumer)(nil), nil
		}
		wantErr(t, svc.Start(t.Context()), messaging.ErrInvalidConsumer)
	})
}

func TestRuntimeBackpressureIncludesPendingAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var limits []int
		permit := make(chan struct{})
		ack := settlement(func(op string, _ time.Duration, _ string) error {
			<-permit
			return nil
		})
		c := &runtimeConsumer{read: func(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
			limits = append(limits, limit)
			if len(limits) == 1 {
				return []messaging.ReceivedMessage{delivery(1, ack), delivery(1, ack)}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		svc := runtimeService(t, c, messaging.Subscription{Concurrency: 2})
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		wantErr(t, svc.Start(parent), nil)
		synctest.Wait()
		if !slices.Equal(limits, []int{2}) {
			t.Fatalf("read while both acknowledgements pending: %v", limits)
		}
		permit <- struct{}{}
		synctest.Wait()
		if !slices.Equal(limits, []int{2, 1}) {
			t.Fatalf("incorrect read limits: %v", limits)
		}
		cancel()
		synctest.Wait()
		close(permit)
		wantErr(t, svc.Wait(t.Context()), nil)
	})
}

func TestRuntimeRetryBackoffAndDeadLetter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempt int
		var operations []string
		var delays []time.Duration
		var reason string
		ack := settlement(func(op string, delay time.Duration, why string) error {
			operations = append(operations, op)
			delays = append(delays, delay)
			reason = why
			return nil
		})
		c := &runtimeConsumer{read: func(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
			if attempt == 4 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			attempt++
			return []messaging.ReceivedMessage{delivery(attempt, ack)}, nil
		}}
		sub := messaging.Subscription{DeadLetter: true, Retry: messaging.RetryPolicy{
			MaxDeliver: 4, Backoff: []time.Duration{time.Second, 2 * time.Second}},
			Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { return errors.New("rejected") })}
		svc := runtimeService(t, c, sub, messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
		start := time.Now()
		wantErr(t, svc.Start(t.Context()), nil)
		synctest.Wait()
		wantErr(t, svc.Stop(t.Context()), nil)
		if !slices.Equal(operations, []string{"retry", "retry", "retry", "dead_letter"}) ||
			!slices.Equal(delays, []time.Duration{time.Second, 2 * time.Second, 2 * time.Second, 0}) ||
			reason != "rejected" || time.Since(start) != 0 {
			t.Fatalf("operations=%v delays=%v reason=%s", operations, delays, reason)
		}
	})
}

func TestRuntimeSettlementFailure(t *testing.T) {
	for _, op := range []string{"ack", "retry", "dead_letter"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				unknown, cleanup := errors.New("ambiguous result"), errors.New("cleanup failed")
				var calls []string
				ack := settlement(func(got string, _ time.Duration, _ string) error {
					calls = append(calls, got)
					return unknown
				})
				c := &runtimeConsumer{
					read: func(context.Context, int) ([]messaging.ReceivedMessage, error) {
						return []messaging.ReceivedMessage{delivery(1, ack)}, nil
					},
					close: func() error { return cleanup },
				}
				sub := messaging.Subscription{DeadLetter: op == "dead_letter"}
				if op == "retry" {
					sub.Retry.MaxDeliver = 2
				}
				if op != "ack" {
					sub.Handler = messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { return errors.New("failed") })
				}
				var reports []string
				svc := runtimeService(t, c, sub, messaging.WithErrorHandler(func(e messaging.RuntimeError) {
					reports = append(reports, e.Operation)
				}))
				wantErr(t, svc.Start(t.Context()), nil)
				err := svc.Wait(t.Context())
				wantErr(t, err, unknown)
				wantErr(t, err, cleanup)
				wantErr(t, svc.Stop(t.Context()), unknown)
				var re *messaging.RuntimeError
				if !errors.As(err, &re) || re.Operation != op || re.MessageID != "event" ||
					!slices.Equal(calls, []string{op}) || !slices.Contains(reports, op) || !slices.Contains(reports, "close") {
					t.Fatalf("calls=%v reports=%v err=%v", calls, reports, err)
				}
			})
		})
	}
}

func TestRuntimeReadBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fail := errors.New("read failed")
		start := time.Now()
		var reads []time.Duration
		c := &runtimeConsumer{read: func(ctx context.Context, limit int) ([]messaging.ReceivedMessage, error) {
			reads = append(reads, time.Since(start))
			if len(reads) == 2 {
				return nil, nil // successful empty poll resets the failure count
			}
			return nil, fail
		}}
		var reported int
		svc := runtimeService(t, c, messaging.Subscription{}, messaging.WithErrorHandler(func(e messaging.RuntimeError) { reported++ }))
		wantErr(t, svc.Start(t.Context()), nil)
		wantErr(t, svc.Wait(t.Context()), fail)
		const ms = time.Millisecond
		if !slices.Equal(reads, []time.Duration{0, 100 * ms, 200 * ms, 300 * ms, 500 * ms, 900 * ms}) || reported != 5 {
			t.Fatalf("reads=%v reports=%d", reads, reported)
		}
	})
}

func TestRuntimeInvalidRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		batch         []messaging.ReceivedMessage
		readErr, want error
	}{
		{"closed", nil, messaging.ErrStreamClosed, messaging.ErrStreamClosed},
		{"oversize", make([]messaging.ReceivedMessage, 2), nil, messaging.ErrInvalidDelivery},
		{"missing receipt", []messaging.ReceivedMessage{delivery(1, nil)}, nil, messaging.ErrInvalidDelivery},
		{"wrong consumer", []messaging.ReceivedMessage{delivery(1, settlement(func(string, time.Duration, string) error {
			panic("invalid delivery must not settle")
		}))}, nil, messaging.ErrInvalidDelivery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := &runtimeConsumer{read: func(context.Context, int) ([]messaging.ReceivedMessage, error) {
					return tc.batch, tc.readErr
				}}
				called := false
				svc := runtimeService(t, c, messaging.Subscription{Consumer: "expected",
					Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { called = true; return nil })})
				wantErr(t, svc.Start(t.Context()), nil)
				wantErr(t, svc.Wait(t.Context()), tc.want)
				if called {
					t.Fatal("handled invalid delivery")
				}
			})
		})
	}
}

func TestRuntimeReadCompletesDuringStop(t *testing.T) {
	for _, force := range []bool{false, true} {
		name := "drain"
		if force {
			name = "force"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				started := make(chan struct{})
				release := make(chan struct{})
				var handled, settled, closed int
				ack := settlement(func(string, time.Duration, string) error {
					settled++
					return nil
				})
				c := &runtimeConsumer{
					read: func(reads context.Context, limit int) ([]messaging.ReceivedMessage, error) {
						close(started)
						// The backend already claimed one message when Stop arrived.
						<-reads.Done()
						<-release
						return []messaging.ReceivedMessage{delivery(1, ack)}, nil
					},
					close: func() error { closed++; return nil },
				}
				svc := runtimeService(t, c, messaging.Subscription{Concurrency: 2,
					Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
						handled++
						return nil
					})})
				wantErr(t, svc.Start(ctx), nil)
				<-started
				want := 1
				if force {
					expired, cancel := context.WithCancel(ctx)
					cancel()
					wantErr(t, svc.Stop(expired), context.Canceled)
					want = 0
					close(release)
				} else {
					close(release)
					wantErr(t, svc.Stop(ctx), nil)
				}
				wantErr(t, svc.Wait(ctx), nil)
				if handled != want || settled != want || closed != 1 {
					t.Fatalf("handled=%d settled=%d closed=%d", handled, settled, closed)
				}
			})
		})
	}
}
