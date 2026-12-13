// 连接认证的接线部分：注册载荷（enroll_token / pubkey）、出站 hello.auth 可验签、
// 入站 strict 验签与连接身份、off 模式行为不变。
//
// 出站验签故意**不复用**生产代码的拼字节函数：这里自己按协议拼
// utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts) 并用 node:crypto 验，
// 否则「签名与验签一起错」也能自洽地变绿。
import assert from 'node:assert/strict';
import { createPrivateKey, createPublicKey, generateKeyPairSync, randomBytes, verify } from 'node:crypto';
import { mkdtemp, writeFile } from 'node:fs/promises';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { decode, encode } from '@msgpack/msgpack';
import WebSocket, { WebSocketServer } from 'ws';
import { startFrontend, type FrontendConfig } from '../src/server/app.ts';
import { HelloAuthenticator, encodeBase64URL, signHello, signHelloAuth } from '../src/server/auth.ts';
import { frameBytes, newID } from '../src/server/protocol.ts';
import { createSPv2WSS, decodeFrame, encodeFrame, type Frame } from '../src/server/spv2.ts';
import { StubNativeCenter } from './stub-native-center.ts';
import { sleep, waitFor } from './util.ts';

const silent = (): void => {};

// ---------- 密钥与签名助手（全部自己算，不复用生产的拼字节 / 装载代码） ----------

const pkcs8Prefix = Buffer.from('302e020100300506032b657004220420', 'hex');
const spkiPrefix = Buffer.from('302a300506032b6570032100', 'hex');

interface KeyPair {
  seed: Buffer;
  /** 原始 32 字节公钥。 */
  pub: Buffer;
  /** 无填充 base64url 公钥。 */
  pubB64: string;
}

function newKeyPair(): KeyPair {
  const { privateKey } = generateKeyPairSync('ed25519');
  const der = privateKey.export({ format: 'der', type: 'pkcs8' });
  const seed = Buffer.from(der.subarray(der.length - 32));
  return { seed, ...pubFromSeed(seed) };
}

function pubFromSeed(seed: Buffer): { pub: Buffer; pubB64: string } {
  const priv = createPrivateKey({ key: Buffer.concat([pkcs8Prefix, seed]), format: 'der', type: 'pkcs8' });
  const der = createPublicKey(priv).export({ format: 'der', type: 'spki' });
  const pub = Buffer.from(der.subarray(der.length - 32));
  return { pub, pubB64: pub.toString('base64url') };
}

// authBytes 按协议拼签名字节（与生产代码无关的第二份实现，用来独立验签）。
function authBytes(name: string, nonce: string, ts: string): Buffer {
  return Buffer.concat([
    Buffer.from(name, 'utf8'),
    Buffer.from([0x00]),
    Buffer.from(nonce, 'utf8'),
    Buffer.from([0x00]),
    Buffer.from(ts, 'utf8'),
  ]);
}

function verifyAuthIndependently(pub: Buffer, auth: Record<string, unknown>): boolean {
  const { name, ts, nonce, sig } = auth;
  if (typeof name !== 'string' || typeof ts !== 'string' || typeof nonce !== 'string' || typeof sig !== 'string') {
    return false;
  }
  const key = createPublicKey({ key: Buffer.concat([spkiPrefix, pub]), format: 'der', type: 'spki' });
  try {
    return verify(null, authBytes(name, nonce, ts), key, Buffer.from(sig, 'base64url'));
  } catch {
    return false;
  }
}

// makeAuth 伪造一份 hello.auth（nonce 每次随机，ts 取当前 Unix 秒）。
function makeAuth(
  name: string,
  seed: Buffer,
  ts = String(Math.floor(Date.now() / 1000)),
  nonce = encodeBase64URL(randomBytes(16)),
): { name: string; ts: string; nonce: string; sig: string } {
  return { name, ts, nonce, sig: signHello(seed, name, nonce, ts) };
}

// ---------- 假中心 / 裸连接助手 ----------

interface CapturedCall {
  method: string;
  input: Record<string, unknown> | undefined;
  from: string;
}

