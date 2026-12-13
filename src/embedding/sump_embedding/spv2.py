"""SPv2.1（SUMP Protocol v2.1）帧编解码与原生端点 /spv2。

线协议只有一个帧：header + 不透明 body。与 Go 侧 spv2/ 逐字段对齐：

- 帧是 MessagePack map，键名即线路键名：v / id / type / work / from / to / method /
  reply_to / content_type / status / error / body；
- body 是 bin（不透明字节；本服务的 body 内容是 MessagePack 编码的对象）；
- 空字段不出现（对齐 Go 的 omitempty；work 例外：Go 结构体无 omitempty，恒出现）。

原生端点只处理 type=call：method 命中时解 body 调动作实现，回 type=reply
（status=ok，body=msgpack(结果)）；未知 method 回 not_found；帧 / body 解析失败回
invalid_argument。metrics 未实现也不伪造：未知 method 一律 not_found。

连接认证（第四步 B，只做加法）：hello 载荷可选带 auth={name,ts,nonce,sig}。
auth_mode=strict（默认口径，与 Go 骨架一致）时原生端点在 hello 阶段验签（ts ±300 秒、
nonce 10 分钟内不重复、注入的 verifier 用名册里该名字的公钥验签），通过后连接身份生效，
后续帧的 from.id 必须等于它；auth_mode=off（只能显式指定，仅供本地调试）时整条守卫不存在，
行为与接入认证之前完全一致。
"""

from __future__ import annotations

import asyncio
import logging
import time
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field

import msgspec
import websockets

from .protocol import new_id

# ---------- 常量（与 Go 侧 spv2/frame.go、errors.go 对齐） ----------

PROTOCOL_VERSION = "spv2.1"

TYPE_CALL = "call"
TYPE_REPLY = "reply"
TYPE_EVENT = "event"
TYPE_STREAM = "stream"

STATUS_OK = "ok"
STATUS_ERROR = "error"

CONTENT_TYPE_MSGPACK = "application/msgpack"

AUTHORITY_NONE = "none"

CODE_INVALID_ARGUMENT = "invalid_argument"
CODE_NOT_FOUND = "not_found"
CODE_DEADLINE_EXCEEDED = "deadline_exceeded"
CODE_INTERNAL = "internal"
CODE_PERMISSION_DENIED = "permission_denied"

# 入站连接认证的两种模式（Config.auth_mode；缺省 strict，off 只能显式指定）。
AUTH_MODE_OFF = "off"
AUTH_MODE_STRICT = "strict"

# hello.auth 的时序口径（spec：ts 与本地时间相差不超过 300 秒；nonce 10 分钟内不重复）。
HELLO_AUTH_MAX_SKEW = 300.0
HELLO_AUTH_NONCE_TTL = 600.0
# nonce 缓存上限：有界缓存，不能被对端用无限 nonce 撑爆内存。
HELLO_NONCE_CAP = 4096


class FrameError(Exception):
    """带 SPv2 错误码的解析 / 处理失败（端点据此回 error reply）。"""

    def __init__(self, code: str, message: str, retryable: bool = False) -> None:
        super().__init__(message)
        self.code = code
        self.message = message
        self.retryable = retryable


def _text(value: object) -> str:
    return value if isinstance(value, str) else ""


# ---------- 帧模型 ----------


@dataclass
class Ref:
    """通用引用：来源或目标。"""

    kind: str = ""
    id: str = ""
    authority: str = ""
    tenant: str = ""

    def wire(self) -> dict:
        out = {"kind": self.kind, "id": self.id}
        if self.authority:
            out["authority"] = self.authority
        if self.tenant:
            out["tenant"] = self.tenant
        return out

    @classmethod
    def parse(cls, raw: object) -> "Ref":
        if raw is None:
            return cls()
        if not isinstance(raw, dict):
            raise FrameError(CODE_INVALID_ARGUMENT, "from/to 必须是 {kind,id} 对象")
        return cls(
            kind=_text(raw.get("kind")),
            id=_text(raw.get("id")),
            authority=_text(raw.get("authority")),
            tenant=_text(raw.get("tenant")),
        )


