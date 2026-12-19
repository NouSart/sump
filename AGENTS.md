# AGENTS.md

> 给在本仓库工作的 AI 代理（以及想快速对齐的人）。
> **读者**：AI 代理 / 新贡献者 ｜ **读完能做**：知道什么绝对不能碰、命令怎么跑、去哪查细节 ｜ **最后校验**：2026-12-13

## 这是什么

SUMP 是「服务的互联网」式智能体系统：每个能力是一个**独立进程 + 独立数据库 + 按地址可达的 WS 服务**，智能体循环不存在于任何服务内部，而是会话账本逐次唤醒、在网络跳转中完成的一串单步推理。定位与路线见 [docs/concepts/architecture.md](docs/concepts/architecture.md)。

## 三条硬规则（架构红线）

1. **扩展不需要修改任何其他服务**：新增或替换服务，不得要求改动别人。
2. **唯一共享物是协议**：不共享进程内状态；不 import 其他服务的包；不直接读写其他服务的库或文件。
3. **能力可替换**：只要服务名与动作语义一致，任何语言都能顶替。

> 判断一个改动是否合规的最快问法：**它需要别的服务配合修改吗？** 需要，就是设计走偏了。

## 五条防退化硬约束（每条都有门禁）

1. **禁止「改设计迁就 Bug」**：代码与核心架构三原则（无单点、循环在网络跳转而不在进程内存、只共享线协议）冲突时，必须提报或重构代码，**严禁改写 [docs/concepts/](docs/concepts/) 去合理化临时妥协**。门禁：`testing/tests/docs_test.go` 的 `TestDocsIndependenceConstraints`——`docs/concepts/protocol.md` §1 四条约束的关键表述不许删，且不得出现「例外 / 临时妥协 / 过渡期」这类开脱措辞。
2. **禁止在 `reasoner` 存放跨轮次内存状态**：`reasoner` 进程重启不得导致在途工具结果丢失或任务中断；凡依赖进程内存 `map` 维系上下文或回调路由的设计一律视为架构违规。门禁：`src/reasoner/server/stateless_gate_test.go` 的 `TestServerStatelessStructure`（类型上不得有 map / chan / 指向含 map 结构体的指针字段）；端到端：`testing/tests/stateless_loop_acceptance_test.go` 的 `TestS4RestartResumesInflight` / `TestS4CrossInstanceRelay` / `TestS4DuplicateWakeExecutesOnce` / `TestS4ExactlyOneDelivery` / `TestS4ExecTimeoutClosesTask`。
3. **禁止引入流量中转网关与暗门接口**：任何服务不得做纯业务流量转发（如曾经的 `facade`）；所有跨服务调用的方法必须在 `spv2.Card` 中公开声明 Schema，严禁向白名单添加未声明方法。门禁：`testing/tests/methods_gate_test.go` 的 `TestRegisteredMethodsDeclareSchema` 与 `TestNoFacadeOrMemoryService`（`src/` 下不得再有 memory / facade 服务模块，名片也不得用这两个名字）。
4. **禁止在通用服务中硬编码特定服务名**：`reasoner` / `session` 等核心节点的源码中不得出现具体门户名（如 `"frontend"`、`"qq"`）或具体工具的专有字段分支，一律通过协议能力标签或帧头引用解耦。门禁：`testing/tests/hardcoded_service_names_test.go` 的 `TestNoHardcodedServiceNamesInCore`（只看非测试源码的字符串字面量；存量残留登记在 [TODO.md](TODO.md)「核心服务里残留的门户名硬编码」，只许减少）。
5. **非核心依赖必须可降级**：长期经验、辅助检索等旁路服务离线或超时时，主链路必须能自动降级继续运行，严禁写成同步硬阻断。门禁：`testing/tests/degrade_e2e_test.go` 的 `TestExperienceAbsentSoftDegradeE2E`（旁路缺席 → 软降级继续）与 `TestSessionAbsentHardFailE2E`（核心缺席 → 显式失败，不挂起）；评测 `nodep` 任务集（`testing/evals/runner/nodep_integration_test.go`）用「不起 session」跑最真实的依赖缺席。

## 不可违反的技术约定

