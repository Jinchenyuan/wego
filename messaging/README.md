# Wego Messaging

`github.com/Jinchenyuan/wego/messaging` is a standalone Go 1.26 module. It uses
only the standard library. Choose the built-in memory stream, the optional
[Redis Streams module](stream/redis/README.md) or a custom backend. Redis
adds persistent named groups, delayed retries, dead letters, automatic lease
renewal and explicit safe trimming.

Messaging supersedes Wego Pub/Sub. When upgrading, change all imports
together. To keep existing Redis groups and pending work, configure the
previous prefix on both publishers and consumers. The old default was
`wego:pubsub:v1`. See the [migration guide](../docs/guides/messaging.zh-CN.md#pubsub).

See the [Chinese guide to delivery and shutdown](../docs/guides/messaging.zh-CN.md)
and [performance and reliability tests](../benchmarks/messaging/README.md)
for the benchmark matrix, saturation behavior and Redis restart drill.

## Install

Run the first command in your Go module to use Messaging and the in-memory
stream without Mesa. Add the other modules only if you need them.

```sh
go get github.com/Jinchenyuan/wego/messaging@v0.1.1
go get github.com/Jinchenyuan/wego/messaging/stream/redis@v0.1.1
go get github.com/Jinchenyuan/wego/messaging/observe@v0.1.1
```

## Run subscription workers

The [runtime example](testdata/runtime/main.go) publishes one event. Its
handler returns a transient error on the first attempt. The runtime requests
a retry, then acknowledges the second delivery after the handler succeeds.

```sh
go run ./testdata/runtime
go test -race ./...
```

Import `github.com/Jinchenyuan/wego/messaging` and
`github.com/Jinchenyuan/wego/messaging/stream/memory`. Given an application
context `ctx` and a handler function `processOrder`, start consumption before
publishing from another part of the application.

```go
stream, err := memory.New()
if err != nil {
    return err
}
defer stream.Close(context.Background())
svc, err := messaging.New(
    messaging.WithStream(stream),
    messaging.WithHandlerTimeout(5*time.Second),
    messaging.WithRetryPolicy(messaging.RetryPolicy{MaxDeliver: 3}),
)
if err != nil {
    return err
}
svc.MustSubscribe(messaging.Subscription{
    Topic: "orders.created", Group: "inventory", Concurrency: 8,
    Handler: messaging.HandlerFunc(processOrder),
})
if err := svc.Start(ctx); err != nil {
    return err
}
return svc.Wait(context.Background())
```

### Lifecycle and backpressure

- `Start` freezes registration and opens all consumers before launching
  workers. An open failure closes consumers in reverse order and allows a
  new start attempt. A successful start makes the service single-use.
- Each subscription has one reader and a fixed pool of workers. The reader
  requests only as many messages as there are free slots. A slot stays
  occupied through acknowledgement, retry or dead-letter processing.
  Handlers must be safe for the configured concurrency.
- Canceling the start context or calling `Stop(ctx)` stops new reads. Workers
  finish accepted messages before consumers close. If the stop context
  expires, Stop returns its error and cancels outstanding work. Cleanup
  continues until handlers return. If cancellation arrives while a worker
  copies a large delivery, it releases the read and skips the handler.
  Interrupted at-least-once deliveries are left
  unacknowledged for backend recovery where supported.
- `Wait(ctx)` observes completion and returns terminal errors. Canceling its
  context only stops the wait. After a Stop timeout, use Wait with a fresh
  context before disposing of the stream. The caller owns the stream and
  may still publish through a stopped service.

### Failures and timeouts

- `WithHandlerTimeout` sets a per-attempt deadline. The default is unlimited.
  Handlers must honor cancellation. A worker waits for the handler to return
  before taking any further action, even after a timeout. Panics and deadline
  overruns follow the same failure policy as returned errors.
- With `AtLeastOnce`, success triggers Ack. Failures request a retry while
  `Attempt < MaxDeliver`. At exhaustion the runtime reports the failure and
  either calls DeadLetter when enabled or acknowledges the failed message.
  **By default a failed message is acknowledged after its first attempt.**
  `AtMostOnce` failures are reported without settlement or retry.
- `WithErrorHandler(func(messaging.RuntimeError))` replaces default error logging
  through `slog`. The callback runs synchronously and can be called concurrently.
  Keep it short and avoid waiting on Stop or Wait inside callbacks or handlers.
  A callback panic is recovered and logged.
- Transient read failures retry after 100, 200 and 400 ms. Persistent failures,
  unexpected consumer or stream closure, invalid deliveries and failed
  settlement stop reads across the service. An ambiguous settlement is never
  repeated by the runtime. Inspect the result of Stop or Wait with `errors.Is`
  or `errors.As` using a `*messaging.RuntimeError` target.

`Service.CheckReady(ctx)` reports local runtime state without backend I/O.
A terminal failure returns `ErrRuntimeFailed` immediately, even if a handler
is still draining. Use `Wait` to obtain the actual failure after cleanup.

## Middleware and observability

Register hooks with `WithPublishMiddleware` and `WithConsumeMiddleware`.
Each hook receives the context and `OperationInfo` and returns a derived
context, an optional `Finish` and an optional error. Hooks run in order.
Completion hooks run in reverse order, including any hook returned alongside
a rejection. They receive a `Result` after the publish or settlement attempt.
`HandlerErr` and `SettlementErr` distinguish processing failures from backend
failures. Middleware cannot access acknowledgement handles.

Publish hooks run after validation and may inject headers into the service's
copy. A rejection prevents both the payload copy and the write. Each consume
attempt uses a private header snapshot. Consume hooks run inside the handler deadline, and rejection
follows the handler retry policy. Entry panics become `ErrMiddlewarePanic`.
Completion panics are reported without changing the outcome. Hooks and
observers must be safe for concurrent calls and return promptly.

Use the optional [observe module](observe/README.md) for OpenTelemetry,
structured logs and Prometheus metrics, or implement `Observer.Observe(Event)`.
Use `WithAdditionalObserver` to append independent observers alongside the
one selected with `WithObserver`. Each observer has its own panic boundary.
Both built-in streams implement `StatsProvider.GroupStats`. Explicitly enable
periodic named-group snapshots using `WithObserver` and `WithGroupStats(0)`
for the default 15-second interval. All instrumentation is disabled by default.

## Consume manually

The [memory example](testdata/memory/main.go) opens a consumer, publishes a
binary event, requests one immediate retry and acknowledges the second
delivery. Run it from the Messaging module.

```sh
go run ./testdata/memory
```

Import `github.com/Jinchenyuan/wego/messaging/stream/memory` alongside
`github.com/Jinchenyuan/wego/messaging`. Given a context `ctx` with a deadline,
the following function body processes one batch.

```go
stream, err := memory.New(memory.WithCapacity(1024))
if err != nil {
    return err
}
defer stream.Close(ctx)
svc, err := messaging.New(messaging.WithStream(stream))
if err != nil {
    return err
}
consumer, err := stream.Subscribe(ctx, messaging.ConsumerConfig{
    Topic: "orders.created", Group: "inventory", Consumer: "worker-1",
})
if err != nil {
    return err
}
defer consumer.Close(ctx)
_, err = svc.Publish(ctx, "orders.created", messaging.Message{Data: []byte("order-42")})
if err != nil {
    return err
}
batch, err := consumer.Receive(ctx, 10)
if err != nil {
    return err
}
for _, m := range batch {
    fmt.Println(m.Delivery.MessageID, string(m.Delivery.Data))
    if err := m.Ack.Ack(ctx); err != nil {
        return err
    }
}
return nil
```

For manual consumption, `Stream.Subscribe` opens the consumer immediately.
Choose its delivery mode with `ConsumerConfig`. The application controls
reads, retries and acknowledgements. To let Mesa manage the service instead,
see the [Mesa integration guide](../docs/guides/messaging.md#mesa-integration).

### Memory stream behavior

- Each named group receives a copy from the time it first subscribes.
  Members compete for that copy and must use the same mode. Groups retain
  their queues while offline. Ungrouped consumers each have a private queue
  that is discarded on consumer close. A publish with no queues succeeds
  and leaves no history for future subscribers.
- Each queue holds up to 1024 messages by default, including unacknowledged
  deliveries. If any queue is full, `Publish` returns `messaging.ErrStreamFull`
  without writing to any queue. Drain the slow group before retrying.
- `Receive(ctx, limit)` waits for at least one message and returns up to
  the positive limit in FIFO order. Processing may finish out of order.
  `AtMostOnce` releases the slot on receipt and returns a nil Ack handle.
- With `AtLeastOnce`, acknowledge success to free the slot. `Retry(ctx, 0)`
  moves the original event to the tail of its queue. Closing a named
  consumer returns its pending messages to the same group's tail and
  invalidates their handles. The next delivery increments `Attempt`.
  Each delivery owns writable data and headers, even after acknowledgement.
  A handler can retain or modify them without affecting retries or other groups.
  The memory backend supports immediate retries only. It has no delayed
  retry queue or dead-letter storage.
- Closing a consumer or stream wakes blocked reads. Closing the stream
  discards all queues. Nothing survives a process restart.

### Payload lifetime in Memory

The service automatically checks queue membership and capacity before
copying payloads of 32 KiB or more. It checks again under the queue lock
when committing the publish. Smaller messages use a single admission check
after copying. No payload copy runs under the queue lock.

Groups can share a private original. A retry moves the same original back
to the queue. In a concurrent `AtLeastOnce` subscription, workers create
independent copies of large deliveries before running middleware. The
runtime bounds concurrent copies separately from handler concurrency.
Manual `Receive` calls always return independent writable deliveries.

Memory decides whether to transfer or copy each delivery independently,
including in batches that mix retries, sizes and shared messages. The
runtime reuses up to 128 receive slots per subscription and clears them
after dispatch. Each acknowledgement handle belongs to one attempt.
Applications can keep a manual receive result or a handler's delivery.

The stream automatically reuses private payload buffers from 1 KiB through
256 KiB once the last group and reader have finished. Size classes share
an 8 MiB idle budget per stream, measured by buffer capacity. A busy size
can use the whole budget. When another size needs space, Memory first
evicts buffers from the class occupying the most bytes. Queued messages,
pending deliveries and application copies consume additional memory.

The first cached buffer starts a single timer. Every 60 seconds it checks
for cache activity. After a full quiet interval, it drops the idle buffers
and their lists and stops. This normally takes 60–120 seconds after the
last use. A new return restarts the timer. Closing the stream clears the
cache immediately. No configuration or dedicated worker is required.

## Try a custom stream

The [standalone example](testdata/standalone/main.go) implements the public
interfaces in another package. Run it from a checkout of this module.

```sh
go run ./testdata/standalone
go test -race ./...
```

To test local changes in a neighboring application, point its Messaging
dependency at your checkout.

```sh
go mod edit -replace=github.com/Jinchenyuan/wego/messaging=../wego/messaging
go mod tidy
```

Given a `messaging.Stream` named `stream` and a context `ctx`, publish an event
with an application-supplied ID as follows.

```go
svc, err := messaging.New(messaging.WithStream(stream))
if err != nil {
    return err
}
id, err := svc.Publish(ctx, "orders.created", messaging.Message{
    MessageID: "event-123",
    Key:       "order-42",
    Data:      []byte{0xff, 0, 0x80},
})
if err != nil {
    return err
}
fmt.Println(id)
```

A message needs a nonblank type or a nonempty byte payload. Keep the
data and headers unchanged during `Service.Publish`. Once it returns,
you may reuse both, including on error. Built-in adapters isolate retained
data internally. Custom publishers receive independently owned data and
headers. Calling `Stream.Publish` directly transfers ownership to the backend.
An empty MessageID gets a random ID. A successful backend must return the supplied ID.
For a caller-initiated retry after an uncertain result, reuse an explicit ID.
A shared ID alone does not deduplicate business effects.

## Registrations and delivery modes

`Service.Subscribe` accepts one handler per topic and group after trimming and
lowercasing both names. The empty group requests ungrouped consumption.
Concurrency defaults to one. `Subscriptions` returns a snapshot in registration
order. Registering a handler never calls `Stream.Subscribe`.

| Mode | Backend obligation | Registration rules |
| --- | --- | --- |
| `AtLeastOnce` (default) | Return an acknowledgement handle and allow redelivery of unconfirmed messages | Handlers must tolerate duplicates |
| `AtMostOnce` | Complete consumption before delivery | Retry and dead-letter policies are rejected |

The service defaults to one delivery attempt and no dead-letter handling.
`WithRetryPolicy` sets the service default. A nonempty subscription policy
replaces it. MaxDeliver includes the first attempt. A backoff list alone
requests one retry per delay. With a larger explicit limit, reuse the last
delay for remaining retries. An empty list means immediate retries.
`MaxDeliver: 1` disables inherited retries. Positive delays require
`DelayedRetry`. Set `Subscription.DeadLetter` to request dead-letter handling.
The service validates these policies at registration and applies them in
its workers. Manual consumers are responsible for their own retry limits.

The [Redis reliability example](stream/redis/README.md#dead-letters) shows
how to query failures after retries are exhausted. The memory stream
continues to support immediate retries only.

## Stream contract

- The application owns the stream. Each consumer belongs to its opener.
  Receive must honor cancellation and Close must unblock pending reads.
- Return independent writable payloads and headers. Callers can retain
  them after settlement. Reusing internal storage must never change an
  earlier delivery or let its holder modify another delivery.
- Advertise stable capabilities. Unsupported requests fail with
  `ErrUnsupportedCapability`. Batch publishing belongs to the stream, batch
  confirmation to the consumer and lease renewal to the acknowledgement
  handle. A stream may also implement `HealthChecker`.
- Use `Capabilities.ValidateConsumer` when opening a consumer and
  `Capabilities.ValidateDelivery` before invoking a handler. The handler
  only receives the delivery. The runtime retains the acknowledgement handle.
- Preserve MessageID, PublishedAt, payload bytes and headers across retries.
  Retry only within the original group. Increment Attempt from one even when
  a new backend record changes EntryID.
- A backend advertising `LeaseExtension` supplies a `LeaseExtender` on each
  at-least-once receipt. To enable automatic renewal, also implement
  `LeaseProvider.LeaseDuration()` on the consumer. One renewal goroutine per
  subscription visits active handlers every third of that duration.
  Renewal failure cancels that handler and stops reads without settling
  its receipt. Manual consumers manage their own extensions.
- The backend must check ownership and commit at most one terminal operation
  per delivery. Report lost ownership with `ErrStaleDelivery` and repeated
  settlement with `ErrAlreadySettled`. Validation cannot enforce backend
  atomicity or persistence.

## Check a custom backend

Import `github.com/Jinchenyuan/wego/messaging/streamtest` in a test. Pass
`streamtest.Run` a factory that creates a fresh isolated stream for each
case. Replace the memory constructor below with your backend.

```go
func TestStream(t *testing.T) {
    streamtest.Run(t, func(t *testing.T) messaging.Stream {
        stream, err := memory.New()
        if err != nil {
            t.Fatal(err)
        }
        t.Cleanup(func() { stream.Close(context.Background()) })
        return stream
    })
}
```

The suite checks delivery, retained data, cancellation and close behavior for each
advertised mode. Named groups enable competition and fan-out checks.
At-least-once delivery enables retry isolation and concurrent settlement
checks. The suite also tests advertised delay, dead-letter and lease
capabilities. Test backend-specific limits and recovery behavior separately.

### Verify a checkout

Run from the repository root. The standalone test builds three external
examples offline with the minimum Go version declared in `messaging/go.mod`
as their module directive. It runs with the selected toolchain.

```sh
GOWORK=off go test -C messaging -race -count=1 ./...
GOWORK=off go test -C messaging/observe -race -count=1 ./...
```

Set `WEGO_REDIS_ADDR` to a dedicated Redis 7.4 test instance to enable
the Redis contract, recovery and Mesa tests. Without it, the tests that
require Redis skip. See the [isolated Docker example](../docs/guides/messaging.zh-CN.md#redis).

```sh
export GOWORK=off
go test -C messaging/stream/redis -race -count=1 ./...
go test -race -count=1 ./integration/messaging/... ./benchmarks/messaging
bash benchmarks/messaging/run.sh smoke
```
