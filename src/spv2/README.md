# spv2 · SPv2.1 参考实现

> **读者**：要基于 SPv2.1 写服务，或评估迁移差距的人 ｜ **读完能做**：用本包起 WS 服务与客户端，分清哪些是已实现机制、哪些只是协议字段 ｜ **最后校验**：2026-11-06

**这是 SPv2.1 的参考实现，不是生产服务迁移完成版。**
核心协议、术语、错误码与验收标准见 [docs/concepts/spv2.md](../../docs/concepts/spv2.md)；本文只写实现视角，不复述 spec。

模块路径 `github.com/NouSart/sump/spv2`，是一个独立 Go 包：核心包不 import 本仓库其他服务，只依赖 `gorilla/websocket`、`oklog/ulid`、`vmihailenco/msgpack`，SQLite 实现另依赖 `modernc.org/sqlite`。

## 包结构

| 文件 | 内容 |
|---|---|
| `frame.go` | `Frame` / `Ref` / `Stream` / `Error`、常量、构造器、`Normalize`、`DeadlineFromLease` |
| `id.go` | `NewID`：时间有序的 ULID |
| `codec.go` | `Marshal` / `Unmarshal`（MsgPack）、body 编解码 |
| `validate.go` | `Frame.Validate`、`ValidateTo`、来源 authority 校验 |
| `authority.go` | `AuthorizeDeliver` / `AuthorizeControl` / `AuthorizeMessage`、`IsParticipant` |
| `errors.go` | 标准错误码、`ErrCode`、`IsCode` |
| `card.go` | `Method` / `Card` / `Limits` / `Observability` 与卡片校验 |
| `work.go` | `Work` / `Lease` / `Participant`、状态与转移、默认租约 |
| `store.go` | `WorkStore` 接口、`MemStore`、队列消息、sweep |
| `sqlitestore.go` | `SQLiteStore` / `NewSQLiteStore`：`WorkStore` 的 SQLite 实现 |
| `client.go`、`client_stream.go` | `Client` 拨号、握手、调用、流式响应和事件回调 |
| `server.go` | `Server` / `Handler` / `Call`，内置 hello / health / metrics |
| `http.go` | `Server.Mux`：`/spv2`、`/healthz`、`/readyz`、`/metrics`（OpenMetrics） |
| `metrics.go` | `Registry`、`Metric` / `Bucket` 与快照 |
| `idempotency.go` | `IdempotencyCache`：按卡片声明缓存 unary reply |
| `ref/` | 参考链路：entry → reasoner → memory → tool，四个服务走真实 WS；含 `ref_test.go` |
| `*_test.go` | 帧、校验、卡片、指标、store、WS 传输测试 |

## API

### Frame 与 Ref

- `Frame` 对应线上唯一单元：`v` / `id` / `type` / `work` / `from` / `to`，加上可选的 `method` / `reply_to` / `call_id` / `report_to` / `content_type` / `schema` / `idempotency_key` / `stream` / `status` / `error` / `body`。`call_id`（调用账本标识）与 `report_to`（补报目标，为空 = 回给 `from`）是调用账本的帧头，与 `reply_to` 语义无关，未设置时不出现在线上。
- `NewCall` / `NewReply` / `NewErrorReply` / `NewEvent` / `NewStreamFrame` / `NewErrorStreamFrame` 负责生成帧并填默认值；`Normalize` 补版本、id、内容类型和 authority。
- `Marshal` / `Unmarshal` 走 MsgPack；`EncodeBody` / `DecodeBody` 处理 body。`DecodeBody` 按 `content_type` 解到目标：MsgPack/JSON 用通用解码，`text/plain` 只接受 `*string`，`application/octet-stream` 只接受 `*[]byte`。
- `NewReply` 和 `NewStreamFrame` 按请求的内容类型编码。JSON 请求的 `[]byte` 回复须已是合法 JSON。文本或二进制请求的字符串与字节原样返回，结构化结果改用 MessagePack。调用方以收到的帧头为准。
- **结构体必须同时带 `msgpack:` 与 `json:` 标签**：msgpack 是默认编解码器，而 msgpack/v5 在缺 `msgpack:` 时退回 Go 字段名——只写 `json:"tool_calls"` 会让线上键名变成 `ToolCalls`，与 JSON 契约不一致。`msgpack_tags_test.go` 直接断言线上键名，不测 Go 结构体之间的自反往返（那种写法漏标签也照样绿）。
- `Frame.Validate` 检查版本、四种 type、work/from/to、`content_type` 白名单（msgpack/json/text/plain/octet-stream）、reply/stream 的目标是调用方，以及各 type 的排他字段（call 不携带 `reply_to` / `status` / `error` / `stream` 等）。
- **authority 帧级规则**：human 只能 `owner` / `none`；agent 允许 `none` / `runtime`（`delegated` 返回 `not_supported`）；service/system 只能 `none`。因此 agent 可以携带 `runtime` 发 deliver，但能否执行仍由 work 角色校验决定。
- `Ref` 有 `kind` / `id` / `authority` / `tenant`；`HumanRef`、`AgentRef`、`ServiceRef`、`SystemRef`、`WorkRef`、`CapabilityRef` 给默认 authority，`WithAuthority` 返回副本。`tenant` 仅为保留字段。
- `ValidateTo` 只在 `to.kind=service` 时要求目标就是本服务；`capability` 目标直接返回 `not_supported`。

