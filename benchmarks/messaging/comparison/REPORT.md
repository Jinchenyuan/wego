# Messaging benchmark results

See the [method and environment](README.md), [raw windows](results.csv) and [summary](summary.csv). Each matrix cell is the median of five independent runs. Ranges span the observed minimum and maximum. Latencies are medians of per-run quantiles in microseconds. Ack/s counts confirmed deliveries, including both groups in fanout. A native channel completion means the handler has returned.

## End-to-end delivery

Ratios divide Wego throughput by the named comparator. Values above 1 favor Wego. The native baselines omit framework features. A higher rate does not imply stronger delivery guarantees. The results apply only to these workloads.

### Memory

| Bytes / workers | Wego Memory | GoChannel | Go channel | vs Watermill | vs native | Wego P99 | Watermill P99 | Native P99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 128 B / 1 | 496,221 | 317,632 | 1,657,782 | 1.56× | 0.30× | 10.62 | 17.92 | 0.58 |
| 128 B / 8 | 542,103 | 464,223 | 1,636,114 | 1.17× | 0.33× | 96.26 | 157.70 | 19.97 |
| 128 B / 32 | 687,612 | 473,135 | 1,608,236 | 1.45× | 0.43× | 311.30 | 483.33 | 20.74 |
| 128 B / 128 | 803,382 | 491,364 | 1,597,007 | 1.64× | 0.50× | 655.36 | 1,490.94 | 21.50 |
| 1024 B / 1 | 410,514 | 310,109 | 1,635,787 | 1.32× | 0.25× | 11.90 | 18.18 | 0.60 |
| 1024 B / 8 | 458,010 | 462,305 | 1,620,469 | 0.99× | 0.28× | 137.22 | 161.79 | 20.22 |
| 1024 B / 32 | 570,565 | 491,743 | 1,688,644 | 1.16× | 0.34× | 446.46 | 458.75 | 19.71 |
| 1024 B / 128 | 727,327 | 498,242 | 1,683,429 | 1.46× | 0.43× | 811.01 | 1,474.56 | 20.22 |
| 4096 B / 1 | 248,542 | 322,768 | 1,689,734 | 0.77× | 0.15× | 18.94 | 17.41 | 0.55 |
| 4096 B / 8 | 292,500 | 474,460 | 1,676,699 | 0.62× | 0.17× | 290.82 | 155.65 | 19.46 |
| 4096 B / 32 | 359,477 | 497,674 | 1,671,988 | 0.72× | 0.21× | 557.06 | 446.46 | 19.97 |
| 4096 B / 128 | 533,113 | 507,551 | 1,646,631 | 1.05× | 0.32× | 999.42 | 1,425.41 | 20.22 |
| 65536 B / 1 | 41,522 | 325,705 | 1,666,918 | 0.13× | 0.02× | 151.55 | 17.41 | 0.58 |
| 65536 B / 8 | 33,516 | 470,242 | 1,615,667 | 0.07× | 0.02× | 794.62 | 159.74 | 20.48 |
| 65536 B / 32 | 68,529 | 510,994 | 1,632,610 | 0.13× | 0.04× | 1,163.26 | 442.37 | 20.48 |
| 65536 B / 128 | 71,151 | 518,876 | 1,645,686 | 0.14× | 0.04× | 3,211.26 | 1,409.02 | 20.22 |

Throughput columns show Ack/s. Each comparison has the same maximum number of outstanding publications. See the raw rows for client and Redis CPU.

### Redis Streams

| Bytes / workers | Wego Redis | Watermill Redis | go-redis | vs Watermill | vs native | Wego P99 | Watermill P99 | Native P99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 128 B / 1 | 2,086 | 2,891 | 3,131 | 0.72× | 0.67× | 753.66 | 589.82 | 524.29 |
| 128 B / 8 | 9,381 | 11,991 | 12,623 | 0.78× | 0.74× | 1,458.18 | 1,228.80 | 1,163.26 |
| 128 B / 32 | 20,778 | 20,980 | 31,338 | 0.99× | 0.66× | 2,752.51 | 2,686.98 | 1,916.93 |
| 128 B / 128 | 33,469 | 10,907 | 33,882 | 3.07× | 0.99× | 6,488.06 | 19,660.80 | 7,471.10 |
| 1024 B / 1 | 2,042 | 2,802 | 2,939 | 0.73× | 0.69× | 761.86 | 598.02 | 548.86 |
| 1024 B / 8 | 9,122 | 11,885 | 12,064 | 0.77× | 0.76× | 1,523.71 | 1,212.42 | 1,212.42 |
| 1024 B / 32 | 20,894 | 20,227 | 30,646 | 1.03× | 0.68× | 2,654.21 | 2,719.74 | 2,015.23 |
| 1024 B / 128 | 31,238 | 11,209 | 35,464 | 2.79× | 0.88× | 6,815.74 | 18,350.08 | 6,815.74 |
| 4096 B / 1 | 2,053 | 2,945 | 3,150 | 0.70× | 0.65× | 778.24 | 589.82 | 507.90 |
| 4096 B / 8 | 8,110 | 11,092 | 11,590 | 0.73× | 0.70× | 1,687.55 | 1,359.87 | 1,245.18 |
| 4096 B / 32 | 16,963 | 17,437 | 26,246 | 0.97× | 0.65× | 3,112.96 | 3,178.50 | 2,293.76 |
| 4096 B / 128 | 23,300 | 10,387 | 27,527 | 2.24× | 0.85× | 8,650.75 | 19,922.94 | 8,192.00 |
| 65536 B / 1 | 1,784 | 2,310 | 2,717 | 0.77× | 0.66× | 892.93 | 737.28 | 622.59 |
| 65536 B / 8 | 5,229 | 7,978 | 8,817 | 0.66× | 0.59× | 2,555.90 | 2,048.00 | 1,884.16 |
| 65536 B / 32 | 8,182 | 10,369 | 13,165 | 0.79× | 0.62× | 6,488.06 | 5,832.70 | 5,046.27 |
| 65536 B / 128 | 8,917 | 6,597 | 10,607 | 1.35× | 0.84× | 20,971.52 | 31,457.28 | 21,233.66 |

