# SUMP

[![CI](https://github.com/NouSart/sump/actions/workflows/ci.yml/badge.svg)](https://github.com/NouSart/sump/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](./LICENSE)

**v0.0.1-beta.2** · Apache-2.0

SUMP 是一个 harness 级的 AI 架构，希望实现harness上的「涌现」，达成「自进化」

> **beta期 ——破坏性变更**

## 设计

**自由**： AI可“自由”修改自身逻辑。

**系统**： 实现工程可控，驾驭“不可控”的AI。

**无单点**： 没有总控，调度器。一切行为都是自发。

## 简述
### 网络服务化
一切皆服务

智能体循环体现在网络跳转中
### 记忆
目前方案暂为向量匹配
### 智能体循环
门户→模型→调用（仅发出调用指令，不等待，无阻塞）

该设计与**deepseek Super-Agent**思想相似
### 控制
由【设置中心】作为服务间的DNS和控制器，不参与调度或路由，仅做管理
### 兼容
已兼容MCP
## 设计方向
该项目分为了三个方向【系统】【网络】【测试】
### 整体目标
- 自进化
- 无阻塞
- 高并发
- 支持分布式
- 低门槛
### 网络
- 设计、调整各服务协同（协议）
- 设计、调整溯源方案
### 系统
- 设计、调整反馈路径
- 设计、调整协作架构
### 测试
- 校验、调整测试方案
- 校验、调整使用体验



## 完成度
### 已完成（基本符合设计）
- **门户对话**：回复按 Markdown 渲染，思考 / 终端命令 / 终端输出画成步骤时间线；侧栏是「会话 → 任务」目录；设置页按服务分页，每项按类型出控件
- **工具**：文件（含 Excel / Word / PPT / PDF 读写）、命令执行（危险命令默认拦住，等用户点头）、图片、定时、批处理、MCP 双向翻译
- **记忆**：会话记录（对话 + 过程轨迹）+ 长期记忆 + 经验网；语义召回，embedding 缺席时退化成 bigram
- **跨会话共享**：会话记录各自私有，跨会话只共享提炼物——偏好、一句话经验、以及「别的会话在做什么」的摘要
- **设置全链路**：普通项 / 秘密项（谁消费谁持有）/ 只读项，门户直接改，服务侧变化实时回传
- **身份与鉴权**：服务间连接认证（每服务一把 Ed25519 密钥、`hello` 验签，默认严格）+ 主人令牌登录门户 + 能力令牌（主人 / 群友不同能力，执行、写文件、改设置、裁决审批等高危动作按能力拒绝，拒绝时零副作用）

### 暂未完成（0%~30%）（2026-12-04 10:00）
- 多用户
- 多权限
- 链路追踪
- agent团队架构
- 外部用户测试
### 暂未完成（>=30%）（2026-12-04 10:00）
- 记忆架构更新
- 多API适配（目前仅测试deepseek）
- 协议调优

顺序和失败条件在 [docs/concepts/roadmap.md](./docs/concepts/roadmap.md)，待办只有 [TODO.md](./TODO.md) 一份。（将重构）

## 更多

| 我想…… | 去哪 |
| --- | --- |
| 先把它跑起来 | [docs/quickstart.md](./docs/quickstart.md)（一条命令起全栈，门户 <http://127.0.0.1:9501/>）；首次运行生成 `data/bootstrap/owner.token`，打开门户粘进去登录，细节见 quickstart §1.1 |
| 写一个自己的服务 | [docs/guides/add-a-service.md](./docs/guides/add-a-service.md) |
| 改协议 / 核心 | [docs/concepts/protocol.md](./docs/concepts/protocol.md) + [AGENTS.md](./AGENTS.md)（红线） |
| 理解它为什么长这样 | [docs/concepts/architecture.md](./docs/concepts/architecture.md) |
| 知道下一步做什么 | [docs/concepts/roadmap.md](./docs/concepts/roadmap.md) + [TODO.md](./TODO.md) |

全部文档见 [docs/index.md](./docs/index.md)。


## 已知限制

| # | 限制 | 影响 / 现状 |
| - | ---- | ----------- |
| 1 | 门户上传有上限，且只能是 JSON | 回形针可上传（图片进 `images`、其余进 `files`）；门户自己有一道 20 MiB 上限（`-upload-max-bytes` 可调），服务侧更宽（files 100 MiB / images 32 MiB）。请求体是 base64 的 JSON，所以 20 MiB 文件约 27 MiB 请求体 |
| 2 | 取二进制内容会把上下文撑大 | `files.fetch` 不暴露给模型；`images.fetch` 默认返回缩略图（长边 ≤ max_side，默认 768），要看细节用 `x1,y1,x2,y2` 取局部原图；原图只有服务间调用能拿 |
| 3 | 语义召回需要模型文件 | 没有模型文件时以 fake 后端启动，召回退化为 bigram |
| 4 | qq 入口需要外部 NapCat | 不起 NapCat 就只有门户一个入口 |
| 4.1 | 群聊的授权粒度只到「策略档位」 | 「非主人的话不能当授权」「群里拿不准就不说」靠 system prompt 与 `task_status.silent`，不是强制的权限检查 |
| 5 | 审批第二层只有「批准 / 拒绝」 | 解释与富通知未做；批准后 30 秒内必须执行 |
| 6 | 跨会话共享靠「复盘」撑着 | 别的会话只看到摘要，关掉 `reflect.on` 就没有新摘要 |
| 6.1 | 共享摘要可能带出不该带的东西 | 落库前过写入边界（形状掩码 + 标识列 fail-closed），拦的是形状不是语义；敏感内容请标 `private` |
| 7 | 审批档位对 PowerShell 不生效 | `auto_approve` 只在 bash 侧被读取 — [#31](https://github.com/NouSart/sump/issues/31) |
| 8 | 每条命令的审批解析约 276ms | 每次评估起一个 `pwsh` 子进程做 AST 解析，落在每条命令的必经路径上 — [#33](https://github.com/NouSart/sump/issues/33) |
| 9 | 门户终端不是 PTY | 能真执行命令、走同一套审批，但没有交互程序、没有 Ctrl+C、没有流式输出 |
| 10 | 门户里的附件只有缩略图与文本预览 | 不下载二进制原件，不能从这里回复到 QQ |
| 11 | 鉴权防「本机其它进程冒充服务」，不防同机管理员 | 签名密钥与主人令牌都是本机明文文件（`data/keys/`、`data/bootstrap/`，目录 0700 / 文件 0600，Windows 上只有只读位）：能读它们的人就是那些身份。内核、拒绝服务与「持有合法主人令牌的提示词注入」不在防护范围内（后者靠审批人工裁决兜底）。详见 [docs/concepts/protocol.md](docs/concepts/protocol.md) §10.4 |

## 目录结构

一级目录按「这批东西为什么存在」分，不按语言分：

```text
src/          要跑、要发布的东西
  ├─ 12 个 Go 服务进程（approval / batch / experience / files / images / mcp /
  │              qq / reasoner / session / settings-center / shell / timer）
  ├─ protocol/  service/        两个 Go 库（不是服务）
  ├─ l1check/                   独立只读 L1 事后核查库与命令（离线工具，不是服务）
  ├─ reportverify/              独立离线报告签名复核工具与命令（离线工具，不是服务）
  └─ frontend/  embedding/      门户（TS）与向量服务（Python），两条额外进程
testing/      只用来验证，不进发布物
  ├─ tests/                     跨服务真进程 e2e
  ├─ evals/                     评测器（含异变测试）
  └─ approval-integration/      审批与 shell 的集成测试
experiments/  探索性代码（judgeexp），随时可删
automation/   打包与发版（package.ps1：一条命令出 win-x64 zip）
scripts/      起停与体检脚本（run-local / reload-sump / serve / check-frontend）
docs/         文档
third_party/  第三方代码（附 LICENSE 与来源说明）
go.work       把 src/ 与 testing/ 下的 20 个模块串成一个工作区
```

`data/` 与 `logs/` 是运行期产物，不入库。

## 文档

| 文档 | 内容 |
| --- | --- |
| [docs/index.md](./docs/index.md) | 文档地图：我想做什么 → 读哪篇 |
| [docs/quickstart.md](./docs/quickstart.md) | 快速开始：依赖、一键启动、端口、测试、长期运行 |
| [docs/concepts/architecture.md](./docs/concepts/architecture.md) | 架构：服务清单、一次对话怎么流动、数据归属、刻意不做的事 |
| [docs/concepts/agent-loop.md](./docs/concepts/agent-loop.md) | 运行时语义：工具异步、会话记录、任务、经验网、复盘 |
| [docs/concepts/protocol.md](./docs/concepts/protocol.md) | 协议契约：独立性约束、生命周期、SPv2.1 帧、method 与暴露、异步补报 |
| [docs/concepts/roadmap.md](./docs/concepts/roadmap.md) | 路线与失败条件：三步走、现在在哪、什么情况下该停 |
| [docs/guides/add-a-service.md](./docs/guides/add-a-service.md) | 写一个服务：名片字段、设置项、测试要求 |
| [AGENTS.md](./AGENTS.md) | 给 AI 代理与新贡献者的红线与常用命令 |
| [CONTRIBUTING.md](./CONTRIBUTING.md) | 参与开发：环境、测试自检、提交流程、风格 |
| [TODO.md](./TODO.md) | 唯一待办源 |

## 历史

- 按批次的进度清单：[docs/archive/progress-log.md](./docs/archive/progress-log.md)
- v1 → v2 重构设计（原文归档）：[docs/archive/v1-to-v2.md](./docs/archive/v1-to-v2.md)
- MCP 验收快照（2026-10）：[docs/archive/mcp-acceptance-2026-10.md](./docs/archive/mcp-acceptance-2026-10.md)
- v1 源码与历史：[sump-v1](https://github.com/QAQ-awa-QAQ/sump-v1)

## 许可

[Apache-2.0](./LICENSE)。提交 PR 即表示同意以同一许可授权你的贡献（inbound = outbound，无需签 CLA）。