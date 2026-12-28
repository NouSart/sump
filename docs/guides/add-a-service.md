# 写一个服务

> **读者**：要给 SUMP 加一个新能力（= 一个新服务）的人，不限语言 ｜ **读完能做**：写出一个能被中心发现、被模型调用、被测试覆盖的服务 ｜ **最后校验**：2026-12-12

协议契约（SPv2.1 帧、method 词汇、链机制）见 [../concepts/protocol.md](../concepts/protocol.md)。

## 1. 最短路径

1. 在 `src/` 下建目录 `<服务名>/`，`main.go`（或任意语言入口）+ `tests/`
2. 从启动参数拿三要素：`-name` / `-addr` / `-center`（中心地址带 `/spv2`）
3. 监听 `/spv2`，向中心发 `register` **call**，名片里只写 `methods`（每个 method 的完整声明）与 `settings`
4. 收 `call` → 按 `method` 分派 → 回 `reply`（成功 `status=ok`）；收 `event` 只处理不回复
5. 每 15s 发一条 `heartbeat` **event**；退出前发 `status="bye"`
6. 断线指数退避重连 + 重新注册
7. 给每个 method 写测试（含错误路径）
8. 在 `go.work`（Go）或启动脚本里登记
9. 只暴露能力类 method（`tool: true`），管理 / 调试 method 不要暴露
10. 需要长耗时 → 用 method 上的 `long_running: true` + 受理回执 + `report_result` 补报（并在名片上声明 `idempotent: true` 与保留时长），不要让调用方等

Go 服务直接用 `src/service/` 骨架（注册 / 心跳 / 名册 / 重连 / 告别 / 设置接收 / 原生 method 注册都现成），只写业务 method。**其他语言照此实现即可**：`src/spv2/`、`src/protocol/` 与 `src/service/` 是 Go 侧的便利库，不是准入条件。

## 2. 名片：`methods` 与 `settings`

**一个事实只有一个家**：每个动作只在 `spv2.Method` 里声明一次。Go 服务用 `s.HandleNative(spv2.Method{…}, handler)` 注册，骨架据此生成名片（`register` 的 `methods[]`）与服务卡 `hello`；没有第二份能力清单需要手写。

```go
s.HandleNative(spv2.Method{
	Name:        "save",                                 // 方法名（调用方按它分发；工具名 = images__save）
	Shape:       spv2.ShapeCall,
	Version:     1,
	Tool:        true,                                   // 显式声明才作为 LLM 工具暴露
	Description: "保存一张图片（URL 或 base64），返回 id",  // 给人看的一句话
	Input: map[string]any{                               // 真实 JSON Schema，不是散文
		"type":        "object",
		"description": "{url} 或 {data(base64), mime}",
		"properties": map[string]any{
			"url":  map[string]any{"type": "string"},
			"data": map[string]any{"type": "string", "description": "base64"},
			"mime": map[string]any{"type": "string"},
		},
	},
	Output: map[string]any{
		"type":        "object",
		"description": "{id, mime, size}",
		"properties": map[string]any{
			"id":   map[string]any{"type": "string"},
			"mime": map[string]any{"type": "string"},
			"size": map[string]any{"type": "integer"},
		},
		"required": []any{"id"},
	},
}, s.nativeSave)
```

其他语言照同一个形状手写 `register` 载荷，`methods` 元素就是上面这份 `spv2.Method`：

```jsonc
{
  "name": "images",
  "addr": "ws://127.0.0.1:9401/spv2",
  "description": "图片服务：保存图片（URL/base64），按需转 base64 发回调用方",
  "methods": [                                   // 名册里唯一的能力清单：每个 method 一条完整声明
    { "name": "save", "shape": "call", "version": 1, "tool": true,
      "description": "保存一张图片（URL 或 base64），返回 id",
      "input":  { "type": "object", "description": "{url} 或 {data(base64), mime}", "properties": { /* … */ } },
      "output": { "type": "object", "description": "{id, mime, size}", "properties": { /* … */ } } }
  ],
  "settings": [                                  // 我可被设置哪些项（预设值 = 本服务启动引导值；只声明真正消费的项）
    { "key": "max_mb", "default": "32",                                      // 普通项：值由中心保管
      "label": "单张图片大小上限", "kind": "number", "unit": "MB" },          // 人话元数据（可选）
    { "key": "llm.key", "secret": true, "set": false },                      // 秘密项：值由服务自己持有
    { "key": "addr", "default": "127.0.0.1:9101", "readonly": true }         // 只读项：启动参数带起来的
  ]
}
```

