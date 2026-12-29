# reasoner 服务

> **读者**：改单步推理、工具派发、任务判定的人 ｜ **读完能做**：知道一步推理从哪进、结果从哪出、状态落在哪 ｜ **状态**：有效 ｜ **最后校验**：2026-12-12

**无状态单步推理器**：没有常驻循环、没有进程内会话状态。入口 `message` 只做 `work_open` + `store`（带 `wake:true`）即返回；session 入账后唤醒（`resume`），每一步经 `step_open` 认领（`claim_id` 围栏 + 租约）并从账本活组装上下文（experience 软注入），**调一次模型**，`step_commit` 落账后派发工具 / 交付，随即释放全部上下文。运行时语义的权威描述见 [agent-loop.md §1](../concepts/agent-loop.md)。

## 职责

- 把名册 `methods` 里 `tool: true` 的 method 映射成 LLM 工具（唯一暴露判据）；工具的
  `Parameters` 就是该 method 声明的 `input` JSON Schema（深拷贝，空 Schema 回退通用对象并计数）。
  名册条目没有 `methods` 就没有可暴露的工具（没有第二份能力清单可回退）。本服务的提供动作由已注册 method 声明
  （`src/reasoner/server/native.go` 是唯一声明）。
- 收尾门禁：最终答复必须有 `task_status` 判定（随 outcome 提交）；缺判定 → 停车（`parked`），session 登记催办触发（同一 work 最多两次，超过按继续记账）；有异步派发时 work 记 `waiting`，不得提前 done。
- 任务状态在**收尾那一刻**落库（done → `task_finish` 顺带改名，否则 `task_rename`；work 置 done）；正常交付与交付重发共用同一套收尾（幂等）。
- 提交一批外部工具前，先取本次 `lease_charge` 回执的 `remaining.tool_calls`。缺少余额时用 `work_get` 查同一项工作。余额不足或无法核实时，以本次 `claim_id` 提交 `failed`，不为该批工具开账或派发。预检不预留次数，实际派发前仍逐项扣减。参见 `TestStepRunBatchPreflight` 和 `TestBatchAboveWorkLimit`。
- 同步工具在本步内执行并用 `report_result` 补报（出错也补报 failed）；异步工具按账本帧头（`call_id` / `report_to` / `idempotency_key`）派发，工具直报 session。
- 交付到该 work 的入口（`deliver`，帧头 `idempotency_key = deliver_id`、`from` = agent + runtime）；交付失败不收口，由 session 对账以 deliver 阶段重发。同一 work 同时至多一份未确认交付：已有待确认交付时 session 对非静默 `final` 回 `conflict`，本服务只记日志、不交付（幂等重放与 deliver 阶段重发不受影响）。交付收口后**同步**复盘写经验网（`reflect.on`，不起后台协程）。
- 模型失败走带 `claim_id`/租约围栏的 `step_commit(failed)`：失败原文、work 置 `stalled`、触发收口由 session 同一事务落账；只有围栏通过才向入口 `deliver` 失败说明，迟到 / 失租约的失败由围栏拒绝（回 `conflict`，不裸发 `work_update(stalled)`、不写原文、不交付）。不自动重试。
- 实况唯一责任点：`reasoning` / `tool_call` / 同步 `tool_result` 经 `pushProgress` 推向声明了 `progress` 的入口；异步终态 `tool_result` 由 session 入账后推（两侧互不重叠）。

## 工具并发与中断恢复

一批独立调用按 `call_index` 记账，结果按 `call_id` 关联。首次派发和恢复均受 `tool.concurrency` 限制。等待一个异步工具受理只占一个名额，收到受理回执即可释放。请求到达顺序与结果返回顺序均可变化。有依赖的操作应分步提交。

