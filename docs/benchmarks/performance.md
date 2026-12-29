# Orders RPC baseline after P0

> Archived measurements from before the migration. The current baseline script runs Wego RPC only. See the [Wego RPC guide](../../rpc/README.md) for the current setup.

This report preserves the P1 measurements. Later paired measurements and
reproduction commands cover [HTTP/1 server writes](p2-small/README.md),
[large JSON frames](p2-large/README.md), [generated JSON codecs](p2-codec/README.md)
and [HTTP/1 client transfers](p3-transport/README.md).

Measured on 2026-12-23 on a Linux amd64 VM with an Intel Core i7-12700F,
Go 1.27.1, go-micro v5.19.1 and GOMAXPROCS=4. The tested worktree includes
the uncommitted RPC changes on top of `2f3a4b7`. The module targets Go 1.25.
Use the same toolchain when comparing changes. See the
[earlier phase 2.1 measurements](performance-phase-2.1.md) for the original
timeout and retained heap investigation.

## Findings

- Wego completed all 12 parallel throughput runs. Four of 12 native runs
  returned a 408. Wego sustained a median 23,765 calls/s. The eight successful
  native runs reached 24,703 calls/s. This comparison excludes the failed
  native runs from the speed estimate.
- With the same four connections open, Wego's median live heap stayed near
  2.3 MiB from 40,000 through 160,000 requests. The native median rose from
  52.21 to 181.95 MiB.
- Parallel p99 was 577 µs for Wego and 492 µs for native in the separate
  latency experiment. All latency runs succeeded. The 64 KiB round trip cost
  Wego about 1.42 MB of cumulative allocation per call.

## Throughput and allocations

Each row reports medians across successful processes, including the median
of each run's calls/s. Parallel ns/op measures reciprocal aggregate throughput.
[Raw throughput samples](baseline/throughput.csv) retain the failed rows
with empty timing fields. Native Parallel rounds 3, 5, 6 and 11 each had
one 408. The failure fraction describes processes, not individual requests.

| Scenario | Path | Passed | Calls/s | ns/op | B/op | allocs/op |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Simple | Wego | 6/6 | 4,017 | 248,943 | 25,733.5 | 282 |
| Simple | Native | 6/6 | 4,084 | 244,829.5 | 24,816.5 | 271 |
| Struct | Wego | 6/6 | 3,978 | 251,375.5 | 25,939 | 283 |
| Struct | Native | 6/6 | 4,077 | 245,274.5 | 25,041.5 | 272 |
| Large | Wego | 6/6 | 1,151 | 868,469 | 1,417,076 | 359 |
| Large | Native | 6/6 | 1,216 | 822,090 | 1,383,563.5 | 341 |
| Parallel | Wego | 12/12 | 23,765 | 42,078.5 | 25,436 | 278 |
| Parallel | Native | 8/12 | 24,703 | 40,481.5 | 24,660 | 267 |

## Per-request latency

Each worker warmed up with 50 calls and then timed each synchronous RPC
individually. We sorted durations within each process and took the nearest
rank at each percentile. The table gives the median of six process-level
percentiles. The workload is closed-loop, so it does not measure queueing
under a fixed arrival rate. See [latency samples](baseline/latency.csv).

| Scenario | Path | Calls per run | p50 µs | p95 µs | p99 µs |
| --- | --- | ---: | ---: | ---: | ---: |
| Simple | Wego | 3,000 | 249.0 | 352.0 | 451.5 |
| Simple | Native | 3,000 | 251.2 | 345.0 | 463.5 |
| Struct | Wego | 3,000 | 256.2 | 365.0 | 482.0 |
| Struct | Native | 3,000 | 254.5 | 354.4 | 468.6 |
| Large | Wego | 1,500 | 912.4 | 1,230.1 | 1,419.0 |
| Large | Native | 1,500 | 836.3 | 1,181.3 | 1,389.5 |
| Parallel | Wego | 12,000 | 139.3 | 396.7 | 576.7 |
| Parallel | Native | 12,000 | 140.3 | 309.7 | 492.2 |

## Long-lived connections

Six processes per path each ran 160,000 Get attempts with four workers.
We kept both peers and the same pool alive, forced two GCs at each
checkpoint, read `runtime.MemStats.HeapAlloc`, then wrote the heap profile.
The dial counter wraps only the RPC client transport in this experiment.
The table uses all six processes per path, including checkpoints affected
by timeouts. [Retention samples](baseline/retention.csv) include the run
status, cumulative timeout count, successful dials, open connections and
Go runtime goroutine count at each checkpoint.

| Attempts | Wego live MiB | Native live MiB | Wego pprof MiB | Native pprof MiB | Native ServeConn MiB |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 40,000 | 2.27 | 52.21 | 4.30 | 49.22 | 45.26 |
| 80,000 | 2.28 | 102.68 | 4.05 | 99.52 | 90.88 |
| 160,000 | 2.28 | 181.95 | 4.05 | 193.58 | 183.16 |