### 生产骨架（src/service）怎么映射帧头

说清楚现状，免得被当成 bug 去「修」：

- 出站 `Service.Call(ctx, to, action, payload, trace)` 与 `Fire` 把 **trace 当作帧头 `work`**（trace 为空时现场生成一个 ULID）——SPv2.1 里 work 是唯一的工作名词，骨架没有第二个 id 可放。
- 帧头 **`from` 是发起这一跳的服务自己**（逐跳自定）：跨服务看到的调用方身份来自 `from`，不是任何入参。
- **没有 `boss` 这个概念**：SPv2.1 帧头没有 `boss` 字段，结果归属就是 `from`；因此骨架 API 也不收 boss 参数（历史上 `Call` / `Fire` 各带一个、`callSPv2` 从不读它，已删）。仍在用 boss 的地方都是服务自己的数据（batch 的库列、timer 推门户的分组键、memory 的 `TaskContext.boss`），与骨架签名无关。`src/service/spv2_trace_work_test.go` 把上面三条钉成了断言（含「整帧上线后线上不出现 boss」）。

### Card 与 Method

- `Method` 描述一个可调用能力：`name` / `shape` / `version` / `tool` / `idempotent` / `idempotency_ttl_ms` / `streaming` / `long_running` / `timeout_ms` / `description` / `input` / `output`。
- `Card.Validate` 校验协议版本、服务名与 actor、method 不重名、`shape` 只能是 call/event；`tool:true` 的 method 必须有 input schema。
- `Card.Method(name)` 按名字取 method；`Method.ToolName(service)` 生成 `service.method`。工具是否真的暴露给模型，由使用卡片的服务决定，本包不做生成。
- `Limits` 和 `Observability` 只是卡片声明；当前运行时不会按卡片里的 `limits` 自动限流。

### Work 与 Lease

- `Work` 包含 id、parent/root、class（request/thread/spawn）、owner/agent/entry、goal、status、lease、participants、policy 与时间戳。
- `CanTransition` / `IsTerminal` 实现工作状态机；`Work.Validate` 校验必填项与 class/status 合法性。
- `Lease` 是 deadline + 五类预算；`DefaultLease` 给 10 分钟、50 次工具、100k token、5 次审批、8 个子 work、深度 4。
- `Charge` / `Remaining` 是扣减与余额结构；`DeadlineFromLease` 解析 RFC3339 deadline。

### Authority

- `AuthorizeDeliver` / `AuthorizeControl` 只放行 work owner（`authority=owner`）或 work.agent（`authority=runtime`）。核心现在允许 agent 帧携带 `runtime`，就是为 deliver / cancel / renew 这条路径准备的。
- `AuthorizeMessage` 放行 owner，或 `authority=none` 的 work agent / participant；agent 带 `runtime` 不能走 message（`ref` 把它映射为 `permission_denied`）。`IsParticipant` 忽略已 `left` 的参与者。
- 这些是给业务 handler 调用的辅助函数，server 不会自动按 work 角色拦截 method。

