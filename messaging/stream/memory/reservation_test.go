package memory

import (
	"bytes"
	"errors"
	"strconv"
	"testing"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

// Stop exactly at the unlock between taking a delivery and copying the
// writable delivery. A replacement consumer can finish before the old copy.
func TestReclaimDuringDeliveryCopy(t *testing.T) {
	for _, size := range []int{4097, 32769} {
		t.Run(strconv.Itoa(size), func(t *testing.T) { reclaimDuringCopy(t, size) })
	}
}

func reclaimDuringCopy(t *testing.T, size int) {
	ctx := t.Context()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)
	open := func() *consumer {
		c, err := s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "jobs", Group: "workers"})
		if err != nil {
			t.Fatal(err)
		}
		return c.(*consumer)
	}
	first, next := open(), open()
	original := bytes.Repeat([]byte{42}, size)
	svc, err := messaging.New(messaging.WithStream(s))
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.Publish(ctx, "jobs", messaging.Message{MessageID: "one", Data: bytes.Clone(original), Headers: map[string]string{"a": "b"}})
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	taken := make([]messaging.ReceivedMessage, 1)
	n := first.take(taken)
	s.mu.Unlock()
	if (size < ownership.WorkerCopySize && n != 1) || (size >= ownership.WorkerCopySize && (n != 0 || taken[0].Ack.(*receipt).pin == nil)) {
		t.Fatal("no reservation")
	}
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}
	newer, err := next.Receive(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	d := newer[0].Delivery
	d.Data[0], d.Headers["a"] = 0, "new"
	if err := newer[0].Ack.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	first.prepare(taken, n, false)
	old := taken[0].Delivery
	if d.Attempt != 2 || old.Headers["a"] != "b" || !bytes.Equal(old.Data, original) || len(old.Data) != cap(old.Data) {
		t.Fatal("reclaimed delivery leaked changes")
	}
	if err := taken[0].Ack.Ack(ctx); !errors.Is(err, messaging.ErrStaleDelivery) {
		t.Fatal(err)
	}
}

func TestSnapshotBudget(t *testing.T) {
	var p snapshots
	for range maxIdleBytes/maxSnapshot + 3 {
		p.release(&original{data: make([]byte, maxSnapshot)})
	}
	if p.idle != maxIdleBytes {
		t.Fatalf("idle bytes %d", p.idle)
	}
	for range maxIdleBytes / maxSnapshot {
		buf := p.reserve(maxSnapshot - 1).data
		if len(buf) != maxSnapshot-1 || cap(buf) != maxSnapshot {
			t.Fatal("wrong size class")
		}
	}
	if p.idle != 0 || p.reserve(maxSnapshot) != nil {
		t.Fatal("reserved the same cache entry twice")
	}
}