- `input` / `output` 是**真实的 JSON Schema**（reasoner 直接拿 `input` 当 LLM 工具参数，调用方也按它解码），**不是**给人看的宽松描述；人话写在这份 Schema 顶层的 `description` 里。
- 标志位一律显式：`tool: true` 才给模型看；`long_running: true` = 受理即回执（回执只表示已受理，后续用 `report_result` 补报）；`batchable: true` = 可被 batch 批量调用；`idempotent: true` + `idempotency_ttl_ms` = 同一 `idempotency_key` 的重复派发只执行一次、回原回执（受理类 method 应当声明，见 §2.2）。都不写 = 全 false。
- 每个 method 的 `input` 必须非空：`testing/tests/methods_gate_test.go` 静态核对每个 `Handle` / `HandleNative` 注册点，缺 Schema 直接判红（源码里拿不到静态声明的动态注册必须在它的豁免表里写明理由，且豁免条目过期也会报错）。
- 名片字段名（`name` / `shape` / `version` / `tool` / `idempotent` / `idempotency_ttl_ms` / `streaming` / `long_running` / `batchable` / `timeout_ms` / `description` / `input` / `output`）跨语言一致，见 [命名基线](../concepts/protocol.md)。

### 2.1 设置项的人话元数据（全部可选）

服务不给，面板就退回「键名 + 文本框」：

| 字段 | 用途 |
| --- | --- |
| `label` | 中文名。面板优先取语言包 `setting.<service>.<key>.label`，再回落这里 |
| `hint` | 一句话说明：改它会发生什么、留空意味着什么 |
| `kind` | 控件类型：`bool` / `enum` / `number` / `text` / `textarea` / `service` / `optional-service`（缺省 `text`） |
| `options` | `enum` 的候选**原值**；标签走语言包 `setting.<service>.<key>.opt.<value>`，缺了就显示原值 |
| `unit` | `number` 的单位**符号**：`ms` / `MB` / `KB` / `chars` / `count`。面板翻成人话（`300000 ms → ≈ 5 分钟`）；服务收到的仍是原始数值 |

`service` 表示值是一个服务名：面板从名册里列候选，但**名册只是候选，校验权仍在服务**（名册里没有的名字照样提交，服务自己拒）。`optional-service` 表示该项可以「没有」（清空 = 关闭这项能力），面板画成「开关 + 选择」。

### 2.2 会补报的异步方法（受理即回执）

`long_running: true` 的动作受理后要把进展与终态补报出去。**补报目标、调用标识、载荷字段全部由帧头决定，服务里不出现任何账本服务的名字**（写死名字就等于让别人的改名打断你）。协议语义见 [protocol.md §6](../concepts/protocol.md)。

下面两段是骨架示意：`service.ReportTarget` / `service.CallHeader` / `CallWithHeader` 是骨架现成的 API，`s.work` / `job` 换成你自己的业务类型。

```go
// 受理：reply 只表示「已受理」；补报要用的东西全部取自帧头
target := service.ReportTarget(call)   // 帧头 report_to 优先；为空 = 原调用方 from
callID := call.Frame.CallID            // 补报帧头原样回传（为空 = 旧调用方，账本里没有这次调用）
ledger := call.Frame.ReportTo != nil   // 只有走账本的调用才补 accepted

// 受理后立刻补一条 accepted，再把进展 / 终态交给后台任务
go s.work(job{reportTo: target, callID: callID, ledger: ledger, trace: call.Frame.Work})
```

