"""纯 Python Ed25519（RFC 8032）与 hello 签名对象的字节级测试。

不联网、不依赖第三方密码库：只用 RFC 8032 §7 的公开测试向量与手写字节。
"""

from __future__ import annotations

import pytest

from sump_embedding import ed25519

# RFC 8032 §7.1 TEST 1（空消息）与 TEST 2（单字节消息 0x72）。
SEED_1 = bytes.fromhex("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60")
PUB_1 = bytes.fromhex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
SIG_1 = bytes.fromhex(
    "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd2"
    "5bf5f0595bbe24655141438e7a100b"
)

SEED_2 = bytes.fromhex("4ccd089b28ff96da9db6c346ec114e0f5b8a319f35aba624da8cf6ed4fb8a6fb")
PUB_2 = bytes.fromhex("3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c")
MSG_2 = bytes.fromhex("72")
SIG_2 = bytes.fromhex(
    "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c"
    "387b2eaeb4302aeeb00d291612bb0c00"
)


def test_rfc8032_test1_empty_message() -> None:
    """TEST 1：种子 → 公钥、空消息签名逐字节一致，且能验签。"""
    assert ed25519.public_key(SEED_1) == PUB_1
    assert ed25519.sign(SEED_1, b"") == SIG_1
    assert ed25519.verify(PUB_1, b"", SIG_1) is True


def test_rfc8032_test2_nonempty_message() -> None:
    """TEST 2：非空消息（0x72）——保证「对消息字节签名」而不只是对空串正确。"""
    assert ed25519.public_key(SEED_2) == PUB_2
    assert ed25519.sign(SEED_2, MSG_2) == SIG_2
    assert ed25519.verify(PUB_2, MSG_2, SIG_2) is True


def test_tampered_byte_fails_verification() -> None:
    """篡改签名 / 消息 / 公钥的任一字节都必须验不过（逐位置遍历前 8 字节与末尾）。"""
    for pos in list(range(8)) + [31, 32, 63]:
        bad_sig = bytearray(SIG_2)
        bad_sig[pos] ^= 0x01
        assert ed25519.verify(PUB_2, MSG_2, bytes(bad_sig)) is False, f"签名第 {pos} 字节被篡改仍验过"

    bad_pub = bytearray(PUB_2)
    bad_pub[0] ^= 0x01
    assert ed25519.verify(bytes(bad_pub), MSG_2, SIG_2) is False

    assert ed25519.verify(PUB_2, b"\x73", SIG_2) is False
    assert ed25519.verify(PUB_2, b"", SIG_2) is False


def test_verify_rejects_bad_shapes_and_noncanonical_s() -> None:
    """长度不符、S 未约减（可延展）、S 全零但 R 不对——一律 False，不抛异常。"""
    assert ed25519.verify(PUB_2[:-1], MSG_2, SIG_2) is False
    assert ed25519.verify(PUB_2, MSG_2, SIG_2[:-1]) is False
    assert ed25519.verify(b"", MSG_2, SIG_2) is False
    # S + L：与 SIG_2 等价但编码不同（延展签名），必须拒绝。
    s = int.from_bytes(SIG_2[32:], "little")
    malleable = SIG_2[:32] + (s + ed25519.L).to_bytes(32, "little")
    assert ed25519.verify(PUB_2, MSG_2, malleable) is False
    # R 不是曲线上的点：全 0xFF 的 y 坐标不合法。
    assert ed25519.verify(PUB_2, MSG_2, b"\xff" * 32 + SIG_2[32:]) is False


def test_sign_rejects_non_bytes_message() -> None:
    """签名对象只能是原始字节：传字符串 / 字典直接报错（不允许偷偷序列化）。"""
    with pytest.raises(TypeError):
        ed25519.sign(SEED_1, "hello")  # type: ignore[arg-type]
    with pytest.raises(TypeError):
        ed25519.sign(SEED_1, {"name": "x"})  # type: ignore[arg-type]


def test_seed_length_is_checked() -> None:
    with pytest.raises(ValueError):
        ed25519.public_key(SEED_1 + b"\x00")
    with pytest.raises(ValueError):
        ed25519.sign(SEED_1[:-1], b"")


# ---------- hello 签名对象的字节布局 ----------


def test_hello_sign_bytes_layout() -> None:
    """utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)：NUL 分隔、无任何序列化。"""
    got = ed25519.hello_sign_bytes("embedding", "AAAABBBBCCCCDDDDEEEEEE", "1700000000")
    assert got == b"embedding\x00AAAABBBBCCCCDDDDEEEEEE\x001700000000"
    # 与逐个字段拼接等价；既不是 JSON，也不是 msgpack。
    assert got.count(b"\x00") == 2
    assert b'{"name"' not in got


def test_hello_sig_is_over_raw_bytes_not_reserialized_map() -> None:
    """签名 / 验签走同一份字节：改 ts / nonce / name 任一字段都验不过。"""
    seed, name, nonce, ts = SEED_2, "embedding", ed25519.b64url_encode(bytes(range(16))), "1700000000"
    sig = ed25519.sign_hello(seed, name, nonce, ts)
    pub = ed25519.public_key(seed)
    assert ed25519.verify_hello(pub, name, nonce, ts, sig) is True
    assert ed25519.verify_hello(pub, "other", nonce, ts, sig) is False
    assert ed25519.verify_hello(pub, name, nonce, "1700000001", sig) is False
    assert ed25519.verify_hello(pub, name, nonce + "A", ts, sig) is False
    # 签名文本必须是无填充 base64url。
    assert "=" not in sig
    assert ed25519.verify_hello(pub, name, nonce, ts, sig + "=") is False
    assert ed25519.verify_hello(pub, name, nonce, ts, "not base64url!") is False


# ---------- base64url 助手 ----------


def test_b64url_roundtrip_without_padding() -> None:
    for size in (0, 1, 15, 16, 31, 32, 63, 64):
        raw = bytes(range(size))
        text = ed25519.b64url_encode(raw)
        assert "=" not in text and "+" not in text and "/" not in text
        assert ed25519.b64url_decode(text) == raw


def test_b64url_decode_is_strict() -> None:
    with pytest.raises(ValueError):
        ed25519.b64url_decode("AAAA=")  # 带填充
    with pytest.raises(ValueError):
        ed25519.b64url_decode("AA+A")  # 标准 base64 的 '+'，不是 url 字母表
    with pytest.raises(ValueError):
        ed25519.b64url_decode("not base64url!")
