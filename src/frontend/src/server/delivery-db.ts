// 只在门户的工作线程中打开本地库。一个事务只做一次登记或确认，
// 不跨网络请求或 SSE 发布持锁。只收摘要、一次登记的标识和保留时长。
import { mkdirSync } from 'node:fs';
import { dirname } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { parentPort, workerData } from 'node:worker_threads';

export interface DeliveryOp {
  id: number;
  type: 'claim' | 'finish';
  key: string;
  digest: string;
  token: string;
  ttl: number;
}

export type Outcome = 'publish' | 'delivered' | 'conflict' | 'uncertain' | 'full' | 'unavailable';

const port = parentPort!;
const { path, capacity } = workerData as { path: string; capacity: number };
if (!path) throw new Error('未指定交付记录路径');
if (path !== ':memory:') mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
const db = new DatabaseSync(path, { timeout: 200 });
db.exec(`
  PRAGMA journal_mode = WAL;
  PRAGMA synchronous = FULL;
  CREATE TABLE IF NOT EXISTS delivery (
    key TEXT PRIMARY KEY, digest TEXT NOT NULL, token TEXT NOT NULL, expires INTEGER NOT NULL
  ) STRICT;
  CREATE INDEX IF NOT EXISTS delivery_expiry ON delivery(expires);
`);

const expiry = db.prepare('DELETE FROM delivery WHERE expires <= ?');
const lookup = db.prepare('SELECT digest, token FROM delivery WHERE key = ?');
const count = db.prepare('SELECT count(*) AS n FROM delivery');
const insert = db.prepare('INSERT INTO delivery(key, digest, token, expires) VALUES (?,?,?,?)');
// 清空 token 表示已发布。旧进程的迟到确认不能覆盖过期后另一笔登记。
const finish = db.prepare("UPDATE delivery SET token = '', expires = ? WHERE key = ? AND token = ?");

function claim(op: DeliveryOp): Outcome {
  const now = Date.now();
  expiry.run(now);
  const old = lookup.get(op.key);
  if (old) {
    if (old.digest !== op.digest) return 'conflict';
    return old.token === '' ? 'delivered' : 'uncertain';
  }
  if (Number(count.get()!.n) >= capacity) return 'full';
  insert.run(op.key, op.digest, op.token, now + op.ttl);
  return 'publish';
}

port.on('message', (op: DeliveryOp | null) => {
  if (op === null) {
    db.close();
    port.close();
    return;
  }
  let result: Outcome;
  let inTransaction = false;
  try {
    if (op.type === 'finish') {
      result = finish.run(Date.now() + op.ttl, op.key, op.token).changes === 1 ? 'delivered' : 'uncertain';
    } else {
      db.exec('BEGIN IMMEDIATE');
      inTransaction = true;
      result = claim(op);
      db.exec('COMMIT');
    }
  } catch {
    if (inTransaction) db.exec('ROLLBACK');
    result = op.type === 'finish' ? 'uncertain' : 'unavailable';
  }
  port.postMessage({ id: op.id, result });
});
port.postMessage({ id: 0, result: 'ready' });