- 只有一种线协议：SPv2.1 帧（`v: "spv2.1"`，`type` = `call` / `reply` / `event` / `stream`）；所有服务只暴露 `/spv2`。**method 只增不改**，删改 = 破坏性变更。
- **未知帧字段必须忽略**；**未知 method 的 `call` 必须回错误 `reply`**（`status=error`、`code=not_found`），不得静默丢弃。
- 工具暴露必须显式：`methods` 里 `tool: true` 才给模型看；管理 / 调试 method 不暴露。
- 结果归属 = 帧头 `from`（SPv2 没有 `boss` 字段），逐跳自定、**不可丢失**；入口服务必须把 `from` 设成自己。严格模式下 `from.id` 以验签得到的连接身份为准，自称不一致的帧被拒。
- 长耗时 method 走 method 上的 `long_running: true` + 受理回执 + `report_result` 补报，不让调用方等。
- 派生数据（缓存 / 向量 / 索引）必须可丢弃、可重建；权威数据只有一份。
- **会话库私有、共享库只放提炼物**：`data/memory.db`（对话 / 任务）只有当事会话能读；跨会话共享的库（`data/experience.db`）**不得**出现原文、工具输出、可定位到本机或本仓库的路径、账号或凭据——靠表结构和载荷保证（写入边界强制脱敏 + 标识列 fail-closed 收口 + 独立复检），不靠调用方自觉。未覆盖的形态与存量残余记在 [TODO.md](TODO.md)「共享库里的仓库相对路径还没人管」，读到那句别说"已经保证完了"。
- 测试不得依赖外网：用假 LLM / 假对端；真模型只在显式开关下跑。
- 新 method 要有测试（含错误路径）；不允许为了变绿而改弱测试。

细节：[docs/concepts/protocol.md](docs/concepts/protocol.md)（契约）、[docs/concepts/spv2.md](docs/concepts/spv2.md)（线格式 spec）、[docs/guides/add-a-service.md](docs/guides/add-a-service.md)（写服务）、[docs/concepts/agent-loop.md](docs/concepts/agent-loop.md)（运行时语义）。

## 常用命令

```powershell
.\scripts\run-local.ps1                 # 起全栈（门户 http://127.0.0.1:9501/）
.\scripts\reload-sump.ps1 -DryRun       # 改完代码：先看会杀掉谁，再去掉 -DryRun 重载
cd src/<模块>; go test ./... -count=1       # 单模块测试
cd testing/tests; go test ./... -count=1        # 跨服务真进程端到端（约 20 秒）
gofmt -l (git ls-files '*.go')                              # 提交前必须无输出
```

改动 `frontend` 另跑 `cd src/frontend; npm test`；改动 `embedding` 另跑 `cd src/embedding; .\.venv\Scripts\python.exe -m pytest tests -q`。完整环境要求与自检清单见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 改代码的规矩

- 小步提交：一个提交只做一件事；信息用「类型: 中文描述」（`feat:` / `fix:` / `docs:` / `refactor:` / `test:` / `chore:`）。
- 协议变更（`src/protocol/`）、新 method、新帧类型：**先商量再动手**，且只做加法。
- 不顺手重构：改动范围收敛在目标内；发现无关问题提 issue，别顺路改。
- Go 以 `gofmt` 为准；注释与文档用中文；错误信息指明对象、可读。
- **不留临时代码与临时补丁**：决策一次做对；确需分步完成时，中间状态不进主线。发现自己在写「过渡期」「临时」「先这样」「以后再改」之类的东西，停下来把决策做完整。
- **代码尽量不写注释**：能从命名、结构看懂的，不写注释；需要解释的背景、取舍与口径写进文档（见「改文档的规矩」），代码里只保留非写不可的说明（例如反直觉的约束、外部规定的格式）。注释不再被用来解释一段代码为什么暂时存在。

## 改文档的规矩

- **一个事实只有一个家**：写在这里就别在别处复制，别处只放链接。
- **承诺必须有测试或验收脚本**，否则只能写进 [TODO.md](TODO.md)。
- 不建空文档；没有实现就不写「怎么做」，只写「未做」。
- 文档地图见 [docs/index.md](docs/index.md)。