### Store

- `WorkStore` 是 memory 侧的 work/lease/queue 账本接口；实现有 `MemStore` 和 `SQLiteStore`。参考链路与传输测试用 `MemStore`，SQLite 有自己的测试。
- **work**：`EnsureWork` 幂等创建、`GetWork`、`UpdateStatus`（走状态机；转 `done` 前检查 pending/claimed 消息与未终结子 work）、`AddParticipant`。
- **renew**：`Renew` 只上调预算、把 deadline 往后延，不减少已用余额；终态 work 拒绝续租。
- **lease**：`Charge` 原子检查 deadline 与余额，不足报 `ErrLeaseExhausted`；`Release` 归还但不超过初始上限；`Remaining` 读快照。
- **queue**：`PostMessage`、`ClaimMessage`（按创建时间取最早的 pending，设置 `lease_until` 并 `attempts++`）、`AckMessage`、`NackMessage`（超过 3 次转 failed）、`QueueDepth`。
- **sweep**：`Sweep` 把超 deadline 的非终态 work 标 `stalled`，把过期 claim 退回 pending（超过重试次数则 failed），把超过 24h 的 pending 标 `expired`；需要调用方自行定时触发，包内没有后台循环。
- **SQLite**：`NewSQLiteStore(path)` 打开/创建库、设置 `busy_timeout` 并建表；单连接串行化写入。`sqlitestore_test.go` 覆盖持久化、并发扣减、队列、renew 与 sweep；参考链路默认仍用 `MemStore`，生产 memory 未接入。

### Client

- `Dial` 建立 WS 连接；`WithClientMaxMessageBytes`、`WithClientWriteTimeout`、`WithOnEvent` 配选项。
- `Call` 发送 call 并等对应 reply；错误 reply 直接把 `*Error` 作为 error 返回。`CallDecode` 是「调用 + 解 body」的快捷方式。
- `Stream` 发送 call 并返回流式帧通道，收到 `end=true` 或普通 reply 后关闭。`Send` 可发送 event 或无需等待回执的 call。把 event 传给 `Call` 或 `Stream` 会在本地返回 `invalid_argument`。
- `Hello` 与首次业务请求共享一次握手。它返回本连接建立时的服务卡快照。若要检查对端当前状态，请调用 `health`。访问另一具名服务需要另建连接。
- `OnEvent` 在服务卡通过校验后接收没有挂起请求的 event/stream/reply。回调在读循环内执行，应尽快返回，避免在其中等待同一连接的回复。`Close` / `Done` 处理关闭。

客户端先校验入站帧。结构错误会结束连接。收到回复时，客户端用 `reply_to` 查找调用，再核对工作编号、发送服务和收件人的类型与编号。握手错配会失败，业务调用遇到地址或工作错配的合法帧时会丢弃该帧，继续等匹配的回复，直至取消、超时或断连。断连前已收到的终态仍然有效。

同一连接的首批请求共享握手。取消等待中的 `Call` 或 `Stream` 不影响其他等待者。已开始写入的请求仍可能到达对端，调用方超时后应先核对执行结果。同一连接内，每个在途请求使用独立的帧编号，重用仍在等待的编号会返回 `conflict`。

请求写出后，本地取消等待或流缓冲超限时，连接仅保留编号和回执匹配信息。对应终态到达或连接关闭后释放编号。排队时已取消且尚未写出的请求直接释放。单条连接的 `Call`、`Stream` 和已放弃但未收到终态的编号合计上限为 1024，另为 `cancel` 预留 1 个位置。满载时新请求返回 `resource_exhausted`。如果对端一直没有交付终态，需更换连接并核对原业务的执行结果。

`Send(call)` 写出后立即返回，匹配的回复或流分块仍交给 `OnEvent`。它与 `Call`、`Stream` 共用编号检查，收到普通回复或流终态后释放编号。每条连接最多保留 1024 个未结束的 `Send(call)`，再发会返回 `resource_exhausted`。对端一直不回复时，这些编号保留到断连。`Send(event)` 不占用这部分容量。