// startCaptureCenter 起一个只做「收 hello / 回注册」的假中心：把前端发来的 hello 载荷原样记下。
async function startCaptureCenter(): Promise<{
  url: string;
  hellos: Record<string, unknown>[];
  calls: CapturedCall[];
  stop: () => Promise<void>;
}> {
  const wss = new WebSocketServer({ port: 0, host: '127.0.0.1' });
  const hellos: Record<string, unknown>[] = [];
  const calls: CapturedCall[] = [];
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const frame = decodeFrame(frameBytes(data));
      if (frame.type !== 'call') return;
      const input = frame.body && frame.body.length > 0 ? (decode(frame.body) as Record<string, unknown>) : undefined;
      calls.push({ method: frame.method ?? '', input, from: frame.from.id });
      const reply = (status: 'ok' | 'error', body: unknown, error?: { code: string; message: string }): void => {
        const out: Frame = {
          v: 'spv2.1',
          id: newID(),
          type: 'reply',
          work: frame.work,
          from: { kind: 'service', id: 'settings-center' },
          to: frame.from,
          reply_to: frame.id,
          status,
          content_type: 'application/msgpack',
          body: encode(body),
        };
        if (error !== undefined) out.error = { ...error, retryable: false };
        ws.send(encodeFrame(out));
      };
      if (frame.method === 'hello') {
        hellos.push(input ?? {});
        reply('ok', {
          card: { protocol: 'spv2.1', name: 'settings-center', actor: { kind: 'service', id: 'settings-center' }, methods: [] },
        });
        return;
      }
      if (frame.method === 'register') {
        reply('ok', { services: [], revision: 1 });
        return;
      }
      reply('error', {}, { code: 'not_found', message: 'unknown method' });
    });
  });
  await new Promise<void>((resolve) => wss.once('listening', () => resolve()));
  const port = (wss.address() as AddressInfo).port;
  return {
    url: `ws://127.0.0.1:${port}/spv2`,
    hellos,
    calls,
    stop: async () => {
      for (const ws of wss.clients) ws.terminate();
      await new Promise<void>((resolve) => wss.close(() => resolve()));
    },
  };
}

interface ReplyView {
  status?: string;
  body?: unknown;
  error?: { code?: string; message?: string };
}

// rawSession 是一条手写 SPv2 客户端连接：可以自定义 hello 载荷，然后发任意 from 的 call。
interface RawSession {
  helloReply: ReplyView;
  call: (method: string, input: unknown, from: string) => Promise<ReplyView>;
  close: () => void;
}

// openRaw：hello 帧的 from 与载荷里的 actor 取同一个名字（协议要求 auth.name == 声明的 actor）；
// 载荷里不写 actor 时用 'probe'（模拟老客户端）。
async function openRaw(url: string, helloBody: Record<string, unknown>): Promise<RawSession> {
  const helloFrom = (helloBody.actor as { id?: string } | undefined)?.id ?? 'probe';
  const ws = new WebSocket(url);
  await new Promise<void>((resolve, reject) => {
    ws.once('open', () => resolve());
    ws.once('error', reject);
  });
  const inbox: ReplyView[] = [];
  const waiters: ((f: ReplyView) => void)[] = [];
  ws.on('message', (data) => {
    const f = decodeFrame(frameBytes(data));
    const view: ReplyView = {
      status: f.status,
      body: f.body !== undefined && f.body.length > 0 ? decode(f.body) : undefined,
      error: f.error,
    };
    const w = waiters.shift();
    if (w !== undefined) w(view);
    else inbox.push(view);
  });
  const next = (): Promise<ReplyView> =>
    new Promise<ReplyView>((resolve, reject) => {
      const queued = inbox.shift();
      if (queued !== undefined) {
        resolve(queued);
        return;
      }
      const timer = setTimeout(() => reject(new Error('等待回执超时')), 3000);
      waiters.push((v) => {
        clearTimeout(timer);
        resolve(v);
      });
    });

  ws.send(
    encodeFrame({
      v: 'spv2.1',
      id: newID(),
      type: 'call',
      work: newID(),
      from: { kind: 'service', id: helloFrom },
      to: { kind: 'service', id: 'frontend' },
      method: 'hello',
      content_type: 'application/msgpack',
      body: encode(helloBody),
    } as never),
  );
  const helloReply = await next();

  return {
    helloReply,
    call: async (method, input, from) => {
      ws.send(
        encodeFrame({
          v: 'spv2.1',
          id: newID(),
          type: 'call',
          work: newID(),
          from: { kind: 'service', id: from },
          to: { kind: 'service', id: 'frontend' },
          method,
          content_type: 'application/msgpack',
          body: encode(input),
        } as never),
      );
      return next();
    },
    close: () => ws.terminate(),
  };
}

