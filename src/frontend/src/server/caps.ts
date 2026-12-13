// 帧级能力令牌（第四步 D 的门户侧）：签发 / 验签，以及「当前请求的会话令牌」到出站帧头的传递。
//
// 与 src/protocol/capability.go 一一对应（同一串字节、同一套能力名）：
//
//	base64url(payload) + "." + base64url(sig)      // 两边都是无填充 base64url
//	payload = {"v":1,"iss":…,"sub":…,"role":…,"caps":[…],"exp":<Unix 秒>,"jti":…}
//
// 签名对象是**原样的 payload 字节**：签发方只编码一次，验签方只验字节。Go 侧用
// json.Unmarshal 解析（不看键序），因此门户按协议字段顺序编码即可互通；反过来也一样——
// 谁都不许「解码成 Map 再序列化一遍」后验签（跨语言的键序 / 空白不同，等于各算一个签名）。
//
// 门户是签发方（iss = 门户的服务名，取自配置），也是「出站帧带哪枚令牌」的唯一来源：
// HTTP 请求进入时把该请求所属会话的令牌放进异步上下文（AsyncLocalStorage），出站调用
// （CenterLink / dialSPv2Once）从这里取。**没有**请求上下文的后台调用取到 undefined，
// 于是帧上不带 cap——后台任务不得伪造令牌（见 app.ts 里那几处调用的注释）。
import { AsyncLocalStorage } from 'node:async_hooks';
import { sign, verify } from 'node:crypto';
import { decodeBase64URL, ed25519PrivateKeyFromSeed, ed25519PublicKeyFromRaw, encodeBase64URL } from './auth.ts';
import { CapAdmin, CapApprove, CapFilesWrite, CapSessionRead, CapSessionWrite, CapShell, type CapabilityClaims } from './protocol.ts';

const ed25519SignatureBytes = 64;

/**
 * capabilityPayload 把载荷编码成签名对象（UTF-8 JSON，字段顺序 = 协议顺序）。
 *
 * 只在这里编码一次：签与验都以这串字节为准。caps 复制一份，避免调用方改数组后
 * 「以为改了令牌」（令牌是不可变的字符串，改数组只会让下一次编码与已签的那串不一致）。
 */
export function capabilityPayload(claims: CapabilityClaims): Buffer {
  const ordered = {
    v: claims.v,
    iss: claims.iss,
    sub: claims.sub,
    role: claims.role,
    caps: [...claims.caps],
    exp: claims.exp,
    jti: claims.jti,
  };
  return Buffer.from(JSON.stringify(ordered), 'utf8');
}

/**
 * signCapability 用 32 字节 Ed25519 种子签发一条能力令牌。
 *
 * 种子长度不对直接抛（ed25519PrivateKeyFromSeed 已经校验）：绝不回半条令牌或空签名——
 * 空签名永远验不过，等于把错误推给对端。
 */
export function signCapability(seed: Uint8Array, claims: CapabilityClaims): string {
  const payload = capabilityPayload(claims);
  const sig = sign(null, payload, ed25519PrivateKeyFromSeed(seed));
  return `${encodeBase64URL(payload)}.${encodeBase64URL(sig)}`;
}

/**
 * parseCapability 用 Ed25519 公钥（32 字节原值）验签并解析载荷；任何一步不过返回 null。
 *
 * 顺序是「切分 → 解码 → 验签 → 解析 JSON」：验签只看字节，解析是验过之后的事。
 * exp 不在这里检查（需要「现在几点」，由调用方判定），iss 是否可信（名册里有没有它的公钥、
 * 它是不是这个 work 的入口服务）同样由调用方判定：本函数只回答「这串字节是不是这把钥匙签的」。
 */
export function parseCapability(pub: Uint8Array, token: string): CapabilityClaims | null {
  const first = token.indexOf('.');
  if (first < 0 || first !== token.lastIndexOf('.')) return null;
  const payload = decodeBase64URL(token.slice(0, first));
  const sig = decodeBase64URL(token.slice(first + 1));
  if (payload === null || payload.length === 0) return null;
  if (sig === null || sig.length !== ed25519SignatureBytes) return null;
  const key = ed25519PublicKeyFromRaw(pub);
  if (key === null) return null;
  try {
    if (!verify(null, payload, key, sig)) return null;
  } catch {
    return null;
  }
  let raw: unknown;
  try {
    raw = JSON.parse(payload.toString('utf8'));
  } catch {
    return null;
  }
  if (raw === null || typeof raw !== 'object') return null;
  const o = raw as Record<string, unknown>;
  if (typeof o.v !== 'number' || typeof o.iss !== 'string' || typeof o.sub !== 'string') return null;
  if (typeof o.role !== 'string' || typeof o.exp !== 'number' || typeof o.jti !== 'string') return null;
  if (!Array.isArray(o.caps) || o.caps.some((c) => typeof c !== 'string')) return null;
  return { v: o.v, iss: o.iss, sub: o.sub, role: o.role, caps: o.caps as string[], exp: o.exp, jti: o.jti };
}

/**
 * OwnerCaps 是门户为主人签发的全部能力（与 D 阶段细则一致：六项）。
 *
 * 门户替本机主人出面：主人本人的请求可以执行命令、写文件、改设置、裁决审批、跨会话读写。
 */
export const OwnerCaps: readonly string[] = [
  CapShell,
  CapFilesWrite,
  CapAdmin,
  CapApprove,
  CapSessionRead,
  CapSessionWrite,
];

// 出站帧头的令牌传递：异步上下文（node:async_hooks，不引入第三方依赖）。
const outboundCap = new AsyncLocalStorage<string | undefined>();

/**
 * runWithOutboundCap 在「当前请求的会话令牌」下执行 fn：期间发起的出站调用会带上它。
 *
 * fn 可以是异步函数（返回 Promise）：上下文跟着这次请求的调用链走，请求结束即消失，
 * 不会漏进别的请求，也不会漏进与请求无关的后台回调。
 */
export function runWithOutboundCap<T>(cap: string | undefined, fn: () => T): T {
  return outboundCap.run(cap, fn);
}

/** currentOutboundCap 取当前请求的会话令牌；后台调用（无请求上下文）返回 undefined。 */
export function currentOutboundCap(): string | undefined {
  return outboundCap.getStore();
}
