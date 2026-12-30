# frontend —— SUMP v2 用户交互门户（与 qq 同类）＋ 设置中心可视化面板

> **读者**：要改门户 / 设置面板的人 ｜ **读完能做**：跑前端、找到对应模块、读懂门户与设置面板的分工 ｜ **最后校验**：2026-11-06

TS 服务节点 + 浏览器界面：既做**用户与智能体之间的门户**，也把设置中心的状态与设置可视化。

```
用户 ──HTTP/JSON + SSE──▶ frontend(:9501) ──单条 /spv2（register call / heartbeat event / roster·settings event）──▶ settings-center(:9000)
                                       └──直连跳转（message / deliver）──▶ reasoner 等目标服务
```

## 门户：与 qq 同类

| 方向 | 机制 |
| --- | --- |
| **出站**（智能体 → 用户） | 对外**提供 `deliver`**（`{text, conversation_id}`）→ 回执"已送达面板" → 经 SSE `deliver` 事件推给浏览器。回执**不表示用户看过**（同 shell 的"受理即回执"） |
| **入站**（用户 → 智能体） | `POST /api/message {text}` → 直连跳转到 `-reasoner` 的 `message`（原生 call 的 **from = 门户自己**，否则回答回不来）→ 只回**受理回执**；最终回答经 `deliver` 送回来；交付失败时 reasoner 记日志并按「送达后不重试」停住（SPv2 没有独立于结果归属方的第二入口） |
| **身份** | 单用户：固定会话 id `frontend:private:owner`（多用户留待以后）；命名空间就是注册的服务名（session 按会话号前缀授权），形状与 qq 的 `qq:private:<uid>` 一致 |
| **访问控制** | 浏览器信任栅栏（`src/server/portal.ts`）：Host 必须是回环 / 绑定地址 / `-trusted-hosts`（挡 DNS rebinding），带 Origin 时必须受信（挡跨站），**`Origin: null`（沙箱 iframe / `file://` 页面）一律拒绝**。**HTTP 与原生 `/spv2` 端点都过这道栅栏**——服务之间的 WS 连接不带 Origin（放行），浏览器发起的握手必带（拦截），否则恶意页面能直连 `/spv2` 往门户里塞假投递。JSON 接口只收 `application/json`：跨站简单请求（表单 / `text/plain`）不带预检，必须由 Content-Type 挡下。栅栏只证明"请求来自受信地址"，**不建立身份** |

栅栏不是可选项：门户能驱动智能体，而智能体手里有 `shell`——门户就是一个"能执行命令的入口"。
只绑回环不够：恶意页面可把域名解析到 127.0.0.1（DNS rebinding），浏览器看它是**同源**因而不发预检，
但 Host 头写着攻击者的域名；Host 是重绑伪造不了的那个头，所以钉它。

- 面板本体注册为服务节点（在名册中可见自己）；**不持业务状态**：每次请求现翻成中心跳转，回执翻回 JSON。
- v1 范围：服务名册 + 设置查看 / 修改（中心受理并下发 `configure`）/ 重置；三类设置项各有各的界面——**普通项**（值 + 默认值 + 覆盖 / 重置两步确认）、**秘密项**（只显示「已设置 / 未设置」，覆盖走密码框、清空走两步确认，值不回显）、**只读项**（显示启动值 + `不可改`，没有修改入口）；服务自报的实际值另起一列，与中心口径不一致时给「服务侧已变」标记（悬浮看服务侧现值）；名册、连接状态与设置结果事件驱动实时刷新（SSE，**无刷新按钮**）；设置行状态：默认 / 已覆盖 / 已覆盖·待确认（本会话写入等待服务确认）/ 已覆盖·未送达（悬浮看原因）。错误上报视图留待 v2。

## 命令

```powershell
npm install          # 安装依赖（Node ≥ 22.18）
npm run build        # 类型检查（tsc ×3，含测试）+ 服务端编译 + vite 构建（dist/server + dist/web）
npm test             # 全部测试 = test:node + test:web
npm run test:node    # 协议夹具 / 中心链路 / HTTP API（node --test，内置 TS 类型剥离）
npm run test:web     # 面板组件测试（vitest + jsdom + Testing Library，逻辑层）
npm start            # 启动（需先 build）：node dist/server/index.js -addr 127.0.0.1:9501 -center ws://127.0.0.1:9000/spv2
```