def service_ref(name: str) -> Ref:
    """服务自身的引用（authority=none：Go 侧 service 只接受 none）。"""
    return Ref(kind="service", id=name, authority=AUTHORITY_NONE)


@dataclass
class Error:
    """结构化错误。"""

    code: str = ""
    message: str = ""
    retryable: bool = False
    details: dict | None = None

    def wire(self) -> dict:
        out = {"code": self.code, "message": self.message, "retryable": self.retryable}
        if self.details:
            out["details"] = self.details
        return out

    @classmethod
    def parse(cls, raw: object) -> "Error | None":
        if raw is None:
            return None
        if not isinstance(raw, dict):
            raise FrameError(CODE_INVALID_ARGUMENT, "error 必须是 {code,message,retryable} 对象")
        details = raw.get("details")
        return cls(
            code=_text(raw.get("code")),
            message=_text(raw.get("message")),
            retryable=raw.get("retryable") is True,
            details=details if isinstance(details, dict) else None,
        )


@dataclass
class Frame:
    """SPv2.1 的唯一线上单元。字段名与 Go 的 Frame 一一对应（from 用 from_ 避开关键字）。"""

    v: str = PROTOCOL_VERSION
    id: str = ""
    type: str = ""
    work: str = ""
    from_: Ref = field(default_factory=Ref)
    to: Ref = field(default_factory=Ref)
    method: str = ""
    reply_to: str = ""
    content_type: str = ""
    status: str = ""
    error: Error | None = None
    body: bytes = b""

    def wire(self) -> dict:
        """帧 → 线上 map（空字段不出现，对齐 Go 的 omitempty）。"""
        out: dict = {
            "v": self.v or PROTOCOL_VERSION,
            "id": self.id,
            "type": self.type,
            "work": self.work,
            "from": self.from_.wire(),
            "to": self.to.wire(),
        }
        if self.method:
            out["method"] = self.method
        if self.reply_to:
            out["reply_to"] = self.reply_to
        if self.content_type:
            out["content_type"] = self.content_type
        if self.status:
            out["status"] = self.status
        if self.error is not None:
            out["error"] = self.error.wire()
        if self.body:
            out["body"] = self.body
        return out

    @classmethod
    def parse(cls, raw: object) -> "Frame":
        if not isinstance(raw, dict):
            raise FrameError(CODE_INVALID_ARGUMENT, "帧不是 map")
        body = raw.get("body", b"")
        if body is None:
            body = b""
        if not isinstance(body, (bytes, bytearray, memoryview)):
            raise FrameError(CODE_INVALID_ARGUMENT, "body 必须是 bin（MessagePack bytes）")
        return cls(
            v=_text(raw.get("v")) or PROTOCOL_VERSION,
            id=_text(raw.get("id")),
            type=_text(raw.get("type")),
            work=_text(raw.get("work")),
            from_=Ref.parse(raw.get("from")),
            to=Ref.parse(raw.get("to")),
            method=_text(raw.get("method")),
            reply_to=_text(raw.get("reply_to")),
            content_type=_text(raw.get("content_type")),
            status=_text(raw.get("status")),
            error=Error.parse(raw.get("error")),
            body=bytes(body),
        )


# ---------- 编解码 ----------


def encode(frame: Frame) -> bytes:
    """帧 → MessagePack 字节（WS 二进制帧内容）。"""
    return msgspec.msgpack.encode(frame.wire())


def decode(data: bytes | bytearray | memoryview) -> Frame:
    """MessagePack 字节 → 帧；结构/类型不合法时抛 FrameError(invalid_argument)。"""
    try:
        raw = msgspec.msgpack.decode(bytes(data))
    except Exception as err:  # msgspec 的 DecodeError 可能随版本变化，这里按「坏帧」统一处理
        raise FrameError(CODE_INVALID_ARGUMENT, f"帧不是合法 MessagePack: {err}") from err
    return Frame.parse(raw)


def encode_body(value: object) -> bytes:
    """业务对象 → body 字节（None = 空 body）。"""
    if value is None:
        return b""
    return msgspec.msgpack.encode(value)


