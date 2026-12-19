# 智能体怎么跑

> **读者**：要改 reasoner / session / experience / 记忆与任务语义的人 ｜ **读完能做**：知道一次对话在服务网上怎么流动、状态落在哪里 ｜ **状态**：有效（均已实现，含跨会话共享经验库）｜ **最后校验**：2026-12-12

协议层的约定见 [protocol.md](protocol.md)。本文只讲**运行时语义**：账本驱动的单步循环、会话记录、任务、经验网、复盘。

## 1. 账本驱动的网络跳转循环

智能体循环不存在于任何服务内部：**会话服务（session，账本）驱动一次次网络跳转，reasoner 是无状态单步处理器**。每次唤醒认领一步、调一次模型、落账并派发 / 交付，随即释放全部上下文——`Server` 上没有任何按会话索引的跨请求状态（内存黑板、异步任务表、停手状态、内置 `wait` 与轮询均已删除；结构门禁 `src/reasoner/server/stateless_gate_test.go` 用反射钉住字段形状，每个单步用例另有 `assertNoStepState` 断言）。会话服务只做确定性的账本状态机与事件唤醒：不介入提示词、工具列表与模型推理，也不调用任何业务工具。

### 1.1 单步流程（resume → stepRun）

1. **唤醒**：session 向该 work 的 agent 发一帧 `resume`（`{work, trigger:{kind,item}, phase?}`）。reasoner 只认会话服务来源（帧头 `from`），帧头 work 必须与载荷一致；`report` 摘要与 `phase` 提示都不消费——权威上下文与阶段由 `step_open` 回执给出。校验通过即回受理回执 `{status:"accepted"}`，下面 2–6 的完整一步在后台用服务生命周期 ctx 执行（不随调用方 10s / 动作 30s 请求超时取消），结局只以账本为准（`step_commit` / stepFail），不随回执返回。后台执行受管：并发有上限（饱和时回执仍是受理，计饱和指标、不新起单步，触发留在账本由对账重派）、每个后台单步自带 panic 隔离（一次单步炸掉不掀翻服务，租约到期由对账重开）、尝试预算取本次 `step_open.lease_until` 减提交余量（到点取消后续调用，不把迟到结果写进账本）。
2. **认领**：向 session 调 `step_open {work, trigger}`，原子认领一次触发：`claim_id` 围栏 + 租约（时长 = 设置项 `step.lease_ms`，默认 180s）。触发已 completed → 只回 ACK、无任何动作。**work 级互斥**：同一 work 同时只有一个活跃单步——同 work 其他触发持有未过期租约（running / completing 都算忙；租约按时间解析比较，不比字符串）、该 work 有待确认交付（`deliveries.state=pending`）或 work 已终态 → `conflict`，静默让位（零副作用，原 pending 触发原样保留）；自己的 completing 触发（deliver 阶段重发同一 `deliver_id`）重认领不受阻；已过期租约不算忙，由对账重开。
3. **阶段分派**（回执 `phase`）：
   - `reason`：正常单步推理（下面第 4–6 步）；
   - `redispatch`：该触发有「已开账、未受理」的调用，回执带原 `call_id` / 服务 / 动作 / 开账时保存的 `input` / `sync`——异步调用按**原幂等键**重发派发帧（不重复扣租约），同步调用在本步内执行并补报；不调模型；
   - `deliver`：触发处于 completing（交付已落账、入口未确认），重发**同一 `deliver_id`** 的交付并收口；不调模型。
4. **组装上下文**（reason）：基座取自 `step_open` 回执——入口根 work 按**任务**组装（该任务全部 work 的消息），子 work 按 **work** 组装；认领时活组装、不落快照（租约过期重新认领要看到最新事实）。experience 记忆是软注入：缺席 / 超时（`experience.timeout_ms`）只降级，标注「长期记忆本次不可用」，本步照常推理。前置单步系统提示、内联最近一条带图消息的图片，**调一次模型**，usage 计入 token 租约（扣不到就中止本步）。思考经 `store` 落账，幂等键由 `(work, trigger, 序号)` 确定——重放同一步不重复写。
5. **提交**：`step_commit {work, trigger, claim_id, outcome}`。围栏不匹配 → `conflict` 且零副作用；同一 claim_id 重放只读已落账事实（调用回 `exists`、交付回原 `deliver_id`），不重复开账、不重复写消息。outcome 四选一：
   - `calls`：有外部工具调用 → 每个调用开账，然后派发 / 同步执行（§1.3）；
   - `final`：最终答复 + 判定 → 交付与收口（§1.4）；
   - `parked`：缺判定 / 只有判定 / 空响应 → 停车落账，不在原地烧模型（§1.5）；
   - `failed`：模型调用失败 → 失败原文 + 触发收口 + work 置 `stalled`（同事务、同一 `claim_id`/租约围栏；见下方「模型失败」）。