常用参数：`-addr`（HTTP/WS 监听，支持 `[::1]:9501`；**不接受 `0.0.0.0` / `::` 通配**——注册进名册的 ws 地址必须能回连，局域网请绑定具体地址）、`-center`（设置中心地址）、`-name`（服务名，默认 frontend）、`-web`（静态目录，默认 `dist/web`）、`-heartbeat-ms`、`-reasoner`（用户消息的跳转目标，默认 reasoner）、`-trusted-hosts`（额外放行的 Host，逗号分隔；留给反向代理 / 局域网域名）、连接认证的 `-key` / `-enroll` / `-auth-mode`（见下节）、主人登录的 `-owner-token`（见「主人登录与能力令牌」）。

## 交付回执

门户收到带 `idempotency_key` 的 `deliver` 时，先向 Session 核对工作归属，再按调用方和交付编号查回执。同一编号重送同一份答复，会再次返回成功，不再推送 SSE。更换工作、会话、任务或正文会得到 `conflict`。没有编号的交付仍逐次发布。

正式入口默认在工作目录的 `data/portal-delivery.db` 保存交付摘要、登记状态和过期时间，不存正文。可用 `-delivery-db <文件>` 指向固定的本地文件。重启时要沿用原库。不同部署请分开存放。直接嵌入 `startFrontend` 做测试时，省略 `deliveryDB` 使用内存库。

每条成功回执保留一小时。门户最多并行处理 128 次交付，库中最多保留 16,384 条有效记录。满载会明确返回 `resource_exhausted`，已有记录不会被提前淘汰。写入登记失败时不发布。登记和确认之间中断，重送会提示结果待核实，此时请查会话历史。回执表示门户已发布，不能证明每个浏览器都收到，或用户已读。超过保留期后重送可能再次发布。

实时事件带独立的 `deliveryId`。同一事件重复到达只显示一次，两个独立事件即使文字相同也分别显示。历史记录没有这个编号，与实时答复交界时只能按相邻的同任务、同内容合并一次。

## 连接认证（第四步 B）

门户自持一把 Ed25519 签名密钥：出站连接的 hello 带 `auth = {name, ts, nonce, sig}`，注册载荷上报本服务公钥
`pubkey`（配了令牌文件时再带 `enroll_token`）；入站 `/spv2` 在 `-auth-mode strict` 下用名册里对端的公钥验签，
通过后连接身份 = `auth.name`，此后帧的 `from.id` 必须等于它。

| 参数 | 缺省 | 语义 |
| --- | --- | --- |
| `-key <文件>` | `data/keys/frontend.key` | Ed25519 私钥种子（32 字节、无填充 base64url）。不存在则生成；内容坏了 → 启动失败，**不静默重新生成**；`-` = 只放内存（重启换身份，仅本机调试） |
| `-enroll <文件>` | 空（注册载荷不带 `enroll_token`） | 注册令牌文件（`data/bootstrap/frontend.token`，由 `settings-center -bootstrap` 幂等生成）；配了却读不到 / 为空 → 启动失败，不静默降级成无令牌注册 |
| `-auth-mode strict\|off` | `strict` | 入站验签口径。`strict` 要求 hello 带可验签的 `auth`（ts ±300 秒、nonce 10 分钟内不重复、名册里该名字的公钥验签、`auth.name` 必须等于声明的 actor）；失败回 `permission_denied` 并断开。**`off` 只能显式指定，仅供本地调试**：入站不验签、`from` 是发送方自称，启动日志会打警告，不可对外暴露 |

`run-local.ps1` 起门户时会显式传这三个参数（密钥在 `data/keys/`，令牌在 `data/bootstrap/`），
并用 `-owner-token` 指向引导生成的 `data/bootstrap/owner.token`；门户名字由脚本的 `-portal` 登记为门户。

## 主人登录与能力令牌（第四步 D）

门户是**本机单主人**入口：谁拿到主人令牌文件（`data/bootstrap/owner.token`，由 `settings-center -bootstrap` 幂等生成），谁就是这台机器的主人。

- 浏览器访问门户时若未登录，文档请求被 302 到 `/login`（服务端渲染的极简页面：一个粘贴主人令牌的输入框 + 提交按钮，页面写明
  令牌文件位置）。登录页不依赖 `dist/web`，所以前端产物没构建时也能登录。
