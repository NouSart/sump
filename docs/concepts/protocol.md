# 协议契约

> **读者**：要改协议、或写一个跨服务参与链的服务的人 ｜ **读完能做**：判断一个改动是否合规、按契约收发帧 ｜ **状态**：有效（SPv2.1，`v: "spv2.1"`）｜ **最后校验**：2026-12-13

这份文件只写**不可违反的约定**。线格式的完整定义（字段、校验、错误码、卡片）以 [spv2.md](spv2.md) 为准；本文不复述 spec，只写各服务必须遵守的契约。为什么这样设计见 [architecture.md](architecture.md)；动手写服务见 [../guides/add-a-service.md](../guides/add-a-service.md)。

## 1. 独立性硬约束

1. **独立进程**：可单独启动 / 停止 / 重启；除「设置中心地址」这一条引导配置外，不依赖任何其他服务正在运行。
2. **独立存储**：只读写自己的库与目录；**不得**直接访问其他服务的库表或文件。派生数据（缓存 / 向量 / 索引）必须可丢弃、可重建——**权威数据只有一份**，且在它的归属服务里。
3. **只经网络访问**：按地址点对点直连，不经过任何中转。
4. **不驻留链状态**：跨步状态住在会话服务的账本里（消息 / 触发 / 调用账 / 交付意图）；reasoner 是无状态单步处理器，不持有任何按会话索引的跨请求状态，处理完一步即释放全部上下文（运行时语义见 [agent-loop.md §1](agent-loop.md)）。
5. **语言自由**：任何语言都可实现。`src/protocol/`（Go 包）只是**参考实现之一**，不是规范本身。

> 判断一个改动是否合规的最快问法：**它需要别的服务配合修改吗？** 需要，就是设计走偏了。

## 2. 引导与生命周期

引导只靠三条配置：**自己的名字、自己的监听地址、设置中心地址**（其余是服务自己的业务配置）。

```text
启动 → 监听 /spv2 → 向设置中心 register（call；首次注册同步完成，中心不可达则启动失败）
     → 每 15s 发 heartbeat（event；间隔随名片声明 heartbeat_ms，中心据此判定离线）
     → 订阅 roster event（名册更新即替换本地通讯录）
     → 受理 call / event（按 method 分派 → call 回 reply、event 无回复）
     → 退出前发一条 status="bye" 的 heartbeat（中心立即摘除名册）
运行中断线：指数退避（1s → … → 30s 上限）重连并重新注册（名片无变化不广播——重连去重）
离线判定（中心侧）：2 × 声明心跳未见 → 摘除名册并广播；心跳晚到可从墓碑复归
```

- 服务名：小写字母开头的短名（`session` / `experience` / `images` / `qq` / `reasoner`）。
- 地址：`ws://host:port/spv2`。**所有服务只暴露 `/spv2`**；不存在 v1 `/ws` 业务端点。
- 重复注册必须幂等（同名重注册 = 更新名片）。
- **首次部署（或新增服务）先跑引导**：`settings-center -bootstrap -services <逗号分隔的服务名> -portal <门户名>` 只生成注册令牌与主人令牌（幂等、不启动服务）；各服务拿自己的令牌文件接入。文件布局、权限与校验口径见 §10.2。

## 3. 传输与帧

- **传输**：WebSocket；**编码**：MessagePack（二进制帧），`content_type` 也允许 `application/json` / `text/plain` / `application/octet-stream`。
- 落地库（不是规范，只是各语言的现成实现）：Go `vmihailenco/msgpack`、Python `msgspec`、TS `msgpackr`。
- **线协议只有一个单元：`Frame`**。没有信封套壳，没有 v1 的 `jump` / `response` 消息类型，也没有 `boss` 字段。
- **访问模型**：`src/service` 的出站连接**按目标地址复用**（同一目标 hello 只做一次，空闲到期与名册变化时回收）；只有「帧可证明未发出」的失败才自动重拨，帧写出后的失败如实报错、不自动重发。每次调用仍然只等一条 reply（`Fire` 发出即完）。与设置中心的控制连接常驻，用来收 `roster` / `settings` 事件。
- **名册同步**。中心向已有连接投递全量名册，再给注册者回复快照。每个接收端独立应用更新，`register` 成功只确认中心已登记。`Resolve` / `Call` / `CallWithRef` 查不到目标时立即返回「未知目标服务」，上层自行决定是否等待。
- **握手遇到名册延迟**。如果第一次尝试的 `hello` 收到 `permission_denied` 且 `details.reason` 为 `peer_key_not_in_roster`，已登记的调用方可在原拨号次数上限内等 25 ms，再尝试一次。等待前后都要确认本机名册中的自身地址和公钥仍相符。取消、关停、目标换代或第二次握手仍被拒时终止。签名不符、仅有提示文字或业务处理器返回同名错误均不会触发这次重拨。见 `src/service/roster_handshake_test.go`。
- **信任边界**：内部 WS 的连接身份由 `hello.auth` 验签给出（默认 strict，见 §10.1）。`from` 是发送方填的字段，strict 下 `from.id` 必须等于连接身份，不一致的帧被拒；`authority` 由服务端按连接身份与账本事实推导，**帧里自带的值不被采信**。它防的是「本机其它进程冒充服务」，不防同机管理员、内核与拒绝服务，部署前提仍是「可信本机 / 内网」，**不要直接暴露公网**（威胁模型见 §10.4；另见 [approval.md](approval.md) 第 9 节）。

**帧**（`src/spv2/frame.go`）：

```jsonc
{
  "v": "spv2.1",          // 协议版本，必填且只能等于 spv2.1
  "id": "01J...",         // 帧 id；reply 用 reply_to 指回它
  "type": "call",         // call / reply / event / stream
  "work": "01J...",       // 必填；同一条用户请求全链共享（见 §7），也是 work 身份
  "from": { "kind": "service", "id": "qq", "authority": "none" },
  "to":   { "kind": "service", "id": "reasoner" },
  "method": "message",
  "content_type": "application/msgpack",
  "body": { }             // method 的数据；MsgPack 编码的字节
}
```

- 必填：`v` / `id` / `type` / `work` / `from` / `to`；`call` 与 `event` 还必须有 `method`。
- 可选：`reply_to` / `content_type` / `schema` / `idempotency_key` / `stream` / `status` / `error`。
- `reply`：`reply_to` 必填、`status` 只能是 `ok` / `error`，`error` 与 `status` 严格对应；`reply` 不得带 `method` / `stream`。
- `event`：单向通知，不产生 reply；`event` 不得带 `reply_to` / `status` / `error` / `stream`。
- `stream`：`reply_to` 与 `stream{id, seq, end}` 必填；终态块带 `status`（`end=true`），非终态不得带 `status` / `error`。
- `from` 的 `authority` 帧级规则：human 只能 `owner` / `none`；agent 允许 `none` / `runtime`（`delegated` 未设计）；service / system 只能 `none`。
- `authority` 只是帧级形状约束，**不是授权依据**：连接身份（§10.1）与账本事实（该 work 的 entry / agent / owner，见 §7）说了算，帧里自带的值不被服务端采信。
- **未知字段必须忽略**；`to.kind=capability` 在 v2.1 未设计，回 `not_supported`。

## 4. 帧类型与控制面

