"""名册 methods 独立验收：注册载荷的 methods 与 hello 卡一致，input/output 带 type 而非空 dict。
不依赖真模型；假中心与 FakeBackend 在进程内跑。
"""

from __future__ import annotations

import asyncio
import logging
from collections.abc import Callable

import pytest
import websockets

from sump_embedding import spv2
from sump_embedding.backends import FakeBackend
from sump_embedding.service import Config, Service

TIMEOUT = 15.0
_log = logging.getLogger("verify-methods")

# ---------- 假中心 ----------


class VerifyStubCenter:
    """假中心：只实现 /spv2；记录注册载荷。"""

    def __init__(self) -> None:
        self.native_registrations: list[dict] = []
        self._server: websockets.Server | None = None
        self.url = ""

    async def start(self) -> str:
        self._server = await websockets.serve(self._handler, "127.0.0.1", 0, max_size=None)
        port = self._server.sockets[0].getsockname()[1]
        self.url = f"ws://127.0.0.1:{port}/spv2"
        return self.url

    async def _handler(self, ws: websockets.ServerConnection) -> None:
        try:
            async for raw in ws:
                frame = spv2.decode(raw)
                if frame.type == spv2.TYPE_CALL and frame.method == "hello":
                    await ws.send(
                        spv2.encode(
                            spv2.new_reply(
                                frame,
                                spv2.service_ref("settings-center"),
                                {
                                    "card": {
                                        "protocol": spv2.PROTOCOL_VERSION,
                                        "name": "settings-center",
                                        "actor": {"kind": "service", "id": "settings-center"},
                                        "version": "stub",
                                        "capabilities": ["msgpack", "json"],
                                        "methods": [],
                                        "limits": {"max_body": 1 << 20, "max_stream": 32},
                                        "observability": {"health": True, "metrics": True, "format": ""},
                                    }
                                },
                            )
                        )
                    )
                    continue
                if frame.type == spv2.TYPE_CALL and frame.method == "register":
                    self.native_registrations.append(spv2.decode_body(frame.body))
                    await ws.send(
                        spv2.encode(
                            spv2.new_reply(
                                frame,
                                spv2.service_ref("settings-center"),
                                {"services": [], "revision": 1},
                            )
                        )
                    )
                    continue
                if frame.type == spv2.TYPE_EVENT and frame.method == "heartbeat":
                    payload = spv2.decode_body(frame.body)
                    if payload.get("status") == "bye":
                        break
        except websockets.ConnectionClosed:
            pass
        finally:
            pass

    async def stop(self) -> None:
        if self._server is not None:
            self._server.close()
            await self._server.wait_closed()
            self._server = None


async def wait_until(cond: Callable[[], bool], timeout: float, desc: str) -> None:
    deadline = asyncio.get_running_loop().time() + timeout
    while asyncio.get_running_loop().time() < deadline:
        if cond():
            return
        await asyncio.sleep(0.02)
    raise AssertionError(f"等待超时: {desc}")


def make_service(center_url: str, heartbeat_ms: int = 100) -> Service:
    # 本文件测名册 / hello 卡的 method 声明，不测鉴权：显式 off（服务默认口径已是 strict）。
    return Service(
        Config(
            addr="127.0.0.1:0",
            center=center_url,
            heartbeat_ms=heartbeat_ms,
            auth_mode=spv2.AUTH_MODE_OFF,
        ),
        FakeBackend(dim=32),
        _log,
    )


async def _native_hello(ws) -> None:
    call = spv2.new_call(
        work=spv2.new_id(),
        from_=spv2.service_ref("verify-probe"),
        to=spv2.service_ref("embedding"),
        method="hello",
        body={"protocol": spv2.PROTOCOL_VERSION, "capabilities": ["msgpack", "json"]},
    )
    await ws.send(spv2.encode(call))
    reply = spv2.decode(await asyncio.wait_for(ws.recv(), TIMEOUT))
    assert reply.type == spv2.TYPE_REPLY and reply.status == spv2.STATUS_OK, reply.error


