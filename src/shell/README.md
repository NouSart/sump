# shell：命令执行服务

> **读者**：要跑命令、或改执行护栏与审批接缝的人 ｜ **读完能做**：发起命令、读懂并行/串行归谁决定、知道护栏在哪 ｜ **最后校验**：2026-12-11

代客执行命令的“代理商”：谁下单执行谁，自己不设判断（判断外包给审批），**受理即回执**，结果另行补报。

```text
run 受理（立即回执 {item_id, phase:"queued"}）
  → 账本调用（帧头带 report_to）先补一条 accepted
  → 审批（接缝；未通过 → 补报 rejected，不执行）
  → 执行（立刻跑；只有"同时在跑已达上限"时才拒绝）
  → 补报 report_result（approved → done / failed / cancelled）
```

执行中的命令可被 owner 侧 `owner_control cancel` 终止（整棵进程树；5 秒有界确认，
确认不了回 `exec=unknown` + `reason=outcome_unknown`）；`pause` / `resume` 没有路径，回 `not_supported`。

端口默认 `:9701`；模块 `shell/`，入口 `shell/main.go`。

## 并行还是串行：这是调用方的决定

**服务不排队、不维护窗口、不做顺序承诺。** 并行还是串行由调用方表达：

```text
一次派发三条              → 三条并行
发一条、等它的补报、再发    → 串行
```

这不是"少做了一层"——这是**边界**。窗口/队列是调度概念，属于调用方；执行器的职责
只有"给我命令，我执行并回报"。

并行的控制点在调用方：**LLM 一次返回几个 tool_calls，就有几条并行**；上限由 reasoner 的
`tool.concurrency` 兜（默认 10，`-1` = 不限制）。想串行就一次派发一条、等补报回来再发下一条。
shell 不参与这个决定，也不承诺顺序。

曾经试过在 shell 里做"窗口"（窗口内串行、窗口间并行），结论是边界糊了：执行器开始替调用方
保管意图，还要维护一张随时可能过期的窗口表。删了。

留下唯一的闸是**防爆熔断**：同时在跑超过 `exec.max_running`（默认 64）→ **同步拒绝**，
错误里写明"在跑 N 条，上限 M"。绝不返回"已排队"这种要你干等的回执。

**同步拒绝 vs 补报拒绝**：请求本身不合法（命令为空、工作目录越界、名额已满）→ 同步 `{ok:false}`；
由不可控因素决定的（审批未通过、超时、shell 缺失）→ 受理后补报。

## 边界（护栏都在这一个服务里）

| 护栏 | 行为 | 设置键 |
| ---- | ---- | ---- |
| 工作目录 | 必须在**根目录内**（越界、不存在、不可访问 → 同步拒绝；软链先解析再判边界） | `exec.root` |
| 解释器 | 留空时按平台候选顺序探测（Windows：Git Bash → `bash` → `pwsh` → `powershell` → `cmd`；Linux/macOS：`bash` → `sh`）；显式设置优先。自定义 Approver 路径沿用同一套顺序 | `exec.shell` |
| 执行超时 | 超时终止**整棵进程树**（Windows：`taskkill /T /F`；Unix：杀进程组），补报 `timed_out` + 退出码 `-1`；**终止失败如实标注**（“进程可能仍在运行”+ 原因原文，不谎称已终止），并设 `WaitDelay=10s` 兜住管道被孙进程占住时的无限等待 | `exec.timeout_ms` |
| 输出上限 | 单流保前 N 字节，附“共多少字节”，**命令照常跑完**（不因截断中断）；上限**每次执行只读一次**（截断与补报文案同一口径，中途改设置不影响本次结果） | `exec.max_output_kb` |
| 并发 | 同时在跑的命令数上限；超了 → 立即拒绝（**不排队**） | `exec.max_running` |
| 审批 | 见下节；未接入 = 一律未通过。等待时长默认 60 秒（第二层要等用户在门户裁决，必须与 approval 的 `-review-ttl` 同值） | `approval.service` / `approval.timeout_ms` |

**同步拒绝 vs 补报拒绝**：请求本身不合法（命令为空、工作目录越界）→ 同步 `{ok:false}`；
由不可控因素决定的（审批未通过、队列满、超时、shell 缺失）→ 受理后补报。

## 审批接缝（本副本已接入 approval v1）

审批是 shell 自己的活儿，但“谁裁、按什么协议裁”由审批服务定义。代码里只剩**一个入口 + 一个出口**：

- 生产入口：[`remote_approval.go`](./server/remote_approval.go) 构造执行描述，调用 `approval_request`，核验裁决、摘要与有效期；
- 出口：裁决包进入 `data.approval`，原因、规则与未知结构进入补报 `text`。

`approval.service` 支持服务名；集成启动器设为 `approval`。解释器不指定，交给自动探测（见下）。留空仍 `FailClosed`，本次不执行。`Config.Approver` 保留为测试／自定义的显式注入接缝，会绕过远程审批，不应在生产中注入 allow-all。

