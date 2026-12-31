package redisstream

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

func ackAsync(ctx context.Context, m messaging.ReceivedMessage) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.Ack.Ack(ctx) }()
	return done
}

func ackResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatal("Ack blocked")
		return nil
	}
}

func waitQueued(t *testing.T, c *consumer, n int) {
	t.Helper()
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		c.acks.mu.Lock()
		ok := c.acks.pending != nil && c.acks.pending.n == n
		c.acks.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %d queued acknowledgements", n)
}

// A non-comparable context must be safe and keep its own client hook values.
type sliceContext struct {
	context.Context
	data []byte
}

func TestAckCoalescing(t *testing.T) {
	for _, mode := range []string{"ok", "stale owner", "stale attempt", "wrong type", "disconnect", "lost reply", "cancel", "close", "other context"} {
		t.Run(mode, func(t *testing.T) {
			s := testStream(t)
			c := open(t, s, "g").(*consumer)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			for _, id := range []string{"a", "b", "c"} {
				send(t, s, id)
			}
			first, second, third := take(t, c, "a", 1), take(t, c, "b", 1), take(t, c, "c", 1)
			check(t, ackEntries.Load(ctx, s.client).Err(), nil)
			check(t, settleEntry.Load(ctx, s.client).Err(), nil)
			// Hold a successful single reply. Other calls now overlap with
			// it deterministically, without sleeping to form a batch.
			entered, hold := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(hold) })
			defer release()
			var singles, batches atomic.Int32
			s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
				return func(ctx context.Context, cmd redis.Cmder) error {
					if cmd.Name() != "evalsha" {
						return next(ctx, cmd)
					}
					switch cmd.Args()[1] {
					case settleEntry.Hash():
						err := next(ctx, cmd)
						if singles.Add(1) == 1 {
							close(entered)
							<-hold
						}
						return err
					case ackEntries.Hash():
						batches.Add(1)
						if mode == "disconnect" {
							return io.ErrUnexpectedEOF
						}
						err := next(ctx, cmd)
						if err == nil && mode == "lost reply" {
							return io.ErrUnexpectedEOF
						}
						return err
					default:
						return next(ctx, cmd)
					}
				}
			}})
			one := ackAsync(ctx, first)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("first Ack waited for a batch")
			}
			if mode == "other context" {
				check(t, ackResult(t, ackAsync(sliceContext{ctx, []byte{1}}, second)), nil)
				check(t, ackResult(t, ackAsync(t.Context(), third)), nil)
				release()
				check(t, ackResult(t, one), nil)
				if singles.Load() != 3 || batches.Load() != 0 {
					t.Fatal("merged distinct contexts")
				}
				return
			}

			two := ackAsync(ctx, second)
			three := ackAsync(ctx, third)
			waitQueued(t, c, 2)
			var wantTwo, wantThree error
			var pending int64
			switch mode {
			case "stale owner", "stale attempt":
				owner, attempt := c.owner, 2
				if mode == "stale owner" {
					owner, attempt = "other", 1
				}
				check(t, s.client.Do(ctx, "XCLAIM", c.key, c.group, owner, 0, second.Delivery.EntryID, "RETRYCOUNT", attempt, "JUSTID").Err(), nil)
				wantTwo, pending = messaging.ErrStaleDelivery, 1
			case "wrong type":
				check(t, s.client.Set(ctx, c.keys[2], "invalid", 0).Err(), nil)
				pending = 2
			case "disconnect", "lost reply":
				wantTwo, wantThree = io.ErrUnexpectedEOF, io.ErrUnexpectedEOF
				if mode == "disconnect" {
					pending = 2
				}
			case "cancel", "close":
				if mode == "cancel" {
					cancel()
					wantTwo = context.Canceled
				} else {
					check(t, c.Close(ctx), nil)
					wantTwo = messaging.ErrStaleDelivery
				}
				check(t, ackResult(t, two), wantTwo)
				check(t, ackResult(t, three), wantTwo)
				release()
				check(t, ackResult(t, one), nil)
				if batches.Load() != 0 {
					t.Fatal("issued a cancelled batch")
				}
				return
			}
			release()
			check(t, ackResult(t, one), nil)
			gotTwo, gotThree := ackResult(t, two), ackResult(t, three)
			if mode == "wrong type" {
				for _, err := range []error{gotTwo, gotThree} {
					if err == nil || !strings.Contains(err.Error(), "WRONGTYPE") {
						t.Fatal(err)
					}
				}
			} else {
				check(t, gotTwo, wantTwo)
				check(t, gotThree, wantThree)
			}
			if singles.Load() != 1 || batches.Load() != 1 {
				t.Fatalf("single %d batch %d", singles.Load(), batches.Load())
			}
			p, err := s.client.XPending(ctx, c.key, c.group).Result()
			check(t, err, nil)
			if p.Count != pending {
				t.Fatalf("pending=%d want=%d", p.Count, pending)
			}
			if mode == "ok" || errors.Is(wantTwo, messaging.ErrStaleDelivery) {
				check(t, third.Ack.Retry(ctx, 0), messaging.ErrAlreadySettled)
			}
		})
	}
}

