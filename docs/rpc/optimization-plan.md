# Orders RPC 续做计划

> 本文记录迁移前的测试。旧版适配器及其专用脚本见提交 `caea317`。当前用法见 [Wego RPC 指南](../../rpc/README.md)。

2026-12-23 更新。原计划及后续审查的三个 P0 和 P1-1 至 P1-4 已完成。专用编解码按需开启。剩余主要分配来源是 go-micro 的 RPC 缓冲复制与服务端 HTTP 正文读取。

## 中断点与依据

检查时 `main` 与本地 `origin/main` 均指向 `2f3a4b7`。RPC 改动未提交，已有 4 个跟踪文件修改和 24 个未跟踪文件（不含本计划）。保存进度时需包含生成器、模板、示例生成物、运行库和测试，仅保存 `git diff` 会遗漏新增文件。

| 工作 | 可核实的进度 |
| --- | --- |
| 类型化代理 | [生成器](../../cmd/wego-gen)、[错误处理](../../rpc/errors.go)、[Mesa 注册与客户端](../../mesa.go) 和 Orders 示例已接通。临时目录重新生成的文件与工作区逐字节相同。 |
| 性能分析 | [阶段 2.1 基线](../benchmarks/performance-phase-2.1.md) 记录了原生 go-micro v5.19.1 的间歇性 408 与长连接内存滞留。当前 rpc.go（`transport/micro/rpc.go`） 已在一元请求入口统一请求 ID，并把带超时请求的取消操作移到处理函数退出时。 |
| 并发首次发现 | 旧日志 `stress.log` 的 64 并发用例在 `Get(11)` 报 `service orders: not found`，实际分发 984,375 / 1,000,000 次。随后 rpcSelector（`transport/micro/rpc_selector.go`） 按服务名串行化首次选择，保留各调用自己的过滤策略和迭代器。 |
| 最后可见进度 | 本机 `/tmp/wego-stability.E488mfPV/stress-final.log` 显示 64 并发百万次及前两轮持续压测完成。03:26:31 UTC 启动 `TestOrdersStress/sustained3` 后日志结束，缺少该轮结果与整套 PASS。能定位到验收阶段，无法据此判定退出原因。 |

旧采样中，4 万、8 万、16 万次并行调用后的 `inuse_space` 约为 4.02、5.02、6.61 MiB。原生基线在 8 万次时约为 112.61 MiB。这组旧采样早于最后的 selector 改动，每档只有一个进程，需用当前版本复核。压测日志中的 GC 后 `HeapAlloc` 应单独记录。

## P0 修改前的复核

使用 Go 1.27.1、linux/amd64、go-micro v5.19.1。全量测试、竞态检测、`go vet`、格式检查及独立单节点 etcd 3.5.30 的 `TestOrdersEtcd` 通过。模块声明的 Go 1.25 仍需单独复测。

本次完整重跑 `TestOrdersStress`，8 个子测试全部通过，共 4,761,722 次调用，耗时 239.20 秒。内存注册中心、本机回环、`-cpu=4`，未观察到意外 408、服务未发现或分发校验失败。

| 负载 | 调用次数 | GC 后存活堆 |
| --- | ---: | ---: |
| 1、4、16、32 并发合计 | 310,000 | 各档单独采样 |
| 64 并发 | 1,000,000 | 4.13 MiB |
| 4 并发持续 60 秒，第 1 轮 | 1,299,444 | 2.72 MiB |
| 4 并发持续 60 秒，第 2 轮 | 1,065,095 | 2.73 MiB |
| 4 并发持续 60 秒，第 3 轮 | 1,087,183 | 2.62 MiB |

部分测试与其他检查同时运行，以上数据用于验证稳定性。跨主机延迟和线上吞吐仍需独立测量。

## 续做顺序与验收

### P0　短超时传递（已实现）

客户端和服务端（`transport/micro/rpc.go`） 在两个 Wego 运行时之间传递一元请求的剩余时间。客户端在节点选择后检查上下文。若剩余时间更短，则通过保留的 `Wego-Rpc-Timeout` 请求头传递纳秒数。服务端取它和 `Timeout` 的较小值，从接收起扣除分发与解码耗时。两个运行时都需更新，已有类型化代理无需重新生成。手动取消、网络传输耗时和写入回滚不在这一机制的保证范围内。

曾尝试直接缩短 `ConnectionTimeout`。重复竞态测试发现 go-micro v5.19.1 的 `rpcCodec.Close` 与 `ReadHeader` 可能同时重置读缓冲区。最终实现保持连接计时不变，单独传递处理函数的时间预算。未修改依赖源码或启用重试。

