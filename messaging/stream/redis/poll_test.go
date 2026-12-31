package redisstream

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func emptyScan(t *testing.T, c *consumer) {
	t.Helper()
	batch, err := c.recoverPending(t.Context(), 1)
	check(t, err, nil)
	if len(batch) != 0 {
		t.Fatal(batch)
	}
}

func TestPeerRetryPriorityAfterEmptyScan(t *testing.T) {
	s := testStream(t)
	peer, err := New(testClient(t, 2), WithPrefix(s.opts.prefix))
	check(t, err, nil)
	a := open(t, peer, "g")
	b := open(t, s, "g").(*consumer)
	send(t, s, "retry")
	msg := take(t, a, "retry", 1)
	emptyScan(t, b)
	if !b.privateUntil.IsZero() {
		t.Fatal("named group cached a recovery check")
	}
	check(t, msg.Ack.Retry(t.Context(), 0), nil)
	send(t, s, "fresh")
	check(t, take(t, b, "retry", 2).Ack.Ack(t.Context()), nil)
	check(t, take(t, b, "fresh", 1).Ack.Ack(t.Context()), nil)
}

func TestPrivateRecovery(t *testing.T) {
	for _, scenario := range []string{"immediate", "delayed", "lost reply", "failed read"} {
		t.Run(scenario, func(t *testing.T) {
			s := testStream(t)
			c := open(t, s, "").(*consumer)
			send(t, s, "retry")
			msg := take(t, c, "retry", 1)
			emptyScan(t, c)
			if c.privateUntil.IsZero() || c.privateUntil.After(c.nextScan) {
				t.Fatal("missing or unbounded private fast path")
			}
			// Keep this check live independently of scheduler delays.
			c.privateUntil = time.Now().Add(time.Hour)
			if c.needsRecovery() {
				t.Fatal("unexpected recovery after empty scan")
			}
			if scenario == "lost reply" || scenario == "failed read" {
				s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
					return func(ctx context.Context, cmd redis.Cmder) error {
						if scenario == "failed read" && cmd.Name() == "xreadgroup" {
							return io.ErrUnexpectedEOF
						}
						err := next(ctx, cmd)
						args := cmd.Args()
						if scenario == "lost reply" && err == nil && len(args) > 11 && args[11] == "retry" {
							return io.ErrUnexpectedEOF
						}
						return err
					}
				}})
			}
			if scenario == "failed read" {
				_, err := c.Receive(t.Context(), 1)
				check(t, err, io.ErrUnexpectedEOF)
				if !c.needsRecovery() {
					t.Fatal("reused a check after read failure")
				}
				check(t, msg.Ack.Ack(t.Context()), nil)
				return
			}
			var delay time.Duration
			var want error
			if scenario == "delayed" {
				delay = 150 * time.Millisecond
			}
			if scenario == "lost reply" {
				want = io.ErrUnexpectedEOF
			}
			check(t, msg.Ack.Retry(t.Context(), delay), want)
			if !c.needsRecovery() {
				t.Fatal("retry did not invalidate private check")
			}
			if delay > 0 {
				emptyScan(t, c)
				if !c.needsRecovery() || c.nextRetry.IsZero() {
					t.Fatal("cached a scheduled retry")
				}
				time.Sleep(delay + 10*time.Millisecond)
			}
			send(t, s, "fresh")
			check(t, take(t, c, "retry", 2).Ack.Ack(t.Context()), nil)
			check(t, take(t, c, "fresh", 1).Ack.Ack(t.Context()), nil)
		})
	}
}