| type | 方向 | 语义 |
| --- | --- | --- |
| `call` | 任何服务 → 任何服务 | **唯一的「访问」动作**；目标可以是自己（同服务自调，如 debug_call）；等一条 `reply` |
| `reply` | 被调方 → 调用方 | `status=ok` 带 body，`status=error` 带 `error{code,message,retryable?,details?}` |
| `event` | 任何服务 → 任何服务 | 单向通知（如 `heartbeat`）；不产生 reply |
| `stream` | 被调方 → 调用方 | 流式响应块；`stream.end=true` 表示终态 |

设置中心是普通服务，只是 method 特殊：

| method | 形态 | 方向 | 语义 |
| --- | --- | --- | --- |
| `register` | call | 服务 → 设置中心 | 注册（body = 名片 `RegisterPayload`）；**reply 里带全量名册 `RosterPayload`** |
| `heartbeat` | event | 服务 → 设置中心 | 报活（默认 15s）；`status="bye"` = 退出 |
| `roster` | event | 设置中心 → 各服务 | 全局清单推送（全量 + revision） |
| `settings` | event | 设置中心 → 各服务 | 设置变更与下发结果 |
| `roster` / `ping` | call | 任何服务 → 设置中心 | 主动拉名册 / 连通性（推送丢失或重启后的自愈手段） |
| `report` | call | 服务 → 设置中心 | 错误上报 |
| `list_settings` / `set_setting` / `reset_setting` / `report_setting` | call | 任何服务 → 设置中心 | 设置查询与变更（见 [add-a-service.md](../guides/add-a-service.md)） |
| `configure` | call | 设置中心 → 服务 | 设置下发（由 `src/service/` 骨架统一承接） |
| `hello` / `health` / `metrics` | call | 任何服务 → 任何服务 | 取服务卡 / 健康 / 指标（`spv2.Server` 内置） |

名册携带 `name` / `addr` / `title` / `description` / `methods` / `heartbeat_ms`（`protocol.ServiceCard`）。`methods[]` 是完整 method 声明（含 `input`/`output` JSON Schema，键与 hello 卡一致），也是名册里**唯一**的能力清单：给人看的散文写在各自 Schema 顶层的 `description` 里，没有单独的 provides 字段（删除登记见 §8）。体积上限：单个 method 的 `input`+`output` ≤ 16 KiB、整张卡的 `methods` ≤ 256 KiB（均按 MessagePack 编码计），注册时超限拒绝并报错（不静默截断）。

## 5. Method 词汇与工具暴露

### 5.1 保留 method（链机制，语义不可改）

`message`（唯一入口：human / 入口 service / agent）/ `context`（会话基座只读投影：消息 + 任务；单步推理的活组装走 `step_open`，见 §5.4）/
`deliver`（终点直达结果归属方）/
`store`（会话记录写）/ `save` `fetch`（图片 / 文件链）/ `report_result`（异步受理的补报；同步调用由 agent 补报，见 §6）/
`resume`（账本服务 → agent 的单步唤醒：解 work/trigger 后执行无状态单步，不写账本）。

这些是**协议级词汇**：即便某个服务提供了同名 method，也**不作为 LLM 工具**暴露。
另有**骨架保留 method** `configure`（设置下发专用，由 `src/service/` 骨架统一承接；它在名册的 `methods[]` 里，但 `tool: false`，不作 LLM 工具）。

### 5.2 服务自定义 method

在服务内唯一即可（`to` 已指明服务，不需要全局前缀）。命名：小写 + 下划线。

### 5.3 工具名映射与暴露规则

LLM 工具名 = **`<service>__<method>`**（由 reasoner 依据名册 `methods` 生成；工具参数 = 该 method 声明的 `input` JSON Schema 的深拷贝，空 Schema 回退 `{"type":"object"}` 并计数告警）。名册条目没有 `methods` 就没有可暴露的工具——不再有第二份能力清单可以回退。

**暴露 = 显式声明**：method 要在名册的 `methods[]` 里声明 **`tool: true`** 才暴露给 LLM，工具参数用该 method 的 `input` Schema；未声明的 method 只可被「直接调用」访问，对模型不可见。另有两道硬闸（即便声明也不暴露）：

1. 链机制保留 method（§5.1）；
2. 调试 / 测试 method（如 reasoner 的 `echo` / `debug_jump`）。

两闸同时作用于**执行面**：模型若仍指名调用未提供（或保留 method）的工具，reasoner 在执行前直接拒绝，错误作为工具结果回给模型——不会发生真实调用。

> 为什么必须显式声明：第三方服务的动作无法被 reasoner 的硬编码表覆盖，必须由服务自己表态。

**工具并发**：单步内的工具调用并发执行；reasoner 侧默认单步上限 10（可配置，`-1` = 不限制），超限排队（信号量随请求生灭，不建按会话索引的内存表）。同一服务的多个调用可并发重复进行，不做去重。

**给新服务的建议**：管理 / 调试类动作（改配置、清库、发号施令型代理）**默认不要暴露**给 LLM；能力类动作（查、算、取、发）才是给模型的。

**结果多大由提供方决定**：如果能力类动作回的是大块数据（图片、文件、长列表），提供方要自己给结果设上限并按需分片（例：`images.fetch` 默认只回缩略图，要看细节用矩形参数取局部），不要把「会不会撑爆上下文」的判断留给 reasoner——reasoner 不认识任何具体动作名（只按声明与协议级保留名单判断是否暴露），第三方服务它认不出来。

### 5.4 v2 context 与调用账本（现行）

`context` 是 session 提供的现行入口（schema `context/2`，S-001 §3.1）；名字在记忆域拆分时从 `context_base` 还回 §5.1 的保留名。四态：pending / assembled / completed / expired。请求只带 `work` + `trigger`；响应含 `messages` / `task` / `work` / `snapshot_id` / `expires_at` / `degraded` / `warnings` / `assembled_at` / `trigger_state` / `completed`。