命令超过 16 KiB、请求超过 64 KiB 或待审批任务达到 1024 条，会同步拒绝。审批通过后固定本次的解释器、目录、参数、环境、超时和输出上限，执行前复核；拿到裁决后迟迟未开始执行会因短期许可过期而拒绝。**许可期从拿到裁决的时刻起算**（30 秒）——第二层要等用户裁决，按发起时刻算会必然过期。完整范围见 [命令审批](../../docs/concepts/approval.md)。

**非 POSIX shell 方言（如 cmd / fish）照样审批。** 审批侧没有对应的自动分析器，engine 直接判 `review` → 挂起问用户。代价不是"丢审批"，而是"丢掉白名单直过"：每条命令都要在门户点一次。`capabilities` 返回的 `other_dialects: "review"` 就是这件事。

**POSIX shell（bash / sh / dash / zsh / ksh）例外：有内置只读白名单。** 它走一个纯 Go 的保守词法器（[`analysis/bash.go`](../approval/analysis/bash.go)），不起外部进程、也不要求机器上装着 bash：把命令切成 token，只要出现管道、重定向、命令替换、变量、通配、`~`、多语句或未闭合引号，就整条转人工；全部是字面量时才查白名单。

| 直过（只读） | 上限参数 | 备注 |
| ---- | ---- | ---- |
| `pwd` | 0 | |
| `ls` / `dir` | 8 | 含 `-la` 之类 |
| `cat` / `head` / `tail` / `wc` | 4 | |
| `grep` | 8 | |
| `echo` | 32 | 字面量 |
| `date` / `whoami` / `hostname` / `uname` / `df` / `du` / `ps` / `file` / `which` | 0–4 | 查询类 |
| `git` | 8 | **仅** `status` / `log` / `diff` / `show` / `blame` |

**刻意不收录**：`env` / `printenv`（会打出密钥）、`find`（`-delete` / `-exec`）、`xargs`、`sed` / `awk`（`-i` 直改文件）、`tee`、`dd`、以及一切写文件的命令。配置里的 `deny_commands` 仍然**先于**白名单生效（`rm` 是硬拒，不是转人工）。

白名单是系统知识，写在代码里而非策略文件：一份可编辑的策略不该决定"哪些命令可以不经人工"。

**路径边界**：白名单管"能做什么"（只读），路径边界管"能碰哪里"。

- 参数里像路径的部分（含分隔符、以 `/` 或 `.`/`..` 开头、`--opt=value` 的 value）解析成绝对路径后，必须仍在 `WorkDir` 之下；`..` 逃逸与越界绝对路径一律 `PATH_OUTSIDE` → 转人工。
- Git Bash 的 `/d/agent/x` 会按盘符转成 `D:\agent\x` 再判断；转不出来的（如 `/etc/passwd`）直接判越界。
- `*-secret.json`（服务自己落盘的密钥文件）即便在工作目录内也拒绝——那是凭证，不是工作数据。
- 不解析符号链接：能在工作目录里造软链的前提是先有写权限，而写操作一律要人工审批。

**解释器怎么选**：`exec.shell` 显式指定优先；留空则自动探测，顺序为
Git Bash 绝对路径 → `bash` → `pwsh` → `powershell` → `cmd`（Linux/macOS 为 `bash` → `sh`）。
清单里把 Git Bash 的绝对路径排在裸名 `bash` 之前，是因为 PATH 里的 `bash` 通常是
`C:\Windows\System32\bash.exe`——那是 WSL 启动器，Linux 文件系统、另一套工具链。

**审批与执行必须是同一个解释器**：`preparePlan` 与执行侧的 `commandLine` 共用同一次探测。
曾经两处各探测一次（审批只找 PowerShell、执行找 bash），会出现"审的和跑的不是一回事"；
`TestAutomaticApprovalShellMatchesExecution` 钉住这条不变量。

## 补报时序（`report_result`）

受理回执的 `phase` 与补报同一词汇（受理 = 第一个阶段 `queued`）；下表是补报用到的阶段：

| phase | 含义 | final |
| ---- | ---- | ---- |
| `accepted` | 已受理（只在帧头带 `report_to` 的账本调用上发，旧调用方不会收到） | 否 |
| `approved` | 审批通过，开始执行 | 否 |
| `rejected` | 未执行（审批未通过 / 名额已满 / 内部异常） | 是 |
| `done` | 执行结束（含超时：看 `timed_out` / `exit_code` / `error`——超时且终止失败时 `error` 写明原因） | 是 |
| `failed` | 没能跑起来 / 没能跑完（如解释器缺失、进程启动失败、取消后未能确认终止） | 是 |
| `cancelled` | 被 owner 侧 `owner_control cancel` 取消（审批阶段取消则未执行；执行中取消是进程已确认停下） | 是 |

