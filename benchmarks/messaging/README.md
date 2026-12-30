# Wego Messaging benchmarks and reliability drills

Run from the repository root with Go 1.26 and Docker. Use a **dedicated**
Redis instance. Benchmarks add retained stream history and can consume
significant memory and I/O. Each case cleans up its own random namespace.

```sh
docker run -d --rm --name wego-messaging-bench -p 127.0.0.1:6379:6379 redis:7.4.0 \
  redis-server --save "" --appendonly yes --appendfsync everysec \
  --maxmemory 512mb --maxmemory-policy noeviction
export WEGO_REDIS_ADDR=127.0.0.1:6379 GOMAXPROCS=4
export OUT="$(mktemp -d)"
bash benchmarks/messaging/run.sh smoke
bash benchmarks/messaging/run.sh core | tee "$OUT/core.log"
bash benchmarks/messaging/run.sh matrix | tee "$OUT/matrix.log"
bash benchmarks/messaging/run.sh profile
go tool pprof -top -alloc_space "$OUT/Redis.mem"
bash benchmarks/messaging/run.sh stress
bash benchmarks/messaging/run.sh restart
bash benchmarks/messaging/run.sh soak
docker stop wego-messaging-bench
```

Normal CI checks short runs for correctness without a machine-specific speed
threshold. The manual **Messaging benchmarks** workflow captures longer runs,
logs and CPU, heap, mutex and block profiles. The restart drill always starts
its own Redis container with AOF and fsync on every write. Only that container
receives SIGKILL. It is restarted with its existing data and deleted afterwards.

## Measurement method

- `core` measures 128-byte messages at concurrency 1 and 8. Each of five runs
  warms up for 60 ms and measures for 500 ms plus drain. `smoke` runs one
  100 ms window. `matrix` takes one 300 ms sample at each combination of
  128 B, 1 KiB or 64 KiB and 1, 8, 32 or 128 workers. Additional scenarios
  use 128 B and 8 workers. Treat individual matrix rows as exploratory.
- One publisher per worker keeps one message outstanding until the consume
  middleware finishes. IDs are unique within each run. The handler checks
  payload length. The completion hook checks ID, attempt number, action and
  settlement errors. Each measured window drains before verifying group state.
  A closed loop limits outstanding work and can hide overload. The separate
  burst test fills the queue while one group is blocked.
- In [results.csv](results.csv), `pub_ns`, `deliver_ns` and `final_ns` are
  P50/P95/P99 in nanoseconds from just before Publish to its return, the
  start of the final consume attempt and completion after settlement.
  Histograms use 64 buckets per power of two, reporting the lower edge
  (under 1.6% quantization error). Fanout counts both groups for delivery
  and uses the later completion for final latency. Compete runs two services
  sharing a group with four workers each.
- `publish_s` counts completed publications per second. Delivery and Ack
  rates follow from validated attempts and groups. Retry and Delayed fail
  once before success. Delayed requests 5 ms. DeadLetter fails permanently.
  AtMostOnce and DeadLetter have no successful Ack. Metrics uses a registry.
  Tracing samples every span locally without an exporter. All adds metrics
  and a logger with a one-second slow threshold and discarded output.
- Bytes and allocations per publication are Go process deltas, including
  the harness. Heap is the window-end Go heap in bytes, GC counts cycles
  during the window. Commands count go-redis requests per publication,
  including script calls and excluding commands executed inside Lua.
  The pool has 64 connections, transparent retries disabled and a 20 ms
  requested read block. Memory capacity is 4,096 messages per group.
- `BenchmarkStream` uses a fixed ID. Publish has no subscribers, so memory
  retains nothing while Redis persists each entry. RoundTrip uses one manual
  consumer and waits for Ack. `BenchmarkObserve` signals inside the handler.
  Use the runtime measurements above for latency through Ack.
- `soak` runs the backends in separate processes concurrently for 60 ten-second
  windows. Each process samples group state halfway through each window.
  Redis trims safely after drain. Retained history, disk growth without
  trimming and open-loop overload require separate sizing tests.

