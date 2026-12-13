// 本机单主人登录（第四步 D）：主人令牌的常量时间比较、会话 Cookie 的签名 / 校验，
// 以及「同一会话复用同一枚能力令牌」的会话登记簿。
//
// 分工：
//   - 主人令牌（data/bootstrap/owner.token，设置中心引导时生成）是**唯一的登录凭据**；
//     门户只做常量时间比较，不保存它的明文、不写日志、不回显。
//   - 登录成功后种一枚 HttpOnly 的会话 Cookie：值 = base64url(载荷) + "." + base64url(HMAC-SHA256)。
//     签名密钥由门户自己的 Ed25519 私钥种子派生（HKDF 用 HMAC 代替：种子只在这里被单向揉一次），
//     与 hello.auth / 能力令牌的签名用途互相独立——同一把种子在不同用途上不共用密钥材料。
//   - Cookie 只携带「会话标识 + 起止时间」，**不带**能力令牌：能力令牌留在服务端登记簿里，
//     按会话取用（同一会话复用同一枚，到期即弃）。这样浏览器里拿不到可重放的帧头令牌。
//
// 为什么 Cookie 不设 Secure：门户在本机以 http://127.0.0.1:<port>/ 提供页面（不是 https），
// 带 Secure 的 Cookie 浏览器根本不会回传，等于登录永远不生效。SameSite=Strict + 门户的
// Host/Origin 信任栅栏是这道门的实际边界（见 portal.ts 的 checkRequestTrust）。
import { createHash, createHmac, timingSafeEqual } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { decodeBase64URL, encodeBase64URL } from './auth.ts';
import { OwnerCaps, signCapability } from './caps.ts';
import { RoleOwner, newID, type SessionClaims } from './protocol.ts';

/** 主人令牌文件的默认位置（相对进程工作目录，与 Go 骨架的引导布局一致）。 */
export const DefaultOwnerTokenFile = join('data', 'bootstrap', 'owner.token');

/** 会话 Cookie 的名字。 */
export const SessionCookieName = 'sump_owner';

/** 会话与能力令牌的有效期：12 小时（协议规定）。 */
export const SessionTTLSeconds = 12 * 60 * 60;

/** 门户会话的主体标识（本机单主人模式：这台机器上只有一个主人）。 */
export const LocalOwnerSubject = 'local-owner';

/** 登记簿上限：本机单主人只会有个位数会话，超出说明有人在刷登录接口。 */
const maxSessions = 256;

/** 主人令牌比较的结果：'unreadable' 表示文件读不到 / 为空（配置问题，不是令牌错）。 */
export type OwnerTokenVerdict = 'ok' | 'mismatch' | 'unreadable';

/** PortalSession 是一条已登录的会话：能力令牌在服务端，浏览器只拿得到 Cookie。 */
export interface PortalSession {
  /** 会话标识（Cookie 载荷里的 jti）。 */
  id: string;
  subject: string;
  role: string;
  issuedAtMS: number;
  expiresAtMS: number;
  /** 这枚会话复用的能力令牌（同一次登录内不变）。 */
  cap: string;
}

/** 一次登录的结果：Cookie 值 + 服务端会话（含能力令牌）。 */
export interface IssuedSession {
  cookie: string;
  session: PortalSession;
}

export interface PortalSessionsOptions {
  /** 门户的服务名：能力令牌的 iss（取自配置，不写死）。 */
  issuer: string;
  /** 门户的 Ed25519 私钥种子（与 hello.auth 同一把身份，用途各自派生）。 */
  seed: Uint8Array;
  /** 主人令牌文件路径。登录时**每次**重读：轮换令牌不必重启门户。 */
  ownerTokenFile: string;
  log: (m: string) => void;
  /** 时钟（测试注入）；缺省 Date.now。 */
  now?: () => number;
  /** 会话有效期；缺省 12 小时。 */
  ttlMS?: number;
}