修复前后使用同一套临时回环诊断用例。慢请求的处理函数等待 `ctx.Done()` 或 250 ms。

| 调用方期限 | 修复前 | 修复后 |
| --- | --- | --- |
| 100 ms，慢请求 | 客户端约 101 ms 收到 408，服务端约 251 ms 结束时上下文仍有效 | 客户端约 100 ms 收到 408，服务端约 103 ms 收到 `context deadline exceeded` |
| 200 ms | 服务端剩余约 5 s | 服务端剩余约 199 ms |
| 8 s | 服务端剩余约 5 s | 服务端仍受 5 s 连接上限约束 |

[Orders 回归测试](../../examples/remote/orders_test.go) 覆盖正常、过期、长短期限及慢请求。另有节点选择后的预算测试（`transport/micro/rpc_integration_test.go`）和边界测试（`transport/micro/rpc_test.go`）。表中数值是单次观察，测试允许调度波动。

### P0　发现与关闭（已实现）

- 服务发现（`transport/micro/rpc_selector.go`） 在已就绪服务查询失败后重置首次查询保护。测试覆盖首次失败、重新初始化、下线和恢复。隔离 etcd 中先启动调用方，再先后启动两个服务实例。同一个代理可再次调用，测试只轮询服务发现。go-micro v5.19.1 空查询后的刷新限制仍在，实测每次约需 5 s。
- 服务停止（`transport/micro/service.go`） 拒绝长连接上的新调用，等待在途一元处理函数。关闭期限到达时取消其上下文并结束等待。处理函数需要主动检查上下文。后续 P1-1 已将注销纳入关闭期限。
- [启动回滚和关闭测试](../../mesa_test.go) 覆盖先启动两个 RPC 服务再失败、其他服务耗尽关闭期限，以及重复关闭。另有 broker 连接失败测试（`transport/micro/service_test.go`），验证启动中途失败会释放监听端口。
- 请求跟踪状态与 Service 分开保存，避免长连接持有本服务的客户端池。关键用例连续 40 轮通过竞态检测，独立 etcd 的正常和恢复测试均通过。

### P0 最终验证

Go 1.27.1，内存注册中心，本机回环，`-cpu=4`。8 组压力测试全部通过，退出码 0，耗时 258.53 秒，共 4,810,953 次调用，未出现意外 408、服务未发现或分发校验失败。64 并发百万次调用后，存活堆为 4.14 MiB，goroutine 数为 83。随后三轮 4 并发测试每轮持续 60 秒。

| 轮次 | 调用次数 | GC 后存活堆 | goroutine 数 |
| --- | ---: | ---: | ---: |
| 1 | 949,291 | 2.72 MiB | 24 |
| 2 | 1,229,598 | 2.73 MiB | 25 |
| 3 | 1,322,064 | 2.73 MiB | 26 |

部分测试同时运行，吞吐量受其他负载影响。此处只验证稳定性。全量普通测试、竞态检测和 `go vet` 均通过。

### P1　当前版本的性能基线（已完成）

[基线报告与复测命令](../benchmarks/performance.md)和[逐轮样本](../benchmarks/baseline)已归档。在 Go 1.27.1、`-cpu=4`、本机回环和内存注册中心下交替运行两个版本，每个进程只测一个场景。Wego 和原生 go-micro 使用相同的生成代理与处理函数。两条路径各运行 66 个进程，Wego 全部通过，原生有 10 个进程报告 408。失败轮次保留在样本中。

| 指标 | Wego | 原生 go-micro |
| --- | ---: | ---: |
| 四并发吞吐测试通过轮数 | 12/12 | 8/12 |
| 成功轮吞吐中位数（次/秒） | 23,765 | 24,703 |
| 独立测量的并发 p95 / p99（µs） | 396.7 / 576.7 | 309.7 / 492.2 |
| 4 万次调用后存活堆中位数 | 2.27 MiB | 52.21 MiB |
| 16 万次调用后存活堆中位数 | 2.28 MiB | 181.95 MiB |

原生的 6 轮存活堆测试中有 4 轮出现 408，可能引起连接更替。存活堆中位数包含所有轮次。Wego 全部检查点均为 4 条连接和 18 个 goroutine。上述结果只适用于本次回环负载。

