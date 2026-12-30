package messaging_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
)

type stream struct {
	caps    messaging.Capabilities
	publish func(context.Context, string, messaging.Message) (string, error)
}

func (s *stream) Capabilities() messaging.Capabilities { return s.caps }
func (s *stream) Publish(ctx context.Context, topic string, m messaging.Message) (string, error) {
	return s.publish(ctx, topic, m)
}
func (*stream) Subscribe(context.Context, messaging.ConsumerConfig) (messaging.Consumer, error) {
	panic("registration must not open a consumer")
}

func service(t *testing.T, backend messaging.Stream, opts ...messaging.Option) *messaging.Service {
	t.Helper()
	s, err := messaging.New(append([]messaging.Option{messaging.WithStream(backend)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNew(t *testing.T) {
	basic := &stream{caps: messaging.Capabilities{AtLeastOnce: true}}
	once := &stream{caps: messaging.Capabilities{AtMostOnce: true, DelayedRetry: true}}
	var typedNil *stream
	for _, tc := range []struct {
		name string
		opts []messaging.Option
		want error
	}{
		{"missing", nil, messaging.ErrStreamRequired},
		{"nil", []messaging.Option{messaging.WithStream(nil)}, messaging.ErrStreamRequired},
		{"typed nil", []messaging.Option{messaging.WithStream(typedNil)}, messaging.ErrStreamRequired},
		{"nil option", []messaging.Option{nil}, messaging.ErrInvalidOption},
		{"blank name", []messaging.Option{messaging.WithStream(basic), messaging.WithName("  ")}, messaging.ErrInvalidOption},
		{"unknown mode", []messaging.Option{messaging.WithStream(basic), messaging.WithDeliveryMode(42)}, messaging.ErrInvalidDeliveryMode},
		{"unsupported default", []messaging.Option{messaging.WithStream(once)}, messaging.ErrUnsupportedCapability},
		{"unsupported explicit", []messaging.Option{messaging.WithStream(basic), messaging.WithDeliveryMode(messaging.AtMostOnce)}, messaging.ErrUnsupportedCapability},
		{"batch without implementation", []messaging.Option{messaging.WithStream(&stream{caps: messaging.Capabilities{AtLeastOnce: true, BatchPublish: true}})}, messaging.ErrUnsupportedCapability},
		{"unsupported delay", []messaging.Option{messaging.WithStream(basic), messaging.WithRetryPolicy(messaging.RetryPolicy{Backoff: []time.Duration{time.Second}})}, messaging.ErrUnsupportedCapability},
		{"retry at most once", []messaging.Option{messaging.WithStream(once), messaging.WithDeliveryMode(messaging.AtMostOnce), messaging.WithRetryPolicy(messaging.RetryPolicy{MaxDeliver: 2})}, messaging.ErrUnsupportedCapability},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := messaging.New(tc.opts...)
			if s != nil || !errors.Is(err, tc.want) {
				t.Fatalf("service %v, err %v, want %v", s, err, tc.want)
			}
		})
	}
	if got := service(t, basic).Name(); got != "messaging" {
		t.Fatal(got)
	}
	s := service(t, once, messaging.WithName(" old "), messaging.WithName(" worker "), messaging.WithStream(basic))
	if s.Name() != "worker" {
		t.Fatal(s.Name())
	}
}

func TestPublish(t *testing.T) {
	type contextKey struct{}
	ctx := context.WithValue(t.Context(), contextKey{}, "trace")
	payload := []byte{0xff, 0, 0x80, 0x41}
	msg := messaging.Message{Key: "same-key", Data: bytes.Clone(payload), Headers: map[string]string{"tenant": "one"}}
	backend := &stream{caps: messaging.Capabilities{AtLeastOnce: true}}
	s := service(t, backend)
	backend.publish = func(got context.Context, topic string, m messaging.Message) (string, error) {
		if got != ctx || topic != "order.created" || m.Key != msg.Key || m.MessageID == "" ||
			!bytes.Equal(m.Data, payload) || m.Headers["tenant"] != "one" {
			t.Fatalf("invalid publish: %q %+v", topic, m)
		}
		m.Data[0] = 1
		m.Headers["tenant"] = "changed"
		return m.MessageID, nil
	}
	send := func() string {
		t.Helper()
		id, err := s.Publish(ctx, " Order.Created ", msg)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if send() == send() {
		t.Fatal("distinct publishes shared an ID")
	}
	if msg.MessageID != "" || !bytes.Equal(msg.Data, payload) || msg.Headers["tenant"] != "one" {
		t.Fatal("caller data changed")
	}
	msg.MessageID = "event-123"
	if send() != msg.MessageID || send() != msg.MessageID {
		t.Fatal("explicit ID changed")
	}
}

func TestPublishErrors(t *testing.T) {
	backend := &stream{caps: messaging.Capabilities{AtLeastOnce: true}}
	s := service(t, backend)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := messaging.Message{Type: "ready"}
	for _, tc := range []struct {
		ctx   context.Context
		topic string
		msg   messaging.Message
		want  error
	}{
		{ctx, "a", m, context.Canceled},
		{t.Context(), " ", m, messaging.ErrInvalidTopic},
		{t.Context(), "a", messaging.Message{}, messaging.ErrInvalidMessage},
		{t.Context(), "a", messaging.Message{MessageID: " ", Type: "ready"}, messaging.ErrInvalidMessage},
	} {
		// A call to the unconfigured backend would panic.
		id, err := s.Publish(tc.ctx, tc.topic, tc.msg)
		if id != "" || !errors.Is(err, tc.want) {
			t.Fatalf("id=%s err=%v want=%v", id, err, tc.want)
		}
	}
	failure := errors.New("publish failed")
	for _, err := range []error{failure, nil} {
		backend.publish = func(context.Context, string, messaging.Message) (string, error) { return "backend-entry-id", err }
		want := err
		if want == nil {
			want = messaging.ErrMessageIDMismatch
		}
		if id, got := s.Publish(t.Context(), "a", m); id != "" || !errors.Is(got, want) {
			t.Fatalf("id=%s err=%v", id, got)
		}
	}
}

func handle(context.Context, *messaging.Delivery) error { return nil }

type valueHandler struct{}

func (valueHandler) Handle(context.Context, *messaging.Delivery) error { return nil }

func TestSubscriptionOverridesServiceRetry(t *testing.T) {
	backend := &stream{caps: messaging.Capabilities{AtLeastOnce: true, DelayedRetry: true}}
	s := service(t, backend, messaging.WithRetryPolicy(messaging.RetryPolicy{Backoff: []time.Duration{time.Second}}))
	s.MustSubscribe(messaging.Subscription{
		Topic: "one", Handler: valueHandler{}, Retry: messaging.RetryPolicy{MaxDeliver: 1},
	})
	s.MustSubscribe(messaging.Subscription{Topic: "two", Handler: valueHandler{}})
	subs := s.Subscriptions()
	if subs[0].Retry.MaxDeliver != 1 || len(subs[0].Retry.Backoff) != 0 || subs[1].Retry.MaxDeliver != 2 {
		t.Fatalf("unexpected retry policies: %+v", subs)
	}
}

func TestSubscriptionSnapshot(t *testing.T) {
	backend := &stream{caps: messaging.Capabilities{AtLeastOnce: true, ConsumerGroups: true, DelayedRetry: true, DeadLetter: true}}
	delays := []time.Duration{time.Second}
	opt := messaging.WithRetryPolicy(messaging.RetryPolicy{Backoff: delays})
	delays[0] = time.Minute
	s := service(t, backend, opt)
	sub := messaging.Subscription{Topic: " A::B ", Group: " C ", Consumer: " Worker ", Handler: messaging.HandlerFunc(handle), DeadLetter: true}
	s.MustSubscribe(sub)
	sub.Topic, sub.Group = "a", "b::c"
	sub.Retry = messaging.RetryPolicy{MaxDeliver: 3, Backoff: delays}
	s.MustSubscribe(sub)
	delays[0] = 0
	sub.Group = "C"
	sub.Topic = "a::b"
	if err := s.Subscribe(sub); !errors.Is(err, messaging.ErrDuplicateSubscription) {
		t.Fatal(err)
	}
	snap := s.Subscriptions()
	if len(snap) != 2 || snap[0].Topic != "a::b" || snap[0].Group != "c" || snap[0].Consumer != "Worker" || snap[0].Concurrency != 1 ||
		snap[0].Retry.MaxDeliver != 2 || snap[0].Retry.Backoff[0] != time.Second || snap[1].Retry.Backoff[0] != time.Minute {
		t.Fatalf("snapshot %+v", snap)
	}
	snap[0].Topic = "changed"
	snap[0].Retry.Backoff[0] = 0
	snap[1].Retry.Backoff[0] = 0
	if next := s.Subscriptions(); next[0].Topic != "a::b" || next[0].Retry.Backoff[0] != time.Second || next[1].Retry.Backoff[0] != time.Minute {
		t.Fatal("mutable snapshot")
	}
	defer func() {
		err, _ := recover().(error)
		if !errors.Is(err, messaging.ErrDuplicateSubscription) {
			t.Fatalf("MustSubscribe panic=%v", err)
		}
	}()
	s.MustSubscribe(sub)
}

func TestInvalidSubscriptions(t *testing.T) {
	basic := service(t, &stream{caps: messaging.Capabilities{AtLeastOnce: true}})
	once := service(t, &stream{caps: messaging.Capabilities{AtMostOnce: true, DeadLetter: true, DelayedRetry: true}}, messaging.WithDeliveryMode(messaging.AtMostOnce))
	for _, tc := range []struct {
		name   string
		svc    *messaging.Service
		change func(*messaging.Subscription)
		want   error
	}{
		{"topic", basic, func(s *messaging.Subscription) { s.Topic = " " }, messaging.ErrInvalidTopic},
		{"nil", basic, func(s *messaging.Subscription) { s.Handler = nil }, messaging.ErrHandlerRequired},
		{"nil handler function", basic, func(s *messaging.Subscription) { s.Handler = messaging.HandlerFunc(nil) }, messaging.ErrHandlerRequired},
		{"negative concurrency", basic, func(s *messaging.Subscription) { s.Concurrency = -1 }, messaging.ErrInvalidSubscription},
		{"negative attempts", basic, func(s *messaging.Subscription) { s.Retry.MaxDeliver = -1 }, messaging.ErrInvalidRetryPolicy},
		{"negative delay", basic, func(s *messaging.Subscription) { s.Retry.Backoff = []time.Duration{-1} }, messaging.ErrInvalidRetryPolicy},
		{"excess delays", basic, func(s *messaging.Subscription) {
			s.Retry = messaging.RetryPolicy{MaxDeliver: 1, Backoff: []time.Duration{0}}
		}, messaging.ErrInvalidRetryPolicy},
		{"group", basic, func(s *messaging.Subscription) { s.Group = "billing" }, messaging.ErrUnsupportedCapability},
		{"delay", basic, func(s *messaging.Subscription) { s.Retry.Backoff = []time.Duration{time.Second} }, messaging.ErrUnsupportedCapability},
		{"dead letter", basic, func(s *messaging.Subscription) { s.DeadLetter = true }, messaging.ErrUnsupportedCapability},
		{"at most once retry", once, func(s *messaging.Subscription) { s.Retry.MaxDeliver = 2 }, messaging.ErrUnsupportedCapability},
		{"at most once dead letter", once, func(s *messaging.Subscription) { s.DeadLetter = true }, messaging.ErrUnsupportedCapability},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := messaging.Subscription{Topic: "a", Handler: messaging.HandlerFunc(handle)}
			tc.change(&sub)
			if err := tc.svc.Subscribe(sub); !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}
	for _, s := range []*messaging.Service{basic, once} {
		if len(s.Subscriptions()) > 0 {
			t.Fatal("registered invalid subscription")
		}
		s.MustSubscribe(messaging.Subscription{Topic: "test", Handler: messaging.HandlerFunc(handle)})
		if sub := s.Subscriptions()[0]; sub.DeadLetter || sub.Retry.MaxDeliver != 1 {
			t.Fatal(sub)
		}
	}
}

func TestConcurrentRegistration(t *testing.T) {
	s := service(t, &stream{caps: messaging.Capabilities{AtLeastOnce: true}})
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			err := s.Subscribe(messaging.Subscription{Topic: fmt.Sprintf("order-%d", i%16), Handler: messaging.HandlerFunc(handle)})
			if err != nil && !errors.Is(err, messaging.ErrDuplicateSubscription) {
				t.Error(err)
			}
			_ = s.Subscriptions()
		})
	}
	wg.Wait()
	if got := len(s.Subscriptions()); got != 16 {
		t.Fatalf("got %d subscriptions", got)
	}
}
