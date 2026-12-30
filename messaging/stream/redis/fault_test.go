package redisstream

import (
	"context"
	"errors"
	"io"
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
