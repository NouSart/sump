// startFrontend 装配整个服务：HTTP 服务端（API + 静态面板）+ 原生 /spv2 端点 + 中心连接（注册 / 心跳 / 名册）。
import { createServer } from 'node:http';
import type { AddressInfo } from 'node:net';
import { createRequestHandler } from './api.ts';
import {
  DefaultAuthMode,
  HelloAuthenticator,
  decodeBase64URL,
  loadPortalIdentity,
  verifyHello,
  type AuthMode,
  type HelloContext,
  type HelloVerifyResult,
} from './auth.ts';
import { CenterLink } from './center.ts';
import { DeliveryReceipts } from './delivery.ts';
import { currentOutboundCap } from './caps.ts';
import { PortalSessions } from './sessions.ts';
import {
  DEFAULT_CONVERSATION_ID,
  createApprovalStore,
  createDeliverHub,
  createProgressHub,
  createTerminalHub,
  createTimerStore,
  parsePendingApproval,
  type ProgressUpdate,
  type TerminalUpdate,
  type TrustConfig,
} from './portal.ts';
import { attachSPv2Endpoint, parseTimerItems, portalMethods, portalSettings } from './service.ts';
import { checkDeliverAuthority, createSPv2WSS, dialSPv2Once, spv2Addr, type Frame } from './spv2.ts';

export const frontendDescription =
  '用户交互门户（与 qq 同类）：对外提供 deliver（智能体 → 用户，推给浏览器），自己跳 message 给 reasoner（用户 → 智能体）；另附设置中心可视化面板';

export interface FrontendConfig {
  name: string;
  addr: string; // host:port（host 省略时按 127.0.0.1）
  centerURL: string;
  webDir: string;
  heartbeatMS: number;
  reasoner: string;
  /** 会话服务名：门户向它要该会话的历史、任务、对话记录（真相在服务，门户不自己存）。 */
  session: string;
  /** 语言包目录（<locale>.json 的存放处）。 */
  localesDir: string;
  /** 启动语言（默认 zh-CN）。 */
  lang: string;
  /** 审批服务名（第二层裁决由门户送回它）。 */
  approval: string;
  /** 文件服务名：上传的文档转交给它（缺省 files）。 */
  files?: string;
  /** 图片服务名：上传的图片转交给它（缺省 images）。 */
  images?: string;
  /** 门户自己的上传上限（字节；缺省 20 MiB）。 */
  uploadMaxBytes?: number;
  /** shell 服务名：终端命令经它执行（缺省 shell）。 */
  shell?: string;
  trustedHosts: string[];
  /**
   * 本服务签名密钥文件；缺省 data/keys/<服务名>.key，'-' 表示只放内存（重启换身份）。
   * 出站连接用它签 hello.auth，注册载荷上报对应公钥。
   */
  keyFile?: string;
  /** 交付回执库。正式入口提供文件路径，嵌入测试可不传（内存模式）。 */
  deliveryDB?: string;
  /** 注册令牌文件（data/bootstrap/<服务名>.token）；配了却读不到 → 启动失败。 */
  enrollFile?: string;
  /**
   * 主人令牌文件（data/bootstrap/owner.token，设置中心引导时生成）：门户的登录门禁读它。
   * 缺省（undefined）= 不启用登录门禁，仅供本地调试 / 单测；正式入口 index.ts 总会给出默认路径。
   */
  ownerTokenFile?: string;
  /** 入站连接认证模式（缺省 strict；off 仅供本地调试，启动日志会打警告）。 */
  authMode?: AuthMode;
}

export interface FrontendHandle {
  link: CenterLink;
  addr: string;
  close: () => Promise<void>;
}

// splitAddr 解析 host:port，支持 [::1]:9501 这类 IPv6 字面量。
// 不接受通配地址：注册进名册的 selfURL 必须是别的服务真能回连的地址，
// 而 0.0.0.0 / :: 不是一个可回连的目标。局域网请绑定具体地址。
function splitAddr(addr: string): { host: string; port: number } {
  let host: string;
  let portText: string;
  if (addr.startsWith('[')) {
    const end = addr.indexOf(']');
    if (end < 0 || !addr.slice(end + 1).startsWith(':')) {
      throw new Error(`非法监听地址: ${addr}（IPv6 应写成 [::1]:9501）`);
    }
    host = addr.slice(1, end);
    portText = addr.slice(end + 2);
  } else {
    const idx = addr.lastIndexOf(':');
    host = (idx >= 0 ? addr.slice(0, idx) : addr) || '127.0.0.1';
    portText = idx >= 0 ? addr.slice(idx + 1) : '';
  }
  const port = Number(portText);
  if (!Number.isInteger(port) || port < 0 || port > 65535 || portText === '') {
    throw new Error(`非法监听地址: ${addr}（应为 host:port）`);
  }
  if (host === '0.0.0.0' || host === '::') {
    throw new Error(`不支持通配监听地址: ${addr}（注册的 ws 地址必须可回连，请绑定具体地址）`);
  }
  return { host, port };
}

