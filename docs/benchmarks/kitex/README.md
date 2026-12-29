# Wego RPC 与 Kitex 直连性能对照

2026-12-24 · Wego `16b628e` · Kitex v0.16.4 · Linux amd64 · Intel Core i7-12700F 虚拟机 · Go 1.27.1 · GOMAXPROCS=4

**吞吐优势取决于并发度和连接数。** 在 128 并发的订单查询中，双方各跑 100 万次，Wego 用 2 条连接比 Kitex 常规长连接池吞吐高 43.7%，p99 低 30.1%。降到 32 并发，Wego 仍用 2 条连接时吞吐低 11.6%。单独调整连接数后，Wego 用 4 条连接就和 Kitex 接近。

## 主测

Kitex 使用生成客户端、Protobuf 默认的 TTHeader Framed 和常规长连接池，每地址空闲上限从 10 调到 256，避免高并发回收连接。Wego 使用 `direct.NewMuxServer`、`DialPool` 和 `BindProtobuf`。连接数为测量结束时服务端处于 ESTABLISHED 状态的 TCP 连接数。每组交替先后跑 6 轮，取各指标的中位数，变化以 Kitex 为基准。

| 负载 | 并发 | 连接 Kitex / Wego | Kitex QPS | Wego QPS | Wego 吞吐变化 | p99 毫秒 Kitex / Wego |
|---|---:|---:|---:|---:|---:|---:|
| Get | 1 | 1 / 1 | 16,690 | 21,498 | +28.8% | 0.166 / 0.135 |
| Get | 32 | 32 / 2 | 208,839 | 184,636 | −11.6% | 0.499 / 0.512 |
| Get | 128 | 128 / 2 | 190,428 | 271,821 | +42.7% | 2.202 / 1.443 |
| 5% 慢查询 | 32 | 32 / 2 | 103,468 | 100,248 | −3.1% | 5.111 / 5.113 |
| 64 KiB 字节回显 | 4 | 4 / 2 | 16,224 | 28,461 | +75.4% | 0.699 / 0.440 |
| 512 行订单回显 | 4 | 4 / 2 | 8,211 | 10,203 | +24.3% | 1.244 / 1.090 |

- 32 并发的 Get 六轮均为 Kitex 吞吐更高，128 并发六轮均为 Wego 更高。
- 混合负载每 20 次查询有 1 次在服务端睡眠 5 ms。只看快请求，Kitex 和 Wego 的 p99 分别为 0.194 和 0.226 ms。
- 固定负载每毫秒投放 10 个请求，32 并发。两边均完成约 10,000 QPS。从调用开始算，Kitex 和 Wego 的 p99 分别为 0.286 和 0.234 ms。从计划投放时间算，含等待和调度的 p99 分别为 1.364 和 1.316 ms。

## 连接数对结果的影响

32 并发时追加 5 轮，每轮轮换 5 组的起始位置。Wego 从 2 条连接增加到 8 条时，吞吐由 17.9 万升至 21.5 万 QPS。此时比同组 Kitex 高 4.5%，p99 接近。调参结果单列，保留上面的原始对照。

| Get，32 并发 | Kitex 32 条 | Wego 1 条 | Wego 2 条 | Wego 4 条 | Wego 8 条 |
|---|---:|---:|---:|---:|---:|
| QPS | 205,984 | 158,674 | 179,163 | 207,553 | 215,344 |
| p99（ms） | 0.520 | 0.518 | 0.524 | 0.495 | 0.523 |

128 并发时，另选两种支持多路复用的 Kitex 传输，对齐 TCP 连接数。每种连接数跑遍三方的 6 种顺序。表中为 **QPS / p99（ms）**。Kitex gRPC 使用 Kitex 的 HTTP/2 实现。旧版 Mux 已弃用，仅作补充参考。

| 连接数 | Wego | Kitex gRPC | Kitex 旧版 Mux |
|---:|---:|---:|---:|
| 1 | 199,830 / 1.615 | 103,158 / 3.129 | 178,391 / 3.163 |
| 2 | 277,819 / 1.510 | 114,588 / 3.138 | 165,246 / 5.212 |
| 4 | 267,210 / 1.557 | 119,608 / 3.131 | 152,494 / 6.913 |
| 8 | 252,042 / 1.679 | 111,484 / 3.390 | 145,170 / 7.507 |

最终复测中 Wego 的 2 条和 4 条连接相差约 4%，两者在前期试跑中排名曾互换。对类似负载，建议从 2–4 条起测，结合目标 p99 调整。

**旧版 Mux 的限制**　试跑中，Kitex 关闭连接时出现过内部恢复的 panic，并发建连时 `-race` 也报告了 `netpollmux.(*conns).get/put` 的读写冲突。已丢弃相关试跑结果。最终测试先串行填满 Mux 连接池，再进入公共预热流程，退出时先关池，等连接释放后再停服务端。该组的 `first_us` 不代表冷启动。上述处理仅用于测试，未修改 Kitex 源码。

