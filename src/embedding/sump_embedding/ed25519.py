"""纯 Python 的 Ed25519（RFC 8032）——不依赖任何第三方包，只用标准库 hashlib。

来源与口径：
- 曲线方程与编解码逐字节遵循 RFC 8032 §5.1（edwards25519：-x² + y² = 1 + d·x²·y²，
  d = -121665/121666 mod p，p = 2²⁵⁵ - 19）；点运算用 Hisil–Wong–Carter–Dawson
  的扩展坐标公式（"Twisted Edwards Curves Revisited", 2008，a = -1 的 add-2008-hwcd-3
  与 dbl-2008-hwcd），因此签名 / 验签的中间量全部是整数，不做逐点求逆。
- 私钥是 32 字节种子（RFC 8032 §5.1.5 的 clamp 由 SHA-512(seed) 前 32 字节给出），
  公钥 32 字节，签名 64 字节（R || S，S 小端）。
- 签名对象永远是**调用方给的原始字节**；本模块不做序列化，也不接受「对象」。

为什么自己写：embedding 的离线构建与测试不允许引入需要编译的包（cryptography /
pynacl 都会带来二进制轮子或 C 工具链）。本模块只依赖 hashlib。

安全口径：常数时间不是本实现的目标（服务端验签验的是对端签名，攻击者拿不到本
进程的时序优势；Python 整数运算本身也不是常数时间）。但**不做宽松解析**：
长度不符、S ≥ L（可延展签名）、点编码非规范或不在曲线上，一律判失败。

本文件必须保持简短，改动请先用 RFC 8032 第 7 节的测试向量复核（见 tests/test_ed25519.py）。
"""

from __future__ import annotations

import base64
import hashlib
import re

# ---------- 曲线常量（RFC 8032 §5.1） ----------