/** constantTimeEqual 用「先摘要再比」的方式做常量时间比较：长度不同也不早退。 */
function constantTimeEqual(a: string, b: string): boolean {
  const ha = createHash('sha256').update(a, 'utf8').digest();
  const hb = createHash('sha256').update(b, 'utf8').digest();
  return timingSafeEqual(ha, hb);
}

/** readCookieValue 从 Cookie 头里取某个名字的值；没有就返回 undefined（不做解码：值是无填充 base64url）。 */
export function readCookieValue(header: string | undefined, name: string): string | undefined {
  if (header === undefined || header === '') return undefined;
  for (const part of header.split(';')) {
    const eq = part.indexOf('=');
    if (eq < 0) continue;
    if (part.slice(0, eq).trim() !== name) continue;
    return part.slice(eq + 1).trim();
  }
  return undefined;
}

/** parseSessionClaims 校验 Cookie 载荷的形状；不合法返回 null（不猜、不补默认值）。 */
function parseSessionClaims(payload: string): SessionClaims | null {
  let raw: unknown;
  try {
    raw = JSON.parse(payload);
  } catch {
    return null;
  }
  if (raw === null || typeof raw !== 'object') return null;
  const o = raw as Record<string, unknown>;
  if (o.v !== 1) return null;
  if (typeof o.sub !== 'string' || o.sub === '') return null;
  if (typeof o.iat !== 'number' || typeof o.exp !== 'number') return null;
  if (typeof o.jti !== 'string' || o.jti === '') return null;
  return { v: 1, sub: o.sub, iat: o.iat, exp: o.exp, jti: o.jti };
}

/**
 * PortalSessions 是门户的登录 / 会话 / 能力令牌登记簿（进程内，重启即清空）。
 *
 * 内存登记簿是刻意的：登出能真正作废令牌（不用等 12 小时），进程重启后一律要求重新登录。
 */
export class PortalSessions {
  private readonly issuer: string;
  private readonly seed: Uint8Array;
  private readonly ownerTokenFile: string;
  private readonly log: (m: string) => void;
  private readonly now: () => number;
  private readonly ttlMS: number;
  /** Cookie 签名密钥：由门户种子单向派生，与帧头令牌的签名用途隔开。 */
  private readonly cookieKey: Buffer;
  private readonly sessions = new Map<string, PortalSession>();

  constructor(opts: PortalSessionsOptions) {
    this.issuer = opts.issuer;
    this.seed = opts.seed;
    this.ownerTokenFile = opts.ownerTokenFile;
    this.log = opts.log;
    this.now = opts.now ?? Date.now;
    this.ttlMS = opts.ttlMS ?? SessionTTLSeconds * 1000;
    this.cookieKey = createHmac('sha256', opts.seed).update('sump-portal-session-cookie-v1').digest();
  }

  /** ownerTokenPath 是配置里的文件路径（提示语只写路径，绝不写内容）。 */
  get ownerTokenPath(): string {
    return this.ownerTokenFile;
  }

  /**
   * verifyOwnerToken 与主人令牌文件做常量时间比较。
   *
   * 每次登录都重读文件：轮换令牌（重新引导）后不必重启门户。读不到 / 为空回 'unreadable'，
   * 与「令牌不正确」区分开——前者是配置问题，要指向文件而不是让用户反复试错。
   */
  verifyOwnerToken(token: string): OwnerTokenVerdict {
    let want: string;
    try {
      want = readFileSync(this.ownerTokenFile, 'utf8').trim();
    } catch {
      return 'unreadable';
    }
    if (want === '') return 'unreadable';
    if (token === '') return 'mismatch';
    return constantTimeEqual(token, want) ? 'ok' : 'mismatch';
  }

