import assert from 'node:assert/strict';
import { mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import test, { type TestContext } from 'node:test';
import { DeliveryReceipts } from '../src/server/delivery.ts';
import type { Frame } from '../src/server/spv2.ts';

async function file(t: TestContext): Promise<string> {
  const dir = await mkdtemp(join(tmpdir(), 'sump-receipts-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  return join(dir, 'delivery.db');
}

function request(key: string): Frame {
  return {
    v: 'spv2.1', type: 'call', method: 'deliver', work: 'one', id: key,
    from: { kind: 'agent', id: 'sender' }, to: { kind: 'service', id: 'portal' },
    idempotency_key: key,
  };
}

const msg = { conversationId: 'c', taskId: 't', text: '答复', at: '' };
const hour = 3_600_000;

test('交付库满时保留原回执，只回收过期项，冲突请求不能冒领成功', async (t) => {
  const path = await file(t);
  const receipts = new DeliveryReceipts(path, 1);
  let published = 0;
  const publish = () => { published++; };
  const send = (key: string) => receipts.deliver('portal', request(key), msg, hour, publish);
  try {
    await receipts.ready;
    assert.equal(await send('first'), 'delivered');
    assert.equal(await send('second'), 'full');
    assert.equal(await send('first'), 'delivered');
    assert.equal(await receipts.deliver('portal', { ...request('first'), work: 'another' }, msg, hour, publish), 'conflict');
    assert.equal(published, 1);

    const db = new DatabaseSync(path);
    try {
      const row = db.prepare('SELECT expires FROM delivery').get()!;
      assert.ok(Number(row.expires) > Date.now() + hour - 60_000);
      db.exec('UPDATE delivery SET expires = 0');
    } finally {
      db.close();
    }
    assert.equal(await send('second'), 'delivered');
    assert.equal(published, 2);
  } finally {
    await receipts.close();
  }
});

test('发布中断后重开同一库保留不确定状态，独立交付照常进行', async (t) => {
  const path = await file(t);
  let published = 0;
  for (const round of [1, 2]) {
    const receipts = new DeliveryReceipts(path);
    try {
      await receipts.ready;
      assert.equal(await receipts.deliver('portal', request('same'), msg, hour, () => {
        published++;
        throw new Error('发布时订阅者已断开');
      }), 'uncertain');
      assert.equal(published, 1);
      if (round === 2) {
        assert.equal(await receipts.deliver('portal', request('fresh'), msg, hour, () => { published++; }), 'delivered');
        assert.equal(published, 2);
      }
    } finally {
      await receipts.close();
    }
  }
});

test('写锁忙时明确失败且不发布，释放后允许原编号重试', async (t) => {
  const path = await file(t);
  const receipts = new DeliveryReceipts(path);
  await receipts.ready;
  const db = new DatabaseSync(path);
  let published = 0;
  const send = () => receipts.deliver('portal', request('key'), msg, hour, () => { published++; });
  try {
    db.exec('BEGIN IMMEDIATE');
    let ticked = false;
    const timer = setImmediate(() => { ticked = true; });
    assert.equal(await send(), 'unavailable');
    clearImmediate(timer);
    assert.ok(ticked, '等待数据库不应卡住事件循环');
    assert.equal(published, 0);
    db.exec('ROLLBACK');
    assert.equal(await send(), 'delivered');
    assert.equal(published, 1);
  } finally {
    db.close();
    await receipts.close();
  }
});

test('迟到的旧确认不覆盖相同编号的新登记', async (t) => {
  const path = await file(t);
  const receipts = new DeliveryReceipts(path);
  try {
    await receipts.ready;
    const db = new DatabaseSync(path);
    try {
      const state = await receipts.deliver('portal', request('key'), msg, hour, () => {
        db.exec("UPDATE delivery SET token = 'next'");
      });
      assert.equal(state, 'uncertain');
      assert.equal(db.prepare('SELECT token FROM delivery').get()!.token, 'next');
    } finally {
      db.close();
    }
  } finally {
    await receipts.close();
  }
});

test('两个独立门户共享同一交付库时只有一个发布者', async (t) => {
  const path = await file(t);
  const first = new DeliveryReceipts(path);
  await first.ready;
  const second = new DeliveryReceipts(path);
  let published = 0;
  const send = (receipts: DeliveryReceipts) =>
    receipts.deliver('portal', request('shared'), msg, hour, () => { published++; });
  try {
    await second.ready;
    const replies = await Promise.all([send(first), send(second)]);
    assert.ok(replies.includes('delivered'));
    assert.ok(replies.every((r) => r === 'delivered' || r === 'uncertain'));
    assert.equal(await send(first), 'delivered');
    assert.equal(await send(second), 'delivered');
    assert.equal(published, 1);
  } finally {
    await Promise.all([first.close(), second.close()]);
  }
});