`OnEvent` 接收事件帧和匹配在途 `Send(call)` 的响应。已取消调用的迟到回复、终态后的重复回复和无对应调用的流分块会被丢弃。回调在读循环中执行，应尽快返回。需要等待同一连接上另一条回复的工作请放在回调之外。

每次尝试都应生成新的帧 `ID`。超时或取消只结束本地等待，旧回复仍可能到达。需要业务去重时保留相同的 `IdempotencyKey`。需要主动取消的流请使用 `Stream`。如果通过 `Send` 启动流，对端取消后未发送终态，该编号会占用名额直到连接关闭。

流式调用按工作和请求编号接收数据。调用方要检查最后一块的状态，单凭通道关闭无法判断是否成功。Go 客户端为每次调用最多缓存 256 个未读中间块，另保留一个终态位置。流式正文累计上限为 1 MiB，每次调用最多跟踪 256 个流编号。超限时本地返回 `resource_exhausted` 并停止接收，这不保证远端已停。

`Client.Stream` 按流编号分别整理序号。重复的中间块只交付一次，提前到达的块与未读队列共用上述容量。例如收到 1、3、2、4（结束），调用方依次收到 1、2、3、4。如果成功终态到达时仍有缺口，客户端保留已经交付的连续部分，并以 `invalid_argument` 结束本次调用。对端明确返回的错误仍原样交付。通过 `Send` 收到的 `OnEvent` 回调保留原始到达顺序。

取消本地上下文会释放接收通道。如需通知对端，使用 `CancelStream` 并传入原工作和流编号。在一个工作中分配不同的流编号，避免取消目标不唯一。若同一工作同时存在多个同名流，返回 `conflict` 并保留这些流。

Go 实现通过当前连接上的 `work` 和请求体里的 `stream` 定位流。一次请求中的各个流编号共用上下文和终态。取消命中时返回 1，结束该请求的所有流，并通知处理函数的 `ctx.Done()`。`Client.Stream` 主动取消后关闭接收通道，`Send` 的回调收到原请求的 `cancelled` 终态。返回 0 表示没有找到目标，仍应接收原请求可能在途的终态。

连接关闭时，服务端通知已经在输出的流。处理函数应在长循环或阻塞操作中响应上下文取消。取消无法撤回已发送的数据或已经发生的业务操作，也无法强制终止忽略上下文的处理函数。普通请求仍受原有期限约束。

### Server