Wego 四并发下，`net/http.Header.writeSubset` 的 CPU 采样占比中位数为 41.66%，`prepareRPC` 为 0.38%。小报文优先检查传输层。64 KiB 大报文中，JSON 编解码占累计分配的 60.42%，优先检查解码缓冲增长和数据复制。

### P2　按实测热点拆分实验

| 顺序 | 实验 | 采用条件 |
| --- | --- | --- |
| 1. 小请求（已采用） | [合并 HTTP/1 响应写入](../benchmarks/p2-small/README.md)，对照 Simple、Parallel 的 HTTP 响应写入、缓冲分配和元数据复制。 | 端到端吞吐或延迟改善超出重复测量的波动，尾延迟和分配无明显回退。 |
| 2. 大报文（已采用） | [优化一元 JSON 解码](../benchmarks/p2-large/README.md)，在 Large 的 64 KiB 字符串外加入多字段对象，拆测解码缓冲增长、`io.ReadAll` 及传输复制。 | 端到端 B/op 和 GC 成本下降，兼容旧报文，存活堆无持续增长。 |
| 3. 生成器（已采用，可选） | [为结构体切片生成专用 JSON 编解码](../benchmarks/p2-codec/README.md)，同时测量重复名称和不同中文名称的订单。 | 通过兼容性与完整稳定性验证，且端到端收益可重复。 |

每次只改一个因素。保留可独立撤回的变更，升级 go-micro 时逐项复核 ID、超时和首次发现的兼容处理。

### P2 第一项验证

服务端适配器（`transport/micro/rpc_http.go`） 在明文 HTTP/1 连接上复用 1 KiB 写缓冲，每个回复单独刷新。用同一台机器交替运行改动前后的 Wego，每个场景六轮。Simple 单次耗时中位数从 257.4 µs 降到 152.6 µs，Parallel 四并发吞吐从 22,975 提高到 45,128 次/秒，p99 从 546.6 µs 降到 443.2 µs，分配从 278 降到 271 次/调用。两组的耗时和 p99 均超出原有波动范围。完整方法、样本和单独撤回方式见[实验报告](../benchmarks/p2-small/README.md)。

完整压力测试八组共 8,720,887 次调用通过，包括 64 并发百万次和三轮 60 秒持续负载。全仓测试、竞态检测、`go vet`、40 轮关键回归及隔离 etcd 测试均通过。

### P2 第二项验证

一元 JSON 适配器（`transport/micro/rpc_json.go`） 直接解码服务端完整请求，客户端按有界的长度提示预分配响应缓冲。生成代理、写入协议和流式解码保持原样。六轮对照中，Large 和 Multi 的每次分配分别下降 35.1% 和 18.6%，每次调用的 GC CPU 时间分别下降 29.8% 和 12.6%。小报文四并发吞吐中位数下降 2.8%，p99 略降。[报告和逐轮样本](../benchmarks/p2-large/README.md)记录了测试条件、兼容性和剩余热点。

### P2 第三项验证

使用 `wego-gen -fast-json` 选择专用编解码，默认输出不变。六轮回环对照中，Multi 耗时中位数下降 43.3%，Unique 下降 47.4%，p99 分别下降 30.3% 和 33.9%。两端沿用 JSON 报文格式，未匹配的类型或报文走原有路径。见[适用范围、逐轮样本与复测脚本](../benchmarks/p2-codec/README.md)。

### P3　HTTP/1 客户端传输（已采用）

客户端适配器（`transport/micro/rpc_http_client.go`）在明文直连时按标准库解析的响应长度预分配，复用请求写缓冲，并沿用原生 TLS、代理和自定义传输。六轮配对中，Multi、Unique、Large 每次分配字节数分别下降 16.7%、15.9%、13.0%，GC CPU 分别下降 25.4%、26.9%、19.4%。小请求每次分配次数增加一次，分配总量下降约 19.6%。五个场景的 p99 中位数均下降。见[范围、异常处理、逐轮数据和复测脚本](../benchmarks/p3-transport/README.md)。

下一步优先评估 go-micro 的帧传递接口。Multi 的分配采样中，`bytes.growSlice` 占 37.06%，`io.ReadAll` 占 19.33%。先确认上游是否能将完整帧直接交给一元编解码器，再独立测量服务端读取。保留分块、取消和流式兼容测试，检查并发调用与连接复用时的缓冲所有权。

## P3 后的可靠性审查

### P0-1　取消与参数生命周期