```go
// 补报：每次只发一个目标；帧头带 call_id（旧调用方为空，不上线）
p := protocol.AsyncResultPayload{
	ItemID:    j.item,
	Phase:     "accepted", // 受理后第一条，final=false
	ReportID:  j.reportID, // 只生成一次，重试复用
	ReportSeq: 1,          // 同一 call_id 内从 1 单调递增
}
_, err := s.CallWithHeader(ctx, j.reportTo.ID, "report_result", p, j.trace,
	service.CallHeader{CallID: j.callID})
```

- **受理后先补 `accepted`**（`report_seq = 1`）：它让账本把这次调用推进为「已受理」并回填受理句柄（`calls.remote_item_id`），owner 控制面与对账才有对象可问。没有 `report_to` 的旧调用方不期望这条，别补。
- **`report_id` 稳定、`report_seq` 单调**：同一份补报只生成一次 `report_id`、重试复用；`report_seq` 在同一 `call_id` 内从 1 递增。账本按这对值去重——重发同一条补报只会拿到 `duplicate`，不会重复入账、也不再唤醒。
- **名片上声明 `Idempotent`**：`Idempotent: true` 与 `IdempotencyTTLMS`（同时把同样的时长交给 `service.Config.IdempotencyTTL`）。重放由骨架统一做：同一调用方用同一 `idempotency_key` 重复派发只执行一次、拿回原回执，**不要**自己再维护一份缓存。
- **补报只发一个目标**：带 `report_to` 的调用发给它，没有才回原调用方 `from`。不双发、不按服务名猜。
- **区分观察结束与执行完成**。一次性异步调用发出后，如果无法确认执行结果且工具已不再等待，可由原受理服务补报 `phase=outcome_unknown, final=true`。会话关联这条消息并结束本地等待，保留 `exec=unknown` 和 `remote_may_continue=true`。不要据此自动重发工具请求。仅查询到 `unknown` 不会解除等待。
- **只补报自己的调用**：账本服务（session）按 `calls.service` 与帧头 `from` 比对，替别人补报会被拒绝（例外：`sync=true` 的同步调用可由该 work 的 agent 补报，见 [protocol.md §6](../concepts/protocol.md)）；补报的帧头 `work` 必须与 `call_id` 所属 work 一致。
- 现成实现可照着抄：`src/shell/server/server.go`（`run`）、`src/timer/server/server.go`（`sleep`）、`src/batch/server/native.go`（`run`）、`src/mcp/server/async_imports.go`；跨服务契约见 `testing/tests/tool_direct_report_contract_test.go`。

**核对并行调用**　在仓库根目录运行以下用例。使用本机服务和固定模型回复，输出中的 `TRACE` 只包含测试生成的标识、状态和计数。按 `work` 查找同一工作，再按 `call_id` 分组。

```sh
go test ./testing/tests/... -run '^(TestParallelTimerTrace|TestControlledCallTrace)$' -count=1 -v
```

真实计时器用例用在途快照核实短计时先完成。受控用例分别重发完成补报、保留一条未完成调用、在取消工作后补报。`remote_item_id` 标识工具受理的任务，`message_id` 指向会话保存的消息。多次读取快照时，同一条 `report_id` 应始终指向同一个 `message_id`。最后用 `deliver_id` 与入口收到的幂等键核对交付。以上检查只读取测试进程创建的临时账本。

**只读查看一项工作的账本**　在会话所在的机器上用同版本的 session 执行下列命令。将两个占位符换成本机路径和已有的工作编号。命令读取指定工作的单次快照，不启动监听、不迁移库。找不到工作、结构不符或五类明细合计超过 10,000 行时返回错误，勿使用失败命令的输出。

```sh
session trace -db "<会话库文件>" -work "<工作编号>"
```

