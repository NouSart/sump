// 连接认证（第四步 B 的门户侧）：签名密钥、注册令牌、hello.auth 的签名与验签。
//
// 与 Go 侧一一对应：src/spv2/hello_auth.go（签名对象与校验口径）、src/service/auth.go
// （密钥文件、出站签名、入站验签与连接身份）。三种语言必须按同一份字节算签名：
//
//	utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)
//
// **不得**对 Map / JSON 重新序列化后再签名——跨语言重排一次字段就对不上。
// 私钥种子、公钥、签名在线上与文件中一律用无填充的 base64url。
//
// 分工与 Go 同一取向：本文件的 HelloAuthenticator 只做「与名册无关」的检查
// （字段完整、ts 窗口、nonce 去重）；与名册有关的验签由注入的 HelloVerifier 完成
// （门户在 app.ts 里用名册公钥验签，见 verifyRosterHello）。
import {
  createPrivateKey,
  createPublicKey,
  generateKeyPairSync,
  randomBytes,
  sign,
  verify,
  type KeyObject,
} from 'node:crypto';
import { mkdirSync, readFileSync, renameSync, unlinkSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import type { HelloAuth } from './protocol.ts';

/** 入站连接认证的两种模式。 */
export type AuthMode = 'strict' | 'off';

/**
 * 过渡期默认值：与 Go 骨架的 TransitionalDefaultAuthMode 一致。
 * B 步先把密钥、签名、验签与连接身份做出来；测试迁移完成后再改成 strict。
 */
export const DefaultAuthMode: AuthMode = 'off';

/** parseAuthMode 把命令行取值解析成认证模式；非法值报错（不静默退回默认）。 */
export function parseAuthMode(raw: string): AuthMode {
  if (raw === 'strict' || raw === 'off') return raw;
  throw new Error(`未知的连接认证模式 ${JSON.stringify(raw)}（只接受 strict / off）`);
}

/** hello.auth.ts 与本地时间允许的最大偏差（协议：±300 秒）。 */
export const helloAuthMaxSkewSeconds = 300;
/** nonce 去重窗口：窗口内重复出现的 nonce 一律拒（重放防护）。 */
export const helloAuthNonceTTLMS = 10 * 60 * 1000;

/** nonce 缓存上限：有界缓存，不能被对端用无限 nonce 撑爆内存。 */
const helloNonceCap = 4096;
/** hello.auth.nonce 的随机字节数（协议规定 16 字节的 base64url）。 */
const helloNonceBytes = 16;

const ed25519SeedBytes = 32;
const ed25519PublicKeyBytes = 32;
const ed25519SignatureBytes = 64;

// Ed25519 的 DER 前缀：只给 Node 一个「原始 32 字节种子 / 公钥」的形状。
// PKCS#8（私钥）：SEQUENCE{version, AlgorithmIdentifier(1.3.101.112), OCTET STRING{OCTET STRING{seed}}}
const pkcs8Ed25519Prefix = Buffer.from('302e020100300506032b657004220420', 'hex');
// SubjectPublicKeyInfo（公钥）：SEQUENCE{AlgorithmIdentifier(1.3.101.112), BIT STRING{pub}}
const spkiEd25519Prefix = Buffer.from('302a300506032b6570032100', 'hex');

/** encodeBase64URL 输出无填充 base64url（线上与文件里统一的编码）。 */
export function encodeBase64URL(bytes: Uint8Array): string {
  return Buffer.from(bytes).toString('base64url');
}

/**
 * decodeBase64URL 严格解码无填充 base64url；不合法返回 null。
 *
 * 为什么要自己校验字符集并回环比对：Node 的解码器对杂字符是宽容的，
 * 直接把 `not-base64url!` 解成几个字节就会把「坏文件」当成合法密钥。
 */
export function decodeBase64URL(text: string): Buffer | null {
  if (text === '' || !/^[A-Za-z0-9_-]+$/.test(text)) return null;
  const buf = Buffer.from(text, 'base64url');
  return buf.length > 0 && buf.toString('base64url') === text ? buf : null;
}

/**
 * helloSignBytes 返回 hello 认证签名覆盖的字节对象：
 *
 *	utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)
 *
 * 这是签名对象的唯一来源：签名与验签都从这里取字节，任何实现都不许自己拼接。
 * NUL 是分隔符，三个字段各自不含 NUL 时才无歧义（base64url 与十进制秒都不会出现 NUL）。
 */
export function helloSignBytes(name: string, nonce: string, ts: string): Buffer {
  return Buffer.concat([
    Buffer.from(name, 'utf8'),
    Buffer.from([0]),
    Buffer.from(nonce, 'utf8'),
    Buffer.from([0]),
    Buffer.from(ts, 'utf8'),
  ]);
}

/** ed25519PrivateKeyFromSeed 把 32 字节种子装成 node:crypto 的私钥对象。 */
export function ed25519PrivateKeyFromSeed(seed: Uint8Array): KeyObject {
  if (seed.length !== ed25519SeedBytes) {
    throw new Error(`Ed25519 私钥种子应为 ${ed25519SeedBytes} 字节，实际 ${seed.length} 字节`);
  }
  return createPrivateKey({
    key: Buffer.concat([pkcs8Ed25519Prefix, Buffer.from(seed)]),
    format: 'der',
    type: 'pkcs8',
  });
}

/** ed25519PublicKeyFromRaw 把 32 字节公钥装成 node:crypto 的公钥对象；长度不对返回 null。 */
export function ed25519PublicKeyFromRaw(pub: Uint8Array): KeyObject | null {
  if (pub.length !== ed25519PublicKeyBytes) return null;
  try {
    return createPublicKey({
      key: Buffer.concat([spkiEd25519Prefix, Buffer.from(pub)]),
      format: 'der',
      type: 'spki',
    });
  } catch {
    return null;
  }
}

/** publicKeyBase64URL 返回种子对应的 Ed25519 公钥（32 字节、无填充 base64url）。 */
export function publicKeyBase64URL(seed: Uint8Array): string {
  const der = createPublicKey(ed25519PrivateKeyFromSeed(seed)).export({ format: 'der', type: 'spki' });
  return encodeBase64URL(der.subarray(der.length - ed25519PublicKeyBytes));
}

/** signHello 用私钥种子签 hello 认证载荷，返回无填充 base64url 的签名。 */
export function signHello(seed: Uint8Array, name: string, nonce: string, ts: string): string {
  return encodeBase64URL(sign(null, helloSignBytes(name, nonce, ts), ed25519PrivateKeyFromSeed(seed)));
}

/**
 * verifyHello 用公钥（32 字节原值，不是文本）校验 hello 认证签名。
 *
 * 公钥长度不对、签名不是无填充 base64url、签名长度不对、验签不过，一律返回 false：
 * 这些都是「验不过」，不区分原因，也不把解析细节漏给对端。
 */
export function verifyHello(pub: Uint8Array, name: string, nonce: string, ts: string, sig: string): boolean {
  const key = ed25519PublicKeyFromRaw(pub);
  if (key === null) return false;
  const raw = decodeBase64URL(sig);
  if (raw === null || raw.length !== ed25519SignatureBytes) return false;
  try {
    return verify(null, helloSignBytes(name, nonce, ts), key, raw);
  } catch {
    return false;
  }
}

/** 签名密钥：私钥种子只留在内存里，公钥随注册载荷上报、并用于本机自检。 */
export interface SigningKey {
  seed: Uint8Array;
  /** 无填充 base64url（32 字节公钥）。 */
  publicKey: string;
  /** 密钥文件路径；'-' 表示只在内存（重启即换身份）。 */
  file: string;
}

/** defaultKeyFile 是密钥文件的默认位置（与 Go 骨架同口径，相对进程工作目录）。 */
export function defaultKeyFile(name: string): string {
  return join('data', 'keys', `${name}.key`);
}

/** generateSeed 用 node:crypto 生成一把 Ed25519 密钥并取出 32 字节种子。 */
function generateSeed(): Buffer {
  const { privateKey } = generateKeyPairSync('ed25519');
  const der = privateKey.export({ format: 'der', type: 'pkcs8' });
  return Buffer.from(der.subarray(der.length - ed25519SeedBytes));
}

/**
 * readKeyFile 读取已有密钥文件；文件不存在返回 undefined（交由调用方生成）。
 *
 * 内容不是 32 字节种子的无填充 base64url 时**报错**——绝不静默重新生成：
 * 重新生成会让名册里登记的公钥对不上，等于悄悄换了一把身份。
 */
function readKeyFile(path: string): Buffer | undefined {
  let raw: string;
  try {
    raw = readFileSync(path, 'utf8');
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === 'ENOENT') return undefined;
    throw new Error(`读签名密钥文件 ${path} 失败: ${String(err)}`);
  }
  const text = raw.trim();
  const seed = decodeBase64URL(text);
  if (seed === null) throw new Error(`签名密钥文件 ${path} 不是无填充 base64url`);
  if (seed.length !== ed25519SeedBytes) {
    throw new Error(`签名密钥文件 ${path} 应为 ${ed25519SeedBytes} 字节种子，实际 ${seed.length} 字节`);
  }
  return seed;
}

