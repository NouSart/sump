# 快速开始

> **读者**：想在本机把 SUMP 跑起来的人 ｜ **读完能做**：起全栈、登录门户、跑通测试 ｜ **最后校验**：2026-12-13

## 0. 先看要求

| 依赖 | 版本 | 用来干什么 | 缺了会怎样 |
|---|---|---|---|
| Windows + PowerShell | PowerShell 5.1 或 pwsh | 启动脚本、审批服务 | 起不来 |
| Go | 1.26+ | 全部后端服务 | 起不来 |
| Node | ≥ 22.18（推荐 24） | 门户前端 | 起不来（首次运行会自动 `npm install` + `npm run build`） |
| Python | ≥ 3.12 | embedding 服务 | 能起来，但语义召回退化为 bigram 兜底 |
| DeepSeek 密钥 | — | 真正调用模型 | 服务能起，对话没法真的推理 |

## 1. 一条命令起全栈

```powershell
git clone https://github.com/NouSart/sump.git
cd sump
.\scripts\run-local.ps1
```

- 首次运行会自动装前端依赖、建 Python venv，需要几分钟；之后是秒级
- 门户：<http://127.0.0.1:9501/>
- `Ctrl+C` 停止（脚本会清理全部子进程）
- 整栈 12 个 Go 服务进程（门户与 embedding 另计），启动顺序：settings-center → session / experience / embedding → images / files / qq → approval / batch / shell / timer / mcp → reasoner → frontend
- 数据落在 `data/`（`memory.db` 会话库 / `experience.db` 共享经验库 / `images.db` / `files.db` / `settings.json` / `images/` / `files/` / `models/`），不入库
- **升级前先自行复制一份 `memory.db`**：旧库里的长期记忆与经验网需要迁移进 `experience.db`，但拆分后**没有生产入口调用迁移**（`experience/shared.MigrateFrom` 只有实现与测试），见 [TODO.md](../TODO.md)「升级迁移入口」；不要直接删旧库

接真模型：

```powershell
$env:DEEPSEEK_API_KEY='sk-...'
.\scripts\run-local.ps1
```

### 1.1 引导、主人令牌与门户登录

首次运行 `run-local.ps1` 会自动跑一次设置中心的引导（`settings-center -bootstrap -data data -services … -portal qq,frontend`），在 `data/bootstrap/` 下生成：

| 文件 | 是什么 |
| --- | --- |
| `enrollment.json` | 服务名 → 注册令牌的 SHA-256 + 「是不是门户」（**不存明文**） |
| `<服务名>.token` | 该服务的注册令牌明文，启动时由 `-enroll` 读取 |
| `owner.token` | **主人令牌**明文：门户登录凭据 |

- **主人令牌文件**：`data/bootstrap/owner.token`（脚本启动时会打印它的绝对路径）。
- **门户登录**：打开 <http://127.0.0.1:9501/> → 未登录会被带到 `/login` → 把 `owner.token` 里的字符串粘进输入框提交。谁拿到这个文件谁就是这台机器的主人；它只在本机明文存放（目录 0700 / 文件 0600，Windows 上只能设只读位）。
- 只想本地调试、不登录：给门户传 `-owner-token ''` 显式关掉门禁（启动日志会警告，**不可对外暴露**）。
- **服务间连接认证默认 strict**：每个服务一把 `data/keys/<服务名>.key`（首次生成，之后复用），出站 hello 签名、入站用名册公钥验签，注册要带 `-enroll` 的令牌；`-auth-mode off` 只能显式打开、仅供本地调试。口径见 [concepts/protocol.md](concepts/protocol.md) §10。

**新增服务时怎么登记**：把它加进 `scripts/run-local.ps1` 的 `$serviceNames`（门户类服务同时加进 `$portalNames`），脚本下次启动会幂等补跑一次引导（已登记的名字与令牌保留，只补新的）。手工补登记等价于：

```powershell
src\settings-center\settings-center.exe -bootstrap -data data -services "session,experience,新服务名" -portal "frontend,qq"
```

带 `-portal` 时**必须以它为准**：没列进去的名字会被标成非门户，所以原有的门户名要一起写上。之后给新服务传 `-enroll data\bootstrap\<服务名>.token`（`-key` / `-auth-mode` 缺省即按严格口径）。接法细节见 [guides/add-a-service.md](guides/add-a-service.md)「让服务接入身份与能力」。

## 2. 端口一览