1. 按 `calls[].id` 和 `reports[].call` 配对。`call_index` 是同一触发下从 0 开始的调用顺序，缺少步骤记录时省略。异步补报的 `remote` 是报告携带的受理句柄，按来源服务分配别名。可与调用记录中的 `remote` 交叉核对。`sync=true` 时工作所属 agent 也可以补报。
2. 沿 `calls[].result` 找到 `reports[].message`。`exec=done` 只说明执行状态。`awaiting=pending` 表示仍在等待结果内容，是否曾等到超时需查 `judgments`。若 `remote_may_continue=true`，不能据本地结束推断远端已停止。
3. 对由补报唤醒的答复，用 `triggers[].item` 找到对应消息，用 `deliveries[].trigger` 找到触发。`pending` 仅为交付意图，`sent` 表示账本已确认交付。工作取消后，晚到的结果可以入账而没有交付。
4. `reports[].provenance` 是入账时记录的来源等级。`signed_verified` 表示当时已验签，追踪命令不会重新验签。`judgments` 单列会话的本地判断。`judgment` 触发指向 `J` 编号，工具结果消息使用 `M` 编号。若看到 `J2.revises = J1`，表示原判断已有后续修订。等待超时本身不能证明远端执行失败。

编号为这份快照内的别名，不能跨文件合并。时间相对工作创建记录，单位毫秒，受原时间戳精度影响。回执表保留去重后的记录，无法由此反推网络重发次数或往返耗时。导出省略正文、参数、原始标识和令牌，分享前仍应检查调用关系和时间是否适合公开。

**核对模型收到的输入**　工作已交付时，仍应核对下一次模型请求里的工具调用和结果。将 `context.history_limit` 设为 0 可关闭普通历史。当前问题、本步关联的工具配对和本次领取的同伴消息会保留。连续调用工具时，按该工作内的触发关系找回原始问题，只额外补齐最后一批调用。模型看到的内容仍受工具输出预算约束。

```sh
go test ./testing/tests/... -run '^TestParallelModelInput(WithoutHistory)?$' -count=1
```

### 2.3 无状态地参与循环（agent 角色）

如果你写的是**智能体**（替某个 work 推理的服务），不要自建常驻循环或进程内任务表——循环由会话服务（账本）的唤醒驱动，你只响应唤醒、一次推进一个步骤。参考实现是 `src/reasoner/server/step_run.go`（测试：同包 `step_run_test.go` / `step_resume_test.go` / `step_finish_test.go`，端到端 `testing/tests/stateless_loop_acceptance_test.go` 五条验收）。

1. **响应 `resume`**：注册 `tool:false` 的 `resume` method，只认会话服务来源（帧头 `from` 与配置的会话服务名比对；帧头 `work` 必须与载荷一致）。载荷 `{work, trigger:{kind,item}}`；`report` / `phase` 只是提示，不要当第二份真相消费——权威上下文与阶段由 `step_open` 回执给出。校验通过即回受理回执（如 `{status:"accepted"}`），完整一步放后台用服务生命周期 ctx 执行，不让调用方等你调完模型；后台要有 panic 隔离、有界并发（饱和不新起、触发留在账本由对账重派）与取自 `step_open` 租约余量的尝试预算；结局只以账本（`step_commit` 等）为准。
2. **用 `step_open` 认领**：向 session 调 `step_open {work, trigger}`（调用方必须是该 work 的 agent，或 owner / runtime；入口服务不算——单步推理是 agent 的职责）。回执给 `claim_id`（围栏）、租约、组装好的 `context` 与 `phase`：
   - `claimed=false`（触发已完成，只补 ACK）→ 无任何动作；`conflict`（work 级互斥：同 work 其他触发持有未过期租约 / 有待确认交付 / work 已终态，或本触发已被认领）→ 静默让位，零副作用（排队中的 pending 触发留在账本，由 session 在持有者提交 `calls`/`parked`/`failed` 清租约后交接唤醒或对账重派；自己的 completing 触发重发交付可重认领）；
   - `phase=reason` → 以回执上下文为基座（长期记忆等软依赖缺席只降级标注），调**一次**模型；
   - `phase=redispatch` → 对回执里的未受理调用按原幂等键补派发（异步）或本步执行并补报（同步），不调模型；
   - `phase=deliver` → 重发同一 `deliver_id` 的交付并收口，不调模型。