6. **结束**：本步到此为止，全部上下文释放。下一步由下一次账本唤醒驱动——不驻留循环、不自递归、不轮询。

**模型失败**：经带 `claim_id`/租约围栏的 `step_commit(failed)` 收口——session 在同一事务里把失败原文落账（`kind=reasoning`、`meta.step_failed:true`）、把触发收口为 `completed`、把 work 合法迁移到 `stalled`；reasoner 只有在围栏通过后才经 `deliver` 通知入口失败说明，**不自动重试**。租约已失 / 触发已被新认领推进或收口 / work 已终态时，迟到的失败被围栏拒绝回 `conflict`：不写失败原文、不标 `stalled`、不通知入口，零副作用。stalled 的 work 不被自动唤醒，等入口 `retry` 或新消息；失败收口已清租约，人工 `retry` 可直接认领，不必等租约过期。

**完成后交接（drain）**：`calls` / `parked` / `failed` 提交成功即清租约；session 在事务提交后按 `(created_at, kind, item)` 最早唤醒该 work 的一个 eligible pending 触发。`failed` 后 work=stalled、work 已终态不自动唤醒；没有 pending、通知失败或进程崩溃时触发仍在账本，由对账规则 c（与 kind 无关的周期重派）兜底。忙碌时被挡下的 pending 触发因此不会丢唤醒；租约过期同样由对账重开兜底。

### 1.2 触发与唤醒：全部来自账本

| 触发 `kind` | 什么时候建 |
| --- | --- |
| `report` | 工具补报入账后（`each` 逐条 / `batch` 攒批，按**调用行**各自的 wake 策略评估；batch 等该 work 在途调用全部终态） |
| `user` | 用户消息写入后（`store` 带 `wake:true`，非重放才建） |
| `message` | A2A 入队后（reasoner 经 `wake` 唤醒目标 work） |
| `retry` | 入口重试（reasoner `retry` → `wake{kind:retry}`） |
| `reminder` | 缺判定停车时 session 登记并**即时**唤醒（不等对账），本步注入「先判定」提醒 |
| `continue` | 对账发现闲置 work（§1.7） |

`reflect` 在触发词汇里（resume 一视同仁地走单步），但生产复盘在交付后**同步**执行（§5），不经唤醒。

唤醒方法是 session 的 `wake {work, trigger}`：幂等登记待处理触发（已 completed 不重开）+ 尽力向 `work.agent` 发 `resume`。通知失败只记日志与低基数指标，触发保持待处理，由对账兜底。**防重复执行靠认领围栏 + 开账去重键，不靠抑制通知**——重复 wake 照常通知，`resume` 一律只回受理回执；重复的那一步在后台 `step_open` 被认领围栏挡住（work 级互斥：其他触发持有未过期租约 / 有待确认交付 / work 已终态，或本触发租约未过期 → `conflict` 让位；触发已 completed → 只补 ACK 直接退出），账本零改动、不重复调模型。同 work 的其他 pending 触发排队留在账本，持有者提交 `calls` / `parked` / `failed` 清租约后由交接 drain 唤醒最早的一个（失败或崩溃由对账规则 c 兜底）。

### 1.3 同步 / 异步工具的统一推进

每个工具调用都在 `step_commit(calls)` 时**开账**（calls 行是唯一调用账本，去重键 `(work, trigger, index)`）；区别只在谁补报：

- **异步工具**（名册声明 `long_running`）：reasoner 派发帧带账本帧头 `call_id` / `report_to`（会话服务名取配置）/ `idempotency_key = call_id`，工具把受理与后续补报**直报 session**（协议见 [protocol.md §6](protocol.md)）。执行前扣工具租约，扣不到不派发（调用停在未受理态，由对账的受理超时标败兜底）。
- **同步工具**（名册未声明 `long_running`）：reasoner 在**本步内**执行（执行前扣租约），然后用**同一个** `report_result` 入账——帧头带 `call_id`、来源是 reasoner 自己（session 允许 work 的 agent 为 `sync=true` 的调用补报），`final=true`、phase 用 done / failed。**出错也补报 failed**（工具不可用 / 参数非法同样直接补报 failed），不让调用悬挂。
- 之后两者完全同路：终态补报入账 → session 按 wake 策略唤醒 → 下一步。没有第二套推进逻辑。

单步内的并发上限用**随请求生灭的信号量**（`tool.concurrency`），不建按会话索引的内存表。有异步派发时 work 记 `waiting`（在飞不得 done）；推理认领成功时 session 把非终态 work 经合法迁移置回 `running`。派发无回执不代表远端未执行：不重放，由对账兜底。

### 1.4 交付精确一次