- **快照只冻结基座**（messages / task / work）；experience 的注入由 reasoner 在 assembled 快照之上**每次现取现拼**（R-026-D1=(a)）。`completed` 只补 ACK：不读快照、不注入 experience（R-026-D2）。
- `work_open` 在建链前登记 work 与它所属的任务（幂等；`works.task` 的唯一写入口）；`trigger_complete` 在模型输出与后续动作安全落库后收口本轮；`transcript` 只读地按 `snapshot_id` 重放文本（S-001 §3.2）；`call_open` / `call_control` / `call_status` / `resident_list` 是调用账本与常驻目录。
- **单步认领与提交**（第三步 M2）：`step_open {work, trigger}` 原子认领一次触发（`claim_id` 围栏 + 租约，时长 = 设置项 `step.lease_ms`）并按范围活组装上下文（入口根 work 按任务、子 work 按 work；不落快照）；回执 `phase` 三选一：`reason`（正常推理）/ `redispatch`（带未受理调用的原 `call_id` / 服务 / 动作 / `input` / `sync`，供原幂等键补派发）/ `deliver`（completing 触发重发同一 `deliver_id`）。**work 级认领互斥**：同一 work 同时只有一个活跃单步——同 work 其他触发持有未过期租约（running / completing 都算忙，租约按时间解析比较）、该 work 有待确认交付（`deliveries.state=pending`）或 work 已终态 → `conflict` 且零改写（原 pending 原样保留）；自己的 completing 触发重发同一 `deliver_id` 可重认领；已过期租约不算忙（对账重开）。`step_commit {work, trigger, claim_id, outcome}` 校验围栏后单事务落账本步结果并释放认领（outcome 四选一：calls / final / parked / failed——failed 为只增分支，`{text}` 是失败原文：落 reasoning（`meta.step_failed:true`）、触发置 completed、work 合法迁移到 stalled；判定并入 outcome）；围栏不匹配回 `conflict` 且零副作用，同 claim_id 重放只读已落账事实；同一 work 已有待确认交付（`deliveries.state=pending`）时非静默 `final` 回 `conflict` 且零副作用（一个 work 同时至多一份未确认交付），静默 `final` 也不得跨过仍 pending 的交付且与 work→done 同事务；交付收口（`trigger_complete`）把交付行 sent、触发 completed、work→done 放在同一事务。`calls` / `parked` / `failed` 提交成功后（事务外）按 `(created_at, kind, item)` 最早交接唤醒该 work 一个 eligible pending 触发（work stalled/终态不自动唤醒；通知失败或崩溃由对账兜底）。`wake {work, trigger}` 幂等登记待处理触发并尽力向 `work.agent` 发 `resume`（校验通过即回受理回执 `accepted`，完整一步在后台受管执行——有界并发与饱和指标、每步 panic 隔离、尝试预算取 `lease_until` 减提交余量、服务生命周期 ctx；结局只以账本为准；通知失败只记日志与指标，对账兜底）。三者都 `tool: false`；运行时语义见 [agent-loop.md §1](agent-loop.md)。
- 这些 method **都不作为 LLM 工具**暴露；协议字段均为加法。
- **能力令牌的账本裁定**（第四步 D）：`cap_verify` 由 session 实现（`tool: false`），供没有会话账本的执行类服务核对「这枚令牌是不是这条 work 的入口签发的」。入参在帧头（`work` + `cap`、不发 body），回执 `{ok, caps}`：`ok=true` 需要三者同时成立——帧头令牌与 `works.cap_token` **逐字节相同**、令牌载荷的 `iss` 等于该 work 的 `entry`、调用方是名册里的已认证服务；`ok=false` 不区分失败原因（避免把回执变成探测接口）。工具拿到 `caps` 后自己核对「我需要的那项在不在」。实现与用例见 [src/session/cap_verify.go](../../src/session/cap_verify.go) 的 `TestCapVerifyDecidesByLedger` / `TestCapVerifyRequiresIssuerIsEntry`。
- **owner 侧控制面**（R-029）：`owner_status {ids}` / `owner_control {id, op, ttl_ms?}` 是执行服务对 session `call_status` / `call_control` 的对端。`id` 是 owner 自己的受理句柄（session 侧对应 `calls.remote_item_id`，不是 session 的 `call_id`）。`states` 只含 owner 认识的句柄；`recovery_complete=false`（启动早期、持久受理记录未恢复完）时「不认识」不能判 orphaned。`exec` 成功值为 `paused` / `running` / `cancelled`，空串 = 已确认但未带状态维，其它值 = 未确认（`reason` 说明为什么）；不支持的操作回 `not_supported`、不认识的 id 回 `not_found`，都不假装成功。未接控制面的服务不注册这两个 method（direct call 得 `not_found`）。
- 旧的按会话现拼的上下文方法（`{conversation, messages, ...}`）与无幂等键的 `store` 分叉已在 P2c 删除；回滚 = revert 切换提交并保留旧库（不清库）。
- `transcript` 的默认口径（`snapshot_id` 必填、`budget.max_chars` 按字符计、文本按消息顺序 `role: content`、`omitted` 只数整条丢弃）登记在 [transcript.go](../../src/session/transcript.go) 文件头与 `transcript_test.go`；S-001 §3.2 未定义 budget 与文本格式。
- 未闭环项（grants、图片索引、owner 恢复流程等）见 [TODO.md](../../TODO.md)「v2 契约层未闭环」。

## 6. 异步：受理即回执与补报

有些动作的耗时不可预期（跑一条命令、跑一次训练）——让调用方等结果既会撞上工具超时，也违反「边界」：等待不该跨服务传递。

**声明**：`methods` 里 `long_running: true` 表示该 method **受理即回执**——reply 只表示「已受理」，并给一个句柄：

```jsonc
// 调用方 → 服务（call）
{ "method": "run", "body": { "command": "ls -la" } }
// 服务的 reply（status=ok；body 只表示已受理）
{ "item_id": "01J…", "phase": "queued" }
```

**幂等**：受理类 method 在名片上同时声明 `idempotent: true` 与保留时长 `idempotency_ttl_ms`；同一调用方用同一 `idempotency_key` 的重复派发**只执行一次、返回原回执**（重放门控由服务骨架统一启用，服务不各自维护缓存）。不带幂等键的旧调用方不走这层缓存。键与 TTL 的语义见 [spv2.md §9.1](spv2.md)。

**补报**：后续每条进展都是受理方 → 补报目标的一次独立 `call`（`method: "report_result"`；`to` **由受理帧头 `report_to` 决定，为空时回原调用方 `from`**；`from` = 受理方自己；帧头原样回传 `call_id`；路由与帧字段语义见 [spv2.md](spv2.md) §3.2 / §7.8）：

```jsonc
// 受理后第一条：accepted（只有带 report_to 的调用才补）
{ "item_id": "01J…", "phase": "accepted", "final": false, "report_id": "01J…", "report_seq": 1 }
// 进展
{ "item_id": "01J…", "phase": "approved", "text": "审批通过，已开始执行\n$ ls -la", "final": false, "report_id": "01J…", "report_seq": 2 }
// 终态
{ "item_id": "01J…", "phase": "done", "text": "命令执行完成（退出码 0，耗时 12ms）…", "final": true,
  "report_id": "01J…", "report_seq": 3,
  "data": { "exit_code": 0, "stdout": "…", "stderr": "", "duration_ms": 12 } }
```

- `item_id`：受理回执里的句柄（补报据此配回这一次受理）；补报的 `phase` 与 `data` 内容由服务自定；受理回执里的 `phase` 与补报同一词汇（受理就是第一个阶段；shell 当前：`queued`）。
- `report_id` / `report_seq` **由受理方自己生成**：`report_id` 在重试间保持不变，`report_seq` 在同一 `call_id` 内从 1 单调递增（受理补报占 1）。账本按这两个值去重——同一条补报重发回 `duplicate`，不重复入账、也不再通知。
- **受理后先补一条 `accepted`**（`report_seq = 1`）：账本据此把这次调用推进为「已受理」并回填受理句柄（`calls.remote_item_id`），owner 控制面与对账从此有对象可问。旧调用方不期望这条，所以只有带 `report_to` 的调用才补。
- `text` 是可直接阅读的正文（消费方据此注入上下文 / 呈现）；`final: true` = 该次受理的最后一条。
- **补报直达账本，不经推理服务转发**：帧头带 `report_to` 时，补报由受理方**直接发给补报目标**（现行 = session 的 `report_result`）——受理方不认识任何账本服务的名字，只按帧头路由。账本入账后由账本服务向该 work 的 agent 发 `resume` 唤醒（运行时行为见 [agent-loop.md §1](agent-loop.md)）。没有 `report_to` 的调用（如门户网页终端直调 shell）补报回原调用方，账本里没有这次调用。
- **谁能补报**：受理了该次调用的服务——账本按 `calls.service` 与帧头 `from` 比对（`from.kind` 必须是 service）；**`sync=true` 的调用还可由该 work 的 agent 补报**——同步工具（名册未声明 `long_running`）由 agent 在单步内执行，结果用同一个 `report_result` 入账（帧头带 `call_id`，`final=true`，出错也补报 failed），之后与工具直报完全同路（见 [agent-loop.md §1.3](agent-loop.md)）。其它来源替别人补报一律拒绝；补报的帧头 `work` 还必须与 `call_id` 所属的 work 一致。
- **零阻塞**：受理回执不等审批、不等执行；补报各自独立一跳；补报目标离线 = 发不出去（服务只记日志，不排队补发）。
- 重放与未知调用都不改状态：同一条补报重发回 `duplicate`；`call_id` 在账本里查不到回 `not_found`。都不静默丢弃。
- **与「工具超时」的关系**：异步动作的受理是瞬时动作，单次工具超时（默认 60s）不再约束实际执行时长（由服务自己的执行超时管）。

