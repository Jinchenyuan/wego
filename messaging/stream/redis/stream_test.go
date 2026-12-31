package redisstream

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/streamtest"
	"github.com/redis/go-redis/v9"
)

func check(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func TestStreamKeyNamespace(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	defer client.Close()
	for _, tc := range []struct {
		opts []Option
		want string
	}{
		{nil, "wego:messaging:v1:{b3JkZXJz}:stream"},
		{[]Option{WithPrefix("tenant:events")}, "tenant:events:{b3JkZXJz}:stream"},
	} {
		s, err := New(client, tc.opts...)
		check(t, err, nil)
		if got := s.key("orders"); got != tc.want {
			t.Errorf("stream key = %q, want %q", got, tc.want)
		}
	}
}

func TestValidation(t *testing.T) {
	var typedNil *redis.Client
	for _, client := range []redis.UniversalClient{nil, typedNil} {
		_, err := New(client)
		check(t, err, messaging.ErrInvalidOption)
	}
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	defer client.Close()
	for _, opt := range []Option{nil, WithPrefix(" "), WithPrefix("{bad}"), WithBlock(0),
		WithIdleTimeout(-1), WithClaimInterval(time.Microsecond), WithStartPosition(7)} {
		_, err := New(client, opt)
		check(t, err, messaging.ErrInvalidOption)
	}
	s, err := New(client)
	check(t, err, nil)
	if s.Capabilities() != (messaging.Capabilities{Durable: true, ConsumerGroups: true, AtLeastOnce: true, AtMostOnce: true,
		DelayedRetry: true, DeadLetter: true, LeaseExtension: true}) {
		t.Fatal(s.Capabilities())
	}
	ctx := t.Context()
	_, err = s.Publish(ctx, "", event("1"))
	check(t, err, messaging.ErrInvalidTopic)
	for _, m := range []messaging.Message{event(""), event(" "), {MessageID: "id"}, {MessageID: "id", Type: "event", Headers: map[string]string{"invalid": string([]byte{255})}}} {
		_, err = s.Publish(ctx, "orders", m)
		check(t, err, messaging.ErrInvalidMessage)
	}
	_, err = s.Subscribe(ctx, messaging.ConsumerConfig{})
	check(t, err, messaging.ErrInvalidTopic)
	_, err = s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", DeliveryMode: 42})
	check(t, err, messaging.ErrInvalidDeliveryMode)
	_, err = s.TrimBefore(ctx, " ", time.Now())
	check(t, err, messaging.ErrInvalidTopic)
	n, err := s.TrimBefore(ctx, "orders", time.Time{})
	check(t, err, nil)
	if n != 0 {
		t.Fatal(n)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	check(t, s.Ping(cancelled), context.Canceled)
	_, err = s.Publish(cancelled, "orders", event("1"))
	check(t, err, context.Canceled)
	_, err = s.Subscribe(cancelled, messaging.ConsumerConfig{Topic: "orders"})
	check(t, err, context.Canceled)
	_, err = s.TrimBefore(cancelled, "orders", time.Now())
	check(t, err, context.Canceled)
}

func event(id string) messaging.Message {
	return messaging.Message{MessageID: id, Type: "created", Key: "same", Data: []byte{255, 0, 128, 65}, Headers: map[string]string{"名字": "张三"}}
}

func testClient(t *testing.T, protocol int) *redis.Client {
	t.Helper()
	addr := os.Getenv("WEGO_REDIS_ADDR")
	if addr == "" {
		t.Skip("set WEGO_REDIS_ADDR to enable Redis integration tests")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, Protocol: protocol})
	t.Cleanup(func() { client.Close() })
	return client
}

func testStream(t *testing.T, opts ...Option) *Stream {
	t.Helper()
	client := testClient(t, 3)
	prefix := "wego:test:" + rand.Text()
	s, err := New(client, append([]Option{WithPrefix(prefix), WithBlock(20 * time.Millisecond)}, opts...)...)
	check(t, err, nil)
	check(t, s.Ping(t.Context()), nil)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var keys []string
		scan := client.Scan(ctx, 0, prefix+":*", 100).Iterator()
		for scan.Next(ctx) {
			keys = append(keys, scan.Val())
		}
		check(t, scan.Err(), nil)
		if len(keys) > 0 {
			check(t, client.Del(ctx, keys...).Err(), nil)
		}
	})
	return s
}

func TestContract(t *testing.T) {
	streamtest.Run(t, func(t *testing.T) messaging.Stream { return testStream(t) })
}