- `step_commit(final)` 在 session 落一条交付意图（`deliver_id` 由 `(work, trigger)` 确定），触发置 completing；reasoner 向该 work 的入口发 `deliver`，**帧头 `idempotency_key = deliver_id`**，`from` = agent + runtime（spec §6.5 的交付授权）。
- **一个 work 同时至多一份未确认交付（提交期纵深围栏）**：work 级认领互斥（§1.1 step 2）保证同一 work 同时只有一个活跃单步、交付待确认期间其他触发不能被认领；提交期仍保留两道纵深：非静默 `step_commit(final)` 在 `claim_id`/租约围栏通过后、同一事务内检查该 work 是否已有 `deliveries.state=pending`，有则回 `conflict` 且整事务回滚零副作用（不写消息、不建交付意图）；静默 `final` 也不得跨过仍 pending 的交付（同样 `conflict` 零副作用、不把 work 收口）。同一 `claim_id` 重放仍只读返回原 `deliver_id`；`phase=deliver` 重发不经这道围栏、不受影响。F1 只查 `pending`、不把已 `sent` 当永久占用：交付收口后 work 已同事务 done，靠 work 级互斥/终态闸门挡住后续认领，不会出现 any-status 的周期冲突空转。
- 入口侧按幂等键去重（名片声明 `idempotent:true`，骨架重放缓存统一门控）：同键重发只执行一次、回原回执。
- 交付成功 → `trigger_complete` 收口：交付行 `sent`、触发 `completed`、work→`done` 在**同一事务**里落定（关掉「已 sent 但 work 仍 running」的窗口）→ 任务收尾（§1.5）→ 复盘（§5）。
- **交付失败 / 收口前崩溃**：触发保持 completing（交付行仍 pending、work 仍 running），对账以 `phase=deliver` 唤醒重发同一 `deliver_id`（§1.7）；重发路径与正常交付共用同一套收尾（幂等：任务已结束不再写、work 已终态不再更新）。
- 静默收尾（判定 `silent:true`）：在同一事务里把触发置 `completed`、work 经合法迁移置 `done`，**不 deliver、不 trigger_complete、不复盘**；文本按 `kind=reasoning` 落账（`meta.silent:true`）——它没有对任何人说过这句话。

### 1.5 收尾门禁：判定、在途调用、静默

- **判定权在模型、门禁在账本**：内置工具 `task_status{status: done|continue, title?, note?, silent?}` 随模型输出解析（非法不算判定，多次取最后有效），并入 outcome 落本步主消息的 meta。有外部工具调用时本步不收尾；无工具调用且有文本时，**有判定才 final，缺判定 parked**（`missing_judgement`）——session 登记催办触发（同一 work 最多两次，超过按「继续」记账）。只有判定或空响应也 parked（`judgement_only` / `empty_response`），等后续事件。
- **在途调用**：有异步派发时 work 记 waiting，不得提前 done；结果的唤醒闸门由 session 的终态语义守住（终态 work 不被对账唤醒）。
- **任务状态落库在收尾那一刻**：done → `task_finish`（顺带用 title 改名）；continue → 只 `task_rename`；work 推进到 done。提前落库会让下半程的工作挂在一个「已完成」的任务里。

### 1.6 实况职责划分（progress）

实况是「别等最后才看见」，会话记录才是真相；丢一条不影响历史。两侧责任点互不重叠：

- **reasoner 的唯一责任点 `pushProgress`**：`reasoning` / `tool_call` / 同步工具的 `tool_result` 三类，推向该 work 的入口（`step_open` 回执的 `context.work.entry` 或 `work_get` 的 entry）。
- **session 的责任点（入账后推送）**：异步工具的终态 `tool_result`（含对账生成的可见超时报告）在补报入账成功后推向该 work 的入口；中间态补报（accepted / approved）只入账不推实况——门户对一次调用恰好看到一条 `tool_call` + 一条终态 `tool_result`。
- 两侧都按**名册声明**判断：入口在 `methods` 里声明了 `progress` 才推，没声明的不推（否则对方只会回 unknown action）。不硬编码任何入口服务名。

### 1.7 对账兜底（session 侧，启动即扫 + 周期扫库）

周期 = 设置项 `reconcile.interval_ms`（默认 30s）。对账只做账本读写与向 `work.agent` 发 `resume`，全程不调用业务工具：

- **过期租约的触发**：有未受理调用时——受理期限（`call.accept_timeout_ms`）已过或补派发达上限（3 次）→ 生成可见 `timeout` 终态报告并收口；否则计数 +1、重新打开为待处理并唤醒（`step_open` 回 `redispatch`）。无未受理调用 → 直接重开唤醒。A2A 领取随租约过期回队。
- **提交后派发前崩溃**：`step_commit(calls)` 落账即 completed，崩溃不会留下 running 租约——completed 触发下的未受理调用过受理期限后同样补派发 / 超时标败。
- **超期未终态的在途调用**：超过执行期限（calls 行 `exec_deadline_ms`，缺省 `call.exec_timeout_ms`）→ 生成可见 `timeout` 终态报告并按该行 wake 策略唤醒（§1.9）。paused 不判（暂停是 owner 确认的事实，本地不得替它宣判失败）。
- **丢失的唤醒**：无存活租约的待处理触发每轮重通知（账本零改写）。正常路径上，忙碌冲突没推进的 pending 触发在持有者提交 `calls` / `parked` / `failed` 清租约后由交接 drain 立即唤醒最早的一个；通知失败或进程崩溃时由本条周期重派兜底。
- **未完成的交付**：completing 超过 `deliver.retry_ms` 仍未收口且无活租约 → 以 `phase=deliver` 唤醒重发（§1.4）。
- **闲置 work**：running、无在途调用、无未完成触发、无交付意图 → 建 `continue` 触发并唤醒。stalled 与终态 work 不自动唤醒。
- **幂等**：同一轮同一触发至多唤醒一次；超时报告按 `report_id` 去重，连续两轮账本结果一致。