/**
 * writeKeyFile 落盘私钥种子（目录 0700、文件 0600）。
 *
 * 先写同目录的临时文件再改名：并发启动（或测试同时起多个门户）时，另一方
 * 不会读到半个文件；Windows 上 chmod 只能设置只读位、设置不了 ACL，这里不做
 * 有风险的权限改动，只在日志里如实提示由谁负责收口。
 */
function writeKeyFile(path: string, seed: Uint8Array): void {
  const dir = dirname(path);
  mkdirSync(dir, { recursive: true, mode: 0o700 });
  const tmp = `${path}.${process.pid}.${randomBytes(4).toString('hex')}.tmp`;
  try {
    writeFileSync(tmp, encodeBase64URL(seed), { mode: 0o600 });
    renameSync(tmp, path);
  } catch (err) {
    try {
      unlinkSync(tmp);
    } catch {
      // 尽力清理，不掩盖原始错误
    }
    throw new Error(`写签名密钥文件 ${path} 失败: ${String(err)}`);
  }
}

/**
 * loadOrCreateSigningKey 加载或生成签名密钥（幂等）。
 *
 * path === '-' 时只放内存（本机调试 / 测试用）；否则不存在就生成并落盘，
 * 存在就读取——坏文件直接让启动失败，不静默替换身份。
 */
