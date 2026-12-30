package redis_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jinchenyuan/wego"
	mesa "github.com/Jinchenyuan/wego/integration/messaging"
	mesaredis "github.com/Jinchenyuan/wego/integration/messaging/redis"
	"github.com/Jinchenyuan/wego/integration/redis"
	"github.com/Jinchenyuan/wego/messaging"
	redisstream "github.com/Jinchenyuan/wego/messaging/stream/redis"
	"github.com/Jinchenyuan/wego/telemetry"
	goredis "github.com/redis/go-redis/v9"
)

func TestRedisPreflight(t *testing.T) {
	resource := redis.WithConfig(redis.Config{Addr: "127.0.0.1:6379"})
	opt := mesa.WithConfig(mesa.Config{Backend: mesaredis.Backend(), Metrics: true, Options: []messaging.Option{messaging.WithGroupStats(0)}})
	for _, opts := range [][]wego.Options{{resource, opt}, {opt, resource}} {
		if err := wego.ValidateOptions(opts...); err != nil {
			t.Fatal(err)
		}
	}
	if err := wego.ValidateOptions(opt, resource, redis.WithConfig(redis.Config{})); !errors.Is(err, mesaredis.ErrRedisNotConfigured) {
		t.Fatal(err)
	}
	invalid := mesa.WithConfig(mesa.Config{Backend: mesaredis.Backend(redisstream.WithBlock(-1))})
	if _, err := wego.New(invalid, resource); !errors.Is(err, messaging.ErrInvalidOption) {
		t.Fatal(err)
	}
	closed := false
	wrong := wego.WithResource(wego.ResourceFactory{Name: redis.ResourceName, Open: func(*telemetry.Runtime, *telemetry.Registry) (wego.Resource, error) {
		return wego.Resource{Value: 42, Close: func() error { closed = true; return nil }}, nil
	}})
	if _, err := wego.New(opt, wrong); !errors.Is(err, mesaredis.ErrRedisNotConfigured) || !closed {
		t.Fatal(err, closed)
	}
}

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func redisMesa(t *testing.T, handler messaging.HandlerFunc) (*wego.Mesa, *goredis.Client, *redisstream.Stream, <-chan error) {
	t.Helper()
	addr := os.Getenv("WEGO_REDIS_ADDR")
	if addr == "" {
		t.Skip("set WEGO_REDIS_ADDR to an isolated Redis instance")
	}
	prefix := "wego:mesa:test:" + rand.Text()
	t.Cleanup(func() {
		client := goredis.NewClient(&goredis.Options{Addr: addr})
		defer client.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		scan := client.Scan(ctx, 0, prefix+":*", 100).Iterator()
		var keys []string
		for scan.Next(ctx) {
			keys = append(keys, scan.Val())
		}
		require(t, scan.Err())
		if len(keys) > 0 {
			require(t, client.Del(ctx, keys...).Err())
		}
	})
	opts := []redisstream.Option{redisstream.WithPrefix(prefix), redisstream.WithBlock(20 * time.Millisecond), redisstream.WithIdleTimeout(300 * time.Millisecond)}
	m, err := wego.New(mesa.WithConfig(mesa.Config{
		Backend: mesaredis.Backend(opts...), Metrics: true,
		Options:       []messaging.Option{messaging.WithGroupStats(20 * time.Millisecond), messaging.WithErrorHandler(func(messaging.RuntimeError) {})},
		Subscriptions: []messaging.Subscription{{Topic: "orders", Group: "inventory", Handler: handler, DeadLetter: true, Retry: messaging.RetryPolicy{Backoff: []time.Duration{30 * time.Millisecond}}}},
	}), redis.WithConfig(redis.Config{Addr: addr}))
	require(t, err)
	client := redis.MustClient(m)
	stream, err := redisstream.New(client, opts...)
	require(t, err)
	run := make(chan error, 1)
	go func() { run <- m.Run(t.Context()) }()
	t.Cleanup(func() { m.Shutdown(context.Background()) })
	deadline := time.After(5 * time.Second)
	for m.State() != wego.StateRunning {
		select {
		case err := <-run:
			t.Fatalf("run: %v", err)
		case <-deadline:
			t.Fatal("startup timeout")
		case <-time.After(time.Millisecond):
		}
	}
	_, err = mesa.MustGet(m).Publish(t.Context(), "orders", messaging.Message{MessageID: "m1", Type: "created"})
	require(t, err)
	return m, client, stream, run
}

func TestRedisDelivery(t *testing.T) {
	m, client, stream, run := redisMesa(t, func(ctx context.Context, d *messaging.Delivery) error {
		if d.Attempt == 1 {
			select {
			case <-time.After(240 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return errors.New("failed order")
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		w := httptest.NewRecorder()
		m.Metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		body := w.Body.String()
		if strings.Contains(body, `wego_messaging_group_dead_letters{service="messaging",topic="orders",group="inventory"} 1`) {
			for _, key := range []string{"wego_messaging_retries_total", "wego_messaging_lease_extensions_total", "wego_messaging_dead_letters_total", `wego_redis_commands_total{operation="XADD"`} {
				if !strings.Contains(body, key) {
					t.Fatalf("missing %q in %s", key, body)
				}
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(body)
		case <-time.After(10 * time.Millisecond):
		}
	}
	page, err := stream.DeadLetters(ctx, "orders", "inventory", "", 10)
	require(t, err)
	if len(page) != 1 || page[0].Delivery.MessageID != "m1" || page[0].Delivery.Attempt != 2 {
		t.Fatal(page)
	}
	status := m.Readiness(ctx)
	if !status.OK || len(status.Checks) != 2 || !status.Checks["redis"].OK || !status.Checks["component.messaging"].OK {
		t.Fatal(status)
	}
	require(t, m.Shutdown(ctx))
	require(t, <-run)
	if client.Ping(ctx).Err() == nil {
		t.Fatal("client still open")
	}
}

func TestRedisShutdownDeadline(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	m, client, _, run := redisMesa(t, func(ctx context.Context, _ *messaging.Delivery) error {
		close(entered)
		<-ctx.Done()
		<-release
		return ctx.Err()
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("handler timeout")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	require(t, client.Ping(t.Context()).Err())
	unblock()
	select {
	case err := <-run:
		if !errors.Is(err, context.Canceled) || errors.Is(err, goredis.ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown timeout")
	}
	if client.Ping(t.Context()).Err() == nil {
		t.Fatal("client still open")
	}
}
