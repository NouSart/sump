// 本机单主人登录与能力令牌签发（第四步 D）：令牌格式、主人令牌比较、会话 Cookie、
// HTTP 门禁，以及「门户发出的每一帧都带当前会话的 cap」。
//
// 验签故意**不复用**生产代码：这里用 node:crypto 自己装公钥、自己验签，载荷字段也自己解析
// （否则「签发与解析一起错」也能自洽地变绿）。parseCapability 只用来交叉确认两种读法一致。
import assert from 'node:assert/strict';
import { createPrivateKey, createPublicKey, randomBytes, verify } from 'node:crypto';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test, { type TestContext } from 'node:test';
import { startFrontend, type FrontendHandle } from '../src/server/app.ts';
import { OwnerCaps, capabilityPayload, parseCapability, signCapability } from '../src/server/caps.ts';
import { PortalSessions, SessionCookieName, SessionTTLSeconds } from '../src/server/sessions.ts';
import type { CapabilityClaims } from '../src/server/protocol.ts';
import { StubNativeCenter } from './stub-native-center.ts';
import { StubNativeService } from './stub-native-service.ts';
import { waitFor } from './util.ts';

const silent = (): void => {};

// ---------- 密钥助手（自己算，不复用生产的装载代码） ----------

const pkcs8Prefix = Buffer.from('302e020100300506032b657004220420', 'hex');
const spkiPrefix = Buffer.from('302a300506032b6570032100', 'hex');

function publicKeyOf(seed: Buffer): Buffer {
  const priv = createPrivateKey({ key: Buffer.concat([pkcs8Prefix, seed]), format: 'der', type: 'pkcs8' });
  const der = createPublicKey(priv).export({ format: 'der', type: 'spki' });
  return Buffer.from(der.subarray(der.length - 32));
}

/** verifyIndependently 用 node:crypto 直接验一枚能力令牌，返回解码后的载荷（字段自己读）。 */
function verifyIndependently(pub: Buffer, token: string): { v?: unknown; iss?: unknown; sub?: unknown; role?: unknown; caps?: unknown; exp?: unknown; jti?: unknown } {
  const first = token.indexOf('.');
  assert.ok(first > 0, '令牌应形如 base64url(payload).base64url(sig)');
  const payload = Buffer.from(token.slice(0, first), 'base64url');
  const sig = Buffer.from(token.slice(first + 1), 'base64url');
  const key = createPublicKey({ key: Buffer.concat([spkiPrefix, pub]), format: 'der', type: 'spki' });
  assert.equal(verify(null, payload, key, sig), true, '能力令牌应能用门户公钥验签');
  const raw = payload.toString('utf8');
  assert.deepEqual(Object.keys(JSON.parse(raw) as object), ['v', 'iss', 'sub', 'role', 'caps', 'exp', 'jti'], '载荷字段与协议顺序一致');
  return JSON.parse(raw) as Record<string, unknown>;
}

// ---------- HTTP 助手（redirect: manual：跳登录页要能看到 302 本身） ----------

interface HttpResult {
  status: number;
  setCookie: string;
  location: string;
  text: string;
  json: Record<string, unknown>;
}

async function httpCall(url: string, init: RequestInit = {}): Promise<HttpResult> {
  const res = await fetch(url, { redirect: 'manual', ...init });
  const text = await res.text();
  let json: Record<string, unknown> = {};
  try {
    json = JSON.parse(text) as Record<string, unknown>;
  } catch {
    // 非 JSON（登录页 HTML / 纯文本）就留空
  }
  return {
    status: res.status,
    setCookie: res.headers.get('set-cookie') ?? '',
    location: res.headers.get('location') ?? '',
    text,
    json,
  };
}

function withCookie(cookie: string): Record<string, string> {
  return cookie === '' ? {} : { cookie: `${SessionCookieName}=${cookie}` };
}