export function loadOrCreateSigningKey(path: string, log: (m: string) => void): SigningKey {
  if (path === '-') {
    const seed = generateSeed();
    log('签名密钥只在内存里（-key -）：重启会换身份，仅限本机调试');
    return { seed, publicKey: publicKeyBase64URL(seed), file: '-' };
  }
  const existing = readKeyFile(path);
  if (existing !== undefined) {
    return { seed: existing, publicKey: publicKeyBase64URL(existing), file: path };
  }
  const seed = generateSeed();
  writeKeyFile(path, seed);
  const publicKey = publicKeyBase64URL(seed);
  log(`已生成签名密钥 ${path}（公钥 ${publicKey}；Windows 上未设置 ACL，请确认该文件仅本机当前用户可读）`);
  return { seed, publicKey, file: path };
}

/** readEnrollToken 读取注册令牌文件（去首尾空白）；读不到或为空直接报错。 */
export function readEnrollToken(path: string): string {
  let raw: string;
  try {
    raw = readFileSync(path, 'utf8');
  } catch (err) {
    throw new Error(`读注册令牌文件 ${path} 失败: ${String(err)}`);
  }
  const text = raw.trim();
  if (text === '') throw new Error(`注册令牌文件 ${path} 为空`);
  return text;
}

/** 认证载荷的生成：每次握手现算（ts 与 nonce 都不能复用）。 */
export function signHelloAuth(name: string, seed: Uint8Array): HelloAuth {
  const nonce = encodeBase64URL(randomBytes(helloNonceBytes));
  const ts = String(Math.floor(Date.now() / 1000));
  return { name, ts, nonce, sig: signHello(seed, name, nonce, ts) };
}

/** 门户身份：私钥种子 + 公钥 + （可选的）注册令牌。 */
export interface PortalIdentity {
  name: string;
  key: SigningKey;
  /** 注册令牌明文；未配置令牌文件时为 undefined（注册载荷不带该字段）。 */
  enrollToken?: string;
  /** 出站连接的 hello.auth 签名器（每次握手现生成非 0x00 重复的 ts / nonce）。 */
  signHelloAuth: () => HelloAuth;
}

/**
 * loadPortalIdentity 装配门户身份：加载或生成签名密钥、读取注册令牌。
 *
 * 令牌文件配了却读不到 / 为空 → 抛错让启动失败，不静默降级成「无令牌注册」。
 */
export function loadPortalIdentity(opts: {
  name: string;
  keyFile?: string;
  enrollFile?: string;
  log: (m: string) => void;
}): PortalIdentity {
  const key = loadOrCreateSigningKey(opts.keyFile ?? defaultKeyFile(opts.name), opts.log);
  const enrollFile = opts.enrollFile ?? '';
  const enrollToken = enrollFile === '' ? undefined : readEnrollToken(enrollFile);
  const identity: PortalIdentity = {
    name: opts.name,
    key,
    signHelloAuth: () => signHelloAuth(opts.name, key.seed),
  };
  if (enrollToken !== undefined) identity.enrollToken = enrollToken;
  return identity;
}

/**
 * parseHelloAuth 把 hello 载荷里解码出来的 auth 字段转成 HelloAuth。
 *
 * 形状不对返回 undefined（由认证器按「auth 缺失 / 不完整」拒绝），
 * 这里不猜、不补默认值。
 */
export function parseHelloAuth(raw: unknown): HelloAuth | undefined {
  if (raw === null || typeof raw !== 'object') return undefined;
  const o = raw as Record<string, unknown>;
  if (
    typeof o.name !== 'string' ||
    typeof o.ts !== 'string' ||
    typeof o.nonce !== 'string' ||
    typeof o.sig !== 'string'
  ) {
    return undefined;
  }
  return { name: o.name, ts: o.ts, nonce: o.nonce, sig: o.sig };
}

