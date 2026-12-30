package messaging_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
)

type observeFunc func(messaging.Event)

func (f observeFunc) Observe(e messaging.Event) { f(e) }

func TestPublishMiddleware(t *testing.T) {
	type key struct{}
	var order []string
	var reported []messaging.RuntimeError
	hook := func(name string) messaging.Middleware {
		return func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
			if info.Topic != "orders" || info.MessageID == "" || info.Operation != "publish" || info.Service != "worker" {
				t.Fatal(info)
			}
			info.Headers["chain"] += name
			order = append(order, name)
			return context.WithValue(ctx, key{}, name), func(r messaging.Result) {
				order = append(order, "end-"+name)
				if r.Err != nil {
					t.Fatal(r.Err)
				}
				if name == "b" {
					panic("finish")
				}
			}, nil
		}
	}
	backend := &stream{caps: messaging.Capabilities{AtLeastOnce: true}, publish: func(ctx context.Context, _ string, m messaging.Message) (string, error) {
		if m.Headers["chain"] != "ab" || ctx.Value(key{}) != "b" {
			t.Fatal(m)
		}
		order = append(order, "publish")
		return m.MessageID, nil
	}}
	chain := []messaging.Middleware{hook("a")}
	option := messaging.WithPublishMiddleware(chain...)
	chain[0] = nil
	svc := service(t, backend, messaging.WithName("worker"), option, messaging.WithPublishMiddleware(hook("b")),
		messaging.WithErrorHandler(func(e messaging.RuntimeError) { reported = append(reported, e) }),
		messaging.WithObserver(observeFunc(func(messaging.Event) { panic("observer") })))
	for _, headers := range []map[string]string{nil, {"tenant": "x"}} {
		order = nil
		_, err := svc.Publish(t.Context(), " Orders ", messaging.Message{Type: "order", Headers: headers})
		wantErr(t, err, nil)
		if headers["chain"] != "" || !slices.Equal(order, []string{"a", "b", "publish", "end-b", "end-a"}) {
			t.Fatal(headers, order)
		}
	}
	if len(reported) != 2 || reported[0].Operation != "finish" || !errors.Is(reported[0].Err, messaging.ErrMiddlewarePanic) {
		t.Fatal(reported)
	}
}

func TestPublishRejection(t *testing.T) {
	for _, failure := range []error{messaging.ErrMiddlewarePanic, messaging.ErrInvalidOption, context.Canceled, errors.New("denied")} {
		var completed error
		outer := func(ctx context.Context, i messaging.OperationInfo) (context.Context, messaging.Finish, error) {
			return ctx, func(r messaging.Result) { completed = r.Err }, nil
		}
		reject := func(ctx context.Context, i messaging.OperationInfo) (context.Context, messaging.Finish, error) {
			switch failure {
			case messaging.ErrMiddlewarePanic:
				panic("middleware")
			case messaging.ErrInvalidOption:
				return nil, nil, nil
			case context.Canceled:
				c, cancel := context.WithCancel(ctx)
				cancel()
				return c, nil, nil
			default:
				return ctx, nil, failure
			}
		}
		svc := service(t, &stream{caps: messaging.Capabilities{AtLeastOnce: true}}, messaging.WithPublishMiddleware(outer, reject))
		_, err := svc.Publish(t.Context(), "topic", messaging.Message{Type: "ready"})
		wantErr(t, err, failure)
		wantErr(t, completed, failure)
	}
}

func TestConsumeMiddleware(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type key struct{}
		s, err := memory.New()
		wantErr(t, err, nil)
		defer s.Close(t.Context())
		var results []messaging.Result
		var attempts []int
		hook := func(ctx context.Context, i messaging.OperationInfo) (context.Context, messaging.Finish, error) {
			if i.Operation != "consume" || i.Group != "g" || i.PublishedAt.IsZero() || i.Headers["tenant"] != "x" {
				t.Error(i)
			}
			i.Headers["tenant"] = "changed"
			finish := func(r messaging.Result) { results = append(results, r) }
			switch i.Attempt {
			case 1:
				return ctx, finish, errors.New("rejected")
			case 2:
				<-ctx.Done()
			}
			return context.WithValue(ctx, key{}, true), finish, nil
		}
		svc := service(t, s, messaging.WithHandlerTimeout(time.Second), messaging.WithConsumeMiddleware(hook),
			messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
		svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Retry: messaging.RetryPolicy{MaxDeliver: 3},
			Handler: messaging.HandlerFunc(func(ctx context.Context, d *messaging.Delivery) error {
				if ctx.Value(key{}) != true || d.Headers["tenant"] != "x" {
					t.Error(d)
				}
				attempts = append(attempts, d.Attempt)
				return nil
			})})
		ctx := t.Context()
		wantErr(t, svc.Start(ctx), nil)
		_, err = svc.Publish(ctx, "orders", messaging.Message{Type: "event", Headers: map[string]string{"tenant": "x"}})
		wantErr(t, err, nil)
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		wantErr(t, svc.Stop(ctx), nil)
		if !slices.Equal(attempts, []int{3}) || len(results) != 3 || results[0].Settlement != "retry" || results[0].Err == nil ||
			results[1].Settlement != "retry" || !errors.Is(results[1].Err, context.DeadlineExceeded) || results[1].HandlerDuration != time.Second ||
			results[2].Settlement != "ack" || results[2].Err != nil {
			t.Fatal(attempts, results)
		}
	})
}