1. 执行端在 `step_open` 带幂等键 `dispatch:<本次请求编号>`，在 `step_commit(calls)` 带 `dispatch:<claim_id>`。Session 记录每个调用是否已取得派发许可。
2. 每次发送前，执行端用 `lease_charge` 在帧头带上工作和调用编号，正文仅扣一次工具预算。恢复时另带当前 `claim_id`。Session 在同一事务内检查状态、登记首次许可并扣减。收到与原 `call_id` 匹配的许可后才发送，网络等待期间不占用数据库事务。
3. 未取得许可的项在恢复时可首次发送。已经取得许可的同步项，即使可能尚未发出，也不自动重发。只有明确声明幂等且有有效期限、以单次回执确认受理的异步长任务可用原编号重发，不再扣预算。期限从开账时起算，取原声明、当前声明和一小时三者的最短值。重用旧许可时，`step_open` 返回原开账时间 `retry_since_ms` 和原截止时间 `retry_until_ms`。Session 依照自己的名册核发许可，执行端在申请前、收到许可后按自己的名册复核，有一方无法确认去重条件时即停止重发。工具重启后能否去重取决于工具自身的持久化能力。
4. 补派发用 `redispatch:<claim_id>` 完成 `trigger_complete`。回报迟到使待发列表变空时也按恢复步骤收口。等待到期仍无可靠回报的项保留 `wait_expired` 本地判断，先核实实际结果，勿自动重试。

部署时一起更新 Session 与 Reasoner。历史记录缺少许可信息时按结果待核实处理。许可与工具的外部操作无法放进同一事务，无法保证每个操作都恰好执行一次。

## 身份与能力令牌

