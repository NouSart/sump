// SUMP 协议 DTO（TypeScript 侧）：名册 / 设置等载荷的形状，以及消息 id 与帧字节工具。
// v1 信封（register / jump / response …）已删除——出站与入站只走 SPv2.1 原生帧（见 spv2.ts）。
import { randomBytes } from 'node:crypto';

/** MethodSchema 是 spv2.Method 的线上形状（名册 methods[] 与 hello 卡共用）。 */
export interface MethodSchema {
  name: string;
  shape?: string;
  version?: number;
  tool?: boolean;
  idempotent?: boolean;
  idempotency_ttl_ms?: number;
  streaming?: boolean;
  long_running?: boolean;
  batchable?: boolean;
  timeout_ms?: number;
  description?: string;
  input?: Record<string, unknown>;
  output?: Record<string, unknown>;
}

export interface Setting {
  key: string;
  default?: string;
  readonly?: boolean;
  secret?: boolean;
  set?: boolean;
  /** 给**人**看的部分（可选）：中文名、说明、控件类型、枚举候选、数字单位。 */
  label?: string;
  hint?: string;
  kind?: string;
  options?: string[];
  unit?: string;
}

export interface RegisterPayload {
  name: string;
  addr: string;
  title?: string;
  description?: string;
  /** 完整 method 声明（含 input/output JSON Schema）；只增不改，老中心忽略。 */
  methods?: MethodSchema[];
  settings?: Setting[];
  heartbeat_ms?: number;
  /**
   * 注册令牌明文（来自引导生成的 data/bootstrap/<服务名>.token）。
   * 鉴权严格时中心用它和登记的哈希做常量时间比对；off 模式下忽略。
   * 它只出现在注册帧里，**不进名册**（ServiceCard 不带它）。
   */
  enroll_token?: string;
  /** 本服务的 Ed25519 验签公钥：32 字节、无填充 base64url（RFC 8032）。空 = 未提供。 */
  pubkey?: string;
  /**
   * 名册卡片上的能力标签（第四步 D）：门户声明 `portal`——表示「可以替自己的主体签发
   * 能力令牌」。缺省时不发该键（只增不改）。
   */
  capabilities?: string[];
}

export interface ServiceCard {
  name: string;
  addr: string;
  title?: string;
  description?: string;
  /** 完整 method 声明（含 input/output JSON Schema）：名册里唯一的能力清单。 */
  methods?: MethodSchema[];
  heartbeat_ms?: number;
  /** 该服务的 Ed25519 验签公钥（32 字节、无填充 base64url）；空 = 未登记。 */
  pubkey?: string;
  /** 该服务的能力标签（例如门户 / qq 的 `portal`）：名册公开，供执行类服务核对签发资格。 */
  capabilities?: string[];
}

/**
 * hello 载荷里的连接认证（可选字段 auth 的形状）。
 *
 * 签名的字节对象是 utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)（见 auth.ts 的
 * helloSignBytes）；四个字段都必填：缺任一字段在服务端算认证失败，不是「部分认证」。
 */
export interface HelloAuth {
  name: string;
  /** Unix 秒的十进制 ASCII。 */
  ts: string;
  /** 16 字节随机数的无填充 base64url。 */
  nonce: string;
  /** Ed25519 签名的无填充 base64url。 */
  sig: string;
}

export interface RosterPayload {
  services: ServiceCard[];
  revision: number;
}

export interface SettingView {
  key: string;
  value: string;
  default: string;
  overridden: boolean;
  // 秘密项：值由服务自己持有，中心只回「有没有值」（secret/set），value 恒空；
  // 只读项：值来自服务启动参数，面板只展示不可改（readonly）；
  // actual：服务自报的实际值（与 value 不一致 = 服务侧自己变了）；reported 区分"没报过"与"报了空值"。
  secret?: boolean;
  set?: boolean;
  readonly?: boolean;
  actual?: string;
  reported?: boolean;
  label?: string;
  hint?: string;
  kind?: string;
  options?: string[];
}

export interface ServiceSettings {
  service: string;
  settings?: SettingView[];
}

export interface SettingsResult {
  services: ServiceSettings[];
}

