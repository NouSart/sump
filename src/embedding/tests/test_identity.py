"""签名密钥与注册令牌的测试：生成 / 复用 / 坏文件 / 只放内存 / 令牌读取。

全部落在 pytest 的临时目录里：不碰仓库的 data/，不联网。
"""

from __future__ import annotations

import os
import time
from pathlib import Path

import pytest

from sump_embedding import ed25519
from sump_embedding.identity import SigningIdentity, default_key_file, read_enroll_token


def test_default_key_file_follows_service_name() -> None:
    assert default_key_file("embedding") == os.path.join("data", "keys", "embedding.key")
    assert default_key_file("svc-x").endswith("svc-x.key")


def test_generate_then_reuse_same_identity(tmp_path: Path) -> None:
    """不存在则生成；第二次启动读同一个文件 → 公钥不变（名册里的公钥才能对上）。"""
    key_file = tmp_path / "keys" / "embedding.key"
    first = SigningIdentity.load("embedding", str(key_file))
    assert key_file.exists()
    raw = ed25519.b64url_decode(key_file.read_text(encoding="utf-8").strip())
    assert len(raw) == ed25519.SEED_SIZE

    second = SigningIdentity.load("embedding", str(key_file))
    assert second.public_key == first.public_key
    assert second.public_key_b64 == ed25519.b64url_encode(first.public_key)
    # 公钥确实是这把种子推出来的（而不是随便一串字节）。
    assert first.public_key == ed25519.public_key(first.seed)


def test_corrupt_key_file_fails_without_rewriting(tmp_path: Path) -> None:
    """内容坏了必须报错，且原文件一个字节都不改（不静默换身份）。"""
    key_file = tmp_path / "bad.key"
    for content in ("not base64url!", ed25519.b64url_encode(b"\x00" * 31), ed25519.b64url_encode(b"\x00" * 33)):
        key_file.write_text(content, encoding="utf-8")
        with pytest.raises(RuntimeError):
            SigningIdentity.load("embedding", str(key_file))
        assert key_file.read_text(encoding="utf-8") == content


def test_dash_means_memory_only(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    """`-key -`：每次启动都是新身份，且不在磁盘上留下任何文件。"""
    monkeypatch.chdir(tmp_path)
    one = SigningIdentity.load("embedding", "-")
    two = SigningIdentity.load("embedding", "-")
    assert one.public_key != two.public_key
    assert one.key_file == "-"
    assert list(tmp_path.iterdir()) == []


def test_hello_auth_shape_and_signature() -> None:
    """hello.auth 四字段齐全；nonce 是 16 字节随机数的 base64url；同一把密钥可验签。"""
    identity = SigningIdentity.load("embedding", "-")
    auth = identity.hello_auth()
    assert set(auth) == {"name", "ts", "nonce", "sig"}
    assert auth["name"] == "embedding"
    assert auth["ts"].isdigit() and abs(int(auth["ts"]) - int(time.time())) <= 2
    assert len(ed25519.b64url_decode(auth["nonce"])) == 16
    assert ed25519.verify_hello(identity.public_key, "embedding", auth["nonce"], auth["ts"], auth["sig"])
    # 每次握手 nonce 不同（防重放的前提）。
    assert identity.hello_auth()["nonce"] != auth["nonce"]
    # 换名字 / 换 ts 都验不过：签名覆盖的正是这四个字段里的三个。
    assert not ed25519.verify_hello(identity.public_key, "other", auth["nonce"], auth["ts"], auth["sig"])
    assert not ed25519.verify_hello(
        identity.public_key, "embedding", auth["nonce"], str(int(auth["ts"]) + 1), auth["sig"]
    )


# ---------- 注册令牌文件 ----------


def test_read_enroll_token(tmp_path: Path) -> None:
    assert read_enroll_token("") is None
    token_file = tmp_path / "embedding.token"
    token_file.write_text("  tok-abc\n", encoding="utf-8")
    assert read_enroll_token(str(token_file)) == "tok-abc"


def test_read_enroll_token_missing_and_empty_fail(tmp_path: Path) -> None:
    """配了令牌文件却读不到 / 读出来是空 → 报错（不静默降级成无令牌注册）。"""
    with pytest.raises(RuntimeError, match="读注册令牌文件"):
        read_enroll_token(str(tmp_path / "absent.token"))
    empty = tmp_path / "empty.token"
    empty.write_text(" \n\t\n", encoding="utf-8")
    with pytest.raises(RuntimeError, match="为空"):
        read_enroll_token(str(empty))
