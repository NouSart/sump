"""连接认证（第四步 B）的 Python 侧接线测试：注册载荷的 pubkey / enroll_token、出站 hello.auth。

假中心复用 test_service.StubCenter（进程内 /spv2，不联网）；密钥与令牌全部落在 pytest 的
临时目录里。验签用同一个纯 Python Ed25519 实现，但签名对象独立按协议拼一遍——
避免「调用处与验签处共用同一个错误」。
"""

from __future__ import annotations

import asyncio
import logging
import time
from pathlib import Path

import pytest

from sump_embedding import ed25519, spv2
from sump_embedding.center import CenterLink
from sump_embedding.identity import SigningIdentity
from test_service import TIMEOUT, StubCenter, make_service, wait_until

log = logging.getLogger("embedding-conn-auth-test")


def _tamper_last_byte(data: bytes) -> bytes:
    """构造「确实改过一个字节」的篡改版本：翻转末字节的最低位。

    不能用「替换成某个固定字符」来构造变异：原字节恰好等于它时消息没变，
    验签自然成功，断言就变成靠数据运气（ts 以 0 结尾时正是这种情况）。
    这里翻转比特，保证构造出的消息与原消息不同，并当场断言这一点。
    """
    assert data, "空消息无从篡改"
    tampered = data[:-1] + bytes([data[-1] ^ 0x01])
    assert tampered != data, "篡改后的消息必须与原消息至少差一个字节"
    return tampered


def _link(identity: SigningIdentity | None = None, enroll_token: str | None = None) -> CenterLink:
    return CenterLink(
        name="svc-a",
        center_url="ws://127.0.0.1:9999/spv2",
        self_url="ws://127.0.0.1:9999/spv2",
        description="夹具服务",
        settings=[],
        heartbeat_ms=15000,
        log=logging.getLogger("test"),
        identity=identity,
        enroll_token=enroll_token,
    )


# ---------- 注册载荷的加法字段 ----------


def test_register_payload_carries_pubkey_and_token() -> None:
    identity = SigningIdentity.load("svc-a", "-")
    link = _link(identity, "tok-abc")
    payload = link.register_payload()
    assert payload["name"] == "svc-a"
    assert payload["pubkey"] == identity.public_key_b64
    assert len(ed25519.b64url_decode(payload["pubkey"])) == 32
    assert payload["enroll_token"] == "tok-abc"
    # 令牌只走注册帧；名册卡片（register 回复）不归本服务构造，这里只保证载荷形状。
    assert spv2.decode_body(link.register_frame().body) == payload


def test_register_payload_omits_optional_fields_when_absent() -> None:
    """没配身份 / 令牌文件时键都不出现：老中心看到的载荷形状不变。"""
    payload = _link().register_payload()
    assert "pubkey" not in payload
    assert "enroll_token" not in payload
    # 令牌配了但身份缺失属于装配错误，正常路径不会出现；此处只钉住「没有就不发空键」。
    assert set(payload) == {"name", "addr", "title", "description", "settings", "heartbeat_ms"}


# ---------- 出站 hello.auth ----------


def test_hello_frame_carries_verifiable_auth() -> None:
    identity = SigningIdentity.load("svc-a", "-")
    link = _link(identity)
    body = spv2.decode_body(link.hello_frame().body)
    assert isinstance(body, dict)
    assert body["actor"]["id"] == "svc-a"
    auth = body["auth"]
    assert set(auth) == {"name", "ts", "nonce", "sig"}
    assert auth["name"] == body["actor"]["id"]
    assert auth["ts"].isdigit() and abs(int(auth["ts"]) - int(time.time())) <= 300
    assert len(ed25519.b64url_decode(auth["nonce"])) == 16

    # 独立按协议拼签名对象，再用公钥验签（名字与实现同源，字节对象独立复核）。
    message = auth["name"].encode() + b"\x00" + auth["nonce"].encode() + b"\x00" + auth["ts"].encode()
    assert ed25519.verify(identity.public_key, message, ed25519.b64url_decode(auth["sig"]))
    # 改任一字段都验不过：篡改版本由 _tamper_last_byte 构造，保证真的改了字节。
    assert not ed25519.verify(identity.public_key, _tamper_last_byte(message), ed25519.b64url_decode(auth["sig"]))


def test_hello_without_identity_has_no_auth() -> None:
    """没有签名身份（老装配 / 单元夹具）时 hello 载荷形状不变。"""
    body = spv2.decode_body(_link().hello_frame().body)
    assert "auth" not in body
    assert body["actor"]["id"] == "svc-a"


# ---------- 端到端：Service → 假中心 ----------


