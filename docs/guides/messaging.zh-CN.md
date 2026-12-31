# Wego Messaging 消息所有权与安全停机

[独立运行示例](../../messaging/testdata/runtime/main.go)演示了首次处理失败、重试成功和自动确认。使用 Mesa 时，参见 [Mesa 集成指南](messaging.md)。

## PubSub

Wego Messaging 接替原来的 Wego Pub/Sub。旧 Pub/Sub 模块已停止发布，请使用 Messaging 模块。迁移时请一起更新业务处理器、中间件、后端和 Mesa 的导入路径。两个模块的同名 Go 类型不能直接混用。

| 原路径（省略 `github.com/Jinchenyuan/wego/`） | 新路径 |
| --- | --- |
| `pubsub` | `messaging` |
| `pubsub/stream/memory`、`pubsub/streamtest` | `messaging/stream/memory`、`messaging/streamtest` |
| `pubsub/stream/redis`、`pubsub/observe` | `messaging/stream/redis`、`messaging/observe` |
| `integration/pubsub`、`integration/pubsub/redis` | `integration/messaging`、`integration/messaging/redis` |

**Redis 切换前先核对前缀。** 默认值从 `wego:pubsub:v1` 改为 `wego:messaging:v1`。直接切换会读写全新的键，旧积压、消费组、延迟重试和死信仍留在旧前缀下。

1. 暂停发布，让旧消费者完成在途工作，记录各命名组的 `GroupStats` 后停止消费者。若使用 Memory 或临时订阅，先排空积压。
2. 要继续使用原 Redis 数据，让新发布端和消费端都设置 `redisstream.WithPrefix("wego:pubsub:v1")`。原来配置过自定义前缀的应用继续使用该值。保持 Topic、组名和投递模式一致。
3. 启动新消费者，核对积压、延迟重试和死信，再恢复发布。若决定换用新前缀，应先排空旧队列并单独处理旧死信。框架不会自动迁移 Redis 键。
4. Mesa 默认服务名从 `pubsub` 改为 `messaging`，Prometheus 指标前缀从 `wego_pubsub_` 改为 `wego_messaging_`。同步更新就绪检查、告警和仪表盘。迁移后运行 `go mod tidy` 和应用测试。

## 何时可以复用消息

| 操作 | 调用方可以做什么 |
| --- | --- |
| `Service.Publish` | 调用期间保持 Data 和 Headers 不变。返回后即使有错误，也可以复用它们。 |
| 直接调用 `Stream.Publish` | 将 Data 和 Headers 交给后端。如果还要修改原数据，发布时传入 `msg.Clone()`。 |
| `Consumer.Receive` 或进入处理器 | 每次投递都有独立可写的 Data 和 Headers。确认后仍可保留和修改。 |
| `Retry` | 同一消费组收到原始数据，MessageID 和 PublishedAt 不变，Attempt 递增。EntryID 可能变化。 |

使用 `AtLeastOnce` 时，业务处理器要能处理重复投递。自动订阅由运行时负责确认。手动消费时，同一回执只能成功执行一次终结操作。已完成的回执返回 `ErrAlreadySettled`，失去所有权的回执返回 `ErrStaleDelivery`。

实现自定义后端时，`Receive` 要响应上下文取消，`Close` 要能重复调用并唤醒阻塞的读取。复用内部缓冲区时要保护应用已持有的投递。用 [streamtest.Run](../../messaging/streamtest/streamtest.go) 验证声明的投递模式和可选能力，每个用例提供新的空 Stream。

## 停机与恢复

1. 调用 `svc.Stop(ctx)` 或取消传给 `Start` 的上下文，停止新读取。运行时会处理已接收的消息，等待确认、重试或死信操作结束，再关闭消费者。
2. 如果 `Stop` 超时或调用方取消等待，运行时会取消在途工作。处理器应响应 `ctx.Done()`。大消息复制期间发生强制停止时，Worker 会释放读取引用并跳过处理器。
3. 如果 `Stop` 提前返回，用新的上下文调用 `svc.Wait(ctx)`，等清理结束后再关闭应用持有的 Stream。单独取消 `Wait` 只会停止等待。

已启动的 Service 不能重启。Memory 的命名消费组会在消费者关闭时把未确认消息放回队尾。用新的消费者订阅同一个 Stream 上的同名组即可恢复。关闭 Stream 会丢弃全部队列。无组订阅在消费者关闭时丢弃积压。`AtMostOnce` 在交给应用前就完成消费，无法依靠停机重投来恢复。

### Memory 的内存预算

每个 Stream 的空闲载荷缓存上限为 8 MiB，按缓冲区容量计费。缓存只收回最后一个消费组和读取者都已释放的私有缓冲区。排队消息、待确认消息和应用持有的副本另外占用内存。估算峰值时还要考虑消费组数量、每组容量、消息大小和处理并发度。

## 本地验证

在仓库根目录执行。核心模块的独立消费示例会在临时模块中离线运行，保留只读依赖检查。

```sh
GOWORK=off go test -C messaging -race -count=1 ./...
GOTOOLCHAIN=go1.26.0 GOWORK=off go test -C messaging -count=1 -run '^TestStandaloneModule$' .
GOWORK=off go test -C messaging/observe -race -count=1 ./...
```

### Redis

以下命令用独立的 Redis 7.4.0 容器运行契约、故障恢复、Mesa 集成和冒烟测试。容器只绑定本机随机端口。未设置 `WEGO_REDIS_ADDR` 时，需要服务端的用例会跳过。

```sh
(
  set -e
  id=$(docker run -d --rm -p 127.0.0.1::6379 redis:7.4.0)
  trap 'docker stop "$id" >/dev/null' EXIT
  export GOWORK=off
  WEGO_REDIS_ADDR=$(docker port "$id" 6379/tcp)
  export WEGO_REDIS_ADDR
  for i in $(seq 1 30); do
    if docker exec "$id" redis-cli ping | grep -q PONG; then break; fi
    sleep 1
  done
  test "$(docker exec "$id" redis-cli ping)" = PONG
  go test -C messaging/stream/redis -race -count=1 ./...
  go test -race -count=1 ./integration/messaging/... ./benchmarks/messaging
  bash benchmarks/messaging/run.sh smoke
)
```

用 `bash benchmarks/messaging/run.sh restart` 单独验证重启恢复。该测试自行创建启用 AOF 的容器，强制终止并重启它，核对未读、待确认、延迟重试和死信记录。
