"""入站连接认证（strict / off）的测试：hello 验签、连接身份、from.id 守卫、nonce 窗口。

全部进程内（websockets 假中心 + 假后端），不联网；密钥落在 pytest 临时目录。
strict 用例走的是「中心名册里的公钥」这条真实路径：roster 来自 register 回执或 roster 事件。
"""

from __future__ import annotations

import asyncio
import logging
import os
import time
from pathlib import Path

import pytest
import websockets

from sump_embedding import ed25519, spv2
from sump_embedding.backends import FakeBackend
from sump_embedding.identity import SigningIdentity
from sump_embedding.service import Config, Service
from test_service import TIMEOUT, StubCenter, make_service, wait_until

log = logging.getLogger("embedding-inbound-auth-test")

PROBE = "probe"


# ---------- 辅助 ----------


def hello_body(
    identity: SigningIdentity,
    *,
    actor_id: str | None = None,
    name: str | None = None,
    ts: int | None = None,
    nonce: str | None = None,
    seed: bytes | None = None,
) -> dict:
    """按协议拼 hello 载荷（auth 的签名对象独立拼一遍，不复用生产代码的拼接处）。"""
    actor = actor_id if actor_id is not None else identity.name
    auth_name = name if name is not None else actor
    ts_text = str(int(time.time()) if ts is None else ts)
    nonce_text = nonce or ed25519.b64url_encode(os.urandom(16))
    message = auth_name.encode() + b"\x00" + nonce_text.encode() + b"\x00" + ts_text.encode()
    sig = ed25519.b64url_encode(ed25519.sign(seed if seed is not None else identity.seed, message))
    return {
        "protocol": spv2.PROTOCOL_VERSION,
        "actor": {"kind": "service", "id": actor, "authority": "none"},
        "capabilities": ["msgpack"],
        "auth": {"name": auth_name, "ts": ts_text, "nonce": nonce_text, "sig": sig},
    }


async def open_ws(addr: str):
    return await websockets.connect(f"ws://{addr}/spv2", max_size=None)


async def send_hello(ws, body: dict, *, from_id: str = PROBE) -> spv2.Frame:
    frame = spv2.new_call(
        work=spv2.new_id(),
        from_=spv2.service_ref(from_id),
        to=spv2.service_ref("embedding"),
        method="hello",
        body=body,
    )
    await ws.send(spv2.encode(frame))
    return spv2.decode(await asyncio.wait_for(ws.recv(), TIMEOUT))


async def call_embed(ws, *, from_id: str = PROBE) -> spv2.Frame:
    frame = spv2.new_call(
        work=spv2.new_id(),
        from_=spv2.service_ref(from_id),
        to=spv2.service_ref("embedding"),
        method="embed",
        body={"texts": ["苹果"]},
    )
    await ws.send(spv2.encode(frame))
    return spv2.decode(await asyncio.wait_for(ws.recv(), TIMEOUT))


def expect_denied(reply: spv2.Frame, why: str) -> None:
    assert reply.type == spv2.TYPE_REPLY, why
    assert reply.status == spv2.STATUS_ERROR, (why, reply.status)
    assert reply.error is not None and reply.error.code == spv2.CODE_PERMISSION_DENIED, (why, reply.error)


def roster_with_probe(probe: SigningIdentity) -> dict:
    return {
        "services": [
            {"name": "settings-center", "addr": "ws://127.0.0.1:1/spv2"},
            {"name": PROBE, "addr": "ws://127.0.0.1:1/spv2", "pubkey": probe.public_key_b64},
        ],
        "revision": 2,
    }


async def start_strict(tmp_path: Path, probe: SigningIdentity, *, roster: dict | None = None):
    center = StubCenter()
    if roster is not None:
        center.roster = roster
    url = await center.start()
    svc = make_service(url, key_file=str(tmp_path / "embedding.key"), auth_mode="strict")
    await svc.start()
    return center, svc


# ---------- strict：通过的路径 ----------