func send(t *testing.T, s *Stream, id string) {
	t.Helper()
	got, err := s.Publish(t.Context(), " Orders ", event(id))
	check(t, err, nil)
	if got != id {
		t.Fatalf("id=%s want=%s", got, id)
	}
}

func open(t *testing.T, s *Stream, group string) messaging.Consumer {
	t.Helper()
	c, err := s.Subscribe(t.Context(), messaging.ConsumerConfig{Topic: " Orders ", Group: group, Consumer: " Worker "})
	check(t, err, nil)
	t.Cleanup(func() { check(t, c.Close(context.Background()), nil) })
	return c
}

func take(t *testing.T, c messaging.Consumer, id string, attempt int) messaging.ReceivedMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	b, err := c.Receive(ctx, 1)
	check(t, err, nil)
	if len(b) != 1 {
		t.Fatalf("batch=%v", b)
	}
	d := b[0].Delivery
	if !reflect.DeepEqual(d.Message, event(id)) || d.Attempt != attempt || d.EntryID == "" || d.Topic != "orders" || d.Consumer != "Worker" {
		t.Fatalf("got %+v, want %s attempt %d", d, id, attempt)
	}
	return b[0]
}

func TestStartPositionAndMode(t *testing.T) {
	s := testStream(t)
	// Simulate another application using RESP2 and a separate connection pool.
	other, err := New(testClient(t, 2), WithPrefix(s.opts.prefix), WithStartPosition(StartLatest))
	check(t, err, nil)
	ctx := t.Context()
	send(t, s, "before")
	group := open(t, s, " Billing ")
	latest := open(t, other, "new")
	private := open(t, s, "")
	send(t, s, "after")
	check(t, take(t, group, "before", 1).Ack.Ack(ctx), nil)
	check(t, group.Close(ctx), nil)
	_, err = other.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "billing", DeliveryMode: messaging.AtMostOnce})
	check(t, err, messaging.ErrInvalidDeliveryMode)
	continued := open(t, other, "billing")
	for _, c := range []messaging.Consumer{latest, private, continued} {
		check(t, take(t, c, "after", 1).Ack.Ack(ctx), nil)
	}
	check(t, private.Close(ctx), nil)
	groups, err := s.client.XInfoGroups(ctx, s.key("orders")).Result()
	check(t, err, nil)
	if len(groups) != 2 {
		t.Fatalf("temporary group leaked: %v", groups)
	}
}

func TestRecoveryAndStaleOwner(t *testing.T) {
	s := testStream(t, WithIdleTimeout(80*time.Millisecond), WithClaimInterval(10*time.Millisecond))
	old := open(t, s, "g")
	send(t, s, "lost")
	first := take(t, old, "lost", 1)
	ctx := t.Context()
	other, err := New(testClient(t, 2), WithPrefix(s.opts.prefix), WithIdleTimeout(80*time.Millisecond), WithClaimInterval(10*time.Millisecond))
	check(t, err, nil)
	replacement := open(t, other, "g")
	second := take(t, replacement, "lost", 2)
	check(t, first.Ack.Ack(ctx), messaging.ErrStaleDelivery)
	check(t, first.Ack.Retry(ctx, 0), messaging.ErrStaleDelivery)
	if first.Delivery.EntryID != second.Delivery.EntryID || !first.Delivery.PublishedAt.Equal(second.Delivery.PublishedAt) {
		t.Fatal("recovery changed identity")
	}
	// The same owner may claim the entry again, invalidating its prior handle.
	third := take(t, replacement, "lost", 3)
	check(t, second.Ack.Ack(ctx), messaging.ErrStaleDelivery)
	check(t, third.Ack.Ack(ctx), nil)
	check(t, third.Ack.Ack(ctx), messaging.ErrAlreadySettled)
	send(t, s, "closed")
	m := take(t, old, "closed", 1)
	check(t, old.Close(ctx), nil)
	check(t, m.Ack.Ack(ctx), messaging.ErrStaleDelivery)
	check(t, take(t, replacement, "closed", 2).Ack.Ack(ctx), nil)
}

func TestTrimBefore(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	trim := func(want int64) {
		t.Helper()
		got, err := s.TrimBefore(ctx, " ORDERS ", time.Now().Add(time.Hour))
		check(t, err, nil)
		if got != want {
			t.Fatalf("trimmed %d, want %d", got, want)
		}
	}
	trim(0)
	for _, id := range []string{"one", "two", "three"} {
		send(t, s, id)
	}
	trim(0) // no groups
	fast := open(t, s, "fast")
	slow := open(t, s, "slow")
	for _, id := range []string{"one", "two", "three"} {
		check(t, take(t, fast, id, 1).Ack.Ack(ctx), nil)
	}
	trim(0) // slow group has not read anything
	check(t, take(t, slow, "one", 1).Ack.Ack(ctx), nil)
	check(t, slow.Close(ctx), nil)
	trim(1) // preserve an offline group's unread messages
	slow = open(t, s, "slow")
	pending := take(t, slow, "two", 1)
	check(t, take(t, slow, "three", 1).Ack.Ack(ctx), nil)
	trim(0)
	check(t, pending.Ack.Retry(ctx, 0), nil)
	trim(0)
	check(t, take(t, slow, "two", 2).Ack.Ack(ctx), nil)
	trim(2)
}