def run(scenario: Callable[[], object]) -> None:
    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT + 5))  # type: ignore[arg-type]


# ---------- 验收用例 ----------


def test_verify_registration_methods_match_hello_card() -> None:
    """注册载荷的 methods 与 hello 卡上的 methods 名称集合一致，input/output 带 type。"""

    async def scenario() -> None:
        center = VerifyStubCenter()
        url = await center.start()
        svc = make_service(url)
        await svc.start()
        try:
            await wait_until(lambda: len(center.native_registrations) > 0, 5, "注册到达")

            reg = center.native_registrations[0]
            assert "methods" in reg, "注册载荷应带 methods"
            reg_methods = {m["name"]: m for m in reg["methods"]}
            assert "embed" in reg_methods, f"注册 methods 应含 embed: {list(reg_methods.keys())}"
            assert "hello" in reg_methods, f"注册 methods 应含 hello: {list(reg_methods.keys())}"

            # 每个 method 的 input/output 是带 type 的 dict
            for name, m in reg_methods.items():
                for direction in ("input", "output"):
                    schema = m.get(direction, {})
                    assert isinstance(schema, dict), f"{name}.{direction} 不是 dict"
                    assert "type" in schema, f"{name}.{direction} 缺少 type: {schema}"

            # hello 卡取 methods
            async with websockets.connect(f"ws://{svc.addr}/spv2", max_size=None) as ws:
                await _native_hello(ws)
                # send hello to get card
                hello_call = spv2.new_call(
                    work=spv2.new_id(),
                    from_=spv2.service_ref("verify-probe"),
                    to=spv2.service_ref("embedding"),
                    method="hello",
                    body={"protocol": spv2.PROTOCOL_VERSION, "capabilities": ["msgpack", "json"]},
                )
                await ws.send(spv2.encode(hello_call))
                reply = spv2.decode(await asyncio.wait_for(ws.recv(), TIMEOUT))
                card_body = spv2.decode_body(reply.body)
                hello_card = card_body.get("card", {})
                hello_methods = hello_card.get("methods", [])
                hello_names = {m["name"] for m in hello_methods}
                assert hello_names == set(reg_methods.keys()), (
                    f"hello 卡 methods({sorted(hello_names)}) != 注册 methods({sorted(reg_methods.keys())})"
                )

                # 核对 method 的 Schema 具体内容
                for name in reg_methods:
                    reg_m = reg_methods[name]
                    hello_m = next(m for m in hello_methods if m["name"] == name)
                    for direction in ("input", "output"):
                        assert hello_m[direction]["type"] == "object", (
                            f"{name}.{direction} type 应为 object: {hello_m[direction]}"
                        )

        finally:
            await svc.stop()
        await center.stop()

    run(scenario)


def test_verify_embed_method_schemas_have_type() -> None:
    """embed method 的 input/output 是带 type 且 properties 非空的 dict。"""

    async def scenario() -> None:
        center = VerifyStubCenter()
        url = await center.start()
        svc = make_service(url)
        await svc.start()
        try:
            await wait_until(lambda: len(center.native_registrations) > 0, 5, "注册到达")

            reg = center.native_registrations[0]
            embed = next(m for m in reg["methods"] if m["name"] == "embed")

            # input 带 type=object, properties 有 texts
            inp = embed["input"]
            assert inp["type"] == "object"
            assert "texts" in inp.get("properties", {}), f"input.properties 缺 texts: {inp}"
            texts_schema = inp["properties"]["texts"]
            assert texts_schema["type"] == "array"
            assert texts_schema.get("items", {}).get("type") == "string"

            # output 带 type=object, properties 有 vectors/dim/model
            out = embed["output"]
            assert out["type"] == "object"
            assert "vectors" in out.get("properties", {}), f"output.properties 缺 vectors: {out}"
            assert "dim" in out.get("properties", {})
            assert "model" in out.get("properties", {})

        finally:
            await svc.stop()
        await center.stop()

    run(scenario)