## 7. 链机制要点（写「参与链」的服务必读）

- **结果归属（`from`）**：SPv2.1 没有 `boss` 字段，**结果归属方就是帧头的 `from`**。每跳的 `from` 由发送方自定、**不可丢失**；任务发起者必须收到最终结果。入口服务必须把 `from` 设成**自己**（qq 与门户都如此）：少了它或认错，回答照样生成，但**回不来**——reasoner 只按账本里该 work 的入口交付，认错就是静默丢弃。交付失败不收口（触发保持 completing），由对账以 deliver 阶段重发同一 `deliver_id`（见下方「失败处理」与 [agent-loop.md §1.4](agent-loop.md)）。
- **`work`（链路 id）**：同一条用户请求全链共享，用于调试 / 审计；现有实现把 `work` 当 v1 的 `trace` 用，逐跳原样传递。
- **deliver**：链终点判定结束后**直达结果归属方**（不沿链逆向回传）。发起任务的接入服务（如 qq）必须实现 `deliver`。交付帧头带 **`idempotency_key = deliver_id`**（由 `(work, trigger)` 确定，落账在 session 的交付意图里）；入口按幂等键去重，同键重发只执行一次、回原回执——交付端到端精确一次（见 [agent-loop.md §1.4](agent-loop.md)）。
- **无状态单步**：入口 `message` 到达后，reasoner 只做 `work_open` + `store`（载荷带 `wake:true`）即返回；session 入账后创建 user 触发并唤醒 agent。每一步的上下文由 `step_open` 从账本活组装（experience 注入每次现取现拼，缺席按软降级标注）；**拿到组装好的 messages/task 才调 LLM API**，session 失败直接回错误。步骤之间不驻留任何进程内状态。
- **工具结果入账**：补报直报账本入账 → session 按调用行的通知模式评估唤醒（`each` 逐条 / `batch` 攒批）→ 下一个单步。**工具参数的数字一律按整数归一**（LLM 的 JSON 数字是 float64，直接进 msgpack 会让服务侧的整数字段解码失败）。
- **发出即完**：一步 = 收到唤醒 → 认领 → 处理 → 发出下一跳 → 结束；没有长挂起的链——等结果发生在账本里（触发待处理），不在进程内。
- **用户附注（`notes`）**：入口服务把「用户在界面上直接做的操作」以 `notes` 块随下一跳投递——与用户说的话在数据层分开，reasoner 渲染成前缀块。交给 `batch` 的 `user_hold` 的 `Notes` **不再重复**放进消息的 `notes`；被停手时未开始的项已作废、**不会自动重跑**，附注必须写明这一点，否则模型会以为任务还完整。规则见 [batch/README.md](../../src/batch/README.md)。
- **来源标注（`message.sender`）**：入口服务把「谁说的、在哪说的、多少人看得见」作为**结构化事实**随消息带上（`channel` / 发送者 id 与名字 / 群 id 与群名 / `group_size` = 扩散面 / `owner` / `mentioned`）。渲染成正文标签的实现在协议包里只有一份（`protocol.Sender.Label()`），所以**记忆里存的、模型看到的**是同一句话：

  ```text
  [私聊 · 张三(10001) · 主人] 你好
  [群聊 · 群「编程交流」(67890) · 12 人可见 · 张三(12345) · 非主人 · 未@我] 你好
  ```

  标签是**事实不是权限**：授权与否由模型按主人的设置判断（`owner` 只说明这次发言是不是授权人本人）。取不到的项宁可写「人数未知」也不编数字——猜错的方向必须保守。单用户入口（门户）不带 `sender`，行为与旧版一致。

  同一条事实也以 `meta.sender`（JSON，键名与线路一致）随记录落库：入口服务直接落库（qq 的「只记录」路径）与推理侧代写记忆都调用 `protocol.MessageMeta`，所以**两条路径写出来的记录长得一样**；附件 id 只在有时才写，空数组不占键。
- **来源标签与任务名**：正文带标签后，从第一行推任务名会推出一串标签，而任务名要显示在界面会话树里。入口服务因此在 `work_open`（`task_name`）里显式给出人话标题；不给则沿用「取正文第一行」的旧规则。`store` 只认 `work`，任务归属由 `work_open` 的 `LinkWorkTask` 决定（已挂别的任务 → `conflict`）。
- **失败处理**。出站连接池仅在业务帧确定未发出且错误允许重试时重拨，`PoolDialAttempts` 默认共两次尝试。握手完成后的错误原样上报或标记送达状态未知，连接池不重发业务。等待工具补报到期时，session 记录本地判断，保留执行端已知状态和后续修订。模型失败置 work 为 `stalled`，入口可 `retry`。交付失败保留 `completing`，对账时沿用同一个 `deliver_id`。详见 [推理与对账流程](agent-loop.md)。

## 8. 兼容与版本

- 帧的 `v` 是协议版本（当前 `"spv2.1"`；`Frame.Validate` 只接受它）。
- **method 与字段只增不改**：已有 method 的语义与 body 字段只做加法；删改 = 破坏性变更。
- **破坏性变更登记：名册与注册名片移除 `provides`**（2026-12-10，WP-1.2d 切换提交，用户批准的重构路线图内）。这是本条红线唯一的例外，且只删字段、不改任何 method 语义。迁移办法：`provides[].action` → `methods[].name`；`tool` / `long_running` / `batchable` 取 method 上的同名标志；`provides[].input` / `output` 的散文 → 该 method `input` / `output` Schema 顶层的 `description`。外部实现（第三方服务与名册消费者）必须改读 `methods[]`：还发 `provides` 的实现会被当成未知字段忽略（名册里看不到自己的动作），还读 `provides` 的消费者只会拿到空（模型看不见任何工具）。
- **未知字段必须忽略**（解码时不得因多字段报错）；**未知 method 的 `call` 必须回错误 reply**（`status=error`、`code=not_found`），不得静默丢弃；未知 method 的 `event` 无法回复，只记指标 `sump_unknown_event_total`。
- 不使用 `reply_to` 之外的关联字段：请求 ↔ 回复只靠 `reply_to` 配对。
- 【待定】`src/protocol/` 是否对外发布版本（当前为仓库内本地模块，`v0.0.0` + `replace`）。

## 9. 命名基线（防漂移）