// SettingResultView 是一次下发中单个设置项的结果（settings 事件）。
export interface SettingResultView {
  key: string;
  value?: string;
  ok?: boolean;
  error?: string;
}

// SettingsEventView 是 settings 事件载荷（中心 → 各服务广播；面板转 SSE）。
export interface SettingsEventView {
  cause?: string;
  service?: string;
  results?: SettingResultView[];
}

// ---- 帧级能力令牌（第四步 D）：载荷类型与能力名 ----
//
// 线上形状是帧头 `cap`（字符串，见 spv2.ts 的 Frame）：base64url(payload) + "." + base64url(sig)，
// 两边都是无填充 base64url，签名对象是**原样的 payload 字节**（与 src/protocol/capability.go 同口径）。
// payload 是 UTF-8 的 JSON，字段与顺序就是下面 CapabilityClaims 的字段顺序：
// 签发方按这个顺序只编码一次，验签方只验字节——**不得**解码后重新序列化再验签
// （跨语言的键序 / 空白不一致，等于各算一个签名）。签发与验签见 caps.ts。
//
// 能力名是跨服务契约：签发方与校验方必须用同一套字符串，改名等于改协议（只增不改）。

/** 允许执行命令（shell 的 run / batch 的 run / mcp 的导入方法）。 */
export const CapShell = 'shell';
/** 允许写改文件（files 的写入类方法）。 */
export const CapFilesWrite = 'files.write';
/** 允许管理操作（设置中心的 set_setting / reset_setting 与各服务的 configure）。 */
export const CapAdmin = 'admin';
/** 允许裁决审批（approval 的决定入口）。 */
export const CapApprove = 'approve';
/** 允许跨会话读。 */
export const CapSessionRead = 'session.read';
/** 允许跨会话写。 */
export const CapSessionWrite = 'session.write';

/** 主人角色：可以持有任何能力（具体授予什么仍由 caps 决定）。 */
export const RoleOwner = 'owner';
/** 群友等受限主体：只能持有 GuestForbiddenCaps 之外的能力。 */
export const RoleGuest = 'guest';

/** CapabilityClaims 是能力令牌的载荷（帧头 cap 的 payload 解码后的形状）。 */
export interface CapabilityClaims {
  /** 载荷版本，目前恒为 1。 */
  v: number;
  /** 签发者服务名：必须是该 work 的入口服务，或等于调用方自己的连接身份。 */
  iss: string;
  /** 主体标识（门户的本机主人是 local-owner）。 */
  sub: string;
  /** 角色：owner 或 guest。 */
  role: string;
  /** 能力名列表（见 CapShell 等常量）。 */
  caps: string[];
  /** 过期时刻（Unix 秒）：now >= exp 即过期。 */
  exp: number;
  /** 这条令牌的随机标识（审计与去重）。 */
  jti: string;
}

/**
 * SessionClaims 是门户会话 Cookie 的载荷（Cookie 的口径见 sessions.ts）。
 * iat / exp 都是 Unix 秒；jti 同时是服务端会话登记簿的键（登出即作废）。
 */
export interface SessionClaims {
  v: number;
  sub: string;
  iat: number;
  exp: number;
  jti: string;
}

const ID_ALPHABET = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

// newID 生成 ULID 形态的消息 / 链路 id（26 字符：48 位毫秒时间 + 80 位随机）。
export function newID(): string {
  let t = Date.now();
  let time = '';
  for (let i = 0; i < 10; i++) {
    time = ID_ALPHABET.charAt(t % 32) + time;
    t = Math.floor(t / 32);
  }
  const rnd = randomBytes(16);
  let suffix = '';
  for (let i = 0; i < 16; i++) {
    suffix += ID_ALPHABET.charAt((rnd[i] ?? 0) % 32);
  }
  return time + suffix;
}

// frameBytes 把 WS 帧（Buffer / ArrayBuffer / 分片数组）统一为字节视图。
export function frameBytes(data: unknown): Uint8Array {
  if (Buffer.isBuffer(data)) return data;
  if (data instanceof Uint8Array) return data;
  if (data instanceof ArrayBuffer) return new Uint8Array(data);
  if (Array.isArray(data)) return Buffer.concat(data as Buffer[]);
  throw new Error('未知的帧数据类型');
}
