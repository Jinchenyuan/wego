# HTTP, TCP and middleware validation

These are local observations for the W2 transport changes. Both sets of
benchmarks used the same Apple M3, darwin/arm64, Go 1.27.5 and GOMAXPROCS=4.
The baseline uses the pre-change code with the benchmark harness from
`0058328`. The updated measurements use `b20284e`. Each entry is the median
of five samples. HTTP uses Gin and httptest. TCP uses loopback with 128-byte
messages. Small timing differences can reflect run-to-run variation.

| Benchmark | Before ns/op | After ns/op | Before B/op | After B/op | Before allocs/op | After allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| HTTP, no metrics or access log | 1487 | 1467 | 3345 | 3257 | 39 | 37 |
| HTTP, metrics only | 1536 | 1510 | 3345 | 3257 | 39 | 37 |
| HTTP, metrics and access log | 2898 | 2878 | 4605 | 4517 | 67 | 65 |
| Rate limiter with Gin | 120.7 | 121.0 | 208 | 208 | 4 | 4 |
| TCP, parallel persistent connections | 7464 | 7518 | 0 | 0 | 0 | 0 |
| TCP, dial and one round trip | 63879 | 67296 | 2013 | 2178 | 34 | 37 |

The short-connection workload took about 5.3% longer and allocated three
additional objects per operation. This workload includes connection setup,
an echo exchange and close. Persistent connections kept zero allocations
per measured round trip. Idle timers and capacity limits were disabled in
both TCP benchmark runs.

## Reproduce the benchmarks

From the repository root, run these commands in each checkout on the same
machine. Keep the toolchain and load settings fixed.

```sh
export GOWORK=off GOMAXPROCS=4 GOTOOLCHAIN=go1.27.5
go test -run '^$' -bench 'Benchmark(HTTPRequestMiddleware|TCPRoundTrip|RateLimit)$' \
  -benchmem -count=5 -benchtime=300ms ./transport/http ./transport/tcp ./middleware
go test -run '^$' -bench '^BenchmarkTCPConnect$' -benchmem -count=5 \
  -benchtime=300x ./transport/tcp
```

## Reliability checks

- Run `go test -race -count=1 -cover . ./transport/http ./transport/tcp ./middleware`.
  Local statement coverage was 98.3% for HTTP, 92.9% for TCP and 99.3% for middleware.
- Repeat the focused lifecycle and admission tests with `-race -count=100`.
  Include active traffic across idle deadlines, simultaneous stop calls,
  forced Mesa shutdown, handler panic recovery and capacity reuse.
- For a local resource check, a separate race-enabled process ran five
  warmup rounds followed by 75 rounds with 64 concurrent TCP clients and
  four echoes each. Each round created a listener and joined all handlers.
  After warmup and at the end, the process had six open file descriptors
  and one goroutine. After garbage collection the live heap was 244248 bytes
  at warmup and 284072, 278552 and 283528 bytes at the three 25-round
  checkpoints. These samples cover only the short reuse check.
