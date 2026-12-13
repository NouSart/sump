# 架构：为什么是「服务的互联网」

> **读者**：想理解这套设计为什么长成这样、而不是一个大单体的人 ｜ **读完能做**：判断一个改动是否在架构方向上、找到该改哪个服务 ｜ **最后校验**：2026-12-12

## 1. 一句话

SUMP 是「服务的互联网」：每个服务是独立进程、独立数据库、按地址可达的 WS 端点；**智能体循环不存在于任何服务内部**，而是会话账本逐次唤醒、在网络跳转中完成的一串单步推理。

## 2. 世界里只有两样基础设施

- **协议**（怎么说话）——见 [protocol.md](protocol.md)
- **设置中心**（谁在哪、有什么设置）——不是中央交换机，**不做流量中转**

除此之外没有任何特权服务：LLM 推理、记忆、图片、QQ / 门户接入、浏览器前端、工具、搜索、审批、智能家居……**全部是服务**，独立进程 / 独立库 / 可单独替换。

由此得到三条硬规则（正文见 [AGENTS.md](../../AGENTS.md)）：扩展不需要修改别人、唯一共享物是协议、能力可替换。

### 2.1 互联网类比

| 互联网 | SUMP |
| --- | --- |
| 网站 | 服务（独立进程 / 独立数据库 / 任意语言） |
| 网址 | 服务地址（`ws://host:port/spv2`） |
| 浏览器 + 网址栏 | LLM 服务发起的一次「访问」 |
| 网页间跳转 | 智能体循环的每一步 |
| 网民 | LLM 服务（决定下一个访问哪里） |

### 2.2 设置中心像 DNS，但不是交换机

- **注册**：服务自报位置（地址）、可设置项、功能简介、接受什么输入、有什么输出。
- **全局信息分发**：新服务注册时中心向所有服务推送**全量**名册（`roster` 事件）；服务也可随时 `roster` call 拉一次（推送丢失 / 服务重启后的自愈手段）。
- **设置与调度**：中心下发设置、改变各服务的行为——**业务调用不经中心中转**。
- **离线判定**：服务在名片里声明心跳间隔，中心超过 2× 未见即摘除并广播；退出前的 `bye` 立即摘除；心跳晚到可从墓碑复归。
- **错误上报**：服务经既有连接 `report`，中心记日志并交给 `OnReport` 挂点；上报方自己退避防刷（1s 起翻倍、封顶 30s），中心视为永远在线、不排队不回补。

## 3. 服务清单

| 服务 | 语言 | 一句话职责 |
| --- | --- | --- |
| settings-center | Go | 维护「服务名 → 名片」注册表；注册返回名册、新注册广播名册；保管设置并提供存取动作 |
| reasoner | Go | 无状态单步推理器：入口 `message` 只 `work_open` + `store`（带 `wake`）即返回；session 唤醒后经 `step_open` 认领触发、活组装会话基座，取 experience 注入块后本地拼装并**调一次模型**，`step_commit` 落账再派发工具 / 交付（收尾门禁保护）；工具结果由补报入账后唤醒下一步，结果 deliver 直达结果归属方（帧头 `from`） |
| session | Go | 会话消息的唯一保管者：`store` / `history` / `conversation_*` / `task_*` / `context`（最近历史 + 任务基座）与 work / 调用账本；会话库私有，读接口按会话 `entry` 归属鉴权 |
| experience | Go | 共享经验服务：长期记忆（`remember` / `forget`，语义召回 + bigram 兜底）、经验网（`note` / `dig` / `lineheads` / `prune`）、会话目录（`publish_session` / `shared_sessions`）与注入（`inject`）；不持有会话库 |
| images | Go | save（URL/base64 落盘）返回 id；fetch（id → base64） |
| files | Go | save / fetch / read（文本截断、xlsx 转 TSV、docx/pptx 提取正文）/ write（单元格级编辑）/ edit_word / edit_ppt |
| shell | Go | 受理即回执的命令执行（无队列，只有防爆熔断；超时终止 + 输出截断）；审批接缝（未接入 = 一律未通过）；结果由 `report_result` 补报 |
| approval | Go | 终端命令审批：PowerShell AST / POSIX 保守词法器 + 不可变规则快照 + 执行摘要绑定 + fail-closed；第二层用户裁决 |
| timer | Go | 计时器：受理「N 毫秒后唤醒我」（即时回执）→ 到点把 `report_result` 发回调用方；按调用方（帧头 `from`）分组推倒计时 |
| batch | Go | 批处理：一次声明 N 项工作 + 并发度 + 唤醒时机；暂停可恢复、停止是终态；目标动作须显式声明 `Batchable` |
| mcp | Go | 双向协议翻译：显式映射导出获准的原生能力、导入外部 MCP 工具；只登记自身，不自动传播下属能力 |
| qq | Go | 把私聊（仅主人）与群聊消息打成 `message`（**带来源标注**：谁说的 / 群还是私聊 / 多少人可见 / 是否主人 / 是否被 @）发给 reasoner；群聊策略 `group.mode`（观察 / 仅@ / 判断）；不该开推理的消息自己写进会话记录（session）；实现 deliver 回发（私聊与群聊） |
| frontend | TS | 用户交互门户（与 qq 同类）＋ 设置面板：提供 `deliver`（推给浏览器）、`report_result`（终端命令的结果）；自己跳 `message`（转给 reasoner）、`files.save` / `images.save`（用户上传的附件）、`shell.run`（终端命令，仍走审批）；浏览器 HTTP JSON + SSE；单用户 + Host/Origin 栅栏 |
| embedding | Python | 文本 → 向量（onnxruntime + tokenizers，CLS pooling + L2 归一）；动作 `embed`；fake 后端供测试与 CI |