**补报目标由帧头决定**（第三步 M1）：帧头带 `report_to`（调用账本派发的调用）→ 全部补报发给它，
帧头回传 `call_id`，载荷带 `report_id`（只生成一次、重试复用）与 `report_seq`（同一 `call_id` 内
从 1 单调，`accepted` 占 1）；帧头没有 `report_to`（网页终端这类直调）→ 不发 `accepted`，
补报照旧回发起跳转时的 `from`。**每次补报只发往一个目标，不双发。**
调用方离线时记日志并上报投递故障，不做持久队列。只有明确 ignored 的早到补报在 3 秒窗口内重试，网络错误不盲目重发。
`data` 字段带结构化结果（`command` / `work_dir` / `exit_code` / `stdout` / `stderr` / `stdout_bytes` / `stderr_bytes` / `timed_out` / `truncated` / `duration_ms` / `error`）。

## 派发幂等

帧头带 `idempotency_key` 的重复派发只受理一次：命令只执行一次，重复帧拿回**同一份受理回执**
（同句柄、同 `phase`）。`run` 在名片上声明 `idempotent: true` 与 `idempotency_ttl_ms`（1 小时），
重放由服务骨架统一接线的 SPv2 幂等缓存执行（键 = `from.kind + from.id + method + idempotency_key`，
见 [protocol.md §6](../../docs/concepts/protocol.md)）——shell 不再维护自己的缓存。
没带幂等键的帧（旧调用方）不走这层缓存。

## 入口能力要求

`run` 会在宿主上真的执行命令，因此要**持 `shell` 能力**（帧头 `cap` 带一枚验签通过、
未过期且 `caps` 含 `shell` 的能力令牌）。缺失或不足 → `permission_denied`，且发生在受理之前：
命令不执行、不占执行名额、不进控制面账本、不发任何补报（零副作用）。测试见
[`tests/capability_test.go`](./tests/capability_test.go)。

令牌的签发者必须是**调用方自己的连接身份**（入口服务替自己的主体调用时，`iss` 就是它的
连接身份）——shell 没有 work 账本，解析不出别的 work 入口服务，也不假装知道。
补报 (`report_result`) 与控制面（`owner_status` / `owner_control`，含取消）不要求能力：
它们是受理方与调用方账本之间的回执，仍按既有身份规则。`configure` 由服务骨架按 `admin`
能力保护，见骨架文档。

## 设置项一览

| 键 | 预设 | 说明 |
| ---- | ---- | ---- |
| `exec.root` | 进程当前目录（`run-local.ps1` 传仓库根） | 工作目录根 |
| `exec.shell` | 空（自动探测） | 指定解释器（需在 PATH 上可解析） |
| `exec.timeout_ms` | `300000` | 单条命令执行超时（≥1000） |
| `exec.max_output_kb` | `256` | 单流输出上限（KB，≥1） |
| `exec.max_running` | `64` | 同时在跑的命令数上限（≥1） |
| `approval.service` | 空；集成启动器设为 approval | 审批服务名，留空不执行 |
| `approval.timeout_ms` | `60000` | 等审批超时（≥1000；超时按未通过处理） |

## 测试

```powershell
cd shell; go test ./... -count=1
```

- 服务内（`shell/tests/`）：最小中心替身 + 真 shell 实例；**命令用真实子进程执行**——
  覆盖受理回执、fail-closed 拒绝（且确认真的没执行）、审批通过后的 `approved`/`done`、
  工作目录边界、**并发全跑起来 / 名额满即拒 / 等补报再发即串行**、超时终止、输出截断、设置项校验与“改完即生效”、
  **补报按帧头 `report_to` 路由（`accepted` 的 `report_seq=1`、终态 seq 更大、不双发）；
  无 `report_to` 时不发 `accepted` 且补报回原调用方；同一幂等键的重复派发只执行一次**。
- 文案分支由包内测试钉住（`shell/server/exec_test.go`）：超时终止与**终止失败**的文本不得互换
  （后者不能宣称“被终止”——这条路径在真实测试里难以稳定触发，字面直接断言）。
- 根 `tests/shell_e2e_test.go`：真进程跨服务——名册里的 `long_running` 声明、受理回执不等执行、
  补报回到调用方、越界同步拒绝。
- 说明：fail-closed 下真进程 e2e 不会执行任何命令（这是有意的）；执行路径由服务内测试（注入审批实现）覆盖。

## 不做/已定语义（本批）

- 后台任务托管（start / status / logs / kill）、输出有界引用（大输出留句柄按需取）、文件读写工具、
  命令白名单策略、用户审批 UI——前两项见 [TODO.md](../../TODO.md))；策略与 UI 归审批服务。
- **退出即走**：`Ctrl+C`/进程退出不终止在跑的命令（它们成为孤儿进程，仍会跑完）——
  已明确为有意选择（见退出日志里的“在跑 N 条”）；将来要不要“退出杀树”另行决策。
