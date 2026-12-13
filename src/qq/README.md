# qq 服务

把 QQ 消息变成任务链的入口，也是链终点。服务说明（职责、动作、设置项、依赖、怎么测）见
[docs/services/qq.md](../../docs/services/qq.md)；这里只记 qq 自己这一层的实现口径。

## 能力令牌：主人与群友

qq 是 QQ 消息这个 work 的入口服务，所以它发出的每一帧都带能力令牌（帧头 `cap`），
令牌用 qq 自己的签名密钥签发（`iss` = 本服务名，默认 `qq`）。令牌说的是「这条消息是谁在说」：

| 发言者 | `role` | `sub` | `caps` | 有效期 |
| --- | --- | --- | --- | --- |
| 主人（私聊里的唯一用户，或群里的主人 QQ 号） | `owner` | 主人 QQ 号 | `shell`、`files.write`、`admin`、`approve`、`session.read`、`session.write` | 12 小时 |
| 群友（非主人） | `guest` | 该群友的 QQ 号 | 空 | 1 小时 |

- 同一发言者在有效期内复用同一枚令牌（进程内小缓存，最多 256 条；缓存丢了重签一次即可，
  它是派生数据，不参与任何判定）。
- qq 自己发起、不代表任何发言者的调用**不带令牌**，按连接身份访问：会话起名
  `conversation_open`、交付归属校验 `work_get`。
- 替发言者做的调用带该发言者的令牌：`reasoner.message`、`session.work_open` / `store`、
  `images.save`、`files.save`。

### 群友为什么调不动 shell、改不了设置、裁决不了审批

群友的令牌 `caps` 是空的——协议侧 `protocol.GuestLegal` 还在验签时兜底：`guest` 一旦带上
`shell` / `files.write` / `admin` / `approve` / `session.read` / `session.write` 中任何一项，
整条令牌判非法，而不是「忽略这一项」。所以群里有人试图让模型去执行命令、改设置、裁决审批时，
模型手上能带走的能力就只有这一条 `guest` 令牌：qq 不替群友签发更强的令牌，也不看模型说了什么。
动作能不能做由各高危服务在**协议入口**按能力检查判定（入口在 qq 之外，见
[协议文档](../../docs/concepts/protocol.md)）。

### 签名密钥从哪来

令牌的签名种子取自骨架用的同一个密钥文件（启动参数 `-key`，默认 `data/keys/qq.key`）：
骨架没有导出「取私钥种子」的入口，qq 直接读该文件，并用「文件里的种子推出的公钥 ==
骨架登记给名册的公钥」自证；对不上就不签——宁可不带令牌，也不拿一把名册不认的钥匙去签。
`-key -`（只放内存）时没有文件可读，qq 无法签发能力令牌：启动日志会打一行提示，发出的帧
不带 `cap`，高危动作由对端协议入口拒绝。

测试见 `tests/capability_test.go`（线上帧的令牌字段、复用、`GuestLegal`）与
`server/capability_test.go`（签发器本身：有效期、复用余量、有界缓存、不可用时不签）。
