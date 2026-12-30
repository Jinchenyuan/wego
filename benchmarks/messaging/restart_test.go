package messagingbench

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/messaging"
	redisstream "github.com/Jinchenyuan/wego/messaging/stream/redis"
	"github.com/redis/go-redis/v9"
)

// TestRedisRestart owns its container and never uses WEGO_REDIS_ADDR. Preserve
// the data volume through SIGKILL and remove it along with the test container.
func TestRedisRestart(t *testing.T) {
	if os.Getenv("WEGO_MESSAGING_RESTART") != "1" {
		t.Skip("opt in with run.sh restart")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	docker := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		check(t, err)
		return strings.TrimSpace(string(out))
	}
	id := docker("run", "-d", "-p", "127.0.0.1::6379", "redis:7.4.0", "redis-server", "--save", "", "--appendonly", "yes", "--appendfsync", "always")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if out, err := exec.CommandContext(cleanup, "docker", "rm", "-fv", id).CombinedOutput(); err != nil {
			t.Errorf("cleanup: %s %v", out, err)
		}
	})
	connect := func() (*redis.Client, *redisstream.Stream, messaging.Consumer) {
		client := redis.NewClient(&redis.Options{Addr: docker("port", id, "6379/tcp"), MaxRetries: -1, DialTimeout: time.Second})
		t.Cleanup(func() { client.Close() })
		s, err := redisstream.New(client, redisstream.WithIdleTimeout(250*time.Millisecond), redisstream.WithClaimInterval(20*time.Millisecond), redisstream.WithBlock(20*time.Millisecond))
		check(t, err)
		for s.Ping(ctx) != nil {
			check(t, ctx.Err())
			time.Sleep(20 * time.Millisecond)
		}
		c, err := s.Subscribe(ctx, messaging.ConsumerConfig{Topic: "orders", Group: "g"})
		check(t, err)
		return client, s, c
	}
	client, s, c := connect()
	for _, key := range []string{"ack", "pending", "delayed", "dead", "unread"} {
		_, err := s.Publish(ctx, "orders", messaging.Message{MessageID: key, Type: "event"})
		check(t, err)
	}
	batch, err := c.Receive(ctx, 4)
	check(t, err)
	if len(batch) != 4 {
		t.Fatal(len(batch))
	}
	check(t, batch[0].Ack.Ack(ctx))
	check(t, batch[3].Ack.DeadLetter(ctx, "failed"))
	const delay = 5 * time.Second
	start := time.Now()
	check(t, batch[2].Ack.Retry(ctx, delay))
	docker("kill", "--signal", "KILL", id)
	if client.Ping(ctx).Err() == nil {
		t.Fatal("Redis still reachable")
	}
	client.Close()
	docker("start", id)
	_, next, other := connect()
	defer other.Close(context.Background())
	if time.Since(start) >= delay {
		t.Fatal("restart exceeded retry delay, cannot check premature redelivery")
	}
	seen := map[string]int{}
	for len(seen) < 3 {
		read, err := other.Receive(ctx, 1)
		check(t, err)
		if len(read) != 1 {
			t.Fatal(len(read))
		}
		m := read[0]
		d := m.Delivery
		expected := map[string]int{"unread": 1, "pending": 2, "delayed": 2}
		if seen[d.MessageID] != 0 || expected[d.MessageID] != d.Attempt {
			t.Fatalf("unexpected delivery %+v", d)
		}
		if d.MessageID == "delayed" && time.Since(start) < delay {
			t.Fatal("early retry after restart")
		}
		seen[d.MessageID] = d.Attempt
		check(t, m.Ack.Ack(ctx))
	}
	page, err := next.DeadLetters(ctx, "orders", "g", "", 10)
	check(t, err)
	stats, err := next.GroupStats(ctx, "orders", "g")
	check(t, err)
	if len(page) != 1 || page[0].Delivery.MessageID != "dead" || stats != (messaging.GroupStats{DeadLetters: 1}) {
		t.Fatal(page, stats)
	}
	t.Logf("persisted=5 confirmed_before=1 dead_letters=1 recovered=%v pending=0", seen)
}