三个 Go **库**（不是服务）：`src/protocol/`（跨服务业务载荷 DTO 与 codec）、`src/service/`（服务骨架：注册 / 心跳 / 名册 / 重连 / 告别 / 设置接收 / 原生 method 注册）、`src/spv2/`（SPv2.1 帧、卡片、校验与 WS client/server 参考实现）。`testing/tests/` 是跨服务真进程端到端，不属于任何服务。

现行记忆域：`session` 与 `experience` 是各自独立模块与进程、直接向设置中心注册；会话基座由 session 提供（`step_open` 回执），reasoner 取它与 experience 注入块后**在本地拼装**（experience 缺席 / 出错 / 超时按软降级跳过）。职责与边界见 [memory-target.md](memory-target.md)。

端口一览见 [../quickstart.md](../quickstart.md)。

## 4. 一次对话怎么流动

```text
门户/QQ ──message(call, from=自己)──▶ reasoner
reasoner ──work_open / store──▶ session   （登记 work、落消息；store 带 wake）
session ──resume──▶ reasoner               （账本唤醒：该 work 的下一步）
reasoner ──step_open──▶ session            （认领触发 + 活组装会话基座）
reasoner ──inject──▶ experience            （取长期记忆注入块；缺席即降级，不阻断）
reasoner ──step_commit──▶ session          （落账本步结果：调用账 / 交付意图 / 停车）
reasoner ──call──▶ 工具服务（shell / files / images / timer / batch / …）
工具服务 ──report_result──▶ session        （长耗时的都走异步补报，直报账本）
reasoner ──deliver──▶ from（结果归属方）   （终点直达，不沿链逆向回传）
```

三条容易记错的点：

- **结果归属不可丢**：SPv2 没有 `boss` 字段，结果归属就是帧头 `from`；入口服务必须把 `from` 设成自己，否则回答照样生成但**回不来**（reasoner 只按 `from` 交付）。
- **会话记录是真相**：`progress` 只是「别等最后才看见」，丢一条不影响历史。
- **发出即完**：一步 = 收到唤醒 → 认领 → 处理 → 发出下一跳 → 结束；本步不等工具结果，等结果发生在账本里。

运行时语义（工具异步、会话记录、任务、经验网、复盘）见 [agent-loop.md](agent-loop.md)。

```mermaid
flowchart LR
    B["结果归属方（帧头 from）"] -->|"message（from=自己）"| L["LLM 服务<br/>无状态单步推理"]
    L -->|"work_open / step_open / step_commit"| S["会话服务（账本）"]
    S -.->|"resume 唤醒下一步"| L
    L <-->|"工具调用（异步）+ 补报入账"| T[工具服务]
    L <-->|审批| P[审批服务]
    L -->|"结束：deliver 直达"| B
```

### 4.1 上下文获取：认领时活组装

LLM 服务不自己持有记忆——**每一步都由会话账本唤醒，认领时现取基座并本地拼装**：