- `POST /api/login {token}`：与主人令牌文件内容做**常量时间**比较；通过后种一枚 `sump_owner` Cookie
  （`HttpOnly`、`SameSite=Strict`、`Path=/`、`Max-Age=12 小时`；**不设 `Secure`**——门户在本机跑 http，
  带 `Secure` 浏览器不会回传，登录永远不生效）。Cookie 的值是 `base64url(载荷) + "." + base64url(HMAC-SHA256)`，
  签名密钥由门户自己的 Ed25519 种子派生；载荷含 `iat` / `exp` / `jti`，**不含**能力令牌。
- `GET /api/me` 回当前主体（`local-owner`）与到期时间；`POST /api/logout` 清 Cookie 并作废服务端会话。
- **门禁**：除 `/api/login`、`/api/logout`、`/api/me`、`/healthz`、`/readyz`、`/metrics`、`/login`、`/login.js`
  与静态资源外，一切 `/api/*` 未登录一律 401。主人令牌与 Cookie 签名密钥都不进日志、不回显。
- **能力令牌**：登录成功时用门户签名密钥签一枚 `owner` 令牌（`iss` = 门户服务名，`sub = local-owner`，
  `role = owner`，`caps` = `shell` / `files.write` / `admin` / `approve` / `session.read` / `session.write`，
  `exp` = 12 小时后，`jti` 随机）；**同一会话复用同一枚**，令牌留在服务端登记簿里，浏览器拿不到。
  门户发出的每一帧（发给 reasoner 的 `message`、session 的读写、设置中心的 `set_setting` 等）都从当前请求的
  会话取令牌放进帧头 `cap`；**没有请求上下文的后台调用**（启动兜底拉 timer 列表 / 待审项、终端结果入账、
  deliver 归属校验）如实不带 `cap`——它们只能做各自那件「自己的入口」范围内的事，不能借令牌增权。
- `-owner-token`：主人令牌文件，缺省 `data/bootstrap/owner.token`；传空串（`-owner-token ''`）显式关闭门禁，
  仅供本地调试（启动日志打警告）。文件在**登录时**重读，轮换令牌不必重启；读不到 → 登录接口回 503 并指出文件。

**边界**：门户是单主人入口，登录凭据就是主人令牌文件；它只有 `HttpOnly` Cookie（不设 `Secure`，因为门户在本机跑 http）。同机管理员能读令牌文件即等同主人，威胁模型见 [docs/concepts/protocol.md](../../docs/concepts/protocol.md) §10.4。`POST /api/logout` 不会断开已经打开的 SSE 事件流（下一次 HTTP 请求才会被 401 送回登录页）。


## 结构

