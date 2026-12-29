# Redis Pub/Sub

`pubsub` provides a Redis Streams based component for cross-instance publish and subscribe with consumer groups.

## Included capabilities

- Publish messages to a topic backed by Redis Streams
- Register subscriptions before Mesa runtime starts
- Competing consumers within one consumer group
- Fan-out delivery through different consumer groups
- Retry failed deliveries with configurable backoff
- Ack on success and dead-letter on max delivery attempts

## Basic usage

Use your application context as `ctx` and cancel it to stop the worker.
Import `github.com/Jinchenyuan/wego/integration/redis` as `redis` and
`github.com/Jinchenyuan/wego/integration/pubsub` as `mesapubsub`. Use
`github.com/Jinchenyuan/wego/pubsub` for message and subscription types.

```go
mesa, err := wego.New(
	redis.WithConfig(redis.Config{Addr: "127.0.0.1:6379"}),
	mesapubsub.WithConfig(mesapubsub.Config{}),
)
if err != nil {
	panic(err)
}
defer mesa.Shutdown(context.Background())

pubsubSvc := mesapubsub.MustGet(mesa)

pubsubSvc.MustSubscribe(pubsub.Subscription{
	Topic: "order.created",
	Group: "billing",
	Handler: pubsub.HandlerFunc(func(ctx context.Context, delivery *pubsub.Delivery) error {
		fmt.Println("received:", delivery.Message.Type, string(delivery.Message.Data))
		return nil
	}),
})

_, err = pubsubSvc.Publish(context.Background(), "order.created", pubsub.Message{
	Key:  "order-123",
	Type: "order.created",
	Data: []byte(`{"id":"123"}`),
})
if err != nil {
	panic(err)
}
if err := mesa.Run(ctx); err != nil {
	panic(err)
}
```

## Delivery and retries

- subscriptions must be registered before `mesa.Run(ctx)`
- handlers must be idempotent because delivery is at least once
- one `topic + group` maps to one handler within a process
- use different consumer groups when the same topic needs fan-out
- handler failures are re-published through an internal retry queue using the configured backoff policy
- Redis isolates retry queues by `topic + group` and atomically schedules each retry while acknowledging the source entry
- `mesapubsub.WithConfig` requires a configured Redis client

Pub/Sub can also be configured with framework-level fields such as `Name`, `RetryPolicy`, `StreamPrefix`, `StreamMaxLen`, `StreamBlock`, `StreamReadCount`, and dead-letter options through `mesapubsub.Config`.

## Pub/Sub integration tests

The Redis-backed integration tests for `pubsub` are opt-in and use the `integration` build tag.

**Use an isolated test database.** The suite flushes the selected database
during cleanup. Set `WEGO_REDIS_TEST_ADDR` to the test server. Optionally set
`WEGO_REDIS_TEST_PASSWORD` and `WEGO_REDIS_TEST_DB` (default `15`).

Run the default unit tests.

```bash
go test ./pubsub
```

Run the Redis integration tests.

```bash
WEGO_REDIS_TEST_ADDR=127.0.0.1:6379 go test -tags=integration ./pubsub
```

Run the main module tests without integration tests.

```bash
go test ./...
```

If `WEGO_REDIS_TEST_ADDR` is not set or Redis is unreachable, the integration tests are skipped.