- 收到入口 `message` 时先调 session `work_open`：把 work、会话号、任务名、入口服务（结果归属方）交过去，由会话服务解析或新建任务（`EnsureTask` 在 `src/session/work_open.go`，`context` 不再建任务）；再 `store` 落这条用户消息（带 `wake:true`），随即返回——入账后 session 建触发并唤醒该 work。
- 每一步：session 发 `resume`，reasoner 用 `step_open` 认领触发并拿到活组装的基座（入口根 work 按任务、子 work 按 work），再向 experience 取注入块——**基座与注入在 reasoner 侧拼装后调一次模型**；基座取不到直接回错误、不调 LLM，experience 缺席按软降级处理。
- 任务内的后续轮次同样由账本唤醒，每步重新认领、活组装（能看到最新事实），不沿用任何进程内上下文；agent 的消息注入同一进行中任务（`message` 的 agent 路径）。
- 结果归属：SPv2 没有 `boss` 字段，归属方就是帧头 `from`——入口服务把 `from` 设成自己，交付时 reasoner 沿它 deliver。

```mermaid
sequenceDiagram
    participant B as 结果归属方（帧头 from）
    participant L as LLM 服务
    participant M as 会话服务（session）
    participant X as 经验服务（experience）
    B->>L: message（from=归属方）
    L->>M: work_open（work + 会话 + 任务名）
    L->>M: store（wake:true）
    M-->>L: resume（账本唤醒下一步）
    L->>M: step_open（work + trigger）
    M->>L: reply(messages + task)（认领即活组装）
    L->>X: inject（work + 触发源）
    X->>L: reply(注入块)（缺席 = 降级，不阻断）
    Note over L: 本地拼装后调一次 LLM API
    L-->>B: （step_commit 落账后派发 / 交付；结束 deliver 直达）
```

### 4.2 图片链路（qq → images → llm）

- qq 收到图片：把 URL 交给 images 保存（`save` → `{id}`），`message` 携带图片 id。
- 调模型前：对**最近一条带图消息**的 id 逐个 `images.fetch_full`（原图 base64），组装为 OpenAI 多模态内容内联；更早的图片转文本占位 `[图片]`。模型自己查看图片时用的是 `images.fetch`（缩略图 / 矩形窗口），拿不到原图。
- images 独立库（SQLite 元数据 + 文件目录），单图上限 32MiB（对齐 DeepSeek 图片限制）。

### 4.3 文件链路（qq → files → llm 凭 id 自取）

- qq 收到文件：交给 files `save`，`message` 携带文件 id，并在文本里附加占位 `[文件: 名, id=...]`——占位必须带 id：文件不自动内联，是模型凭 id 自取。
- `read` 在名册 `methods` 里声明 `tool: true`，经名册自动成为 LLM 工具（`files__read`），**reasoner 零改动**（同 `remember` 先例）：文本类返回截断文本（`read_max_chars` 默认 4000，`truncated` 显式标记「没给全」；`next` 非 0 时带 `offset` 续读）；`.xlsx` 转 TSV、`.docx` 提取正文；二进制 / 旧版 Office 明确拒绝。
- `write` 单元格级编辑、`edit_word` / `edit_ppt` 纯文本替换，都就地修改库内**唯一权威副本**。
- **就地覆盖的取舍（明写在案）**：原字节不留（无副本、无版本、无回收站）——改文件是显式动作，留副本等于把 files 变成版本库，那是另一个服务的边界。代价说清楚：模型一次调用就能改掉主人的原文件且**不可回退**；要原件请在改动前 `fetch` 一份。
- **解压封顶（压缩炸弹防线）**：`.xlsx` / `.docx` 都是 zip，文件本体受 `max_mb` 管，但解压后的大小不受它管。两道防线：zip 目录实体大小预检 + 读取时 `io.LimitReader` 兜住「头部撒谎」的包；xlsx 侧把同一上限传给 excelize 的 `UnzipSizeLimit`。上限 256MiB。
- files 独立库（SQLite 元数据 + 文件目录），单文件上限默认 100MiB（`-max-mb` 可调）。

### 4.4 通信与性能约定

- 服务间 WS **按目标地址复用连接**：`src/service` 的出站连接池对同一目标只握手一次、后续调用复用，空闲到期（默认 60s）与名册变化时回收；只有「帧可证明未发出」的失败（拨号、hello 握手、取用已关闭连接）才自动重拨，帧写出后的失败如实报错、不自动重发。**按访问频率自适应连接时长（热保留 / 冷回落）与按服务下发连接时长设置项尚未实现**（见 [TODO.md](../../TODO.md)）。
- **流式直通**：LLM token 流从 reasoner 一路透传到 QQ / 浏览器，中间不攒批——**尚未实现**：当前 `ChatRequest` 没有 stream 字段，LLM 返回的是完整响应，SSE 只推 `deliver` / `progress` 这类整块事件。
- **并行工具**：单步内的多个工具调用并发执行 / 派发；结果各自入账，按调用行的唤醒策略进入下一步。