function postJSON(url: string, body: unknown, cookie = ''): Promise<HttpResult> {
  return httpCall(url, {
    method: 'POST',
    headers: { 'content-type': 'application/json', ...withCookie(cookie) },
    body: JSON.stringify(body),
  });
}

/** cookieValueOf 从 Set-Cookie 里取会话 Cookie 的值（不含属性）。 */
function cookieValueOf(setCookie: string): string {
  const pair = setCookie.split(';')[0] ?? '';
  const eq = pair.indexOf('=');
  return eq < 0 ? '' : pair.slice(eq + 1).trim();
}

// ---------- 起一套门户（假中心 + 假 reasoner / timer / session） ----------

interface Stack {
  addr: string;
  center: StubNativeCenter;
  reasoner: StubNativeService;
  timer: StubNativeService;
  session: StubNativeService;
  ownerToken: string;
  ownerFile: string;
  seed: Buffer;
  pub: Buffer;
  handle: FrontendHandle;
}

async function startPortal(t: TestContext, opts: { withLogin: boolean }): Promise<Stack> {
  const dir = await mkdtemp(join(tmpdir(), 'sump-login-'));
  const ownerToken = `owner-${randomBytes(16).toString('hex')}`;
  const ownerFile = join(dir, 'bootstrap', 'owner.token');
  await mkdir(join(dir, 'bootstrap'), { recursive: true });
  await writeFile(ownerFile, `${ownerToken}\n`, 'utf8');
  const seed = randomBytes(32);
  const keyFile = join(dir, 'frontend.key');
  await writeFile(keyFile, seed.toString('base64url'), 'utf8');
  const webDir = join(dir, 'web');
  await mkdir(webDir);
  await writeFile(join(webDir, 'index.html'), '<!doctype html><title>面板</title><p>ok</p>', 'utf8');

  const center = new StubNativeCenter();
  const centerURL = await center.start();
  const reasoner = new StubNativeService();
  const reasonerURL = await reasoner.start();
  const timer = new StubNativeService();
  const timerURL = await timer.start();
  const session = new StubNativeService();
  const sessionURL = await session.start();
  center.roster = {
    services: [
      { name: 'reasoner', addr: reasonerURL },
      { name: 'timer', addr: timerURL },
      { name: 'session', addr: sessionURL },
    ],
    revision: 3,
  };

  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL,
      webDir,
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      trustedHosts: [],
      keyFile,
      // 本文件只测登录与令牌，不测连接认证：显式 off。
      authMode: 'off',
      ...(opts.withLogin ? { ownerTokenFile: ownerFile } : {}),
    },
    silent,
  );
  const stack: Stack = {
    addr: handle.addr,
    center,
    reasoner,
    timer,
    session,
    ownerToken,
    ownerFile,
    seed,
    pub: publicKeyOf(seed),
    handle,
  };
  t.after(async () => {
    await handle.close();
    await center.stop();
    await reasoner.stop();
    await timer.stop();
    await session.stop();
    await rm(dir, { recursive: true, force: true });
  });
  await waitFor(() => handle.link.connected, 3000, '门户接入假中心');
  return stack;
}

/** login 拿主人令牌换会话 Cookie 的值（失败原样断言在用例里）。 */
async function login(stack: Stack): Promise<{ status: number; cookie: string; body: Record<string, unknown>; setCookie: string }> {
  const r = await postJSON(`http://${stack.addr}/api/login`, { token: stack.ownerToken });
  return { status: r.status, cookie: cookieValueOf(r.setCookie), body: r.json, setCookie: r.setCookie };
}

// ---------- 令牌格式 ----------