3. **用 `step_commit` 提交**：`claim_id` 原样带回，outcome 四选一——`calls`（工具调用列表，每项可带 `wake` / `sync` / `input`）/ `final`（最终答复 + 判定）/ `parked`（停车）/ `failed`（模型失败：`{text}` 失败原文由 session 在同一事务里落 reasoning（`meta.step_failed:true`）、收口触发并把 work 置 `stalled`；成功收口后你才向入口发失败说明，迟到 / 失租约的失败会被围栏拒绝回 `conflict` 且零副作用）。围栏不匹配回 `conflict` 且零副作用；同一 work 已有待确认交付（`deliveries.state=pending`）时，非静默 `final` 也回 `conflict` 且零副作用——一个 work 同时至多一份未确认交付，前一份交付收口后下一份 `final` 才可落账；同 claim_id 重放返回 `exists` / 原 `deliver_id`——**不重复派发、不重复落账**。
4. **推进与收口**：只推进提交回执里 `state=new` 的调用（派发帧头带 `call_id` / `report_to` / `idempotency_key = call_id`）；同步工具本步内执行后用 `report_result` 补报（出错也补报 failed，不让调用悬挂）。final 向该 work 的入口发 `deliver`（帧头 `idempotency_key = deliver_id`），成功后 `trigger_complete` 收口。
5. **一步一释放**：不保留任何按会话索引的跨请求状态——工具结果在后续步骤经账本唤醒送达；崩溃 / 重启后由 session 对账唤醒续跑。不轮询、不自递归、不在进程内等结果。

会话服务只做账本状态机与事件唤醒，不介入你的提示词、工具列表与模型推理。完整运行时语义（触发与唤醒词汇、对账兜底、超时收口、交付精确一次）见 [agent-loop.md §1](../concepts/agent-loop.md)。

## 3. 让服务接入身份与能力

