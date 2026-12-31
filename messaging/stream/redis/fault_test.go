package redisstream

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/redis/go-redis/v9"
)

// A per-client hook can distinguish a lost reply from a request that never
// reached Redis. The underlying client has command retries disabled.
type faultHook struct {
	process func(redis.ProcessHook) redis.ProcessHook
}

func (f faultHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (f faultHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (f faultHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return f.process(next) }

func TestLostAckReply(t *testing.T) {
	s := testStream(t)
	var calls atomic.Int32
	s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			err := next(ctx, cmd)
			if err == nil && (cmd.Name() == "evalsha" || cmd.Name() == "eval") {
				args := cmd.Args()
				// EVAL[SHA], script, 4 keys, group, owner, id, attempt, op.
				if len(args) > 11 && args[11] == "ack" {
					calls.Add(1)
					return io.ErrUnexpectedEOF
				}
			}
			return err
		}
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	svc, err := messaging.New(messaging.WithStream(s), messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
	check(t, err, nil)
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error { return nil })})
	send(t, s, "uncertain")
	check(t, svc.Start(ctx), nil)
	defer svc.Stop(context.Background())
	check(t, svc.Wait(ctx), io.ErrUnexpectedEOF)
	check(t, svc.CheckReady(ctx), messaging.ErrRuntimeFailed)
	stats, err := s.GroupStats(ctx, "orders", "g")
	check(t, err, nil)
	if calls.Load() != 1 || stats != (messaging.GroupStats{}) {
		t.Fatal(calls.Load(), stats)
	}
}

func TestReadDisconnect(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(map[bool]string{false: "transient", true: "persistent"}[persistent], func(t *testing.T) {
			s := testStream(t)
			var failures atomic.Int32
			s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
				return func(ctx context.Context, cmd redis.Cmder) error {
					if cmd.Name() == "xreadgroup" && (persistent || failures.Load() < 2) {
						failures.Add(1)
						return io.ErrUnexpectedEOF
					}
					return next(ctx, cmd)
				}
			}})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			svc, err := messaging.New(messaging.WithStream(s), messaging.WithDeliveryMode(messaging.AtMostOnce), messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
			check(t, err, nil)
			handled := make(chan struct{}, 1)
			svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Handler: messaging.HandlerFunc(func(context.Context, *messaging.Delivery) error {
				handled <- struct{}{}
				return nil
			})})
			send(t, s, "one")
			check(t, svc.Start(ctx), nil)
			defer svc.Stop(context.Background())
			if persistent {
				if err := svc.Wait(ctx); !errors.Is(err, io.ErrUnexpectedEOF) || failures.Load() != 4 {
					t.Fatal(err, failures.Load())
				}
				check(t, svc.CheckReady(ctx), messaging.ErrRuntimeFailed)
				stats, err := s.GroupStats(ctx, "orders", "g")
				check(t, err, nil)
				if stats.Lag != 1 || len(handled) != 0 {
					t.Fatal(stats)
				}
				return
			}
			select {
			case <-handled:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if failures.Load() != 2 {
				t.Fatal(failures.Load())
			}
			check(t, svc.CheckReady(ctx), nil)
			check(t, svc.Stop(ctx), nil)
		})
	}
}

