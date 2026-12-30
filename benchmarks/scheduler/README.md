# Wego Scheduler benchmarks and recovery drills

## Reproduce the runs

Run these commands from the repository root with Go 1.26 and Docker.
Use a dedicated PostgreSQL test database. The harness creates a random
schema per case, applies the existing Scheduler migration and removes that
schema on cleanup. The restart drill owns a separate disposable container.

```sh
id=$(docker run -d --rm -p 127.0.0.1::5432 -e POSTGRES_PASSWORD=wego_test postgres:15.4)
until docker exec "$id" pg_isready -h 127.0.0.1 -U postgres -d postgres; do sleep 1; done
export WEGO_POSTGRES_TEST_DSN="postgres://postgres:wego_test@$(docker port "$id" 5432/tcp)/postgres?sslmode=disable"
export GOMAXPROCS=4 OUT="$(mktemp -d)"
bash benchmarks/scheduler/run.sh smoke
bash benchmarks/scheduler/run.sh core | tee "$OUT/core.out"
bash benchmarks/scheduler/run.sh matrix
bash benchmarks/scheduler/run.sh profile
go tool pprof -top -alloc_space "$OUT/Memory.mem"
go tool pprof -top "$OUT/Postgres.cpu"
bash benchmarks/scheduler/run.sh stress
bash benchmarks/scheduler/run.sh restart
bash benchmarks/scheduler/run.sh soak
docker stop "$id"
```

Push and PR checks run the short smoke test in the PostgreSQL job. The
manual **Scheduler benchmarks** workflow collects longer runs, raw CSV,
logs and CPU, allocation, mutex and blocking profiles. Correctness checks
are independent of machine speed. Set `OUT` to a different directory per
build to preserve prior measurements.

## What the numbers measure

- **End to end.** A submitter calls Schedule on a running service and waits
  for the final Complete or Fail write before submitting again. There is
  one submitter per worker. A lease wrapper records completion immediately
  after the store returns. The timed window includes scheduling and drain.
  After timing, the harness checks task IDs, terminal states, attempts,
  failure counts, empty active queues and returned pool connections.
- **Rates and latency.** In [results.csv](results.csv), `schedule_s` counts
  tasks per second. Execution and successful settlement rates use verified
  attempt counts, including one extra Retry write in the retry case.
  Schedule latency runs from submission to return. Delay measures first
  handler entry relative to RunAt. Final latency runs from submission to
  the terminal write, including any intentional delay. Percentiles use
  nearest rank in nanoseconds. Bytes and allocations per task use Go process
  deltas including the harness. Heap is the final sample in bytes and GC
  counts collections within the window.
- **Core.** Five samples per backend with 256-byte payloads and one or eight
  workers. Memory uses 16,384 tasks per sample and PostgreSQL uses 256.
  The closed loop limits outstanding work. Short samples include initial
  connection and scheduler warm-up. Smoke uses 32 tasks per case.
- **Matrix.** Each backend runs 12 immediate cases across payload sizes
  and worker counts. Memory limits 64 KiB cases to 512 tasks. Additional
  scenarios use 256 bytes and eight workers. Delay runs 128 tasks scheduled
  20 ms ahead. Retry fails once with zero backoff. Fail terminates after
  one failure. Renew holds eight handlers for 1.1 s with 900 ms leases
  and checks for successful extensions. Compete splits eight workers across
  two services sharing a store. Metrics enables a registry, Tracing samples
  every span locally, and All also enables logging with a one-second slow
  threshold and discarded output. No remote exporter runs.
- **Runtime only.** The separate Go runtime benchmarks process preloaded
  tasks, including startup and shutdown. They exclude submission and the
  end-to-end timing wrapper. Memory uses a minimal handler and batches up
  to 512. RetryOnce includes one immediate retry per task.

## Local results

Linux amd64, Intel Core i7-12700F, Go 1.26.12, GOMAXPROCS=4. PostgreSQL
15.4 ran in Docker over loopback with default durability settings. Each
test pool allowed 32 open and 16 idle connections. Worker polling used
5 ms in the end-to-end tests. The phase-six baseline was a local snapshot
of the working tree. Both binaries used the same harness. Five paired
runs alternated build order. Each column reports its own median across
runs. The ten-minute soak ran concurrently on this host.

### End-to-end comparison

| Store | Workers | Tasks/s before | Tasks/s after | P50 after | P95 after | P99 before | P99 after |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Memory | 1 | 134,799 | 134,891 | 2.65 µs | 14.61 µs | 35.39 µs | 31.75 µs |
| Memory | 8 | 185,126 | 199,141 | 19.71 µs | 82.48 µs | 181.54 µs | 174.74 µs |
| PostgreSQL | 1 | 63.8 | 63.6 | 15.16 ms | 19.01 ms | 21.17 ms | 22.95 ms |
| PostgreSQL | 8 | 323.4 | 335.3 | 23.06 ms | 28.13 ms | 33.62 ms | 32.89 ms |

At eight workers the Memory rate increased 7.6% and the PostgreSQL rate
increased 3.7%. Single-worker throughput changed by less than 1% on both
stores. The single-worker PostgreSQL P99 increased in this comparison.
Each 256-task sample has only three observations at or above P99.

Two further five-pair comparisons isolated the single-worker PostgreSQL
case. The first reversed the initial build order during the soak. The
second ran after the soak ended. The original 1.78 ms P99 increase did
not repeat at that magnitude. The optimized build had a slightly higher
median P99 in both checks. Treat small differences as workload dependent.