| 服务 | 默认地址 | 对应启动参数 |
|---|---|---|
| settings-center | 127.0.0.1:9000 | `-CenterAddr` |
| reasoner | 127.0.0.1:9101 | `-ReasonerAddr` |
| session | 127.0.0.1:9311 | 脚本内固定 |
| experience | 127.0.0.1:9312 | 脚本内固定 |
| qq | 127.0.0.1:9301 | `-QQAddr` |
| images | 127.0.0.1:9401 | `-ImageAddr` |
| frontend（门户） | 127.0.0.1:9501 | `-FrontendAddr` |
| embedding | 127.0.0.1:9601 | `-EmbeddingAddr` |
| shell | 127.0.0.1:9701 | `-ShellAddr` |
| timer | 127.0.0.1:9801 | `-TimerAddr` |
| files | 127.0.0.1:9802 | `-FilesAddr` |
| approval | 127.0.0.1:9901 | `-ApprovalAddr` |
| mcp（内部 WS） | 127.0.0.1:9902 | `-MCPAddr` |
| mcp（外部 HTTP） | 127.0.0.1:9903 | `-MCPHTTPAddr` |
| batch | 127.0.0.1:9951 | `-BatchAddr` |

改端口示例：

```powershell
.\scripts\run-local.ps1 -CenterAddr 127.0.0.1:9001 -FrontendAddr 127.0.0.1:9502
```

## 3. 跑测试

测试不依赖外网（LLM 用假客户端，真模型冒烟测试要显式开关）。

```powershell
# 单个模块（推荐先跑一遍确认环境正常）
cd src\protocol; go test ./... -count=1; cd ..\..

# 跨服务真进程端到端（约 20 秒）
cd testing\tests; go test ./... -count=1; cd ..\..

# 前端（类型检查 + 构建 + 测试）
cd src\frontend; npm install; npm test; cd ..\..

# embedding（Python）
cd src\embedding
python -m venv .venv
.\.venv\Scripts\python.exe -m pip install -e ".[onnx,dev]"
.\.venv\Scripts\python.exe -m pytest tests -q
cd ..\..
```

## 4. 长期运行

`run-local.ps1` 是前台开发脚本，`Ctrl+C` 就全停、日志只在控制台。要长期挂机用守护脚本：

```powershell
.\scripts\serve.ps1                  # 前台守护：日志落 logs\sump-<日期>.log，退出即退避重拉
.\scripts\serve.ps1 -Once            # 只跑一次（排查用）
.\scripts\serve.ps1 -InstallTask     # 注册登录自启（无管理员权限时自动回落到「启动文件夹」）
.\scripts\serve.ps1 -UninstallTask   # 取消自启
```

守护只负责「拉起来」和「记日志」：单个服务崩溃由服务骨架自己重连中心，整栈退出才由守护重拉。

## 5. 常见的三件事

**改完代码想整体换掉整栈**

```powershell
.\scripts\reload-sump.ps1 -DryRun    # 先看会杀掉哪些进程
.\scripts\reload-sump.ps1            # 按依赖逆序停干净，再重新拉起并等端口就绪
```

从 SUMP 自己的对话里（shell 服务）触发时必须加 `-Detach`，否则重载会在杀掉 `shell.exe` 的瞬间把发起命令一起带走。

**端口被占用**

脚本会直接报错并指出残留进程（常见是 `shell.exe` / `sump-approval.exe`）：先跑一次 `reload-sump.ps1`，或换端口。

**接 QQ / 接 MCP**

```powershell
.\scripts\run-local.ps1 -Owner <你的QQ> -NapCatURL ws://<napcat地址>:3000 -NapCatToken <token>
```

QQ 连不上会自动重试，不影响其余服务；不填 `-Owner` 则拒绝所有 QQ 私聊。

**群聊**默认 `-group-mode judge`：群消息全部进上下文（带来源标注：谁说的、群还是私聊、多少人可见、是否主人、是否被 @），说不说由智能体按你的设置判断；改成 `mention` 只在被 @ 时推理，`observe` 则群消息只记录不回应（这两种模式下不推理的消息仍会写进记忆）。

MCP 未设置入口 token 时会拒绝所有外部请求，配置方法见 [mcp/README.md](../src/mcp/README.md)。

## 6. 已知限制

上线前必须如实告知的限制清单在 [README.md](../README.md#已知限制上线时如实告知)，含「门户上传有 20 MiB 上限」「语义召回需要模型文件」「群聊的授权粒度只到策略档位」等。