- `src/server/protocol.ts`：共享类型（名册 / 设置视图）与 `newID` / `frameBytes` 工具；v1 信封已删除，线上只走 SPv2.1 原生帧（见 `spv2.ts`）；
- `src/server/center.ts`：中心连接（原生 register call / heartbeat event / roster·settings 事件 / 断线自愈 / `RemoteError` 区分）；
- `src/server/portal.ts`：门户的会话身份、投递分发（WS → SSE）与浏览器信任栅栏；
- `src/server/caps.ts`：能力令牌的签发 / 验签（`base64url(payload).base64url(sig)`，签原样字节）与「当前请求的令牌」异步上下文（出站帧头 `cap`）；
- `src/server/sessions.ts`：主人令牌的常量时间比较、会话 Cookie 的 HMAC 签名 / 校验、会话登记簿（同一会话复用同一枚能力令牌，登出即作废）；
- `src/server/loginpage.ts`：服务端渲染的登录页与它的外置脚本（不依赖前端构建产物）；
- `src/server/service.ts`：自己的原生 `/spv2` 端点（对外提供 `deliver` / `timer_state` / `approval_pending` / `progress` / `report_result`；未知方法一律 `unknown method` 回执——注册的地址必须真实可达）；
- `src/server/api.ts`：HTTP 层（`/api/login`、`/api/logout`、`/api/me`、`/api/overview`、`/api/message`、`/api/tasks`、`/api/tasks/resume`、`/api/history`、`/api/settings/set|reset`、`/api/events` SSE——事件：`status` / `roster` / `settings` / `deliver` / `progress` / `approvals` / `timers`、静态托管；每个请求先过信任栅栏与登录门禁；POST 只收 `application/json`；事件流并发上限 32 条、慢消费者超缓冲即断开；WS 单帧上限 1 MiB）；
- `src/web/`：React 界面（版式：悬浮胶囊边栏；**主体是门户对话**——整段会话按**任务分节**连续展示，侧栏是"会话 → 任务"的目录，点任务跳到那一段、不切换视图；任务记录不在当前窗口时点一下就取回来（进行中的先 `task_resume`，已完结的按 `task_id` 读历史）。对话只在用户本来就贴着底部时自动跟随新消息，往上翻时给「回到最新」按钮；消息没被受理就保留草稿、撤掉本地回显。**消息卡片**浮在对话右侧空白处（不占布局）：只收**终端消息（命令）**与**计时消息**，旧的在上、新的从下面长出来，多条同时到达按 200ms 逐张放出；悬停时未省略先略加宽、被省略加宽到完整，到左边界仍不够或原文含换行则上下伸开，终端消息悬停变成固定大小的消息模式终端窗口；计时与终端卡片悬停给「暂停 / 停止」，暂停转圈后变「继续」（本轮纯 UI 模拟）。卡片可收纳成与左栏同高的云母气泡，气泡显示分类计数，新消息只滑气泡 N 秒（门户设置项，默认 4 秒），手动收起后不被强行撑开。**终端 = 放大的输入框**（向上、向左右伸长），终端模式下底部消息框照常可用；本轮只有 UI，命令不执行。输入框未聚焦时不显示「说点什么…」。设置从侧栏底部一行进入、另起一页并自带服务导航 + 设置字段列表（纵排：键 + 状态标签 + 生效值 + 修改/重置，秘密项与只读项各有各的控件；秘密项可两步确认清空）；**视觉取自 DSH 设计系统**——见下；Fira Code 本地打包）。
- `tests/`：`*.test.ts` = 服务端（node --test）；`tests/web/` = 面板组件测试（vitest + jsdom，
  `harness.ts` 提供假 EventSource 与 fetch 路由桩——SSE/fetch 在边界处替换，App 代码零改动；`tsconfig.test.json` 让测试进类型检查）。
- `design/`：版式样张（specimen.html + specimen.css，纯静态、供版式评审；经 `:19531` 查看需先拷到 `dist/web/`）。

## 设计说明（节选）

- **本项目没有自己的视觉设计**：观感 = DSH（deepseek-harness）的设计系统。`styles.css` 整表 `@import` 上游 `ui-theme` 的样式表（令牌、字体栈、圆角阶梯、焦点环、滚动条），下游规则**直接用 `--dsw-alias-*` 令牌**，不自建色值。
- 组件取值照抄上游 `ui-primitives` 的 `.module.css`：输入框（`Input`、`settings-form/fields`）、按钮（`Button` 的 md/sm 与主/幽灵/描边变体）、状态点（`StateDot`）、分段开关（`SegmentedControl`）、设置字段（`settings-form`）；布局几何对齐上游 `ui-layout`（侧栏 280）。
- **外观**：不再有手动深/浅开关；`<html data-theme>` 由时段主题按本地时间自动写入，深/浅两套令牌随之切换。
- 注意令牌**作用域**：DSH 把 `--dsw-*` 定义在 `body` 上——自定义属性在「声明它的元素」上求值，所以别把这些令牌映射到 `:root`，否则整层引用会静默失效（属性变透明，CSS 不报错）。
- 有意偏差：① 占位符用 `label-tertiary` 而非上游的 `label-dimmed`（后者在白底上几乎看不见）；② 首个连接设置中心失败不退出（持续退避重连），与其余服务“引导错误立刻可见”不同——面板优先可用性。
- **整站时段主题**：`src/web/timeTheme.ts` 按本地时间在 17 个锚点间插值整体底色、三层光斑与全局强调色（底色走 RGB，光斑/强调色走 HSL），并按底色亮度自动切换深/浅面板令牌，每分钟刷新。设置页里「门户」排服务列表第一，每次进入设置都默认回到门户；它的「外观」区只保留「跟随时间」开关与「主题时段」滑块（15 分钟细分色带，偏好存 `localStorage`）；其它服务页不显示这组设置。