### 1.8 重试与停手（控制面）

- **重试**：入口调 reasoner `retry`——来源按账本事实校验（`work_get` 的 entry / owner），目标 work 由载荷显式给出或经 `work_latest` 按会话解析；通过后 `wake{kind:retry}` 唤醒再跑一步。上一轮失败原文已落账可回查，但**不回灌模型上下文**（组装排除 reasoning；有意为之：模型重新执行同一步即可，见 [TODO.md](../../TODO.md)）。
- **停手**：入口调 reasoner `user_hold`——对 `paused_items` 逐个 `call_control{op:cancel}` + work 状态推进 cancelled；cancelled 的 work 不再被唤醒派发。协议侧已就绪；门户的「暂停 / 继续」仍是前端本地状态，未接线（见 [TODO.md](../../TODO.md)）。

### 1.9 超时收口

工具永不回报时任务不会悬挂：对账在执行期限后生成**可见的** `timeout` 终态报告（会话记录里明示超时原因，不冒充工具直报），按 wake 策略唤醒 agent 收尾——模型在后续步骤看得到超时事实，据此给用户答复。验收见 `testing/tests/stateless_loop_acceptance_test.go`（重启续跑、跨实例接力、恰好执行一次、恰好一份答复、超时收口五条端到端）。

## 2. 会话记录：对话 + 过程轨迹

会话服务（session）保管的不只是「用户说了什么 / 智能体答了什么」：

| `kind` | 内容 | 谁写 |
| --- | --- | --- |
| `user` | 用户消息 | reasoner 入口（`store` 带 `wake:true`）／入口服务（qq「只记录」路径） |
| `assistant` | 智能体答复（含 final 的最终答复） | session（`step_commit` 落账） |
| `reasoning` | 模型这一轮的思考（`reasoning_content`）、失败原文、停车与静默文本 | reasoner（思考经 `store`）／session（失败原文经 `step_commit(failed)`、停车与静默文本经 `step_commit`） |
| `tool_call` | 工具调用（shell 类工具直接给出 `command`） | session（`step_commit(calls)` 落账，**派发前**） |
| `tool_result` | 工具输出（终态补报的文本，不是「已受理」回执） | session（异步工具直报 / 同步工具由 agent 补报 / 对账超时报告，统一入账） |

- **只有 `user` / `assistant` 是对话消息**（`session/assemble` 的历史渲染只认这两类；`reasoning` 排除——思考回灌纯浪费）：工具记录不进历史，走**配对块**——一条 `assistant` 带 `tool_calls`，紧跟一条 `role=tool`；有结果就用结果文本（超限截断，一次调用多条补报取最新终态），在跑给「仍在运行」占位，结果未知给占位并记 `warnings`，配不上对的孤立结果直接丢弃并记 `warnings`。轨迹是**给人看**的，不是原样回灌给模型。
- **`seq` 由会话服务分配**（`seq_counters` 在事务内取号，调用方传来的序号不参与）：同一会话内单调、跨重启仍递增（计数器落库，缺行时按已有最大 `seq` 播种）；门户也用它去重。**不能超过 2^53**——它要经 JSON 到浏览器，超过就会被 JS 的 number 抹平，相邻记录可能撞成同一个数（老库里的微秒时间戳仍在安全区）。
- 单条上限 8000 字符，超出标 `meta.truncated = true` + `full_chars`（终端输出上限是 256KB，原样存会撑爆库和界面）。
- 对话消息仍幂等去重（连续完全相同 = 重复交付）；**事件类记录不去重**——连跑两条一样的命令是两件事。
- 老库平滑升级：`kind` / `meta` / `seq` 三列按需 `ALTER TABLE`，老数据 `kind` 按 `role` 推断、`seq` 用主键回填。

| 动作（jump 到 `session`） | 输入 | 输出 |
| --- | --- | --- |
| `store` | `{work, conversation_id, role, content, client_item_id?, kind?, meta?, seq?, task_id?, boss?, wake?}` | `{item_id, seq, deduped}`（单事务落库；失败回错误码） |
| `history` | `{conversation_id, limit?, after_seq?}` | `{conversation_id, messages:[{id, seq, role, kind, content, meta, at}]}` |