def decode_body(body: bytes) -> object:
    """body 字节 → 业务对象；空 body / 非 MessagePack 抛 FrameError(invalid_argument)。"""
    if not body:
        raise FrameError(CODE_INVALID_ARGUMENT, "body 为空：需要 MessagePack 编码的对象")
    try:
        return msgspec.msgpack.decode(body)
    except Exception as err:
        raise FrameError(CODE_INVALID_ARGUMENT, f"body 不是合法 MessagePack: {err}") from err


# ---------- 帧构造 ----------


def new_call(*, work: str, from_: Ref, to: Ref, method: str, body: object = None) -> Frame:
    return Frame(
        v=PROTOCOL_VERSION,
        id=new_id(),
        type=TYPE_CALL,
        work=work,
        from_=from_,
        to=to,
        method=method,
        content_type=CONTENT_TYPE_MSGPACK,
        body=encode_body(body),
    )


def new_event(*, work: str, from_: Ref, to: Ref, method: str, body: object = None) -> Frame:
    """构造 event 帧（心跳 / 名册等单向事件；与 Go 侧 NewEvent 对齐）。"""
    return Frame(
        v=PROTOCOL_VERSION,
        id=new_id(),
        type=TYPE_EVENT,
        work=work,
        from_=from_,
        to=to,
        method=method,
        content_type=CONTENT_TYPE_MSGPACK,
        body=encode_body(body),
    )


def new_reply(call: Frame, from_: Ref, body: object) -> Frame:
    """成功 reply：沿用 work / 调用方引用，reply_to 配对 call.id。"""
    return Frame(
        v=PROTOCOL_VERSION,
        id=new_id(),
        type=TYPE_REPLY,
        work=call.work,
        from_=from_,
        to=call.from_,
        reply_to=call.id,
        status=STATUS_OK,
        content_type=CONTENT_TYPE_MSGPACK,
        body=encode_body(body),
    )


def new_error_reply(
    call: Frame,
    from_: Ref,
    code: str,
    message: str,
    retryable: bool = False,
    details: dict | None = None,
) -> Frame:
    """失败 reply：不带 body，错误在 error 字段（对齐 Go NewErrorReply）。"""
    return Frame(
        v=PROTOCOL_VERSION,
        id=new_id(),
        type=TYPE_REPLY,
        work=call.work,
        from_=from_,
        to=call.from_,
        reply_to=call.id,
        status=STATUS_ERROR,
        content_type=CONTENT_TYPE_MSGPACK,
        error=Error(code=code, message=message, retryable=retryable, details=details),
    )


# ---------- 原生端点 ----------

NativeHandler = Callable[[bytes], Awaitable[object]]
# hello.auth 的验签回调：收到 hello 载荷（{protocol, actor, auth}）→ 连接身份；失败返回 None。
HelloAuthVerifier = Callable[[dict], str | None]


class HelloNonceCache:
    """hello.auth.nonce 的有界去重窗口：TTL 内出现过的 nonce 一律拒（重放防护）。

    与 Go 侧同口径：收到就先占位、再验签——不给「同一份 auth 换一次验签机会」的余地
    （代价是一次被拒的握手也会消耗掉自己的 nonce，对一次性随机 nonce 没有影响）。
    缓存满了先清过期条目，仍满则丢掉最旧的一条：宁可让一条极旧的 nonce 提前失效，
    也不让缓存无界增长（重放窗口仍由 TTL 与 ts ±300 秒共同限定）。
    """

    def __init__(
        self,
        *,
        ttl: float = HELLO_AUTH_NONCE_TTL,
        cap: int = HELLO_NONCE_CAP,
        now: Callable[[], float] | None = None,
    ) -> None:
        self.ttl = ttl
        self.cap = cap
        self._now = now or time.time
        self._seen: dict[str, float] = {}

    def replay(self, nonce: str) -> bool:
        """nonce 在窗口内出现过 → True；否则登记占位并返回 False。"""
        now = self._now()
        for key, at in list(self._seen.items()):
            if now - at >= self.ttl:
                del self._seen[key]
        at = self._seen.get(nonce)
        if at is not None and now - at < self.ttl:
            return True
        if len(self._seen) >= self.cap:
            oldest = min(self._seen, key=lambda key: self._seen[key])
            del self._seen[oldest]
        self._seen[nonce] = now
        return False


