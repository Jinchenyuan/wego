# Redis Streams for Wego Messaging

`github.com/Jinchenyuan/wego/messaging/stream/redis` is an optional Go 1.26
module. The package name is `redisstream`. It runs with the same
[consumer runtime](../../README.md) and manual consumer API as the memory
stream. The reference server and integration test target is Redis 7.4.0.

When called through `Service.Publish`, the adapter validates and encodes
headers before copying the payload for `XADD`. Even if a Redis client or
hook retains command arguments after a failed write, it cannot observe
later changes to the publisher's buffer. Direct `Stream.Publish` calls
transfer ownership to the stream.

Standard go-redis clients send a single `XADD` command through `Process`,
including client hooks. Decorated clients still receive their `XAdd`
method calls. Nil headers and empty maps round-trip separately as JSON
`null` and `{}`. See the [paired Redis measurements](../../../benchmarks/messaging/comparison/redis-m2/REPORT.md).

## Try it

Install the adapter in your application module. Go also resolves the core
Messaging dependency.

```sh
go get github.com/Jinchenyuan/wego/messaging/stream/redis@v0.1.1
```

Use a dedicated Redis instance. From the repository root, run the publisher
and consumer as separate processes.

```sh
export WEGO_REDIS_ADDR=127.0.0.1:6379
go run -C messaging/stream/redis ./example publish
go run -C messaging/stream/redis ./example consume
go test -C messaging/stream/redis -race -count=1 ./...
```

The [example](example/main.go) uses the namespace `wego:example:orders:v1`.
The consumer starts after publication, reads one retained event and exits
after the runtime drains its acknowledgement. Integration tests use unique
prefixes and skip when `WEGO_REDIS_ADDR` is unset. The CI job supplies it.

To exercise automatic retry and the dead-letter queue, publish a fresh
event, run the failing handler and inspect the first page of failures.
The two handler errors are expected.

```sh
go run -C messaging/stream/redis ./example publish
go run -C messaging/stream/redis ./example fail
go run -C messaging/stream/redis ./example deadletters
```

To try a delayed retry across processes, run `publish`, then `schedule`,
then `consume`. The scheduler exits after parking the message for five seconds.
The next process reads the same message on attempt two.

To test local changes, point your application at both checkouts.
Go ignores a dependency's local replace directives.

```sh
go mod edit -replace=github.com/Jinchenyuan/wego/messaging=../wego/messaging
go mod edit -replace=github.com/Jinchenyuan/wego/messaging/stream/redis=../wego/messaging/stream/redis
go mod tidy
```

## Configure a stream

Import `github.com/redis/go-redis/v9` as `redis`, together with `messaging` and
`redisstream`. Supply your own `redis.UniversalClient`, including a standalone,
failover or cluster client. The caller owns its connection pool. Stop the
service and wait for cleanup before closing the client.

```go
stream, err := redisstream.New(client,
    redisstream.WithPrefix("orders:v1"),
    redisstream.WithIdleTimeout(60*time.Second),
)
if err != nil {
    return err
}
if err := stream.Ping(ctx); err != nil {
    return err
}
svc, err := messaging.New(
    messaging.WithStream(stream),
    messaging.WithRetryPolicy(messaging.RetryPolicy{
        MaxDeliver: 3, Backoff: []time.Duration{time.Second, 5*time.Second},
    }),
)
if err != nil {
    return err
}
svc.MustSubscribe(messaging.Subscription{
    Topic: "orders.created", Group: "inventory", Concurrency: 8,
    Handler: messaging.HandlerFunc(processOrder), DeadLetter: true,
})
if err := svc.Start(ctx); err != nil {
    return err
}
return svc.Wait(context.Background())
```

| Option | Default | Behavior |
| --- | --- | --- |
| `WithPrefix` | `wego:messaging:v1` | Own namespace, braces reserved for Redis hash tags |
| `WithStartPosition` | `StartEarliest` | New named groups read retained history. `StartLatest` starts at the tail. Existing groups resume their original position. |
| `WithBlock` | 200 ms | Upper bound requested for each blocking read, capped at one second to check cancellation |
| `WithIdleTimeout` | 60 s | Minimum idle time before another delivery can claim pending work |
| `WithClaimInterval` | 5 s | Pause between recovery scans during reads |

Size the pool for one blocking read per active subscription plus capacity
for publishes, acknowledgements and other operations. Socket timeouts and
Redis scheduling affect cancellation latency. Review automatic retries on
the supplied client. The example sets `MaxRetries: -1` to disable transparent
replays after ambiguous connection failures.

## Delivery and recovery

- One stream per normalized topic stores the message ID, key, type, binary
  payload, UTF-8 JSON headers and original publish time. Each XADD generates
  a separate entry even if two messages share the same MessageID. Use
  idempotent handlers. Server persistence and replication settings determine
  what survives a Redis failure.
- Each named group receives its own copy. Group members compete for work.
  All members must use the same delivery mode. Every open creates a unique
  internal owner even if two consumers share an application name.
- With `AtLeastOnce`, the pending entries list (PEL) tracks outstanding work.
  A Lua script checks the owner and delivery count before every transition.
  Reusing a settled receipt returns `ErrAlreadySettled`. A receipt whose
  ownership has changed returns `ErrStaleDelivery`.
- A single Ack starts immediately. Concurrent Ack calls on the same
  consumer with the same comparable context can share a Lua command
  (up to 32 receipts). With one command in flight, eight queued receipts
  start an overlapping command. A read's last Ack or command completion
  can flush a partial batch sooner. Each caller waits for its own result. A stale
  owner or attempt leaves that entry pending and does not prevent
  valid acknowledgements in the batch. Retry, DeadLetter and Extend
  execute separately. No application setting is required.
