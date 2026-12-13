"""服务的 Ed25519 签名身份与注册令牌（连接认证的启动侧，口径与 Go 骨架 src/service/auth.go 一致）。

- **签名密钥**：`key_file` 优先，空 = `data/keys/<服务名>.key`；`-` 表示只放内存。
  文件内容是 32 字节种子的无填充 base64url。文件不存在则生成（目录 0700 / 文件 0600）；
  存在但内容不是 32 字节种子 → 抛错，**绝不静默重新生成**——重新生成会让名册里登记的
  公钥对不上，等于悄悄换了一把身份。
- **hello.auth**：每次握手现生成 nonce（16 字节随机数的 base64url）与 ts（Unix 秒的
  十进制 ASCII），签名对象由 `ed25519.hello_sign_bytes` 唯一给出。
- **注册令牌**：`enroll_file` 为空 = 注册载荷不带 `enroll_token`；配了却读不到 / 读出来
  是空 → 抛错（不静默降级成无令牌注册，那会在严格中心上变成一条看不见的失败）。
"""

from __future__ import annotations

import logging
import os
import time
from pathlib import Path

from . import ed25519

# hello.auth.nonce 的随机字节数（协议规定：16 字节随机数的无填充 base64url）。
HELLO_NONCE_BYTES = 16

DEFAULT_KEY_DIR = "data"
DEFAULT_KEY_SUBDIR = "keys"


def default_key_file(name: str) -> str:
    """本服务的默认签名密钥文件：data/keys/<服务名>.key（相对进程工作目录）。"""
    return os.path.join(DEFAULT_KEY_DIR, DEFAULT_KEY_SUBDIR, f"{name}.key")


class SigningIdentity:
    """一把 Ed25519 签名密钥 + 服务名：出站 hello.auth 的唯一来源。"""

    def __init__(self, name: str, seed: bytes, key_file: str) -> None:
        if len(seed) != ed25519.SEED_SIZE:
            raise ValueError(f"签名密钥种子应为 {ed25519.SEED_SIZE} 字节，实际 {len(seed)} 字节")
        self.name = name
        self.key_file = key_file
        self._seed = bytes(seed)
        self._public = ed25519.public_key(self._seed)

    # ---------- 对外 ----------

    @property
    def seed(self) -> bytes:
        """32 字节私钥种子（只在内存里；不要写进日志 / 协议载荷）。"""
        return self._seed

    @property
    def public_key(self) -> bytes:
        """32 字节公钥原值。"""
        return self._public

    @property
    def public_key_b64(self) -> str:
        """公钥（32 字节、无填充 base64url）：注册载荷与名册里的形式。"""
        return ed25519.b64url_encode(self._public)

    def hello_auth(self, *, now: float | None = None) -> dict:
        """生成 hello 载荷里的 auth = {name, ts, nonce, sig}；nonce 每次都新生成。"""
        nonce = ed25519.b64url_encode(os.urandom(HELLO_NONCE_BYTES))
        ts = str(int(time.time() if now is None else now))
        sig = ed25519.sign_hello(self._seed, self.name, nonce, ts)
        return {"name": self.name, "ts": ts, "nonce": nonce, "sig": sig}

    # ---------- 加载 / 生成 ----------

    @classmethod
    def load(cls, name: str, key_file: str = "", log: logging.Logger | None = None) -> "SigningIdentity":
        """按 key_file 加载或生成签名密钥；任何失败都抛 RuntimeError（由启动方决定退出）。"""
        path = key_file or default_key_file(name)
        if path == "-":
            identity = cls(name, os.urandom(ed25519.SEED_SIZE), path)
            if log is not None:
                log.info(
                    "签名密钥只放内存（-key -）：公钥 %s，重启后身份会变（仅本机调试）",
                    identity.public_key_b64,
                )
            return identity
        try:
            text = Path(path).read_text(encoding="utf-8")
        except FileNotFoundError:
            return cls._generate(name, path, log)
        except OSError as err:
            raise RuntimeError(f"读签名密钥文件 {path} 失败: {err}") from err
        try:
            seed = ed25519.b64url_decode(text.strip())
        except ValueError as err:
            raise RuntimeError(f"签名密钥文件 {path} 不是无填充 base64url: {err}") from err
        if len(seed) != ed25519.SEED_SIZE:
            raise RuntimeError(
                f"签名密钥文件 {path} 应为 {ed25519.SEED_SIZE} 字节种子，实际 {len(seed)} 字节"
            )
        identity = cls(name, seed, path)
        if log is not None:
            log.info("签名密钥: %s（公钥 %s）", path, identity.public_key_b64)
        return identity

    @classmethod
    def _generate(cls, name: str, path: str, log: logging.Logger | None) -> "SigningIdentity":
        """生成一把新密钥并落盘（目录 0700、文件 0600；先写临时文件再换名）。"""
        seed = os.urandom(ed25519.SEED_SIZE)
        identity = cls(name, seed, path)
        directory = os.path.dirname(path)
        if directory:
            try:
                os.makedirs(directory, mode=0o700, exist_ok=True)
            except OSError as err:
                raise RuntimeError(f"创建签名密钥目录 {directory} 失败: {err}") from err
        tmp = f"{path}.tmp{os.getpid()}"
        try:
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                fh.write(ed25519.b64url_encode(seed))
            os.replace(tmp, path)
        except OSError as err:
            try:
                os.unlink(tmp)
            except OSError:
                pass
            raise RuntimeError(f"写签名密钥文件 {path} 失败: {err}") from err
        if log is not None:
            # Windows 上 os.chmod 只能设置只读位、设不了 ACL：如实提示，别让人误以为已按账户收口。
            log.info(
                "已生成签名密钥 %s（公钥 %s；请确认该文件仅本机当前用户可读）",
                path,
                identity.public_key_b64,
            )
        return identity


def read_enroll_token(path: str) -> str | None:
    """读取注册令牌文件（去掉首尾空白）；path 为空返回 None，读不到 / 为空抛 RuntimeError。"""
    if not path:
        return None
    try:
        text = Path(path).read_text(encoding="utf-8")
    except OSError as err:
        raise RuntimeError(f"读注册令牌文件 {path} 失败: {err}") from err
    token = text.strip()
    if not token:
        raise RuntimeError(f"注册令牌文件 {path} 为空")
    return token