func TestGroupStats(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c := open(t, s, " G ")
	open(t, s, "other")
	for _, id := range []string{"one", "two", "three", "four"} {
		send(t, s, id)
	}
	check(t, take(t, c, "one", 1).Ack.Retry(ctx, time.Hour), nil)
	check(t, take(t, c, "two", 1).Ack.DeadLetter(ctx, "failed"), nil)
	take(t, c, "three", 1)
	for group, want := range map[string]messaging.GroupStats{
		" G ":   {Lag: 1, Pending: 2, Delayed: 1, DeadLetters: 1},
		"other": {Lag: 4},
	} {
		got, err := s.GroupStats(ctx, " Orders ", group)
		check(t, err, nil)
		if got != want {
			t.Errorf("%s got %+v, want %+v", group, got, want)
		}
	}
	for _, group := range []string{"", "missing"} {
		_, err := s.GroupStats(ctx, "orders", group)
		check(t, err, messaging.ErrGroupNotFound)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := s.GroupStats(canceled, "orders", "g")
	check(t, err, context.Canceled)
}

type statsObserver chan messaging.Event

func (ch statsObserver) Observe(e messaging.Event) {
	if e.Kind == messaging.EventGroupStats {
		select {
		case ch <- e:
		default:
		}
	}
}

func TestStatsFailureDoesNotStopDelivery(t *testing.T) {
	s := testStream(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Make the optional XLEN fail in this test's private namespace.
	key := deadLetterKey(s.key("orders"), "g")
	check(t, s.client.Set(ctx, key, "wrong type", 0).Err(), nil)
	events := make(statsObserver, 8)
	svc, err := messaging.New(messaging.WithStream(s), messaging.WithObserver(events), messaging.WithGroupStats(20*time.Millisecond))
	check(t, err, nil)
	handled := make(chan struct{}, 1)
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
		handled <- struct{}{}
		return nil
	})})
	check(t, svc.Start(ctx), nil)
	defer svc.Stop(context.Background())
	select {
	case e := <-events:
		if e.Err == nil {
			t.Fatal("expected collection failure")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	send(t, s, "one")
	select {
	case <-handled:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	check(t, s.client.Del(ctx, key).Err(), nil)
	for {
		select {
		case e := <-events:
			if e.Err == nil && e.Stats.Pending == 0 {
				check(t, svc.Stop(ctx), nil)
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestMixedFieldLayouts(t *testing.T) {
	s := testStream(t)
	c := open(t, s, "g")
	ctx := t.Context()
	_, err := s.Publish(ctx, "orders", messaging.Message{MessageID: "nil", Type: "created"})
	check(t, err, nil)
	err = s.client.XAdd(ctx, &redis.XAddArgs{Stream: s.key("orders"), Values: []any{
		"published", time.Now().UnixNano(), "headers", "{}", "key", "k", "type", "created",
		"data", "x", "id", "empty",
	}}).Err()
	check(t, err, nil)
	msgs, err := c.Receive(ctx, 2)
	check(t, err, nil)
	if len(msgs) != 2 || msgs[0].Delivery.MessageID != "nil" || msgs[0].Delivery.Headers != nil {
		t.Fatal(msgs)
	}
	d := msgs[1].Delivery
	if d.MessageID != "empty" || d.Headers == nil || len(d.Headers) != 0 || string(d.Data) != "x" || d.Key != "k" {
		t.Fatal(d)
	}
	for _, m := range msgs {
		check(t, m.Ack.Ack(ctx), nil)
	}
}

func TestLargePayloadReadKeepsRetryPriority(t *testing.T) {
	s := testStream(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	c := open(t, s, "g")
	_, err := s.Publish(ctx, "orders", messaging.Message{MessageID: "large", Data: make([]byte, 64<<10)})
	check(t, err, nil)
	send(t, s, "next")
	for attempt := 1; attempt <= 2; attempt++ {
		batch, err := c.Receive(ctx, 1)
		check(t, err, nil)
		if len(batch) != 1 || batch[0].Delivery.MessageID != "large" || batch[0].Delivery.Attempt != attempt ||
			len(batch[0].Delivery.Data) != 64<<10 || !c.(*consumer).directRead {
			t.Fatalf("expected large message on attempt %d", attempt)
		}
		if attempt == 1 {
			check(t, batch[0].Ack.Retry(ctx, 0), nil)
		} else {
			check(t, batch[0].Ack.Ack(ctx), nil)
		}
	}
	check(t, take(t, c, "next", 1).Ack.Ack(ctx), nil)
	if c.(*consumer).directRead {
		t.Fatal("small message did not restore compact reads")
	}
}

type retainingClient struct {
	redis.UniversalClient
	args *redis.XAddArgs
	err  error
}

func (c *retainingClient) XAdd(_ context.Context, args *redis.XAddArgs) *redis.StringCmd {
	c.args = args
	return redis.NewStringResult("1-0", c.err)
}

func TestPublishRetainedRedisArguments(t *testing.T) {
	for _, failure := range []error{nil, context.DeadlineExceeded} {
		client := &retainingClient{err: failure}
		stream, err := New(client)
		check(t, err, nil)
		svc, err := messaging.New(messaging.WithStream(stream))
		check(t, err, nil)
		msg := messaging.Message{MessageID: "one", Data: []byte("original"), Headers: map[string]string{"h": "value"}}
		_, err = svc.Publish(t.Context(), "orders", msg)
		check(t, err, failure)
		msg.Data[0] = 'x'
		msg.Headers["h"] = "modified"
		values := client.args.Values.([]any)
		fields := make(map[string]any)
		for i := 0; i < len(values); i += 2 {
			fields[values[i].(string)] = values[i+1]
		}
		if string(fields["data"].([]byte)) != "original" || string(fields["headers"].([]byte)) != "{\"h\":\"value\"}" {
			t.Fatal("client kept an alias to the caller's message")
		}
	}
}

// The optimized XADD must remain a StringCmd, keep the original context,
// and detach even on a failed write if the client hook keeps the command.
func TestPublishCommandHook(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, "trace")
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", MaxRetries: -1})
	defer client.Close()
	var held *redis.StringCmd
	client.AddHook(faultHook{process: func(redis.ProcessHook) redis.ProcessHook {
		return func(call context.Context, cmd redis.Cmder) error {
			if call.Value(key{}) != "trace" || cmd.Name() != "xadd" {
				t.Errorf("unexpected publish context or command %q", cmd.Name())
			}
			held = cmd.(*redis.StringCmd)
			return context.DeadlineExceeded
		}
	}})
	s, err := New(client)
	check(t, err, nil)
	svc, err := messaging.New(messaging.WithStream(s))
	check(t, err, nil)
	msg := event("one")
	id, err := svc.Publish(ctx, " Orders ", msg)
	check(t, err, context.DeadlineExceeded)
	if held == nil || id != "" {
		t.Fatalf("hook called=%t, returned id=%q", held != nil, id)
	}
	msg.Data[0] = 0
	msg.Headers["名字"] = "modified"
	want := []any{"xadd", s.key("orders"), "*", "id", "one", "key", "same", "type", "created",
		"data", event("one").Data, "headers", []byte(`{"名字":"张三"}`), "published"}
	args := held.Args()
	if len(args) != len(want)+1 || !reflect.DeepEqual(args[:len(want)], want) {
		t.Fatalf("unexpected XADD arguments: %v", args)
	}
	if ns, ok := args[len(want)].(int64); !ok || ns <= 0 {
		t.Fatal("invalid publish timestamp")
	}
}

func TestEmptyHeaderRoundTrip(t *testing.T) {
	s := testStream(t)
	ctx := t.Context()
	c := open(t, s, "g")
	for _, headers := range []map[string]string{nil, {}} {
		msg := event("one")
		msg.Headers = headers
		_, err := s.Publish(ctx, "orders", msg)
		check(t, err, nil)
		for attempt := 1; attempt <= 2; attempt++ {
			batch, err := c.Receive(ctx, 1)
			check(t, err, nil)
			m := batch[0]
			if m.Delivery.Attempt != attempt || !reflect.DeepEqual(m.Delivery.Headers, headers) {
				t.Fatalf("attempt %d: headers %#v, want %#v", m.Delivery.Attempt, m.Delivery.Headers, headers)
			}
			if attempt == 1 {
				if m.Delivery.Headers != nil {
					m.Delivery.Headers["modified"] = "true"
				}
				check(t, m.Ack.Retry(ctx, 0), nil)
			} else {
				check(t, m.Ack.Ack(ctx), nil)
			}
		}
	}
}