// urlHost 给 IPv6 字面量补方括号，http:// 与 ws:// 的 authority 都需要它。
function urlHost(host: string): string {
  return host.includes(':') && !host.startsWith('[') ? `[${host}]` : host;
}

// recordTerminal 把终端里跑过的命令写进会话记录。
//
// 终端与 agent 共享同一个工作现场：用户自己跑过什么，模型下一轮必须看得见，
// 否则"共享终端"就只是个并排的窗口。写进记忆用 kind=tool_result——会话服务对空 kind
// 或 "user" 会 EnsureTask（凭空造一个任务），tool_result 只挂到最近那个任务上。
//
// 能力令牌（第四步 D）：这条调用由 shell 的补报帧触发，**没有请求上下文**，因此帧头不带 cap
// （后台任务不得伪造令牌）。它能做的只有「往门户自己的会话里记一条 tool_result」——
// 会话服务按「自己的入口会话」放行；它不能读 / 写别人的会话，也不能替主人裁决或改设置。
function recordTerminal(
  link: CenterLink,
  sessionName: string,
  u: TerminalUpdate,
  conversationId: string,
  log: (m: string) => void,
): void {
  const clip = (s: string, max = 4096): string => (s.length > max ? `${s.slice(0, max)}…（截断）` : s);
  const out = [clip(u.stdout.trim()), clip(u.stderr.trim()), clip(u.error.trim())].filter((s) => s !== '').join('\n');
  const head = `$ ${u.command}`;
  const content =
    out === '' ? `${head}\n（无输出，exit ${String(u.exitCode)}）` : `${head}\n${out}${u.truncated ? '\n（输出已截断）' : ''}`;
  void link
    .callService(
      sessionName,
      'store',
      { conversation_id: conversationId, role: 'tool', kind: 'tool_result', content },
      5000,
    )
    .catch((err: unknown) => {
      log(`终端结果入账失败（不影响终端显示）: ${String(err)}`);
    });
}

// verifyRosterHello 是 strict 模式的入站验签：用名册里 auth.name 的公钥验 hello 签名。
//
// 与 Go 骨架的 verifyHelloAuth 同一口径：
//   1. auth.name 必须等于这条连接声明的 actor 名（hello 的 from.id）；
//   2. 名册里必须有这个名字且登记了公钥——名册还没包含它时拒绝（fail closed：没有公钥就没有身份，不猜）；
//   3. 验签通过才返回连接身份 = auth.name。
// 名册由设置中心推送（roster 事件），门户不自己维护第二份身份来源。
function verifyRosterHello(link: CenterLink, ctx: HelloContext): HelloVerifyResult {
  const auth = ctx.auth;
  if (auth === undefined) return { denied: 'hello.auth 缺失' };
  if (auth.name !== ctx.actor) {
    return { denied: `auth.name=${auth.name} 与声明的 actor=${ctx.actor} 不符` };
  }
  const card = (link.roster?.services ?? []).find((svc) => svc.name === auth.name);
  const pub = card?.pubkey === undefined || card.pubkey === '' ? null : decodeBase64URL(card.pubkey);
  if (pub === null) return { denied: `名册里没有 ${auth.name} 的公钥，无法验签` };
  if (!verifyHello(pub, auth.name, auth.nonce, auth.ts, auth.sig)) {
    return { denied: `${auth.name} 的 hello 签名验不过` };
  }
  return { peer: auth.name };
}