  /** issue 为一次成功登录建立会话：签一枚会话 Cookie + 一枚能力令牌（12 小时）。 */
  issue(): IssuedSession {
    const now = this.now();
    const claims: SessionClaims = {
      v: 1,
      sub: LocalOwnerSubject,
      iat: Math.floor(now / 1000),
      exp: Math.floor((now + this.ttlMS) / 1000),
      jti: newID(),
    };
    const payload = JSON.stringify(claims);
    const cookie = `${encodeBase64URL(Buffer.from(payload, 'utf8'))}.${this.cookieSignature(payload)}`;
    const session: PortalSession = {
      id: claims.jti,
      subject: claims.sub,
      role: RoleOwner,
      issuedAtMS: claims.iat * 1000,
      expiresAtMS: claims.exp * 1000,
      cap: signCapability(this.seed, {
        v: 1,
        iss: this.issuer,
        sub: claims.sub,
        role: RoleOwner,
        caps: [...OwnerCaps],
        exp: claims.exp,
        jti: newID(),
      }),
    };
    this.prune();
    this.sessions.set(session.id, session);
    return { cookie, session };
  }

  /**
   * read 校验 Cookie 并取出会话；验签不过 / 过期 / 登出过一律返回 null。
   *
   * 先验签再解析载荷：伪造的 Cookie 连 JSON 都不会被解析。签名比较是常量时间的。
   * 会话还必须仍在登记簿里——登出与进程重启都靠这一条让旧 Cookie 立刻失效。
   */
  read(cookieHeader: string | undefined): PortalSession | null {
    const raw = readCookieValue(cookieHeader, SessionCookieName);
    if (raw === undefined) return null;
    const dot = raw.indexOf('.');
    if (dot <= 0 || dot !== raw.lastIndexOf('.')) return null;
    const payloadBytes = decodeBase64URL(raw.slice(0, dot));
    if (payloadBytes === null) return null;
    const sigText = raw.slice(dot + 1);
    if (decodeBase64URL(sigText) === null) return null;
    const payload = payloadBytes.toString('utf8');
    if (!constantTimeEqual(sigText, this.cookieSignature(payload))) return null;
    const claims = parseSessionClaims(payload);
    if (claims === null) return null;
    if (claims.exp * 1000 <= this.now()) {
      this.sessions.delete(claims.jti);
      return null;
    }
    return this.sessions.get(claims.jti) ?? null;
  }

  /** revoke 作废一条会话（登出）：此后同一枚 Cookie 不再被承认，能力令牌也随会话一起消失。 */
  revoke(sessionId: string): void {
    this.sessions.delete(sessionId);
  }

  /**
   * setCookie 生成登录用的 Set-Cookie 值。
   *
   * HttpOnly 挡住页面脚本；SameSite=Strict 让跨站请求带不上它；Path=/ 覆盖所有 API。
   * 不设 Secure：门户跑在本机 http 上（见文件头注释）。
   */
  setCookie(value: string, maxAgeSeconds = SessionTTLSeconds): string {
    return [
      `${SessionCookieName}=${value}`,
      'Path=/',
      'HttpOnly',
      'SameSite=Strict',
      `Max-Age=${String(maxAgeSeconds)}`,
    ].join('; ');
  }

  /** clearCookie 生成登出用的 Set-Cookie 值（同名、立即过期）。 */
  clearCookie(): string {
    return this.setCookie('', 0);
  }

  /** size 是登记簿里现有会话数（测试用来确认过期条目会被清理）。 */
  get size(): number {
    return this.sessions.size;
  }

  private cookieSignature(payload: string): string {
    return encodeBase64URL(createHmac('sha256', this.cookieKey).update(payload, 'utf8').digest());
  }

  /** prune 丢掉过期会话；仍然超上限时从最早过期的开始丢（有界内存，不无界增长）。 */
  private prune(): void {
    const now = this.now();
    for (const [id, s] of this.sessions) {
      if (s.expiresAtMS <= now) this.sessions.delete(id);
    }
    if (this.sessions.size < maxSessions) return;
    const ordered = [...this.sessions.values()].sort((a, b) => a.expiresAtMS - b.expiresAtMS);
    for (const s of ordered) {
      if (this.sessions.size < maxSessions) break;
      this.sessions.delete(s.id);
      this.log('会话登记簿已满：丢弃最早的会话（需要重新登录）');
    }
  }
}