test('能力令牌：字段顺序、无填充 base64url、签名针对原样字节', () => {
  const seed = randomBytes(32);
  const pub = publicKeyOf(seed);
  const claims: CapabilityClaims = {
    v: 1,
    iss: 'frontend',
    sub: 'local-owner',
    role: 'owner',
    caps: [...OwnerCaps],
    exp: 1_900_000_000,
    jti: 'jti-测试-1',
  };
  const token = signCapability(seed, claims);

  // 编码约束：恰好一个分隔点，两边都是无填充 base64url（不能出现 = + /）。
  assert.equal(token.split('.').length, 2);
  assert.match(token, /^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$/);

  // 独立验签 + 字段读回：用门户公钥（原始 32 字节）自己装 KeyObject。
  const decoded = verifyIndependently(pub, token);
  assert.equal(decoded.v, 1);
  assert.equal(decoded.iss, 'frontend');
  assert.equal(decoded.sub, 'local-owner');
  assert.equal(decoded.role, 'owner');
  assert.deepEqual(decoded.caps, [...OwnerCaps]);
  assert.equal(decoded.exp, 1_900_000_000);
  assert.equal(decoded.jti, 'jti-测试-1');

  // 签名对象就是 signCapability 编码出来的那串字节（不是重新序列化的结果）。
  assert.deepEqual(Buffer.from(token.slice(0, token.indexOf('.')), 'base64url'), capabilityPayload(claims));

  // 生产侧的解析与独立验签读到同一份载荷。
  assert.deepEqual(parseCapability(pub, token), claims);

  // 改载荷 / 改签名 / 换公钥 / 多一个点：一律验不过。
  const [payloadText = '', sigText = ''] = token.split('.');
  const tamperedPayload = Buffer.from(payloadText, 'base64url');
  tamperedPayload[tamperedPayload.length - 2] ^= 0x01;
  assert.equal(parseCapability(pub, `${tamperedPayload.toString('base64url')}.${sigText}`), null, '改载荷应验不过');
  const tamperedSig = Buffer.from(sigText, 'base64url');
  tamperedSig[0] ^= 0x01;
  assert.equal(parseCapability(pub, `${payloadText}.${tamperedSig.toString('base64url')}`), null, '改签名应验不过');
  assert.equal(parseCapability(publicKeyOf(randomBytes(32)), token), null, '换公钥应验不过');
  assert.equal(parseCapability(pub, `${token}.x`), null, '多一个分隔符应验不过');
});

// ---------- 主人令牌比较 ----------

test('主人令牌：正确 / 不正确 / 文件读不到，三种结果分开回报', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-owner-token-'));
  t.after(async () => rm(dir, { recursive: true, force: true }));
  const file = join(dir, 'owner.token');
  await writeFile(file, 'tok-abc-123\n', 'utf8');
  const sessions = new PortalSessions({
    issuer: 'frontend',
    seed: randomBytes(32),
    ownerTokenFile: file,
    log: silent,
  });
  assert.equal(sessions.verifyOwnerToken('tok-abc-123'), 'ok', '令牌文件的空白应被裁掉后再比');
  assert.equal(sessions.verifyOwnerToken('tok-abc-124'), 'mismatch');
  assert.equal(sessions.verifyOwnerToken(''), 'mismatch');
  // 提交值不在这一层裁剪（HTTP 层先 trim 再交进来）：带多余空白就是错的，不做宽容匹配。
  assert.equal(sessions.verifyOwnerToken('tok-abc-123 '), 'mismatch');

  await writeFile(file, '   \n', 'utf8');
  assert.equal(sessions.verifyOwnerToken('tok-abc-123'), 'unreadable', '空文件是配置问题，不是令牌错');
  await rm(file);
  assert.equal(sessions.verifyOwnerToken('tok-abc-123'), 'unreadable', '文件不存在同样是配置问题');
});

// ---------- 会话 Cookie ----------