def test_service_registers_pubkey_and_signs_each_hello(tmp_path: Path) -> None:
    async def scenario() -> None:
        token_file = tmp_path / "embedding.token"
        token_file.write_text("  tok-abc\n", encoding="utf-8")
        center = StubCenter()
        url = await center.start()
        svc = make_service(url, key_file=str(tmp_path / "embedding.key"), enroll_file=str(token_file))
        await svc.start()
        try:
            reg = center.registrations[0]
            assert svc.identity is not None
            assert reg["pubkey"] == svc.identity.public_key_b64
            assert reg["enroll_token"] == "tok-abc"

            # 出站 hello.auth：用注册载荷里上报的那把公钥验签。
            assert center.hellos, "没有收到 hello"
            auth = center.hellos[0]["auth"]
            assert auth["name"] == "embedding" == center.hellos[0]["actor"]["id"]
            assert ed25519.verify_hello(
                ed25519.b64url_decode(reg["pubkey"]), auth["name"], auth["nonce"], auth["ts"], auth["sig"]
            )

            # 重连会重新握手：nonce 每次不同，签名同样可验。
            await center.drop_all()
            await wait_until(lambda: len(center.hellos) >= 2, 8, "重连后的 hello")
            second = center.hellos[1]["auth"]
            assert second["nonce"] != auth["nonce"]
            assert ed25519.verify_hello(
                ed25519.b64url_decode(reg["pubkey"]), second["name"], second["nonce"], second["ts"], second["sig"]
            )
            # 同一份密钥文件重启 → 公钥不变（名册里的公钥才对得上）。
            restarted = SigningIdentity.load("embedding", str(tmp_path / "embedding.key"))
            assert restarted.public_key_b64 == reg["pubkey"]
        finally:
            await svc.stop()
        await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT + 5))


def test_service_without_enroll_file_omits_token(tmp_path: Path) -> None:
    async def scenario() -> None:
        center = StubCenter()
        url = await center.start()
        svc = make_service(url, key_file=str(tmp_path / "embedding.key"))
        await svc.start()
        try:
            reg = center.registrations[0]
            assert "enroll_token" not in reg
            assert reg["pubkey"]
        finally:
            await svc.stop()
        await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


# ---------- 启动失败：引导材料坏了就停 ----------


def test_missing_enroll_file_fails_startup(tmp_path: Path) -> None:
    async def scenario() -> None:
        center = StubCenter()
        url = await center.start()
        svc = make_service(
            url,
            key_file=str(tmp_path / "embedding.key"),
            enroll_file=str(tmp_path / "absent.token"),
        )
        try:
            with pytest.raises(RuntimeError, match="读注册令牌文件"):
                await svc.start()
            assert center.registrations == [], "令牌文件缺失时不应发生注册"
        finally:
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_corrupt_key_file_fails_startup(tmp_path: Path) -> None:
    key_file = tmp_path / "embedding.key"
    key_file.write_text("not base64url!", encoding="utf-8")

    async def scenario() -> None:
        center = StubCenter()
        url = await center.start()
        svc = make_service(url, key_file=str(key_file))
        try:
            with pytest.raises(RuntimeError, match="不是无填充 base64url"):
                await svc.start()
            assert center.registrations == []
        finally:
            await svc.stop()
            await center.stop()

    asyncio.run(asyncio.wait_for(scenario(), TIMEOUT))


def test_config_and_flags_default_to_no_auth_material() -> None:
    """默认值保持原样：没有密钥文件路径、没有令牌文件（行为与接入认证之前一致）。"""
    from sump_embedding.__main__ import parse_args
    from sump_embedding.service import Config

    assert Config().key_file == "" and Config().enroll_file == ""
    args = parse_args([])
    assert args.key == "" and args.enroll == ""
    assert parse_args(["-key", "-", "-enroll", "tok.file"]).enroll == "tok.file"
    # 启动参数与监听地址的默认值没被顺手改掉。
    assert parse_args([]).addr == "127.0.0.1:9601"
    assert parse_args([]).center == "ws://127.0.0.1:9000/spv2"


def test_auth_mode_defaults_to_strict() -> None:
    """鉴权口径默认即严格：Config 与 -auth-mode 的缺省都是 strict；off 只能显式指定。"""
    from sump_embedding import spv2
    from sump_embedding.__main__ import parse_args
    from sump_embedding.service import Config

    assert Config().auth_mode == spv2.AUTH_MODE_STRICT
    assert Config().auth_mode != spv2.AUTH_MODE_OFF, "off 不能是缺省（仅供本地调试）"
    assert parse_args([]).auth_mode == spv2.AUTH_MODE_STRICT
    assert parse_args(["-auth-mode", "off"]).auth_mode == spv2.AUTH_MODE_OFF