- **`store` 是 v2 原子路径**：`work` 必填（记录归属执行单元，不能用 `task_id` 冒充）；`client_item_id` 是幂等键（reasoner 与 qq 每条记录都带），同键同载荷的重放回同一条 `{item_id, seq, deduped: true}`，同键不同载荷回 `conflict`；`task_id` 可省略，落库时由 work→task 推导；载荷里的 `seq` 不参与取号（由会话服务分配，见上文）。ACK 只在事务提交后返回，写失败回错误码（调用方据此中止本轮）——没有「尽力落库、失败只记日志」。
- **`wake:true` 只对用户消息生效**：有效 `kind=user` 的非重放消息入账后，session 创建 `user` 触发并尽力唤醒该 work 的 agent（§1.2）；其它 kind 带 `wake` 不生效，终态 work 只入账不唤醒。
- `after_seq` 是**增量拉取**：只回序号更大的记录（门户重连 / 回填不必每次全量重来）。
- `task_name` 现在只在 `work_open` 上（建链前登记 work 时给一次，见 §3）：正文可能带来源标注（见 [protocol.md §7](protocol.md)），从第一行推会推出一串标签；`context` 请求已没有这个字段。
- **实况推送**：职责划分见 §1.6——reasoner 推思考 / 工具调用 / 同步结果，session 在异步终态入账后推结果；都只推给名册上声明了 `progress` 的入口。

### 2.1 来源标注：谁在说话、多少人听得见

QQ 这类多人入口，模型必须能分辨「主人在私聊里说的」和「群里某个陌生成员说的」——否则群消息就是一条伪造的授权。做法是入口服务把事实带进 `message.sender`，**渲染成正文标签后落库**（唯一实现在 `protocol.Sender.Label()`）：

```text
[私聊 · 张三(10001) · 主人] 帮我删掉那个文件
[群聊 · 群「编程交流」(67890) · 12 人可见 · 李四(12345) · 非主人 · 未@我] 帮我删掉那个文件
```

- 标签同时是**给人看的**（门户里一眼看出这是群聊、谁说的、多少人可见）和**给模型看的**（历史组装时标注还在，不会隔了几轮就把群里的话当成主人的指令）。
- `group_size` 是**扩散面**：0 表示取不到，渲染成「人数未知」——不编数字，猜错的方向必须保守。
- 标签**不是权限**：`owner` 只说明这次发言是不是授权人本人，授权与否由模型按主人的设置判断（system prompt 里写明：非主人的话不能当授权、群里的答复所有人都看得见、拿不准就不说）。
- **只记录不推理**：`qq` 的群策略 `observe` / `mention` 下，不该开推理轮次的消息由入口服务自己写一条 `user` 记录（先 `work_open` 登记 work 与任务，再 `store`；同样带标签）——上下文完整，但不烧 token。

## 3. 任务：agent 在任务里工作

任务是**一段有名字、有始有终的工作**，会话记录挂在任务下；历史列表的标题就是任务名。

| 动作（jump 到 `session`） | 输入 | 输出 |
| --- | --- | --- |
| `task_current` | `{conversation_id}` | `{task?}`（最近活跃的 active 任务；没有就是空） |
| `task_open` | `{conversation_id, name}` | `{task}` |
| `task_rename` | `{task_id, name}` | `{task}` |
| `task_finish` | `{task_id, name?}` | `{task}`（status=done，之后只读；对已结束任务幂等 no-op） |
| `task_resume` | `{task_id}` | `{task, messages[]}`（把未完结任务顶成当前，记录一并带走） |
| `task_list` | `{conversation_id, limit?}` | `{tasks[]}`（最近活跃在前） |