服务间连接认证默认 **strict**（协议口径见 [protocol.md §10](../concepts/protocol.md#10-鉴权连接身份与能力令牌)）。Go 骨架已经做完了三件事：加载签名密钥、给出站 hello 签名、入站验签并接管「帧的 `from.id` 必须等于连接身份」。新服务要补的只有启动参数、注册令牌，以及需要时的一道能力闸门。

### 3.1 三个启动参数

| 参数 | 语义 | 缺省 |
| --- | --- | --- |
| `-key <文件>` | Ed25519 私钥种子文件（32 字节、无填充 base64url）。不存在则生成、存在则读取；内容坏了 → 启动失败，不静默重建（换钥匙 = 悄悄换身份，名册里的公钥就对不上） | `data/keys/<服务名>.key`；`-` = 只放内存（仅本地调试） |
| `-enroll <文件>` | 注册令牌文件（`data/bootstrap/<服务名>.token`，由 `settings-center -bootstrap` 生成）。配了却读不到 / 为空 → 启动失败，不静默降级成无令牌注册 | 空 = 不带令牌（strict 中心会拒） |
| `-auth-mode strict\|off` | 入站验签口径。`strict` 要求 `hello.auth` 可验签、且 `from.id` 等于连接身份；`off` 只关掉「连接身份」这一层 | 空 = 骨架默认 strict；`off` 仅供本地调试，启动日志会打警告 |

名字必须先在引导清单里登记（`settings-center -bootstrap -services …,<服务名>`），否则 strict 中心按「名字未登记 / 令牌不符」回 `permission_denied`。注册载荷里的 `pubkey` 由骨架自动带上（`PublicKey()`），未设置时线上不出现该键。

### 3.2 需要能力时

高危动作（执行命令、写文件、改设置、裁决审批、跨会话读写）要在**处理器第一行**收口——拒绝发生在解析载荷与任何副作用之前：

```go
func (s *Server) nativeRun(_ context.Context, call *spv2.Call) error {
	if err := s.RequireCap(call, protocol.CapShell); err != nil {
		return err // 原样 return：spv2 走既有错误回执路径回 permission_denied
	}
	// …真正执行
}
```

- 能力名只从 `protocol` 包的常量取（`CapShell` / `CapFilesWrite` / `CapAdmin` / `CapApprove` / `CapSessionRead` / `CapSessionWrite`），别自己拼字符串。
- **不要**用 `call.ReplyError(...)` 表示拒绝：它在「回执已成功发出」时返回 `nil`，会把「已拒绝」和「继续执行」混成同一件事（设置中心踩过一次）。
- 判定有两条路，骨架已封装：带 `work` + `report_to` 的调用交回账本 `cap_verify` 裁定（工具不猜签发者）；不带 `work` 的直调要求签发者 = 调用方自己的连接身份，且该名字的名片声明了 `portal` 标签。实现在 `src/service/capability.go`，用例 `src/service/capability_test.go` 的 `TestRequireCap` / `TestRequireCapViaLedger`。
- 中间服务替调用方转发时，从 `service.Caller(call).Token` 取令牌原文填进 `service.CallHeader{Cap: …}`：**不改写、不增权**，没有令牌就不带（线上与接入令牌之前一致）。
- 令牌不进日志、不进错误信息；错误只说「缺哪项能力、是哪一步拒绝的」。

### 3.3 门户怎么被登记为 `portal`

「可以替自己的主体签发能力令牌」不是自称，是**准入**：只有引导清单里标了门户的名字，才能在注册名片的 `capabilities` 里声明 `portal`。

1. 引导时用 `-portal` 登记：`settings-center -bootstrap -data data -services "…,frontend" -portal "frontend,qq"`（显式传入以它为准，未列出的名字标为非门户，所以原有门户名要一起写）。
2. 注册载荷带 `capabilities: ["portal"]`。非门户声明标签 → `permission_denied`，名册与 revision 不变；清单里是门户但名片不声明标签是允许的（门户可以以后放弃标签）。
3. 反向也不放宽：声明了标签仍要有能签 hello 的密钥与匹配的注册令牌，否则注册照样失败。

用例：`src/settings-center/tests/portal_admission_test.go` 的 `TestPortalTagRequiresBootstrapPortal`。

## 4. 设置中心提供的 method

| method（call 到 `settings-center`） | body | reply body |
| --- | --- | --- |
| `list_settings` | `{service?}`（可选过滤） | `{services:[{service, settings:[{key,value,default,overridden,secret?,readonly?,set?,registration?,revision?,state?,reported?,actual}]}]}` |
| `set_setting` | `{service, key, value}` | 被改动服务的设置（同上结构） |
| `reset_setting` | `{service, key}` | 同上（回落预设值；秘密项 = 让服务清空） |
| `report` | `{kind?, message}` | `{status:"ok"}`（中心记日志并交给消费挂点） |

### 受理、执行与实际值

`set_setting` 和 `reset_setting` 成功表示中心已受理。普通项的目标值 `value` 取覆盖值，没有覆盖时取服务声明的预设值。服务通过 `HandleSetting` 校验并应用，拒绝时应保留原值。普通覆盖值保存在中心的 `data/settings.json` 中。协议要求 `set_setting` 显式传入字符串 `value`，空字符串也是值。要撤销覆盖请用 `reset_setting`。

面板收到 `settings` 事件后读回 `list_settings`。结合服务名、设置键、`registration` 和 `revision` 找到对应操作。用 `state` 查看进度，用 `reported` 判断 `actual` 是否已知。若 `reported=true` 且 `actual=""`，服务确认了空值。服务之后可自行调整实际值，原操作的执行结论仍保留。

| `state` | 含义 | 调用方如何处理 |
| --- | --- | --- |
| `pending` | 中心已受理，正在对齐 | 等待事件或读回 |
| `applied` | 操作已执行 | 另看实际值是否仍符合目标 |
| `rejected` | 服务明确拒绝 | 查看规则并修正目标，必要时重置 |
| `undelivered` | 未能发送，且没有主动拉取这条路径 | 检查连接与注册 |
| `unconfirmed` | 可能已经执行，尚未取得有效结果 | 先核对，不自动重提 |
| `not_applied` | 服务确认未执行，并封住该版本 | 如仍需要，显式发起新操作 |

### 写入顺序与并行

严格模式下，使用内置 `configure` 的 Go 骨架注册时声明 `setting_order=true`。中心在该次注册回执中返回 `setting_registration`。这个标识只用于关联，权限仍由连接身份和能力令牌决定。中心下发 `{key, value, default, overridden, registration, revision}`。序号可跳号，只在同一注册的同一键内比较。

- 服务先核验调用方、目标、参数和注册标识，再登记见过的最高序号。同键回调互斥。新值先到时，迟到或仍在排队的旧值不会进入回调。已经开始的回调可以完成。
- 例如先设为 A 再重置。若重置先到，迟到的 A 会被跳过。若第二次修改被业务拒绝，保留当时的实际值，旧请求也不会补做。
- 注册后，中心下发普通项，服务也主动拉取一次。已协商的两条路径按同一版本去重，各批最多并行处理 8 项。慢键不会独占全部设置。不同键共用资源时，回调要保护该资源。请勿在回调中同步等待同键写入。
- 服务仅缓存每个键最近一次执行的决定。同版本同参数复用成功或拒绝，参数不同则拒绝。两次独立提交即便值相同也有不同序号。重新注册会再次对齐，回调应能安全地重复应用同一值。进程重启后无法据内存记录判断旧操作是否执行。

### 超时与恢复

中心只为尚未尝试发送的设置重试连接，等待间隔为 0.5 秒、2 秒。进入 `configure` 调用后不自动重发该项。直连未建立时，已协商的普通项也可能通过主动拉取生效。

成功回复的 `report` 或拒绝回复的 `error.details.report` 带回服务快照。缺失、错配或超时都会留下待核实状态。服务收到通知后，在同键回调结束时复用本地决定，通过原注册连接发送 `report_setting`。从未执行的版本先封住再报告 `not_applied`。回调异常、回滚无法确认或核对通道也失败时，可能一直待核实。服务可调用 `RefreshSettings(ctx)` 再核对，刷新未知项不会重放回调。

原连接在[心跳恢复窗口](../services/settings-center.md)内恢复时，中心仅补发仍有效且明确漏送的普通项，沿用原序号。已尝试发送的项只提醒原连接核对。其他客户端重连后需主动重读当前视图。

未协商时仍能接收原格式的下发，中心无法阻止不同连接上已发出的旧请求晚到。管理员绕过中心直接调用 `configure` 也不参与中心排序。需要上述顺序保证时，统一从中心提交。

## 5. 三类设置项

- **普通项**：值由中心保管（覆盖值落盘中心），注册时全量对齐下发。
- **秘密项**（`secret: true`，如 API key、token）：值**不进中心**——中心不落盘、不回显（`list_settings` 里 `value` 恒空），只在面板提交那一次把值**转发**给服务；由**用它的服务自己**持久化（骨架 `HandleSecret` + `Config.SecretFile`，默认 `data/<名>-secret.json`，`-` = 不落盘；`Start()` 时自己加载并应用）。名片里 `set` 只说明「服务侧当前有没有值」（面板据此显示「已设置」，值本身永不上线）；**注册对齐不含秘密项**；`reset_setting` = 推空值过去让服务自己清。一句话：**谁消费谁持有**。
- **派生状态**：需要根据秘密生成身份等派生状态时，Go 服务用 `HandleSecretWithCommit(键, 校验, 发布)`——校验不修改运行时状态；保存成功并更新生效值后才发布；保存失败不发布。启动加载也经过校验与发布，但不回写文件。发布回调只做不会失败的本地状态切换，可释放旧连接，不发起或等待网络请求，也不重入设置变更。
- **识别成功轮换**：用 `SettingSnapshot` 同时读取生效值与进程内版本；成功改变值才推进版本，保存失败、重复保存当前值均不推进。版本按键独立，不进入消息协议、不跨重启使用。
- **只读项**（`readonly: true`，含 `-name` / `-addr` / `-center` 三要素，以及各服务的存储身份 `db` / `dir`、中心的 `settings`、门户的 `web`）：面板只读展示（值 = 启动值，放在 `default`），`set_setting` / `reset_setting` 一律明确拒绝——**改它要重启**（重启按钮另做）。**路径类参数默认只做只读**：运行中换库 / 换目录等于让在途读写换个落点，不做。
- **面板语义**：秘密项显示「已设置 / 未设置」+ 覆盖（密码框）+ 清空；只读项显示启动值、无修改入口。
- **安全边界（说清楚，不假装）**：秘密文件是**明文**（本机单用户场景，等同 `.env`；写时目录 0700、文件 0600、原子替换）；面板提交那一次的值走的是中心 ↔ 服务之间既有的本机 WS 通道（与其它协议流量同级）。中心侧全程不留值：不落盘、不回显、日志掩码、`settings` 事件不带值。
- 不做 `env:` 之类二级引用写法：**不叠机制**，要换值就在面板覆盖一次。

## 6. 服务自报与结果核对

服务因自适应、规范化或本地操作改变实际值时，可调用 `AnnounceSetting(键)`。Go 骨架通过当前注册连接异步报告，断线期间不排队。中心只更新实际值，保留目标值。

| 用途 | `report_setting` 字段 |
| --- | --- |
| 已协商服务主动自报 | `service, key, registration, seq` 和普通项的 `value` 或秘密项的 `set` |
| 服务核对本次操作 | 在上述字段上增加 `revision, state`，结论可为 `applied`、`rejected` 或 `not_applied` |
| 未协商的自报和独立代报 | `service, key, value?, set?, seq?` |

- 已协商时，普通项必须带 `value`（允许空串），秘密项必须带 `set`（允许 `false`），二者不能混用。缺少对应字段或传 `null` 时，中心不会据此确认结果。未协商的上报仍可省略零值。
- `revision` 表示中心受理顺序，`seq` 表示服务采集快照的顺序。后者在同一次注册中递增，中心按键比较。迟到的核对可以补齐当前操作的结论，不能用旧快照覆盖较新的实际值。
- 只有当前注册连接可报告本次执行结论。普通自报即使与目标相同，也不会把待核实改为已执行。秘密项只报告有无值。
- 心跳恢复沿用原注册。重新协商时更换标识，旧注册的回报不能确认新操作。换连接后，上一实例确认的实际值需重新核实。实际值与执行进度仅保存在内存中。
- 独立代报维持原有序号规则，无法识别全部跨实例迟报。代报不能确认某次操作的成败。需要可追溯的核对时请使用服务自身的注册连接。

## 7. 测试要求

- 服务自带 `tests/`：起真实服务 + 真实 WS，覆盖自己的 method（含错误路径）。
- `testing/tests/`：跨服务**真进程**端到端（新增链路时补一条）。
- 测试**不得依赖外网**：用假 LLM（OpenAI 兼容替身）/ 假对端；真模型只在显式开关下跑冒烟。
- 测试里构造消息建议**手写字段**（当「只读规范的第三方」），而不是复用生产结构体——这样契约漂移会立刻被测试抓住。

## 8. 别做的事

- 管理 / 调试类 method（改配置、清库、发号施令型代理）暴露给 LLM。
- 直接读写别的服务的库表或目录。
- 让调用方等你完成长任务（用 method 的 `long_running: true` + `report_result`）。
- 新增设置同步通道（设置只走服务 ↔ 中心）。
- 为了快把能力写死进别的服务的流程里——写死一次，就抽不出来一次。