## Reliability checks

| Injection | Verified behavior |
| --- | --- |
| 32 publishers, 4,096 IDs, two groups with 16 workers each | Fast group completed while slow group was blocked. Slow group had 4,080 unread and 16 pending. Memory rejected overflow. After release both groups drained with one completion per ID per group. |
| 128 simultaneous Stop calls during 32 active memory handlers | All callers observed successful shutdown, 32 handlers finished and no work remained. |
| Two simulated XREADGROUP disconnects, then success | The Redis runtime resumed and stayed ready. Four consecutive failures made the runtime fail with the unread entry intact. |
| Successful Redis Ack with an injected lost reply | Exactly one Ack executed, pending reached zero and the runtime exposed the ambiguous outcome as terminal. |
| Kill and restart a separate Redis with AOF | Of five entries, the confirmed entry stayed confirmed, one stayed in the dead-letter stream, unread work arrived on attempt one, and abandoned and delayed work arrived on attempt two. The scheduled retry respected the five-second delay. Pending returned to zero. |
| Mesa stream failure during handling | [Fault isolation test](../../integration/messaging/messaging_test.go) verified readiness returned 503 while liveness, business HTTP, metrics, RPC and a second Messaging component remained available. |

Use idempotent handlers. The tests check specific failure sequences and
do not establish exactly-once delivery. The restart drill verifies local
AOF recovery under its explicit persistence settings. Replication, failover
and production network latency are outside this run.

## Local comparison

Tested on Linux amd64, Intel Core i7-12700F, Go 1.26.12,
`GOMAXPROCS=4`, Redis 7.4.0 in Docker over loopback with AOF every second.
These measurements predate the module rename. The baseline is a snapshot of
the phase-seven implementation.
The same harness ran against both builds in separate passes on this host.
Other host activity and Redis scheduling can affect timing. The figures are
local observations with a minimal handler, unsuitable as service-level targets.

### Publish through Ack

Medians of five 128-byte runs with observability off. Latency is the median
of the per-run percentiles in microseconds. Each cell shows before → after.

| Stream | Workers | Ack/s | Change | P50 µs | P95 µs | P99 µs | Bytes/message | Allocs/message | Client commands/message |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Memory | 1 | 329,504 → 505,932 | +53.5% | 1.26 → 0.92 | 3.62 → 1.79 | 13.57 → 10.37 | 1,349 → 1,263 | 14 → 11 | 0 |
| Memory | 8 | 464,539 → 543,288 | +17.0% | 6.85 → 6.53 | 64.00 → 50.69 | 113.66 → 95.23 | 1,297 → 1,207 | 13.15 → 10.11 | 0 |
| Redis | 1 | 1,654 → 2,047 | +23.8% | 532 → 430 | 836 → 623 | 1,081 → 811 | 5,536 → 5,248 | 110.01 → 101.90 | 4.000 → 3.947 |
| Redis | 8 | 7,389 → 9,066 | +22.7% | 1,032 → 819 | 1,475 → 1,212 | 1,720 → 1,458 | 4,336 → 3,736 | 80.20 → 65.69 | 2.508 → 2.351 |

### Ten-minute run

Both optimized backends ran simultaneously at concurrency eight with 128-byte
messages. Other validation jobs overlapped part of this run. CPU and RSS
are for each Go test process only, excluding the Redis server. The P99
column gives the median and worst window P99 in milliseconds.

| Stream | Completed | Median Ack/s | P99 ms | Process CPU | Peak RSS KiB | Sampled heap MiB | GC cycles | Goroutines |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Memory | 246,465,900 | 417,113 | 0.147 / 0.197 | 192% | 16,840 | 1.01–3.54 | 112,991 | 13 |
| Redis | 4,341,052 | 7,391 | 1.982 / 4.391 | 86% | 17,820 | 2.01–3.66 | 9,225 | 14 |

All 60 windows on each backend drained without outstanding messages,
duplicate completions or sequence errors. Goroutine counts were constant
at the sampling points. Mid-window lag and pending stayed within the
eight-message window. This run used the optimized data paths before the
idle renewal loop was extracted into a helper and the large-message read
hint was added. Core and matrix results use the final implementation.

