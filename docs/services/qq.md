# qq 服务

> **读者**：接 QQ 入口、调群聊策略、排查「消息没回」的人 ｜ **读完能做**：知道私聊 / 群聊各自怎么走、来源标注与令牌怎么发 ｜ **状态**：有效 ｜ **最后校验**：2026-12-13

把 QQ 消息变成任务链的入口，也是链终点：回答最终从它发回 QQ。**只连主人的私聊**，群聊则按策略把
**每个人的**消息都送进上下文并标清「谁说的、在哪说的、多少人看得见」。

## 职责

- 私聊只认主人（`owner`），其余礼貌拒绝且不触发任务。
- 群聊任何人都能进来：入口只负责把事实标清楚（`protocol.Sender` → `Label()`），说不说、能不能外发由模型判断。
- 群消息三档策略：`observe` 只记录 / `mention` 仅被 @ 才推理 / `judge`（默认）每条都进上下文。
- 首次见到会话时给会话起一个人话标题（`conversation_open`），失败不重试、不挡消息。
- 实现 `deliver`：把任务结果发回原会话（私聊用 `user_id`、群聊用 `group_id`）。

## 身份与能力令牌

qq 是 QQ 消息这条链的入口，也是「谁在说话」的签发者（细节见 [src/qq/README.md](../../src/qq/README.md)）：

| 发言者 | `role` | 能力 | 有效期 |
| --- | --- | --- | --- |
| 主人（私聊唯一用户；群里 QQ 号等于 `owner` 设置） | `owner` | `shell`、`files.write`、`admin`、`approve`、`session.read`、`session.write` | 12 小时 |
| 群友（非主人） | `guest` | **空**（`"caps":[]`） | 1 小时 |

- 令牌用 qq 自己的签名密钥签发（与 hello 同一把，来自骨架 `PrivateKeySeed()`），`iss` = 本服务名、`sub` = QQ 号；同一发言者在有效期内复用同一枚（进程内小缓存，上限 256 条，过期前 1 分钟重签）。令牌不进日志。
- 随帧携带：`reasoner.message`、`session.work_open` / `store`、`images.save`、`files.save`。qq 自己发起的调用**不带**令牌（会话起名 `conversation_open`、交付归属校验 `work_get`），它们按连接身份授权。
- 群友令牌能力为空，所以需要 `shell` / `files.write` / `admin` / `approve` 的动作会被对端如实拒绝：群友的附件保存会失败（日志记「保存文件失败」、正文退化为 `[文件]` 占位），这是协议层降权的预期结果，qq 不替群友升权。
- 启动参数：`-key`（签名密钥，缺省 `data/keys/qq.key`）、`-enroll`（注册令牌 `data/bootstrap/qq.token`）、`-auth-mode strict|off`（缺省 strict；`off` 仅供本地调试）。
- 名片声明 `capabilities: ["portal"]`（引导时用 `-portal` 登记），才被允许替自己的主体签发令牌。

## 端口

默认 `127.0.0.1:9301`（`scripts/run-local.ps1` 的 `-QQAddr`）。另外**主动**连 NapCat 的正向 WS
（`napcat.url`，默认 `ws://127.0.0.1:3000`），连不上会一直重试，不影响别的服务。

## 动作

| 动作 | 输入 | 输出 |
| --- | --- | --- |
| `deliver` | `{text, conversation_id}` | `{}`（已发回 QQ） |

入口侧（QQ → 链）不是动作，是内部流程：`message` 发给 reasoner（带 `sender` 标注，QQ 是人类的代理入口）。

## 设置项

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `owner` | 空 | 主人 QQ 号；空 = 谁的私聊都不理 |
| `napcat.url` | `ws://127.0.0.1:3000` | NapCat 正向 WS 地址（热改即重连） |
| `napcat.token` | 空 | 访问令牌（**秘密项**：值只在本服务手里，中心不回显） |
| `group.mode` | `judge` | 群聊策略：观察 / 仅@ / 判断 |
| `reasoner` / `images` / `files` / `session` | 各自服务名 | 消息交给谁推理、附件存哪、只记录时写进哪个会话服务 |
| `name` / `addr` / `center` | 启动参数 | 只读项 |

## 数据

- **不落盘**：会话记录在 session，图片在 images，文件在 files。
- 秘密文件（`-secret`，默认 `data/qq-secret.json`）只存 `napcat.token`。
- 进程内缓存：群资料（群名 / 人数）10 分钟、取不到时短缓存 1 分钟；已起过名的会话（每进程一次）。

## 依赖

| 目标 | 动作 | 什么时候 |
| --- | --- | --- |
| `napcat`（外部网关） | `send_msg` / `get_group_info` | 回消息、取群资料 |
| `images` | `save` | 消息里带图 |
| `files` | `save` | 消息里带文件 |
| `reasoner` | `message` | 该推理的消息（等受理回执） |
| `session` | `work_open` / `store` / `conversation_open` / `work_get` | 被策略拦下的消息（只记录）、给会话起名、交付归属校验 |

## 怎么测

```powershell
cd qq; go test ./... -count=1
```

- `src/qq/tests/group_test.go`：来源标注字段、三档策略、群 `deliver`、群资料缓存、自己消息不回灌。
- `src/qq/tests/titles_test.go`：会话标题（群名 / 昵称兜底 / 群名未知不起名 / 只起一次 / 失败不重试 / 不挡消息）。
- `src/qq/tests/quiet_store_test.go`：只记录落库失败要有信号（累计计数 + `report`）。
- 跨服务真进程链路见根目录 `src/qq/tests/qq_e2e_test.go`、`src/qq/tests/qq_group_e2e_test.go`、`src/qq/tests/file_e2e_test.go`。

## 已知限制

群聊授权只到「策略档位」，没有按群的授权白名单——见 [README 限制 4.1](../../README.md#已知限制上线时如实告知)。