def test_strict_accepts_signed_hello_and_matching_from(tmp_path: Path) -> None:
    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        ws = None
        try:
            ws = await open_ws(svc.addr)
            reply = await send_hello(ws, hello_body(probe))
            assert reply.status == spv2.STATUS_OK, reply.error
            assert spv2.decode_body(reply.body)["card"]["name"] == "embedding"

            # 连接身份 = probe：from.id 与它一致才执行。
            embed = await call_embed(ws)
            assert embed.status == spv2.STATUS_OK, embed.error
            assert spv2.decode_body(embed.body)["dim"] == 32
            assert svc.metrics["embed_requests_total"] == 1
        finally:
            if ws is not None:
                await ws.close()
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_strict_pubkey_comes_from_roster_event(tmp_path: Path) -> None:
    """名册里还没有该名字的公钥就拒（fail closed）；roster 事件到达后同一名字才能连。"""

    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe)  # 初始名册不含 probe
        ws = None
        try:
            ws = await open_ws(svc.addr)
            expect_denied(await send_hello(ws, hello_body(probe)), "名册无公钥")
            await ws.close()
            ws = None

            await center.broadcast("roster", roster_with_probe(probe))
            await wait_until(lambda: svc.roster_pubkey(PROBE) == probe.public_key_b64, 5, "roster 公钥到账")

            ws = await open_ws(svc.addr)
            reply = await send_hello(ws, hello_body(probe))
            assert reply.status == spv2.STATUS_OK, reply.error
        finally:
            if ws is not None:
                await ws.close()
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


# ---------- strict：被拒的路径（每条都零副作用） ----------


def test_strict_rejects_hello_without_auth(tmp_path: Path) -> None:
    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        ws = await open_ws(svc.addr)
        try:
            body = {"protocol": spv2.PROTOCOL_VERSION, "actor": {"kind": "service", "id": PROBE}}
            expect_denied(await send_hello(ws, body), "缺 auth")
            # 被拒的连接直接断开：后面不会有任何处理器执行。
            with pytest.raises(websockets.ConnectionClosed):
                await asyncio.wait_for(ws.recv(), TIMEOUT)
            assert svc.metrics["embed_requests_total"] == 0
        finally:
            await ws.close()
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_strict_rejects_bad_signature(tmp_path: Path) -> None:
    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        try:
            # 1) 用另一把密钥签（签名人不持有 probe 的私钥）。
            ws = await open_ws(svc.addr)
            expect_denied(await send_hello(ws, hello_body(probe, seed=os.urandom(32))), "错密钥签名")
            await ws.close()
            # 2) 签名对象被改一个字节（ts 与签名不再对应）。
            ws = await open_ws(svc.addr)
            body = hello_body(probe)
            body["auth"]["ts"] = str(int(body["auth"]["ts"]) - 1)
            expect_denied(await send_hello(ws, body), "ts 与签名不符")
            await ws.close()
            assert svc.metrics["embed_requests_total"] == 0
        finally:
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_strict_rejects_actor_and_name_mismatch(tmp_path: Path) -> None:
    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        try:
            # auth.name = probe（签名有效）但声明的 actor 是别人：冒充。
            ws = await open_ws(svc.addr)
            expect_denied(await send_hello(ws, hello_body(probe, actor_id="intruder")), "auth.name≠actor")
            await ws.close()
            # 名字不在名册里：没有公钥就没有身份。
            ws = await open_ws(svc.addr)
            expect_denied(await send_hello(ws, hello_body(probe, actor_id="ghost", name="ghost")), "名册外名字")
            await ws.close()
            assert svc.metrics["embed_requests_total"] == 0
        finally:
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_strict_rejects_ts_out_of_window(tmp_path: Path) -> None:
    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        try:
            now = int(time.time())
            for ts in (now - 400, now + 400, now - 3600):
                ws = await open_ws(svc.addr)
                expect_denied(await send_hello(ws, hello_body(probe, ts=ts)), f"ts={ts}")
                await ws.close()
            # 窗口内（±300 秒）仍然通过。
            ws = await open_ws(svc.addr)
            assert (await send_hello(ws, hello_body(probe, ts=now - 200))).status == spv2.STATUS_OK
            await ws.close()
        finally:
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_strict_rejects_replayed_nonce(tmp_path: Path) -> None:
    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        try:
            body = hello_body(probe)
            ws = await open_ws(svc.addr)
            assert (await send_hello(ws, body)).status == spv2.STATUS_OK
            await ws.close()
            # 同一份 auth（同 nonce）换一条连接重放：必须拒。
            ws = await open_ws(svc.addr)
            expect_denied(await send_hello(ws, body), "nonce 重放")
            await ws.close()
            # 新 nonce（重新签名）照常通过。
            ws = await open_ws(svc.addr)
            assert (await send_hello(ws, hello_body(probe))).status == spv2.STATUS_OK
            await ws.close()
        finally:
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_strict_rejects_foreign_from_on_established_connection(tmp_path: Path) -> None:
    """连接身份生效后，自称别人（from.id ≠ 连接身份）的帧回 permission_denied 且不执行。"""

    async def scenario() -> None:
        probe = SigningIdentity.load(PROBE, "-")
        center, svc = await start_strict(tmp_path, probe, roster=roster_with_probe(probe))
        ws = await open_ws(svc.addr)
        try:
            assert (await send_hello(ws, hello_body(probe))).status == spv2.STATUS_OK
            # 帧头自称 intruder、连接身份是 probe：拒帧且零副作用。
            expect_denied(await call_embed(ws, from_id="intruder"), "冒充 from.id")
            assert svc.metrics["embed_requests_total"] == 0
            # 连接没被误伤：按连接身份发帧照常执行。
            ok = await call_embed(ws)
            assert ok.status == spv2.STATUS_OK, ok.error
            assert svc.metrics["embed_requests_total"] == 1
        finally:
            await ws.close()
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