Throughput columns show Ack/s. Each comparison has the same maximum number of outstanding publications. See the raw rows for client and Redis CPU.

## Selected configurations

CPU is client process time per publication in µs. Commands count Redis client calls per publication, excluding operations internal to Lua.

### Single group · 128 B, C8

| Implementation | Ack/s | Range | P50 | P95 | P99 | P99.9 | B/msg | Allocs/msg | CPU µs | Commands |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Wego Memory | 542,103 | 522,188–551,181 | 6.34 | 53.25 | 96.26 | 299.01 | 1,130 | 10.14 | 4.00 | — |
| GoChannel | 464,223 | 433,933–479,303 | 3.78 | 65.02 | 157.70 | 417.79 | 1,880 | 28.07 | 6.90 | — |
| Go channel | 1,636,114 | 1,578,840–1,654,435 | 0.54 | 4.00 | 19.97 | 46.59 | 8 | 1.00 | 1.82 | — |
| Wego Redis | 9,381 | 9,086–9,730 | 819.20 | 1,228.80 | 1,458.18 | 1,900.54 | 3,645 | 65.64 | 110.81 | 2.349 |
| Watermill Redis | 11,991 | 11,850–12,457 | 630.78 | 1,007.62 | 1,228.80 | 1,622.02 | 4,900 | 78.03 | 110.22 | 3.000 |
| go-redis | 12,623 | 11,501–13,287 | 589.82 | 933.89 | 1,163.26 | 1,556.48 | 2,080 | 44.00 | 95.04 | 3.000 |


### Two groups · 128 B, C8

| Implementation | Ack/s | Range | P50 | P95 | P99 | P99.9 | B/msg | Allocs/msg | CPU µs | Commands |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Wego Memory | 709,939 | 688,609–738,387 | 17.41 | 41.47 | 90.11 | 364.54 | 2,090 | 16.58 | 6.87 | — |
| GoChannel | 735,992 | 716,706–757,379 | 14.72 | 46.08 | 145.41 | 409.60 | 2,395 | 35.03 | 9.65 | — |
| Go channel | 2,393,008 | 2,236,591–2,476,071 | 3.52 | 21.25 | 36.35 | 74.75 | 8 | 1.00 | 2.88 | — |
| Wego Redis | 14,805 | 14,359–15,305 | 1,040.38 | 1,540.10 | 1,867.78 | 2,326.53 | 6,371 | 117.99 | 157.83 | 3.760 |
| Watermill Redis | 18,331 | 17,958–19,228 | 835.58 | 1,294.34 | 1,540.10 | 1,982.46 | 8,017 | 130.05 | 156.11 | 5.000 |
| go-redis | 20,174 | 19,364–20,466 | 753.66 | 1,163.26 | 1,392.64 | 1,769.47 | 3,592 | 76.01 | 128.26 | 5.000 |


### Competing readers · 128 B, C8

| Implementation | Ack/s | Range | P50 | P95 | P99 | P99.9 | B/msg | Allocs/msg | CPU µs | Commands |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Wego Memory | 589,855 | 582,624–604,054 | 6.08 | 26.37 | 77.82 | 270.34 | 1,109 | 10.09 | 4.37 | — |
| Wego Redis | 9,479 | 9,339–9,828 | 811.01 | 1,228.80 | 1,507.33 | 1,966.08 | 3,925 | 72.78 | 119.79 | 2.638 |
| Watermill Redis | 12,037 | 11,583–12,368 | 630.78 | 983.04 | 1,179.65 | 1,589.25 | 4,901 | 78.03 | 109.87 | 3.000 |
| go-redis | 12,587 | 12,288–12,655 | 589.82 | 933.89 | 1,146.88 | 1,474.56 | 2,080 | 44.01 | 94.69 | 3.000 |


### One immediate retry · 128 B, C8