interface Counters {
  timers: number;
  progress: number;
}

function portalHandlers(counters: Counters): Parameters<typeof createSPv2WSS>[2] {
  return {
    authorizeDeliver: async () => null,
    onDeliver: () => {},
    onTimers: () => {
      counters.timers += 1;
      return true;
    },
    onApproval: () => {},
    onProgress: () => {
      counters.progress += 1;
      return true;
    },
    onTerminal: () => true,
  };
}

async function servePortal(wss: WebSocketServer, fn: (url: string) => Promise<void>): Promise<void> {
  const server = createServer();
  server.on('upgrade', (req, socket, head) => {
    wss.handleUpgrade(req, socket, head, (ws) => wss.emit('connection', ws, req));
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()));
  const port = (server.address() as AddressInfo).port;
  try {
    await fn(`ws://127.0.0.1:${port}/spv2`);
  } finally {
    for (const ws of wss.clients) ws.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
}

// strictPortal 建一个「名册只有 timer 公钥」的 strict 门户端点：
// 通用检查（字段 / ts 窗口 / nonce 去重）走生产的 HelloAuthenticator，验签用测试自己的字节拼法。
function strictPortal(counters: Counters, pubkey: string): WebSocketServer {
  const pub = Buffer.from(pubkey, 'base64url');
  const authenticator = new HelloAuthenticator({
    verifier: (ctx) => {
      const auth = ctx.auth;
      if (auth === undefined) return { denied: 'hello.auth 缺失' };
      if (auth.name !== ctx.actor) return { denied: 'auth.name 与声明的 actor 不符' };
      if (auth.name !== 'timer') return { denied: '名册里没有该名字的公钥' };
      if (!verifyAuthIndependently(pub, { ...auth })) return { denied: '签名验不过' };
      return { peer: auth.name };
    },
  });
  return createSPv2WSS('frontend', () => {}, portalHandlers(counters), [], authenticator);
}

// ---------- 注册载荷：enroll_token 与 pubkey ----------

test('注册载荷：带注册令牌与公钥；没配令牌文件时连键都不出现', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-reg-'));
  const keyFile = join(dir, 'frontend.key');
  const seed = randomBytes(32);
  await writeFile(keyFile, seed.toString('base64url'), 'utf8');
  const enrollFile = join(dir, 'frontend.token');
  await writeFile(enrollFile, 'tok-abc\n', 'utf8');

  const withToken = new StubNativeCenter();
  const centerURL = await withToken.start();
  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL,
      webDir: dir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile,
      enrollFile,
    },
    silent,
  );
  t.after(async () => {
    await handle.close();
    await withToken.stop();
  });
  await waitFor(() => withToken.registrations.length > 0, 3000, '注册到达');

  const reg = withToken.registrations[0] as { enroll_token?: string; pubkey?: string };
  assert.equal(reg.enroll_token, 'tok-abc', '注册载荷应带令牌文件里的明文（去空白）');
  assert.equal(reg.pubkey, pubFromSeed(seed).pubB64, '注册载荷的 pubkey 必须是密钥文件对应的公钥');

  // 没配令牌文件：载荷不带 enroll_token（旧中心 / 旧测试看到的形状不变），但公钥照旧上报。
  const withoutToken = new StubNativeCenter();
  const centerURL2 = await withoutToken.start();
  const handle2 = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL: centerURL2,
      webDir: dir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile,
    },
    silent,
  );
  t.after(async () => {
    await handle2.close();
    await withoutToken.stop();
  });
  await waitFor(() => withoutToken.registrations.length > 0, 3000, '注册到达（无令牌）');
  const reg2 = withoutToken.registrations[0] as Record<string, unknown>;
  assert.equal('enroll_token' in reg2, false, '没配令牌文件时不应带 enroll_token 键');
  assert.equal(reg2.pubkey, reg.pubkey, '同一把密钥 → 同一个公钥');
});