一元 JSON 客户端（`transport/micro/rpc_request.go`）在编码前后检查取消状态，调用退出时等待已经开始读取业务参数的编码器，并禁止后续读取。拨号尚未结束时即可返回。Wego 编解码器和原生 JSON 的[拨号取消测试](../../examples/remote/cancellation_test.go)都断言发送次数为零。编码中取消测试（`transport/micro/rpc_request_test.go`）验证返回时机。自定义 JSON 编码器如果阻塞，可能延后返回。已经交给传输层的请求仍有可能执行。原生流、裸帧和直接传入的 protobuf 消息保持原行为。

### P0-2　etcd 资源回收

[Mesa](../../mesa.go)默认复用已有 etcd 连接。注册中心（`third_party/etcd/registry.go`）保留 go-micro 的键和 JSON 格式，按节点管理租约，监听及续租随客户端关闭退出。覆盖注册中心地址或认证的环境变量使配置不同时，Mesa 单独创建并回收连接。外部注入的注册中心由调用方管理。

独立本地 etcd 测试中，八次启停后原实现的文件描述符从 7 增至 15。修复后第 2、4、6、8 次启停后均为 7 个文件描述符、8 个 goroutine。原测试辅助函数在使用 etcd 时还会额外创建闲置内存注册中心，本次也已移除。注册中心测试（`third_party/etcd/registry_test.go`）直接检查监听、续租退出和节点替换，避免依赖进程级计数判断成功。

### P0-3　服务实例隔离

每个服务默认分配独立 UUID，可用 `micro.ServiceScheme.InstanceID` 指定稳定标识。同名服务的在线实例应使用不同 ID。使用无字段名的结构体字面量需要改成具名字段。内存注册中心（`transport/micro/service_test.go`）和[真实 etcd](../../examples/remote/orders_test.go)均验证两个同名实例同时注册和独立注销。

一元调用保护在内存注册中心下完成 10,679,796 次普通订单调用和 8,000 次多字段校验。三轮 60 秒持续压力下，GC 后存活堆为 2.77、2.79、2.78 MiB。压测期间同时进行了部分回归验证。

### P1-1　统一一元调用和关闭的时间预算

- 客户端（`transport/micro/rpc_request.go`）取调用方期限与请求超时的较早值。选择器（`transport/micro/rpc_selector.go`）把实际发现推迟到 go-micro 已有的计时工作协程中。直接调用选择器仍同步返回结果。发现超时后调用方收到 408，阻塞的查询可以稍后结束，过期请求不会继续拨号。
- 选定节点后按剩余时间限制拨号，保留更短的拨号配置。Wego JSON 编解码器（`transport/micro/rpc_json.go`）在编码完成后刷新请求头预算。直连 HTTP/1（`transport/micro/rpc_http_client.go`）读写共用同一个截止时间，连接复用前清除。TLS、代理及自定义传输保留各自的读写行为。服务端继续扣除分发和解码耗时。网络传输耗时和已经开始的自定义编码仍有前述限制。
- 关闭流程（`transport/micro/service.go`）将关闭上下文传给注册中心。注销和等待处理函数共用一个期限。到期后关闭监听端口、取消活跃处理函数并返回上下文错误。不响应取消的注销操作可能继续运行。etcd 撤销租约失败时，节点可能到租约过期才消失。

使用同一个延迟 125 ms 的内存注册中心做了三次本机对照，调用和关闭期限均为 10 ms。下表为调用方等待时间。生产代码与回归用例（`transport/micro/rpc_timeout_test.go`）均在 Wego 仓库中，未修改 go-micro v5.19.1 源码。

| 场景 | 修改前 | 修改后 |
| --- | --- | --- |
| 首次发现阻塞 | 125.71–125.88 ms，408 | 10.20–10.27 ms，408 |
| 服务注销阻塞 | 125.52–125.66 ms，返回 nil | 10.24–10.62 ms，返回 `context deadline exceeded` |

全量测试、竞态检测、40 轮重点回归及隔离 etcd 测试通过。本机回环压测完成 9,586,862 次普通订单调用及 8,000 次多字段调用。三轮 60 秒持续负载结束后，GC 后存活堆分别为 2.77、2.77、2.78 MiB。部分回归检查与压测同时运行。依赖完整性检查 `go mod verify` 通过。

### P1-2　停止调用方与回收连接

客户端生命周期（`transport/micro/rpc_outbound.go`）覆盖已有代理、只创建客户端而未启动监听的服务以及通过 `client.Init` 安装的传输。开始停止时拒绝新调用，在关闭期限内等待已有调用，然后关闭实际拨出的连接。超时后才完成的拨号会直接关闭。连接池按原始拨号目标归还连接，避免代理或域名解析改变对端地址后无法复用。