test('会话 Cookie：HttpOnly / SameSite=Strict / 12 小时；篡改、换密钥、过期、登出都拒', async (t) => {
  const dir = await mkdtemp(join(tmpdir(), 'sump-session-'));
  t.after(async () => rm(dir, { recursive: true, force: true }));
  const file = join(dir, 'owner.token');
  await writeFile(file, 'tok\n', 'utf8');
  const seed = randomBytes(32);
  let now = 1_700_000_000_000;
  const sessions = new PortalSessions({ issuer: 'frontend', seed, ownerTokenFile: file, log: silent, now: () => now });

  const { cookie, session } = sessions.issue();
  const header = sessions.setCookie(cookie);
  assert.match(header, new RegExp(`^${SessionCookieName}=`));
  assert.match(header, /HttpOnly/, '必须是 HttpOnly（页面脚本读不到）');
  assert.match(header, /SameSite=Strict/);
  assert.match(header, /Path=\//);
  assert.match(header, new RegExp(`Max-Age=${String(SessionTTLSeconds)}`));
  assert.doesNotMatch(header, /Secure/, '本机 http 门户不能设 Secure（否则浏览器不回传，登录永远不生效）');

  // 载荷自带签发时间与过期时间（至少包含 iat / exp）。
  const payload = JSON.parse(Buffer.from(cookie.slice(0, cookie.indexOf('.')), 'base64url').toString('utf8')) as Record<string, unknown>;
  assert.equal(payload.sub, 'local-owner');
  assert.equal(typeof payload.iat, 'number');
  assert.equal(payload.exp, (payload.iat as number) + SessionTTLSeconds);
  assert.equal(typeof payload.jti, 'string');

  // 正常路径：同一枚 Cookie 读出同一条会话；能力令牌在同一会话内复用。
  const read = sessions.read(`${SessionCookieName}=${cookie}`);
  assert.ok(read !== null);
  assert.equal(read.id, session.id);
  assert.equal(read.subject, 'local-owner');
  assert.equal(sessions.read(`${SessionCookieName}=${cookie}`)?.cap, session.cap, '同一会话必须复用同一枚能力令牌');

  // 篡改签名 / 改载荷保留签名 / 换一把种子签：都不认。
  const [payloadText = '', sigText = ''] = cookie.split('.');
  const flip = (s: string): string => {
    const mid = Math.floor(s.length / 2);
    const ch = s[mid] === 'A' ? 'B' : 'A';
    return `${s.slice(0, mid)}${ch}${s.slice(mid + 1)}`;
  };
  assert.equal(sessions.read(`${SessionCookieName}=${payloadText}.${flip(sigText)}`), null, '签名被改必须拒');
  const forged = Buffer.from(JSON.stringify({ ...payload, sub: 'someone-else' }), 'utf8').toString('base64url');
  assert.equal(sessions.read(`${SessionCookieName}=${forged}.${sigText}`), null, '改载荷保留签名必须拒');
  const other = new PortalSessions({ issuer: 'frontend', seed: randomBytes(32), ownerTokenFile: file, log: silent, now: () => now });
  assert.equal(other.read(`${SessionCookieName}=${cookie}`), null, '换密钥签的 Cookie 必须拒');
  assert.equal(sessions.read(undefined), null);
  assert.equal(sessions.read(`${SessionCookieName}=不是base64url!`), null);

  // 过期：把时钟拨过 12 小时。
  now += SessionTTLSeconds * 1000;
  assert.equal(sessions.read(`${SessionCookieName}=${cookie}`), null, '过期必须拒');
  assert.equal(sessions.size, 0, '过期会话应被清出登记簿');

  // 登出：作废后同一枚 Cookie 立刻失效（不用等 12 小时）。
  const second = sessions.issue();
  assert.ok(sessions.read(`${SessionCookieName}=${second.cookie}`) !== null);
  sessions.revoke(second.session.id);
  assert.equal(sessions.read(`${SessionCookieName}=${second.cookie}`), null, '登出后必须拒');
});

// ---------- HTTP 门禁 ----------

test('门禁：未登录 401 / 错误令牌被拒且不回显 / 登录后放行 / 登出后 401 / 伪造 Cookie 被拒', async (t) => {
  const stack = await startPortal(t, { withLogin: true });
  const base = `http://${stack.addr}`;

  // 未登录：受保护接口一律 401，错误信息里不出现任何令牌内容。
  for (const path of ['/api/overview', '/api/events', '/api/history', '/api/tasks']) {
    const r = await httpCall(`${base}${path}`);
    assert.equal(r.status, 401, `${path} 未登录应回 401（实际 ${String(r.status)}）`);
    assert.match(String(r.json.error ?? ''), /未登录/);
    assert.equal(r.text.includes(stack.ownerToken), false, '响应不得泄露主人令牌');
  }

  // 健康检查与 /api/me 不受门禁约束。
  assert.equal((await httpCall(`${base}/healthz`)).status, 200);
  assert.equal((await httpCall(`${base}/readyz`)).status, 200);
  const anon = await httpCall(`${base}/api/me`);
  assert.equal(anon.status, 200);
  assert.equal(anon.json.authenticated, false);
  assert.equal(anon.json.subject, null);
  assert.equal(anon.json.loginRequired, true);

  // 错误令牌：401，且响应正文里既没有提交的值也没有真正的令牌。
  const wrongToken = 'definitely-not-the-owner-token';
  const wrong = await postJSON(`${base}/api/login`, { token: wrongToken });
  assert.equal(wrong.status, 401);
  assert.match(String(wrong.json.error ?? ''), /主人令牌不正确/);
  assert.equal(wrong.text.includes(wrongToken), false, '响应不得回显提交的令牌');
  assert.equal(wrong.text.includes(stack.ownerToken), false, '响应不得泄露主人令牌');
  assert.equal(wrong.setCookie, '', '被拒的登录不下发 Cookie');

  // 正确令牌：种 HttpOnly Cookie，回主体与到期时间。
  const ok = await login(stack);
  assert.equal(ok.status, 200);
  assert.match(ok.setCookie, /HttpOnly/);
  assert.match(ok.setCookie, /SameSite=Strict/);
  assert.notEqual(ok.cookie, '');
  assert.equal(ok.body.authenticated, true);
  assert.equal(ok.body.subject, 'local-owner');
  assert.equal(ok.body.role, 'owner');
  const expiresAtMS = Date.parse(String(ok.body.expiresAt));
  assert.ok(Math.abs(expiresAtMS - (Date.now() + SessionTTLSeconds * 1000)) < 60_000, '到期应是 12 小时后');

  // /api/me 与受保护接口：带 Cookie 就放行。
  const me = await httpCall(`${base}/api/me`, { headers: withCookie(ok.cookie) });
  assert.equal(me.status, 200);
  assert.equal(me.json.authenticated, true);
  assert.equal(me.json.subject, 'local-owner');
  assert.equal(me.json.loginRequired, true);
  const overview = await httpCall(`${base}/api/overview`, { headers: withCookie(ok.cookie) });
  assert.equal(overview.status, 200);

  // 伪造（被篡改）的 Cookie：401。
  const tampered = `${ok.cookie.slice(0, -2)}${ok.cookie.endsWith('AA') ? 'BB' : 'AA'}`;
  const forged = await httpCall(`${base}/api/overview`, { headers: withCookie(tampered) });
  assert.equal(forged.status, 401, '被篡改的会话 Cookie 必须被拒');

  // 登出：清 Cookie + 作废会话，同一枚 Cookie 立刻失效。
  const out = await postJSON(`${base}/api/logout`, {}, ok.cookie);
  assert.equal(out.status, 200);
  assert.match(out.setCookie, new RegExp(`^${SessionCookieName}=;`));
  assert.match(out.setCookie, /Max-Age=0/);
  assert.equal((await httpCall(`${base}/api/overview`, { headers: withCookie(ok.cookie) })).status, 401);
});

test('登录页与首页跳转：未登录的文档请求跳 /login，登录页自带主人令牌文件位置', async (t) => {
  const stack = await startPortal(t, { withLogin: true });
  const base = `http://${stack.addr}`;

  // 首页（以及任何无扩展名的 SPA 路径）未登录时 302 到登录页。
  for (const path of ['/', '/conversations/abc']) {
    const r = await httpCall(`${base}${path}`);
    assert.equal(r.status, 302, `${path} 未登录应跳到登录页`);
    assert.equal(r.location, '/login');
  }

  // 静态资源照旧可达（登录页之外的东西不该因为未登录变成坏图）。
  const asset = await httpCall(`${base}/index.html`);
  assert.equal(asset.status, 200);

  // 登录页：输入框 + 提交按钮 + 「主人令牌文件位于 …」提示；脚本外置（CSP 不放内联脚本）。
  const page = await httpCall(`${base}/login`);
  assert.equal(page.status, 200);
  assert.match(page.text, /<input id="token"[^>]*type="password"/);
  assert.match(page.text, /<button id="submit"/);
  assert.ok(page.text.includes('主人令牌文件位于'), '要提示主人令牌文件的位置');
  assert.ok(page.text.includes(stack.ownerFile), '提示里要写出实际的文件路径');
  assert.match(page.text, /<script src="\/login\.js" defer><\/script>/);
  assert.doesNotMatch(page.text, /<script>/, 'CSP 只允许同源脚本文件，不能写内联脚本');

  const script = await httpCall(`${base}/login.js`);
  assert.equal(script.status, 200);
  assert.match(script.text, /\/api\/login/);
  assert.equal(script.text.includes(stack.ownerToken), false, '脚本里不得出现令牌');

  // 登录之后首页回到门户本身。
  const ok = await login(stack);
  const home = await httpCall(`${base}/`, { headers: withCookie(ok.cookie) });
  assert.equal(home.status, 200);
  assert.match(home.text, /面板/);
});

test('门禁未配置（本地调试口径）：不拦截，/api/login 说明未启用', async (t) => {
  const stack = await startPortal(t, { withLogin: false });
  const base = `http://${stack.addr}`;
  assert.equal((await httpCall(`${base}/api/overview`)).status, 200, '未配置主人令牌文件时不启用门禁');
  const me = await httpCall(`${base}/api/me`);
  assert.equal(me.json.authenticated, false);
  assert.equal(me.json.loginRequired, false);
  const loginRes = await postJSON(`${base}/api/login`, { token: 'x' });
  assert.equal(loginRes.status, 503);
  assert.match(String(loginRes.json.error ?? ''), /未启用登录门禁/);
  const page = await httpCall(`${base}/login`);
  assert.match(page.text, /未启用登录门禁/);
});

// ---------- 出站帧头 cap ----------

test('出站帧带 cap：/api/message 的令牌可用门户公钥验签，字段与 12 小时有效期符合约定', async (t) => {
  const stack = await startPortal(t, { withLogin: true });
  const base = `http://${stack.addr}`;
  const ok = await login(stack);
  assert.equal(ok.status, 200);

  const before = Date.now();
  const sent = await postJSON(`${base}/api/message`, { text: '你好' }, ok.cookie);
  assert.equal(sent.status, 200, `发送消息应被受理（实际 ${String(sent.status)}: ${sent.text}）`);
  await waitFor(() => stack.reasoner.calls.length > 0, 3000, 'reasoner 收到 message');
  const call = stack.reasoner.calls[0];
  assert.equal(call?.method, 'message');
  assert.ok(call?.cap !== undefined && call.cap !== '', '发给 reasoner 的帧必须带 cap');

  const claims = verifyIndependently(stack.pub, String(call.cap));
  assert.equal(claims.v, 1);
  assert.equal(claims.iss, 'frontend', 'iss 必须是门户自己的服务名（取自配置）');
  assert.equal(claims.sub, 'local-owner');
  assert.equal(claims.role, 'owner');
  assert.deepEqual([...(claims.caps as string[])].sort(), ['admin', 'approve', 'files.write', 'session.read', 'session.write', 'shell']);
  const exp = Number(claims.exp) * 1000;
  assert.ok(exp > before + 11 * 3600 * 1000 && exp < before + 12 * 3600 * 1000 + 60_000, `exp 应是 12 小时后（实际 ${String(exp)}）`);
  assert.match(String(claims.jti ?? ''), /^[0-9A-Z]{26}$/, 'jti 应是随机标识');
  assert.deepEqual(parseCapability(stack.pub, String(call.cap)), {
    v: 1,
    iss: 'frontend',
    sub: 'local-owner',
    role: 'owner',
    caps: [...OwnerCaps],
    exp: claims.exp,
    jti: claims.jti,
  });

  // 同一会话的第二次请求复用同一枚令牌（不是每次请求新签）。
  const again = await postJSON(`${base}/api/message`, { text: '再说一句' }, ok.cookie);
  assert.equal(again.status, 200);
  await waitFor(() => stack.reasoner.calls.length > 1, 3000, 'reasoner 收到第二条消息');
  assert.equal(stack.reasoner.calls[1]?.cap, call.cap, '同一会话必须复用同一枚能力令牌');

  // 重新登录（新会话）会拿到新的 jti：令牌按会话独立（这是新的一次登录，不是同一会话）。
  const relogin = await login(stack);
  assert.notEqual(relogin.cookie, ok.cookie);
  const third = await postJSON(`${base}/api/message`, { text: '第三次登录后' }, relogin.cookie);
  assert.equal(third.status, 200);
  await waitFor(() => stack.reasoner.calls.length > 2, 3000, 'reasoner 收到第三条消息');
  assert.notEqual(stack.reasoner.calls[2]?.cap, call.cap, '不同会话是不同的令牌');
});

test('控制面也带 cap：设置修改的帧头令牌含 admin；未登录时根本发不出帧', async (t) => {
  const stack = await startPortal(t, { withLogin: true });
  const base = `http://${stack.addr}`;

  // 未登录：401，而且一条帧都没发出去（零副作用）。
  const denied = await postJSON(`${base}/api/settings/set`, { service: 'reasoner', key: 'k', value: 'v' });
  assert.equal(denied.status, 401);
  assert.equal(stack.center.calls.filter((c) => c.method === 'set_setting').length, 0);

  const ok = await login(stack);
  const set = await postJSON(`${base}/api/settings/set`, { service: 'reasoner', key: 'k', value: 'v' }, ok.cookie);
  assert.equal(set.status, 200);
  const call = stack.center.calls.find((c) => c.method === 'set_setting');
  assert.ok(call !== undefined);
  assert.ok(call.cap !== undefined && call.cap !== '', 'set_setting 必须带 cap（它要求 admin）');
  const claims = verifyIndependently(stack.pub, String(call.cap));
  assert.equal(claims.iss, 'frontend');
  assert.equal(claims.role, 'owner');
  assert.ok((claims.caps as string[]).includes('admin'), '管理操作要求 admin 能力');
});

test('后台调用不伪造令牌：启动兜底拉 timer 列表 / 注册与心跳都不带 cap', async (t) => {
  const stack = await startPortal(t, { withLogin: true });
  // 启动兜底的 timer.list 由门户自己发起（没有请求上下文）：帧头不该有 cap。
  await waitFor(() => stack.timer.calls.length > 0, 3000, '门户向 timer 拉列表');
  assert.equal(stack.timer.calls[0]?.method, 'list');
  assert.equal(stack.timer.calls[0]?.cap, undefined, '后台调用不得伪造能力令牌');

  // 注册帧与控制面心跳同理（它们表达的是连接身份，不是能力）。
  const register = stack.center.calls.find((c) => c.method === 'register');
  assert.ok(register !== undefined);
  assert.equal(register.cap, undefined);
  await waitFor(() => stack.center.heartbeats > 0, 3000, '门户发心跳');
});