- A lost reply can leave the outcome of the entire command unknown.
  The adapter returns the error to the affected callers without
  resending their acknowledgements. Client-level retries still depend
  on the supplied Redis client. Closing a consumer releases queued
  calls, while commands already sent wait for the client response.
- Closing a named consumer leaves its unconfirmed work recoverable. Readers
  use bounded XPENDING scans and XCLAIM to check for eligible entries.
  Priority is immediate retries, due retries, abandoned work, then new events.
  Recovery shares the subscription's concurrency budget. If no pending work
  is eligible, the same script tries a nonblocking XREADGROUP for up to 128
  new entries. An empty result falls back to a blocking read outside Lua.
  When the first payload in the previous batch was at least 16 KiB, the
  consumer reads new entries directly after the recovery check to avoid
  copying large payloads through Lua. This hint resets on a small batch.
  See the [measurements and failure drills](../../../benchmarks/messaging/README.md).
- With `AtMostOnce`, XREADGROUP uses NOACK. There is no pending recovery.
  This mode cannot request retries, dead letters or renewals.
- Empty groups create private subscriptions at the current tail. Close
  destroys the temporary group, its pending work, retry schedule and leases.
  Only this reader can submit retries to its private group. After an empty
  scan with no scheduled retry, it can skip redundant recovery checks for
  up to 5 ms. A retry, a read error or a due scan invalidates that shortcut.
  Named groups always check for retries across instances before reading.
  Use named groups for recovery across restarts.

## Retry and lease timing

`Retry(ctx, 0)` parks the pending entry with the group's `retry` consumer.
Positive delays park it with `delayed` and save the entry ID and due time in
a group-specific sorted set. Redis server time determines eligibility at
millisecond resolution. Parking preserves the delivery count. The next
claim increments it. Other groups never receive a copy of the retry.
The pending entry remains protected from trimming even when its delay is
longer than the idle timeout. A reader must be running to claim due work.
Blocking reads and busy handlers can add latency.

Each automatic subscription renews active handlers every third of the
idle timeout (20 seconds by default). All members should use the same idle
timeout. Budget for a full renewal pass over the active workers, Redis
latency and settlement. Graceful shutdown keeps renewing until handlers
finish. A forced stop cancels renewals. Renewal failure cancels the affected
handler, suppresses its settlement and stops new reads. Check `Service.Wait`
for the error. Handlers must honor cancellation and tolerate redelivery.
If Redis applied the extension before the connection failed, the entry
stays protected until that extension expires. A replacement consumer can
handle new messages in the meantime.

For manual consumption, use the receipt's `messaging.LeaseExtender` to call
`Extend(ctx, duration)` before the lease expires. The duration protects
the delivery from now and cannot shorten a longer extension. This does
not increase Attempt. An idle, unrenewed entry can be reclaimed once its
lease expires.

## Dead letters

Set `Subscription.DeadLetter` to send exhausted failures to a dedicated
stream per topic and group. By default, failures are reported and acknowledged
after one attempt. Dead-letter storage is opt-in. The script copies the
original Redis fields, records the failure and acknowledges the source in
the same operation. If the dead-letter write fails, the source stays pending.
Source trimming leaves the failure record intact.

```go
page, err := stream.DeadLetters(ctx, "orders.created", "inventory", "", 50)
if err != nil {
    return err
}
for _, item := range page {
    fmt.Println(item.ID, item.Delivery.MessageID, item.FailedAt, item.Reason)
}
```

Pass the final item's `ID` as the exclusive cursor for the next page.
`Delivery.EntryID` identifies the original stream record. An empty group
queries failures from all private subscriptions on the topic. Treat error
reasons and original payloads as application data and restrict access.
The API supports inspection only. Dead letters have no automatic expiration,
deletion or replay.

## Group snapshots

`stream.GroupStats(ctx, topic, group)` reads a named group using a pipeline
of `XINFO GROUPS`, `ZCARD` on the retry schedule and `XLEN` on the dead-letter
stream. Allow those commands when enabling collection. Concurrent changes
can occur between commands. Pending already includes delayed retries. Lag
counts unread messages and is -1 when Redis cannot determine it. The optional
[observe module](../../observe/README.md) exposes cached gauges without
issuing Redis commands on scrapes.

## Retention and operations

No automatic trimming runs. Schedule an explicit call per topic, for example
`stream.TrimBefore(ctx, "orders.created", time.Now().Add(-24*time.Hour))`.
It returns the number removed and an error. The cutoff uses the Redis entry
timestamp in milliseconds. A script protects the first unread and oldest
pending ID of every group, including offline and temporary groups. Only the
safe prefix below the cutoff is removed. No groups means no trimming.
Run during suitable maintenance windows because an exact trim and group
inspection run atomically on the Redis server.

Keys use `<prefix>:{<base64url-topic>}:stream` with unpadded base64url of the
normalized topic. The companion `:modes` hash, per-group `:delays` sorted
sets, `:leases` hashes and `:dlq:` streams share its cluster slot. Reserve
these keys for the adapter. Redis must allow stream, hash, sorted-set,
script, TIME, TYPE and temporary key cleanup commands.
Use XINFO GROUPS, XINFO CONSUMERS and XPENDING to investigate stalled groups.
Named groups use `g:` and temporary groups use `tmp:`. A crash can leave
a temporary group that prevents trimming. Verify the subscriber is gone
and its pending work can be discarded before an administrator removes
that specific temporary group with XGROUP DESTROY. Never delete a consumer
that still owns pending work.