### Isolated operations and profiles

Five-run medians for 128-byte manual operations and instrumentation.
The idle scan uses 128 inactive lease slots and excludes timer scheduling.

| Operation | Time before → after | Allocations before → after |
| --- | ---: | ---: |
| Memory publish, no groups | 140.3 → 78.2 ns | 1 → 1 |
| Memory manual round trip | 485.2 → 413.9 ns | 7 → 5 |
| Redis publish | 138.2 → 122.9 µs | 18 → 14 |
| Redis manual round trip | 567.5 → 440.7 µs | 103 → 76 |
| Memory publish with metrics | 388 → 276 ns | 1 → 1 |
| Memory publish with tracing | 1,528 → 1,105 ns | 18 → 9 |
| Memory publish with all instrumentation | 1,808 → 1,346 ns | 20 → 11 |
| Idle lease scan | 3,362 → 268 ns | 0 → 0 |

- Memory profiles attributed 7.2% of allocated bytes to list nodes. Linking
  entries and receipts directly removes those allocations. Only exclusive
  at-most-once deliveries can take ownership of the original payload.
  The single-worker path also avoids two channel handoffs. In two profiled
  windows at eight workers, cumulative mutex wait fell from 702 to 531 ms.
  Channel waits and scheduling remained visible in the block and CPU profiles.
- Redis client map parsing accounted for 10% of sampled allocated bytes.
  Compact script responses avoid that map for recognized layouts.
  Nonstandard field ordering still uses the generic decoder. Empty headers
  preserve the distinction between JSON null and an empty object.
  Futex and system calls remained prominent in the client CPU profiles.
- The runtime stores two finish hooks inline and skips locking idle lease
  slots. Tracing caches static span options with a bounded route count.
  Metrics reuses route identities. The burst test drained the slow group at
  a median 752,549 messages/s on memory and 16,141 on Redis over three runs.

### Large messages and run-to-run variation

An initial version read every fresh batch through Lua. In five alternating
comparisons, Redis throughput for 64 KiB at 8, 32 and 128 workers fell
17.6%, 31.0% and 32.4%. The final version checks recovery first and uses a
direct read for fresh entries when the first payload in the previous batch
was at least 16 KiB. This is a per-consumer hint. The first large payload
can still pass through Lua. The cutoff is a heuristic, with measurements
at 1 KiB and 64 KiB on either side.

The table uses the final build and reports median completed publications/s.
The CSV contains all 40 scenarios per build in `matrix`. The `large` and
`verify` suites repeat selected matrix cases in separate processes, alternating
which build went first. Results include cases where throughput fell.

| Case | Single matrix change | 5 pairs (large) | 10 more pairs (verify) |
| --- | ---: | ---: | ---: |
| Memory 64 KiB, 32 workers | −4.9% | 74,804 → 74,139 (−0.9%) | — |
| Memory 64 KiB, 128 workers | −5.1% | — | 79,163 → 77,458 (−2.2%) |
| Redis 64 KiB, 8 workers | +8.9% | 3,601 → 3,767 (+4.6%) | — |
| Redis 64 KiB, 32 workers | −6.2% | 4,936 → 4,654 (−5.7%) | 4,836 → 5,016 (+3.7%) |
| Redis 64 KiB, 128 workers | +5.0% | 5,059 → 5,214 (+3.1%) | — |
| Redis immediate retry, 8 workers | −15.0% | 4,192 → 4,739 (+13.0%) | 4,182 → 4,246 (+1.5%) |

Treat the large-message and retry results as variable. In particular, Redis
64 KiB at 32 workers had a higher median P95 in both paired runs. Memory
still copies the payload for retry isolation. At 64 KiB and 128 workers it
allocated about 132 KB per publication in both builds. Size concurrency
against your handler latency and memory budget. For Redis, allow pool space
for blocked readers, publishers, settlements and lease extension. Monitor
pending, lag, P99 and dead letters under a realistic burst before scaling up.