func TestLargeBatchSnapshotReuse(t *testing.T) {
	const size = 64 << 10
	ctx := t.Context()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)
	cfg := messaging.ConsumerConfig{Topic: "orders", Group: "g"}
	c, err := s.Subscribe(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := messaging.New(messaging.WithStream(s))
	if err != nil {
		t.Fatal(err)
	}
	for range 17 {
		_, err = svc.Publish(ctx, cfg.Topic, messaging.Message{MessageID: "id", Data: make([]byte, size)})
		if err != nil {
			t.Fatal(err)
		}
	}
	var held []messaging.ReceivedMessage
	for _, want := range []int{8, 8, 1} {
		batch, err := c.Receive(ctx, 128)
		if err != nil || len(batch) != want {
			t.Fatal(len(batch), err)
		}
		held = append(held, batch...)
	}
	for _, m := range held {
		if err := m.Ack.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if s.snapshots.idle != 17*size {
		t.Fatalf("failed to reuse snapshots beyond the first batch: %d", s.snapshots.idle)
	}
}

func TestDeferredReadLifetime(t *testing.T) {
	for _, action := range []string{"retry", "consumer-close", "stream-close", "cancel"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close(ctx)
			svc, err := messaging.New(messaging.WithStream(s))
			if err != nil {
				t.Fatal(err)
			}
			cfg := messaging.ConsumerConfig{Topic: "orders", Group: "g"}
			sub, err := s.Subscribe(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			c := sub.(*consumer)
			data := bytes.Repeat([]byte{42}, maxSnapshot)
			if _, err = svc.Publish(ctx, cfg.Topic, messaging.Message{Data: data}); err != nil {
				t.Fatal(err)
			}
			token := ownership.Token{}
			batch, err := c.ReceiveInto(ctx, 1, nil, true, token)
			if err != nil {
				t.Fatal(err)
			}
			msg := &batch[0]
			src := msg.Ack.(*receipt).pin
			if src == nil || src.refs.Load() != 2 {
				t.Fatal("missing read pin")
			}
			switch action {
			case "retry":
				*msg = c.FinishRead(*msg, true, token)
				msg.Delivery.Data[0] = 0
				if err = msg.Ack.Retry(ctx, 0); err != nil {
					t.Fatal(err)
				}
			case "consumer-close", "cancel":
				if err = c.Close(ctx); err != nil {
					t.Fatal(err)
				}
			case "stream-close":
				if err = s.Close(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if action != "stream-close" {
				next, err := s.Subscribe(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				newer, err := next.Receive(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				if newer[0].Delivery.Attempt != 2 || !bytes.Equal(newer[0].Delivery.Data, data) {
					t.Fatal("modified redelivery")
				}
				if err = newer[0].Ack.Ack(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if action != "retry" {
				if src.refs.Load() != 1 || s.snapshots.idle != 0 {
					t.Fatal("original was released while copying")
				}
				*msg = c.FinishRead(*msg, action != "cancel", token)
				if action != "cancel" && !bytes.Equal(msg.Delivery.Data, data) {
					t.Fatal("corrupt stale delivery")
				}
				if err = msg.Ack.Ack(ctx); !errors.Is(err, messaging.ErrStaleDelivery) {
					t.Fatal(err)
				}
			}
			want := maxSnapshot
			if action == "stream-close" {
				want = 0
			}
			if src.refs.Load() != 0 || s.snapshots.idle != want {
				t.Fatalf("refs=%d idle=%d", src.refs.Load(), s.snapshots.idle)
			}
		})
	}
}

func TestPoolExcludesDirectPublications(t *testing.T) {
	ctx := t.Context()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)
	c, err := s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Publish(ctx, "orders", messaging.Message{MessageID: "direct", Data: make([]byte, maxSnapshot, 1<<20)}); err != nil {
		t.Fatal(err)
	}
	batch, err := c.Receive(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = batch[0].Ack.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if s.snapshots.idle != 0 {
		t.Fatal("pooled caller allocation")
	}
}

func TestOriginalLivesUntilLastGroupReleases(t *testing.T) {
	ctx := t.Context()
	s, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx)
	svc, err := messaging.New(messaging.WithStream(s))
	if err != nil {
		t.Fatal(err)
	}
	open := func(group string) *consumer {
		c, err := s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: group})
		if err != nil {
			t.Fatal(err)
		}
		return c.(*consumer)
	}
	a, b, private := open("a"), open("b"), open("")
	if _, err = svc.Publish(ctx, "orders", messaging.Message{Data: make([]byte, maxSnapshot)}); err != nil {
		t.Fatal(err)
	}
	src := a.group.head.original
	if src == nil || src != b.group.head.original || src != private.group.head.original || src.refs.Load() != 3 {
		t.Fatal("expected one original for three queues")
	}
	batch, err := a.Receive(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = batch[0].Ack.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if err = private.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if src.refs.Load() != 1 || s.snapshots.idle != 0 {
		t.Fatal("reclaimed a queued original")
	}
	batch, err = b.Receive(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = batch[0].Ack.Retry(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if b.group.head.original != src || src.refs.Load() != 1 {
		t.Fatal("retry replaced the original")
	}
	if err = s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if src.refs.Load() != 0 || s.snapshots.idle != 0 {
		t.Fatal("closed stream retained the original")
	}
}