/**
 * HelloNonceCache 是 nonce 的有界去重窗口：窗口内出现过的 nonce 一律拒。
 *
 * 认领口径与 Go 一致：收到就先占位，再验签。占位发生在验签之前，是为了不给
 * 「同一份 auth 换一次验签机会」的余地；代价是一次被拒的握手也会消耗掉自己的
 * nonce，这对一次性随机 nonce 没有影响。
 */
export class HelloNonceCache {
  private readonly seen = new Map<string, number>();
  private readonly now: () => number;

  constructor(now: () => number = Date.now) {
    this.now = now;
  }

  /** replay 判断 nonce 是否在窗口内出现过；没出现过就登记占位并返回 false。 */
  replay(nonce: string): boolean {
    const now = this.now();
    // 先清掉窗口外的条目：过期条目不能再挡住新 nonce，缓存也不会只增不减。
    for (const [k, at] of this.seen) {
      if (now - at >= helloAuthNonceTTLMS) this.seen.delete(k);
    }
    const at = this.seen.get(nonce);
    if (at !== undefined && now - at < helloAuthNonceTTLMS) return true;
    if (this.seen.size >= helloNonceCap) {
      // 满了：丢掉最旧的一条再登记。宁可让一条极旧的 nonce 提前失效，
      // 也不让缓存无界增长（重放窗口仍由 TTL 与 ts ±300 秒共同限定）。
      let oldestKey = '';
      let oldestAt = Number.POSITIVE_INFINITY;
      for (const [k, v] of this.seen) {
        if (v < oldestAt) {
          oldestKey = k;
          oldestAt = v;
        }
      }
      if (oldestKey !== '') this.seen.delete(oldestKey);
    }
    this.seen.set(nonce, now);
    return false;
  }

  /** size 是当前缓存条目数（测试用来确认窗口会清理、不会无界增长）。 */
  get size(): number {
    return this.seen.size;
  }
}

/** hello 认证要看的两件事：连接声明的 actor 名，以及载荷里的 auth。 */
export interface HelloContext {
  actor: string;
  auth?: HelloAuth;
}

/** 验签结果：{peer} 通过（连接身份 = peer），{denied} 拒绝（原因给日志与对端）。 */
export type HelloVerifyResult = { peer: string } | { denied: string };

/** HelloVerifier 用名册（或注册载荷）里的公钥验签，并决定连接身份。 */
export type HelloVerifier = (ctx: HelloContext) => HelloVerifyResult;

/**
 * HelloAuthenticator 是门户 /spv2 服务端的入站验签器（strict 模式才装配）。
 *
 * 顺序与 Go 的 authenticateHello 一致：字段完整 → ts 窗口 → nonce 去重 → 名册验签。
 * 所有失败都回 permission_denied：调用方要知道的是「这条连接没拿到身份」；
 * 消息里写明是字段缺失、时序超窗还是验签不过（时钟偏差是真实运维问题），
 * 但不写「这个名字有没有登记」这类名册信息。
 */
export class HelloAuthenticator {
  readonly verifier: HelloVerifier;
  private readonly now: () => number;
  private readonly nonces: HelloNonceCache;

  constructor(opts: { verifier: HelloVerifier; now?: () => number; nonces?: HelloNonceCache }) {
    this.verifier = opts.verifier;
    this.now = opts.now ?? Date.now;
    this.nonces = opts.nonces ?? new HelloNonceCache(this.now);
  }

  /** authenticate 做与名册无关的检查，然后把请求交给 verifier 验签。 */
  authenticate(ctx: HelloContext): HelloVerifyResult {
    const a = ctx.auth;
    if (a === undefined) return { denied: 'hello.auth 缺失：本服务要求连接认证' };
    if (a.name === '' || a.ts === '' || a.nonce === '' || a.sig === '') {
      return { denied: 'hello.auth 不完整：name/ts/nonce/sig 都必填' };
    }
    if (!/^\d+$/.test(a.ts)) {
      return { denied: `hello.auth.ts 必须是 Unix 秒的十进制 ASCII: ${a.ts}` };
    }
    const skewMS = this.now() - Number(a.ts) * 1000;
    if (skewMS > helloAuthMaxSkewSeconds * 1000 || skewMS < -helloAuthMaxSkewSeconds * 1000) {
      return { denied: `hello.auth.ts 与本地时间偏差超过 ${helloAuthMaxSkewSeconds} 秒` };
    }
    if (this.nonces.replay(a.nonce)) {
      return { denied: 'hello.auth.nonce 在 10 分钟内已经出现过（疑似重放）' };
    }
    return this.verifier(ctx);
  }
}