// Capture all acknowledgements until at least one full batch is in flight.
// This also verifies that issuing a second batch never waits for the first
// to finish when a high-concurrency reader drains a backlog.
func TestConcurrentAckBoundAndLeases(t *testing.T) {
	s := testStream(t)
	c := open(t, s, "g").(*consumer)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const count = 128
	for i := range count {
		send(t, s, strconv.Itoa(i))
	}
	batch, err := c.Receive(ctx, count)
	check(t, err, nil)
	if len(batch) != count {
		t.Fatal(len(batch))
	}
	for _, m := range batch {
		check(t, m.Ack.(messaging.LeaseExtender).Extend(ctx, time.Minute), nil)
	}
	check(t, ackEntries.Load(ctx, s.client).Err(), nil)
	check(t, settleEntry.Load(ctx, s.client).Err(), nil)
	seen := make(chan int, count)
	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	defer release()
	s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			if cmd.Name() == "evalsha" {
				switch cmd.Args()[1] {
				case ackEntries.Hash():
					// EVALSHA, SHA, 2, stream, leases, group, owner, pairs.
					seen <- (len(cmd.Args()) - 7) / 2
				case settleEntry.Hash():
					seen <- 1
				default:
					return next(ctx, cmd)
				}
				select {
				case <-hold:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return next(ctx, cmd)
		}
	}})
	results := make([]<-chan error, count)
	for i, m := range batch {
		results[i] = ackAsync(ctx, m)
	}
	for {
		select {
		case n := <-seen:
			if n < 1 || n > maxAcks {
				t.Fatal("invalid batch size", n)
			}
			if n == maxAcks {
				release()
				goto drain
			}
		case <-ctx.Done():
			t.Fatal("never reached a full batch")
		}
	}
drain:
	for _, ch := range results {
		check(t, ackResult(t, ch), nil)
	}
	n, err := s.client.HLen(ctx, c.keys[2]).Result()
	check(t, err, nil)
	p, err := s.client.XPending(ctx, c.key, c.group).Result()
	check(t, err, nil)
	if n != 0 || p.Count != 0 {
		t.Fatal("leases or pending entries remained", n, p.Count)
	}
}

func TestLastAckFlushesPartialBatch(t *testing.T) {
	s := testStream(t)
	c := open(t, s, "g").(*consumer)
	ctx := t.Context()
	for _, id := range []string{"one", "two", "three"} {
		send(t, s, id)
	}
	batch, err := c.Receive(ctx, 3)
	check(t, err, nil)
	if len(batch) != 3 {
		t.Fatal(len(batch))
	}
	// Simulate a command in flight that cannot wake the queued batch.
	c.acks.active, c.acks.ctx = 1, ctx
	first := ackAsync(ctx, batch[0])
	waitQueued(t, c, 1)
	second := ackAsync(ctx, batch[1])
	waitQueued(t, c, 2)
	third := ackAsync(ctx, batch[2])
	for _, done := range []<-chan error{first, second, third} {
		check(t, ackResult(t, done), nil)
	}
	c.acks.complete()
}

// The previous batch can be canceled just as a newer batch starts to
// accumulate. Its leader must not dispatch the newer batch prematurely.
func TestAckFlushOnlyCurrentBatch(t *testing.T) {
	old := &ackBatch{start: make(chan struct{})}
	next := &ackBatch{start: make(chan struct{})}
	q := ackQueue{pending: old, ctx: t.Context()}
	q.dispatch()
	q.pending = next
	q.flush(old)
	if q.pending != next || q.active != 1 {
		t.Fatal("late cancellation flushed another batch")
	}
	q.flush(next)
	if q.pending != nil || q.active != 2 {
		t.Fatal("canceled batch was left waiting for previous I/O")
	}
	q.complete()
	q.complete()
	if q.active != 0 || q.ctx != nil {
		t.Fatal("queue did not drain")
	}
}