**名字只增不改；改名 = 破坏性变更，须在本表登记替代名与迁移说明。** 新增任何名字前先对照本表：

| 类别 | 规则 | 现有值 |
| --- | --- | --- |
| 帧类型（`type`） | 裸名词，四选一 | `call` `reply` `event` `stream` |
| 控制面 method | 小写下划线 | `register` `heartbeat` `roster` `settings` `ping` `report` `list_settings` `set_setting` `reset_setting` `report_setting` `configure` `hello` `health` `metrics` |
| 业务 method（`call.method`） | 小写下划线、动词_名词；保留 method 见 §5.1 | `embed` `run` `report_result` `approval_request` `approval_pending` `approval_decide` `approval_list` `capabilities`；timer：`sleep` `cancel` `list`；session：`conversation_open` `conversation_archive`；experience：`remember` `forget` `consolidate` `note` `dig` `lineheads` `prune` `publish_session` `shared_sessions` `shared_forget`；files：`save` `fetch` `read` `write` `edit_word` `edit_ppt` `edit_pdf` `outline` `read_range` `find` `patch` `verify` |
| v2 method（现行） | 小写下划线；语义见 §5.4 | `context` `work_open` `trigger_complete` `transcript` `call_open` `call_control` `call_status` `resident_list` `step_open` `step_commit` `wake` `cap_verify` |
| 账本唤醒 method | 小写下划线；账本服务 → work 的 agent 的单步唤醒：解 work/trigger 后执行无状态单步（step_open 认领 → 一次模型 → step_commit 落账 → 派发 / 交付），不写账本；只认会话服务来源，不作工具（`tool: false`） | `resume` |
| owner 控制面 method | 小写下划线；执行服务侧对 `call_status` / `call_control` 的对端（S-001 §3.4 / §3.5）；不作工具（`tool: false`） | `owner_status` `owner_control` |
| 退役 method（词汇保留） | 名字保留；不得用同一名字表示其他语义；历史语义与替代机制在此登记 | `step`（原自跳继续；实现已于 8c403ad 删除；无替代 method，步骤由 session 账本唤醒推进：`wake` → `resume` 单步） |
| 帧头字段（`Frame`） | snake_case；可选即省略（omitempty），未设置时编码后不得出现该键；只在 `call` 上有语义；**不参与请求↔回复配对**（配对只靠 `reply_to`，见 §8） | `call_id`（调用账本标识，语义见 [spv2.md](spv2.md) §3.2；与 v2 载荷里的 `call_id` 是同一个账本 id，来自 session 的 `call_open`） `report_to`（补报目标，为空 = 回给 `from`） `cap`（能力令牌原文，逐跳透传；格式与判定见 §10.3） |
| 注册与 hello 载荷字段 | snake_case；可选即省略；只在 `register` / `hello` 的 body 里，未设置时线上不出现该键 | `enroll_token`（注册令牌明文，配了 `-enroll` 才带） `pubkey`（本服务 Ed25519 验签公钥，32 字节无填充 base64url） `auth`（`hello` 的连接认证：`{name, ts, nonce, sig}`，见 §10.1） |
| 载荷字段 | snake_case；可选即省略（omitempty）；跨服务新字段先在本表落一行 | `key` `value` `default` `overridden` `cause` `service` `results` `ok` `error` `heartbeat_ms`；设置项三类标记：`secret` `readonly` `set`；服务自报：`actual` `reported`；用户消息：`images` `files` `notes`（附注不是用户说的话）；上下文消息：`image_ids` `file_ids`；batch：`on_error`（`continue` 默认 / `stop`）`kind`（`once` / `resident`）`wake`；文件链：`filename` `files` `file_ids` `truncated` `sheet` `cell` `edits` `updated` `operations` `op` `old` `new` `replaced` `pages` `degrees` `properties` `applied`（`patch` 也用它）；文档链：`doc_kind` `digest` `depth` `node` `nodes` `node_count` `chars` `tables` `parts` `warnings` `offset` `limit` `total` `next` `regex` `matches` `run` `start` `end` `context` `range` `anchor` `exact_anchor` `exact_digest` `diff` `before` `after` `contains` `not_contains` `failures`；节点字段：`type` `level` `children`；embedding：`texts` `query` `vectors` `dim` `model`；异步受理与补报：`item_id` `phase` `text` `data` `final`；shell：`command` `work_dir` `exit_code` `stdout` `stderr` `stdout_bytes` `stderr_bytes` `timed_out` `truncated` `duration_ms`；timer：`ms` `note` `fire_at` `seq` `timers` `caller` `status`；共享经验库（跨会话只放提炼物）：`session_id` `task_id` `title` `goal` `outcome` `capabilities` `private` `sessions` `archived` `exclude` |
| v2 载荷字段（现行） | snake_case；结构见 `src/protocol/payloads_v2.go` 与 `payloads.go` 的 `StorePayload`；只在 v2 method 的 body 里出现 | `work` `visibility` `client_item_id` `report` `report_id` `report_seq` `source_service` `remote_item_id` `trigger` `trigger_state` `snapshot_id` `completed` `assembled_at` `degraded` `repair_hint` `budget` `max_chars` `omitted` `call_id` `control_id` `exec` `observe` `pausable` `ttl_ms` `exec_deadline_ms` `owner_service` `owner_recovery_complete` `origin_session` `deduped`；owner 控制面：`ids` `states` `recovery_complete` `reason` |
| 审批载荷字段 | snake_case；结构由 `src/protocol/approval.go` 定义 | `schema_version` `plan` `decision` `decision_id` `plan_digest` `policy_version` `reason_code` `valid_for_ms` `llm_feedback` `summary` `unknowns` `rule_ids`；补报新增 `approval`；第二层：`requested_by` `created_ms` `expires_ms` `note` |
| exec 域执行描述字段 | 当前 `plan` 是命令域专用结构；每个字段只保留一个语义 | `version` `command` `work_dir` `shell_path` `args` `dialect` `platform` `profile` `timeout_ms` `max_output_bytes`；`dialect` 只表示 shell 方言，`profile` 只表示执行环境约定 |
| 域判别字段（将来） | 新增第二个执行域时定义独立字段；当前协议尚未发送，不复用 `dialect` | 建议 `kind`，取值如 `exec` / `fs` / `http`；其他域各自声明执行字段组，裁决包、摘要绑定、有效期、fail-closed 共用 |
| 审批枚举 | 取值由 approval 服务定义，见 [approval.md](approval.md) | `decision`：`allow` / `deny` / `review`；`reason_code`：`RULE_ALLOW` `POLICY_DENY` `DYNAMIC_BEHAVIOR` `NO_MATCHING_RULE` `PARSE_ERROR` `UNSUPPORTED_DIALECT` `CONTEXT_UNKNOWN` `RUNTIME_MISMATCH` `LIMIT_EXCEEDED`，第二层用户裁决：`USER_APPROVED` `USER_DENIED` |
| 服务名 | 小写短名 | `settings-center` `reasoner` `session` `experience` `images` `files` `qq` `shell` `timer` `batch` `mcp` `frontend` `embedding` `approval` |
| 设置键 | `<域>.<名>` 小写 + 下划线；由服务自己声明 | `tool.notify_mode` `tool.concurrency` `tool.timeout_ms` `concurrency` `max_concurrency` `max_inflight` `max_items` `item_timeout_ms` `preview_bytes` `job_ttl_ms` `resume_on_start` `report_max_attempts`（batch 单条补报尝试上限 R，默认 3；首条落盘计首次，达到上限转投递未知并停止自动重发） `report_probe_limit`（batch 旧任务补报前探候选上限 M，默认 8；无水线时最多探测多少个新候选，全冲突则记缺口停止）（batch 现状是裸键；按本行规则改名属于破坏性变更，见 TODO.md 的命名统一） `context.history_limit` `step.lease_ms` `reconcile.interval_ms` `call.accept_timeout_ms` `call.exec_timeout_ms` `deliver.retry_ms` `context.core_limit` `context.core_max_chars` `context.rel_limit` `context.rel_max_chars` `context.embedding` `share.on` `share.sessions_limit` `share.digest_chars` `shared_db` `max_mb` `read_max_chars` `owner` `group.mode` `sweep_ms` `heartbeat_fallback_ms` `exec.shell` `exec.root` `exec.timeout_ms` `exec.max_output_kb` `exec.max_running` `approval.service` `approval.timeout_ms` `policy.json` `max_ms` `max_pending` `portal` `llm.base` `llm.model` `llm.key` `session` `experience` `experience.timeout_ms` `images` `files` `auto_approve` `reflect.on` `name` `addr` `center` `settings` `napcat.url` `napcat.token` `reasoner` `http.token` `db` `dir` `web` |
| 名片字段（`methods[]`） | 小写下划线；跨语言一致；method 是名片里唯一的能力清单 | `name` `shape` `version` `tool` `idempotent` `idempotency_ttl_ms` `streaming` `long_running` `batchable` `timeout_ms` `description` `input` `output` |
| 名片字段（服务级） | snake_case；只增不改；未设置时线上不出现该键 | `title`（本服务的展示名，给人看：核心服务按名册渲染入口名，不在自己代码里写死门户名） `pubkey`（Ed25519 验签公钥，来自注册载荷；连接认证用） `capabilities`（公开能力标签；现有取值 `portal` = 可替自己的主体签发能力令牌，只能由引导清单授予。它与共享经验库载荷里的同名 `capabilities` 不是同一个字段） |