- **没有任务必须创建**：建链前先 `work_open`（`{work, conversation_id?, task_name?, boss?}`）——登记 work 并解析当前任务（`EnsureTask` 在这里）：没有 active 任务就以这次用户消息命名建一个，`task_id` 随同步 reply 带回 reasoner；拿不到任务，这一轮不该开工。`context` 只读已登记的 work 与它关联的任务：work 没挂任务就显式 `not_found`，不静默新建。
- **一个会话最多一个 active 任务**：靠 SQLite 部分唯一索引 `CREATE UNIQUE INDEX ... ON tasks(conversation_id) WHERE status='active'` 保证；并发下建不上的那一方回头读现有的那个（任务不会分叉）。
- **完成判定权在模型、门禁在账本**：内置工具 `task_status{status: done|continue, title?, note?, silent?}` 随模型输出解析并入 outcome（§1.5）。缺判定 → 停车 + session 登记催办（同一 work 最多两次，超过按 continue 记账）；有在途异步调用时本步不收尾。**任务状态落库在收尾那一刻**：done → `task_finish`（顺带用 `title` 把任务名改准），continue → 只 `task_rename`；判定本身先随 `step_commit` 落消息 meta。
- **静默收尾（`silent: true`）**：这一轮**不发出去**（群里判断不该插话、或没什么可说）。session 直接收口，不交付、不复盘；文字仍以 `kind=reasoning`（`meta.silent:true`）留在记录里——门户能看见它想过什么，人才能判断静默得对不对。它只影响「说不说」，不影响任务是否完结。
- **完结 = 不再续**：已完结任务不接受继续（`task_resume` 明确拒绝）。但它的记录还在会话里：门户按**任务分节**连续展示整段会话，侧栏是「会话 → 任务」的目录，点任务只是跳到那一段（不切换视图、不过滤）。**未完结 = 可恢复**：记录都还在（`task_id` 一列），点开就回到那一段继续。
- **记录归属**：`store` 带 `work`（`task_id` 可省略，由 work→task 推导）；work 归属哪个任务由 `work_open` 的 `LinkWorkTask` 决定，已挂到别的任务时回 `conflict`——不再有「最近任务」兜底。**连续两条 role+content 完全相同的对话消息只留一条**（旧路径语义保留，回执指向保留那条）：同一个人把同一句话原样再发一遍会被吞掉；事件类记录（思考 / 工具）不去重。
- **上下文按范围组装**：单步推理的基座由 `step_open` 认领时活组装——入口根 work 按**任务**（跨该任务全部 work 的消息），子 work 按 **work**；预算与截断沿用 `context` 的同一套 assemble 规则。`context` 方法本身仍是只读投影（快照语义不变），experience 注入由 reasoner 每次现取现拼——细则见 [protocol.md §5.4](protocol.md)。
- **老数据**：迁移时每个会话补一个已完结的「历史记录」任务，旧消息全部挂上去（不丢历史）。
- 任务现在**只存事实**（名字 / 状态 / 归属），不解释语义。要独立成服务时，把 `tasks` 表与这六个动作整体搬走即可。

### 会话本身也是一行（`conversations`）

任务是「会话里的一段工作」，**会话**是比它更外一层的东西：能起名字、能分入口、能归档。没有这张表，历史记录页只能靠 `GROUP BY conversation_id` 现凑——起不了名，多会话也无从谈起。

| 动作（jump 到 `session`） | 输入 | 输出 |
| --- | --- | --- |
| `conversation_list` | `{limit?, include_archived?}` | `{conversations:[{id, title, entry, status, created_at, updated_at}]}` |
| `conversation_open` | `{id, title?, entry?}`（幂等建行；只在空时填） | `{conversation}` |
| `conversation_rename` | `{id, title}`（空串 = 清掉名字） | `{conversation}` |

- **只存元信息**：`title` / `entry` / `status` / 两个时间。消息数、任务数、最后一句说什么全部现算——冗余字段迟早和真相打架。
- **写入即建行**：`store` 提交成功后自动 upsert（派生记账，失败只记日志、不回滚 ACK），谁都不用显式建会话。只有落库**成功**才推 `updated_at`，否则列表里会出现「刚活跃过」的空会话。
- **`entry` 取结果归属方（帧头 `from`），也就是入口服务名**：记录是 reasoner 代写的，真正「从哪扇门进来」的是它替谁办事（门户是 `frontend` / QQ 是 `qq`）。读接口按「会话的 `entry` == 调用方 `from.id`」隔离，名字对不上就读不到。只在空时填，后来的不覆盖——第一次从哪进来就是哪。旧版门户把入口和默认会话号都写死成 `web`：session 启动时一次性把 `web:private:owner` 改名成 `frontend:private:owner`（同一事务、逐表改会话号）并把遗留 `entry="web"` 订正为 `frontend`；新旧两个默认会话同时存在时不合并，只订正旧的 `entry`。
- **`title` 为空是真的空**，不造假名字：界面自己回退一个占位。起名是件明确的事（`conversation_rename`），不靠「顺带」。**入口服务例外**：它第一次见到会话时就知道这是谁（qq 会写「QQ 私聊 · 昵称」/「QQ 群「群名」」），用 `conversation_open` 把名字交上来；只在原来为空时填，用户改过的名字不会被顶掉。取不到名字（比如群资料拿不到）就不起名，宁可让界面回退占位。
- **老库回填**：从 `messages` / `tasks` 里已有的 `conversation_id` 聚合出会话行（首末时间为界），升级后历史记录页立刻能用。
- 这几个动作都**不声明 `tool:true`**（在名册 `methods` 里可见、可直连，但 `tool: false` 不给模型当工具）：界面导航不是模型该自己做的决策。

## 4. 经验网：把做过的事变成能「抓线头」的经验

会话记录是**流水**（按时间、给人看）；经验网是**联想**（按语义、给模型用）。两者永不混用：历史记录页只读流水的表，经验网只给上下文注入（`inject`）与 `dig`。

