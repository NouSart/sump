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
| `list_settings` | `{service?}`（可选过滤） | `{services:[{service, settings:[{key,value,default,overridden,secret?,readonly?,set?}]}]}` |
| `set_setting` | `{service, key, value}` | 被改动服务的设置（同上结构） |
| `reset_setting` | `{service, key}` | 同上（回落预设值；秘密项 = 让服务清空） |
| `report` | `{kind?, message}` | `{status:"ok"}`（中心记日志并交给消费挂点） |

- 生效值 = **覆盖值 ?? 服务声明的预设值**；覆盖值落盘于设置中心（`data/settings.json`）。
- 校验两级：中心只校验「服务已注册、设置项已被声明」；**值是否合法由服务自己校验**——`configure` 被服务拒绝即保持旧值（中心把拒绝理由记入结果事件）。
- **下发（注册即对齐 + 变更单键）**。注册回复后，中心异步逐键下发普通设置。变更或重置时只下发所选键。`set_setting` / `reset_setting` 成功表示中心已受理。普通覆盖值由中心保存，秘密项只转交服务。应用结果见 `settings` 事件中的 `results`。
- **区分未送达、拒绝和结果未确认**。目标离线、拨号或握手中断时，中心只对尚未尝试发送的项重试连接（等待 0.5 秒、2 秒）。进入 `configure` 调用后不自动重发该项，批次中未尝试的其他键可继续下发。服务明确拒绝时保留原确认。断线、超时等情况可能已经生效，事件返回 `ok=false` 并提示未确认。若期间没有新的自报，中心撤下该普通项的旧确认，保留目标值和自报序号。秘密项保留上次已知的有无标记。
- **核对后再操作**。未确认时先核对服务侧状态，必要时由服务调用 `AnnounceSetting` 自报。不要仅凭 `ok=false` 重复提交。另一次同值设置、再次注册时的对齐和拉取仍可能触发应用回调。回调要允许重复应用同一设置。
- **下发与更新并发时**，设置中心在握手后逐键核对本次下发是否仍有效。被后续写入、重置或重新注册替代的项会跳过，已发出的请求无法撤回。汇总事件时剔除已过期的结果，其他键照常处理。秘密项下发失败时只给出通用提示，不转发服务的错误原文。
- **服务侧接收（骨架通用）**。Go 服务通过 `HandleSetting(键, 预设, 校验+应用回调)` 声明预设值并接收 `configure`。注册成功后，骨架异步拉取一次普通设置的覆盖值。注册连接有效时也可调用 `RefreshSettings(ctx)` 手动拉取。
- **拉取与下发并发时**，Go 骨架按键处理。拉取期间成功下发的值优先，即使写回同值。两次拉取乱序到达时，先收到的较新结果会阻止旧结果覆盖该键，其他键照常处理。注册连接断开后，旧拉取尚未开始应用的项会被丢弃。顺序只在当前服务进程内有效。
- **同键连续下发**。两次 `configure` 可能走不同连接。中心过滤旧回执，服务仍可能最后执行较早发出的请求。需要确认时，以服务侧当前值为准。服务可以用 `AnnounceSetting` 自报。手动拉取只应用普通覆盖值，无法靠拉取重新执行一次重置。
- **离线与恢复**。重新注册后，中心按当前声明重新下发普通设置。原连接在[心跳恢复窗口](../services/settings-center.md)内恢复时，只补发已登记为漏送且仍有效的普通设置。中心不保存操作队列，也不会借此重放已尝试发送的请求。

## 5. 三类设置项