审批设置键补充：`policy.json`（approval 声明的规则快照配置）。`approval_result` 没有注册为动作；审批结果作为 `approval_request` 的响应返回，并由 shell 的 `report_result` 承载后续反馈。

MCP 设置键补充：`http.token` 与 `remote.<id>.token`（秘密）、`http.addr` / `config.path`（只读）。MCP 的方法名、连接与工具目录属于 `mcp` 的外部协议，不新增 SUMP 帧字段。外部请求进入 SUMP 时，由 `mcp` 生成独立 work（当链路 id 用）并作为结果归属方（`from=mcp`，结果归属即 `from`）；反向调用沿用原始 SUMP 请求的 `reply_to` 关联。受理回执不得当作最终执行结果。

MCP 导入动作的 `methods[].batchable` 为 `false`；导入授权不包含 batch 代理执行授权。batch 对此返回 `BATCH_NOT_BATCHABLE`，直接调用及其并发不受影响。

MCP 同步导入结果：`phase` 为 `completed` / `failed`，`is_error` 表示远端工具是否明确失败，`content` 保留 MCP 内容块，`structured_content` 保留已校验的结构化结果；工具明确失败仍是已成功翻译的响应，`reply.status=ok`。传输或契约失败使用 `reply.status=error`，不可据此认定远端没有执行。详见 [mcp/README.md](../../src/mcp/README.md)。

MCP 异步导入由绑定配置 `async: true` 固定声明该 method 的 `long_running: true`。先返回 `{item_id, phase:"accepted"}`，之后按受理帧头路由补报（带 `report_to` 就发它、受理后先补一条 `accepted`，否则回原来源），work 不变地发送现有 `report_result`，帧头回传 `call_id`；`text` 是有界可读投影，`data` 保留翻译结果，`final: true` 表示本地观察结束。派发后失去结果时 `phase=outcome_unknown`，不能解释为操作未执行或已停止。`cancel_import` 输入仅 `item_id`，校验原调用服务身份；返回 `status=observation_cancelled/unknown` 和 `remote_outcome=unknown`，只取消本地等待。失败数据可带 `execution_outcome=not_submitted/unknown`，不新增帧字段或全局调度状态。

异步调用方在派发前登记待回执，补报必须以来源服务、trace、item_id 共同关联（补报直报账本时改由账本按 `call_id` / `report_id` 去重，见 §6）。早到缓冲有界，确定终态仅交付一次。MCP 对外的 `sump://jobs/{job_id}` 观察资源归 HTTP 认证主体所有，不依赖传输会话；它是模块自己的临时记录，不是原生任务表或 MCP Tasks。

文档链字段的取值约定（`files` 的 `outline` / `read_range` / `find` / `patch` / `verify`）：`node` 是结构树上的节点地址（如 `body/p12`、`body/tbl1/r2/c1/p1`），`run` 是命中起点所在的 run 地址；`start` / `end` 都是 rune 偏移、左闭右开；`digest` 是整篇可见文本的规范化指纹（折叠空白），可当乐观锁用——`patch` 的 `anchor` 与 `verify` 的 `digest` 都拿它比对，对不上就拒绝而不是猜；`exact_digest` / `exact_anchor` 是不折叠空白的原始文本指纹，带 `range` 的编辑用它，空白一变（旧 rune 坐标可能已失效）就拒绝；`next` 非 0 表示还有下一块，续读时原样当 `offset` 传回（整数地址，服务端不存游标）；`doc_kind` 是文档类型（当前只有 `docx`，其余格式明确报错而不是猜）。动作语义与限制见 [files/README.md](../../src/files/README.md)。

## 10. 鉴权：连接身份与能力令牌

> 现行口径（2026-12-13）。Go 骨架（`src/service`）、`src/spv2` 的 hello 钩子、设置中心、Node 门户与 Python embedding 实现的是同一套；各模块测试与根端到端在严格模式下跑。第一手依据是执行记录 `s4-identity.md` 的 A1–E1 各节，本节只登记已实现且有测试的行为。

### 10.1 连接认证（默认 strict）

每个服务自持一把 Ed25519 签名密钥：

- 文件：`-key <文件>`；留空 = `data/keys/<服务名>.key`（相对进程工作目录）；`-` = 只放内存（重启换身份，仅供本地调试）。内容是 **32 字节种子的无填充 base64url**；不存在则生成，存在则读取；内容非法 / 长度不对 → **启动失败**，绝不静默重新生成（换钥匙 = 悄悄换身份，名册里的公钥就对不上）。
- 目录 0700、文件 0600。Windows 上 `os.Chmod` 只能设置只读位、设置不了 ACL：只打一行提示，不做有风险的权限改动——数据目录的可读范围靠部署环境保证。
- 公钥经注册载荷 `pubkey`（32 字节、无填充 base64url）上报，写进名册卡片 `ServiceCard.pubkey`；卡片**绝不带**注册令牌。

**每条出站连接的 hello 都带签名**（`src/spv2/hello_auth.go`；`hello` 是 body，不是帧头）：

