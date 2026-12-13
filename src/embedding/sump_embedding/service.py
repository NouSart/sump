"""Service：把「中心连接（注册 / 心跳 / 自愈）」与「原生 WS 端点（/spv2 call）」组装成一个服务。

动作表只有 `embed`：批量文本 → 向量（L2 归一化）。推理走线程池（onnxruntime 是同步
CPU 调用），慢动作不阻塞事件循环；并发推理安全（ONNX Runtime 会话与 tokenizers 均线程安全）。

连接认证（第四步 B）：启动时加载 / 生成本服务 Ed25519 签名密钥（出站 hello.auth 用它签，
公钥随注册上报），并在 auth_mode=strict 时用名册里对端的公钥验入站 hello、把连接身份
钉在帧的 from.id 上。默认口径就是 strict（与 Go 骨架一致）；off 只能显式指定，
仅供本地调试（启动日志会打警告），不是部署形态。
"""

from __future__ import annotations

import asyncio
import logging
import time
from dataclasses import dataclass

import websockets
from websockets.datastructures import Headers
from websockets.http11 import Response

from . import __version__
from .backends import Backend
from .center import CenterLink
from .identity import SigningIdentity, read_enroll_token
from .spv2 import (
    AUTH_MODE_STRICT,
    MethodSpec,
    NativeEndpoint,
    decode_body,
)
from . import ed25519

DEFAULT_MAX_BATCH = 32
DEFAULT_ACTION_TIMEOUT = 60.0
NATIVE_PATH = "/spv2"


@dataclass
class Config:
    name: str = "embedding"
    addr: str = "127.0.0.1:9601"
    center: str = "ws://127.0.0.1:9000/spv2"
    heartbeat_ms: int = 15000
    max_batch: int = DEFAULT_MAX_BATCH
    action_timeout: float = DEFAULT_ACTION_TIMEOUT
    description: str = "文本 → 向量（本地 ONNX 推理，bge-small-zh-v1.5 量级）：供记忆语义召回使用"
    # 连接认证（第四步 B）：
    # key_file 是 Ed25519 私钥种子文件（空 = data/keys/<服务名>.key；"-" = 只放内存）；
    # enroll_file 是注册令牌文件（空 = 注册载荷不带 enroll_token）；
    # auth_mode 是入站验签口径（缺省 strict；off 只能显式指定，仅供本地调试，启动日志会打警告）。
    key_file: str = ""
    enroll_file: str = ""
    auth_mode: str = AUTH_MODE_STRICT


def split_addr(addr: str) -> tuple[str, int]:
    host, _, port = addr.rpartition(":")
    if not host or not port.isdigit():
        raise ValueError(f"非法监听地址: {addr}（应为 host:port）")
    return host, int(port)