# ---------- off：行为与接入认证之前完全一致 ----------


def test_off_mode_accepts_hello_without_auth_and_self_declared_from(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    async def scenario() -> None:
        center = StubCenter()
        url = await center.start()
        # 显式 off（服务默认口径已是 strict）；off 仅供本地调试，启动日志会打警告。
        svc = make_service(url, key_file=str(tmp_path / "embedding.key"), auth_mode="off")
        await svc.start()
        ws = await open_ws(svc.addr)
        try:
            body = {"protocol": spv2.PROTOCOL_VERSION, "actor": {"kind": "service", "id": PROBE}}
            assert (await send_hello(ws, body)).status == spv2.STATUS_OK
            # off：from 仍是发送方自称，不做连接身份校验。
            reply = await call_embed(ws, from_id="whoever")
            assert reply.status == spv2.STATUS_OK, reply.error
            assert svc.metrics["embed_requests_total"] == 1
        finally:
            await ws.close()
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))
    assert any(
        "警告" in r.getMessage() and "off" in r.getMessage() and "仅供本地调试" in r.getMessage()
        for r in caplog.records
    ), "off 模式的启动日志必须打警告（仅供本地调试）"


# ---------- 默认口径：strict ----------


def test_default_auth_mode_is_strict(tmp_path: Path) -> None:
    """不传 auth_mode 时服务就按 strict 跑：没有 auth 的 hello 被拒，处理器零执行。"""

    async def scenario() -> None:
        center = StubCenter()
        url = await center.start()
        # 刻意不传 auth_mode：默认口径必须就是 strict（off 只能显式指定）。
        svc = Service(
            Config(
                name="embedding",
                addr="127.0.0.1:0",
                center=url,
                key_file=str(tmp_path / "embedding.key"),
            ),
            FakeBackend(dim=32),
            log,
        )
        assert svc.cfg.auth_mode == spv2.AUTH_MODE_STRICT
        await svc.start()
        ws = await open_ws(svc.addr)
        try:
            body = {"protocol": spv2.PROTOCOL_VERSION, "actor": {"kind": "service", "id": PROBE}}
            expect_denied(await send_hello(ws, body), "默认（strict）下不带 auth 的 hello 必须被拒")
            assert svc.metrics["embed_requests_total"] == 0, "没通过认证的连接不能执行处理器"
        finally:
            await ws.close()
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_unknown_auth_mode_is_rejected_at_startup(tmp_path: Path) -> None:
    with pytest.raises(ValueError, match="未知的连接认证模式"):
        make_service("ws://127.0.0.1:1/spv2", key_file=str(tmp_path / "k.key"), auth_mode="lax")


# ---------- nonce 有界缓存（单元） ----------


def test_hello_nonce_cache_window_and_capacity() -> None:
    clock = [1000.0]
    cache = spv2.HelloNonceCache(ttl=10.0, cap=2, now=lambda: clock[0])
    assert cache.replay("a") is False
    assert cache.replay("a") is True  # 窗口内重放
    clock[0] += 11.0
    assert cache.replay("a") is False  # 过了 TTL 就重新可用
    # 容量满：丢掉最旧的一条，缓存不会无界增长。
    clock[0] += 0.1
    assert cache.replay("b") is False
    clock[0] += 0.1
    assert cache.replay("c") is False
    assert len(cache._seen) == 2
