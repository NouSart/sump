import { createHash, randomUUID } from 'node:crypto';
import { Worker } from 'node:worker_threads';
import type { DeliveryOp, Outcome } from './delivery-db.ts';
import type { DeliverMessage } from './portal.ts';
import type { Frame } from './spv2.ts';

function digest(parts: string[]): string {
  return createHash('sha256').update(JSON.stringify(parts)).digest('hex');
}

// 归属校验在调用此处前完成。只合并同一交付的在途写入，其余请求不等待它的业务处理。
export class DeliveryReceipts {
  private readonly worker: Worker;
  private readonly pending = new Map<number, (result: Outcome) => void>();
  private readonly active = new Map<string, { digest: string; result: Promise<Outcome> }>();
  private next = 0;
  private stopped = false;
  private closing = false;
  readonly ready: Promise<void>;
  private readonly exited: Promise<void>;

  constructor(path: string, capacity = 16384) {
    // node --test 直接运行 .ts，正式构建由 tsc 输出 .js。
    const file = import.meta.url.endsWith('.ts') ? './delivery-db.ts' : './delivery-db.js';
    const worker = new Worker(new URL(file, import.meta.url), { workerData: { path, capacity } });
    this.worker = worker;
    this.exited = new Promise((resolve) => worker.once('exit', () => resolve()));
    this.ready = new Promise((resolve, reject) => {
      worker.on('message', ({ id, result }: { id: number; result: Outcome | 'ready' }) => {
        if (result === 'ready') {
          resolve();
          return;
        }
        this.pending.get(id)?.(result);
        this.pending.delete(id);
      });
      worker.once('error', reject);
      worker.once('exit', () => {
        this.stopped = true;
        reject(new Error('交付记录线程已退出'));
        for (const finish of this.pending.values()) finish('unavailable');
        this.pending.clear();
      });
    });
  }

  private send(op: Omit<DeliveryOp, 'id'>): Promise<Outcome> {
    if (this.stopped) return Promise.resolve('unavailable');
    const id = ++this.next;
    return new Promise((resolve) => {
      this.pending.set(id, resolve);
      this.worker.postMessage({ ...op, id });
    });
  }

  deliver(name: string, frame: Frame, msg: DeliverMessage, ttl: number, publish: () => void): Promise<Outcome> {
    if (this.closing || this.stopped) return Promise.resolve('unavailable');
    const key = digest([name, frame.from.kind, frame.from.id, 'deliver', frame.idempotency_key!]);
    const body = digest([frame.work, msg.conversationId, msg.taskId, msg.text]);
    const active = this.active.get(key);
    if (active) return active.digest === body ? active.result : Promise.resolve('conflict');
    const validUntil = Date.now() + ttl;
    const op = { key, digest: body, token: randomUUID(), ttl };
    const result = this.send({ ...op, type: 'claim' }).then(async (state): Promise<Outcome> => {
      if (state !== 'publish') return state;
      // 此后中断可能已有订阅者收到消息。保留未确认登记，重启后不冒充成功、不再次发布。
      if (this.closing || Date.now() >= validUntil) return 'uncertain';
      try {
        publish();
        const done = await this.send({ ...op, type: 'finish' });
        return done === 'delivered' ? done : 'uncertain';
      } catch {
        return 'uncertain';
      }
    }).finally(() => this.active.delete(key));
    this.active.set(key, { digest: body, result });
    return result;
  }

  async close(): Promise<void> {
    if (!this.closing) {
      this.closing = true;
      await Promise.allSettled([...this.active.values()].map((a) => a.result));
      if (!this.stopped) this.worker.postMessage(null);
    }
    await this.exited;
  }
}