@dataclass
class MethodSpec:
    """一个原生 method：handler 收到原始 body，返回业务对象（端点负责编码）。"""

    name: str
    handler: NativeHandler
    tool: bool = False
    description: str = ""
    input: dict = field(default_factory=dict)
    output: dict = field(default_factory=dict)


class NativeEndpoint:
    """原生 /spv2 端点：只处理 call，按 method 分派；断连只取消本连接在飞的调用。

    连接认证（第四步 B）：auth_mode=strict（缺省）时，hello 必须带可验签的 auth，通过后
    连接身份 = auth.name，此后帧的 from.id 必须等于它；auth_mode=off（只能显式指定，
    仅供本地调试）时整条守卫不存在，行为与接入认证之前完全一致。
    """

    def __init__(
        self,
        *,
        name: str,
        methods: list[MethodSpec],
        action_timeout: float,
        log: logging.Logger,
        version: str = "",
        description: str = "",
        auth_mode: str = AUTH_MODE_STRICT,
        hello_auth_verifier: HelloAuthVerifier | None = None,
        now: Callable[[], float] | None = None,
    ) -> None:
        if auth_mode not in (AUTH_MODE_OFF, AUTH_MODE_STRICT):
            raise ValueError(f"未知的连接认证模式 {auth_mode!r}（只接受 strict / off）")
        if auth_mode == AUTH_MODE_STRICT and hello_auth_verifier is None:
            raise ValueError("strict 连接认证需要 hello_auth_verifier（用名册公钥验签）")
        self.name = name
        self.actor = service_ref(name)
        self.action_timeout = action_timeout
        self.log = log
        self.version = version
        self.description = description
        self.started = time.monotonic()
        self.auth_mode = auth_mode
        self._hello_auth_verifier = hello_auth_verifier
        self._now = now or time.time
        self._nonces = HelloNonceCache(now=self._now)

        self._specs: dict[str, MethodSpec] = {}
        for spec in methods:
            self._specs[spec.name] = spec
        # hello / health 是 SPv2 骨架内置（Go 侧 spv2.NewServer 同样自动注册）；
        # metrics 不实现——不伪造指标，未知名一律 not_found。
        self._specs.setdefault(
            "hello", MethodSpec(name="hello", handler=self._hello, description="取服务卡（SPv2.1 握手）")
        )
        self._specs.setdefault(
            "health", MethodSpec(name="health", handler=self._health, description="健康检查（不伪造 metrics）")
        )
        self.card = self._build_card()

    # ---------- 连接生命周期 ----------

    async def handle_conn(self, ws: websockets.ServerConnection) -> None:
        lock = asyncio.Lock()
        tasks: set[asyncio.Task] = set()
        hello_done = False
        peer = ""  # 连接身份：strict 下 hello 验签通过的名字；off 下恒为空

        async def send(frame: Frame) -> None:
            async with lock:  # websockets 允许并发 send，串行化更省心
                await ws.send(encode(frame))

        try:
            async for raw in ws:
                try:
                    frame = decode(raw)
                except FrameError as err:
                    # 帧坏了，连 id/from 都取不到，无法构造 reply；丢弃并记日志。
                    self.log.warning("SPv2 坏帧（丢弃）: %s", err.message)
                    continue
                except Exception as err:
                    self.log.warning("SPv2 坏帧（丢弃）: %s", err)
                    continue
                if frame.type != TYPE_CALL:
                    if not hello_done:
                        self.log.warning("SPv2 首帧不是 hello（丢弃 %s 帧）", frame.type)
                    elif peer and frame.from_.id != peer:
                        # 本服务只处理 call；严格模式下仍把「自称与连接身份不符」记下来。
                        self.log.warning(
                            "丢弃 %s 帧：from.id=%r 与连接身份 %r 不一致", frame.type, frame.from_.id, peer
                        )
                    else:
                        self.log.debug("SPv2 忽略非 call 帧: %s", frame.type)
                    continue
                # 先做帧级校验（v/id/from/to），再判握手：非法帧仍得到具体错误码，
                # 不是被"首帧必须是 hello"这句话兜底掩盖。
                try:
                    self._validate_call(frame)
                except FrameError as err:
                    await send(
                        new_error_reply(frame, self.actor, err.code, err.message, err.retryable)
                    )
                    continue
                # spec §5.1：连接后第一帧必须是 hello；未握手前的业务 call 一律拒绝。
                if not hello_done and frame.method != "hello":
                    await send(
                        new_error_reply(
                            frame, self.actor, CODE_INVALID_ARGUMENT, "连接首帧必须是 hello"
                        )
                    )
                    continue
                if frame.method == "hello":
                    try:
                        request = decode_body(frame.body) if frame.body else {}
                    except FrameError as err:
                        await send(
                            new_error_reply(frame, self.actor, err.code, err.message, err.retryable)
                        )
                        continue
                    if not isinstance(request, dict):
                        request = {}
                    protocol = request.get("protocol")
                    if isinstance(protocol, str) and protocol and protocol != PROTOCOL_VERSION:
                        await send(
                            new_error_reply(
                                frame,
                                self.actor,
                                CODE_INVALID_ARGUMENT,
                                f"protocol 不匹配: {protocol!r}",
                            )
                        )
                        continue
                    if self.auth_mode == AUTH_MODE_STRICT:
                        # 验签失败一律 permission_denied 并断开：这条连接拿不到身份，
                        # 后面一个处理器都不该执行（零副作用）。
                        try:
                            peer = self._authenticate_hello(request)
                        except FrameError as err:
                            await send(
                                new_error_reply(frame, self.actor, err.code, err.message, err.retryable)
                            )
                            try:
                                await ws.close(code=1008, reason=err.message)
                            except Exception:
                                pass
                            return
                    hello_done = True
                elif peer and frame.from_.id != peer:
                    # 连接身份生效后，帧的 from.id 必须等于它：自称别人一律拒帧。
                    # （非 call 帧已在上面按「不是本服务的业务」丢弃，这里只剩 call。）
                    await send(
                        new_error_reply(
                            frame,
                            self.actor,
                            CODE_PERMISSION_DENIED,
                            f"from.id={frame.from_.id!r} 与连接身份 {peer!r} 不符，拒绝执行 {frame.method}",
                        )
                    )
                    continue
                task = asyncio.create_task(self._handle_call(send, frame))
                tasks.add(task)
                task.add_done_callback(tasks.discard)
        except websockets.ConnectionClosed:
            pass
        finally:
            for task in list(tasks):
                task.cancel()
            if tasks:
                await asyncio.gather(*tasks, return_exceptions=True)

    # ---------- 连接认证（strict） ----------

    def _authenticate_hello(self, request: dict) -> str:
        """hello.auth 的与名册无关的检查，再交给注入的 verifier 用名册公钥验签。

        与 Go 侧 spv2.authenticateHello 同口径：字段完整 → ts 是十进制 → ts 在 ±300 秒内
        → nonce 10 分钟内没出现过 → verifier 验签通过。所有失败都回 permission_denied
        （调用方要知道的是「这条连接没拿到身份」），错误消息只讲原因，不透露名册细节。
        """
        auth = request.get("auth")
        if not isinstance(auth, dict):
            raise FrameError(CODE_PERMISSION_DENIED, "hello.auth 缺失：本服务要求连接认证")
        name = auth.get("name")
        ts_text = auth.get("ts")
        nonce = auth.get("nonce")
        sig = auth.get("sig")
        if not all(isinstance(v, str) and v for v in (name, ts_text, nonce, sig)):
            raise FrameError(CODE_PERMISSION_DENIED, "hello.auth 不完整：name/ts/nonce/sig 都必填")
        try:
            ts = int(str(ts_text))
        except ValueError as err:
            raise FrameError(
                CODE_PERMISSION_DENIED, f"hello.auth.ts 必须是 Unix 秒的十进制 ASCII: {ts_text}"
            ) from err
        if abs(self._now() - ts) > HELLO_AUTH_MAX_SKEW:
            raise FrameError(
                CODE_PERMISSION_DENIED,
                f"hello.auth.ts 与本地时间偏差超过 {int(HELLO_AUTH_MAX_SKEW)} 秒",
            )
        if self._nonces.replay(str(nonce)):
            raise FrameError(
                CODE_PERMISSION_DENIED,
                f"hello.auth.nonce 在 {int(HELLO_AUTH_NONCE_TTL)} 秒内已经出现过",
            )
        verifier = self._hello_auth_verifier
        identity = verifier(request) if verifier is not None else None
        if not identity:
            raise FrameError(CODE_PERMISSION_DENIED, "hello.auth 验签失败")
        return identity

    async def _handle_call(self, send: Callable[[Frame], Awaitable[None]], call: Frame) -> None:
        try:
            self._validate_call(call)
            spec = self._specs.get(call.method)
            if spec is None:
                raise FrameError(CODE_NOT_FOUND, f"unknown method: {call.method}")
            result = await asyncio.wait_for(spec.handler(call.body), self.action_timeout)
        except FrameError as err:
            await send(new_error_reply(call, self.actor, err.code, err.message, err.retryable))
            return
        except asyncio.TimeoutError:
            await send(
                new_error_reply(call, self.actor, CODE_DEADLINE_EXCEEDED, f"{call.method}: 处理超时", True)
            )
            return
        except ValueError as err:  # 动作参数不合法：属于调用方问题
            await send(new_error_reply(call, self.actor, CODE_INVALID_ARGUMENT, str(err) or err.__class__.__name__))
            return
        except Exception as err:
            self.log.warning("%s 处理失败: %s", call.method, err)
            await send(new_error_reply(call, self.actor, CODE_INTERNAL, str(err) or err.__class__.__name__))
            return
        await send(new_reply(call, self.actor, result))

    def _validate_call(self, call: Frame) -> None:
        if call.v != PROTOCOL_VERSION:
            raise FrameError(CODE_INVALID_ARGUMENT, f"v 必须是 {PROTOCOL_VERSION}，收到 {call.v!r}")
        if not call.id:
            raise FrameError(CODE_INVALID_ARGUMENT, "call.id 必填")
        if not call.method:
            raise FrameError(CODE_INVALID_ARGUMENT, "call.method 必填")
        if not call.from_.id:
            raise FrameError(CODE_INVALID_ARGUMENT, "call.from 必填（{kind,id}）")
        if call.to.kind == "service" and call.to.id and call.to.id != self.name:
            raise FrameError(CODE_INVALID_ARGUMENT, f"消息目标 {call.to.id} 不是本服务 {self.name}")
        if call.content_type not in ("", CONTENT_TYPE_MSGPACK):
            raise FrameError(CODE_INVALID_ARGUMENT, f"不支持的 content_type: {call.content_type}")

    # ---------- 内置 method ----------

    async def _hello(self, body: bytes) -> object:
        if body:
            request = decode_body(body)
            if not isinstance(request, dict):
                raise FrameError(CODE_INVALID_ARGUMENT, "hello: body 必须是 {protocol, actor} 对象")
            protocol = request.get("protocol")
            if isinstance(protocol, str) and protocol and protocol != PROTOCOL_VERSION:
                raise FrameError(CODE_INVALID_ARGUMENT, f"protocol 不匹配: {protocol}")
        return {"card": self.card}

    async def _health(self, _body: bytes) -> object:
        return {
            "status": "ok",
            "version": self.version,
            "uptime_ms": int((time.monotonic() - self.started) * 1000),
        }

    def _build_card(self) -> dict:
        methods = []
        for spec in self._specs.values():
            methods.append(
                {
                    "name": spec.name,
                    "shape": "call",
                    "version": 1,
                    "tool": spec.tool,
                    "idempotent": False,
                    "streaming": False,
                    "long_running": False,
                    "timeout_ms": int(self.action_timeout * 1000),
                    "description": spec.description,
                    "input": spec.input or {"type": "object"},
                    "output": spec.output or {"type": "object"},
                }
            )
        return {
            "protocol": PROTOCOL_VERSION,
            "name": self.name,
            "actor": self.actor.wire(),
            "version": self.version,
            "description": self.description,
            "capabilities": ["msgpack"],
            "methods": methods,
            "limits": {"max_body": 0, "max_stream": 0},
            # health 真有；metrics 没实现，就如实写 false（不伪造）。
            "observability": {"health": True, "metrics": False},
        }
