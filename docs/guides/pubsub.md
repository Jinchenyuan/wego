# Pub/Sub with Mesa and standalone applications

The standalone [Pub/Sub module](../../pubsub/README.md) includes an in-process
memory stream and supports [Redis Streams](../../pubsub/stream/redis/README.md)
and custom backends. Register handlers with
`Service.Subscribe`, call `Service.Start` before publishing and drain workers
with `Service.Stop`. The [runtime example](../../pubsub/testdata/runtime/main.go)
shows automatic retry and acknowledgement. For manual consumption, open a
consumer through `Stream.Subscribe` and read with `Consumer.Receive`.

Each subscription bounds outstanding work by its concurrency setting.
The default policy reports and acknowledges a failed message after one
attempt. Configure `RetryPolicy` to request more attempts. Monitor terminal
errors through `Service.Wait` and close the stream after workers have exited.

Memory queues are bounded and disappear on stream close or process exit.
Named groups retain messages while offline. A full group blocks delivery to
all groups on that topic and the publisher receives `pubsub.ErrStreamFull`
immediately. See the [memory example](../../pubsub/testdata/memory/main.go)
for an immediate retry and acknowledgement.

## Mesa integration

Run the [memory example](../../examples/pubsub/main.go) from the repository
root with `go run ./examples/pubsub`. It registers a handler, starts Mesa,
publishes one event and drains the worker. The default service name is
`pubsub`. Use `mesapubsub.Get(m)` or `mesapubsub.MustGet(m)` to borrow it.

Choose one backend for each service.

| Backend | Ownership |
| --- | --- |
| `mesapubsub.Memory(memory.WithCapacity(1024))` | Mesa creates and closes a private in-process stream |
| `mesapubsub.FromStream(stream)` | The caller closes the supplied stream after Mesa finishes |
| `mesapubsubredis.Backend(opts...)` | The adapter borrows the client managed by `integration/redis` |

Memory and custom stream applications can omit both Redis imports and the
Redis resource. For a Redis worker, the following setup uses an application
handler and a named component.

```go
import (
    "context"
    "time"

    "github.com/Jinchenyuan/wego"
    mesapubsub "github.com/Jinchenyuan/wego/integration/pubsub"
    mesapubsubredis "github.com/Jinchenyuan/wego/integration/pubsub/redis"
    "github.com/Jinchenyuan/wego/integration/redis"
    "github.com/Jinchenyuan/wego/pubsub"
    redisstream "github.com/Jinchenyuan/wego/pubsub/stream/redis"
)

func run(ctx context.Context, addr string, process pubsub.HandlerFunc) error {
    m, err := wego.New(
        wego.WithHttpPort(8080),
        redis.WithConfig(redis.Config{Addr: addr}),
        mesapubsub.WithConfig(mesapubsub.Config{
            Name: "events",
            Backend: mesapubsubredis.Backend(redisstream.WithPrefix("orders")),
            Metrics: true,
            Tracing: true,
            Options: []pubsub.Option{
                pubsub.WithHandlerTimeout(5*time.Second),
                pubsub.WithGroupStats(15*time.Second),
            },
            Subscriptions: []pubsub.Subscription{{
                Topic: "orders.created", Group: "inventory", Concurrency: 8,
                Handler: process, DeadLetter: true,
                Retry: pubsub.RetryPolicy{Backoff: []time.Duration{time.Second}},
            }},
        }),
    )
    if err != nil {
        return err
    }
    defer m.Shutdown(context.Background())
    return m.Run(ctx)
}
```

Register multiple components with unique names. Before Run, use
`mesapubsub.MustGet(m, "events").Subscribe(sub)` for additional registrations.
Mesa starts consumers in Run. Wait for startup before publishing to memory.
The backend and any explicit name override native service options.

Metrics and tracing are opt-in. Metrics appear on the existing `/metrics`
endpoint alongside other Mesa metrics. An application observer still receives
events. Group collection stays off until requested. Tracing uses the Mesa
provider and propagates W3C trace context and baggage. Configure Mesa
[telemetry](configuration.md) to export spans.

### Runtime failures and shutdown

A startup failure rolls back the services already started. A terminal failure
during consumption marks `component.events` unhealthy and makes `/readyz`
return 503. The failure is visible even while other accepted deliveries drain.
The process stays live, and HTTP, RPC and other Pub/Sub services keep running.
A load balancer using readiness may remove the entire instance from traffic.
The application decides whether to restart the process. Use `svc.Wait(ctx)`
after startup for the underlying error. A stopped service is single-use.

Handler errors, retries, successful dead-letter transitions and failed stats
reads do not fail the component probe. Redis retains its own resource check.
On shutdown, Mesa waits for accepted messages to settle. If the stop deadline
expires, workers receive cancellation and cleanup continues in the background.
Wait for Run to return before closing borrowed streams. A handler that ignores
cancellation can delay resource release. Shutdown and Run report terminal
consumer errors when the application stops.

### Local module development

The repository uses local module replacements. An external application using
the checkout must also point `github.com/Jinchenyuan/wego/pubsub` and its
`/observe` module at their checkout directories. Include `/stream/redis` for
Redis applications. Go does not inherit dependency modules' replacements.

## Stream options and examples

The Redis adapter accepts a caller-owned go-redis client. A named group
starts at the earliest retained message by default. The runtime renews active
leases automatically. Use `RetryPolicy.Backoff` for persistent delayed retries
and set `Subscription.DeadLetter` to retain exhausted failures. Query them
with `stream.DeadLetters`. Schedule `TrimBefore` explicitly to remove old
entries that all groups have finished. The dedicated
[Redis guide](../../pubsub/stream/redis/README.md) covers usage and operations.

For tracing, slow-operation logs and Prometheus metrics, add the optional
[observe module](../../pubsub/observe/README.md). Periodic backlog snapshots
require explicit `WithGroupStats` registration alongside an observer.

For a local custom stream, follow the [external example](../../pubsub/testdata/standalone/main.go).
Use `streamtest.Run` to check a backend against the shared stream contract.
Run the examples and standalone checks from the repository root.

```sh
go run -C pubsub ./testdata/runtime
go run -C pubsub ./testdata/memory
go test -C pubsub -race ./...
go run -C pubsub/observe ./example
go test -C pubsub/observe -race ./...
```
