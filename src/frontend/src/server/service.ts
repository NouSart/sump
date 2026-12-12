// 前端服务的 WS 端点：接受其他服务的原生 /spv2 call（deliver / 计时快照 / 待审项 / 任务实况 / 终端补报）。
//
// 门户对外只提供 deliver（智能体 → 用户）：投递交给 DeliverHub，由 SSE 推给浏览器。
// 回执只表示"已送达面板"，**不表示用户看过**——与 shell 的"受理即回执"同一取向。
// 其余方法一律回执 unknown method，保证注册进名册的地址真实可达、行为诚实。
import type { Server as HttpServer } from 'node:http';
import type { WebSocketServer } from 'ws';
import { checkRequestTrust, type TimerItem, type TrustConfig } from './portal.ts';
import type { MethodSchema, Setting } from './protocol.ts';

// portalMethods 是门户对外 method 的完整声明（真实 input/output JSON Schema）：
// 注册名片只上报它（名册里 methods[] 是唯一的能力清单）。schema 与 spv2.ts/portal.ts
// 里实际的解析字段保持一一对应（见 api.test.ts 的校验）。
export const portalMethods: MethodSchema[] = [
  {
    name: 'hello',
    shape: 'call',
    version: 1,
    description: '取服务卡（SPv2.1 握手）',
    input: {
      type: 'object',
      properties: {
        protocol: { type: 'string' },
        actor: { type: 'object' },
        capabilities: { type: 'array', items: { type: 'string' } },
      },
    },
    output: { type: 'object', properties: { card: { type: 'object' } }, required: ['card'] },
  },
  {
    name: 'deliver',
    shape: 'call',
    version: 1,
    // 幂等（M2 边界 2）：reasoner 交付帧头带 idempotency_key = deliver_id，同键重发
    // 由 spv2.ts 的按键去重重放原回执，不重复发布到界面；保留时长与 reasoner 侧
    // 交付重发窗口匹配（1 小时；TS 实现按条数保留最近 1024 条）。
    idempotent: true,
    idempotency_ttl_ms: 3_600_000,
    description: '智能体 → 用户：把一条答复推给浏览器',
    input: {
      type: 'object',
      description: '{text, conversation_id}',
      properties: {
        text: { type: 'string', description: '答复正文' },
        conversation_id: { type: 'string' },
        task_id: { type: 'string' },
      },
      required: ['text'],
    },
    output: {
      type: 'object',
      description: '回执（已送达面板）',
      properties: { delivered: { type: 'boolean' } },
      required: ['delivered'],
    },
  },
  {
    name: 'timer_state',
    shape: 'call',
    version: 1,
    description: 'timer → 门户：当前计时快照',
    input: {
      type: 'object',
      description: '{boss?, seq, timers[]}',
      properties: {
        boss: { type: 'string' },
        seq: { type: 'integer' },
        timers: {
          type: 'array',
          items: {
            type: 'object',
            properties: {
              item_id: { type: 'string' },
              caller: { type: 'string' },
              ms: { type: 'integer' },
              fire_at: { type: 'string' },
              note: { type: 'string' },
            },
          },
        },
      },
      required: ['seq', 'timers'],
    },
    output: {
      type: 'object',
      description: '回执（已登记展示；accepted 说明这条快照有没有被采纳）',
      properties: { accepted: { type: 'boolean' } },
      required: ['accepted'],
    },
  },
  {
    name: 'approval_pending',
    shape: 'call',
    version: 1,
    description: 'approval → 门户：新增 / 更新一条待审项',
    input: {
      type: 'object',
      description: '{item_id, command, work_dir, reason_code, summary, expires_ms}',
      properties: {
        item_id: { type: 'string' },
        command: { type: 'string' },
        work_dir: { type: 'string' },
        requested_by: { type: 'string' },
        reason_code: { type: 'string' },
        summary: { type: 'string' },
        unknowns: { type: 'array', items: { type: 'string' } },
        rule_ids: { type: 'array', items: { type: 'string' } },
        created_ms: { type: 'integer' },
        expires_ms: { type: 'integer' },
      },
      required: ['item_id', 'command'],
    },
    output: {
      type: 'object',
      description: '回执（已登记待审；用户裁决经 approval_decide 送回 approval）',
      properties: { accepted: { type: 'boolean' } },
      required: ['accepted'],
    },
  },
  // progress 是任务进行中的实况（思考 / 命令 / 输出）：只影响"看不看得见中间过程"，
  // 不参与任何裁决。门户声明它，reasoner 才会推；没声明的入口方（比如 QQ）不会被骚扰。
  {
    name: 'progress',
    shape: 'call',
    version: 1,
    description: 'reasoner → 门户：任务进行中的实况（思考 / 命令 / 输出）',
    input: {
      type: 'object',
      description: '{conversation_id, seq, kind, content, meta, at}',
      properties: {
        conversation_id: { type: 'string' },
        task_id: { type: 'string' },
        seq: { type: 'integer' },
        kind: { type: 'string' },
        content: { type: 'string' },
        meta: { type: 'string' },
        at: { type: 'string' },
      },
      required: ['kind', 'content'],
    },
    output: {
      type: 'object',
      description: '回执（已登记实况）',
      properties: { accepted: { type: 'boolean' } },
      required: ['accepted'],
    },
  },
  // report_result 是**异步补报**的落点：门户在终端里执行命令时，shell 的结果从这里回来。
  // 不声明它，终端就只能拿到"已受理"，永远看不到输出。
  {
    name: 'report_result',
    shape: 'call',
    version: 1,
    description: 'shell → 门户：终端里发起的命令补报',
    input: {
      type: 'object',
      description: '{item_id, phase, text, final, data}',
      properties: {
        item_id: { type: 'string' },
        phase: { type: 'string' },
        text: { type: 'string' },
        final: { type: 'boolean' },
        data: {
          type: 'object',
          properties: {
            command: { type: 'string' },
            exit_code: { type: 'integer' },
            stdout: { type: 'string' },
            stderr: { type: 'string' },
            error: { type: 'string' },
            truncated: { type: 'boolean' },
            timed_out: { type: 'boolean' },
            duration_ms: { type: 'integer' },
          },
        },
      },
      required: ['item_id', 'phase'],
    },
    output: {
      type: 'object',
      description: '回执（accepted = 是否认领）',
      properties: { accepted: { type: 'boolean' } },
      required: ['accepted'],
    },
  },
];

