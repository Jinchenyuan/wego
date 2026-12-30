# Scheduler observability

This optional module provides a Prometheus registry, OpenTelemetry tracing
and structured logging for [Wego Scheduler](../README.md). The core module
uses only the standard library. All instrumentation is opt-in.

## Standalone setup

Install the adapter in your Go module. Go also resolves the Scheduler core.

```sh
go get github.com/Jinchenyuan/wego/scheduler/observe@v0.1.0
```

Run the [memory example](example/main.go) from the repository root to see
the producer context, a separate execution trace ID and Prometheus samples.

```sh
go run -C scheduler/observe ./example
```

This example uses a store that implements `scheduler.StatsProvider`. Register
handlers and start the resulting service as usual. The application owns the
HTTP server, tracer provider and store.

```go
import (
    "log/slog"
    "net/http"
    "time"

    "github.com/Jinchenyuan/wego/scheduler"
    "github.com/Jinchenyuan/wego/scheduler/observe"
)

func instrument(store scheduler.Store, mux *http.ServeMux) (*scheduler.Service, error) {
    metrics := observe.NewRegistry()
    tracing := observe.Tracing(nil) // Use the global OpenTelemetry provider.
    logging := observe.Logging(slog.Default(), 500*time.Millisecond)
    svc, err := scheduler.New(
        scheduler.WithStore(store),
        scheduler.WithNamespace("orders"),
        scheduler.WithObserver(metrics),
        scheduler.WithStoreStats(30*time.Second),
        scheduler.WithScheduleMiddleware(tracing, logging),
        scheduler.WithExecuteMiddleware(tracing, logging),
    )
    if err != nil {
        return nil, err
    }
    mux.Handle("/metrics", metrics.Handler())
    return svc, nil
}
```

For separate producers and workers, install schedule middleware on the
producer and execute middleware on each worker. See the
[Mesa configuration](../../docs/guides/scheduler.md#observability) for
shared HTTP and telemetry infrastructure.

## Trace and log policy

- Install a recording provider to export spans. Scheduling creates a
  `scheduler.schedule` producer span under the caller's context. Tracing
  reserves the W3C `traceparent`, `tracestate` and `baggage` headers. It
  removes caller-supplied values from the task copy before injection.
- Each attempt, including a retry, creates a new `scheduler.execute`
  consumer root span. A span link points to the original producer when a
  valid trace context is present. Each attempt has its own sampling decision
  and covers handler execution and settlement.
- Baggage is off by default. Use `observe.WithBaggage(true)` on both sides
  only if the metadata can be stored with the task. Worker startup baggage
  is cleared. Traces omit task keys, payloads, arbitrary headers and raw
  error messages.
- Logging emits warnings on failures and on successes at or above the
  threshold. A nonpositive threshold logs only failures. Install logging
  after tracing to include trace and span IDs. Logs include the task ID
  and outcome, and omit the key, payload, headers and raw errors.
- The core runtime error callback is independent. Its default slog output
  includes error text. Set `scheduler.WithErrorHandler` to apply a custom
  redaction policy. Keep sensitive details out of handler errors because
  the store can retain the last failure.

## Metrics

`Registry.Snapshot()` returns an independent map of Prometheus sample keys
and values. Both the map and HTTP endpoint use local state only. Names start
with `wego_scheduler_`. Durations and delays have `_sum` and `_count` suffixes
for computing averages.

| Suffix | Meaning |
| --- | --- |
| `scheduled_total`, `schedule_duration_seconds` | Validated schedule calls, including rejected or failed creations |
| `claims_total`, `claimed_tasks_total`, `claim_duration_seconds` | Poll requests, tasks returned and time per claim request |
| `in_flight`, `execution_delay_seconds` | Active local attempts through settlement and lateness relative to RunAt |
| `executions_total`, `handler_duration_seconds` | Finished attempts by overall result and time in the handler, zero on middleware rejection |
| `settlements_total`, `retries_total`, `failures_total` | Settlement calls by operation and result, successful retry and terminal failure writes |
| `lease_extensions_total`, `lease_extension_duration_seconds`, `lease_lost_total` | Extension attempts and ownership losses during extension or settlement |
| `runtime_errors_total` | Runtime errors by operation, including startup failures |
| `store_pending`, `store_due`, `store_scheduled` | Pending tasks split into due and future work |
| `store_running`, `store_expired` | Running tasks and the subset with expired leases |
| `store_oldest_due_delay_seconds` | Age of the oldest due pending task, zero if none |
| `stats_collection_errors_total`, `stats_last_success_timestamp_seconds` | Snapshot failures and last successful Unix timestamp |

Labels use service and namespace, plus task type, operation and result where
applicable. Results are `ok`, `error`, `timeout`, `canceled`, `panic` or
`lease_lost`. Use stable task types. The registry allows 1,024 label
combinations including a shared `_other` bucket for overflow, invalid UTF-8
or values over 128 bytes. Store gauges are skipped on overflow. Task IDs,
keys, worker IDs and arbitrary errors never become labels.

Queue snapshots count **all task types in the namespace**. Use one collector
per shared queue where possible. When replicas report the same queue,
aggregate gauges with `max` to avoid double counting. Failed reads leave the
previous gauges intact. Monitor the success timestamp for stale data.

## Local measurements

These measurements predate the [lazy lease renewal optimization](../../benchmarks/scheduler/README.md#runtime-optimization).
Use the end-to-end matrix there for current observability scenarios.

Go 1.26.12, Linux amd64, Intel Core i7-12700F, GOMAXPROCS=4. Each row is
the middle run by ns/task across three 200 ms samples. A single worker
processes pre-created 256-byte tasks in memory, in batches of up to 512.
Timing includes startup, claims, a minimal handler, settlement and shutdown.
Trace cases extract injected headers. No exporter, log sink or periodic
snapshot runs in these measurements.

| Execution mode | ns/task | tasks/s | B/task | allocs/task |
| --- | ---: | ---: | ---: | ---: |
| Disabled | 3,406 | 293,597 | 2,156 | 16 |
| Empty middleware with finish hook | 3,549 | 281,739 | 2,203 | 17 |
| Metrics | 4,787 | 208,899 | 2,155 | 16 |
| Tracing, never sample | 6,001 | 166,625 | 4,443 | 40 |
| Tracing, always sample | 7,046 | 141,918 | 6,075 | 44 |
| Metrics and always-sampled tracing | 7,970 | 125,476 | 6,075 | 44 |

In a separate core benchmark, disabled instrumentation kept allocations at
16 per task with one or eight workers and 33 with one immediate retry.
A local PostgreSQL 15.4 container with 1,000 due tasks took 0.55 ms per
namespace snapshot in the median run. Queue size, contention, handler time
and exporters will affect application results.

```sh
GOMAXPROCS=4 go test -C scheduler/observe . -run '^$' -bench BenchmarkObservation -benchmem -benchtime=200ms -count=3
# Set WEGO_POSTGRES_TEST_DSN to a test database for the next command.
GOMAXPROCS=4 go test -C scheduler/store/postgres . -run '^$' -bench StoreStats -benchmem -benchtime=200ms -count=3
```
