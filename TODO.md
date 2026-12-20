# SUMP 待办

> **唯一的待办源**（别处只放链接）。序号只是编号，不代表先后顺序。
> 路线与失败条件见 [docs/concepts/roadmap.md](docs/concepts/roadmap.md)；已完成批次见 [docs/archive/progress-log.md](docs/archive/progress-log.md)。

## 产品与能力

- [ ] **前端** — 动效、视觉效果
- [ ] **桌面应用（.NET）** — 账密登录 + 验证 + 微信绑定 + 服务本地化
- [ ] **安卓应用 / 苹果应用 / Linux 应用** — 同上
- [ ] **公众号 / 小程序 / 微信 bot**
- [ ] **屏幕截图** — 可指定间隔、张数，连拍
- [ ] **指定窗口截图** — 可指定间隔、张数，连拍
- [ ] **拟人自动化**
- [ ] **search 服务**
- [ ] **skill 机制**
- [ ] **睡眠机制**（记忆巩固）
- [ ] **决策历史** — 谁在什么时候让智能体做了什么

## 安全与边界

- [ ] **安全边界** — 服务的出站白名单 / 外连审批
- [ ] **机密评分** — 决定内容能不能出网、能不能进模型
- [ ] **shell 调用强制中文解释** — 无中文解释不予批准；解释向用户展示
- [ ] **共享库里的仓库相对路径还没人管** — `data/experience.db` 现存 15 行含 `src/` `data/` `scripts/` `frontend/` 这类可定位到本仓库的相对路径（`memories` 5/6/8/9/10/11 + `mem_entries` 28/40/41/58/67/76/103/113/117，2026-11-07 复测，含 `data/qq-secret.json` 这种指向凭据文件的位置）；清洗前后都是 15 行，因为 `redact` 的路径规则只认带盘符与绝对前缀的形态、`audit` 四路探针也不看这一类，两把尺都不认这一形态（`-audit` 也不为它点火）。初版清单记成 12 行的漏因：扫描的前缀集合里没有 `frontend/`——`memories` 8/9 因同格还含 `scripts/`，在行级判定中照样命中，所以这个缺口只在「`frontend/` 是该行唯一相对路径」的行上暴露，正是 `mem_entries` 58/67/117。先定口径（相对路径算不算违例、整段遮还是只遮文件名、仓库内路径是否放行），再谈规则与测试；别顺手加正则——那等于把「宁可过掩」的偏置扩大到一个从没校准过的面。
- [ ] **`-audit` 的高熵串会报出 redact 洗不掉的形状** — 这类纯字母驼峰串是标识符不是凭据：都能在源码里 `git grep -F` 命中，而同格里那条 19 位串熵只有 3.83、本就没进探针（负对照，用包内 `entropyOf` 复算过，别把"看起来像"当成"报出来了"）。写入边界够不着：没有关键词上下文也没有分隔符特征，遮掉只会把提炼物读成乱码。2026-11-06 决定保留探针、记下本条；2026-11-07 起这些形状已逐处读过并登记成摘要白名单 [src/experience/audit/adjudicated.json](src/experience/audit/adjudicated.json)——具体是哪几格、几段、多长、熵多少**只记在那份文件里**（含理由），别在这里抄一遍。所以 `-audit` 的口径是「未裁定归零」而不是无条件 0；真要闭嘴的杠杆是给 `redact` 加值判别器，那需要新一轮全库校准。
- [ ] **`-audit` 在缺表的库上先报错，白名单那条路走不到** — `Scan` 对 scope 里每张表直接 `SELECT`，库里没有这张表就当场失败（2026-11-07 用一个只有无关表的库实测：`独立复检失败: 扫描 memories.content 失败: no such table: memories`，exit 1，且这是本批之前就有的行为）。于是「换一份库抄 key / 跑闸门」目前只在 schema 齐的库上成立，`RowSet` 的「表不存在返回 false 而不是报错」今天只有单元测试直接钉着、CLI 走不到。要真走通，得先决定 `Scan` 缺表时是跳过还是出声——那是改口径，单独定，别顺路改。
- [ ] **`RequireCap` 的账本裁定用 5 秒有界后台上下文** — `service.RequireCap(call, cap)` 的签名没有 `ctx`，`cap_verify` 那次调用用 `context.WithTimeout(context.Background(), 5s)` 派生（`src/service/capability.go` 的 `capVerifyTimeout`）。后果：调用方已断开时，工具仍可能等最多 5 秒才拒绝。要彻底对齐得把 `RequireCap` 改成收 `ctx`，shell / batch / mcp / files / approval 的调用点各加一个参数（第四步 D 收口 §7 第 1 条）。
- [ ] **令牌在有效期内被经手的已登记服务重放不在防护范围** — 能力令牌逐跳原样透传，协议没有吊销清单、也没有「这枚令牌只属于哪个主体 / 哪条连接」的绑定：拿到令牌的中间服务可以在 `exp` 前重放它，接收方只验签与能力名，看不出来。现状只能用短有效期缓解（门户 12 小时、qq 群友 1 小时）。要收口得设计吊销 + 主体绑定，属协议加法。威胁模型登记在 [docs/concepts/protocol.md §10.4](docs/concepts/protocol.md#104-威胁模型)。
- [ ] **两条 memory 用例以 `-auth-mode off` 起栈** — `testing/tests/memory_native_test.go` 的 `TestMemoryNativeSPv2` 与 `TestRememberRecallInjection`（`session_stack_test.go` 的 `startSessionStack` 里写死 `-auth-mode off`）验的是 method 行为与记忆注入，用的是「裸拨号 + 帧里自称 `from.id`」的旧身份模型。要升级到严格模式得整体迁到 `authHarness` 并重写身份断言（第四步 D 收口 §7 第 8 条）。
- [ ] **核心服务里残留的门户名硬编码** — 第 4 条防退化硬约束（[AGENTS.md](AGENTS.md)）的门禁 `testing/tests/hardcoded_service_names_test.go` 只冻结存量、不许新增。入口展示名已解耦（2026-12-13）：门户在自己注册的名片上声明 `title`（`frontend` = 门户、`qq` = QQ），session 的 `entryLabel` 与 experience 的同名函数只按入口服务名去名册里查这一次投影，查不到（名册里没有 / 名片没声明）就原样显示服务名——核心代码里一个门户名字面量都不剩。门禁存量只剩一处：`src/session/store/conversations.go` 的 `PortalEntry = "frontend"`。它**保留**的原因不是没空改，而是它的语义不是「给服务起名」：这是一次性迁移存量数据的**历史事实订正**（旧版门户把入口写死成 `web`，迁移把默认会话号与遗留 `entry="web"` 对齐到门户注册的服务名），历史事实里没有名片可查，从名册推不出来；要动它得先定「迁移常量改由配置驱动」的口径（属协议 / 配置面设计）。`entryLabel` 里另留一条 `shell → 终端`：它是通用入口类别、不是门户名（门禁也不认它），且 shell 注册后名片上的 `title` 优先。修好一处就删一条 `hardcodedLegacy` 登记（过期豁免会被门禁报红）。
- [ ] **OS 级执行边界** — 第四步出口标准明确不在本次范围：`shell` / 文件等高危动作仍靠能力令牌 + 审批裁决，而不是 OS 级权限组（独立用户 / 沙箱 / 文件系统白名单）。要做时先定支持的平台、隔离粒度与「拿不到隔离时 fail-closed 还是降级」，另立阶段评审。
- [ ] **evolver / builder 服务组** — 自进化闭环（隔离沙箱里写新服务、跑过门禁后注册上线 / 热替换）没有随四步重构引入：前置是 OS 级执行边界、可丢弃沙箱与可复现的门禁，缺一不可。另立阶段评审，当前不建空服务、不预声明 method。

## 部署与生态

- [ ] **分布式部署** — 跨机验证，「一天内接入」的前提
- [ ] **0 门槛部署**
- [ ] **自更新机制**
- [ ] **面向编码 agent 调试**
- [ ] **面向多模型优化**
- [ ] **前端构建在本机 Windows 沙箱工作树里卡在 esbuild 临时文件清理** — 2026-12-20 实测：在带沙箱 ACL 的 agent 工作树（文件继承 `Low Mandatory Level (NW)`）里，`npm run build` 的 `vite build` 阶段（`[vite:esbuild-transpile]`）稳定报 `remove C:\Users\admin\AppData\Local\Temp\esbuild-<hash>: Access is denied`。根因是工作树内的 `esbuild.exe` 以低完整性级别运行，而变换输入超过 1MB 时 Node 写入系统 TEMP 的临时文件为中等完整性，低完整性进程无法删除它；与依赖版本无关（升级前的 lock 同样失败，esbuild 0.27.7 也同样失败，别用 overrides / pin 掩盖）。属本机工作树环境问题、非本批依赖升级引入；CI（Linux）前端构建是权威闸门。本机验证可在工作树内建一个目录（如 `src/frontend/node_modules/.tmp-build-polish`）并把 `TEMP` / `TMP` 指向它后跑 `npm run build`（当日实测含 typecheck / build:server / vite build / stamp 整条通过）。重议触发：工作树 ACL / 沙箱不再压低完整性级别，或 esbuild 不再经 TEMP 传递大输入。

## 技术待决（从 SPEC / DESIGN 迁入，别丢）

- [ ] **`automation/`** — 已有 `package.ps1`（出一份 win-x64 构建包）；还差交叉编译（linux / darwin）、版本号与 CHANGELOG 生成、GitHub Release 上传
- [ ] **`deploy/`** — 部署物（systemd / Docker / 服务器脚本）；目录尚未建，等第一个部署目标确定
- [ ] **`examples/`** — 最小可跑服务，用来验证 roadmap 的「外部开发者一天内接入」；目录尚未建
- [ ] **连接时长自适应** — 连接已按目标地址复用（`src/service` 出站连接池：每目标最多 4 条、空闲 60s 到期回收、名册变化即回收，见 [protocol.md §3](docs/concepts/protocol.md)）；但「热保留 / 冷回落」的自适应阈值与公式仍未定，按服务下发连接时长设置项也未做（实现前不声明设置项）
- [ ] **连接池没有应用层保活** — 池内连接不发 ping、不设读截止：对端静默消失（没有 RST）时，复用到的半开连接要等调用方 ctx 超时才失败，目前只靠 60s 空闲回收兜底；SPv2 也没有 ping 帧，要补得先做协议加法
- [ ] **连接池按地址分键、不按调用方身份分键** — 出站池以目标地址为键，一条连接可被同一服务的多次调用共用。严格模式下每条连接以本服务名签名、对端要求帧的 `from.id` 等于这个连接身份，所以今天不会出现「一条连接替多个身份说话」；但池本身仍不认识身份，将来若要代表另一个身份出站（或要按身份隔离连接），仍得改成按身份分键。
- [ ] **链级失败** — 幂等键机制已落地（[spv2.md §9.1](docs/concepts/spv2.md)，`src/spv2` 按名片声明门控，`src/service` 骨架统一启用重放缓存），四个异步受理 method 已声明 `idempotent: true` + 保留时长（shell `run` / timer `sleep` / batch `run` / mcp 异步 import）；链级重试策略与失败上报结果归属方（降级回复）仍未定
- [ ] **门户「暂停 / 继续」未接线到协议** — 停手协议侧已就绪：reasoner `user_hold` 对 `paused_items` 逐个 `call_control{op:cancel}` 并把 work 推进 cancelled（`src/reasoner/server/hold.go`；用例 `server/hold_test.go`、`tests/async_hold_test.go`）；门户的「暂停 / 继续」仍是前端本地状态，没有调用 `user_hold`。接线属门户侧工作（M2 出口标准明确不扩 UI）。
- [ ] **token 级流式推送待重新设计** — 内存流式管道已随无状态化删除：`message` 的 `stream=true` 如实回 `not_supported`（`src/reasoner/server/native.go`），`src/reasoner/tests/stream_test.go` 暂跳过；llm 客户端的 `ChatStream` 能力保留。待按账本链路另行设计流式推送（M2 出口标准明确不在范围）。
- [ ] **reasoner 对 `images.fetch_full` 的硬编码待能力标签化** — `resolveImages` 写死动作名 `fetch_full` 取原图内联（`src/reasoner/server/infer.go`）：工具暴露与执行闸已不认识任何具体动作名，取图这一处仍认识。方向是由图片服务在名片上声明能力标签、reasoner 按标签选取图动作；口径未定前不改协议、不顺手抽象。
- [ ] **重试时上一轮失败原文落账但不回灌模型（有意为之）** — 失败原文以 `kind=reasoning` + `meta.step_failed` 落账（`stepFail`），retry 的受理与触发来自账本事实；但组装规则把 reasoning 一律排除在模型上下文外（`src/session/assemble`），重试那一步的模型看不到上一轮失败原文。**这是设计决定**：模型重新执行同一步即可，回灌失败原文纯浪费额度。若将来要求「模型必须看到上一轮失败」，需对 step_failed 记录例外回灌或经 retry 触发注入——属组装语义变更，单独裁定。
- [ ] **客户端侧的丢弃留痕** — 服务端四类入站丢弃已计数 + 落日志（`src/spv2/server.go` 的 `countDropped`）；`Client.readLoop` 遇到解不开的帧仍然直接关连接，调用方只拿到 `ErrConnClosed`，看不出"哪一帧被吃了"。补它要先给 Client 加日志落点（API 加法），未做
- [x] ~~**memory 域剩余**~~ — 已完成（2026-12-11）：memory 门面与 `src/memory` 整模块删除；session / experience 拆成独立 Go 模块与进程（各一条 `go.work` 登记、各自向设置中心注册），`-role` / `-peers` / `Standalone` 等过渡字段删除；`context` 由 session 提供，reasoner 取基座 + experience 注入后本地拼装并软降级。现状见 [docs/concepts/memory-target.md](docs/concepts/memory-target.md)。
- [ ] **记忆域遗留** — `inject.viewer` 仍是占位（读取侧可见性过滤未做，口径未定）；`consolidate` 不跨域读会话标题，`publish_session` 的标题由 reasoner 带上。不提前声明行为。
- [ ] **记忆缺席 / 失败** — 入口是硬门但不再静默：session 缺席 / 记账失败 / 取不到上下文基座时，入口立刻向调用方回明确错误，并把原因 deliver 给结果归属方（`src/reasoner/server/infer.go` 三处 + `notifyEntryFailure`），**不做自动重试**；experience 缺席 / 出错 / 超时已按软降级处理（跳过并标注「长期记忆本次不可用」）。session 侧的降级（离线记账 / 有界重试 / 冷却）策略仍未定。
- [ ] **长期记忆** — 自动提炼与巩固线（sleep）、去重 / 冲突
- [ ] **升级迁移入口** — `experience/shared.MigrateFrom` 有实现与测试（旧 `memory.db` 的长期记忆 / 经验网搬进共享库，旧表改名 `legacy_*`），但拆分后 `session/cmd/session` 与 `experience/cmd/experience` 都不调用它（原来的调用点在 `memory/main.go`）；旧库数据不会自动进 `experience.db`。先定由谁调用（启动时一次性 / 独立命令），未定前文档不承诺自动迁移。
- [ ] **错误上报** — 前端视图 / 落盘 / 富日志挂点；更多上报点
- [ ] **名册最终一致的调用窗口** — 根因：`register` 回执先于 roster 广播、各服务异步写本地名册，窗口期内 `Resolve` 报「未知目标服务」（诊断见 `reports/R-027-approval-flake-diagnosis.md`，实测 2/20 复现、与 CI 错误逐字相同）。测试侧已用「等发起方自己的名册」修掉偶发；**生产侧仍是 fail-visible 且无重试**：注册后立刻跨服务调用会失败。需决定：调用方有界重试 / 注册回执携带全量名册 / 连接后先 `hello`。
- [x] ~~**approval-integration 偶发失败**~~ — 已定位为上面的名册窗口并修测试侧（PR #117 首跑红、同提交 main push 绿、重跑绿的那次），不再靠重跑掩盖。
- [ ] **入站超限用例在 Windows 上偶发失败** — `src/service` 的 `TestMaxMessageBytesInboundReport/oversized` 在 Windows 上偶发失败，干净代码上重复跑 10 次也会失败 1 次（记录于 2026-12-10 的 `审计\26.12.10-22.05\执行记录\close-1.md` 与 `verify-1-1.md`；2026-12-11 第三步 M1 复测再现，`git stash` 后在干净 HEAD 上同样失败，见 `s3-m1.md`）；属既有的平台相关偶发，不是近期重构引入；根因未查，尚未修复。用例（`src/service/message_limit_test.go`）只看超限帧断开时的错误呈现形态：断言要 `spv2.ErrConnClosed`，偶发拿到 `wsasend: An existing connection was forcibly closed`，不涉及业务断言。
- [ ] **评测 · 真模型录制/回放** — `testing/evals/` 现在用剧本化假 LLM（`-record` / `-replay` 未实现），在它落地前评测结果**不能用来比较模型**（见 [evals/README.md](testing/evals/README.md)）
- [ ] **评测 · 沙箱** — `shell` 类任务现在在临时工作目录里跑真命令；`sandbox: true` 的任务在加载时被拒，尚未实现可丢弃环境
- [ ] **`src/protocol/` 是否对外发布版本**（当前是仓库内本地模块 `v0.0.0` + `replace`）
- [ ] **遗留业务 DTO 还没迁回所属服务** — `ShellRunPayload`、`TimerSleepPayload`、`FileSavePayload`、`ImageFetchPayload`、`Task` 等一批业务载荷仍留在 [src/protocol](src/protocol) 里，只因调用方与被调方共用了同一个 Go 结构体，已在导出清单里标为「遗留业务 DTO（待按服务解耦）」；解法是各调用方改成按线协议用本地最小结构体或 `map[string]any` 编解码，之后这批类型再迁回各自服务的 `payloads` 包。
- [ ] **qq** — 自主插话（巡检群里聊什么再决定开口）、群授权白名单（按群限制可做的动作 / 可外发的数据）、审批推送与数字裁决
- [ ] **门户附件的续读 UI** — 图片显示缩略图、文件显示首块文本（`/api/attachment` 已支持 offset/next）；界面上还没有"继续读下一块"的按钮
- [ ] **qq 只记录落库失败的展示面** — 失败现在有累计计数（日志）+ `report` 上报中心（`kind=store`），但门户里还没有健康面板展示它
- [ ] **图片** — 清理策略（保留期 / 容量）、去重、主动发表情包
- [ ] **文件** — 清理策略、去重、主动向用户发文件、PDF 复杂编辑（水印 / 合并 / 拆分 / 表单填充，`edit_pdf` 的 op 扩展）
- [ ] **文件 · 文档模型覆盖** — `outline` / `read_range` / `find` / `patch` / `verify` 当前只实现 `.docx`；`.pptx` / `.xlsx` / `.pdf` 的节点地址约定写在 `files/docmodel` 注释里但**未实现**，遇到非 docx 明确报错。`.docx` 正文与文本框 / 内容控件 / 修订插入容器里的段落已纳入同一投影；页眉 / 页脚 / 脚注 / 批注仍不在读取与编辑范围
- [ ] **文件 · 文本编码** — 文本类目前按 UTF-8 解码；GBK / UTF-16 / BOM 的自动探测与转码未做（部分字节会报非法 UTF-8，部分会带控制字符原样返回）
- [ ] **设置键命名统一** — `read_max_chars` 这类裸键 → `<域>.<名>`；改名是破坏性变更，须按命名基线登记
- [ ] **审批的解释与富通知** — 未实现；原先 `src/approval/review` 的四个占位接口已删（全仓零引用，属画出来的边界），要做时按真实需求重新设计
- [ ] **服务清单收尾** — tools 是否再拆

## v2 契约层未闭环（#116 移植后）

- [x] ~~**`context` 的 shared 目录未接**~~ — 实际已接：experience 的 inject 第四节 `Others` 由 `otherSessionLines` 读共享会话目录并渲染（`experience/inject.go:59`、`share.go:21-37`），reasoner 拼装上下文时注入；原条目陈旧（R-033-D1）。
- [ ] **`work_context_grants` 死表** — 只建表、无读写路径；已决定（R-031-D2=(a)）：等 spawn 同批做——S-001 §4.6 的 `context_grants[]` 是唯一写入口，spawn 未实现前不建死方法。
- [ ] **周期 call 对账 · 剩余** — 主体已落地（session 每 30s 只读对账：每 owner 100 条、owner 离线指数退避封顶 60s、`recovery_complete=false` 不判 orphaned、`created` 过期转 `unknown` + `reason=dispatch_unconfirmed`；指标 scanned / updated / owner_offline）。剩下：S-001 §3.5 的「优先 `exec=unknown` 与 ACK 丢失」没有排序（当前按 `created_at`）。
- [x] ~~**`calls.remote_item_id` 没有生产回填入口**~~ — 已完成（2026-12-11，第三步 M1）：工具直报的受理补报（`phase=accepted`）带 `item_id`，session 的 `report_result` 在同一入账事务里把它回填成 `calls.remote_item_id`（`src/session/store/record_v2.go` 的 `applyRemoteItem`，仅首次非空时写；用例见 `src/session/report_result_test.go` 与 `store_v2_test.go`）；对账与 `call_control` 从此有受理句柄可问。
- [ ] **owner「从未受理 → 安全关闭」· 暂缓（R-033-D3）** — 前置：owner 侧要能区分「从未受理 / 超出保留窗口已忘」（持久受理墓碑或显式 forgotten）；否则要么误关仍在远端跑的调用、要么对账永远收敛不了。现状保守：`recovery_complete=false` 不判 orphaned；完整后缺失只标 `unknown/orphaned`，不写 `cancelled`、不写 `remote_may_continue=false`。
- [x] ~~**图片索引**~~ — 已决定（R-031-D1=(a)）：图片字节与「首次内联」仍由 reasoner 的 `fetch_full` 负责，memory 不建 `image_index` / `image_note`。重议触发：memory 接管组装（P3）或需要跨服务图片索引时；届时先定「首次建行由谁取字节」。
- [x] ~~**`origin_session` 留空**~~ — 已按会话 ID 回填：`conversation_id` 是 memory 自己的不透明会话标识，resident 列表的消费者不需要路径脱敏（路径脱敏仍属 `experience`，session 不 import 它）。
- [ ] **两个版本闸门是 fail-closed** — 会话库 / 共享库 `user_version=0` 且已有表会拒绝启动（错误文案提示手动删 / 改名）；未提供自动迁移，也未提供 `-reset`。
- [ ] **名片门禁对「Schema / 动作名不在字面量里」的声明是 fail-open** — [methods_gate_test.go](testing/tests/methods_gate_test.go) 用源码 AST 核对每个 `Handle` / `HandleNative` 注册点的 `input` 非空，但 `hasNonEmptySchema` 把**非字面量**（`Input: someSchemaVar`、`Input: objectSchema(…)`）一律当成「已声明」：变量实际是 `nil` 或空对象时门禁不会红。同理 method 名用常量声明（`spv2.Method{Name: someConst}`）时扫描器解析不出名字，注册点在失败信息里只显示 `<未解析的名字>`，无法与任何声明配对。逐处读过今天所有 `Handle` / `HandleNative` 调用点：**没有服务这么写**（名字都是字符串字面量，Schema 都由包内 helper 返回），所以当前是靠写法习惯守住的口子。要真关上，得让门禁能求值（真起进程读 `hello` 卡逐条核对 Schema 非空）或把约束前移到注册 API；两条都要先定口径，别顺手加正则。

## 文档残差（P2 切换后）

- [x] ~~`protocol.StorePayload.task_name` 去留~~ — 已决定：**字段保留并标 deprecated，发送方停发**，任务名只走 `work_open`（`WorkOpenPayload.TaskName`）。不删字段：协议只增不改，删是未获批的破坏性变更。qq 的 `storeQuietly`（只记录路径）已停填；决定写进 [payloads.go](src/protocol/payloads.go) 字段注释，回归断言在 [group_test.go](src/qq/tests/group_test.go)（work_open 带人话任务名、store 不带）。