All figures are medians. Live MiB uses HeapAlloc. The pprof columns use
sampled `inuse_space`, which has substantial sampling noise on small heaps.
ServeConn counts the cumulative sampled bytes attributed to the native
server's connection loop. Wego had no sampled entry for this frame. A
missing sample is recorded as zero in the CSV. None of these values
measures RSS.

- Wego kept four connections, four total dials and 18 goroutines at every
  checkpoint. Live heap ranged from 2.27 to 2.29 MiB across all 18 readings.
- Native had three or four open connections, four or five total dials and
  17 or 18 goroutines. Rounds 1, 4, 5 and 6 each reported one 408. Those
  runs remained failed. Workers continued with the next operation without
  retrying. Closing a connection can release retained contexts. The two
  timeout-free native processes ended at 194.39 and 192.79 MiB live.
- The increase in the native heap with a nearly constant connection count
  agrees with the earlier ServeConn finding. This experiment covers the
  lifetime of open connections. It cannot establish a permanent leak.

## CPU and allocation profiles

The [profile results](baseline/profiles.csv) give the fraction of sampled
CPU time and allocated bytes with go-micro's JSON codec on the stack.
Serial scenarios used one five-second sample per path. Parallel used three
two-second samples per path. Parallel native rounds 1 and 2 failed with
one 408 each. The following medians use the successful profiles only.

| Scenario | Wego JSON CPU | Native JSON CPU | Wego JSON alloc_space | Native JSON alloc_space |
| --- | ---: | ---: | ---: | ---: |
| Simple | 2.32% | 2.57% | 4.92% | 4.77% |
| Struct | 3.85% | 2.90% | 5.51% | 6.12% |
| Large | 26.55% | 26.79% | 60.42% | 60.51% |
| Parallel | 2.57% | 3.27% | 5.39% | 4.24% |

### Priorities for P2

1. **Small messages.** Profile HTTP response writes and buffered writer
   allocation first. In Wego, `net/http.Header.writeSubset` accounted for
   23.64% of sampled CPU on Simple and a median 41.66% on Parallel.
   Wego's `prepareRPC` accounted for 0.23% and 0.38% respectively. On Simple,
   `bufio.NewWriterSize`, pseudo-socket construction and MIME header parsing
   directly allocated 16.21%, 11.42% and 9.00% of sampled bytes. Measure
   whether a change improves end-to-end throughput without worsening p99,
   and separate upstream transport costs from Wego's own work.
2. **Large messages.** Measure decoder buffer growth and copies with both
   the existing 64 KiB field and a multi-field payload. The decoder's
   `fetch`, `bytes.growSlice` and `io.ReadAll` directly allocated 38.06%,
   21.59% and 21.08% of sampled bytes on Wego Large. `runtime.gcDrain`
   accounted for 24.98% of CPU. Check the impact on B/op and retained
   memory before choosing a specialized codec.

These CPU percentages include callees. Stacks overlap, so the percentages
cannot be added to the JSON shares or converted to elapsed request time.

## Reproduce

Run from the repository root with Bash and Go. Use a new output directory
for each invocation. The runner records the build details, one log per
process, a TSV of outcomes and the pprof files. It finishes each pair even
on failure and exits nonzero if any process failed or skipped. Inspect the
TSV and logs before interpreting results.

```sh
out=$(mktemp -d)
bash benchmarks/rpc/profiling/baseline.sh "$out" all
cat "$out/all.tsv"

go tool pprof -top -cum "$out/orders.test" "$out/profile-Simple-1-wego.cpu"
go tool pprof -top -alloc_space "$out/orders.test" "$out/profile-Large-1-wego.mem"
go tool pprof -top -inuse_space "$out/orders.test" "$out/heap-Parallel-1-wego-160000.mem"
go tool pprof -top -nodefraction=0 -nodecount=0 -focus='go-micro.dev/v5/codec/json[.]' \
    "$out/orders.test" "$out/profile-Large-1-wego.cpu"
```

The optional phase argument also accepts `bench`, `parallel`, `latency`,
`heap` or `profile`. We collected each phase separately. The runner
alternates which path goes first in each pair. Each workload and path uses
a separate process. The throughput benchmark uses one-second measurement
windows. There are six pairs per workload plus six additional Parallel
pairs, added after seeing timeouts in the first six. Profiling runs are
independent of throughput, latency and retention runs.

Both paths use the generated proxy and handler on HTTP/1 loopback with
a memory registry and pooled connections. `BenchmarkOrders` uses Wego's
micro service. `WEGO_BENCH_NATIVE=1` enables `BenchmarkOrdersNative` using
go-micro directly. Simple calls Cancel. Struct and Large call Preview.
Large sends and returns a 64 KiB ASCII string in the ID field. Parallel
calls Get with four workers. The calls use a background context, so these
measurements do not exercise a short caller deadline. There is no live
etcd, tracing, database work or inter-host latency.