同一组回环审查用例连续运行三轮。修改前，停止调用方后仍有 1 条连接，旧代理可以继续提交请求。修改后均为 0 条，旧代理返回 `micro.ErrStopped`。[集成测试](../../examples/remote/lifecycle_test.go)还覆盖了代理地址与拨号地址不同、拨号跨越关闭期限等场景。go-micro 版本和源码保持不变。

### P1-3　按本地实例检查注册状态

注册检查（`transport/micro/rpc_registry.go`）记录最近一次注册结果，在就绪探测时直接向注册中心核对名称、版本、节点 ID 和地址。同一实例同时只发起一次查询。所有检查共享 Mesa 原有的 1 秒期限，调用方可以给出更短的期限。注册中心不响应取消时，当前查询可能在后台继续，后续探测共用该查询。

注册失败时，原实现连续三次报告就绪。现在 `/readyz` 返回 503，`/livez` 保持可用。重新注册成功后恢复就绪。同名实例中只有一个节点丢失时，对应项会独立报告失败。独立 etcd 的注册、恢复、同名服务和连续八次启停测试均通过，文件描述符数量保持为 7。

### P1-4　降低默认追踪开销

一元追踪（`transport/micro/rpc_trace.go`）复用 tracer 和传播器，直接读取已有请求头，仅在存在有效链路或 baggage 时注入元数据。保留全局 SDK 支持、客户端与服务端父子关系、业务错误标记和 W3C baggage。流和发布订阅继续使用 go-micro 的追踪包装。见[追踪回归](../../examples/remote/proxy_test.go)。

在 Go 1.27.1、`-cpu=4`、内存注册中心、本机回环、传入默认关闭的 telemetry runtime 时，以 P1-1 完成后的代码为基线。两版交替启动独立进程，各六轮，每轮串行调用 Orders.Get 一秒。结果包含本轮的连接管理变更。

| 中位数 | 修改前 | 修改后 |
| --- | ---: | ---: |
| 每次分配次数 | 346 | 286 |
| 每次分配字节 | 23,857.5 | 21,210 |
| 每次耗时 | 175.3 µs | 168.4 µs |

分配次数降低 17.3%，分配字节降低 11.1%。两组耗时范围有重叠，暂不判断延迟收益。三轮 60 秒持续负载后，GC 后存活堆分别为 2.77、2.78、2.73 MiB。调整连接池归还地址后再次通过 64 并发百万次调用及 8,000 次多字段调用。

## 从仓库根目录复测

```sh
go vet ./...
go test -count=1 ./...
go test -race -count=1 ./...
go test -run '^$' -cpu=4 -bench '^BenchmarkOrdersTracingDisabled$' -benchmem -benchtime=1s -count=1 ./examples/remote
go test -race -count=40 -timeout=120s \
  -run '^(TestOrdersClient.*|TestRPCRegistration.*|TestMesaRPCReadiness.*|TestRPCSpans|TestRPCTrace.*|TestOrdersCancelDuringDial|TestRPCSameNameInstances|TestRPCExplicitInstanceID|TestOrdersDeadline|TestRPCStopWithActiveRequest|TestRPCBrokerFailureReleasesListener|TestMesaRPCShutdown|TestRPCSelector.*|TestCallDeadlineAfterSelection|TestRPCBudget.*|TestRPCThroughService|TestOrdersConcurrent|TestRPCHTTP.*|TestRPCWireResponses|TestRPCJSON.*|TestDetailedOrder|TestOrdersLargeInterop)$' \
  . ./transport/micro ./examples/remote
WEGO_RPC_STRESS=1 go test -v -count=1 -cpu=4 -timeout=10m -run '^(TestOrdersStress|TestGeneratedJSONStress)$' ./examples/remote

# 仅对专用的隔离 etcd 实例运行，地址按实际环境设置
WEGO_TEST_ETCD=127.0.0.1:2379 go test -race -count=1 -run '^(TestOrdersEtcd|TestEtcdRegistry)' ./examples/remote ./third_party/etcd

# 单轮对照，正式采样时分进程重复并交替顺序
go test -run='^$' -cpu=4 -bench='^BenchmarkOrders$' -benchmem -benchtime=1s -count=1 ./examples/remote
WEGO_BENCH_NATIVE=1 go test -run='^$' -cpu=4 -bench='^BenchmarkOrdersNative$' -benchmem -benchtime=1s -count=1 ./examples/remote
```
