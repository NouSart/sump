import assert from 'node:assert/strict';
import test from 'node:test';
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import WebSocket, { WebSocketServer } from 'ws';
import { decode, encode } from '@msgpack/msgpack';
import {
  SPv2RemoteError,
  SPv2Session,
  SPv2UnavailableError,
  checkDeliverAuthority,
  checkSPv2Trust,
  createSPv2WSS,
  dialSPv2Once,
  encodeFrame,
  decodeFrame,
  spv2Addr,
} from '../src/server/spv2.ts';
import { newID } from '../src/server/protocol.ts';
import { portalMethods } from '../src/server/service.ts';

function listen(wss: WebSocketServer): Promise<number> {
  return new Promise((resolve) => {
    wss.on('listening', () => {
      const a = wss.address();
      resolve(typeof a === 'object' && a !== null ? a.port : 0);
    });
  });
}

// spec §5.1：客户端第一条帧是 hello；测试桩必须回服务卡并把它与业务帧分开。
function helloReplyObj(f: Record<string, unknown>): Record<string, unknown> {
  const to = (f.to as { id?: string } | undefined)?.id ?? 'peer';
  return {
    v: 'spv2.1',
    id: 'hello-reply',
    type: 'reply',
    work: f.work,
    from: { kind: 'service', id: to },
    to: f.from,
    reply_to: f.id,
    status: 'ok',
    body: encode({
      card: {
        protocol: 'spv2.1',
        name: to,
        actor: { kind: 'service', id: to },
        version: 'stub',
        capabilities: ['msgpack', 'json'],
        methods: [],
        limits: { max_body: 1 << 20, max_stream: 32 },
        observability: { health: true, metrics: true, format: 'spv2.metrics.v1' },
      },
    }),
  };
}

function helloReplyFrame(f: Frame): Frame {
  return {
    v: 'spv2.1',
    id: 'hello-reply',
    type: 'reply',
    work: f.work,
    from: { kind: 'service', id: f.to.id },
    to: f.from,
    reply_to: f.id,
    status: 'ok',
    body: encode({
      card: {
        protocol: 'spv2.1',
        name: f.to.id,
        actor: { kind: 'service', id: f.to.id },
        version: 'stub',
        capabilities: ['msgpack', 'json'],
        methods: [],
        limits: { max_body: 1 << 20, max_stream: 32 },
        observability: { health: true, metrics: true, format: 'spv2.metrics.v1' },
      },
    }),
  };
}

test('newID：26 字符 ULID 形态且互不相同', () => {
  const a = newID();
  const b = newID();
  assert.equal(a.length, 26);
  assert.match(a, /^[0-9A-HJKMNP-TV-Z]{26}$/);
  assert.notEqual(a, b);
});

test('spv2Addr 补 /spv2 后缀，已有后缀不重复', () => {
  assert.equal(spv2Addr('ws://h:1'), 'ws://h:1/spv2');
  assert.equal(spv2Addr('ws://h:1/spv2'), 'ws://h:1/spv2');
});

test('encode/decode frame 保留 body 为 bin', () => {
  const f = {
    v: 'spv2.1',
    id: '01J0000000000000000000000',
    type: 'call',
    work: '01J0000000000000000000001',
    from: { kind: 'service', id: 'frontend' },
    to: { kind: 'service', id: 'reasoner' },
    method: 'message',
    content_type: 'application/msgpack',
    body: encode({ text: 'hi' }),
  };
  const back = decodeFrame(encodeFrame(f));
  assert.equal(back.type, 'call');
  assert.equal(back.from.id, 'frontend');
  assert.equal(back.to.id, 'reasoner');
  assert.ok(back.body instanceof Uint8Array);
  assert.deepEqual(decode(back.body!), { text: 'hi' });
});