```text
hello.auth = { name, ts, nonce, sig }        // 未设置时线上不出现 auth 键
签名对象   = utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)   // HelloSignBytes 是唯一来源
ts         = Unix 秒的十进制 ASCII
nonce      = 16 字节随机数的无填充 base64url
sig / 公钥 = 无填充 base64url
```

签名不重序列化：签发与验签都从 `HelloSignBytes` 取字节，跨语言按同一份字节算。签名器出错或返回空 → **握手失败**（错误码 `internal`），绝不退化成「不带认证的 hello」。

**入站校验（strict）**：

1. spv2 做与名册无关的检查：`auth` 四个字段完整、`ts` 与本地时间相差 ≤ 300 秒、`nonce` 在 10 分钟内没出现过（**先占位再验签**，有界 4096 条、满了丢最旧）。任一条失败 → `permission_denied`，先回执再关连接。
2. 骨架用名册里 `auth.name` 的公钥验签，并要求 `auth.name` 等于这条连接在 `hello.actor.id` 里声明的名字；名册里没有该名字 / 没有公钥 / 签名不符 → 拒绝（fail closed，不猜）。
3. 通过后**连接身份 = `auth.name`**，该连接上的每个 `Call` 都能读到它（`Call.Peer()`；骨架对外只经 `service.Caller(call)` 给出 `Caller{ID, Authenticated, Token, Claims}`）。
4. 帧的 `from.id` **必须等于连接身份**：`call` 回 `permission_denied` 且处理器一次都不执行，`event` 丢弃并记日志。授权看连接身份与账本事实，帧里自带的 `authority` 不被采信；`off` 下没有连接身份，`Caller.ID` 退回帧里自称的 `from.id` 且 `Authenticated=false`。

**设置中心的一次性绑定**：中心没有持久名册，名册外的名字在 `hello` 时只得到「待验证」的连接身份；它在 `register` 时用**注册载荷里的 `pubkey`** 验这一次连接的 `hello.auth` 签名，且 `call.Peer()`、帧 `from.id`、注册名三者必须相等。缺 `pubkey` / 签名不符 / 身份不符 → `permission_denied`，所有检查都发生在名册与设置声明的任何改动之前。

`off` 只能显式指定，仅供本地调试：入站不验签、`from` 是发送方自称，启动日志打警告，**不可对外暴露**。它只关掉「连接身份」这一层——帧带能力令牌时仍然必须验得过（见 §10.3）。

### 10.2 引导材料与名字所有权

首次部署（或补登记新服务）先跑设置中心的引导模式，它**只生成材料、不启动服务**、幂等：

```powershell
src\settings-center\settings-center.exe -bootstrap -data data -services "session,experience,frontend,qq,embedding" -portal "frontend,qq"
```

材料全部在 `<data>/bootstrap/`（目录 0700、文件 0600；Windows 只有只读位，见 §10.1）：

| 文件 | 内容 | 谁用 |
| --- | --- | --- |
| `enrollment.json` | 服务名 → `{hash, portal}`：注册令牌的 **SHA-256（十六进制）** 与是否门户。**不存明文** | 设置中心在 strict 模式校验注册、校验门户标签准入 |
| `<服务名>.token` | 该服务注册令牌明文（32 字节随机数的无填充 base64url） | 服务启动参数 `-enroll <文件>` |
| `owner.token` | 主人令牌明文（同格式、独立随机值） | 门户登录（见 [quickstart.md](../quickstart.md)） |

- `-services` 逗号分隔、去空白、去重；**已登记的名字保留**，新名字追加。幂等口径：清单与令牌都在且一致 → 复用（逐字节不变）；只有令牌 → 按文件补登哈希；只有哈希 → 重发令牌并更新（控制台记 `Regenerated`）；两边不符 → **直接报错**，不猜哪边算数。
- `-portal` 是**门户标签的准入清单**：显式传入以它为准（未列出的名字标为非门户，重复执行以最新一次为准），不传则沿用清单里已有的标记。旧格式（裸哈希字符串）按「有哈希、非门户」读入，下次保存迁成新形状。

**strict 注册的关卡**（顺序即拒绝顺序，任何拒绝都发生在名册 / 设置声明改动之前）：名字与地址必填、methods 体积上限 → `pubkey` 格式（无填充 base64url、32 字节；strict 下必填）→ 本次连接的 hello 与 `pubkey` 绑定（设置中心）→ 注册令牌：对明文做 SHA-256 后与清单值**常量时间比较**；名字未登记与令牌错误都回 `permission_denied`，错误信息不区分两者。

> 「注册名字所有权」的边界：`enrollment.json` 只存哈希、明文只在各自 `.token` 文件里，所以拿到某服务令牌文件的进程就等于能注册那个名字。这份文件属于本机部署前提（见 §10.4），不是额外的在线鉴权。

### 10.3 能力令牌（帧头 `cap`）

线格式（`src/protocol/capability.go`）：

```text
cap = base64url(payload) + "." + base64url(sig)      // 两侧无填充；签名对象 = payload 的原始字节
payload = {"v":1,"iss":"<签发者服务名>","sub":"<主体>","role":"owner"|"guest",
           "caps":["shell", …],"exp":<Unix 秒>,"jti":"<随机标识>"}
```

- 验签只看字节：签发方 JSON 编码一次，验签方「切分 → 解码 → 验签 → 解析」，**不得**重新序列化后再验。
- `exp`：`now >= exp` 即过期（`exp` 是过期时刻，不是最后一个可用秒）；时钟由服务注入，测试不必等时间。
- `role`：`owner` 合法；`guest` 不得包含六项高危能力（`shell` / `files.write` / `admin` / `approve` / `session.read` / `session.write`），含任一项整条令牌判非法（不是「忽略该项」）；未知 role 一律拒。
- 能力名（只增不改）：`shell` / `files.write` / `admin` / `approve` / `session.read` / `session.write`。名册卡片上的能力标签是另一套名字（`capabilities`，现有取值 `portal`，见 §9）。

**谁签**：

| 签发者 | 签给谁 | 口径 |
| --- | --- | --- |
| 门户（`frontend`） | 本机主人 | 登录后签 `owner` 令牌（六项能力、12 小时），同一会话复用同一枚；浏览器拿不到令牌本身 |
| qq | 主人（私聊；群里等于 `owner` 设置的 QQ 号） | `owner`、六项能力、12 小时 |
| qq | 群友（非主人） | `guest`、`caps` 为空、1 小时 |
| 设置中心 | 自己下发 / 管理 | `admin` 管理凭据；它是部署凭据，可以用于任意调用 |
| 任意已登记服务 | 自己的主体 | 只在「不带 work 的直调」上有效，且**调用方名片必须声明 `capabilities: ["portal"]`** |

**入口怎么判**（骨架 `RequireCap` 与各服务自己的闸门）：

- **带 `work` + `report_to` 的调用**（reasoner 派发的工具调用）：执行类服务没有会话账本，不自己猜签发者，把这一帧的 `work` 与 `cap` 原样交回 `report_to` 指向的服务调 `cap_verify`，由账本回答 `{ok, caps}`；`ok=false` / 账本不可达 / 鉴权失败一律拒绝（fail closed）。工具拿到 `caps` 后再核对「我需要的那项在不在」。
- **不带 `work` 的直调**（例如网页终端直调 shell）：骨架已验签，再要求签发者等于调用方自己的连接身份，且该名字的名片声明了 `portal` 标签——普通服务自签的令牌不构成能力。
- 帧带 `cap` 就必须验得过（strict 与 off 一致）：坏令牌是攻击，不是「没带令牌」，一律 `permission_denied`，处理器一次都不执行。不带 `cap` 时行为与接入令牌之前一致。