| Implementation | Ack/s | Range | P50 | P95 | P99 | P99.9 | B/msg | Allocs/msg | CPU µs | Commands |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Wego Memory | 322,101 | 316,841–332,134 | 11.90 | 83.97 | 135.17 | 397.31 | 2,146 | 18.37 | 6.42 | — |
| GoChannel | 297,148 | 288,253–303,114 | 6.91 | 103.42 | 192.51 | 417.79 | 2,247 | 32.06 | 9.66 | — |
| Wego Redis | 4,688 | 4,623–4,874 | 1,622.02 | 2,359.30 | 2,818.05 | 3,571.71 | 6,555 | 119.27 | 189.87 | 3.732 |
| Watermill Redis | 11,586 | 11,452–12,120 | 655.36 | 1,032.19 | 1,277.95 | 1,605.63 | 5,269 | 82.03 | 117.13 | 3.000 |

### Publish without subscribers · 128 B, C8

Memory discards these publications. Redis stores them. No native channel row is shown because there is no receiver. Compare within each backend only.

| Implementation | Publish/s | P50 µs | P99 µs | B/msg |
| --- | ---: | ---: | ---: | ---: |
| Wego Memory | 7,434,832 | 0.14 | 3.01 | 136 |
| GoChannel | 1,686,258 | 0.81 | 79.87 | 1,276 |
| Wego Redis | 31,639 | 235.52 | 548.86 | 992 |
| Watermill Redis | 31,864 | 233.47 | 540.67 | 1,782 |
| go-redis | 32,362 | 229.38 | 532.48 | 566 |

### Blocked handlers · 2,048 messages, 128 B, C8

All handlers wait until the last publish returns. Drain time starts when the gate opens. This bounded burst does not establish an overload limit.

| Implementation | Drain ms | Min ms | Max ms | Peak RSS MiB |
| --- | ---: | ---: | ---: | ---: |
| Wego Memory | 2.67 | 2.51 | 2.83 | 13.0 |
| GoChannel | 1.39 | 1.23 | 1.73 | 24.0 |
| Go channel | 0.47 | 0.45 | 0.51 | 13.0 |
| Wego Redis | 172.34 | 170.66 | 193.00 | 13.0 |
| Watermill Redis | 83.61 | 81.54 | 88.76 | 14.1 |
| go-redis | 122.75 | 119.61 | 152.87 | 13.0 |

## Sender buffer reuse · C8

A separate study allows the sender to reuse its buffer after Publish. GoChannel and the native channel clone the payload once on the publish path. Wego already takes ownership of a copy. A single read-only handler compares the full payload against a distinct slice in all three paths. The two sets of runs are independent, so small differences can reflect host variability.

| Payload / adapter | Default Ack/s | Reuse Ack/s | Reuse P99 µs | Reuse B/msg | Reuse allocs/msg |
| --- | ---: | ---: | ---: | ---: | ---: |
| 128 B / Wego Memory | 542,103 | 541,289 | 97.28 | 1,131 | 10.15 |
| 128 B / GoChannel | 464,223 | 466,205 | 161.79 | 2,009 | 29.08 |
| 128 B / Go channel | 1,636,114 | 1,584,047 | 20.48 | 136 | 2.00 |
| 4096 B / Wego Memory | 292,500 | 285,336 | 286.72 | 9,064 | 10.14 |
| 4096 B / GoChannel | 474,460 | 356,437 | 274.43 | 5,982 | 29.12 |
| 4096 B / Go channel | 1,676,699 | 719,199 | 72.70 | 4,104 | 2.00 |
| 65536 B / Wego Memory | 33,516 | 32,708 | 786.43 | 131,929 | 9.89 |
| 65536 B / GoChannel | 470,242 | 67,153 | 966.66 | 67,426 | 29.16 |
| 65536 B / Go channel | 1,615,667 | 95,317 | 540.67 | 65,545 | 2.00 |

## Ten-minute stability runs

60 consecutive ten-second windows per implementation, 128 B and C8. Rate uses total completions divided by total measurement time. Peak RSS is the process high-water mark. Redis memory is the largest window-end reading in MiB.

| Implementation | Completions | Ack/s | P99 µs | Worst P99 µs | CPU % | RSS MiB | Redis MiB | Goroutines | GC cycles |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Wego Memory | 333,949,175 | 556,581 | 95.23 | 97.28 | 215.9 | 15.0 | — | 11–11 | 138794 |
| GoChannel | 266,823,233 | 444,704 | 188.42 | 194.56 | 320.2 | 21.1 | — | 10–43 | 242937 |
| Go channel | 981,569,742 | 1,635,946 | 19.97 | 20.74 | 294.0 | 13.8 | — | 9–9 | 5242 |
| Wego Redis | 5,711,683 | 9,519 | 1,458.18 | 1,671.17 | 103.3 | 15.3 | 18.1 | 12–12 | 11942 |
| Watermill Redis | 7,186,610 | 11,977 | 1,212.42 | 1,277.95 | 132.7 | 15.6 | 22.6 | 57–57 | 13880 |
| go-redis | 7,565,478 | 12,608 | 1,146.88 | 1,196.03 | 119.7 | 14.4 | 21.6 | 9–9 | 7717 |

Every retained run completed its ID, attempt, payload and drain checks. No unexpected duplicate or missing completion was observed in these runs. These checks do not cover broker crashes, message persistence or network partitions.