test('配了注册令牌文件却不存在 → 启动失败（不静默降级成无令牌注册）', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-reg-'));
  const cfg: FrontendConfig = {
    name: 'frontend',
    addr: '127.0.0.1:0',
    centerURL: 'ws://127.0.0.1:1/spv2',
    webDir: dir,
    heartbeatMS: 50,
    reasoner: 'reasoner',
    session: 'session',
    approval: 'approval',
    trustedHosts: [],
    keyFile: '-',
    enrollFile: join(dir, 'missing.token'),
  };
  await assert.rejects(() => startFrontend(cfg, silent), /读注册令牌文件/);
});

// ---------- 出站：每条连接都带可验签的 hello.auth ----------

test('出站 hello：带 actor 与可验签的 auth（ts / nonce / 签名都按协议）', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-out-'));
  const keyFile = join(dir, 'frontend.key');
  const key = newKeyPair();
  await writeFile(keyFile, key.seed.toString('base64url'), 'utf8');

  const center = await startCaptureCenter();
  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL: center.url,
      webDir: dir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile,
    },
    silent,
  );
  t.after(async () => {
    await handle.close();
    await center.stop();
  });
  await waitFor(() => center.hellos.length > 0, 3000, 'hello 到达中心');

  const hello = center.hellos[0] as {
    protocol?: string;
    actor?: { kind?: string; id?: string };
    auth?: Record<string, unknown>;
  };
  assert.equal(hello.protocol, 'spv2.1');
  assert.deepEqual(hello.actor, { kind: 'service', id: 'frontend' }, 'hello 必须声明 actor（服务端据此比对 auth.name）');
  const auth = hello.auth ?? {};
  assert.equal(auth.name, 'frontend');
  assert.match(typeof auth.ts === 'string' ? auth.ts : '', /^\d+$/, 'ts 是 Unix 秒的十进制 ASCII');
  const skew = Math.abs(Date.now() - Number(auth.ts) * 1000);
  assert.ok(skew < 300_000, `ts 应在 ±300 秒内（实际偏差 ${skew}ms）`);
  const nonceBytes = typeof auth.nonce === 'string' ? Buffer.from(auth.nonce, 'base64url') : Buffer.alloc(0);
  assert.equal(nonceBytes.length, 16, 'nonce 是 16 字节随机数的无填充 base64url');
  assert.equal(auth.nonce, nonceBytes.toString('base64url'), 'nonce 必须是无填充 base64url');
  // 用「测试自己拼的字节 + node:crypto」独立验签。
  assert.equal(verifyAuthIndependently(key.pub, auth), true, 'hello.auth 必须能被公钥验过');
  // 改一个字段就验不过（证明验的确实是这段签名）。
  assert.equal(verifyAuthIndependently(key.pub, { ...auth, ts: String(Number(auth.ts) + 1) }), false);
});

// ---------- 入站 strict：验签、连接身份、from.id 守卫 ----------