// portalSettings 是门户声明的设置项：**全是只读项**——门户的参数是启动参数（改它要重启），
// 进面板只为看得见。门户不消费 configure（只读项中心也不会下发），所以这里不发明一套设置机制。
export function portalSettings(cfg: { name: string; addr: string; centerURL: string; reasoner: string; webDir?: string }): Setting[] {
  return [
    { key: 'name', default: cfg.name, readonly: true, label: '服务名' },
    { key: 'addr', default: cfg.addr, readonly: true, label: '监听地址' },
    { key: 'center', default: cfg.centerURL, readonly: true, label: '设置中心' },
    { key: 'reasoner', default: cfg.reasoner, readonly: true, label: '对话服务' },
    { key: 'web', default: cfg.webDir ?? '', readonly: true, label: '前端目录' },
  ];
}

// parseTimerItems 逐条校验 timer 推来的计时项：外部输入不可信，形状不对的单条丢弃
// （丢一条不影响整批——宁可少画一个倒计时，也不画一个错的）。
export function parseTimerItems(raw: unknown, log: (m: string) => void): TimerItem[] {
  if (!Array.isArray(raw)) return [];
  const out: TimerItem[] = [];
  for (const it of raw) {
    const o = it as { item_id?: unknown; caller?: unknown; ms?: unknown; fire_at?: unknown; note?: unknown };
    if (typeof o?.item_id !== 'string' || o.item_id === '' || typeof o.fire_at !== 'string' || typeof o.ms !== 'number') {
      log('timer_state 里有形状不符的计时项（丢弃一条）');
      continue;
    }
    out.push({
      itemId: o.item_id,
      caller: typeof o.caller === 'string' ? o.caller : '',
      ms: o.ms,
      fireAt: o.fire_at,
      note: typeof o.note === 'string' ? o.note : '',
    });
  }
  return out;
}

// attachSPv2Endpoint 把原生 /spv2 的 upgrade 接到 wss 上；其余路径一律断开。
//
// 信任栅栏对 WS 同样生效：服务之间的连接不带 Origin（放行），而浏览器发起的
// 握手必然带 Origin——否则恶意页面能直连这里往门户里塞假投递。
export function attachSPv2Endpoint(
  server: HttpServer,
  path: string,
  wss: WebSocketServer,
  trust: TrustConfig,
  log: (m: string) => void,
): void {
  server.on('upgrade', (req, socket, head) => {
    const url = new URL(req.url ?? '/', 'http://127.0.0.1');
    if (url.pathname !== path) {
      socket.destroy();
      return;
    }
    const denied = checkRequestTrust(req.headers.host, req.headers.origin, trust);
    if (denied !== null) {
      log(`WS 端点拒绝连接: ${denied}`);
      socket.destroy();
      return;
    }
    wss.handleUpgrade(req, socket, head, (ws) => wss.emit('connection', ws, req));
  });
}
