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
