# settings-center 服务

> **读者**：想知道「服务怎么被发现、设置怎么下发、谁能注册与改设置」的人 ｜ **读完能做**：知道名册谁维护、设置项从哪来、引导材料与准入在哪 ｜ **状态**：有效 ｜ **最后校验**：2026-12-13

**中心**：名册（DNS 式发现）+ 设置项登记与下发 + 服务健康（心跳扫描）。它不转发业务流量——
各服务拿到地址后**直连**，中心只当地址簿。

## 职责

- 收注册（`register`）与心跳，维护全量名册。每条连接独立接收名册，写入期间有多次变更时只保留最新的待发快照，接收端允许版本跳号。这种合并只适用于全量名册，设置变更事件逐条发送。
- 向已有连接投递名册后，中心给注册者回复完整快照。新连接如有更新，等回执写完后再推送较新版本。注册回执只确认中心已经登记。其他服务可能尚未应用这版名册，严格模式下仍会拒绝无法核验的连接。中心不等待全体接收端确认，也不代替调用方重试业务。
- 汇总每个服务自报的设置项（含秘密项的「有没有值」，**值永不上线**），接受改 / 重置并下发。
- 按 `sweep_ms` 扫描心跳。名片未声明周期时用 `heartbeat_fallback_ms`。距末次有效心跳超过两个周期即摘除并广播。在第三个周期结束前，仍连通的原注册连接可凭心跳恢复。达到第三个周期后只接受重新注册，扫描时关闭过期连接。
- `bye` 只归当前注册连接所有。主动告别立即终止恢复资格。重连后，旧连接的心跳和告别都不会改变新注册。超时摘除后再告别不会重复增加名册版本。
- 收 `report`（服务自报的异常，例如跳转未送达）。

## 端口

默认 `127.0.0.1:9000`（`scripts/run-local.ps1` 的 `-CenterAddr`）。所有服务都连它，**先起它**。

## 启动参数

| 参数 | 缺省 | 语义 |
| --- | --- | --- |
| `-data <目录>` | `data` | 引导材料在 `<目录>/bootstrap/`，签名密钥在 `<目录>/keys/settings-center.key` |
| `-bootstrap` | 关 | 只生成引导材料（幂等、不启动服务）后退出 |
| `-services <逗号分隔>` | 空 | 引导时登记的服务名（已登记的名字与令牌保留，只追加新的） |
| `-portal <逗号分隔>` | 空 | 引导时登记为门户的服务名。显式传入即以它为准（未列出的名字标为非门户）；不传则沿用清单里已有的标记 |
| `-auth-mode strict\|off` | `strict` | 注册鉴权：strict 校验注册令牌 + 本次连接的 hello 签名绑定；`off` 仅供本地调试（启动日志会警告） |
| `-key <文件>` | `data/keys/settings-center.key` | 中心自己的 Ed25519 签名密钥（出站 hello 签名，也是管理令牌的公钥来源）；`-` = 只放内存 |

引导材料：`bootstrap/enrollment.json`（服务名 → 注册令牌的 SHA-256 + 是否门户，**不存明文**）、`bootstrap/<服务名>.token`（注册令牌明文）、`bootstrap/owner.token`（主人令牌）。目录 0700 / 文件 0600，Windows 上只能设只读位。完整规则见 [protocol.md §10](../concepts/protocol.md#10-鉴权连接身份与能力令牌)。

## 身份与准入

- **注册**：strict 下必须带登记过的注册令牌（明文 SHA-256 与清单值常量时间比较），且名册外的名字要用**注册载荷里的 `pubkey`** 验过本次连接的 `hello.auth` 签名——`call.Peer()`、帧 `from.id`、注册名三者必须相等。任何拒绝都发生在名册与设置声明的改动之前。
- **门户标签**：只有引导清单里标为门户的名字，才能在名片上声明 `capabilities: ["portal"]`；非门户声明一律 `permission_denied`（名册与 revision 不变）。反向不强制：门户可以放弃标签。
- **管理面**：`set_setting` / `reset_setting` 要求调用方持 `admin` 能力（中心自己的密钥签发的管理凭据也算），拒绝发生在解码、落盘、广播与下发之前；读接口（`list_settings` / `roster` / `ping` / `register` …）不要求。
- 中心出站（下发 `configure`）的 hello 用自身密钥签名：strict 服务据此验签，strict 中心 ↔ strict 服务才认证得起来。

## 动作

| 动作 | 输入 | 输出 |
| --- | --- | --- |
| `ping` | — | `pong`（连通性测试） |
| `roster` | — | 最新全量服务清单（`{services, revision}`） |
| `report` | `{kind?, message}` | 回执（中心记日志并交给消费挂点） |

骨架注册的通用设置动作也由它应答：`list_settings` / `set_setting` / `reset_setting` / `report_setting` /
`configure`（`configure` 是中心 → 服务的下发方向）。

> 中心**不走** `service` 骨架的 `Handle`，自己实现动作分发（`srv.Handle("ping", …)` 这种 mux 式注册）——
> 每个注册的 method 同样要有 `spv2.Method` 声明与非空 `input` Schema，由 `testing/tests/methods_gate_test.go`
> 静态核对（声明在 `selfMethods()` 里，与 `hello` 卡是同一份）。

## 设置项

| 键 | 默认 | 说明 |
| --- | --- | --- |
| `sweep_ms` | 5000 | 离线扫描间隔（毫秒） |
| `heartbeat_fallback_ms` | 15000 | 未声明心跳的服务判离线时的兜底间隔 |
| `addr` / `settings` | 启动参数 | 只读项：监听地址、设置清单路径 |

## 数据

- **设置清单文件**（`-settings`，默认 `data/settings.json`）：各服务设置项的当前值（秘密项只存「有没有」）。
  这是权威副本，重启后据此恢复下发。
- 名册只在内存（服务重启会重新注册，不需要持久化）。

## 依赖

- 不主动调业务服务；只在设置变更时向目标服务发 `configure`。

## 怎么测

```powershell
cd settings-center; go test ./... -count=1
```

`src/settings-center/tests/` 里覆盖：注册与名册广播、设置项增删改与下发、秘密项不回显、离线扫描与兜底心跳、
`report` 消费挂点。跨服务拉起顺序见根目录 `src/settings-center/tests/e2e_test.go`。
