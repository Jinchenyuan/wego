# Messaging observability

The optional `github.com/Jinchenyuan/wego/messaging/observe` module provides
OpenTelemetry middleware, structured logs and a Prometheus text endpoint.
The [core module](../README.md) uses only the Go standard library. All
instrumentation and periodic collection are opt-in.

## Setup

Install the adapter in your application module. Go also resolves the core
Messaging dependency.

```sh
go get github.com/Jinchenyuan/wego/messaging/observe@v0.1.1
```

Run the [standalone example](example/main.go) from this directory with
`go run ./example`. It publishes one message, drains the memory stream and
prints the output of a local HTTP scrape.

For an application with a `stream`, an OpenTelemetry `trace.TracerProvider`,
a `*slog.Logger` and an HTTP mux, configure the service before registering
subscriptions.

```go
registry := observe.NewRegistry()
tracing := observe.Tracing(provider)
svc, err := messaging.New(
    messaging.WithName("orders"),
    messaging.WithStream(stream),
    messaging.WithPublishMiddleware(tracing, observe.Logging(logger, 500*time.Millisecond)),
    messaging.WithConsumeMiddleware(tracing, observe.Logging(logger, time.Second)),
    messaging.WithObserver(registry),
    messaging.WithGroupStats(15*time.Second),
)
if err != nil {
    return err
}
mux.Handle("/metrics", registry.Handler())
```

For multiple services in a process, share a registry and register the HTTP
handler once. An application testing local changes needs
`replace` directives for both the core and observe modules.

## Tracing and logs

Tracing creates a producer span and injects W3C Trace Context and Baggage
into the cloned message headers. Incoming propagation fields on the publish
copy are replaced. Every consumption attempt extracts the original context
and starts a consumer span that ends after settlement. Attempts have separate
spans with the same producer parent. The attributes include topic, group,
attempt and settlement outcome. Keep sensitive data out of baggage because
it travels with the message and may be retained in dead letters.

A nil provider uses the global provider. The application owns SDK setup,
exporters and shutdown. Install logging after tracing to include trace and
span IDs. Logging emits failures and slow completions with service, topic,
group, message ID, attempt, duration and outcome. A nonpositive threshold
disables successful completion logs. The built-in middleware omits payloads,
headers and raw errors. The core runtime error callback is independent.
Use `messaging.WithErrorHandler` to control its logging and redaction.

## Metrics

The HTTP handler reads a local snapshot. Only the service runtime emits
events. Direct stream calls bypass it. Series appear after their first
observation and use the `wego_messaging_` prefix. Duration series expose
`_sum` and `_count` in seconds. Durations include synchronous middleware
entry and exclude completion hooks.

| Metric suffix | Meaning |
| --- | --- |
| `published_total`, `publish_duration_seconds` | Validated publish attempts, including middleware rejection |
| `receive_duration_seconds` | Backend reads including empty polls and cancellation |
| `deliveries_total`, `handler_duration_seconds` | Completed processing attempts by handler outcome |
| `delivery_delay_seconds` | Age since original publication when each attempt starts, including retry delay |
| `in_flight` | Accepted attempts currently processing or settling |
| `settlements_total` | Acknowledgement, retry and dead-letter operations by backend outcome |
| `retries_total`, `dead_letters_total` | Successful retry and dead-letter transitions |
| `lease_extensions_total`, `runtime_errors_total` | Actual lease extension attempts and reported runtime errors |
| `group_lag`, `group_pending`, `group_delayed`, `group_dead_letters` | Latest group backlog snapshot |
| `stats_collection_errors_total`, `stats_last_success_timestamp_seconds` | Failed reads and Unix time of the last successful snapshot |

A failed handler followed by a successful final Ack contributes one failed
delivery and one successful settlement. Available labels are `service`,
`topic`, `group` and, where relevant, `operation` and `result`. Results are
`ok`, `error`, `timeout`, `canceled` or `panic`. Message IDs, consumers and
error text never become labels. The registry keeps up to 1024 distinct
service/topic/group combinations with each label at most 128 bytes. Overflow
is grouped under `_other`. Group snapshot gauges are omitted for overflow
because each gauge needs an unambiguous group.

## Optional group snapshots

`WithGroupStats(0)` selects a 15-second interval. Omit this option to disable
polling. A registry alone creates no background workers. Collection requires
an observer and a stream implementing `messaging.StatsProvider`. One goroutine
per running service visits only registered named groups, starting immediately
and then periodically. Reads are sequential with a timeout of the smaller of
the interval and five seconds per group. Shutdown cancels the collector and
waits for it to exit. A failed read preserves the previous snapshot and
increments the failure counter. Check snapshot age before relying on a gauge.

Memory reports ready and pending lengths. Redis uses a pipeline per group.
Delayed entries are already included in Redis pending. Unknown Redis lag
omits the lag gauge. Multiple service instances can observe the same Redis
group, so avoid summing their snapshots.

## Measure overhead

```sh
go test -race ./...
go test -run '^$' -bench BenchmarkObserve -benchmem -benchtime=1s -count=3
```

The benchmark uses a fixed ID, 128-byte payload and the memory stream.
Publish measures a stream with no subscribers. PublishConsume uses one worker
and waits for each handler notification. Tracing always samples with no
exporter. All adds the registry and slow logging with a one-second threshold.
Periodic collection, HTTP scrapes and network I/O are outside the benchmark.

One local run on Linux amd64 with Go 1.26.12, an Intel Core i7-12700F and
`GOMAXPROCS=4` produced these medians over three runs. These figures measure
local instrumentation cost. Scheduling affects the two-goroutine handoff,
so small timing differences between tracing configurations can vary.

| Mode | Publish ns/op | B/op | allocs/op | PublishConsume ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Baseline | 142.4 | 135 | 1 | 1,918 | 1,063 | 9 |
| Metrics | 374.1 | 135 | 1 | 3,135 | 1,063 | 9 |
| Tracing | 1,512 | 2,047 | 18 | 8,734 | 5,957 | 46 |
| All | 1,775 | 2,247 | 20 | 8,260 | 6,357 | 50 |
