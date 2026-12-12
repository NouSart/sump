# reasoner 服务

> **读者**：改单步推理、工具派发、任务判定的人 ｜ **读完能做**：知道一轮推理从哪进、结果从哪出、状态落在哪 ｜ **状态**：有效 ｜ **最后校验**：2026-12-11

**单步推理器**：没有常驻循环，一次只决定「下一步做什么」。用户消息进来后先把上下文托管给 session，
收到入口 `message` 先同步向 session 取会话基座（`context`）、向 experience 取经验注入（`inject`）并本地拼装，拿到才开黑板调模型；工具调用即时回执、结果注入黑板再唤醒下一轮。

## 职责

- 把名册 `methods` 里 `tool: true` 的 method 映射成 LLM 工具（唯一暴露判据）；工具的
  `Parameters` 就是该 method 声明的 `input` JSON Schema（深拷贝，空 Schema 回退通用对象并计数）。
  名册条目没有 `methods` 就没有可暴露的工具（没有第二份能力清单可回退）。本服务的提供动作由已注册 method 声明
  （`src/reasoner/server/native.go` 是唯一声明）。
- 收尾门禁：交付前必须 `task_status` 判定；还有工具在跑 / 快照过期 → 拒绝收尾。
- 判定在**收尾那一刻**落库（`done` → `task_finish`，否则 `task_rename`）——提前落库会让下半程的工作
  挂在一个「已完成」的任务里。
- 交付到结果归属方（`deliver`，帧头 `from`）；交付失败记日志并停住；后台复盘写经验网（`reflect.on`）。

## 端口

默认 `127.0.0.1:9101`（`scripts/run-local.ps1` 的 `-ReasonerAddr`）。

## 动作

| 动作 | 输入 | 输出 | 说明 |
| --- | --- | --- | --- |
| `message` | `{text, conversation?, sender?, images?, files?, notes?, stream?}` | `{status: accepted}`（`stream=true` 时同一条 call 回 stream 帧） | 统一入口：human（owner）/ 入口 service（带 sender，代理人类）/ agent；入口路径同步取 `context` 后才开黑板 |
| `report_result` | 补报载荷 | 回执 | 入站：异步工具的结果回灌（进名册，但不是模型工具） |
| `resume` | `{work, trigger, report}` | `{status}`（`accepted` / `buffered` / `duplicate` / `ignored`） | 入站：session 补报入账后的账本唤醒（只认会话服务来源、不写账本，不是模型工具） |
| `user_hold` | `{conversation_id, hold?, paused_items?, notes?}` | `{status, level}` | 入站：入口服务的停手 / 继续控制面（不是模型工具） |
| `think` | `{prompt, system?, model?, max_tokens?}` | `{text}` | 一次补全：不带工具、不开任务；所有非任务型模型调用的统一出口 |
| `retry` | `{conversation_id}` | `{retried, conversation_id}` | 门户专用：对上一轮失败、任务还开着的会话再跑一轮 |
| `echo` / `debug_call` | 任意 | 原样 / 目标响应 | 调试与测试（不暴露给模型） |

## 设置项

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `llm.base` / `llm.model` | `https://api.deepseek.com` / `deepseek-flash` | 模型端点与名字 |
| `llm.key` | 空 | **秘密项**：值只在本服务手里 |
| `tool.notify_mode` | `each` | 工具结果逐条唤醒 / `batch` 攒批 |
| `tool.concurrency` | 10 | 单会话并发工具上限（-1 = 不限） |
| `tool.timeout_ms` | 60000 | 单次工具超时 |
| `experience.timeout_ms` | 2000 | 单次 experience 注入超时；超时按软降级跳过（不阻断本轮） |
| `reflect.on` / `share.on` | `true` | 交付后复盘写经验；把摘要发布到跨会话目录 |
| `session` / `experience` / `images` | 服务名 | 会话与经验目标、取图目标 |
| `name` / `addr` / `center` | 启动参数 | 只读项 |

## 数据

**进程内**（不落盘，任务结束即释放）：黑板 `board[cid] = taskState`（消息链、在途工具、`gen`/`seen` 水位、
判定状态）；工具并发信号量、停手状态、入口记录。

持久状态全在 session（会话记录 / 任务 / work 账本）与 experience（长期记忆 / 经验网）。**重启即丢在跑的轮次**是设计要求：链上没有长挂起的进程。

## 依赖

| 目标 | 动作 | 什么时候 |
| --- | --- | --- |
| `session` | `work_open` / `context` / `store` / `task_finish` / `task_rename` / `call_*` | 入口取会话基座、记录轨迹、判定落库、调用账本 |
| `experience` | `inject` / `note` / `publish_session` | 取长期记忆注入块、复盘写经验网 |
| `images` | `fetch_full` | 最近一条带图消息内联给模型 |
| 结果归属方（帧头 `from`） | `deliver` | 收尾 |
| 名册里的任意服务 | 该服务 `tool: true` 的动作 | 模型决定调用时 |

## 怎么测

```powershell
cd reasoner; go test ./... -count=1
```

- `src/reasoner/server/task_test.go`：`task_status` 判定（done / continue / 非法值 / 已关闭任务 / 标题截断）。
- `src/reasoner/server/board_close_test.go`：收尾门禁四个分支（在跑工具 → 拒绝且停车；快照过期 → 拒绝不停车；
  没判定 → 催两次；没任务 → 不设门禁）。
- `src/reasoner/tests/attribution_test.go`：来源标注进正文 / 落库 / 模型上下文，任务名不带标签；静默三路。
- `src/reasoner/tests/judge_commit_test.go`：判定只在收尾落库（被判废的 done 不落库）。
- 其余：`src/reasoner/tests/async*`（异步受理与补报）、`src/reasoner/tests/chain_test.go`（多轮推进）、`src/reasoner/tests/round_failure_test.go`（失败与重试）。