- **连接认证**：`-key <文件>`（缺省 `data/keys/reasoner.key`）、`-enroll <文件>`、`-auth-mode strict|off`（缺省 strict）。入站连接在 `hello` 验签通过后才有身份，帧的 `from.id` 必须等于它；`resume` 只接受会话服务的连接身份（帧头 `work` 须与载荷一致）。`off` 仅供本地调试。
- **能力令牌转发**：单步认领（`step_open`）的回执带回账本里这枚令牌（`cap`），reasoner 只把**本次这一步**的令牌原样写进派发给工具的帧头（异步派发、同步执行、补派发同一枚）；中间不改写、不增权。交付 `deliver`、账本类调用（`step_commit` / `store` / `trigger_complete` / `wake` / `work_get` / `lease_*`）、`report_result` 与 `progress` **不转发**令牌——它们按 work 的 agent 身份授权。入口 `message` 收到调用方令牌时，替调用方写会话的 `work_open` / `store` / `message_post` 会原样带上它（令牌随 work 落进 `works.cap_token`）。
- 令牌原文不进日志、不进错误信息（派发失败只记 work / call / 服务名）。规则见 [protocol.md §10.3](../concepts/protocol.md#103-能力令牌帧头-cap)。

## 端口

默认 `127.0.0.1:9101`（`scripts/run-local.ps1` 的 `-ReasonerAddr`）。

## 动作

| 动作 | 输入 | 输出 | 说明 |
| --- | --- | --- | --- |
| `message` | `{text, conversation?, sender?, images?, files?, notes?, work?, stream?}` | `{status: accepted}`（A2A 入队时带 `queued`） | 统一入口：human（owner）/ 入口 service（带 sender，代理人类）/ agent（入队目标 work 并唤醒）；`stream=true` 回 `not_supported`（token 级流式待另行设计，见 [TODO.md](../../TODO.md)） |
| `report_result` | 补报载荷 | `{status: ignored}` | 入站保留 method：无状态单步不持有在途登记，形状校验后恒回 `ignored` + 日志；工具补报请按帧头 `report_to` 直报会话服务 |
| `resume` | `{work, trigger:{kind,item}, report?, phase?}` | `{status}`（校验通过恒为 `accepted`） | 入站：session 的账本唤醒（只认会话服务来源、帧头 work 须与载荷一致；report/phase 仅提示，权威上下文由 step_open 给出）。校验通过即回受理回执，完整一步在后台用服务生命周期 ctx 执行（不受调用方 10s / 动作 30s 请求超时约束），结局（`calls` / `final` / `parked` / `stalled` / `deliver_failed` / `skipped` / `conflict`）只以账本为准；后台并发有上限（饱和时回执仍受理、计 `sump_reasoner_step_saturated_total`，触发留在账本由对账重派）、每步 panic 隔离、尝试预算取 `step_open` 回执的 `lease_until` 减提交余量（到点取消、迟到结果不写账本） |
| `user_hold` | `{conversation_id, hold?, paused_items?, notes?}` | `{status, level}` | 入站：停手落到账本——逐个 `call_control{cancel}` + work 置 cancelled；hold=none 只回受理（不是模型工具） |
| `think` | `{prompt, system?, model?, max_tokens?}` | `{text}` | 一次补全：不带工具、不开任务；所有非任务型模型调用的统一出口 |
| `retry` | `{conversation_id, work?}` | `{retried, conversation_id}` | 入口对上一轮失败、任务还开着的 work 再跑一步：来源按账本 entry/owner 校验，经 `wake{kind:retry}` 唤醒 |
| `echo` / `debug_call` | 任意 | 原样 / 目标响应 | 调试与测试（不暴露给模型） |

## 设置项

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `llm.base` / `llm.model` | `https://api.deepseek.com` / `deepseek-flash` | 模型端点与名字 |
| `llm.key` | 空 | **秘密项**：值只在本服务手里 |
| `tool.notify_mode` | `each` | 工具结果逐条唤醒 / `batch` 攒批（随开账落调用行，由 session 评估） |
| `tool.concurrency` | 10 | 首次与恢复派发共用的单步并发上限（设置时填正整数，-1 不限） |
| `tool.timeout_ms` | 60000 | 单次工具超时 |
| `experience.timeout_ms` | 2000 | 单次 experience 注入超时；超时按软降级跳过（不阻断本步） |
| `reflect.on` / `share.on` | `true` | 交付后复盘写经验；把摘要发布到跨会话目录 |
| `session` / `experience` / `images` | 服务名 | 会话与经验目标、取图目标 |
| `name` / `addr` / `center` | 启动参数 | 只读项 |

## 数据

**进程内没有按会话索引的状态**：`Server` 只有启动配置、可热改运行配置快照（LLM / 服务名）、骨架基础设施（连接 / 名册 / 设置）与后台单步的进程级生命周期（生命周期 ctx / 取消 / 关闭闸门 / 在途计数与并发上限 / WaitGroup，全部是进程级标量与锁，不按会话索引；Shutdown 取消并在 5s 内等在途步退出）；结构门禁（`server/stateless_gate_test.go`）用反射禁止 map / chan 字段与指向含 map / chan 结构体的指针字段，每个单步用例另断言零内存残留。

持久状态全在 session（会话记录 / 任务 / work 账本 / 触发与调用账 / 交付意图）与 experience（长期记忆 / 经验网）。**重启不丢在途结果、可续跑**：补报已入账，重启后由 session 对账唤醒继续推进（验收见 `testing/tests/stateless_loop_acceptance_test.go`：重启续跑 / 跨实例接力 / 恰好执行一次 / 恰好一份答复 / 超时收口）。

## 依赖

| 目标 | 动作 | 什么时候 |
| --- | --- | --- |
| `session` | `work_open` / `store`（wake）/ `step_open` / `step_commit` / `trigger_complete` / `wake` / `report_result`（同步补报）/ `work_get` / `work_latest` / `task_list` / `task_finish` / `task_rename` / `history` / `call_control` / `work_update` / `lease_charge` | 入口登记与落消息、单步认领与提交、收口、重试 / 停手、收尾与重发重建事实、工具与 token 租约扣减 |
| `experience` | `inject` / `note` / `publish_session` | 取长期记忆注入块、复盘写经验网 |
| `images` | `fetch_full` | 最近一条带图消息内联给模型（动作名当前硬编码，待能力标签化，见 [TODO.md](../../TODO.md)） |
| 该 work 的入口（账本 `work.entry`） | `deliver` / `progress` | 交付与实况（入口声明了 progress 才推） |
| 名册里的任意服务 | 该服务 `tool: true` 的动作 | 模型决定调用时 |

## 怎么测

```powershell
cd src/reasoner; go test ./... -count=1
```

- `src/reasoner/server/task_test.go`：`task_status` 判定解析（done / continue / 非法值 / 多次取最后有效 / 标题截断）。
- `src/reasoner/server/step_run_test.go`：单步各结局（calls / final / parked / 模型失败 / 交付重发 / 补派发）与零内存状态断言。
- `src/reasoner/server/stateless_gate_test.go`：结构门禁（含变异自检与豁免精确性）。
- `src/reasoner/server/step_resume_test.go` / `step_finish_test.go`：resume 鉴权与触发词汇；收尾幂等。
- `src/reasoner/tests/attribution_test.go`：来源标注进正文 / 落库 / 模型上下文，任务名不带标签；静默三路。
- `src/reasoner/tests/judge_commit_test.go`：判定只在收尾落库。
- 其余：`src/reasoner/tests/chain_test.go`（多步推进）、`async_report_test.go`（补报直报）、`call_ledger_test.go`（调用账本）、`round_failure_test.go`（失败与重试）、`a2a_loop_test.go`（A2A 入队与唤醒）。