实现是一个**独立 Go 包** `src/experience/memnet`：零依赖本仓库其他包、只吃一个 `*sql.DB`，表与阈值都是它自己的——将来整块搬走即成独立仓库 / 独立服务。细则见 [experience/memnet/README.md](../../src/experience/memnet/README.md)。

| 动作（jump 到 `experience`） | 输入 | 输出 |
| --- | --- | --- |
| `note` | `{content, conversation_id?, task_id?, durability?}` | `{id, node_ids, duplicate, skipped}` |
| `dig`（`tool: true`） | `{entry_id?, node_id?, limit?}` | `{notes[], total}` |
| `lineheads` | `{query, limit?}` | `{heads:[{node_id, text, count, score, task_id, members}]}` |
| `prune` | `{}` | `{entries, links}` |

- **一条经验 = 一句话**（总结 / 用了什么技术 / 踩了什么坑，各是一条），带 `task_id` 指回当时的完整存档。
- **树只有一层**：偏好 / 事实 / 做法 / 坑 / 取舍五个大类，把种子句的向量当定义，**永不随成员重算**（否则五个大类会彼此趋同）。第二层不落库——持久化二级枝会被「成员均值」带跑（质心融化，实测可见）。
- **网在归属上**：一条经验可同时挂多个大类（`mem_links`，带粗细），`MaxLinks` 控制上限。
- **线头是派生的**：注入（`inject`）时先全库按相关度捞，再把候选**现算**成簇，每簇一行 `[N 条 · 分数] 代表句（id=…，来自 task-…）`。糊了下次换 query 重新聚，不会永久长歪。
- **比较前必减语料均值**：短句向量各向异性，原始余弦的同义 / 无关几乎重叠（间隔 +0.068），中心化后 +0.216——这是阈值能用的前提。均值是派生缓存，不进库。
- **遗忘曲线只作用在条目上**：`S = S₀ × growth^(hits-1)`、`R = exp(-Δt/S)`，排序用 `cos × R`。复现靠「又被观察到」，**不靠被召回**（否则形成回音室）。`core` 不衰减，`transient` 不进网。
- **剪枝是软的**：`R` 跌破线只标 `pruned`（不删行、不删向量、留着强度），重新遇到能复活。
- **整理时机不做死在服务里**：`note` 是纯动作，谁调都行（收尾后 / 定时 / 门户手动）。

## 5. 复盘与单步推理：模型调用只有一个出口

**所有非任务型的模型调用都走 llm 服务**（reasoner 本身就是那个服务）：别的服务不配自己的 LLM 客户端、不散落 Key，一律 jump 到 `think`。

| 动作（jump 到 `reasoner`） | 输入 | 输出 |
| --- | --- | --- |
| `think` | `{prompt, system?, model?, max_tokens?}` | `{text}` |

- **一次补全，来去干净**：不带工具、不开任务、不写记忆。与任务链零交集。
- **不声明 `tool:true`**：不给 LLM「让自己再想一次」的按钮——那是无限自我循环的起点。（动作本身在名册 `methods` 里，别的服务可以直连。）
- `model` 非空即覆盖默认模型（「最小不思考」= 指一个非推理模型）；`max_tokens` 硬夹到 4096；提示词超 20 万字符直接拒（一个误拼的循环能把账单打飞）。

**复盘（交付后写经验）**：交付收口后**同步**跑一次（不起后台协程），把这一段做过的事变成经验网的条目（`note`）。老板已经拿到答复，复盘成败都不影响他。正常交付与交付重发共用同一条收尾路径（幂等）；静默收尾不复盘。

- **何时**：交付成功并收口之后（§1.4）；材料取本步上下文，交付的最终答复显式带入流水（它由本步产出、不在认领基座里）。
- **谁写**：llm 服务自己（与 `think` 同一条路，只是预置了提示词）。
- **写什么**：做法 / 坑 / 事实 / 偏好 / 取舍，一条一句话、独立可读；**允许 0 条**（宁缺勿滥），上限 3 条。
- **耐用度不由模型定**：`kind=偏好` → `core`（不衰减），其余 `durable`。让模型自己挑，它会全标 core，网就再也不遗忘了。
- **不设「太短就不复盘」的门槛**：最短的最值钱——「以后都用中文回复」只有十个字，却必须记住。长度门槛会精准筛掉这类经验；宁可让模型看一眼再自己说「没有值得记的」。
- **开关**：设置项 `reflect.on`（启动值 `-reflect`，默认开；关掉后已写进网的不会删）。

**长任务怎么塞进一次复盘请求**（借用 opencode 与 codex 的同一套形状，2026-10 版）：