test('dialSPv2Once 收发 call/reply', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decode(data as Uint8Array) as Record<string, unknown>;
      if (f.method === 'hello') {
        ws.send(encode(helloReplyObj(f)));
        return;
      }
      assert.equal(f.type, 'call');
      assert.equal(f.method, 'echo');
      const reply = {
        v: 'spv2.1',
        id: '01J0000000000000000000002',
        type: 'reply',
        work: f.work,
        from: { kind: 'service', id: 'peer' },
        to: f.from,
        reply_to: f.id,
        status: 'ok',
        body: encode({ text: 'pong' }),
      };
      ws.send(encode(reply));
    });
  });
  try {
    const out = await dialSPv2Once(`ws://127.0.0.1:${port}`, 'frontend', 'peer', 'echo', { text: 'hi' }, 2000);
    assert.deepEqual(out, { text: 'pong' });
  } finally {
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

test('dialSPv2Once 把 status=error 映射成 SPv2RemoteError', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decode(data as Uint8Array) as Record<string, unknown>;
      if (f.method === 'hello') {
        ws.send(encode(helloReplyObj(f)));
        return;
      }
      ws.send(
        encode({
          v: 'spv2.1',
          id: '01J0000000000000000000003',
          type: 'reply',
          work: f.work,
          from: { kind: 'service', id: 'peer' },
          to: f.from,
          reply_to: f.id,
          status: 'error',
          error: { code: 'permission_denied', message: 'no', retryable: false },
        }),
      );
    });
  });
  try {
    await assert.rejects(
      dialSPv2Once(`ws://127.0.0.1:${port}`, 'frontend', 'peer', 'echo', undefined, 2000),
      (err: unknown) => err instanceof SPv2RemoteError && err.code === 'permission_denied',
    );
  } finally {
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

test('dialSPv2Once 连接失败抛 SPv2UnavailableError', async () => {
  await assert.rejects(
    dialSPv2Once('ws://127.0.0.1:1', 'frontend', 'peer', 'echo', undefined, 500),
    (err: unknown) => err instanceof SPv2UnavailableError,
  );
});

test('createSPv2WSS 处理 deliver 并回执', async () => {
  let delivered: { conversationId: string; text: string } | null = null;
  const wss = createSPv2WSS(
    'frontend',
    () => {},
    {
      // 这个用例只验传输/回执形状；归属校验另有专门用例。
      authorizeDeliver: async () => null,
      onDeliver: (m) => {
        delivered = { conversationId: m.conversationId, text: m.text };
      },
      onTimers: () => true,
      onApproval: () => {},
      onProgress: () => true,
      onTerminal: () => true,
    },
  );
  const server = createServer();
  server.on('upgrade', (req, socket, head) => {
    wss.handleUpgrade(req, socket, head, (ws) => wss.emit('connection', ws, req));
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()));
  const port = (server.address() as AddressInfo).port;
  try {
    const out = await dialSPv2Once(
      `ws://127.0.0.1:${port}`,
      'reasoner',
      'frontend',
      'deliver',
      { text: 'hi', conversation_id: 'frontend:private:owner' },
      2000,
    );
    assert.deepEqual(out, { delivered: true });
    assert.deepEqual(delivered, { conversationId: 'frontend:private:owner', text: 'hi' });
    // conversation_id 为空串时必须回落到门户默认会话，而不是把空串当会话 id。
    const out2 = await dialSPv2Once(
      `ws://127.0.0.1:${port}`,
      'reasoner',
      'frontend',
      'deliver',
      { text: 'again', conversation_id: '' },
      2000,
    );
    assert.deepEqual(out2, { delivered: true });
    assert.deepEqual(delivered, { conversationId: 'frontend:private:owner', text: 'again' });
  } finally {
    for (const ws of wss.clients) ws.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test('原生事件 body 为零长字节时按无 body 投递，不触发解码错误', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  const events: { method: string; body: unknown }[] = [];
  const errors: Error[] = [];
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decodeFrame(new Uint8Array(data as Buffer));
      if (f.type === 'call' && f.method === 'hello') {
        ws.send(encodeFrame(helloReplyFrame(f)));
        return;
      }
      if (f.type !== 'call') return;
      ws.send(encodeFrame({
        v: 'spv2.1', id: 'r', type: 'reply', work: f.work,
        from: { kind: 'service', id: 'center' }, to: f.from, reply_to: f.id,
        status: 'ok', body: new Uint8Array(),
      }));
      ws.send(encodeFrame({
        v: 'spv2.1', id: 'ev-empty', type: 'event', work: f.work,
        from: { kind: 'service', id: 'center' }, to: f.from,
        method: 'tick', body: new Uint8Array(0),
      }));
    });
  });
  try {
    const session = await SPv2Session.dial(`ws://127.0.0.1:${port}`, 'frontend', 'center', {
      onEvent: (ev) => events.push(ev),
      onError: (err) => errors.push(err),
    });
    // §5.1 握手已在 Session.dial 内完成；这里直接用一条业务 call 验证零长 body。
    assert.equal(await session.call('empty', undefined), undefined);
    const deadline = Date.now() + 2000;
    while (events.length === 0 && Date.now() < deadline) await new Promise((r) => setTimeout(r, 5));
    assert.deepEqual(events, [{ method: 'tick', body: undefined }]);
    assert.deepEqual(errors, []);
    session.close();
  } finally {
    for (const ws of wss.clients) ws.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

test('spv2Addr 处理末尾斜杠，不产生双斜杠', () => {
  assert.equal(spv2Addr('ws://h:1/'), 'ws://h:1/spv2');
});

test('dialSPv2Once 忽略 reply_to 不匹配的 reply', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decode(data as Uint8Array) as Record<string, unknown>;
      if (f.method === 'hello') {
        ws.send(encode(helloReplyObj(f)));
        return;
      }
      ws.send(
        encode({
          v: 'spv2.1',
          id: 'wrong',
          type: 'reply',
          work: f.work,
          from: { kind: 'service', id: 'peer' },
          to: f.from,
          reply_to: 'other',
          status: 'ok',
          body: encode({ text: 'wrong' }),
        }),
      );
    });
  });
  try {
    await assert.rejects(
      dialSPv2Once(`ws://127.0.0.1:${port}`, 'frontend', 'peer', 'echo', undefined, 300),
      /超时/,
    );
  } finally {
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

test('dialSPv2Once 空错误码回落 internal', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decode(data as Uint8Array) as Record<string, unknown>;
      if (f.method === 'hello') {
        ws.send(encode(helloReplyObj(f)));
        return;
      }
      ws.send(
        encode({
          v: 'spv2.1', id: 'e', type: 'reply', work: f.work,
          from: { kind: 'service', id: 'peer' }, to: f.from, reply_to: f.id,
          status: 'error', error: { code: '', message: 'bad', retryable: false },
        }),
      );
    });
  });
  try {
    await assert.rejects(
      dialSPv2Once(`ws://127.0.0.1:${port}`, 'frontend', 'peer', 'echo', undefined, 1000),
      (err: unknown) => err instanceof SPv2RemoteError && err.code === 'internal',
    );
  } finally {
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

test('dialSPv2Once 空 body 解析为 undefined', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decode(data as Uint8Array) as Record<string, unknown>;
      if (f.method === 'hello') {
        ws.send(encode(helloReplyObj(f)));
        return;
      }
      ws.send(
        encode({
          v: 'spv2.1', id: 'b', type: 'reply', work: f.work,
          from: { kind: 'service', id: 'peer' }, to: f.from, reply_to: f.id, status: 'ok', body: new Uint8Array(),
        }),
      );
    });
  });
  try {
    assert.equal(await dialSPv2Once(`ws://127.0.0.1:${port}`, 'frontend', 'peer', 'echo', undefined, 1000), undefined);
  } finally {
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

async function withPortalEndpoint(
  handlers: Parameters<typeof createSPv2WSS>[2],
  fn: (url: string) => Promise<void>,
  methods?: Parameters<typeof createSPv2WSS>[3],
): Promise<void> {
  const wss = createSPv2WSS('frontend', () => {}, handlers, methods);
  const server = createServer();
  server.on('upgrade', (req, socket, head) => {
    wss.handleUpgrade(req, socket, head, (ws) => wss.emit('connection', ws, req));
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()));
  const port = (server.address() as AddressInfo).port;
  try {
    await fn(`ws://127.0.0.1:${port}`);
  } finally {
    for (const ws of wss.clients) ws.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
}

test('createSPv2WSS timer_state 与非法 progress/report_result', async () => {
  let timers = 0;
  let progress = 0;
  let terminal = 0;
  await withPortalEndpoint(
    {
      onDeliver: () => {},
      onTimers: () => { timers += 1; return true; },
      onApproval: () => {},
      onProgress: () => { progress += 1; return true; },
      onTerminal: () => { terminal += 1; return true; },
    },
    async (url) => {
      const ok = await dialSPv2Once(url, 'timer', 'frontend', 'timer_state', { boss: '', seq: 1, timers: [] }, 1000) as { accepted?: boolean };
      assert.equal(ok.accepted, true);
      const badProgress = await dialSPv2Once(url, 'reasoner', 'frontend', 'progress', { seq: 'bad' }, 1000) as { accepted?: boolean };
      assert.equal(badProgress.accepted, false);
      const badTerminal = await dialSPv2Once(url, 'shell', 'frontend', 'report_result', { item_id: '' }, 1000) as { accepted?: boolean };
      assert.equal(badTerminal.accepted, false);
    },
  );
  assert.equal(timers, 1);
  assert.equal(progress, 0);
  assert.equal(terminal, 0);
});

test('createSPv2WSS 未知 method 回 not_found', async () => {
  await withPortalEndpoint(
    { onDeliver: () => {}, onTimers: () => true, onApproval: () => {}, onProgress: () => true, onTerminal: () => true },
    async (url) => {
      await assert.rejects(
        dialSPv2Once(url, 'x', 'frontend', 'nope', undefined, 1000),
        (err: unknown) => err instanceof SPv2RemoteError && err.code === 'not_found',
      );
    },
  );
});

test('checkSPv2Trust 拒绝不受信 Host', () => {
  const cfg = { boundAddr: '127.0.0.1:1', trustedHosts: [] };
  assert.equal(checkSPv2Trust('127.0.0.1:1', undefined, cfg), null);
  assert.ok(checkSPv2Trust('evil.example', undefined, cfg));
});

test('SPv2Session 空 body/事件/错误/关闭边界', async () => {
  const wss = new WebSocketServer({ port: 0 });
  const port = await listen(wss);
  wss.on('connection', (ws) => {
    ws.on('message', (data) => {
      const f = decodeFrame(new Uint8Array(data as Buffer));
      if (f.type === 'call') {
        if (f.method === 'hello') {
          ws.send(encodeFrame(helloReplyFrame(f)));
          return;
        }
        if (f.method === 'error') {
          ws.send(encodeFrame({
            v: 'spv2.1', id: 'e', type: 'reply', work: f.work,
            from: { kind: 'service', id: 'center' }, to: f.from, reply_to: f.id,
            status: 'error', error: { code: 'invalid_argument', message: 'bad', retryable: false },
          }));
          return;
        }
        ws.send(encodeFrame({
          v: 'spv2.1', id: 'r', type: 'reply', work: f.work,
          from: { kind: 'service', id: 'center' }, to: f.from, reply_to: f.id,
          status: 'ok', body: new Uint8Array(),
        }));
        return;
      }
      if (f.type === 'event') {
        ws.send(encodeFrame({
          v: 'spv2.1', id: 'ev', type: 'event', work: f.work,
          from: { kind: 'service', id: 'center' }, to: f.from,
          method: 'tick', body: f.method === 'withbody' ? encode({ x: 1 }) : undefined,
        }));
      }
    });
  });
  const events: { method: string; body: unknown }[] = [];
  try {
    const session = await SPv2Session.dial(`ws://127.0.0.1:${port}`, 'frontend', 'center', {
      onEvent: (ev) => events.push(ev),
    });
    assert.equal(await session.call('empty', undefined), undefined);
    await assert.rejects(session.call('error', undefined), (err: unknown) => err instanceof SPv2RemoteError);
    assert.equal(session.sendEvent('nobody', undefined), true);
    assert.equal(session.sendEvent('withbody', { x: 1 }), true);
    const deadline = Date.now() + 2000;
    while (events.length < 2 && Date.now() < deadline) await new Promise((r) => setTimeout(r, 5));
    assert.deepEqual(events, [
      { method: 'tick', body: undefined },
      { method: 'tick', body: { x: 1 } },
    ]);
    session.close();
    await assert.rejects(session.call('after-close', undefined), /SPv2 连接不可用/);
  } finally {
    await new Promise<void>((resolve) => wss.close(() => resolve()));
  }
});

test('createSPv2WSS deliver：authorizeDeliver 拒绝 → permission_denied', async () => {
  const wss = createSPv2WSS('frontend', () => {}, {
    authorizeDeliver: async () => '不是这条 work 的 agent/owner',
    onDeliver: () => {
      throw new Error('不该被投递');
    },
    onTimers: () => true,
    onApproval: () => {},
    onProgress: () => true,
    onTerminal: () => true,
  });
  const server = createServer();
  server.on('upgrade', (req, socket, head) => {
    wss.handleUpgrade(req, socket, head, (ws) => wss.emit('connection', ws, req));
  });
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', () => resolve()));
  const port = (server.address() as AddressInfo).port;
  try {
    await assert.rejects(
      dialSPv2Once(`ws://127.0.0.1:${port}`, 'reasoner', 'frontend', 'deliver', { text: 'hi' }, 2000),
      (err: unknown) => err instanceof SPv2RemoteError && err.code === 'permission_denied',
    );
  } finally {
    for (const ws of wss.clients) ws.terminate();
    await new Promise<void>((resolve) => wss.close(() => resolve()));
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test('checkDeliverAuthority：只放行 work.agent+runtime / work.owner+owner', () => {
  const work = { agent: { kind: 'agent', id: 'reasoner' }, owner: { kind: 'human', id: 'owner' } };
  assert.equal(checkDeliverAuthority(work, { kind: 'agent', id: 'reasoner', authority: 'runtime' }), null);
  assert.equal(checkDeliverAuthority(work, { kind: 'human', id: 'owner', authority: 'owner' }), null);
  assert.notEqual(checkDeliverAuthority(work, { kind: 'agent', id: 'reasoner', authority: 'none' }), null);
  assert.notEqual(checkDeliverAuthority(work, { kind: 'agent', id: 'intruder', authority: 'runtime' }), null);
  assert.notEqual(checkDeliverAuthority(work, { kind: 'human', id: 'owner', authority: 'runtime' }), null);
  assert.notEqual(checkDeliverAuthority(undefined, { kind: 'agent', id: 'reasoner', authority: 'runtime' }), null);
});

// ---------- deliver 幂等重放与门户发布 ----------

// rawPortalClient 是一条手工 SPv2 客户端连接：hello 握手后可多次 call，
// 帧头可带 idempotency_key（dialSPv2Once 不支持幂等键，这里自己构帧）。
async function rawPortalClient(url: string, work = newID(), caller = 'reasoner'): Promise<{
  call: (method: string, input: unknown, idemKey?: string) => Promise<unknown>;
  close: () => void;
}> {
  const ws = new WebSocket(url);
  const pending = new Map<string, (f: ReturnType<typeof decodeFrame>) => void>();
  ws.on('message', (data) => {
    const f = decodeFrame(new Uint8Array(data as Buffer));
    if (f.type !== 'reply') return;
    const resolve = pending.get(f.reply_to ?? '');
    if (resolve !== undefined) {
      pending.delete(f.reply_to ?? '');
      resolve(f);
    }
  });
  const send = (method: string, input: unknown, idemKey?: string): Promise<unknown> => {
    const id = newID();
    const frame: Parameters<typeof encodeFrame>[0] = {
      v: 'spv2.1', id, type: 'call', work,
      from: { kind: 'agent', id: caller, authority: 'runtime' },
      to: { kind: 'service', id: 'frontend' },
      method, content_type: 'application/msgpack', body: encode(input ?? {}),
    };
    if (idemKey !== undefined) frame.idempotency_key = idemKey;
    return new Promise<unknown>((resolve, reject) => {
      const timer = setTimeout(() => {
        pending.delete(id);
        reject(new Error(`等待 ${method} 回执超时`));
      }, 3000);
      pending.set(id, (f) => {
        clearTimeout(timer);
        if (f.status === 'error') {
          reject(new Error(f.error?.message ?? '远端错误'));
          return;
        }
        resolve(f.body && f.body.length > 0 ? decode(f.body) : undefined);
      });
      ws.send(encodeFrame(frame));
    });
  };
  await new Promise<void>((resolve, reject) => {
    ws.on('open', () => resolve());
    ws.on('error', reject);
  });
  await send('hello', { protocol: 'spv2.1', capabilities: ['msgpack'] });
  return { call: send, close: () => ws.terminate() };
}

// idemPortalMethods 只声明 deliver 幂等（progress 不声明）：与真实名片同一形状。
const idemPortalMethods = [
  { name: 'deliver', idempotent: true, idempotency_ttl_ms: 3_600_000 },
  { name: 'progress' },
];

function recordingPortal(published: string[]): Parameters<typeof createSPv2WSS>[2] {
  return {
    authorizeDeliver: async () => null,
    onDeliver: (m) => { published.push(m.text); },
    onTimers: () => true,
    onApproval: () => {},
    onProgress: () => true,
    onTerminal: () => true,
  };
}

test('deliver 在声明的保留期内经过 1024 次其他交付仍可重放', async () => {
  const published: string[] = [];
  await withPortalEndpoint(recordingPortal(published), async (url) => {
    const client = await rawPortalClient(url);
    try {
      await client.call('deliver', { text: '首条' }, 'first');
      for (let i = 0; i < 1024; i += 32) {
        await Promise.all(Array.from({ length: 32 }, (_, j) =>
          client.call('deliver', { text: String(i + j) }, String(i + j))));
      }
      assert.deepEqual(await client.call('deliver', { text: '首条' }, 'first'), { delivered: true });
      assert.equal(published.length, 1025);
      assert.equal(new Set(published).size, 1025);
    } finally {
      client.close();
    }
  }, idemPortalMethods);
});

test('deliver 同一编号按调用方隔离，原调用方复用编号改内容应报冲突', async () => {
  const published: string[] = [];
  await withPortalEndpoint(recordingPortal(published), async (url) => {
    const a = await rawPortalClient(url, 'work-a', 'agent-a');
    const b = await rawPortalClient(url, 'work-b', 'agent-b');
    try {
      await a.call('deliver', { text: '甲' }, 'same');
      await b.call('deliver', { text: '乙' }, 'same');
      assert.deepEqual(published, ['甲', '乙']);
      await assert.rejects(a.call('deliver', { text: '改写' }, 'same'), /冲突/);
      assert.deepEqual(published, ['甲', '乙']);
    } finally {
      a.close();
      b.close();
    }
  }, idemPortalMethods);
});

test('deliver 每次均核对归属，归属检查失败不消耗交付编号', async () => {
  const published: string[] = [];
  let denial: string | null = '暂不能核对';
  const handlers = recordingPortal(published);
  handlers.authorizeDeliver = async () => denial;
  await withPortalEndpoint(handlers, async (url) => {
    const client = await rawPortalClient(url);
    const send = () => client.call('deliver', { text: '答案' }, 'retry');
    try {
      await assert.rejects(send(), /暂不能核对/);
      denial = null;
      assert.deepEqual(await send(), { delivered: true });
      denial = '归属已变';
      await assert.rejects(send(), /归属已变/);
      assert.deepEqual(published, ['答案']);
    } finally {
      client.close();
    }
  }, idemPortalMethods);
});

test('deliver 满载时拒绝新交付，释放后可使用同一编号再试', async () => {
  const published: string[] = [];
  const handlers = recordingPortal(published);
  const full = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  let count = 0;
  handlers.authorizeDeliver = async () => {
    if (++count === 128) full.resolve();
    await release.promise;
    return null;
  };
  await withPortalEndpoint(handlers, async (url) => {
    const clients = await Promise.all([rawPortalClient(url), rawPortalClient(url), rawPortalClient(url)]);
    const extra = () => clients[2]!.call('deliver', { text: '恢复' }, 'extra');
    const waiting = Promise.all(Array.from({ length: 128 }, (_, i) =>
      clients[i % 2]!.call('deliver', { text: String(i) }, String(i))));
    try {
      await Promise.race([full.promise, waiting]);
      await assert.rejects(extra(), /交付并发已满/);
      assert.equal(count, 128);
      assert.equal(published.length, 0);
      release.resolve();
      await waiting;
      assert.deepEqual(await extra(), { delivered: true });
      assert.equal(new Set(published).size, 129);
      assert.equal(published.length, 129);
    } finally {
      release.resolve();
      await waiting.catch(() => undefined);
      for (const client of clients) client.close();
    }
  }, idemPortalMethods);
});

test('deliver 一项归属核对被阻塞时，其他工作先完成', async () => {
  const published: string[] = [];
  const handlers = recordingPortal(published);
  const entered = Promise.withResolvers<void>();
  const release = Promise.withResolvers<void>();
  handlers.authorizeDeliver = async (frame) => {
    if (frame.work === 'slow') {
      entered.resolve();
      await release.promise;
    }
    return null;
  };
  await withPortalEndpoint(handlers, async (url) => {
    const slow = await rawPortalClient(url, 'slow');
    const fast = await rawPortalClient(url, 'fast');
    const delayed = slow.call('deliver', { text: '慢' }, 'first');
    try {
      await Promise.race([entered.promise, delayed]);
      assert.deepEqual(await fast.call('deliver', { text: '快' }, 'second'), { delivered: true });
      assert.deepEqual(published, ['快']);
    } finally {
      release.resolve();
      await delayed;
      slow.close();
      fast.close();
    }
    assert.deepEqual(published, ['快', '慢']);
  }, idemPortalMethods);
});

test('门户名片：deliver 声明 idempotent 与保留时长（与 reasoner 重发窗口匹配）', () => {
  const deliver = portalMethods.find((m) => m.name === 'deliver');
  assert.ok(deliver);
  assert.equal(deliver.idempotent, true);
  assert.equal(deliver.idempotency_ttl_ms, 3_600_000);
});

test('createSPv2WSS deliver 幂等：同键两次只发布一次，回执相同；不同键各自生效', async () => {
  const published: string[] = [];
  await withPortalEndpoint(
    {
      authorizeDeliver: async () => null,
      onDeliver: (m) => { published.push(m.text); },
      onTimers: () => true,
      onApproval: () => {},
      onProgress: () => true,
      onTerminal: () => true,
    },
    async (url) => {
      const client = await rawPortalClient(url);
      try {
        const r1 = await client.call('deliver', { text: '最终答复' }, 'dlv-same');
        const r2 = await client.call('deliver', { text: '最终答复' }, 'dlv-same');
        assert.deepEqual(r1, { delivered: true });
        assert.deepEqual(r2, r1, '同键重放应返回原回执');
        // 给「重复执行」留可观察窗口：若处理器被再次执行，published 会多出一条。
        await new Promise((r) => setTimeout(r, 100));
        assert.deepEqual(published, ['最终答复'], '同键两次 deliver 只发布一次到界面');
        const r3 = await client.call('deliver', { text: '另一份答复' }, 'dlv-other');
        assert.deepEqual(r3, { delivered: true });
        assert.deepEqual(published, ['最终答复', '另一份答复'], '不同键各自生效');
      } finally {
        client.close();
      }
    },
    idemPortalMethods,
  );
});

test('createSPv2WSS deliver 不带幂等键：不走去重，两次都执行', async () => {
  const published: string[] = [];
  await withPortalEndpoint(
    {
      authorizeDeliver: async () => null,
      onDeliver: (m) => { published.push(m.text); },
      onTimers: () => true,
      onApproval: () => {},
      onProgress: () => true,
      onTerminal: () => true,
    },
    async (url) => {
      const client = await rawPortalClient(url);
      try {
        await client.call('deliver', { text: '第一条' });
        await client.call('deliver', { text: '第二条' });
        assert.deepEqual(published, ['第一条', '第二条']);
      } finally {
        client.close();
      }
    },
    idemPortalMethods,
  );
});

test('createSPv2WSS deliver 并发同键：在途登记生效，只发布一次', async () => {
  const published: string[] = [];
  await withPortalEndpoint(
    {
      // 归属校验故意慢一点，把「首次执行还在途」的窗口撑开。
      authorizeDeliver: async () => {
        await new Promise((r) => setTimeout(r, 80));
        return null;
      },
      onDeliver: (m) => { published.push(m.text); },
      onTimers: () => true,
      onApproval: () => {},
      onProgress: () => true,
      onTerminal: () => true,
    },
    async (url) => {
      const client = await rawPortalClient(url);
      try {
        const [r1, r2] = await Promise.all([
          client.call('deliver', { text: '并发答复' }, 'dlv-concurrent'),
          client.call('deliver', { text: '并发答复' }, 'dlv-concurrent'),
        ]);
        assert.deepEqual(r1, { delivered: true });
        assert.deepEqual(r2, r1);
        assert.deepEqual(published, ['并发答复'], '并发同键只执行一次处理器');
      } finally {
        client.close();
      }
    },
    idemPortalMethods,
  );
});

test('createSPv2WSS 未声明 idempotent 的 method 带键也不去重（progress 行为不变）', async () => {
  let progress = 0;
  await withPortalEndpoint(
    {
      onDeliver: () => {},
      onTimers: () => true,
      onApproval: () => {},
      onProgress: () => { progress += 1; return true; },
      onTerminal: () => true,
    },
    async (url) => {
      const client = await rawPortalClient(url);
      try {
        const p = { conversation_id: 'c1', seq: 1, kind: 'reasoning', content: '思考', at: '' };
        const r1 = await client.call('progress', p, 'same-key');
        const r2 = await client.call('progress', { ...p, seq: 2 }, 'same-key');
        assert.deepEqual(r1, { accepted: true });
        assert.deepEqual(r2, { accepted: true });
        assert.equal(progress, 2, 'progress 未声明幂等：同键两次都执行');
      } finally {
        client.close();
      }
    },
    idemPortalMethods,
  );
});