// Simulate a slow pass over all active workers. Redis commits the last
// extension but the reply never arrives. Only that handler should stop.
func TestLostRenewalDuringConcurrentDrain(t *testing.T) {
	const workers = 32
	const idle = 900 * time.Millisecond
	s := testStream(t, WithIdleTimeout(idle), WithClaimInterval(20*time.Millisecond))
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	check(t, settleEntry.Load(ctx, s.client).Err(), nil)
	var renewals atomic.Int32
	var started atomic.Int32
	lost := make(chan time.Time, 1)
	s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			args := cmd.Args()
			if cmd.Name() != "evalsha" || len(args) <= 11 || args[1] != settleEntry.Hash() || args[11] != "extend" || started.Load() != workers {
				return next(ctx, cmd)
			}
			time.Sleep(5 * time.Millisecond)
			before := time.Now()
			if err := next(ctx, cmd); err != nil {
				return err
			}
			if renewals.Add(1) == workers {
				lost <- before
				return io.ErrUnexpectedEOF
			}
			return nil
		}
	}})
	release := make(chan struct{})
	canceled := make(chan string, workers)
	svc, err := messaging.New(messaging.WithStream(s), messaging.WithErrorHandler(func(messaging.RuntimeError) {}))
	check(t, err, nil)
	svc.MustSubscribe(messaging.Subscription{Topic: "orders", Group: "g", Concurrency: workers,
		Handler: messaging.HandlerFunc(func(work context.Context, d *messaging.Delivery) error {
			started.Add(1)
			select {
			case <-work.Done():
				canceled <- d.MessageID
				return work.Err()
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})})
	for i := range workers {
		send(t, s, strconv.Itoa(i))
	}
	check(t, svc.Start(ctx), nil)
	defer svc.Stop(ctx)
	var id string
	select {
	case id = <-canceled:
	case <-ctx.Done():
		t.Fatal("failed renewal did not stop its handler")
	}
	close(release)
	err = svc.Wait(ctx)
	check(t, err, io.ErrUnexpectedEOF)
	var failure *messaging.RuntimeError
	if !errors.As(err, &failure) || failure.Operation != "extend" || failure.MessageID != id || len(canceled) != 0 {
		t.Fatalf("unexpected cancellation: id=%s err=%v other=%d", id, err, len(canceled))
	}
	stats, err := s.GroupStats(ctx, "orders", "g")
	check(t, err, nil)
	if stats != (messaging.GroupStats{Pending: 1}) {
		t.Fatal(stats)
	}

	// New work can pass the protected entry. Only after expiry may another
	// consumer reclaim it, and it must still be the second attempt.
	var before time.Time
	select {
	case before = <-lost:
	default:
		t.Fatal("extension did not reach Redis")
	}
	peer := open(t, s, "g")
	send(t, s, "fresh")
	check(t, take(t, peer, "fresh", 1).Ack.Ack(ctx), nil)
	m := take(t, peer, id, 2)
	if time.Since(before) < idle {
		t.Fatal("reclaimed before the committed extension expired")
	}
	check(t, m.Ack.Ack(ctx), nil)
	stats, err = s.GroupStats(ctx, "orders", "g")
	check(t, err, nil)
	if stats != (messaging.GroupStats{}) {
		t.Fatal(stats)
	}
}

// The first consumer disappears without running its cleanup. A second
// connection must recover the outstanding entry even after losing an Ack reply.
func TestDisconnectedOwnerAndLostRecoveryAck(t *testing.T) {
	s := testStream(t, WithIdleTimeout(100*time.Millisecond), WithClaimInterval(10*time.Millisecond))
	ctx := t.Context()
	client := testClient(t, 2)
	owner, err := New(client, WithPrefix(s.opts.prefix), WithIdleTimeout(100*time.Millisecond))
	check(t, err, nil)
	c, err := owner.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "g", Consumer: "Worker"})
	check(t, err, nil)
	send(t, s, "orphan")
	first := take(t, c, "orphan", 1)
	check(t, client.Close(), nil)

	peer := open(t, s, "g")
	recovered := take(t, peer, "orphan", 2)
	if recovered.Delivery.EntryID != first.Delivery.EntryID || !recovered.Delivery.PublishedAt.Equal(first.Delivery.PublishedAt) {
		t.Fatal("recovery changed source entry")
	}
	var replies atomic.Int32
	s.client.AddHook(faultHook{process: func(next redis.ProcessHook) redis.ProcessHook {
		return func(ctx context.Context, cmd redis.Cmder) error {
			err := next(ctx, cmd)
			if err == nil && (cmd.Name() == "evalsha" || cmd.Name() == "eval") &&
				len(cmd.Args()) > 11 && cmd.Args()[11] == "ack" && replies.Add(1) == 1 {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}})
	check(t, recovered.Ack.Ack(ctx), io.ErrUnexpectedEOF)
	if replies.Load() != 1 {
		t.Fatal("retried an ambiguous Ack")
	}
	// An explicit second attempt cannot settle a different pending entry.
	send(t, s, "next")
	next := take(t, peer, "next", 1)
	check(t, recovered.Ack.Ack(ctx), messaging.ErrStaleDelivery)
	check(t, next.Ack.Ack(ctx), nil)
	check(t, next.Ack.Ack(ctx), messaging.ErrAlreadySettled)
	stats, err := s.GroupStats(ctx, "orders", "g")
	check(t, err, nil)
	if stats != (messaging.GroupStats{}) {
		t.Fatal(stats)
	}
}