P = 2**255 - 19
L = 2**252 + 27742317777372353535851937790883648493  # 群的阶（= 基点的阶）
D = (-121665 * pow(121666, P - 2, P)) % P
SQRT_M1 = pow(2, (P - 1) // 4, P)

SEED_SIZE = 32
PUBLIC_KEY_SIZE = 32
SIGNATURE_SIZE = 64

# 基点 B：y = 4/5，x 取偶（RFC 8032 §5.1：x 恢复出来后按 sign=0 取）。
_BASE_Y = 4 * pow(5, P - 2, P) % P


def _recover_x(y: int, sign: int) -> int | None:
    """由 y 与 x 的最低比特恢复 x；不是曲线上的点时返回 None（RFC 8032 §5.1.3）。"""
    if y >= P:
        return None
    xx = (y * y - 1) * pow(D * y * y + 1, P - 2, P) % P
    x = pow(xx, (P + 3) // 8, P)
    if (x * x - xx) % P != 0:
        x = x * SQRT_M1 % P
    if (x * x - xx) % P != 0:
        return None
    if x == 0 and sign:
        return None  # RFC 8032：x = 0 时 sign 必须为 0
    if (x & 1) != sign:
        x = P - x
    return x


_BASE = (_recover_x(_BASE_Y, 0), _BASE_Y, 1, _recover_x(_BASE_Y, 0) * _BASE_Y % P)

# 扩展坐标 (X, Y, Z, T)：x = X/Z，y = Y/Z，x·y = T/Z。
_IDENTITY = (0, 1, 1, 0)


def _point_add(p: tuple[int, int, int, int], q: tuple[int, int, int, int]) -> tuple[int, int, int, int]:
    """add-2008-hwcd-3（a = -1）：两倍 d 已并进常量。"""
    x1, y1, z1, t1 = p
    x2, y2, z2, t2 = q
    a = (y1 - x1) * (y2 - x2) % P
    b = (y1 + x1) * (y2 + x2) % P
    c = 2 * D * t1 * t2 % P
    d = 2 * z1 * z2 % P
    e = b - a
    f = d - c
    g = d + c
    h = b + a
    return (e * f % P, g * h % P, f * g % P, e * h % P)


def _point_double(p: tuple[int, int, int, int]) -> tuple[int, int, int, int]:
    """dbl-2008-hwcd（a = -1）：E = H - (X1+Y1)²。"""
    x, y, z, _t = p
    a = x * x % P
    b = y * y % P
    c = 2 * z * z % P
    e = (a + b - (x + y) * (x + y)) % P
    g = a - b
    f = c + g
    h = a + b
    return (e * f % P, g * h % P, f * g % P, e * h % P)


def _scalar_mult(scalar: int, point: tuple[int, int, int, int]) -> tuple[int, int, int, int]:
    """标量乘：从最高位开始的 double-and-add（scalar 已约减到 < L 时最快）。"""
    result = _IDENTITY
    for bit in bin(scalar)[2:]:
        result = _point_double(result)
        if bit == "1":
            result = _point_add(result, point)
    return result


def _point_equal(p: tuple[int, int, int, int], q: tuple[int, int, int, int]) -> bool:
    """投影坐标比较（交叉相乘，避免求逆）：x1/z1 == x2/z2 且 y1/z1 == y2/z2。"""
    x1, y1, z1, _t1 = p
    x2, y2, z2, _t2 = q
    return (x1 * z2 - x2 * z1) % P == 0 and (y1 * z2 - y2 * z1) % P == 0


def _encode_point(p: tuple[int, int, int, int]) -> bytes:
    """点 → 32 字节：y 的 255 位小端，最高位放 x 的最低位（RFC 8032 §5.1.2）。"""
    x, y, z, _t = p
    zinv = pow(z, P - 2, P)
    x = x * zinv % P
    y = y * zinv % P
    return (y | ((x & 1) << 255)).to_bytes(PUBLIC_KEY_SIZE, "little")


def _decode_point(raw: bytes) -> tuple[int, int, int, int]:
    """32 字节 → 点；长度不符、非规范编码、不在曲线上都抛 ValueError。"""
    if len(raw) != PUBLIC_KEY_SIZE:
        raise ValueError(f"Ed25519 点应为 {PUBLIC_KEY_SIZE} 字节，实际 {len(raw)} 字节")
    y = int.from_bytes(raw, "little")
    sign = y >> 255
    y &= (1 << 255) - 1
    x = _recover_x(y, sign)
    if x is None:
        raise ValueError("Ed25519 点不在曲线上")
    return (x, y, 1, x * y % P)


def _clamp(seed: bytes) -> tuple[int, bytes]:
    """种子 → (私钥标量 a, 签名随机前缀 prefix)：RFC 8032 §5.1.5 的 clamp。"""
    if len(seed) != SEED_SIZE:
        raise ValueError(f"Ed25519 私钥种子应为 {SEED_SIZE} 字节，实际 {len(seed)} 字节")
    h = hashlib.sha512(seed).digest()
    a = bytearray(h[:32])
    a[0] &= 248
    a[31] &= 127
    a[31] |= 64
    return int.from_bytes(a, "little"), h[32:]


def _secret_scalar(seed: bytes) -> tuple[int, bytes, bytes]:
    """种子 → (标量 a, 前缀, 公钥)。"""
    a, prefix = _clamp(seed)
    return a, prefix, _encode_point(_scalar_mult(a, _BASE))


def public_key(seed: bytes) -> bytes:
    """32 字节种子 → 32 字节公钥。"""
    return _secret_scalar(seed)[2]


def sign(seed: bytes, message: bytes) -> bytes:
    """用 32 字节种子对**原始字节** message 签名，返回 64 字节签名（R || S）。"""
    if not isinstance(message, (bytes, bytearray, memoryview)):
        raise TypeError("Ed25519 只对原始字节签名（不接受已序列化的对象）")
    message = bytes(message)
    a, prefix, pub = _secret_scalar(seed)
    r = int.from_bytes(hashlib.sha512(prefix + message).digest(), "little") % L
    r_enc = _encode_point(_scalar_mult(r, _BASE))
    k = int.from_bytes(hashlib.sha512(r_enc + pub + message).digest(), "little") % L
    s = (r + k * a) % L
    return r_enc + s.to_bytes(32, "little")


def verify(public: bytes, message: bytes, signature: bytes) -> bool:
    """用 32 字节公钥校验 64 字节签名；任何不合法的形状 / 编码都返回 False。"""
    if not isinstance(public, (bytes, bytearray, memoryview)) or len(public) != PUBLIC_KEY_SIZE:
        return False
    if not isinstance(signature, (bytes, bytearray, memoryview)) or len(signature) != SIGNATURE_SIZE:
        return False
    if not isinstance(message, (bytes, bytearray, memoryview)):
        return False
    public, signature, message = bytes(public), bytes(signature), bytes(message)
    s = int.from_bytes(signature[32:], "little")
    if s >= L:
        return False  # 可延展签名：S 必须已约减
    try:
        a_point = _decode_point(public)
        r_point = _decode_point(signature[:32])
    except ValueError:
        return False
    k = int.from_bytes(hashlib.sha512(signature[:32] + public + message).digest(), "little") % L
    return _point_equal(_scalar_mult(s, _BASE), _point_add(r_point, _scalar_mult(k, a_point)))


# ---------- base64url（无填充）编码助手（三个语言共用同一口径） ----------

_B64URL_ALPHABET = re.compile(r"[A-Za-z0-9_-]*")


def b64url_encode(raw: bytes) -> str:
    """字节 → 无填充 base64url（RFC 4648 §5；不带 '=' 填充）。"""
    return base64.urlsafe_b64encode(raw).decode("ascii").rstrip("=")


def b64url_decode(text: str) -> bytes:
    """无填充 base64url → 字节；带填充、含非法字符都抛 ValueError（不做宽松解析）。"""
    if not isinstance(text, str):
        raise ValueError(f"base64url 应为字符串，实际 {type(text).__name__}")
    if "=" in text:
        raise ValueError("base64url 不得带 '=' 填充")
    if not _B64URL_ALPHABET.fullmatch(text):
        # 标准 base64 的 '+' / '/' 不在 url 字母表里：必须显式拒绝，
        # 不能指望解码器的 altchars 替我们把关。
        raise ValueError(f"base64url 含字母表之外的字符: {text!r}")
    try:
        return base64.b64decode(text + "=" * (-len(text) % 4), altchars=b"-_", validate=True)
    except Exception as err:
        raise ValueError(f"不是合法的 base64url: {text!r}") from err


# ---------- hello.auth 的签名对象（与 Go 侧 spv2.HelloSignBytes 逐字节一致） ----------


def hello_sign_bytes(name: str, nonce: str, ts: str) -> bytes:
    """hello 认证签名覆盖的字节对象：utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)。

    NUL 是分隔符：三个字段分别是服务名、base64url 的 16 字节随机数、十进制 Unix 秒，
    都不含 NUL，因此拼接无歧义。签名与验签都只能从这里取字节——不允许任一实现
    自己拼接，更不允许对 Map 重新序列化后再签（跨语言必然漂移）。
    """
    return b"\x00".join((name.encode("utf-8"), nonce.encode("utf-8"), ts.encode("utf-8")))


def sign_hello(seed: bytes, name: str, nonce: str, ts: str) -> str:
    """用种子对 hello 认证载荷签名，返回无填充 base64url 的签名。"""
    return b64url_encode(sign(seed, hello_sign_bytes(name, nonce, ts)))


def verify_hello(public: bytes, name: str, nonce: str, ts: str, sig: str) -> bool:
    """用公钥（32 字节原值）校验 hello 认证签名（无填充 base64url 文本）。"""
    try:
        raw = b64url_decode(sig)
    except ValueError:
        return False
    return verify(public, hello_sign_bytes(name, nonce, ts), raw)