| CSV build prefix | Tasks/s before → after | P99 before → after |
| --- | ---: | ---: |
| `check-` during the soak | 65.6 → 61.2 | 22.89 → 23.06 ms |
| `idle-` after the soak | 98.8 → 98.8 | 13.92 → 14.13 ms |

### Runtime optimization

The original worker started a goroutine and ticker for every attempt.
The worker now arms a timer and starts the renewal loop only when the
first extension is due. A callback already in progress must return before
settlement. Slow extensions remain independent across workers.

Memory runtime medians from five 500 ms samples per build, taken separately
before the soak, show the effect on preloaded tasks.

| Scenario | Tasks/s before | Tasks/s after | Bytes/task before → after | Allocations/task before → after |
| --- | ---: | ---: | ---: | ---: |
| Single | 291,253 | 333,454 | 2,155 → 2,019 | 16 → 14 |
| Eight workers | 363,770 | 402,017 | 2,261 → 2,143 | 16 → 14 |
| Retry once | 145,562 | 159,674 | 4,419 → 4,147 | 33 → 29 |

Preloaded PostgreSQL runtime medians over five 300 ms runs were 146.4
→ 142.0 tasks/s with one worker and 445.3 → 451.6 with eight. The
baseline ran before the soak and the optimized build ran after it.
These separate runs provide no clear evidence of a database throughput
improvement.

### Profile findings and sizing

- The Memory allocation profile attributed about a third of allocated bytes
  to payload copies. These protect caller and handler snapshots. The mutex
  profile showed contention around creation, claim and settlement. A single
  exploratory 256-byte sample reached 218,455 tasks/s at 32 workers.
  Raising concurrency to 128 yielded 207,349 tasks/s and increased P99
  from 0.69 ms to 2.53 ms.
- In a PostgreSQL fixture with 9,900 completed and 100 due tasks, the actual
  claim SQL used both partial indexes and primary-key lookups. EXPLAIN
  ANALYZE reported 0.50 ms for 16 rows inside a rolled-back transaction.
  This excludes commit and network latency. Profile the real data
  distribution before changing indexes.
- PostgreSQL 256-byte samples at 32 and 128 workers reached 1,018 and
  1,578 tasks/s respectively. Pool waits rose from 2 to 440 per run
  and P99 rose from 52.9 ms to 127.6 ms. The latter sample covers only
  two tasks per lane. Start with a worker count below the connection
  budget and leave room for producers, lease renewals and other users.
  Watch pool waits, oldest due delay, expired leases and tail latency.
- Set lease duration above expected scheduler pauses and database stalls.
  Allow headroom for renewal every third of the lease. Pick polling intervals
  according to the latency budget for delayed work and external producers.
  The short benchmark interval increases idle database traffic.

## Reliability checks

| Experiment | Verification |
| --- | --- |
| Burst on both stores | 32 submitters, 4,096 tasks, two services. Blocking all 32 workers left 4,064 pending tasks. Memory rejected overflow. Every accepted task then completed on attempt one. |
| Concurrent shutdown | 128 Stop calls drained 32 active handlers. Forced cancellation on both stores left an unconfirmed attempt recoverable after expiry. |
| Lost replies | A wrapper returned an error after a successful Complete, Retry or Fail. Each store persisted the expected state, the service exposed a terminal error and no write was repeated. |
| Pool starvation | Holding the only connection caused startup to time out. Releasing it allowed startup and execution. Shutdown canceled a poll waiting for the same connection. |
| Worker process death | A child was killed inside its handler. The replacement recovered the same task on attempt two with zero confirmed failures and a retry budget of one. |
| PostgreSQL crash | Only the drill's own container received SIGKILL. Four claim failures made the watcher unready. A fresh service recovered from the same volume. Completed, failed and canceled tasks remained terminal. Queued, interrupted and retrying tasks kept their IDs and failure budgets. |
| Mesa isolation | A failed Scheduler changed readiness to 503. Liveness, business HTTP, metrics, RPC and another Scheduler remained operational. |

Use idempotent handlers. Recovery can repeat external effects after a crash.
The database drill exercises local crash recovery with a persistent volume.
Replication and cross-region failover require separate tests.

## Ten-minute soak

Two processes ran concurrently with eight workers each, 256-byte tasks
and a target submission every 10 ms in Memory or 20 ms in PostgreSQL.
Each process sampled once per ten seconds and verified every submitted
key against its stored ID, terminal status, attempt and failure count
after shutdown. See [all 120 samples](soak.csv).

| Store | Submitted | Succeeded on first attempt | Max pending / running / expired at sample time | Goroutines | Final Go heap |
| --- | ---: | ---: | ---: | ---: | ---: |
| Memory | 60,000 | 60,000 | 0 / 0 / 0 | 12 | 53.9 MiB |
| PostgreSQL | 30,000 | 30,000 | 0 / 1 / 0 | 13–15 | 7.2 MiB |

Both queues drained. The PostgreSQL pool recorded zero waits and returned
all connections after shutdown. Sampling can miss short spikes. These
rates exercise steady operation below saturation.

`retained` counts confirmed submissions, including terminal records.
Memory holds the task history until Close, and the test keeps a separate
ID map for verification. Its heap peaked at 79.4 MiB during sampling.
Budget for retained records when using Memory and set an explicit capacity.
The PostgreSQL heap column covers only the Go client process. Check table
and index growth separately when sizing a persistent deployment.