export async function startFrontend(cfg: FrontendConfig, log: (m: string) => void): Promise<FrontendHandle> {
  const { host, port } = splitAddr(cfg.addr);
  // 身份先装配：密钥坏了 / 令牌文件读不到就让启动失败，不带着半套身份跑起来。
  const identity = loadPortalIdentity({
    name: cfg.name,
    keyFile: cfg.keyFile,
    enrollFile: cfg.enrollFile,
    log,
  });
  const authMode: AuthMode = cfg.authMode ?? DefaultAuthMode;
  const server = createServer();
  const receipts = new DeliveryReceipts(cfg.deliveryDB ?? ':memory:');
  try {
    await receipts.ready;
    await new Promise<void>((resolveListen, rejectListen) => {
      server.once('error', rejectListen);
      server.listen(port, host, () => resolveListen());
    });
  } catch (err) {
    await receipts.close();
    throw err;
  }
  const actual = server.address() as AddressInfo;
  const addr = `${urlHost(actual.address)}:${actual.port}`;
  const selfURL = `ws://${addr}/spv2`;

  const hub = createDeliverHub();
  const progress = createProgressHub();
  const terminal = createTerminalHub();
  const timers = createTimerStore();
  const approvals = createApprovalStore();
  const trust: TrustConfig = { boundAddr: addr, trustedHosts: cfg.trustedHosts };

  // shell 的补报只带 item_id，不带会话：发起命令时记下归属，回来时才知道该推给谁、入账到哪。
  // 只留最近 200 条（终端是"刚跑完的几条"的视图，不是地址簿）。
  const terminalOwners = new Map<string, string>();
  const rememberTerminalOwner = (itemId: string, conversationId: string): void => {
    terminalOwners.set(itemId, conversationId);
    while (terminalOwners.size > 200) {
      const oldest = terminalOwners.keys().next().value as string | undefined;
      if (oldest === undefined) break;
      terminalOwners.delete(oldest);
    }
  };
  const link = new CenterLink({
    name: cfg.name,
    title: '门户',
    centerURL: cfg.centerURL,
    selfURL,
    description: frontendDescription,
    methods: portalMethods,
    settings: portalSettings(cfg),
    heartbeatMS: cfg.heartbeatMS,
    log,
    enrollToken: identity.enrollToken,
    pubkey: identity.key.publicKey,
    helloAuth: identity.signHelloAuth,
    // 能力标签（第四步 D）：门户是入口，替已登录的主人签发能力令牌，
    // 名片因此声明 portal——不带 work 的直调只认这种服务自签的令牌。
    capabilities: ['portal'],
    // 出站帧的 cap：当前请求所属会话的能力令牌；后台调用没有上下文，取到 undefined。
    cap: currentOutboundCap,
  });
  // 启动日志说清本次的入站验签口径：strict 是默认与部署形态，off 仅供本地调试（打警告）。
  if (authMode === 'strict') {
    log('连接认证: strict（入站 hello 验签；帧的 from.id 必须等于连接身份）');
  } else {
    log('警告: 连接认证 off（仅供本地调试）——入站不验签，from 是发送方自称，不可对外暴露');
  }

  // 登录门禁（第四步 D）：配了主人令牌文件才启用；正式入口 index.ts 总会给出默认路径。
  // 主人令牌文件**不在启动时读取**：登录时每次都重读（轮换令牌不必重启），读不到由登录接口
  // 如实回 503 并指向文件——门禁本身始终要求登录，绝不因为文件缺失而放行。
  const ownerTokenFile = cfg.ownerTokenFile ?? '';
  const sessions =
    ownerTokenFile === ''
      ? undefined
      : new PortalSessions({ issuer: cfg.name, seed: identity.key.seed, ownerTokenFile, log });
  if (sessions === undefined) {
    log('警告: 登录门禁关闭（未配置主人令牌文件）——未登录也能用门户，仅供本地调试，不可对外暴露');
  } else {
    log(`登录门禁: 开启（主人令牌文件 ${sessions.ownerTokenPath}；会话与能力令牌 12 小时）`);
  }
  server.on(
    'request',
    createRequestHandler(
      link,
      {
        name: cfg.name,
        httpAddr: addr,
        selfURL,
        centerURL: cfg.centerURL,
        webDir: cfg.webDir,
        reasoner: cfg.reasoner,
        session: cfg.session,
        localesDir: cfg.localesDir,
        lang: cfg.lang,
        portal: { on: hub.on },
        progress: { on: progress.on },
        timers: { current: timers.current, on: timers.on },
        approvals: { current: approvals.list, on: approvals.on, remove: approvals.remove },
        approval: cfg.approval,
        files: cfg.files ?? 'files',
        images: cfg.images ?? 'images',
        uploadMaxBytes: cfg.uploadMaxBytes ?? 20 << 20,
        shell: cfg.shell ?? 'shell',
        terminal: { recent: terminal.recent, on: terminal.on, rememberOwner: rememberTerminalOwner },
        trust,
        ...(sessions === undefined ? {} : { login: { sessions, ownerTokenFile: sessions.ownerTokenPath } }),
      },
      log,
    ),
  );
  const onDeliver = hub.publish;
  const onTimers = timers.apply;
  const onApproval = approvals.apply;
  const onProgress = (p: ProgressUpdate): boolean => {
    progress.publish(p);
    return true;
  };
  const onTerminal = (u: TerminalUpdate): boolean => {
    const conversationId = terminalOwners.get(u.itemId) ?? DEFAULT_CONVERSATION_ID;
    terminal.publish({ ...u, conversationId });
    if (u.final) recordTerminal(link, cfg.session, u, conversationId, log);
    return true;
  };
  // spec §6.5：deliver 归属校验——问 session 要 work 行，只放行 work.agent+runtime 或 work.owner+owner。
  // 校验失败一律拒绝（fail-closed）；门户是 entry，允许读自己那条 work。
  //
  // 能力令牌：这条 work_get 由入站 deliver 帧触发（不在 HTTP 请求上下文里），所以不带 cap。
  // 它只能读一条 work 行做归属判定，不能借此读写别人的会话——会话服务按「自己的入口服务」放行。
  const authorizeDeliver = async (frame: Frame): Promise<string | null> => {
    if (!frame.work) return 'deliver 必须带 work（无法定位归属）';
    if (!link.connected) return '设置中心未连接，无法校验 deliver 归属';
    const card = (link.roster?.services ?? []).find((svc) => svc.name === cfg.session);
    if (card?.addr === undefined || card.addr === '') return 'session 不在名册，无法校验 deliver 归属';
    let res: unknown;
    try {
      res = await dialSPv2Once(
        spv2Addr(card.addr),
        cfg.name,
        card.name,
        'work_get',
        { work: frame.work },
        5000,
        identity.signHelloAuth,
      );
    } catch (err) {
      return '校验 deliver 归属失败（fail-closed）: ' + String(err);
    }
    const work = (res as { work?: { agent?: { kind?: string; id?: string }; owner?: { kind?: string; id?: string } } })?.work;
    return checkDeliverAuthority(work, frame.from);
  };
  // strict 才装配入站验签器：off 时不传，行为与接入连接认证之前完全一致。
  const helloAuth =
    authMode === 'strict' ? new HelloAuthenticator({ verifier: (ctx) => verifyRosterHello(link, ctx) }) : undefined;
  const spv2Wss = createSPv2WSS(
    cfg.name,
    log,
    { onDeliver, onTimers, onApproval, onProgress, onTerminal, authorizeDeliver },
    portalMethods,
    helloAuth,
    receipts,
  );
  attachSPv2Endpoint(server, '/spv2', spv2Wss, trust, log);
  link.start();

  // 冷启动兜一次：门户重启后 timer 不会主动重推在计时器，这里拉一次 list 补上。
  // 失败不影响任何功能（下一次变动 timer 会推快照过来），所以只记日志、不重试。
  //
  // 能力令牌：启动兜底不是请求触发的（没有会话上下文），帧头不带 cap；timer 的 list 不要求能力。
  let seeded = false;
  const seedTimers = (): void => {
    if (seeded || !(link.roster?.services ?? []).some((s) => s.name === 'timer')) return;
    seeded = true;
    void link
      .callService('timer', 'list', {}, 5000)
      .then((data) => {
        const r = data as { seq?: unknown; timers?: unknown };
        const accepted = timers.apply({
          boss: '',
          seq: typeof r.seq === 'number' ? r.seq : 0,
          items: parseTimerItems(r.timers, log),
        });
        log(`启动兜底：拉到在计时器（采纳=${String(accepted)}）`);
      })
      .catch((err: unknown) => {
        log(`启动兜底拉取在计时器失败（不影响使用）: ${String(err)}`);
      });
  };

  // 待审命令同理：门户重启会丢掉内存里的待审列表，而 approval 那边还在挂起——
  // 不拉回来，用户就永远看不到这条审批（直到 TTL 到期按未通过处理）。
  // 能力令牌：同样是启动兜底（无请求上下文），不带 cap；approval 只有**裁决**要求 approve，
  // 列待审项不要求能力。
  let approvalSeeded = false;
  const seedApprovals = (): void => {
    if (approvalSeeded || !(link.roster?.services ?? []).some((s) => s.name === cfg.approval)) return;
    approvalSeeded = true;
    void link
      .callService(cfg.approval, 'approval_list', {}, 5000)
      .then((data) => {
        const r = data as { items?: unknown };
        const items = (Array.isArray(r.items) ? r.items : [])
          .map((x) => parsePendingApproval(x, log))
          .filter((x): x is NonNullable<typeof x> => x !== null);
        approvals.replaceAll(items);
        log(`启动兜底：拉到待审项 ${String(items.length)} 条`);
      })
      .catch((err: unknown) => {
        log(`启动兜底拉取待审项失败（不影响使用）: ${String(err)}`);
      });
  };
  link.on((e) => {
    if (e.kind === 'roster') {
      seedTimers();
      seedApprovals();
    }
  });
  seedTimers();
  seedApprovals();

  return {
    link,
    addr,
    close: async () => {
      link.stop();
      for (const ws of spv2Wss.clients) ws.terminate();
      await new Promise<void>((resolveClose) => spv2Wss.close(() => resolveClose()));
      await receipts.close();
      await new Promise<void>((resolveClose) => {
        server.close(() => resolveClose());
        server.closeAllConnections();
      });
    },
  };
}
