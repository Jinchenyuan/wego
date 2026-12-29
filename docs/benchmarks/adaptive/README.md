# Wego RPC P0 实例隔离实验

2026-12-26 · Apple M3 · macOS arm64 · Go 1.26.0 · 基线 `ef6bb54`

P2C、Adaptive 与隔离策略的组合效果见 [P1 选路实验](routing.md)。
多实例故障、恢复和遥测开销见 [P2 规模验证](scale.md)。

本实验使用内存注册中心、两个真实 TCP 监听端口和默认轮询。客户端与两个服务实例运行在同一进程中。调用经过服务发现和多路复用连接池，使用 JSON 整数回显并校验返回值。未接入 etcd、数据库或外部追踪，未开启方法级全局熔断器。

## 慢实例与恢复

[故障测试](../../../benchmarks/rpc/adaptive/failure_test.go)先预热，再让 B 的 get 等待 100 ms，遇到取消则提前结束。客户端期限为 20 ms。前六次串行请求交替命中 A、B，三次超时均计入触发阶段。随后用 8 个并发调用方各发 20 次请求。以下结果来自三轮竞态检测，均使用默认隔离参数。

| 轮次 | 关闭时成功数 | 开启后成功数 | 从首个请求到隔离 | 隔离至首次成功探测 | 隔离至 B 第三次成功 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 | 80/160 | 160/160 | 64.2 ms | 527.0 ms | 551.5 ms |
| 2 | 80/160 | 160/160 | 62.0 ms | 600.7 ms | 624.9 ms |
| 3 | 80/160 | 160/160 | 64.6 ms | 464.9 ms | 487.8 ms |

开启后，隔离窗口内 B 收到 0 次请求。算上触发阶段，每轮成功 163/166 次。恢复阶段取消 B 的延迟，每隔约 5 ms 发一次调用。B 连续两次探测成功后恢复，表中最后一列包括等待下一次轮询的时间。实际恢复速度取决于冷却抖动、业务到达频率和选择策略。

`TestAllProvidersTimeout` 把阈值调为 1，让两个实例的 get 都超时。两个独立客户端均在各自观察到超时后返回 `discovery.ErrUnavailable`，ping 仍然成功。另有[传输层测试](../../../rpc/direct/outlier_test.go)覆盖断连去重、半开并发上限、旧结果、实例替换及方法状态容量。

## 健康流量

[测量代码](../../../benchmarks/rpc/adaptive/healthy_test.go)使用 32 并发、GOMAXPROCS=4。每个进程先预热 4,096 次，执行 GC，再测 131,072 次调用。三组运行顺序遍历六种排列，重复两遍。表中各指标独立取 12 轮中位数，P99 先在每轮内计算。内存分配包含客户端和服务端。详见[原始样本](samples.csv)。

| 模式 | QPS | P99 μs | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| 基线 | 228,610 | 409.62 | 1,257.15 | 24.15 |
| P0 关闭 | 223,957 | 424.92 | 1,257.65 | 24.15 |
| P0 开启 | 230,226.5 | 407.08 | 1,257.35 | 24.15 |

与基线相比，关闭时吞吐降低 2.04%，P99 增加 3.73%。开启时吞吐增加 0.71%，P99 降低 0.62%。两组都满足吞吐下降和 P99 增幅不超过 5% 的目标。各轮数据存在波动，不能据此推断启用隔离会提升吞吐。

## 选址开销

同一台机器上运行八实例选址与释放基准，使用默认 GOMAXPROCS=8。每组测五次，取中位数。六种内置选择器均为 0 B/op、0 allocs/op。首次创建方法状态和隔离时重建候选集合不属于稳态测量。

| 策略 | 基线 ns/op | 关闭 ns/op | 开启 ns/op |
| --- | ---: | ---: | ---: |
| RoundRobin | 17.17 | 15.39 | 24.88 |
| Random | 20.20 | 19.20 | 28.17 |
| WeightedRoundRobin | 41.12 | 39.28 | 55.21 |
| LeastInFlight | 20.79 | 16.83 | 28.15 |
| ConsistentHash | 158.90 | 153.60 | 170.70 |
| ByID | 81.90 | 76.95 | 97.97 |

## 从仓库根目录复测

使用 Go 1.26、Python 3 和包含基线提交的 Git 仓库。性能对比单独运行，避免与竞态测试争用 CPU。

```sh
dir=benchmarks/rpc/adaptive
WEGO_OUTLIER_BENCH=1 go test -v -race -count=3 -run 'Test(SlowProvider|AllProvidersTimeout)' "./$dir"
go test -run '^$' -bench '^Benchmark(Outlier)?Selector$' -benchmem -benchtime=300ms -count=5 ./rpc/direct

out=$(mktemp -d)
mkdir -p "$out/base/$dir"
git archive ef6bb54 | tar -x -C "$out/base"
cp "$dir/healthy_test.go" "$out/base/$dir/"
(cd "$out/base" && go test -c -o "$out/before" "./$dir")
go test -c -o "$out/current" "./$dir"
python3 "$dir/compare.py" "$out/before" "$out/current" > "$out/samples.csv"
```