- `NewServer(card, ...)` 先校验卡片；默认注册 `hello` / `health` / `metrics`，其余 method 用 `Handle` 注册。
- `Handler()` 返回挂在 `/spv2` 上的 HTTP handler；`Mux()` 返回完整 mux：`/spv2`、`/healthz`、`/readyz`、`/metrics`（OpenMetrics 文本）。
- 自行托管时，停止 HTTP 监听后还要调用 `Server.Close()` 关闭已升级的 WebSocket。服务骨架和设置中心会自动执行。已经受理的任务需核对执行方回报，断线不能证明任务已停止。
- 需要在回执之后继续推送事件时，可保留 `call.EventSender()`。它只持有连接和路由信息，通过 `ConnectionDone()` 感知该连接关闭。不同连接即使属于同一服务，关闭信号也各自独立。
- 选项有 `WithMaxMessageBytes`（默认 4 MiB）、`WithActionTimeout`（默认 30s）、`WithMaxInflight`（默认 64）、`WithMetrics`、`WithIdempotency`、`WithLogger`（默认 `log.Default()`；生产骨架传自己的 logger，见 `src/service/spv2_bridge.go`）、`WithHealthChecks`。
- 入站帧只补可选默认值，按原始必填字段校验，再检查收件人。未知 method 回 `not_found`，并发超限回 `resource_exhausted`。每个 call 的处理器在独立 goroutine 中执行。本连接等握手结束再分发首个业务帧，其他连接可并行推进。
- 服务端的普通并发预算为 `WithMaxInflight` 指定的 N。握手、调用控制（`call_control`、`owner_control`、`work_cancel`）和结果补报（`report_result`）各有 `min(2, N)` 个专用名额。三类合计最多借用 `N - min(2, N)` 个普通名额。只有已声明的内部短调用可使用控制和补报名额。默认服务端最多同时接纳 70 个调用，单连接仍限 64 个。单连接本身占满时，可通过另一条连接发送控制或补报。带流编号的 `cancel` 仍直接处理。
- `WithWriteTimeout` 限制服务端单次 WebSocket 写入，默认 5 秒。客户端用 `WithClientWriteTimeout` 设置。写失败后关闭该连接，实际执行情况仍需核实。写超时与处理方的 `WithActionTimeout` 各自计时，注册回执之后的事件推送也有写入期限。
- **丢弃必留痕**（spec 附录 A 第 1 条「无静默终态：drop 必计数」）：解不开 / 校验失败 / 超 body 上限 / 没有分发分支的入站帧，一律记 `sump_dropped_total{reason}` 并写一条日志（原因取值见 `server.go` 的常量表）。call 额外多回一帧错误 reply，只为不让调用方空等——同一种事件仍只记一次账，call 与 event 不分家。
- **panic 不外溢**：handler 的 panic 在 `invoke` 里被收成 `internal` 错误，回给调用方、记 `sump_panics_total{method}`、把栈写进日志；进程与这条连接继续工作。event 的 panic 同理，但不再另记 `sump_event_errors_total`（一个事件一个指标）。
- `Handler` 拿到的 `*Call` 提供 `Reply` / `ReplyError` / `SendEvent` / `SendStream` / `SendStreamError` / `Replied` / `WorkID`；handler 没回应时 server 会补错误 reply。
- `hello` 校验请求协议版本并返回服务卡。握手超时不会建立连接身份。已握手的连接拒绝再次握手，重新认证请新建连接。`health` 返回 status/version/uptime/checks；`metrics` 返回当前快照。event 交给同名 handler 处理，不产生 reply。
- `WithHealthChecks` 注入的探针由 `health` 与 `/readyz` 共用：按注册顺序执行，填充 `checks[].name/status/latency_ms` 并汇总 `ok | degraded | fail`；探针 panic 会收成单个 `fail`，不会带崩进程或连接。

### HTTP 观测

- `Server.Mux()` 一次挂好 `/spv2`、`/healthz`、`/readyz`、`/metrics`。
- `/healthz` 是纯存活检查，始终返回 JSON 的 `HealthResponse{status:"ok"}`；`/readyz` 执行同一组依赖探针，没有探针时返回 `ok` 且省略 `checks`，任一探针 `fail` 时返回 503，`degraded` 仍返回 200。
- `/metrics` 把 `Registry.Snapshot()` 渲染成 OpenMetrics 文本（counter/gauge/histogram，含 `_bucket` / `_sum` / `_count`）。

### 幂等

- `NewIdempotencyCache(ttl)` 创建缓存（默认 1h），用 `WithIdempotency` 挂到 server。
- 只有卡片声明 `idempotent:true` 且请求带 `idempotency_key` 的 unary call 才缓存；key 由 `from.kind` / `from.id` / `method` / key 组成。
- 同键的并发调用等待本轮结果。命中时复用原回复的内容与状态，按本次请求重写 `id`、`work`、`reply_to` 和 `to`。缓存仅在当前进程内生效，重启或到期后不再去重，流式结果不缓存。


### 参考链路 ref/

- `ref` 是协议可运行性的参考，不是生产实现：`entry`、`reasoner`、`memory`、`tool` 四个服务都用 `spv2.Server`，服务间用真实 WS。
- `memory` 落在 `MemStore`，提供 `context` / `work_get` / `cancel` / `lease_charge` / `message_post` / `message_claim` / `message_ack`。
- `reasoner.message` 走固定流程：先校验 message（agent 必须是同 work 的 agent/participant，且 `authority=none`）→ `memory.context` → `tool.echo` → `entry.deliver`；不接 LLM，不做 planner。
- `entry.deliver` 在配置了 `MemoryURL` 时先 `work_get` 并调 `AuthorizeDeliver`；为空则跳过校验（参考实现的简化，生产入口不能省）。
- `ref` 目前仍保留 `runtimeRefFor` 桥：把 work.agent 的 `authority=none` 在本地提升为 `runtime` 再交给 `Authorize*`。核心现在已允许 agent 携带 runtime，后续可以删掉这个桥。
- `ref/ref_test.go` 覆盖真实 WS 链路、message 拒绝路径、entry deliver 授权、memory.cancel 与队列/lease。