## 百万次复测与资源消耗

128 并发 Get，交替顺序跑 2 轮，每轮每方在同一进程连续测 5 个窗口，每窗口 10 万次。下表为 10 个窗口的中位数。复测用于检查短时重复性，未覆盖长时间运行的情况。

| 传输 | 连接 | QPS | p99（ms） | CPU（μs/次） | 分配字节/次 | 分配次数/次 | 进程文件描述符 |
|---|---:|---:|---:|---:|---:|---:|---:|
| Kitex TTHeader Framed | 128 | 189,629 | 2.161 | 20.94 | 1,421 | 33.5 | 267 |
| Wego | 2 | 272,453 | 1.510 | 13.34 | 1,814 | 28.2 | 12 |

- 小请求下，Wego 每次消耗的进程 CPU 时间低 36.3%，分配字节却多 27.7%。[发送队列](../../../rpc/direct/session.go)可以把已就绪的小帧合并成一次[批量写入](../../../rpc/direct/batch.go)。这有助于解释高并发下的表现。此次没有单独关闭批量写入，无法量化它对总差距的贡献。
- 64 KiB 回显中，Kitex 和 Wego 每次分别分配 291,565 和 135,988 字节。[独立 pprof 采样](profiles.txt)中，Kitex 约 95% 的分配字节集中在 Prutal 的编码追加和解码分配。Wego 将消息[追加到可复用缓冲区](../../../rpc/internal/transport/conn.go)，约 95% 的分配字节来自 Protobuf 字节字段解码。两边的 Protobuf 实现不同，不能把收益全部归给网络传输。
- 512 行订单中，Wego 每次分配约 189 KB，低于 Kitex 的 437 KB，但分配次数更多，约 3,121 次对 1,124 次。分配字节是累计分配量，不代表常驻内存。

## 测试范围与复现

共 201 个计时窗口，8,379,200 次调用，调用失败与响应校验错误均为 0。首调、预热、竞态检查和分配采样均单独进行。四组场景都通过了小规模 `-race` 检查。

- 单机 TCP 回环，客户端和一个服务端位于同一进程，CPU 和分配统计覆盖两端及校验。每组每轮使用独立进程。首调之后共预热 20 × 并发数次，每窗口计时前执行 GC。调用超时 5 秒。无 TLS、压缩、外部服务发现、数据库或追踪导出。结果仅适用于所测 Protobuf 直连配置，未覆盖 Kitex Thrift、跨机网络和完整服务治理。
- 两边的 [订单 IDL](../../../benchmarks/rpc/comparison/kitex/orders.proto) 仅 Go 包路径不同。Get 轮换 1,024 个预生成 ID，64 KiB 回显校验每个字节，512 行订单校验所有字段。复用 [公共计时器](../../../benchmarks/rpc/internal/bench/measure_linux.go)。原始 CSV 中 `connections=0` 表示弹性长连接池，`open_tcp` 为进程最后一个窗口结束后从 `/proc/self/net/tcp` 读出的连接数，持续组的 5 行共用这次读数。
- 测试代码位于独立 Go 模块。Wego 复用 [Google Protobuf 消息](../../../benchmarks/rpc/comparison/kratos/pb/orders.proto)，使用 protobuf-go v1.36.12。为在 Go 1.27 编译共用的 pb 包，本模块选用 grpc-go v1.86.0。Kitex 使用生成代码和 Prutal v0.1.3。生成命令为 `kitex -module github.com/Jinchenyuan/wego/benchmarks/rpc/comparison/kitex orders.proto`。生成器二进制经 `go version -m` 确认为 v0.16.4，生成文件自带注释为 v0.16.3。
- Go 1.27.1 下，Kitex 的依赖 DynamicGo 和 Sonic 在进程启动时提示版本兼容性及 JSON 回退。测试路径使用生成的 Protobuf 接口，未用 JSON 负载或动态泛化调用。其他 Go 版本需重新测量。

从仓库根目录使用 Linux、Go 1.26 以上和 Python 3 运行。采样脚本拒绝覆盖已有文件。

```sh
cd benchmarks/rpc/comparison/kitex
out=$(mktemp -d)
python3 compare.py "$out/samples.csv"
python3 compare.py --pool "$out/pool.csv"
python3 compare.py --scale "$out/scale.csv"
python3 compare.py --steady "$out/steady.csv"
(cd "$out" && python3 -B "$OLDPWD/summarize.py" > summary.csv)
python3 allocations.py > "$out/profiles.txt"
python3 compare.py --race "$out/race.csv"
for group in pool scale steady; do
    python3 compare.py --race "--$group" "$out/race-$group.csv"
done
```

[主测](samples.csv) · [32 并发调参](pool.csv) · [相同连接数](scale.csv) · [百万次复测](steady.csv) · [汇总](summary.csv) · [测试实现](../../../benchmarks/rpc/comparison/kitex/compare_test.go)
