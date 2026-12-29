# P2 第一项　合并小报文 HTTP/1 响应写入

> 本文记录迁移前的测试。旧版适配器及其专用脚本见提交 `caea317`。当前用法见 [Wego RPC 指南](../../../rpc/README.md)。

此报告保留第一项完成时的结果。当前代码还包含[第二项大报文优化](../p2-large/README.md)，下方的 overlay 仅切换 HTTP/1 写入逻辑。

2026-12-23 在本机回环上对照 P1 的 Wego 和本次改动。六轮中，Simple 耗时中位数下降 40.7%，四并发吞吐提高 96.4%，两个场景的 p99 和每次分配均下降。保留本轮改动。

## 改动与边界

go-micro v5.19.1 的 `httpTransportSocket.sendHTTP1` 将 `http.Response.Write` 的输出直接交给连接。状态行和多个响应头会拆成许多次写入。服务端适配器（`transport/micro/rpc_http.go`） 用 `transport.NetListener` 包装连接，等 go-micro 接管 HTTP/1 连接并成功读取首条消息后，再启用每连接 1 KiB 的写缓冲。每次发送都在同一把锁内写完整帧并刷新，较大的响应可以多次写出。写入或刷新失败时关闭连接，避免把残留数据带到下次调用。客户端、报文格式、元数据、超时和重试策略保持原样。

- 仅处理内置明文 HTTP 单端口监听。TLS、自定义传输、显式监听选项和端口范围沿用原监听逻辑。原生 HTTP/2 在接收时设置 `:path`，继续自行刷新。
- go-micro 的 Socket 只暴露远端地址。每个监听器单独记录连接，无法唯一匹配时直接走原写入路径。关闭时按连接实例移除记录。
- 升级 go-micro 时需复核首次接收先于发送、HTTP/1 连接接管时机和 HTTP/2 的 `:path` 标记。若上游已合并写入，可将 rpcTransport.Listen（`transport/micro/rpc.go`） 中的 `listenRPC(t.Transport, addr, opts...)` 恢复为 `t.Transport.Listen(addr, opts...)`，保留之前的 ID、超时与启动回滚处理。

## 实测结果

Go 1.27.1，linux/amd64，Intel Core i7-12700F 虚拟机，GOMAXPROCS=4，内存注册中心，HTTP/1 连接池，未启用追踪。[P1](../performance.md) 的 Wego 路径在本轮重新测量。两个版本分别编译，按轮交替先后顺序，每个场景、每种指标均使用单独进程。以下为六轮中位数，箭头从改动前指向改动后。吞吐取每轮的每秒调用量再求中位数。Parallel 的 ns/op 是总吞吐量的倒数。

| 场景 | 次/秒 | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: |
| Simple | 3,886 → 6,555 | 257,355.5 → 152,562.5 | 25,707 → 25,191.5 | 282 → 270 |
| Parallel | 22,975 → 45,128 | 43,526.5 → 22,159.5 | 25,433 → 25,087.5 | 278 → 271 |
| Struct | 3,876 → 6,598 | 258,013.5 → 151,564 | 25,964 → 25,405 | 283 → 271 |
| Large | 1,121 → 1,239 | 892,132.5 → 806,822 | 1,416,662 → 1,374,850.5 | 359 → 345 |

[吞吐样本](throughput.csv)每轮计时 1 秒。Simple 六轮耗时范围从 250.9–263.5 µs 降至 145.4–159.0 µs，Parallel 从 42.3–44.3 µs 降至 21.3–23.1 µs。两组的改动前后区间均无重叠。Large 仅作为兼容及性能回归检查，载荷仍为 64 KiB 单字段。

[延迟样本](latency.csv)使用闭环负载，每个工作协程预热 50 次，逐次计时。先在各进程内按最近秩取百分位，再汇总六轮中位数。跨主机或固定到达率下的排队延迟仍需单独测量。

| 场景 | 每轮调用 | p50 µs | p95 µs | p99 µs |
| --- | ---: | ---: | ---: | ---: |
| Simple | 3,000 | 238.7 → 140.3 | 335.7 → 238.4 | 441.9 → 356.1 |
| Parallel | 12,000 | 134.0 → 46.5 | 380.3 → 287.3 | 546.6 → 443.2 |
| Struct | 3,000 | 242.1 → 135.2 | 346.8 → 233.1 | 444.6 → 354.6 |
| Large | 1,500 | 872.0 → 768.2 | 1,148.2 → 1,057.4 | 1,301.8 → 1,204.7 |

## 热点归因

`BenchmarkPrepareRPC` 在改动前后各单独运行五次，每次 500 ms。改动前为 374.5、374.0、379.3、366.2、373.8 ns/op，改动后为 376.1、378.4、379.9、372.7、365.6 ns/op。每次均为 24 B、1 次分配。本轮没有改动这段逻辑。

[独立采样](profiles.csv)每版每场景三轮，Simple 每轮 5 秒，Parallel 每轮 2 秒。下表为累计采样占比的中位数。调用栈有重叠，百分比不能相加。缓冲后部分写入移到 `Flush`，因此同时列出包含刷新的外层发送函数。优化前没有这个函数，CSV 用 0 表示未采到。

