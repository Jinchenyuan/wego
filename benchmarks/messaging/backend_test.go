// Package messagingbench exercises both standalone streams using public APIs.
package messagingbench

import (
	"context"
	"crypto/rand"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	"github.com/Jinchenyuan/wego/messaging/stream/memory"
	redisstream "github.com/Jinchenyuan/wego/messaging/stream/redis"
	"github.com/redis/go-redis/v9"
)

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type commands struct{ count atomic.Uint64 }

func (*commands) DialHook(next redis.DialHook) redis.DialHook { return next }
func (c *commands) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		c.count.Add(1)
		return next(ctx, cmd)
	}
}
func (c *commands) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		c.count.Add(uint64(len(cmds)))
		return next(ctx, cmds)
	}
}

type backend struct {
	messaging.Stream
	commands *commands
	redis    *redisstream.Stream
}

func open(t testing.TB, name string) backend {
	t.Helper()
	if name == "Memory" {
		s, err := memory.New(memory.WithCapacity(4096))
		check(t, err)
		t.Cleanup(func() { check(t, s.Close(context.Background())) })
		return backend{Stream: s, commands: &commands{}}
	}
	addr := os.Getenv("WEGO_REDIS_ADDR")
	if addr == "" {
		t.Skip("set WEGO_REDIS_ADDR to a dedicated Redis 7.4 instance")
	}
	c := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1, PoolSize: 64})
	t.Cleanup(func() { check(t, c.Close()) })
	counter := new(commands)
	c.AddHook(counter)
	prefix := "wego:bench:" + rand.Text() + ":"
	s, err := redisstream.New(c, redisstream.WithPrefix(prefix), redisstream.WithBlock(20*time.Millisecond))
	check(t, err)
	check(t, s.Ping(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		it := c.Scan(ctx, 0, prefix+"*", 100).Iterator()
		var keys []string
		for it.Next(ctx) {
			keys = append(keys, it.Val())
		}
		check(t, it.Err())
		if len(keys) > 0 {
			check(t, c.Unlink(ctx, keys...).Err())
		}
	})
	return backend{Stream: s, redis: s, commands: counter}
}

// BenchmarkStream isolates the publish and manual round trip paths. Use a
// fixed iteration count on Redis to bound retained history during each run.
func BenchmarkStream(b *testing.B) {
	for _, name := range []string{"Memory", "Redis"} {
		for _, path := range []string{"Publish", "RoundTrip"} {
			b.Run(name+"/"+path, func(b *testing.B) {
				s := open(b, name)
				ctx := b.Context()
				svc, err := messaging.New(messaging.WithStream(s.Stream))
				check(b, err)
				var c messaging.Consumer
				if path == "RoundTrip" {
					c, err = s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "g"})
					check(b, err)
					defer c.Close(context.Background())
				}
				m := messaging.Message{MessageID: "bench", Data: make([]byte, 128)}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := svc.Publish(ctx, "orders", m); err != nil {
						b.Fatal(err)
					}
					if c != nil {
						batch, err := c.Receive(ctx, 1)
						if err != nil || len(batch) != 1 {
							b.Fatal(err, len(batch))
						}
						if err := batch[0].Ack.Ack(ctx); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}