- **普通项**：值由中心保管（覆盖值落盘中心），注册时全量对齐下发。
- **秘密项**（`secret: true`，如 API key、token）：值**不进中心**——中心不落盘、不回显（`list_settings` 里 `value` 恒空），只在面板提交那一次把值**转发**给服务；由**用它的服务自己**持久化（骨架 `HandleSecret` + `Config.SecretFile`，默认 `data/<名>-secret.json`，`-` = 不落盘；`Start()` 时自己加载并应用）。名片里 `set` 只说明「服务侧当前有没有值」（面板据此显示「已设置」，值本身永不上线）；**注册对齐不含秘密项**；`reset_setting` = 推空值过去让服务自己清。一句话：**谁消费谁持有**。
- **派生状态**：需要根据秘密生成身份等派生状态时，Go 服务用 `HandleSecretWithCommit(键, 校验, 发布)`——校验不修改运行时状态；保存成功并更新生效值后才发布；保存失败不发布。启动加载也经过校验与发布，但不回写文件。发布回调只做不会失败的本地状态切换，可释放旧连接，不发起或等待网络请求，也不重入设置变更。
- **识别成功轮换**：用 `SettingSnapshot` 同时读取生效值与进程内版本；成功改变值才推进版本，保存失败、重复保存当前值均不推进。版本按键独立，不进入消息协议、不跨重启使用。
- **只读项**（`readonly: true`，含 `-name` / `-addr` / `-center` 三要素，以及各服务的存储身份 `db` / `dir`、中心的 `settings`、门户的 `web`）：面板只读展示（值 = 启动值，放在 `default`），`set_setting` / `reset_setting` 一律明确拒绝——**改它要重启**（重启按钮另做）。**路径类参数默认只做只读**：运行中换库 / 换目录等于让在途读写换个落点，不做。
- **面板语义**：秘密项显示「已设置 / 未设置」+ 覆盖（密码框）+ 清空；只读项显示启动值、无修改入口。
- **安全边界（说清楚，不假装）**：秘密文件是**明文**（本机单用户场景，等同 `.env`；写时目录 0700、文件 0600、原子替换）；面板提交那一次的值走的是中心 ↔ 服务之间既有的本机 WS 通道（与其它协议流量同级）。中心侧全程不留值：不落盘、不回显、日志掩码、`settings` 事件不带值。
- 不做 `env:` 之类二级引用写法：**不叠机制**，要换值就在面板覆盖一次。

## 6. 服务自报：服务侧的值自己变了

控制方向只有一条（中心 → 服务 `configure`）；反方向的 `report_setting` **只报事实**：

| method（call 到 `settings-center`） | body | reply body |
| --- | --- | --- |
| `report_setting` | `{service, key, value, set?, seq}` | 被改动服务的设置（同上结构） |

- 服务侧的值因自身原因变化时（自适应、规范化或程序内部改写），调用 `AnnounceSetting(键)`。Go 骨架通过当前注册连接异步发送，断线期间不排队。注册名片只带声明，业务仍需在需要时重新上报实际值。
- 中心**不改**自己手里的覆盖值，只把这条记进「服务侧实际值」那一列：面板同时看得见**中心口径的生效值**（`value`）与**服务侧实际值**（`actual`），不一致时给一个「服务侧已变」标记。
- **秘密项 `value` 恒空**：只回 `set`（服务侧有没有值），值永远不上线。
- `seq` 由服务单调递增。中心按键比较，跳过比已知序号小的报告，收到旧报时只返回当前视图。省略或传零表示无序号，不降低已记录的最大值。
- 注册连接自报只和这条连接之前的自报比较。同一连接的心跳恢复和重复注册保留序号，新连接注册后可从 1 开始。已被替换的注册连接收到 `permission_denied`。
- 换连接后，上一实例自报的值及其确认过的下发结果恢复为待确认，中心保存的目标值不变。面板应依据 `reported` 区分「尚未确认」和「已经确认是空值」。独立代报的最后一次记录仍可见。
- 其他服务代报和未注册的独立连接仍按该键已见的最高序号比较。它们无法证明来自哪次注册，不能保证识别全部跨实例迟报。需要在重启后可靠回传的服务应使用自己的注册连接。
- 设置中心在发送 `configure` 至处理其回执之间接纳了同键自报时，保留自报的实际值。成功回执仍表示本次下发已送达。
- 服务侧实际值是**运行时态**：不落盘（中心重启后为空，等服务下次回传或注册对齐）。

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