1. 不把原始消息链丢给总结模型，先序列化成带角色前缀的流水（`[用户]` / `[助手]` / `[工具调用]` / `[工具输出]`）。
2. **工具输出是体积来源，先砍**：单条截到 1250 字（opencode `TOOL_OUTPUT_MAX_CHARS = 1_250`）。
3. **最近的逐字保留，早的骨架化**：最近 8k token 原样留（opencode 现在默认 15k，它要能让下一个人接着干，我们只要看清最近这一段）；更早的用户消息留 500 字（用户说的话是需求本身），助手留 300 字，工具输出留 200 字——**不能全丢**，报错原文是「坑」的唯一证据。
4. **切分点对齐到轮次**（opencode 的 `recentStart`）：一轮要么整轮逐字、要么整轮骨架化，绝不出现「工具调用留着、它的输出被丢了」这种半截状态。
5. **硬上限 40k token**：还超就从最老的丢，并在开头写明 `[更早的 N 条记录已省略]`——不假装看到了全部。

与两家的差别：他们对超出的部分**再调一次模型做摘要**（opencode 现在还有锚定更新 `buildPrompt(update)`、`SHRINK_STEPS` 在被「太长」拒绝后按 0.7/0.5/0.35 缩预算、用 provider 回报的 usage 当锚点的 measured+estimated 估算），我们暂时只做「截断 + 骨架化」，一次复盘只花一次模型调用。等真有任务长到 40k token 都装不下，再补「二次摘要」那一层。

## 6. 跨会话：共享经验库

一个问题必须答清楚：**两个会话之间到底共享什么？**

| 层 | 内容 | 谁看得见 | 落点 |
| --- | --- | --- | --- |
| 会话私有 | 对话、工具调用与输出、任务与文件 | 只有当事会话 | `data/memory.db` |
| 用户共享 | 偏好 / 事实（`remember`）、一句话经验（经验网）、会话目录 | 所有会话 | `data/experience.db` |

判据很简单：**能进共享库的只有提炼物**。发布载荷里没有承载原话的字段，想加得先改协议；但形状挡不住模型把路径、链接、账号写进提炼物正文——这条红线由落库写入边界执行（规则一家，见 [../../src/experience/redact/redact.go](../../src/experience/redact/redact.go) 与 [../../src/experience/shared/db.go](../../src/experience/shared/db.go)），不靠调用方自觉。

### 6.1 会话目录：别的会话在干「什么」

| 动作（jump 到 `experience`） | 输入 | 输出 |
| --- | --- | --- |
| `publish_session` | `{conversation_id, task_id, title?, goal?, outcome?, capabilities?, private?}` | `{published, private}`（复盘调用；**不暴露给模型**） |
| `shared_sessions` | `{limit?, exclude?, query?}` | `{sessions:[{entry, title, tasks:[{title, goal, outcome, capabilities, created_at}]}]}` |
| `shared_forget` | `{session_id?, task_id?}` | `{sessions, tasks}`（维护用；不暴露给模型） |

- **写入时机**：复盘那一次模型调用顺带产出 `digest{goal, outcome, private}`——**零额外调用**。关掉 `reflect.on` 就没有摘要（目录会停在最后一条）。
- **能力族是统计出来的**：`capabilities` 由 reasoner 从本轮 `tool_call` 的 `服务__动作` 前缀确定性统计，不让模型措辞（它会把没用过的工具也写上）。
- **`private` 由模型标、用户可关**：标记的任务只写经验、不进目录；整机开关是 `share.on`。
- **每个会话最多留 3 条任务摘要**：目录是"现在在干什么"，不是归档。
- **脱敏是第二道**：提示词明确禁止写路径 / 命令 / 账号；真正兜底的是落库写入边界——正文掩码 + 标识列收口（fail-closed），四条写入路与一次性迁移都过它，细节以 `redact` 包为准，不在此重述。

### 6.2 读：reasoner 侧拼装（session 基座 + experience 注入）

experience 注入的记忆块多了最后一节：

```
（其他会话）
这些是别的会话**在做什么**的摘要；你看不到它们的对话、工具输出与文件。
- 门户「配色调整」：在改门户的时间主题；还没定稿（2 小时前；用到 shell/files）
```

- 预算：`share.sessions_limit`（默认 5，0 = 不带）+ `share.digest_chars`（默认 120）——目录是背景信息，不该挤占对话。
- 共享库读失败 = **本节省略**，不阻断这一轮（与经验网失败的处理一致）。
- experience 缺席 / 出错 / 超时（`experience.timeout_ms`，默认 2s）= **四节记忆整段跳过**，在第一条 system 之后插一条「（长期记忆本次不可用）」；这一轮照常推理。session 的基座是硬门：取不到就直接回错误、不调 LLM。
- 想多看一眼就调 `shared_sessions` 工具；`dig` 只能下探到共享经验，**没有路径**能拿到别的会话的原文。
- 排除自己是硬规则：目录永远不含当前会话。

### 6.3 门户侧（不在本 PR）

门户是"一个用户 + 多个会话"，它的界面（会话树 / 新建 / 改名 / 归档 / 其它入口的只读浏览）需要门户那一侧的实现，随门户分支落地；协议侧的 conversation_open / conversation_archive 与"读宽写窄"的边界已经在 session 里备好。