| 指标 | Simple | Parallel |
| --- | ---: | ---: |
| CPU · `net/http.Header.writeSubset` | 26.43% → 2.44% | 43.04% → 4.91% |
| CPU · go-micro `sendHTTP1` | 34.85% → 5.88% | 50.48% → 8.23% |
| CPU · Wego `rpcHTTPSocket.Send` 含刷新 | — → 13.90% | — → 12.23% |
| CPU · Wego `prepareRPC` | 0.12% → 0.67% | 0.46% → 0.97% |
| 分配 · `bufio.NewWriterSize` | 16.98% → 16.78% | 15.39% → 16.83% |
| 分配 · go-micro `metadata.FromContext` | 2.43% → 2.33% | 2.26% → 2.79% |
| 分配 · Wego `requestContext` | 3.80% → 3.55% | 3.80% → 4.02% |

首轮分配调用树显示，`bufio.NewWriterSize` 的主要来源是 go-micro 客户端 `httpTransportClient.Send` 调用 `net/http.(*Request).write`。本次仅复用服务端缓冲，客户端仍有这笔分配。服务端 `ServeConn` 会复制请求头并加入本地和远端地址，Wego 的 `requestContext` 通过 `metadata.FromContext` 取得副本并恢复处理函数可见的超时。保留这次复制可以隔离父上下文，避免丢失附加元数据。当前证据支持优先合并响应写入。

[长连接实测](retention.csv)每版三轮，各轮在 4 万、8 万、16 万次调用后连续两次 GC。改动前 `HeapAlloc` 中位数依次为 2.268、2.278、2.282 MiB，改动后为 2.272、2.278、2.291 MiB。所有检查点都保持 4 次拨号、4 条在用连接、18 个 goroutine。吞吐、延迟、采样和长连接共 114 个进程全部通过，未出现 408。

## 稳定性验证

传输层测试（`transport/micro/rpc_http_test.go`）覆盖同一连接并发发送、跨缓冲区响应、HTTP/2、TLS 配置、端口范围、自定义传输和监听器、同一远端地址的多连接及刷新失败。全仓普通测试、竞态检测、`go vet`、40 轮关键用例竞态检查、隔离 etcd 的服务发现与恢复测试均通过。

`TestOrdersStress` 八组全部通过，耗时 211.95 秒，共 8,720,887 次调用，未出现意外 408、服务未发现或分发校验失败。1、4、16、32 并发合计 310,000 次，64 并发 1,000,000 次。随后三轮四并发各持续 60 秒，分别完成 2,648,867、2,455,983、2,306,037 次调用，GC 后存活堆为 2.74、2.74、2.71 MiB。部分回归检查与压测同时运行，吞吐对照采用上面的独立基准。

## 复测

从仓库根目录使用 Bash 和 Go。以下命令通过 Go 的 overlay 功能在编译时切换一处监听调用，工作区文件保持不变。本报告的 before 二进制在修改前直接构建。

```bash
set -euo pipefail
out=$(mktemp -d)
export GOMAXPROCS=4 WEGO_RPC_BASELINE=1 WEGO_BENCH_NATIVE=0
src=transport/micro/rpc.go
sed 's/listenRPC(t.Transport, addr, opts\.\.\.)/t.Transport.Listen(addr, opts...)/' "$src" > "$out/rpc.go"
grep -F 't.Transport.Listen(addr, opts...)' "$out/rpc.go"
printf '{"Replace":{"%s":"%s"}}\n' "$src" "$out/rpc.go" > "$out/overlay.json"
go test -c -overlay="$out/overlay.json" -o "$out/before.test" ./examples/remote
go test -c -o "$out/after.test" ./examples/remote
go test -run='^$' -bench='^BenchmarkPrepareRPC$' -benchmem -benchtime=500ms -count=5 -cpu=4 ./transport/micro

for phase in bench latency profile heap; do
    rounds=6
    cases=(Simple Parallel Struct Large)
    if [[ $phase == profile ]]; then rounds=3; cases=(Simple Parallel); fi
    if [[ $phase == heap ]]; then rounds=3; cases=(Parallel); fi
    for ((i=1; i<=rounds; i++)); do
        builds=(before after)
        if (( i % 2 == 0 )); then builds=(after before); fi
        for workload in "${cases[@]}"; do
            for build in "${builds[@]}"; do
                file="$out/$phase-$workload-$i-$build"
                args=(-test.cpu=4 -test.count=1 -test.timeout=90s)
                case $phase in
                    bench|profile)
                        duration=1s
                        if [[ $phase == profile ]]; then
                            duration=2s
                            if [[ $workload == Simple ]]; then duration=5s; fi
                            args+=(-test.cpuprofile="$file.cpu" -test.memprofile="$file.mem")
                        fi
                        args+=(-test.run='^$' -test.bench="^BenchmarkOrders$/^${workload}$" -test.benchmem -test.benchtime="$duration") ;;
                    latency) args+=(-test.v -test.run="^TestOrdersLatency$/^${workload}$") ;;
                    heap) args+=(-test.v -test.run='^TestOrdersRetention$') ;;
                esac
                "$out/$build.test" "${args[@]}" > "$file.log" 2>&1
                grep -qx PASS "$file.log"
                if grep -Eq -- '--- (FAIL|SKIP)|"code":408' "$file.log"; then exit 1; fi
            done
        done
    done
done
go tool pprof -top -cum -nodefraction=0 -nodecount=0 "$out/after.test" "$out/profile-Parallel-1-after.cpu"
go tool pprof -tree -alloc_space "$out/after.test" "$out/profile-Parallel-1-after.mem"
```