### Metrics

- `Registry` 支持 `Counter`、`Gauge`、`AddGauge`、`Observe`、`Snapshot`；相同名字 + 标签聚合为一条序列，快照按名字和标签排序。
- 直方图默认桶为 0.005 / 0.01 / 0.05 / 0.1 / 0.5 / 1 / 5 秒。
- server 自动埋 `sump_requests_total`（method/code）、`sump_request_duration_seconds`（method）、`sump_inflight_requests`（method）、`sump_dropped_total`（reason）、`sump_panics_total`（method）、`sump_unknown_event_total`（method）、`sump_event_errors_total`（method）；命名、单位和标签纪律由调用方负责，Registry 不强制。

## 最小示例

```go
srv, err := spv2.NewServer(card)
if err != nil {
    return err
}
srv.Handle("echo", func(ctx context.Context, call *spv2.Call) error {
    var in struct{ Text string }
    if err := call.Frame.DecodeBody(&in); err != nil {
        return spv2.ErrCode(spv2.CodeInvalidArgument, "body 无效", false, nil)
    }
    return call.Reply(map[string]string{"text": in.Text})
})
http.ListenAndServe(":9000", srv.Mux())

client, err := spv2.Dial(ctx, "ws://127.0.0.1:9000/spv2")
if err != nil {
    return err
}
defer client.Close()
call, err := spv2.NewCall("w1", spv2.HumanRef("portal"), spv2.ServiceRef("echo"), "echo", map[string]string{"text": "hi"})
if err != nil {
    return err
}
var out map[string]string
if err := client.CallDecode(ctx, call, &out); err != nil {
    return err
}
```

## 实现状态与边界

阶段、范围、文件地图与待办以 [IMPLEMENTATION.md](IMPLEMENTATION.md) 为准；README 只记录当前代码事实。

- 已落地：帧/卡片/校验、call/reply/event/stream、WS client/server、hello/health/metrics、HTTP `/healthz` `/readyz` `/metrics`（含健康探针与就绪语义）、`MemStore`（work/lease/queue/sweep/renew）、可选幂等缓存、`ref/` 参考链路。
- 连接认证与能力令牌：`hello_auth.go` 提供 `hello.auth = {name, ts, nonce, sig}` 的签名 / 验签与「ts ±300 秒 + nonce 10 分钟去重」的重放防护，连接身份经 `Call.Peer()` 给出；`Frame.Cap` 是可选的帧头能力令牌（逐跳原样透传，本模块**不解析、不验签**）。判定口径与各入口要求见 [protocol.md §10](../../docs/concepts/protocol.md#10-鉴权连接身份与能力令牌)。
- SQLite：`sqlitestore.go` 有 `SQLiteStore` / `NewSQLiteStore` 和 `sqlitestore_test.go`，测试已通过；但参考链路与默认测试仍用 `MemStore`，生产 memory 尚未接入，不把参考实现当成迁移完成。
- 未接入：tenant、`to.kind=capability` 的 handle、spawn/cross-owner；`cancel` 只在 `ref/memory` 有 handler，`renew` 只有 Store 方法，生产 method 未接。
- 测试缺口：没有 reconnect/heartbeat、stream 缺口/重复、专门的并发压测；`go test -race` 已通过。
- 迁移顺序：frontend → reasoner → memory → tools；v3 触发条件见 [spec §19](../../docs/concepts/spv2.md#19-实现顺序与-v3-触发)。

## 运行与测试

```powershell
cd src/spv2
gofmt -l .            # 应无输出
go test ./... -count=1
```

测试全部在本机内存/httptest 和 SQLite 临时库范围内跑，不依赖网络或外部服务。

## 协议与计划链接

- 协议：[`docs/concepts/spv2.md`](../../docs/concepts/spv2.md)
- 实现阶段/待办：[`src/spv2/IMPLEMENTATION.md`](IMPLEMENTATION.md)