## 5. 数据归属

每个服务只读写**自己的**库与目录；跨服务的一切都走消息。派生数据（缓存 / 向量 / 索引）必须可丢弃、可重建——**权威数据只有一份**。

### 5.1 会话私有 vs 用户共享

session 与 experience 各自持有**一个库文件**，这条分界不是目录习惯，是隐私边界：

| 库 | 谁看得见 | 内容 |
| --- | --- | --- |
| `data/memory.db`（会话库） | **只有当事会话** | `conversations`、`messages`（对话与轨迹）、`tasks` |
| `data/experience.db`（共享库） | 所有会话（都是提炼物） | `memories`（偏好 / 事实）、经验网三表、`shared_sessions` / `shared_tasks`（会话目录） |

- 共享库里**没有承载原文的字段**：没有 `messages`、没有工具输出、没有文件字节。但形状只是第一道：提炼物由模型写，正文里夹路径 / 链接、标识列里带真实账号都实际发生过。红线现在由代码在每格落库前执行（四条写入路 + 标识列 fail-closed），规则的唯一之家是 [../../src/experience/redact/redact.go](../../src/experience/redact/redact.go) 与 [../../src/experience/shared/db.go](../../src/experience/shared/db.go) 的包头注释，这里不重述。
- 会话目录每条只有「在做什么 / 做到哪了 / 用过哪些能力」，每个会话最多留最近 3 条；任务可标 `private`（只写经验、不进目录）。
- 模型**没有任何动作**能读别的会话的记录（`history` / `task_*` 都不在名册 `methods` 的 `tool: true` 里）。
- **人**的界面（门户）能不能看别的入口的会话，是门户侧的事（见 [agent-loop.md](agent-loop.md) §6.3）；模型侧没有任何这类路径。
- 权威数据仍然只有一份：搬到共享库之后，旧表改名 `legacy_*` 留着字节，不再被读。

| 服务 | 落点 | 内容 |
| --- | --- | --- |
| session | `data/memory.db` | 会话库：`conversations`、`messages`、`tasks`、`works` / `calls` |
| experience | `data/experience.db` | 共享库：`memories`、经验网三表、`shared_sessions`、`shared_tasks` |
| images | `data/images.db` + `data/images/` | 元数据 + 图片文件 |
| files | `data/files.db` + `data/files/` | 元数据（含 `filename`）+ 文件 |
| settings-center | `data/settings.json` | 设置覆盖值（预设值由各服务声明，不落盘） |
| batch | `data/batch.db` | 任务与工作项（重启后能给出明确归宿） |
| 各服务 | `data/<名>-secret.json` | 秘密项的明文文件（目录 0700、文件 0600、原子替换） |

`data/` 不入库；删掉它等于清空记忆、文件与设置。

## 6. 与 v1 的关系

- 本仓库是 **v2 主线**，承载当前全部开发。
- **v1 已停止开发**：单进程 Python 单体，进程内共享状态 + 并发竞态严重；源码与版本历史归档在 [sump-v1](https://github.com/QAQ-awa-QAQ/sump-v1)。
- 重构的核心取舍：用「服务隔离 + 网络通信 + 无驻留循环」从根上消除共享状态问题——代价是每次跨服务交互都要过网络与序列化。
- 走过哪些弯路、当时怎么取舍的，见 [../archive/v1-to-v2.md](../archive/v1-to-v2.md)。

## 7. 这个架构刻意不做的事

- **不做中央调度**：中心只管名册与设置，不转发业务调用（否则它就是单点与新特权服务）。
- **不做进程内共享**：需要共享的东西要么进协议，要么归某一个服务所有。
- **不做"跨会话共享对话"**：跨会话共享的只有提炼物（偏好 / 一句话经验 / 会话摘要），原文永远留在当事会话里。
- **不做万能插件宿主**：一个能力 = 一个服务，语言自由，可被同名同语义的实现替换。
- **不提前做生态层**：服务市场、多租户属于后续阶段，见 [roadmap.md](roadmap.md)；服务间连接认证与能力令牌已经落地（见 [protocol.md §10](protocol.md)）。