func TestFinishAfterAmbiguousSettlement(t *testing.T) {
	unknown := errors.New("ack lost")
	var result messaging.Result
	hook := func(ctx context.Context, info messaging.OperationInfo) (context.Context, messaging.Finish, error) {
		return ctx, func(r messaging.Result) { result = r }, nil
	}
	c := &runtimeConsumer{read: func(context.Context, int) ([]messaging.ReceivedMessage, error) {
		return []messaging.ReceivedMessage{delivery(1, settlement(func(string, time.Duration, string) error { return unknown }))}, nil
	}}
	svc := runtimeService(t, c, messaging.Subscription{}, messaging.WithConsumeMiddleware(hook), messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
	wantErr(t, svc.Start(t.Context()), nil)
	wantErr(t, svc.Wait(t.Context()), unknown)
	if !errors.Is(result.Err, unknown) || result.HandlerErr != nil || result.Settlement != "ack" || result.SettlementErr != unknown {
		t.Fatal(result)
	}
}

type statsStream struct {
	*memory.Stream
	snapshot func(context.Context, string, string) (messaging.GroupStats, error)
}

func (s *statsStream) GroupStats(ctx context.Context, topic, group string) (messaging.GroupStats, error) {
	return s.snapshot(ctx, topic, group)
}

func TestObserverOptions(t *testing.T) {
	s := &stream{caps: messaging.Capabilities{AtLeastOnce: true}}
	for _, opt := range []messaging.Option{messaging.WithGroupStats(-1), messaging.WithGroupStats(0), messaging.WithPublishMiddleware(nil), messaging.WithConsumeMiddleware(nil), messaging.WithObserver(observeFunc(nil))} {
		_, err := messaging.New(messaging.WithStream(s), opt)
		wantErr(t, err, messaging.ErrInvalidOption)
	}
	_, err := messaging.New(messaging.WithStream(s), messaging.WithObserver(observeFunc(func(messaging.Event) {})), messaging.WithGroupStats(0))
	wantErr(t, err, messaging.ErrUnsupportedCapability)
}

func TestGroupStatsLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, err := memory.New()
		wantErr(t, err, nil)
		defer m.Close(t.Context())
		var calls atomic.Int32
		var events []messaging.Event
		var canceled bool
		s := &statsStream{Stream: m, snapshot: func(ctx context.Context, topic, group string) (messaging.GroupStats, error) {
			if topic != "orders" || group != "g" {
				t.Error(topic, group)
			}
			switch calls.Add(1) {
			case 1:
				return messaging.GroupStats{Lag: 5}, nil
			case 2:
				return messaging.GroupStats{}, errors.New("backend unavailable")
			default:
				<-ctx.Done()
				canceled = ctx.Err() == context.Canceled
				return messaging.GroupStats{}, ctx.Err()
			}
		}}
		observer := observeFunc(func(e messaging.Event) {
			if e.Kind == messaging.EventGroupStats {
				events = append(events, e)
			}
		})
		ctx := t.Context()
		for _, enabled := range []bool{false, true} {
			opts := []messaging.Option{messaging.WithObserver(observer)}
			if enabled {
				opts = append(opts, messaging.WithGroupStats(0))
			}
			svc := service(t, s, opts...)
			for _, group := range []string{" G ", ""} {
				svc.MustSubscribe(messaging.Subscription{Topic: " Orders ", Group: group, Handler: valueHandler{}})
			}
			wantErr(t, svc.Start(ctx), nil)
			synctest.Wait()
			if enabled && calls.Load() != 1 {
				t.Fatal(calls.Load())
			}
			time.Sleep(30 * time.Second)
			synctest.Wait()
			wantErr(t, svc.Stop(ctx), nil)
			if !enabled && calls.Load() != 0 {
				t.Fatal(calls.Load())
			}
		}
		time.Sleep(time.Minute)
		if !canceled || calls.Load() != 3 || len(events) != 2 || events[0].Stats.Lag != 5 || events[1].Err == nil {
			t.Fatal(calls.Load(), canceled, events)
		}
	})
}

func TestLongMiddlewareChain(t *testing.T) {
	var order []int
	var chain []messaging.Middleware
	for i := range 5 {
		chain = append(chain, func(ctx context.Context, _ messaging.OperationInfo) (context.Context, messaging.Finish, error) {
			if i == 1 {
				return ctx, nil, nil
			}
			return ctx, func(messaging.Result) {
				order = append(order, i)
				if i == 3 {
					panic("finish")
				}
			}, nil
		})
	}
	s, err := memory.New()
	wantErr(t, err, nil)
	defer s.Close(t.Context())
	var reported []messaging.RuntimeError
	svc, err := messaging.New(messaging.WithStream(s), messaging.WithPublishMiddleware(chain...),
		messaging.WithErrorHandler(func(e messaging.RuntimeError) { reported = append(reported, e) }))
	wantErr(t, err, nil)
	_, err = svc.Publish(t.Context(), "orders", messaging.Message{Type: "created"})
	wantErr(t, err, nil)
	if !slices.Equal(order, []int{4, 3, 2, 0}) || len(reported) != 1 || !errors.Is(reported[0].Err, messaging.ErrMiddlewarePanic) {
		t.Fatal(order, reported)
	}
}