test('入站 strict：验签通过的连接可用；缺 auth / 验签失败 / 冒名都被拒且处理器未执行', async () => {
  const timer = newKeyPair();
  const counters: Counters = { timers: 0, progress: 0 };

  // 缺 auth：hello 回 permission_denied，连接被关掉，后续帧不执行。
  await servePortal(strictPortal(counters, timer.pubB64), async (url) => {
    const session = await openRaw(url, { protocol: 'spv2.1', actor: { kind: 'service', id: 'timer' } });
    assert.equal(session.helloReply.status, 'error', JSON.stringify(session.helloReply));
    assert.equal(session.helloReply.error?.code, 'permission_denied');
    // 连接已关：再发一帧不会被执行（没有回执，计数器不动）。
    void session.call('timer_state', { seq: 1, timers: [] }, 'timer').catch(() => {});
    await sleep(80);
    assert.equal(counters.timers, 0, '未通过认证的连接不能执行任何处理器');
    session.close();
  });

  // 验签失败（用别的私钥签）：拒绝。
  const other = newKeyPair();
  await servePortal(strictPortal(counters, timer.pubB64), async (url) => {
    const session = await openRaw(url, {
      protocol: 'spv2.1',
      actor: { kind: 'service', id: 'timer' },
      auth: makeAuth('timer', other.seed),
    });
    assert.equal(session.helloReply.status, 'error');
    assert.equal(session.helloReply.error?.code, 'permission_denied');
    session.close();
  });

  // 冒名（auth.name 与声明的 actor 不符）：拒绝。
  await servePortal(strictPortal(counters, timer.pubB64), async (url) => {
    const session = await openRaw(url, {
      protocol: 'spv2.1',
      actor: { kind: 'service', id: 'shell' },
      auth: makeAuth('timer', timer.seed),
    });
    assert.equal(session.helloReply.status, 'error');
    assert.equal(session.helloReply.error?.code, 'permission_denied');
    session.close();
  });

  // 正常：hello 通过，连接身份 = timer；同身份的 call 执行，冒用别人 from.id 的 call 被拒。
  await servePortal(strictPortal(counters, timer.pubB64), async (url) => {
    const session = await openRaw(url, {
      protocol: 'spv2.1',
      actor: { kind: 'service', id: 'timer' },
      auth: makeAuth('timer', timer.seed),
    });
    assert.equal(session.helloReply.status, 'ok', JSON.stringify(session.helloReply));
    const ok = await session.call('timer_state', { seq: 1, timers: [] }, 'timer');
    assert.equal(ok.status, 'ok');
    assert.deepEqual(ok.body, { accepted: true });
    assert.equal(counters.timers, 1);

    // 同一连接自称 shell：不执行处理器（零副作用）。
    const denied = await session.call('progress', { seq: 1, kind: 'reasoning', content: 'x', at: '' }, 'shell');
    assert.equal(denied.status, 'error');
    assert.equal(denied.error?.code, 'permission_denied');
    assert.equal(counters.progress, 0, 'from.id 与连接身份不符的帧不得执行处理器');
    // 身份仍是 timer：本名发帧照旧可用。
    const again = await session.call('progress', { seq: 2, kind: 'reasoning', content: 'y', at: '' }, 'timer');
    assert.equal(again.status, 'ok');
    assert.equal(counters.progress, 1);
    session.close();
  });
});

test('入站 strict：replay 同一个 nonce 的连接被拒', async () => {
  const timer = newKeyPair();
  const counters: Counters = { timers: 0, progress: 0 };
  await servePortal(strictPortal(counters, timer.pubB64), async (url) => {
    const auth = signHelloAuth('timer', timer.seed);
    const first = await openRaw(url, { protocol: 'spv2.1', actor: { kind: 'service', id: 'timer' }, auth });
    assert.equal(first.helloReply.status, 'ok', JSON.stringify(first.helloReply));
    // 同一份 auth（同 nonce）再连一次：必须拒绝（重放防护）。
    const second = await openRaw(url, { protocol: 'spv2.1', actor: { kind: 'service', id: 'timer' }, auth });
    assert.equal(second.helloReply.status, 'error');
    assert.equal(second.helloReply.error?.code, 'permission_denied');
    assert.match(second.helloReply.error?.message ?? '', /nonce/);
    first.close();
    second.close();
  });
});

test('入站 off（显式指定）：不验签，from 仍是发送方自称，行为与接入认证之前一致', async () => {
  const counters: Counters = { timers: 0, progress: 0 };
  // 不传 helloAuth = off（默认口径已是 strict，这里是低层端点的显式接线）。
  const wss = createSPv2WSS('frontend', () => {}, portalHandlers(counters), []);
  await servePortal(wss, async (url) => {
    // 老客户端：hello 只有 protocol / capabilities，没有 actor / auth。
    const session = await openRaw(url, { protocol: 'spv2.1', capabilities: ['msgpack'] });
    assert.equal(session.helloReply.status, 'ok', 'off 模式必须接受不带 auth 的 hello');

    const ok = await session.call('timer_state', { seq: 1, timers: [] }, 'timer');
    assert.deepEqual(ok.body, { accepted: true });

    // off 不校验 from.id：谁自称都能执行（这正是 strict 要替换掉的行为；off 只能显式开）。
    const other = await session.call('progress', { seq: 1, kind: 'reasoning', content: 'x', at: '' }, 'someone-else');
    assert.equal(other.status, 'ok');
    assert.equal(counters.progress, 1);
    session.close();
  });
});

// ---------- 入站 strict 端到端：门户 + 设置中心名册的公钥 ----------

