# 记忆域：session 与 experience

> **读者**：改会话记录、长期记忆、上下文拼装与记忆域鉴权的人 ｜ **读完能做**：判断一份数据 / 一个动作该归 session 还是 experience，知道拼装与降级发生在哪 ｜ **状态**：有效（与实现一致） ｜ **最后校验**：2026-12-12

记忆域由**两个独立服务**组成，没有门面、没有拼装服务：`session` 管会话私有数据并提供上下文基座，`experience` 管跨会话的共享经验并提供注入块，`reasoner` 在自己的进程里把两者拼成上下文。

```text
settings-center
  ▲   ▲
  │   └────────────── experience.exe（共享经验库 data/experience.db）
  │                        ▲ inject
  └─────────────────── session.exe（会话私有库 data/memory.db）
                           ▲ context
                       reasoner ── 本地拼装（基座 + 四节记忆）──▶ LLM
```

两个服务各自向设置中心注册、各自拥有自己的库与进程；同伴地址一律取自名册。`go.work` 里它们是两条独立模块登记。

## 1. 职责与边界

| 服务 | 拥有什么 | 不做什么 |
| --- | --- | --- |
| `session` | 会话私有库：`conversations` / `messages` / `tasks` / `works` / `work_participants` / `work_messages` / `calls` / `call_controls` / `context_snapshots` / `trigger_states` / `store_receipts` / `report_receipts` / `seq_counters` / `memory_staging`；`store` / `history` / `conversation_*` / `task_*` / `work_*` / `call_*` / `context` / `trigger_complete` 等入口 | 不存长期记忆与经验网，不 import experience 的任何实现 |
| `experience` | 共享经验库：`memories`、经验网（`mem_nodes` / `mem_entries` / `mem_links`）、会话目录（`shared_sessions` / `shared_tasks` / `shared_meta`）；`remember` / `forget` / `consolidate` / `note` / `dig` / `lineheads` / `prune` / `publish_session` / `shared_sessions` / `shared_forget` / `inject` | 不存对话原文、任务、work、整理池；不 import session 的任何实现 |
| `reasoner` | 无持久数据；单步上下文随认领组装、用完即释放（不驻留进程内状态） | 不读写任一记忆库；只经 SPv2 取数并在本地拼装 |

- 跨域只有 SPv2 协议：整理池（`memory_staging`）在 session，experience 的 `consolidate` 通过 `session.staged_pending` / `staged_mark` / `staged_retry` 读写，不直接打开会话库。
- 没有跨库事务：跨服务失败用明确错误码与幂等入口表达。
- 派生数据（向量、线头簇、语料均值）可丢弃、可重建；权威数据只有一份。

## 2. 上下文拼装与降级（reasoner 侧）

入口 `message` 到达后：

1. `session.work_open`：登记 work（会话号、任务名、入口服务）并解析当前任务；
2. `session.store`：落下这条用户消息（带 `wake:true`），由会话服务建触发并**唤醒**该 work；
3. `session.step_open`：认领触发并按范围**活组装**会话基座（`messages` / `task` / `work`，入口根 work 按任务、子 work 按 work；不落快照）；
4. `experience.inject`：带 `viewer`（结果归属方）/ `origin`（会话号）/ `query`（基座最后一条 user 消息）取四节记忆（核心 / 相关 / 线头 / 其他会话）；
5. 本地拼装：四节记忆插到第一条 system 之后，调一次 LLM。

失败语义是两侧不同的，别混：

| 依赖 | 语义 | 表现 |
| --- | --- | --- |
| `session` | **硬依赖** | 取不到基座就回错误、不调 LLM，并把失败原因 deliver 给结果归属方 |
| `experience` | **软依赖** | 名册里没有 / 调用出错 / 超过 `experience.timeout_ms`（默认 2s）→ 四节整段跳过，在第一条 system 之后插「（长期记忆本次不可用）」；这一轮照常推理 |

`context` 的快照只冻结基座（messages / task / work），不冻结 experience——记忆每次现取现拼；主链单步在 `step_open` 认领时活组装、不落快照。任务内的后续轮次由账本逐次唤醒，每步重新认领、活组装。

## 3. 鉴权口径

`session` 的读接口与管理接口都做归属校验；拒绝必须零副作用（不落消息、不建任务、不改会话行、不产快照）：

- **work 归属**：载荷里指定了目标 work 的入口（`store` v2 / `context` / `trigger_complete` / `call_open`）要求帧头 `work` 等于载荷 `work`，且身份属于该 work；`call_control` / `call_status` 按目标 call 的 work 归属判定，work 行缺失时 fail-closed。
- **会话入口归属**：`history` / `task_*` / `conversation_*` 按会话的 `entry` 隔离——带 work 的调用方只能访问该 work 绑定的会话与任务，门户只能读写自己入口的会话。
- **匿名拒绝**：帧头 `from.id` 为空一律 `permission_denied`，先于查库与 authority（匿名不能探测 work 是否存在）。错误文案不回显目标 work 的 owner / agent / entry。
- `entry` 取结果归属方（帧头 `from`），也就是入口服务名；门户的默认会话是 `frontend:private:owner`，旧版写死的 `web:private:owner` 由 session 启动时一次性改名并订正 `entry`。

`experience` 的 `inject.viewer` 目前只是占位，读取侧可见性过滤尚未实现（见 §5）。

## 4. 存储：文件名不变

- 会话库仍是 `data/memory.db`，共享经验库仍是 `data/experience.db`——拆分改的是归属与进程，不是文件身份；升级不清库、不换名。
- 旧库里的长期记忆与经验网有一次性迁移实现（`experience/shared` 的 `MigrateFrom`：搬进共享库后旧表改名 `legacy_*`、保留字节），但**当前没有生产入口调用它**——升级前先自行备份 `memory.db`，见 [TODO.md](../../TODO.md)「升级迁移入口」。
- `data/` 不入库；删掉它等于清空会话、经验、文件与设置。

## 5. 遗留与未做

- **读取侧可见性过滤**：`inject.viewer` 已随请求传下去，但 experience 还没按 viewer 过滤条目（当前按旧行为返回）。口径与实现都未定，不在此声明行为。
- **整理摘要的会话标题**：experience 不跨域读会话标题，`publish_session` 的标题由 reasoner 在复盘时带上。
- **遗留业务 DTO**：`ShellRunPayload`、`TimerSleepPayload`、`FileSavePayload`、`ImageFetchPayload`、`Task` 等仍留在 `src/protocol`（调用方与被调方共用同一结构体），待按服务解耦，见 [TODO.md](../../TODO.md)「遗留业务 DTO 还没迁回所属服务」。
- 源码里个别注释仍写着旧结构（例如 experience 包注释里的「门面」字样），属注释残留；行为以上文与代码声明为准。

## 6. 设置与发现

- `session` 与 `experience` 各自向 settings-center 注册并声明本域设置键：session 声明 `context.history_limit` 与只读 `db`；experience 声明 `context.core_limit` / `context.core_max_chars` / `context.rel_limit` / `context.rel_max_chars` / `context.embedding` / `share.sessions_limit` / `share.digest_chars` 与只读 `shared_db`。reasoner 侧的 `session` / `experience` / `experience.timeout_ms` 是它自己的目标与超时设置。
- 没有 `-role`、静态 `-peers` 或独立模式：两个 exe 都是普通服务，同伴地址取自名册。`session` 保留 `-shared-db` 参数只为兼容旧启动脚本，它不打开共享库。
- 中心只维护名册与设置，不转发记忆调用。