class Service:
    def __init__(self, cfg: Config, backend: Backend, log: logging.Logger) -> None:
        self.cfg = cfg
        self.backend = backend
        self.log = log
        self.addr = cfg.addr  # 实际监听地址（绑定后含真实端口）
        # 最小指标集（spec §12.3 的 embed 域）：只记低基数计数，不编造 duration 分桶。
        self.metrics = {"embed_requests_total": 0, "embed_texts_total": 0, "embed_errors_total": 0}
        self.started_at = time.monotonic()
        self._server: websockets.Server | None = None
        self._watch: asyncio.Task | None = None
        # 原生 SPv2.1 端点：/spv2 的 call 直接解 body 调 action_embed，不合成任何信封。
        self.native = NativeEndpoint(
            name=cfg.name,
            methods=[
                MethodSpec(
                    name="embed",
                    handler=self.native_embed,
                    description="批量文本 → 向量（L2 归一化）",
                    input={
                        "type": "object",
                        "description": "{texts:[…], query?}",
                        "properties": {
                            "texts": {"type": "array", "items": {"type": "string"}},
                            "query": {"type": "boolean"},
                        },
                        "required": ["texts"],
                    },
                    output={
                        "type": "object",
                        "description": "{vectors, dim, model}（L2 归一化）",
                        "properties": {
                            "vectors": {
                                "type": "array",
                                "items": {"type": "array", "items": {"type": "number"}},
                            },
                            "dim": {"type": "integer"},
                            "model": {"type": "string"},
                        },
                        "required": ["vectors", "dim", "model"],
                    },
                ),
            ],
            action_timeout=cfg.action_timeout,
            log=log,
            version=__version__,
            description=cfg.description,
            auth_mode=cfg.auth_mode,
            hello_auth_verifier=self._verify_hello_auth,
        )
        self.link: CenterLink | None = None
        # 本服务的 Ed25519 签名身份：start 时加载（失败即启动失败），出站 hello 用它签。
        self.identity: SigningIdentity | None = None

    async def start(self) -> None:
        # 连接认证的启动材料先就位：密钥读不出 / 令牌文件配了却读不到都必须在
        # 监听之前失败（引导错误立刻可见，不留下半启动的服务）。
        self.identity = SigningIdentity.load(self.cfg.name, self.cfg.key_file, self.log)
        enroll_token = read_enroll_token(self.cfg.enroll_file)
        if enroll_token is not None:
            self.log.info("注册令牌: 已加载 %s", self.cfg.enroll_file)
        host, port = split_addr(self.cfg.addr)
        self._server = await websockets.serve(
            self.handle_conn,
            host,
            port,
            max_size=None,
            process_request=self._process_request,
        )
        sockname = self._server.sockets[0].getsockname()
        self.addr = f"{sockname[0]}:{sockname[1]}"  # 支持 :0 随机端口（测试）
        self.log.info("%s 监听 ws://%s/spv2（原生 SPv2.1）", self.cfg.name, self.addr)
        if self.cfg.auth_mode == AUTH_MODE_STRICT:
            self.log.info("连接认证: strict（入站 hello 验签；帧的 from.id 必须等于连接身份）")
        else:
            self.log.warning(
                "警告: 连接认证 off（仅供本地调试）——入站不验签，from 是发送方自称，不可对外暴露"
            )
        self.log.info(
            "后端: %s（%s, dim=%d）",
            type(self.backend).__name__,
            self.backend.name,
            self.backend.dim,
        )
        self.link = CenterLink(
            name=self.cfg.name,
            center_url=self.cfg.center,
            self_url=f"ws://{self.addr}/spv2",
            description=self.cfg.description,
            # 名片只上报 methods：名册里没有第二份能力清单。
            methods=self.native.card["methods"],  # 与 hello 卡同一份声明
            settings=[],  # 零设置项：只声明真正消费的
            heartbeat_ms=self.cfg.heartbeat_ms,
            log=self.log,
            identity=self.identity,
            enroll_token=enroll_token,
        )
        await self.link.start()  # 首次注册：失败即抛错（引导错误立刻可见）
        self._watch = asyncio.create_task(self.link.watch())

    async def stop(self) -> None:
        if self.link is not None:
            await self.link.stop()  # 尽力 bye（中心立即摘除名册）并关闭连接
        if self._watch is not None:
            self._watch.cancel()
            await asyncio.gather(self._watch, return_exceptions=True)
            self._watch = None
        if self._server is not None:
            self._server.close()
            await self._server.wait_closed()
            self._server = None

    # ---------- 连接认证（入站） ----------

    def roster_pubkey(self, name: str) -> str | None:
        """名册里 name 的 Ed25519 公钥（无填充 base64url）；没有这个名字 / 没登记都返回 None。"""
        link = self.link
        if link is None:
            return None
        card = link.roster.get(name)
        if not isinstance(card, dict):
            return None
        pub = card.get("pubkey")
        return pub if isinstance(pub, str) and pub else None

    def _verify_hello_auth(self, request: dict) -> str | None:
        """用名册里 auth.name 的公钥验 hello 签名；通过返回连接身份，失败返回 None（fail closed）。

        分工与 Go 骨架一致：与名册无关的检查（字段完整 / ts 窗口 / nonce 去重）由
        spv2.NativeEndpoint 先做，这里只做「auth.name 是否就是该连接该有的身份」与
        「名册里有没有这个名字的公钥」——名册里没有公钥就拒绝，不猜、不降级。
        """
        auth = request.get("auth")
        if not isinstance(auth, dict):
            return None
        name = auth.get("name")
        if not isinstance(name, str) or not name:
            return None
        actor = request.get("actor")
        actor_id = actor.get("id") if isinstance(actor, dict) else ""
        if actor_id != name:
            self.log.warning(
                "%s: 拒绝连接认证：auth.name=%r 与声明的 actor=%r 不符", self.cfg.name, name, actor_id
            )
            return None
        pubkey = self.roster_pubkey(name)
        if pubkey is None:
            self.log.warning("%s: 拒绝连接认证：名册里没有 %r 的公钥", self.cfg.name, name)
            return None
        try:
            public = ed25519.b64url_decode(pubkey)
        except ValueError:
            public = b""
        if len(public) != ed25519.PUBLIC_KEY_SIZE:
            self.log.warning(
                "%s: 拒绝连接认证：名册里 %r 的公钥不是 %d 字节 base64url",
                self.cfg.name,
                name,
                ed25519.PUBLIC_KEY_SIZE,
            )
            return None
        nonce = auth.get("nonce")
        ts = auth.get("ts")
        sig = auth.get("sig")
        if not (isinstance(nonce, str) and isinstance(ts, str) and isinstance(sig, str)):
            return None
        if not ed25519.verify_hello(public, name, nonce, ts, sig):
            self.log.warning("%s: 拒绝连接认证：%r 的 hello 签名验不过", self.cfg.name, name)
            return None
        return name

    # ---------- 传输 ----------

    def _process_request(self, _conn: object, request: object) -> Response | None:
        """HTTP 侧：/healthz /readyz /metrics 是本服务的观测面，/spv2 交给原生端点；
        其余路径（尤其 /ws）明确回 404，绝不落到原生端点。"""
        path = str(getattr(request, "path", "")).split("?", 1)[0]
        if path == NATIVE_PATH:
            return None
        if path == "/healthz":
            return Response(200, "OK", Headers([("Content-Type", "text/plain; charset=utf-8")]), b"ok\n")
        if path == "/readyz":
            ready = self.link is not None and self.link.registered
            body = b'{"status":"ok"}' if ready else b'{"status":"fail"}'
            return Response(
                200 if ready else 503,
                "OK" if ready else "Service Unavailable",
                Headers([("Content-Type", "application/json; charset=utf-8")]),
                body,
            )
        if path == "/metrics":
            return Response(
                200,
                "OK",
                Headers([("Content-Type", "application/openmetrics-text; version=1.0.0; charset=utf-8")]),
                self._render_metrics().encode("utf-8"),
            )
        self.log.warning("拒绝非原生路径 %s（只接受 %s）", path or "/", NATIVE_PATH)
        return Response(404, "Not Found", Headers())

    def _render_metrics(self) -> str:
        """OpenMetrics 文本（含 # EOF）；指标名遵循 sump_<域>_<名>。"""
        lines = [
            "# HELP sump_embed_requests_total Embedding requests",
            "# TYPE sump_embed_requests_total counter",
            f"sump_embed_requests_total {self.metrics['embed_requests_total']}",
            "# HELP sump_embed_texts_total Embedded texts",
            "# TYPE sump_embed_texts_total counter",
            f"sump_embed_texts_total {self.metrics['embed_texts_total']}",
            "# HELP sump_embed_errors_total Embedding errors",
            "# TYPE sump_embed_errors_total counter",
            f"sump_embed_errors_total {self.metrics['embed_errors_total']}",
            "# HELP sump_uptime_seconds Process uptime",
            "# TYPE sump_uptime_seconds gauge",
            f"sump_uptime_seconds {time.monotonic() - self.started_at:.3f}",
            "# EOF",
        ]
        return "\n".join(lines) + "\n"

    async def handle_conn(self, ws: websockets.ServerConnection) -> None:
        """只接受原生 /spv2；其它路径（含 /ws）断开，不进入任何动作分派。"""
        request = getattr(ws, "request", None)
        path = getattr(request, "path", "") if request is not None else ""
        if path.split("?", 1)[0] != NATIVE_PATH:
            self.log.warning("关闭非原生路径连接: %s", path or "/")
            await ws.close(code=1008, reason=f"只接受 {NATIVE_PATH}")
            return
        await self.native.handle_conn(ws)

    # ---------- 动作 ----------

    async def native_embed(self, body: bytes) -> object:
        """原生 embed：body 是 msgpack 的 {texts, query?}；返回值由端点编码成 reply body。"""
        self.metrics["embed_requests_total"] += 1
        input_ = decode_body(body)
        try:
            out = await self.action_embed(input_)
        except Exception:
            self.metrics["embed_errors_total"] += 1
            raise
        texts = input_.get("texts") if isinstance(input_, dict) else None
        if isinstance(texts, list):
            self.metrics["embed_texts_total"] += len(texts)
        return out

    async def action_embed(self, input_: object) -> object:
        if not isinstance(input_, dict):
            raise ValueError("embed: 输入必须是对象 {texts:[…]}")
        texts = input_.get("texts")
        if not isinstance(texts, list) or not texts:
            raise ValueError("embed: texts 必填（非空字符串数组）")
        if any(not isinstance(t, str) for t in texts):
            raise ValueError("embed: texts 必须全为字符串")
        if len(texts) > self.cfg.max_batch:
            raise ValueError(f"embed: 批次超过上限 {self.cfg.max_batch}")
        query = bool(input_.get("query", False))
        vectors = await asyncio.to_thread(self.backend.embed, texts, query)
        return {"vectors": vectors, "dim": self.backend.dim, "model": self.backend.name}