test('端到端 strict：名册里的公钥验签通过后，门户按连接身份接收帧', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-e2e-'));
  const timer = newKeyPair();
  const stub = new StubNativeCenter();
  stub.roster = {
    services: [{ name: 'timer', addr: 'ws://127.0.0.1:1/spv2', pubkey: timer.pubB64 }],
    revision: 1,
  };
  const centerURL = await stub.start();
  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL,
      webDir: dir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile: '-',
      authMode: 'strict',
    },
    silent,
  );
  t.after(async () => {
    await handle.close();
    await stub.stop();
  });
  await waitFor(() => handle.link.connected, 3000, '门户接入中心');

  const url = `ws://${handle.addr}/spv2`;
  // 名册外的名字（不在名册 → 没有公钥 → 不猜）：拒绝。
  const strangerKey = newKeyPair();
  const stranger = await openRaw(url, {
    protocol: 'spv2.1',
    actor: { kind: 'service', id: 'stranger' },
    auth: makeAuth('stranger', strangerKey.seed),
  });
  assert.equal(stranger.helloReply.status, 'error');
  assert.equal(stranger.helloReply.error?.code, 'permission_denied');
  stranger.close();

  // 名册里的 timer：签名可验 → 连接身份生效；冒用 shell 的帧被拒。
  const session = await openRaw(url, {
    protocol: 'spv2.1',
    actor: { kind: 'service', id: 'timer' },
    auth: makeAuth('timer', timer.seed),
  });
  assert.equal(session.helloReply.status, 'ok', JSON.stringify(session.helloReply));
  const ok = await session.call('timer_state', { seq: 1, timers: [] }, 'timer');
  assert.deepEqual(ok.body, { accepted: true });
  const denied = await session.call('timer_state', { seq: 2, timers: [] }, 'shell');
  assert.equal(denied.status, 'error');
  assert.equal(denied.error?.code, 'permission_denied');
  session.close();
});

// ---------- 默认口径：strict（off 必须显式，且启动日志警告） ----------

test('默认即严格：不传 authMode 的门户就按 strict 跑，没有 auth 的 hello 被拒', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-default-'));
  const stub = new StubNativeCenter();
  const centerURL = await stub.start();
  const logs: string[] = [];
  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL,
      webDir: dir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile: '-',
      // 刻意不传 authMode：默认口径必须就是 strict（off 只能显式指定）。
    },
    (m) => logs.push(m),
  );
  t.after(async () => {
    await handle.close();
    await stub.stop();
  });
  assert.ok(
    logs.some((m) => /连接认证: strict/.test(m)),
    `启动日志应说明本次是 strict：${logs.join(' | ')}`,
  );
  await waitFor(() => handle.link.connected, 3000, '门户接入中心');

  // 老客户端：hello 只有 protocol / capabilities，没有 actor / auth。
  const session = await openRaw(`ws://${handle.addr}/spv2`, { protocol: 'spv2.1', capabilities: ['msgpack'] });
  assert.equal(session.helloReply.status, 'error', '默认（strict）下不带 auth 的 hello 必须被拒');
  assert.equal(session.helloReply.error?.code, 'permission_denied');
  session.close();
});

test('显式 off：入站不验签（与接入之前一致），启动日志打警告说清仅供本地调试', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-off-'));
  const stub = new StubNativeCenter();
  const centerURL = await stub.start();
  const logs: string[] = [];
  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL,
      webDir: dir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile: '-',
      authMode: 'off', // 显式关闭：只有本地调试才这么写。
    },
    (m) => logs.push(m),
  );
  t.after(async () => {
    await handle.close();
    await stub.stop();
  });
  assert.ok(
    logs.some((m) => /警告/.test(m) && /off/.test(m) && /仅供本地调试/.test(m)),
    `off 模式启动日志必须警告（仅供本地调试）：${logs.join(' | ')}`,
  );
  await waitFor(() => handle.link.connected, 3000, '门户接入中心');

  const session = await openRaw(`ws://${handle.addr}/spv2`, { protocol: 'spv2.1', capabilities: ['msgpack'] });
  assert.equal(session.helloReply.status, 'ok', 'off 模式必须接受不带 auth 的 hello');
  session.close();
});
