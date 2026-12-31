package memory

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/internal/ownership"
)

func subscribe(t *testing.T, s *Stream, group string, mode messaging.DeliveryMode) *consumer {
	t.Helper()
	c, err := s.Subscribe(t.Context(), messaging.ConsumerConfig{Topic: "orders", Group: group, DeliveryMode: mode})
	if err != nil {
		t.Fatal(err)
	}
	return c.(*consumer)
}

func TestMixedBatchOwnership(t *testing.T) {
	for _, mode := range []messaging.DeliveryMode{messaging.AtMostOnce, messaging.AtLeastOnce} {
		t.Run([...]string{"AtLeastOnce", "AtMostOnce"}[mode], func(t *testing.T) {
			ctx := t.Context()
			s, err := New()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close(ctx)
			c := subscribe(t, s, "a", mode)
			svc, err := messaging.New(messaging.WithStream(s))
			if err != nil {
				t.Fatal(err)
			}
			publish := func(id string, size int) *byte {
				_, err := svc.Publish(ctx, "orders", messaging.Message{MessageID: id, Data: bytes.Repeat([]byte{1}, size), Headers: map[string]string{"id": id}})
				if err != nil {
					t.Fatal(err)
				}
				return &c.group.tail.Data[0]
			}
			if mode == messaging.AtLeastOnce {
				publish("retry", 4096)
				first, err := c.Receive(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				first[0].Delivery.Data[0] = 7
				if err = first[0].Ack.Retry(ctx, 0); err != nil {
					t.Fatal(err)
				}
			}
			other := subscribe(t, s, "", messaging.AtMostOnce)
			shared := publish("shared", 4096)
			second, err := other.Receive(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			if err = other.Close(ctx); err != nil {
				t.Fatal(err)
			}
			medium := publish("medium", 4097)
			publish("small", 128)
			publish("large", 65536)
			last := publish("last", 1024)
			ids := []string{"shared", "medium", "small", "large", "last"}
			if mode == messaging.AtLeastOnce {
				ids = append([]string{"retry"}, ids...)
			}
			scratch := make([]messaging.ReceivedMessage, 0, len(ids))
			token := ownership.Token{}
			batch, err := c.ReceiveInto(ctx, len(ids), scratch, mode == messaging.AtLeastOnce, token)
			if err != nil || len(batch) != len(ids) || &batch[0] != &scratch[:1][0] {
				t.Fatalf("batch length %d, err %v", len(batch), err)
			}
			for i, m := range batch {
				if mode == messaging.AtLeastOnce && len(m.Delivery.Data) >= ownership.WorkerCopySize {
					m = c.FinishRead(m, true, token)
				}
				d := m.Delivery
				if d.MessageID != ids[i] || d.Headers["id"] != ids[i] || d.Data[0] != 1 {
					t.Fatalf("corrupt delivery at %d", i)
				}
				switch d.MessageID {
				case "shared":
					if &d.Data[0] == shared {
						t.Fatal("shared delivery was transferred")
					}
				case "medium":
					if &d.Data[0] != medium {
						t.Fatal("lost exclusive delivery after shared message")
					}
				case "last":
					if &d.Data[0] != last {
						t.Fatal("lost exclusive delivery after large message")
					}
				}
				d.Data[0] = 9
				d.Headers["id"] = "changed"
				if mode == messaging.AtMostOnce {
					if m.Ack != nil {
						t.Fatal("internal marker escaped")
					}
				} else if err := m.Ack.Retry(ctx, 0); err != nil {
					t.Fatal(err)
				}
			}
			if d := second[0].Delivery; d.Headers["id"] != "shared" || d.Data[0] != 1 {
				t.Fatal("shared data changed")
			}
			if mode == messaging.AtLeastOnce {
				next, err := c.Receive(ctx, len(ids))
				if err != nil || len(next) != len(ids) {
					t.Fatal(len(next), err)
				}
				for i, m := range next {
					if m.Delivery.Data[0] != 1 || m.Delivery.Headers["id"] != ids[i] || m.Delivery.Attempt != batch[i].Delivery.Attempt+1 {
						t.Fatal("retry changed")
					}
					if err := batch[i].Ack.Ack(ctx); !errors.Is(err, messaging.ErrAlreadySettled) {
						t.Fatal(err)
					}
					if err := m.Ack.Ack(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestSnapshotClassCompetition(t *testing.T) {
	for _, size := range []int{minSnapshot, maxSnapshot} {
		var p snapshots
		for range maxIdleBytes / size {
			p.release(&original{data: make([]byte, size-1, size)})
		}
		incoming := maxSnapshot
		if size == maxSnapshot {
			incoming = minSnapshot
		}
		p.release(&original{data: make([]byte, incoming)})
		if p.idle != maxIdleBytes-max(size, incoming)+incoming || p.reserve(incoming) == nil {
			t.Fatalf("starved %d-byte class", incoming)
		}
		for _, free := range p.free {
			for _, buf := range free[len(free):cap(free)] {
				if buf != nil {
					t.Fatal("evicted buffer is still reachable")
				}
			}
		}
		for range 3 {
			for n := minSnapshot; n <= maxSnapshot; n *= 2 {
				p.release(&original{data: make([]byte, n)})
			}
		}
		total := 0
		for i, free := range p.free {
			for _, buf := range free {
				if cap(buf.data) != minSnapshot<<i {
					t.Fatal("incorrect bucket")
				}
				total += cap(buf.data)
			}
		}
		if total > maxIdleBytes || total != p.idle {
			t.Fatal(total, p.idle)
		}
	}
}

func TestSnapshotBoundaries(t *testing.T) {
	for _, size := range []int{1023, 1024, 1025, 32767, 32768, 32769, 65535, 65536, 65537, 131071, 131072, 131073, 262143, 262144, 262145} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			s, err := New()
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			defer s.Close(ctx)
			svc, err := messaging.New(messaging.WithStream(s))
			if err != nil {
				t.Fatal(err)
			}
			c := subscribe(t, s, "workers", messaging.AtLeastOnce)
			for range 2 {
				_, err = svc.Publish(ctx, "orders", messaging.Message{Data: make([]byte, size)})
				if err != nil {
					t.Fatal(err)
				}
				batch, err := c.Receive(ctx, 1)
				if err != nil {
					t.Fatal(err)
				}
				if err = batch[0].Ack.Ack(ctx); err != nil {
					t.Fatal(err)
				}
				want := 0
				if size >= 1024 && size <= 262144 {
					want = 1024
					for want < size {
						want *= 2
					}
				}
				if got := cacheState(s); got.idle != want || (got.timer == nil) != (want == 0) {
					t.Fatalf("cached %d, want %d", got.idle, want)
				}
			}
		})
	}
}

func cacheState(s *Stream) snapshots {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshots
}

func checkEmptyCache(t *testing.T, s *Stream) {
	t.Helper()
	state := cacheState(s)
	if state.timer != nil || state.idle != 0 {
		t.Fatal("cache or timer retained")
	}
	for _, list := range state.free {
		if list != nil {
			t.Fatal("idle slice retained")
		}
	}
}

func TestIdleSnapshotReclamation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New()
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		defer s.Close(ctx)
		svc, err := messaging.New(messaging.WithStream(s))
		if err != nil {
			t.Fatal(err)
		}
		c := subscribe(t, s, "workers", messaging.AtLeastOnce)
		send := func(size int) {
			if _, err := svc.Publish(ctx, "orders", messaging.Message{Data: bytes.Repeat([]byte{42}, size)}); err != nil {
				t.Fatal(err)
			}
		}
		get := func() messaging.ReceivedMessage {
			batch, err := c.Receive(ctx, 1)
			if err != nil {
				t.Fatal(err)
			}
			if batch[0].Delivery.Data[0] != 42 {
				t.Fatal("original changed")
			}
			return batch[0]
		}
		ack := func(m messaging.ReceivedMessage) {
			if err := m.Ack.Ack(ctx); err != nil {
				t.Fatal(err)
			}
		}
		checkEmptyCache(t, s)
		send(maxSnapshot)
		pending := get()
		pending.Delivery.Data[0] = 7
		send(minSnapshot)
		held := get()
		ack(held)
		held.Delivery.Data[0] = 9
		first := cacheState(s).timer
		time.Sleep(30 * time.Second)
		send(minSnapshot)
		ack(get())
		send(65536)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if got := cacheState(s); first == nil || first != got.timer || got.idle != minSnapshot {
			t.Fatal("active cache expired or created a second timer")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		checkEmptyCache(t, s)
		if pending.Delivery.Data[0] != 7 || held.Delivery.Data[0] != 9 {
			t.Fatal("recycled consumer memory")
		}
		if err := pending.Ack.Retry(ctx, 0); err != nil {
			t.Fatal(err)
		}
		ack(get())
		ack(get())
		if got := cacheState(s); got.timer == nil || got.timer == first || got.idle != 65536+maxSnapshot {
			t.Fatal("failed to restart cache")
		}
		if err := s.Close(ctx); err != nil {
			t.Fatal(err)
		}
		checkEmptyCache(t, s)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		checkEmptyCache(t, s)
	})
}

func TestManyIdleStreamsClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var streams []*Stream
		for i := range 48 {
			s, err := New()
			if err != nil {
				t.Fatal(err)
			}
			streams = append(streams, s)
			s.mu.Lock()
			s.cache(&original{data: make([]byte, minSnapshot)})
			s.mu.Unlock()
			if i%3 == 0 {
				time.AfterFunc(time.Minute, func() { s.Close(context.Background()) })
			}
			if i%3 == 1 {
				s.Close(t.Context())
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		for _, s := range streams {
			checkEmptyCache(t, s)
			s.Close(t.Context())
		}
	})
}

// A late reader can be the last owner after its consumer closes. Return
// its buffer to a full cache as the idle timer fires and the stream closes.
func TestLastReaderDuringCacheClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		s, err := New()
		if err != nil {
			t.Fatal(err)
		}
		c := subscribe(t, s, "", messaging.AtLeastOnce)
		svc, err := messaging.New(messaging.WithStream(s))
		if err != nil {
			t.Fatal(err)
		}
		data := bytes.Repeat([]byte{42}, ownership.WorkerCopySize)
		if _, err := svc.Publish(ctx, "orders", messaging.Message{Data: data}); err != nil {
			t.Fatal(err)
		}
		token := ownership.Token{}
		batch, err := c.ReceiveInto(ctx, 1, nil, true, token)
		if err != nil {
			t.Fatal(err)
		}
		src := batch[0].Ack.(*receipt).pin
		if err := c.Close(ctx); err != nil {
			t.Fatal(err)
		}
		if src == nil || src.refs.Load() != 1 {
			t.Fatal("expected only the deferred reader to own the original")
		}
		s.mu.Lock()
		for range maxIdleBytes / maxSnapshot {
			s.cache(&original{data: make([]byte, maxSnapshot)})
		}
		s.mu.Unlock()
		time.AfterFunc(idleCheck, func() { s.Close(ctx) })
		time.AfterFunc(idleCheck, func() {
			m := c.FinishRead(batch[0], true, token)
			if !bytes.Equal(m.Delivery.Data, data) {
				t.Error("close corrupted the outstanding read")
			}
		})
		time.Sleep(idleCheck)
		synctest.Wait()
		if got := src.refs.Load(); got != 0 {
			t.Fatalf("outstanding references: %d", got)
		}
		checkEmptyCache(t, s)
	})
}