**各服务的协议入口要求**：

| 服务 / 入口 | 方法 | 能力 |
| --- | --- | --- |
| shell | `run` | `shell` |
| batch | `run` | `shell` |
| mcp | 每个导入方法 | `shell` |
| files | `save` / `write` / `edit_word` / `edit_ppt` / `edit_pdf` / `patch` | `files.write`（`fetch` / `read` / `outline` / `read_range` / `find` / `verify` 不要求） |
| settings-center | `set_setting` / `reset_setting` | `admin` |
| 各服务的骨架 | `configure` | `admin`，或连接身份就是设置中心本身 |
| approval | `approval_decide` | `approve`（「只有门户能裁决」的入口名核对不变，能力是追加闸门） |
| session | 跨会话读：`history` / `task_current` / `task_list` / `work_latest` / `context` / `transcript` / `call_status` | `session.read`，且签发者必须是名册里声明了 `portal` 的服务 |
| session | 跨会话写 / 管理：`store` / `conversation_*` / `task_*` / `work_open` / `step_*` / `wake` / `trigger_complete` / `call_open` / `call_control` | `session.write`，签发者同样必须是门户 |

归属事实优先：调用方本来就是该会话的入口、或该 work 的 `agent` / `owner` / `entry` 时，照旧按身份与账本事实放行，不必带令牌；只有两者都不成立才落到能力路径。`conversation_list` 是特例：没有 `session.read` 时只列自己作为入口或参与方的会话，有 `session.read` 才列全部。

**随 work 落账与逐跳转发**：令牌是凭据原文，随入口那条消息落进 `works.cap_token`（`work_open` 与「新用户消息」刷新；空令牌不覆盖，`assistant` / `reasoning` / `tool_result` 与幂等重放不刷新）；`step_open` 回执把它原样带回（`cap` 字段，`claimed=true` 才带），reasoner 在本步把它原样写进派发给工具的帧头。中间服务**不改写、不增权**；交付 `deliver`、账本类调用、唤醒 `resume`、实况 `progress` 都不转发令牌（它们按身份授权）。令牌不进日志、不进错误信息。

**过期与失效**：过期令牌在任何入口都判 `permission_denied`（错误点名缺少的能力与是哪一步拒绝，不回显令牌）；入口重新登录会签新令牌，下一次真实用户消息刷新账本，之后的新步骤才用得上。

### 10.4 威胁模型

**防得住**（均有测试钉住）：

- 未登记的本机进程冒充某个服务：`hello.auth` 要用名册里该名字的公钥才验得过（`src/service/tests/auth_test.go` 的 `TestStrictRejectsUntrustedConnections`、`src/settings-center/tests/hello_auth_test.go` 的 `TestStrictRegisterBindsHelloAuthToPubkey`）。
- 用不带令牌的注册抢名字：strict 注册必须提交登记过的注册令牌（`src/settings-center/tests/enroll_test.go` 的 `TestStrictRegisterEnrollToken`）。
- 伪造 `from` / 自称 `authority`：strict 下 `from.id` 必须等于连接身份；授权只看连接身份与账本事实（`src/session/authorize_redteam_test.go` 的 `TestRedTeamSelfClaimedAuthorityDenied`）。
- 重放 `hello`：`ts` ±300 秒窗口 + `nonce` 10 分钟去重（`src/spv2/hello_auth_test.go` 的 `TestServerHelloAuthTSWindow` / `TestServerHelloAuthNonceReplay`）。
- 非门户服务自签令牌冒充入口：直调口径要求名片声明 `portal`，而标签只能由引导清单授予（`src/service/capability_test.go` 的 `TestRequireCap`、`src/settings-center/tests/portal_admission_test.go` 的 `TestPortalTagRequiresBootstrapPortal`）。
- 群友诱导模型调用高危能力：guest 令牌 `caps` 为空、`GuestLegal` 拒绝高危能力；端到端用例 `TestGuestTokenDeniedAtCapabilityEntries` 验「命令没执行、文件没落盘、设置没改、没有待审项」。
- 中间服务替别人增权：令牌原样透传，账本按「与 `works.cap_token` 逐字节相同 + `iss` = 该 work 的入口」裁定（`src/session/tests/cap_verify_test.go` 的 `TestCapVerifyDecidesByLedger` / `TestCapVerifyRequiresIssuerIsEntry`）。

**防不住**（如实登记）：

- **同机管理员**：能读 `data/keys/*.key`、`data/bootstrap/*.token` 与进程内存的人就是那些身份——包括主人令牌。认证与令牌防的是「本机其它进程冒充服务」，不是本机管理员。
- **内核 / 虚拟化层**：不在协议边界内。
- **拒绝服务**：没有限流与抗压保证；连接、帧与队列只有各自的体积 / 数量上限。
- **持有合法主人令牌的提示词注入**：模型被诱导发出的高危调用带的是主人的合法能力，协议侧不会拒——兜底是审批的人工裁决（`approval`），不是令牌。
- **令牌在有效期内被经手的已登记服务重放**：逐跳转发意味着拿到令牌的中间服务可以在有效期内重放它；协议没有吊销清单与主体绑定。设短有效期（qq 群友 1 小时）是唯一的缓解手段。
- **名册广播窗口**：刚注册的服务在广播到达对端前调用对端会被拒（fail closed），属时序而不是漏洞（见 [TODO.md](../../TODO.md)「名册最终一致的调用窗口」）。
- **拒绝理由会透露「这个名字是否已登记公钥」**。名册中缺少对端公钥时，Go 服务在 `permission_denied` 回执中给出 `details.reason = "peer_key_not_in_roster"`，随后关闭连接。这会让本机进程获知接收端当前是否收录了该公钥。接收端不等待名册，也不保留未认证连接。缺少签名、身份不符、公钥格式错误或验签失败统一返回「hello.auth 验签失败」。见 `src/spv2/hello_auth_test.go` 中的 `TestServerHelloAuthReasonCarriedToClient`。

### 10.5 接法与测试

- 启动参数：`-key <签名密钥文件>`、`-enroll <注册令牌文件>`、`-auth-mode strict|off`（留空 = 骨架默认 strict）。`off` 仅供本地调试。
- 门户类服务（能替主体签令牌）要在引导时登记为门户：`-bootstrap -portal`；注册名片声明 `capabilities: ["portal"]`。缺这一步的注册会被拒（`permission_denied`，错误点名「该名字未被登记为门户」）。
- 需要能力的新方法：在处理器入口调 `service.RequireCap(call, "<能力名>")`（Go 骨架），拒绝方式是把返回的 `*spv2.Error` 原样 `return`，由 spv2 走既有的错误回执路径；**不要**自己 `ReplyError`——它在回执已成功发出时返回 nil，会把「已拒绝」和「继续执行」混成同一件事。写法与注意点见 [../guides/add-a-service.md](../guides/add-a-service.md)「让服务接入身份与能力」。
- 测试：模块内用各自的身份助手起严格模式服务（Go 可用 `src/service/authtest`，根端到端用 `testing/tests/auth_harness_test.go`），断言必须覆盖拒绝路径与零副作用。
