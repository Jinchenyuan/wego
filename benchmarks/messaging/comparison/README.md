# Wego Messaging comparison

This standalone Go module compares the local Wego Messaging checkout with
Watermill and two minimal native baselines. It does not change the framework
dependency graph. See the [results](REPORT.md), [individual measurements](results.csv)
and [summary statistics](summary.csv) and [中文分析](FINDINGS.zh-CN.md).

The [P1 results](p1/REPORT.md) and [analysis](p1/FINDINGS.zh-CN.md)
cover automatic retry buffer reuse and acknowledgement batching.

The [payload lifetime report](lifetime/REPORT.md) compares the three
ownership changes, the final implementation and Watermill payload controls.
See [reproduction instructions](#payload-lifetime-experiments).

The [Memory reuse report](reuse/REPORT.md) covers mixed batches, the
idle cache and internal allocations. See [reproduction instructions](#memory-reuse-experiments).

The [Redis M2 measurements](redis-m2/REPORT.md) use a fresh baseline and
candidate in the same Redis container. Replay the paired windows with
`python3 -B redis_m2.py redis-m2/results.csv` from this directory.

## Findings from the initial comparison

- At 128 B Wego Memory processed 1.17–1.64 times the GoChannel rate over
  the four concurrency levels. At C8, median P99 fell from 158 to 96 µs
  and allocated bytes per publication fell from 1,880 to 1,130. GoChannel
  had the lower median latency at C8 (3.78 vs 6.34 µs).
- At 64 KiB and C8 the default Wego Memory rate fell to 33,516 Ack/s
  versus 470,242 for GoChannel. The [publisher](../../../messaging/service.go)
  clones the message and the [consumer](../../../messaging/stream/memory/consumer.go)
  makes another copy for at-least-once delivery. Wego allocated 131,931
  bytes per publication. GoChannel shares the payload and allocated 1,881.
  See the sender-buffer experiment in the report before applying this
  difference to applications that reuse their input. At 64 KiB and C8,
  giving the sender immediate reuse reduced the GoChannel/Wego ratio
  from 14.03× to 2.05×. Wego still used about 64 KiB more per message.
- At 128 B the Wego Redis rate was 28% below Watermill at C1 and 22%
  below it at C8. C32 was close. At C128 Wego reached 33,469 Ack/s,
  3.07 times Watermill and 98.8% of go-redis. At that concurrency
  Watermill's throughput had dropped from its C32 result. Its client
  reported 897 goroutines at C128 versus 132 for Wego, and its Redis
  process used almost one core. This is a comparison of these reader
  configurations. It does not establish a maximum for either library.
- With no subscribers the three Redis adapters published 31.6–32.4k/s
  at C8. Look first at read and settlement costs. Wego performs a
  [recovery check](../../../messaging/stream/redis/recovery.go) before
  reading fresh work and [validates ownership](../../../messaging/stream/redis/scripts/settle.lua)
  on settlement. Batching reduces client calls from 3.95 per publication
  at C1 to 2.02 at C128. Counting calls alone misses work inside Lua.
- For an immediate retry at C8 Wego Redis completed 4,688 messages/s
  and Watermill completed 11,586. Watermill redelivers locally while
  Wego changes pending ownership in Redis. A local retry would change
  recovery semantics. No durability equivalence is implied.

## Reproduce

Use Linux, Go 1.26.12, Bash, Python 3.9 or later and Docker. The runner owns
an ephemeral Redis 7.4.0 instance on a random loopback port. Allow at least
2 GiB for Redis plus space for the Go toolchain and clients. Avoid concurrent
builds, other benchmark runs and shared Redis instances.

```bash
cd benchmarks/messaging/comparison
export GOWORK=off GOTOOLCHAIN=go1.26.12
go mod tidy -diff
go mod verify
go vet ./...
go test -race ./...
python3 -B -m unittest test_summary
./run.sh race
./run.sh smoke
out=$(mktemp -d)
./run.sh full "$out"
./run.sh ownership "$out"
python3 -B summarize.py "$out" "$out/report"
```

A full run takes roughly 100 minutes. The runner prints the output directory.
The matrix, extras and soak phases can also run separately with the same
output directory. Reusing a directory skips completed cases. Resume only
with identical code, dependencies and hardware. Failed children leave a
partial file. Each successful process produces one JSONL file. The report
rejects incomplete or duplicate data. Rebuild the report from the archived
raw CSV with `python3 -B summarize.py results.csv "$out/report"`.

## Environment and workload

The published run used an Intel Core i7-12700F host, Linux amd64, Go 1.26.12,
GOMAXPROCS=4 and Wego commit `39280b8`. The main matrix pins
[Watermill v1.5.3](https://github.com/ThreeDotsLabs/watermill/tree/v1.5.3),
[Watermill RedisStream v1.4.5](https://github.com/ThreeDotsLabs/watermill-redisstream/tree/v1.4.5)
and [go-redis v9.18.0](https://github.com/redis/go-redis/tree/v9.18.0).
Redis runs with AOF and snapshots disabled, a 2,100 MiB memory cap and
no eviction. Results describe local request/response traffic. An XACK
confirms processing in Redis and provides no disk durability guarantee.

- The runner executes one fresh process at a time and rotates implementation
  order across repetitions. One second of warmup precedes each three-second
  window. The window includes final drain. Five repetitions cover 128 B,
  1 KiB, 4 KiB and 64 KiB at 1, 8, 32 and 128 publishers for each of six
  implementations. The 480 measurements exclude setup, teardown and the
  race detector. No tracing or metrics exporters run in timed tests.
- Each publisher has one message outstanding. It creates a unique decimal
  ID before timing, reuses the same immutable byte pattern and waits for all
  required completions before the next publish. All handlers validate the
  full payload. Slots reject unexpected IDs, extra attempts and duplicate
  completions. The client aborts on missing completions via a watchdog.
  This closed loop does not measure an open-loop saturation limit.
- Independent subscription groups receive one copy each. Fanout uses two
  groups or subscriptions with C8 each. Competition uses two Wego services
  with four workers each. Watermill Redis and native Redis already need one
  reader per worker, so the competition test counts the two sets of four
  readers within their shared group. It checks distribution rather than
  introducing a new topology for those adapters. GoChannel has no named
  group and the channel baseline has no group management API.
- Retry deliberately rejects attempt one and accepts attempt two. Watermill
  uses local Nack redelivery. Wego settles a retry on its stream. Native
  adapters implement neither retry policy nor pending recovery. Publish-only
  uses no subscribers and one command per Redis publication. A bare channel
  with no receiver has no corresponding nonblocking publish operation.
- The bounded burst test blocks handlers, sends 2,048 messages from eight
  publishers, then releases handlers and checks every completion. This is
  a fixed-work test with no warmup. It does not overflow the 4,096-message
  Wego memory queue. Extras run five times per supported adapter, 125 runs
  in total. Soak uses one process per adapter, one warmup, then 60 consecutive
  ten-second windows with 128 B payloads and eight workers.

### Supplemental sender buffer reuse experiment

The optional ownership phase adds 45 runs (128 B, 4 KiB and 64 KiB at C8,
five repeats per adapter). It runs through a separate Go test entry point.
The sender may overwrite its data immediately after Publish returns. This
requires one copy on the publish path of GoChannel and the bare channel.
Wego already makes this copy and also clones again on normal at-least-once
delivery. The handler only reads the data. In the default experiment
GoChannel and the native channel can share the sender's immutable slice.
Go's bytes.Equal can also short-circuit when comparing identical addresses.
The extra experiment makes the compared buffers distinct for all three
adapters. It changes both ownership and verification cost and cannot
isolate the cost of a single copy.

## Completion boundaries and costs

| Adapter | Work measured |
| --- | --- |
| Go channel | Buffered channel per group, shared read-only slice and explicit completion from a worker. No serialization, history or recovery. |
| Wego Memory | Service.Publish, named bounded queue, concurrent runtime handlers and the post-settlement middleware hook. Wego owns a copy of the input. |
| Watermill GoChannel | One nonpersistent subscription per group, shared among workers with a 4,096-entry output buffer. Publish is asynchronous. Completion follows successful Message.Ack, before any trailing internal goroutine cleanup. |
| go-redis | XADD of ID and payload, one XREADGROUP reader per worker with COUNT 1, and an XACK result of one. |
| Wego Redis | Service and Redis Streams adapter with its own metadata, batching, lease and retry logic. Completion uses the runtime hook after successful Lua settlement. |
| Watermill Redis | Default marshaller, one subscriber per worker, COUNT 1. A client wrapper per sequential subscription signals completion only when XACK returns one. Message.Ack alone does not release the publisher. |

Redis clients share a per-process pool capped at 320 connections so blocking
reads leave capacity for writes and acknowledgements. Transparent retries
are disabled. Reads request a 20 ms block. Each process gets a unique stream
namespace. After drain, the runner checks stream length, pending and lag,
then trims history between windows. Wego also checks delayed work and dead
letters. For single-group 64 KiB cases a common Lua script runs every 100 ms
during the measurement. It trims only entries older than the oldest pending
ID or last delivered ID. Removed entries count toward the length check.
This bounds peak memory and includes maintenance costs in all three paths.

## Validation notes for the published run

The data set contains 1,010 windows across 136 configurations. All six
10-minute runs completed. The go-redis pool logged a CLOSED connection
warning near the end of 15 Watermill Redis runs. We kept those samples
because the child processes exited successfully and all XACK, stream
length and group-drain checks passed. The warning did not recur in the
Watermill Redis soak. Editing the launcher during the initial long run
caused a shell error after all 611 child results had been written. A
resume run, an independent coverage check and a clean smoke run succeeded.
The supplemental ownership study ran after the main suite.

## CSV conventions

- Each row in `results.csv` is one measured window. Counts represent completed
  publications, validated deliveries including retries, and successful
  completions across groups. Publish-only has zero deliveries and Acks.
  Pending and Lag are zero after validation. These group counters do not
  apply to raw channels. Member0 and Member1 apply only to competition.
- Publish, Delivery and Final columns hold P50/P95/P99/P99.9 in nanoseconds
  from the start of the publish call to return, final handler entry, and
  completion. Final uses the later completion for two groups. Histograms
  use 64 buckets per power of two with lower-edge estimates (under 1.6%
  quantization error). Tail estimates with few observations are noisy.
- CPU and RedisCPU are seconds of user plus system time. CPUPercent is
  client CPU relative to one core. PeakRSSKiB covers the process lifetime.
  Heap and RedisBytes are window-end readings in bytes before cleanup.
  RedisBytes includes retained history and server overhead. Bytes and
  Allocs are Go allocation deltas including adapters and measurement code.
  GC and PauseNS are deltas. Goroutines is a window-end snapshot.
- RedisCommands counts client calls including scripts and excluding commands
  inside Lua. Server INFO and end checks are outside the command count.
  Derived rates use elapsed time including drain. Per-message costs divide
  by publication count. Summary columns give medians and observed Min/Max.
  A zero in an inapplicable field (for example Redis CPU on Memory) is a
  placeholder. Across frameworks the payload ownership, native batching,
  wire fields and reliability features differ. Use the native paths as
  lower-level references, not as interchangeable messaging services.

## P0 experiments

The [P0 results](auto/REPORT.md) compare the original implementation
at `39280b83750a6da391802d6f23cb0d9835d10c77` with the current code.
Both builds use identical public APIs and benchmark drivers. The runner
extracts the baseline modules into a temporary directory, then builds
against them with a separate Go modfile. Use a checkout with that commit
available locally.

```bash
# Run from benchmarks/messaging/comparison on Linux.
export GOWORK=off GOTOOLCHAIN=go1.26.12
out=$(mktemp -d)
./run.sh p0-race "$out"
./run.sh p0 "$out"
python3 -B p0_report.py "$out/p0-auto" "$out/report"
```

The two builds alternate in adjacent processes for three rounds of seven
workloads, followed by six extra rounds at 64 KiB and 128 workers on
Memory to check for a regression. Each process warms up for one second
and measures for three.
The Redis cases cover named groups and a private subscription. Both check
pending entries and lag using the physical group after draining. Race
checks add fanout, retry and burst workloads and use shorter timings.

The [earlier prototype measurements](p0/REPORT.md) are archived separately.
The shared read-only payload and cross-instance recovery polling experiments
changed application guarantees and have been removed. Replay their original
CSV with `python3 -B p0_report.py --archive p0/results.csv "$out/archive"`.

## P1 experiments

The P0 working tree included uncommitted source files. The runner applies
[p0.patch](p1/p0.patch) to a temporary copy of the original commit used by
the P0 experiments. This reproduces the production source used as the P1
baseline without modifying the checkout. The original commit is also
measured separately for 64 KiB at 128 workers to check the earlier regression.

```bash
# Run from benchmarks/messaging/comparison with a fresh output directory.
export GOWORK=off GOTOOLCHAIN=go1.26.12
out=$(mktemp -d)
./run.sh p1-race "$out"
./run.sh p1 "$out"
./run.sh p1-soak "$out"
python3 -B p1_report.py "$out" "$out/report"
# Regenerate just the report and tables from the archived measurements.
python3 -B p1_report.py p1/results.csv "$out/replay"
```

Each P0/P1 pair runs in alternating order in separate processes. The runner
adds Watermill for selected workloads and tests the time to drain 2,048
messages with blocked handlers on Redis. Short race runs add competing
consumers, fanout and retries. Two separate processes stress Memory and
Redis concurrently for ten minutes each. These stress results are excluded
from the serial comparisons. Keep the client and server on an otherwise
idle machine for the serial tests.

To inspect contention, allocations and CPU separately from the comparison,
use the same workload under the Go test profiler. Run from this module,
substituting a separate profile output directory for each build.

```bash
for n in 8 128; do
  WEGO_PROFILE_WORKERS=$n GOMAXPROCS=4 go test -run '^TestMemoryProfile$' \
    -o "$out/profile.test" -cpuprofile "$out/$n.cpu" -memprofile "$out/$n.mem" \
    -mutexprofile "$out/$n.mutex" -mutexprofilefraction 10 \
    -blockprofile "$out/$n.block" -blockprofilerate 100000 .
  go tool pprof -top "$out/$n.cpu"
  go tool pprof -top -alloc_space "$out/$n.mem"
done
```

## Payload lifetime experiments

Use Go 1.26.12, Python 3 and an isolated Redis 7.4 server configured as in
`run.sh`. Run the following from this module. The benchmark writes random
namespaces on the specified server and deletes them after each run.

```sh
export GOWORK=off GOMAXPROCS=4 GOTOOLCHAIN=go1.26.12
export WEGO_REDIS_ADDR=127.0.0.1:6379
out=$(mktemp -d)
python3 -B lifetime.py "$out"
python3 -B lifetime.py --replay lifetime/results.csv "$out/replay"
```

The runner extracts commit `39280b83750a` into temporary directories
and applies `base.patch` to restore the pre-change P1 production sources.
Each additional patch builds on the previous one in the order `publish`,
`source`, `parallel`, `provisional`, `wide`. The final comparison rebuilds the
current checkout.
It runs independently of the earlier diagnostic pass. Replaying the CSV
validates every window and regenerates the summary without a server.

The mixed case cycles through 128 B, 4 KiB and 64 KiB using the message ID.
The Watermill `compare` case uses a separate verification buffer, while
`clone` allocates an independent payload per send. Neither adds retry
isolation. For allocations on the early exits use `go test -run '^$'
-bench BenchmarkSkippedPublish -benchmem` in the memory stream package.
The P1 profiling commands above also work on the lifetime builds.

## Memory reuse experiments

Run from this module with a dedicated Redis instance as described above.
The runner reconstructs all measured production versions in temporary
directories. The six lifetime patches through `wide` plus
`reuse/before.patch` reproduce the preceding P0 workspace. The `mix`,
`cache` and `objects` patches are cumulative. The last version is used for
the final comparison. Replaying the CSV needs no server.

```sh
export GOWORK=off GOMAXPROCS=4 GOTOOLCHAIN=go1.26.12
export WEGO_REDIS_ADDR=127.0.0.1:6379
out=$(mktemp -d)
python3 -B reuse.py "$out"
python3 -B reuse.py --replay reuse/results.csv "$out/replay"
```

For a Linux host with the same CPU topology, add
`--split-cpus 0,1,2,3,4,5 6,7,8,9 --tail-cpus 6,7` to measure the remaining Memory cases
in parallel with the Redis matrix after the fixed sizes. Pin the dedicated
Redis server to the second set during the parallel comparison. The tail
shard starts `pressure` and `headers` on CPUs 6–7 after Redis finishes. Restore
normal affinity for the ten-minute soak. Use `--resume` with the same output
directory and options after an interruption. Each completed process is saved
atomically to `results.csv`. An interrupted soak restarts from its first window.
Use `python3 -B reuse.py --isolate reuse/results.csv "$out"` on an idle host
to repeat each out-of-tolerance comparison for five additional pairs. The
diagnostic runs are stored separately in `isolated.csv`.

The `pressure` case cycles through 1, 4, 32, 64, 128 and 256 KiB by ID.
The `headers` case checks a caller field and an injected field. The consume
hook changes its snapshot and the handler verifies both original fields.

To profile both builds without affecting the throughput runs, use a fresh
temporary directory. The profile script takes a compiled test binary, an
output prefix and an optional text output directory.

```sh
work=$(mktemp -d)
python3 -B -c 'from reuse import build, Path; import sys; build(Path(sys.argv[1]))' "$work"
for version in before objects; do
  go test -c -modfile="$work/$version/base.mod" -o "$work/$version.test" .
  bash reuse/profile.sh "$work/$version.test" "$work/$version" "$work/profiles"
done
(cd ../../../messaging && go test -run '^$' -bench '^BenchmarkSnapshotReuse$' -benchmem -benchtime=200ms -count=5 ./stream/memory)
```
