# Orders RPC performance baseline, phase 2.1

> Archived measurements from before the migration. The current baseline script runs Wego RPC only. See the [Wego RPC guide](../../rpc/README.md) for the current setup.

> Historical record. The RPC commands below predate the Wego wrapper. Use
> [the P1 reproduction steps](performance.md#reproduce) for the current benchmarks.

Measured on 2026-12-23 with Go 1.27.1, linux/amd64, Intel i7-12700F,
GOMAXPROCS=4 and go-micro v5.19.1. The module targets Go 1.25. Recheck on
the deployed toolchain because the JSON implementation can differ.

## Decision

Address intermittent timeouts and per-connection retention before changing
the generator. For small messages, investigate response writes and header
handling first. For large messages, measure decoder buffer growth and
transport copies before writing specialized JSON methods. A generated codec
for primitive fields alone would miss most of the measured cost.

## Measurements

The loopback benchmark runs both peers in one process, with the memory
registry, pooled connections and native go-micro HTTP/1 transport. It uses
the generated proxy and handler without Mesa tracing, live etcd, database
work or inter-host latency. Simple calls Cancel, Struct and Large call Preview,
and Parallel calls Get with four workers. Large sends and returns a 64 KiB
ASCII string in an Order. It does not represent a collection of small fields.

| RPC | µs/op | B/op | allocs/op | Codec CPU | Codec allocated bytes |
| --- | ---: | ---: | ---: | ---: | ---: |
| Simple | 254.14 | 24,665 | 271 | 2.17% | 5.76% |
| Struct | 242.85 | 24,913 | 272 | 3.67% | 5.44% |
| Large | 813.52 | 1,332,951 | 328 | 27.97% | 60.21% |
| Parallel | 40.64 | 24,666 | 267 | 2.06% | 5.14% |

Times and allocations are medians of three unprofiled one-second runs.
Parallel uses the first three independent processes, about 24,600 calls/s.
Its time is reciprocal throughput, not single-request latency. One of three
additional one-second processes failed with a 408. The two successful
repeats measured 39.09 and 38.87 µs/op. CPU and allocation percentages come
from separate pprof runs (5 s serial, 2 s parallel), counting samples with
go-micro's JSON codec anywhere on the stack, including its callees. CPU
shares are not percentages of elapsed time. Sampled heap bytes are estimates.

| Codec only | Encode µs | Decode µs | Round trip µs | Round trip B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: |
| Simple | 0.645 | 0.968 | 1.214 | 1,226 | 14 |
| Get | 0.861 | 1.389 | 1.782 | 1,266 | 14 |
| Struct | 0.918 | 1.570 | 2.071 | 1,282 | 14 |
| Large | 68.024 | 253.907 | 345.109 | 666,840 | 40 |

Each row uses the generated request and response. Encode writes both
messages and Decode reads both. Each individual benchmark constructs two
codecs. RoundTrip measures all four operations with just two codecs, one
per peer. The buffers reuse backing storage. Do not add the two isolated
times or subtract them from RPC latency. Medians use three 600 ms runs.

- Small calls spend 24.69% of sampled CPU under HTTP header writes and
  32.91% under syscall.write. These stacks overlap. Under parallel load,
  header writes reach 41.18%. Simple allocation hot spots include buffered
  writers (17.03%), pseudo-sockets (10.89%) and MIME header parsing (9.91%).
- Large calls spend 18.87% of CPU under Codec.ReadBody and 9.01% under
  Codec.Write. The JSON decoder's fetch function alone directly allocates
  38.63% of bytes. bytes.growSlice and io.ReadAll directly allocate another
  22.03% and 21.46%. GC work under runtime.gcDrain accounts for 34.57% of
  CPU. Some growth occurs inside the codec, so these shares overlap the table.
- reflect.Value.call accounts for 0.69% of CPU on Simple and 0.65% on Large,
  including the handler itself. Removing router reflection is low priority.

## Reliability findings

**Occasional 408s.** A five-second Parallel profile returned four timeouts.
The third repetition in a mixed run also logged two 408s despite a final
PASS. The harness now checks sub-benchmark results. A diagnostic stack
snapshot showed a client waiting in http.ReadResponse. No retries were enabled.

In a temporary copy of go-micro, logging the existing-socket branch after
pool.Get in server/rpc_server.go showed an empty key for unary requests.
HTTP canonicalizes Micro-ID to Micro-Id. The server indexes the map using
Micro-ID and can route a new request to a previous socket awaiting cleanup.
Two instrumented five-second runs each observed a collision followed by a
408. With a fallback lookup of Micro-Id for an empty ID, two runs completed
138,078 and 141,051 measured calls without collisions or 408s. This supports
a mechanism for the observed failures, not a guarantee under other loads.

**Retained heap.** Separate fixed-count Parallel processes showed the following
sampled live heap at the end of each run. This is inuse_space, not cumulative
allocation, process RSS, or proof of a permanent leak.

| Calls | Original | ID fallback only | ID fallback + per-request cancellation |
| ---: | ---: | ---: | ---: |
| 40,000 | 52.25 MiB | 50.64 MiB | 4.00 MiB |
| 80,000 | 112.61 MiB | 93.29 MiB | 6.52 MiB |

In v5.19.1, ServeConn defers cancel inside the connection read loop. Each
defer can retain the request context and headers until connection exit.
At 80,000 calls, 103.53 MiB of the original profile traced back to ServeConn,
including 54.53 MiB directly at the header map allocation. The diagnostic
variant moved cancellation into the goroutine running serveReq for normal
unary requests. Each count used one process per variant. These experiments
used a temporary module replacement only. No dependency changes are shipped.
Any production fix needs coverage for errors, streaming and shutdown.

## Reproduce

Run from the repository root. Use separate processes to isolate connection
lifetime and avoid mixing failed parallel repetitions into serial results.

```sh
go test -run='^$' -cpu=4 -bench='^BenchmarkOrdersCodec$' -benchmem -benchtime=600ms -count=3 ./examples/remote
go test -run='^$' -cpu=4 -bench='^BenchmarkOrders$/^(Simple|Struct|Large)$' -benchmem -benchtime=1s -count=3 ./examples/remote
for i in 1 2 3; do
  go test -run='^$' -cpu=4 -bench='^BenchmarkOrders$/^Parallel$' -benchmem -benchtime=1s -count=1 ./examples/remote
done

profiles=$(mktemp -d)
for caseName in Simple Struct Large Parallel; do
  duration=5s
  if [ "$caseName" = Parallel ]; then duration=2s; fi
  go test -run='^$' -cpu=4 -bench="^BenchmarkOrders$/^${caseName}$" -benchtime="$duration" -benchmem \
    -o "$profiles/orders.test" -cpuprofile="$profiles/$caseName.cpu" -memprofile="$profiles/$caseName.mem" ./examples/remote
done
go tool pprof -top -cum "$profiles/Large.cpu"
go tool pprof -top -alloc_space "$profiles/Large.mem"
go tool pprof -top -nodefraction=0 -nodecount=0 -focus='go-micro.dev/v5/codec/json[.]' "$profiles/Large.cpu"
for count in 40000 80000; do
  go test -run='^$' -cpu=4 -bench='^BenchmarkOrders$/^Parallel$' -benchtime="${count}x" \
    -o "$profiles/orders.test" -memprofile="$profiles/$count.mem" ./examples/remote
  go tool pprof -top -inuse_space "$profiles/$count.mem"
done
```

Increase the parallel duration to 5–10 seconds to probe the intermittent
timeouts. Check the output for individual benchmark failures and 408s.
