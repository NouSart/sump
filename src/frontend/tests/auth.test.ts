// 连接认证的基础件：Ed25519 密钥、签名对象的字节布局、hello.auth 的签名 / 验签、nonce 窗口。
//
// 与 Go / Python 互验的锚点是 RFC 8032 的测试向量（三语言共用）：同一个种子必须解出
// 同一个公钥，空消息的签名必须逐字节一致。签名对象不是「某个 Map 序列化之后的样子」，
// 而是 utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)——这里逐字节钉住。
import assert from 'node:assert/strict';
import { mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { sign, verify } from 'node:crypto';
import test from 'node:test';
import {
  DefaultAuthMode,
  HelloAuthenticator,
  HelloNonceCache,
  decodeBase64URL,
  ed25519PrivateKeyFromSeed,
  ed25519PublicKeyFromRaw,
  encodeBase64URL,
  helloAuthMaxSkewSeconds,
  helloAuthNonceTTLMS,
  helloSignBytes,
  loadOrCreateSigningKey,
  loadPortalIdentity,
  parseAuthMode,
  parseHelloAuth,
  publicKeyBase64URL,
  readEnrollToken,
  signHello,
  signHelloAuth,
  verifyHello,
  type HelloAuth,
  type HelloContext,
  type HelloVerifyResult,
} from '../src/server/auth.ts';

const silent = (): void => {};

// RFC 8032 §7.1 TEST 1：种子 / 公钥 / 空消息的签名（十六进制，三语言共用）。
const rfcSeedHex = '9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60';
const rfcPubHex = 'd75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a';
const rfcEmptySigHex =
  'e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b';

const rfcSeed = Buffer.from(rfcSeedHex, 'hex');
const rfcPub = Buffer.from(rfcPubHex, 'hex');

async function tempDir(): Promise<string> {
  return mkdtemp(join(tmpdir(), 'sump-auth-'));
}

// makeAuth 用给定种子伪造一份 hello.auth（nonceByte 只用来让各条用例的 nonce 互不相同）。
function makeAuth(name: string, ts: string, seed: Uint8Array = rfcSeed, nonceByte = 1): HelloAuth {
  const nonce = encodeBase64URL(Buffer.alloc(16, nonceByte));
  return { name, ts, nonce, sig: signHello(seed, name, nonce, ts) };
}

test('RFC 8032 向量：种子解出的公钥与空消息签名逐字节一致', () => {
  // 种子 → 公钥（我们的实现必须与向量一致，否则三语言的验签全对不上）。
  assert.deepEqual(decodeBase64URL(publicKeyBase64URL(rfcSeed)), rfcPub);
  assert.equal(publicKeyBase64URL(rfcSeed), encodeBase64URL(rfcPub));

  // 用我们的「种子 → 私钥对象」路径签名（node:crypto 的 ed25519）：空消息的签名与向量逐字节一致。
  const got = sign(null, Buffer.alloc(0), ed25519PrivateKeyFromSeed(rfcSeed));
  assert.deepEqual(got, Buffer.from(rfcEmptySigHex, 'hex'));
  assert.equal(got.length, 64);

  // 反向：向量里的公钥（原始 32 字节装载）+ 向量里的签名，空消息验签通过。
  const pub = ed25519PublicKeyFromRaw(rfcPub);
  assert.ok(pub !== null, '32 字节公钥应能装成 KeyObject');
  assert.equal(verify(null, Buffer.alloc(0), pub, Buffer.from(rfcEmptySigHex, 'hex')), true);
});

test('签名对象是 utf8(name) || 0x00 || utf8(nonce) || 0x00 || utf8(ts)，不做 Map 序列化', () => {
  assert.deepEqual([...helloSignBytes('a', 'b', '1')], [0x61, 0x00, 0x62, 0x00, 0x31]);

  const name = 'frontend';
  const nonce = 'AAECAwQFBgcICQoLDA0ODw';
  const ts = '1700000000';
  const got = helloSignBytes(name, nonce, ts);
  const want = Buffer.concat([
    Buffer.from(name, 'utf8'),
    Buffer.from([0x00]),
    Buffer.from(nonce, 'utf8'),
    Buffer.from([0x00]),
    Buffer.from(ts, 'utf8'),
  ]);
  assert.deepEqual(got, want);
  // 明确不是 JSON：JSON 会带引号 / 花括号，跨语言重排一次就对不上。
  assert.notEqual(got.toString('utf8'), JSON.stringify({ name, nonce, ts }));
});

test('signHello / verifyHello：签的是原始字节，改名 / 改 nonce / 改 ts 都验不过', () => {
  const nonce = 'AAECAwQFBgcICQoLDA0ODw';
  const ts = '1700000000';
  const sig = signHello(rfcSeed, 'frontend', nonce, ts);

  // 我们的签名能被 node:crypto 用向量公钥独立验证（说明签名确实覆盖同一份字节）。
  const pub = ed25519PublicKeyFromRaw(rfcPub);
  assert.ok(pub !== null);
  assert.equal(verify(null, helloSignBytes('frontend', nonce, ts), pub, Buffer.from(sig, 'base64url')), true);

  assert.equal(verifyHello(rfcPub, 'frontend', nonce, ts, sig), true);
  assert.equal(verifyHello(rfcPub, 'other', nonce, ts, sig), false, '换名字应验不过');
  assert.equal(verifyHello(rfcPub, 'frontend', `${nonce}x`, ts, sig), false, '换 nonce 应验不过');
  assert.equal(verifyHello(rfcPub, 'frontend', nonce, '1700000001', sig), false, '换 ts 应验不过');
  assert.equal(verifyHello(rfcPub, 'frontend', nonce, ts, ''), false, '空签名应验不过');
  assert.equal(verifyHello(rfcPub, 'frontend', nonce, ts, 'not-base64url!'), false, '非法编码应验不过');
  assert.equal(verifyHello(new Uint8Array(31), 'frontend', nonce, ts, sig), false, '公钥长度不对应验不过');
});

test('decodeBase64URL 严格：只认无填充 base64url', () => {
  assert.deepEqual(decodeBase64URL('AQID'), Buffer.from([1, 2, 3]));
  assert.equal(decodeBase64URL('AQID='), null, '带填充不接受');
  assert.equal(decodeBase64URL('not base64url!'), null);
  assert.equal(decodeBase64URL(''), null);
});

test('签名密钥：首次生成并落盘，第二次复用同一把（公钥不变）', async () => {
  const dir = await tempDir();
  const path = join(dir, 'keys', 'frontend.key');

  const first = loadOrCreateSigningKey(path, silent);
  assert.equal(first.file, path);
  assert.equal(first.seed.length, 32);
  const fileText = (await readFile(path, 'utf8')).trim();
  assert.equal(fileText, encodeBase64URL(first.seed), '私钥文件应是无填充 base64url 的 32 字节种子');
  assert.equal(decodeBase64URL(fileText)?.length, 32);
  assert.equal(first.publicKey, publicKeyBase64URL(first.seed));

  const second = loadOrCreateSigningKey(path, silent);
  assert.equal(second.publicKey, first.publicKey, '重启必须复用同一把身份，不能悄悄换');
  assert.deepEqual(Buffer.from(second.seed), Buffer.from(first.seed));
});

test('签名密钥：坏文件让启动失败，不静默重新生成', async () => {
  const dir = await tempDir();
  const bad = join(dir, 'bad.key');
  await writeFile(bad, 'not/base64url!\n', 'utf8');
  assert.throws(() => loadOrCreateSigningKey(bad, silent), /不是无填充 base64url/);
  assert.equal((await readFile(bad, 'utf8')).trim(), 'not/base64url!', '坏文件不能被改写');

  const short = join(dir, 'short.key');
  await writeFile(short, encodeBase64URL(Buffer.from([1, 2, 3])), 'utf8');
  assert.throws(() => loadOrCreateSigningKey(short, silent), /32 字节种子/);
});

test("签名密钥：'-' 只放内存，每次都是新身份（不落盘、不复用）", () => {
  const a = loadOrCreateSigningKey('-', silent);
  const b = loadOrCreateSigningKey('-', silent);
  assert.equal(a.file, '-');
  assert.equal(a.seed.length, 32);
  assert.equal(a.publicKey, publicKeyBase64URL(a.seed));
  assert.notEqual(a.publicKey, b.publicKey, '内存密钥不落盘，重启 / 重来就是新身份');
});

test('注册令牌：读文件去空白；文件不存在 / 为空都报错', async () => {
  const dir = await tempDir();
  const ok = join(dir, 'frontend.token');
  await writeFile(ok, '  tok-abc\n', 'utf8');
  assert.equal(readEnrollToken(ok), 'tok-abc');

  assert.throws(() => readEnrollToken(join(dir, 'nope.token')), /读注册令牌文件/);

  const empty = join(dir, 'empty.token');
  await writeFile(empty, ' \n\t\n', 'utf8');
  assert.throws(() => readEnrollToken(empty), /为空/);
});

test('loadPortalIdentity：令牌有则带上、没有则不带；身份来自同一个密钥文件', async () => {
  const dir = await tempDir();
  const keyFile = join(dir, 'frontend.key');
  const enrollFile = join(dir, 'frontend.token');
  await writeFile(enrollFile, 'tok-xyz\n', 'utf8');

  const withToken = loadPortalIdentity({ name: 'frontend', keyFile, enrollFile, log: silent });
  assert.equal(withToken.enrollToken, 'tok-xyz');
  const seed = decodeBase64URL((await readFile(keyFile, 'utf8')).trim());
  assert.ok(seed !== null, '密钥文件应是无填充 base64url');
  assert.equal(withToken.key.publicKey, publicKeyBase64URL(seed));

  const withoutToken = loadPortalIdentity({ name: 'frontend', keyFile, log: silent });
  assert.equal(withoutToken.enrollToken, undefined, '没配令牌文件时注册载荷不该带令牌');
  assert.equal(withoutToken.key.publicKey, withToken.key.publicKey, '两次装配用的是同一把身份');

  // 配了令牌文件却不存在 → 启动失败（不静默降级成无令牌注册）。
  assert.throws(
    () => loadPortalIdentity({ name: 'frontend', keyFile, enrollFile: join(dir, 'missing.token'), log: silent }),
    /读注册令牌文件/,
  );
});

test('signHelloAuth：每次现算 nonce（16 字节 base64url）与 ts（Unix 秒），签名可验', () => {
  const a = signHelloAuth('frontend', rfcSeed);
  const b = signHelloAuth('frontend', rfcSeed);
  assert.equal(a.name, 'frontend');
  assert.equal(decodeBase64URL(a.nonce)?.length, 16);
  assert.notEqual(a.nonce, b.nonce, 'nonce 不能复用');
  assert.match(a.ts, /^\d+$/);
  const skew = Math.abs(Date.now() - Number(a.ts) * 1000);
  assert.ok(skew < 5_000, `ts 应是当前 Unix 秒（偏差 ${skew}ms）`);
  assert.equal(verifyHello(rfcPub, a.name, a.nonce, a.ts, a.sig), true);
});

test('parseHelloAuth：形状不对就是 undefined（不猜、不补默认值）', () => {
  assert.equal(parseHelloAuth(undefined), undefined);
  assert.equal(parseHelloAuth('auth'), undefined);
  assert.equal(parseHelloAuth({ name: 'a', ts: '1', nonce: 'n' }), undefined);
  assert.deepEqual(parseHelloAuth({ name: 'a', ts: '1', nonce: 'n', sig: 's', extra: 1 }), {
    name: 'a',
    ts: '1',
    nonce: 'n',
    sig: 's',
  });
});

test('parseAuthMode：只接受 strict / off，默认即严格', () => {
  assert.equal(DefaultAuthMode, 'strict', '默认口径必须是 strict：off 只能显式指定');
  assert.equal(parseAuthMode('strict'), 'strict');
  assert.equal(parseAuthMode('off'), 'off');
  assert.throws(() => parseAuthMode('on'), /未知的连接认证模式/);
});

test('默认即严格：DefaultAuthMode 是 strict（off 不再是缺省，只能显式关闭）', () => {
  assert.equal(DefaultAuthMode, 'strict');
  assert.notEqual(DefaultAuthMode, 'off');
});

test('HelloNonceCache：窗口内重放返回 true，过期后可再用，条目会被清掉', () => {
  let now = 1_000_000;
  const cache = new HelloNonceCache(() => now);
  assert.equal(cache.replay('n1'), false, '首次出现放行');
  assert.equal(cache.replay('n1'), true, '窗口内重放拒绝');
  assert.equal(cache.replay('n2'), false);
  assert.equal(cache.size, 2);

  now += helloAuthNonceTTLMS - 1;
  assert.equal(cache.replay('n1'), true, '还没到 10 分钟仍算重放');

  now += 2;
  assert.equal(cache.replay('n1'), false, '过了窗口可以重新出现（缓存里也会被清掉）');
  assert.equal(cache.size, 1, '过期条目应被清理，缓存不无界增长');
});

// verifierFor 模拟「名册里只有该名字的公钥」的名册验签（与 app.ts 的 verifyRosterHello 同口径）。
function verifierFor(name: string, pub: Uint8Array): (ctx: HelloContext) => HelloVerifyResult {
  return (ctx) => {
    const a = ctx.auth;
    if (a === undefined) return { denied: 'hello.auth 缺失' };
    if (a.name !== ctx.actor) return { denied: 'auth.name 与声明的 actor 不符' };
    if (a.name !== name) return { denied: '名册里没有该名字的公钥' };
    if (!verifyHello(pub, a.name, a.nonce, a.ts, a.sig)) return { denied: '签名验不过' };
    return { peer: a.name };
  };
}

test('HelloAuthenticator：缺 auth / 字段不全 / ts 超窗 / nonce 重放 / 验签不过都拒绝', () => {
  const nowMS = Date.now();
  let now = nowMS;
  const counter = new HelloAuthenticator({ verifier: verifierFor('frontend', rfcPub), now: () => now });
  const ts = String(Math.floor(nowMS / 1000));

  // 缺 auth。
  assert.ok('denied' in counter.authenticate({ actor: 'frontend' }));

  // 正常通过：连接身份 = hello.auth.name。
  const good = makeAuth('frontend', ts);
  assert.deepEqual(counter.authenticate({ actor: 'frontend', auth: good }), { peer: 'frontend' });

  // 同一份 auth 再来一次 = nonce 重放。
  const replay = counter.authenticate({ actor: 'frontend', auth: good });
  assert.ok('denied' in replay);
  assert.match(replay.denied, /nonce/);

  // 声明的 actor 与 auth.name 不符 / 签名被改：都拒绝。
  assert.match(
    (counter.authenticate({ actor: 'shell', auth: makeAuth('frontend', ts, rfcSeed, 2) }) as { denied: string }).denied,
    /actor/,
  );
  const tampered = makeAuth('frontend', ts, rfcSeed, 3);
  // 改中间的字符（不是末尾两位：末尾只承载填充位，改了可能解出同样的字节）。
  const flipped = `${tampered.sig.slice(0, 10)}${tampered.sig[10] === 'A' ? 'B' : 'A'}${tampered.sig.slice(11)}`;
  assert.match(
    (counter.authenticate({ actor: 'frontend', auth: { ...tampered, sig: flipped } }) as { denied: string }).denied,
    /验不过/,
  );

  // 字段不完整（缺 nonce）与 ts 不是十进制。
  assert.ok('denied' in counter.authenticate({ actor: 'frontend', auth: { name: 'frontend', ts, nonce: '', sig: 'x' } }));
  assert.ok('denied' in counter.authenticate({ actor: 'frontend', auth: { ...makeAuth('frontend', '1.5', rfcSeed, 4) } }));

  // ts 超窗：把本地时间往后 / 往前各拨到 ±300 秒之外。
  const tooOld = makeAuth('frontend', ts, rfcSeed, 5);
  now = nowMS + (helloAuthMaxSkewSeconds + 1) * 1000;
  const oldResult = counter.authenticate({ actor: 'frontend', auth: tooOld });
  assert.ok('denied' in oldResult);
  assert.match(oldResult.denied, /偏差超过/);

  const fromFuture = makeAuth('frontend', String(Math.floor(now / 1000) + helloAuthMaxSkewSeconds + 1), rfcSeed, 6);
  const futureResult = counter.authenticate({ actor: 'frontend', auth: fromFuture });
  assert.ok('denied' in futureResult);
  assert.match(futureResult.denied, /偏差超过/);
});
