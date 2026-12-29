package pubsub_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	ps "github.com/Jinchenyuan/wego/pubsub"
)

type stream struct {
	caps    ps.Capabilities
	publish func(context.Context, string, ps.Message) (string, error)
}

func (s *stream) Capabilities() ps.Capabilities { return s.caps }
func (s *stream) Publish(ctx context.Context, topic string, m ps.Message) (string, error) {
	return s.publish(ctx, topic, m)
}
func (*stream) Subscribe(context.Context, ps.ConsumerConfig) (ps.Consumer, error) {
	panic("registration must not open a consumer")
}

func service(t *testing.T, backend ps.Stream, opts ...ps.Option) *ps.Service {
	t.Helper()
	s, err := ps.New(append([]ps.Option{ps.WithStream(backend)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNew(t *testing.T) {
	basic := &stream{caps: ps.Capabilities{AtLeastOnce: true}}
	once := &stream{caps: ps.Capabilities{AtMostOnce: true, DelayedRetry: true}}
	var typedNil *stream
	for _, tc := range []struct {
		name string
		opts []ps.Option
		want error
	}{
		{"missing", nil, ps.ErrStreamRequired},
		{"nil", []ps.Option{ps.WithStream(nil)}, ps.ErrStreamRequired},
		{"typed nil", []ps.Option{ps.WithStream(typedNil)}, ps.ErrStreamRequired},
		{"nil option", []ps.Option{nil}, ps.ErrInvalidOption},
		{"blank name", []ps.Option{ps.WithStream(basic), ps.WithName("  ")}, ps.ErrInvalidOption},
		{"unknown mode", []ps.Option{ps.WithStream(basic), ps.WithDeliveryMode(42)}, ps.ErrInvalidDeliveryMode},
		{"unsupported default", []ps.Option{ps.WithStream(once)}, ps.ErrUnsupportedCapability},
		{"unsupported explicit", []ps.Option{ps.WithStream(basic), ps.WithDeliveryMode(ps.AtMostOnce)}, ps.ErrUnsupportedCapability},
		{"batch without implementation", []ps.Option{ps.WithStream(&stream{caps: ps.Capabilities{AtLeastOnce: true, BatchPublish: true}})}, ps.ErrUnsupportedCapability},
		{"unsupported delay", []ps.Option{ps.WithStream(basic), ps.WithRetryPolicy(ps.RetryPolicy{Backoff: []time.Duration{time.Second}})}, ps.ErrUnsupportedCapability},
		{"retry at most once", []ps.Option{ps.WithStream(once), ps.WithDeliveryMode(ps.AtMostOnce), ps.WithRetryPolicy(ps.RetryPolicy{MaxDeliver: 2})}, ps.ErrUnsupportedCapability},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ps.New(tc.opts...)
			if s != nil || !errors.Is(err, tc.want) {
				t.Fatalf("service %v, err %v, want %v", s, err, tc.want)
			}
		})
	}
	if got := service(t, basic).Name(); got != "pubsub" {
		t.Fatal(got)
	}
	s := service(t, once, ps.WithName(" old "), ps.WithName(" worker "), ps.WithStream(basic))
	if s.Name() != "worker" {
		t.Fatal(s.Name())
	}
}

func TestPublish(t *testing.T) {
	type contextKey struct{}
	ctx := context.WithValue(t.Context(), contextKey{}, "trace")
	payload := []byte{0xff, 0, 0x80, 0x41}
	msg := ps.Message{Key: "same-key", Data: bytes.Clone(payload), Headers: map[string]string{"tenant": "one"}}
	backend := &stream{caps: ps.Capabilities{AtLeastOnce: true}}
	s := service(t, backend)
	backend.publish = func(got context.Context, topic string, m ps.Message) (string, error) {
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
	backend := &stream{caps: ps.Capabilities{AtLeastOnce: true}}
	s := service(t, backend)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	m := ps.Message{Type: "ready"}
	for _, tc := range []struct {
		ctx   context.Context
		topic string
		msg   ps.Message
		want  error
	}{
		{ctx, "a", m, context.Canceled},
		{t.Context(), " ", m, ps.ErrInvalidTopic},
		{t.Context(), "a", ps.Message{}, ps.ErrInvalidMessage},
		{t.Context(), "a", ps.Message{MessageID: " ", Type: "ready"}, ps.ErrInvalidMessage},
	} {
		// A call to the unconfigured backend would panic.
		id, err := s.Publish(tc.ctx, tc.topic, tc.msg)
		if id != "" || !errors.Is(err, tc.want) {
			t.Fatalf("id=%s err=%v want=%v", id, err, tc.want)
		}
	}
	failure := errors.New("publish failed")
	for _, err := range []error{failure, nil} {
		backend.publish = func(context.Context, string, ps.Message) (string, error) { return "backend-entry-id", err }
		want := err
		if want == nil {
			want = ps.ErrMessageIDMismatch
		}
		if id, got := s.Publish(t.Context(), "a", m); id != "" || !errors.Is(got, want) {
			t.Fatalf("id=%s err=%v", id, got)
		}
	}
}

func handle(context.Context, *ps.Delivery) error { return nil }

type valueHandler struct{}

func (valueHandler) Handle(context.Context, *ps.Delivery) error { return nil }

func TestSubscriptionOverridesServiceRetry(t *testing.T) {
	backend := &stream{caps: ps.Capabilities{AtLeastOnce: true, DelayedRetry: true}}
	s := service(t, backend, ps.WithRetryPolicy(ps.RetryPolicy{Backoff: []time.Duration{time.Second}}))
	s.MustSubscribe(ps.Subscription{
		Topic: "one", Handler: valueHandler{}, Retry: ps.RetryPolicy{MaxDeliver: 1},
	})
	s.MustSubscribe(ps.Subscription{Topic: "two", Handler: valueHandler{}})
	subs := s.Subscriptions()
	if subs[0].Retry.MaxDeliver != 1 || len(subs[0].Retry.Backoff) != 0 || subs[1].Retry.MaxDeliver != 2 {
		t.Fatalf("unexpected retry policies: %+v", subs)
	}
}

func TestSubscriptionSnapshot(t *testing.T) {
	backend := &stream{caps: ps.Capabilities{AtLeastOnce: true, ConsumerGroups: true, DelayedRetry: true, DeadLetter: true}}
	delays := []time.Duration{time.Second}
	opt := ps.WithRetryPolicy(ps.RetryPolicy{Backoff: delays})
	delays[0] = time.Minute
	s := service(t, backend, opt)
	sub := ps.Subscription{Topic: " A::B ", Group: " C ", Consumer: " Worker ", Handler: ps.HandlerFunc(handle), DeadLetter: true}
	s.MustSubscribe(sub)
	sub.Topic, sub.Group = "a", "b::c"
	sub.Retry = ps.RetryPolicy{MaxDeliver: 3, Backoff: delays}
	s.MustSubscribe(sub)
	delays[0] = 0
	sub.Group = "C"
	sub.Topic = "a::b"
	if err := s.Subscribe(sub); !errors.Is(err, ps.ErrDuplicateSubscription) {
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
		if !errors.Is(err, ps.ErrDuplicateSubscription) {
			t.Fatalf("MustSubscribe panic=%v", err)
		}
	}()
	s.MustSubscribe(sub)
}

func TestInvalidSubscriptions(t *testing.T) {
	basic := service(t, &stream{caps: ps.Capabilities{AtLeastOnce: true}})
	once := service(t, &stream{caps: ps.Capabilities{AtMostOnce: true, DeadLetter: true, DelayedRetry: true}}, ps.WithDeliveryMode(ps.AtMostOnce))
	for _, tc := range []struct {
		name   string
		svc    *ps.Service
		change func(*ps.Subscription)
		want   error
	}{
		{"topic", basic, func(s *ps.Subscription) { s.Topic = " " }, ps.ErrInvalidTopic},
		{"nil", basic, func(s *ps.Subscription) { s.Handler = nil }, ps.ErrHandlerRequired},
		{"nil handler function", basic, func(s *ps.Subscription) { s.Handler = ps.HandlerFunc(nil) }, ps.ErrHandlerRequired},
		{"negative concurrency", basic, func(s *ps.Subscription) { s.Concurrency = -1 }, ps.ErrInvalidSubscription},
		{"negative attempts", basic, func(s *ps.Subscription) { s.Retry.MaxDeliver = -1 }, ps.ErrInvalidRetryPolicy},
		{"negative delay", basic, func(s *ps.Subscription) { s.Retry.Backoff = []time.Duration{-1} }, ps.ErrInvalidRetryPolicy},
		{"excess delays", basic, func(s *ps.Subscription) { s.Retry = ps.RetryPolicy{MaxDeliver: 1, Backoff: []time.Duration{0}} }, ps.ErrInvalidRetryPolicy},
		{"group", basic, func(s *ps.Subscription) { s.Group = "billing" }, ps.ErrUnsupportedCapability},
		{"delay", basic, func(s *ps.Subscription) { s.Retry.Backoff = []time.Duration{time.Second} }, ps.ErrUnsupportedCapability},
		{"dead letter", basic, func(s *ps.Subscription) { s.DeadLetter = true }, ps.ErrUnsupportedCapability},
		{"at most once retry", once, func(s *ps.Subscription) { s.Retry.MaxDeliver = 2 }, ps.ErrUnsupportedCapability},
		{"at most once dead letter", once, func(s *ps.Subscription) { s.DeadLetter = true }, ps.ErrUnsupportedCapability},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sub := ps.Subscription{Topic: "a", Handler: ps.HandlerFunc(handle)}
			tc.change(&sub)
			if err := tc.svc.Subscribe(sub); !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
		})
	}
	for _, s := range []*ps.Service{basic, once} {
		if len(s.Subscriptions()) > 0 {
			t.Fatal("registered invalid subscription")
		}
		s.MustSubscribe(ps.Subscription{Topic: "test", Handler: ps.HandlerFunc(handle)})
		if sub := s.Subscriptions()[0]; sub.DeadLetter || sub.Retry.MaxDeliver != 1 {
			t.Fatal(sub)
		}
	}
}

func TestConcurrentRegistration(t *testing.T) {
	s := service(t, &stream{caps: ps.Capabilities{AtLeastOnce: true}})
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			err := s.Subscribe(ps.Subscription{Topic: fmt.Sprintf("order-%d", i%16), Handler: ps.HandlerFunc(handle)})
			if err != nil && !errors.Is(err, ps.ErrDuplicateSubscription) {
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
