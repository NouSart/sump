// 多会话：门户是"一个用户 + 多个会话"，会话本身住在会话服务（它的一行），门户只做翻译。
//
// 这里守的是三件事：
//   1. 列表**列所有入口的会话**（门户 / QQ 私聊 / QQ 群都是这台机器主人的对话），
//      但别的入口的会话带 `readonly`：能看，不能在门户里替它说话；
//   2. 写（发消息 / 终端 / 改名 / 归档）只接受门户自己的会话号——
//      不设限就能借门户往 qq:private:* 里塞消息；读则按 id 原样透传；
//   3. 终端命令的归属会话要记住（shell 的补报里没有会话 id）：
//      补报回到门户时既要带 conversationId 推给浏览器，也要入账到同一个会话。
import assert from 'node:assert/strict';
import { mkdtemp, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { startFrontend, type FrontendHandle } from '../src/server/app.ts';
import { DEFAULT_CONVERSATION_ID, isPortalConversationId, newPortalConversationId } from '../src/server/portal.ts';
import { dialSPv2Once } from '../src/server/spv2.ts';
import { StubNativeCenter } from './stub-native-center.ts';
import { StubNativeService, type NativeCall } from './stub-native-service.ts';
import { waitFor } from './util.ts';

const silent = (): void => {};

async function makeWebDir(): Promise<string> {
  const dir = await mkdtemp(join(tmpdir(), 'sump-web-'));
  await writeFile(join(dir, 'index.html'), '<!doctype html><title>面板</title><p>ok</p>', 'utf8');
  return dir;
}

// startStub 冒充 reasoner / session / shell（真 /spv2 端点，按 to 分辨）。
// replyFor 允许按方法给不同答复（会话列表与「跳过去」需要的形状不一样）。
async function startStub(replyFor: (method: string, input: unknown) => unknown): Promise<{
  url: string;
  calls: NativeCall[];
  stop: () => Promise<void>;
}> {
  const stub = new StubNativeService();
  stub.replyFor = (method, input) => ({ ok: true, data: replyFor(method, input) });
  const url = await stub.start();
  return { url, calls: stub.calls, stop: () => stub.stop() };
}

async function startPortal(roster: { name: string; addr: string }[]): Promise<{ handle: FrontendHandle; center: StubNativeCenter }> {
  const center = new StubNativeCenter();
  const centerURL = await center.start();
  center.roster = { services: [{ name: 'frontend', addr: 'ws://127.0.0.1:9/spv2' }, ...roster], revision: 3 };
  const handle = await startFrontend(
    {
      name: 'frontend',
      addr: '127.0.0.1:0',
      centerURL,
      webDir: await makeWebDir(),
      heartbeatMS: 50,
      reasoner: 'reasoner',
      session: 'session',
      approval: 'approval',
      localesDir: await makeWebDir(),
      lang: 'zh-CN',
      shell: 'shell',
      trustedHosts: [],
      // 本文件不测连接认证：显式 off（服务默认已是 strict）。
      authMode: 'off',
    },
    silent,
  );
  await waitFor(() => handle.link.connected, 3000, '门户接入中心');
  return { handle, center };
}

function postJSON(url: string, body: unknown): Promise<Response> {
  return fetch(url, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify(body),
  });
}

// fireReport 冒充 shell，向门户送一条原生 report_result call。
async function fireReport(portalAddr: string, input: unknown): Promise<void> {
  await dialSPv2Once(`ws://${portalAddr}/spv2`, 'shell', 'frontend', 'report_result', input, 2000);
}

test('会话 id：门户的形状（默认会话 + 带后缀的新会话），别的一律不认', () => {
  // 命名空间 = 门户注册的服务名：session 按「会话号前缀 == 调用方服务名」授权新会话，
  // 默认会话号写死成别的名字，全新安装的门户就开不了自己的默认会话。
  assert.equal(DEFAULT_CONVERSATION_ID, 'frontend:private:owner');
  assert.equal(isPortalConversationId(DEFAULT_CONVERSATION_ID), true);
  assert.equal(isPortalConversationId(newPortalConversationId()), true);
  // 边界：别的入口的会话不是门户的（这行断言就是隐私边界本身）。
  assert.equal(isPortalConversationId('qq:private:42'), false);
  assert.equal(isPortalConversationId('frontend:private:ownerX'), false);
  assert.equal(isPortalConversationId(''), false);
  // 新 id 每次都不同（同一毫秒内也不会撞）。
  const a = newPortalConversationId(1, () => 0.5);
  const b = newPortalConversationId(1, () => 0.25);
  assert.notEqual(a, b);
});

test('GET /api/conversations：列出所有入口的会话，别的入口的标成只读', async (t) => {
  const session = await startStub((method) => {
    assert.equal(method, 'conversation_list');
    return {
      conversations: [
        { id: 'frontend:private:owner-abc', title: '门户新会话', entry: 'frontend', status: 'active', updated_at: '2026-11-01T10:00:00Z' },
        { id: 'qq:private:42', title: 'QQ 私聊', entry: 'qq', status: 'active', updated_at: '2026-11-01T09:00:00Z' },
      ],
    };
  });
  t.after(session.stop);
  const { handle, center } = await startPortal([{ name: 'session', addr: session.url }]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  const res = await fetch(`http://${handle.addr}/api/conversations`);
  assert.equal(res.status, 200);
  const body = (await res.json()) as { conversations: { id: string; readonly?: boolean }[] };
  const ids = body.conversations.map((c) => c.id);
  // QQ 里的对话也在这台机器上发生：门户是主人自己开的界面，看得见才知道群里发生了什么。
  assert.deepEqual(ids, ['frontend:private:owner-abc', 'qq:private:42', DEFAULT_CONVERSATION_ID]);
  assert.equal(body.conversations.find((c) => c.id === 'qq:private:42')?.readonly, true, 'qq 的会话只能看');
  assert.equal(body.conversations.find((c) => c.id === 'frontend:private:owner-abc')?.readonly, false);
  assert.equal(body.conversations.find((c) => c.id === DEFAULT_CONVERSATION_ID)?.readonly, false);

  // 归档的会话默认不列，include_archived=1 时透传给会话服务。
  await fetch(`http://${handle.addr}/api/conversations?include_archived=1`);
  const last = session.calls.at(-1)?.input as { include_archived?: boolean };
  assert.equal(last.include_archived, true);
});

test('POST /api/conversations：新建会话用门户的 id，标题截到 60 字', async (t) => {
  const session = await startStub((method, input) => {
    assert.equal(method, 'conversation_open');
    const p = input as { id: string; title: string; entry: string };
    return { conversation: { id: p.id, title: p.title, entry: p.entry, status: 'active' } };
  });
  t.after(session.stop);
  const { handle, center } = await startPortal([{ name: 'session', addr: session.url }]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  const res = await postJSON(`http://${handle.addr}/api/conversations`, { title: '题'.repeat(80) });
  assert.equal(res.status, 200);
  const body = (await res.json()) as { conversation: { id: string; title: string; entry: string } };
  assert.equal(isPortalConversationId(body.conversation.id), true);
  // 会话的 entry 是门户注册的服务名（会话读接口按它做入口隔离），不是字体面老名字 'web'。
  assert.equal(body.conversation.entry, 'frontend');
  assert.equal([...body.conversation.title].length, 60);
});

test('POST /api/conversations/rename：改名透传；别的入口的会话一律 400 且不跳', async (t) => {
  const session = await startStub((_method, input) => {
    const p = input as { id: string; title: string };
    return { conversation: { id: p.id, title: p.title, status: 'active' } };
  });
  t.after(session.stop);
  const { handle, center } = await startPortal([{ name: 'session', addr: session.url }]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  const ok = await postJSON(`http://${handle.addr}/api/conversations/rename`, {
    conversation_id: `${DEFAULT_CONVERSATION_ID}-x1`,
    title: '  改名了  ',
  });
  assert.equal(ok.status, 200);
  assert.deepEqual(session.calls.at(-1)?.input, { id: `${DEFAULT_CONVERSATION_ID}-x1`, title: '改名了' });

  const before = session.calls.length;
  const bad = await postJSON(`http://${handle.addr}/api/conversations/rename`, {
    conversation_id: 'qq:private:42',
    title: '偷改别人的会话',
  });
  assert.equal(bad.status, 400);
  assert.match(((await bad.json()) as { error: string }).error, /不属于门户/);
  assert.equal(session.calls.length, before, '被拒的请求不该真的跳出去');
});

test('POST /api/conversations/archive：默认会话不可归档，其余透传', async (t) => {
  const session = await startStub((action, input) => {
    const p = input as { id: string; archived: boolean };
    return { conversation: { id: p.id, status: p.archived ? 'archived' : 'active' } };
  });
  t.after(session.stop);
  const { handle, center } = await startPortal([{ name: 'session', addr: session.url }]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  const bad = await postJSON(`http://${handle.addr}/api/conversations/archive`, {
    conversation_id: DEFAULT_CONVERSATION_ID,
  });
  assert.equal(bad.status, 400);
  assert.equal(session.calls.length, 0);

  const ok = await postJSON(`http://${handle.addr}/api/conversations/archive`, {
    conversation_id: `${DEFAULT_CONVERSATION_ID}-y2`,
  });
  assert.equal(ok.status, 200);
  assert.deepEqual(session.calls.at(-1)?.input, { id: `${DEFAULT_CONVERSATION_ID}-y2`, archived: true });

  // archived:false = 取消归档。
  await postJSON(`http://${handle.addr}/api/conversations/archive`, {
    conversation_id: `${DEFAULT_CONVERSATION_ID}-y2`,
    archived: false,
  });
  assert.deepEqual(session.calls.at(-1)?.input, { id: `${DEFAULT_CONVERSATION_ID}-y2`, archived: false });
});

test('消息 / 历史 / 任务都按会话走：读能看别的入口，写只在门户自己的会话', async (t) => {
  const reasoner = await startStub(() => ({ ok: true }));
  t.after(reasoner.stop);
  const session = await startStub((method) => {
    if (method === 'history') return { messages: [] };
    return { tasks: [] };
  });
  t.after(session.stop);
  const { handle, center } = await startPortal([
    { name: 'reasoner', addr: reasoner.url },
    { name: 'session', addr: session.url },
  ]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  // 缺省 = 默认会话（向后兼容：老界面不带这个字段也能用）。
  await postJSON(`http://${handle.addr}/api/message`, { text: '你好' });
  assert.equal((reasoner.calls.at(-1)?.input as { conversation: string }).conversation, DEFAULT_CONVERSATION_ID);
  await fetch(`http://${handle.addr}/api/history?limit=5`);
  assert.equal((session.calls.at(-1)?.input as { conversation_id: string }).conversation_id, DEFAULT_CONVERSATION_ID);
  await fetch(`http://${handle.addr}/api/tasks`);
  assert.equal((session.calls.at(-1)?.input as { conversation_id: string }).conversation_id, DEFAULT_CONVERSATION_ID);

  // 指定会话：原样透传。
  const custom = `${DEFAULT_CONVERSATION_ID}-z3`;
  const sent = await postJSON(`http://${handle.addr}/api/message`, { text: '你好', conversation_id: custom });
  assert.equal(sent.status, 200);
  assert.equal((reasoner.calls.at(-1)?.input as { conversation: string }).conversation, custom);
  const hist = await fetch(`http://${handle.addr}/api/history?conversation_id=${custom}`);
  assert.equal(((await hist.json()) as { conversationId: string }).conversationId, custom);
  await fetch(`http://${handle.addr}/api/tasks?conversation_id=${custom}`);
  assert.equal((session.calls.at(-1)?.input as { conversation_id: string }).conversation_id, custom);

  // 别的入口的会话：**读**可以（门户里要能看见 QQ 里发生了什么），**写**不行
  //（回复走哪扇门回哪扇门，门户不替 QQ 说话）。
  const beforeR = reasoner.calls.length;
  const write = await postJSON(`http://${handle.addr}/api/message`, { text: '你好', conversation_id: 'qq:private:42' });
  assert.equal(write.status, 400);
  assert.match(((await write.json()) as { error: string }).error, /不属于门户/);
  assert.equal(reasoner.calls.length, beforeR, '被拒的写入不该跳出去');

  const readHist = await fetch(`http://${handle.addr}/api/history?conversation_id=qq:private:42`);
  assert.equal(readHist.status, 200);
  assert.equal((session.calls.at(-1)?.input as { conversation_id: string }).conversation_id, 'qq:private:42');
  const readTasks = await fetch(`http://${handle.addr}/api/tasks?conversation_id=qq:group:67890`);
  assert.equal(readTasks.status, 200);
  assert.equal((session.calls.at(-1)?.input as { conversation_id: string }).conversation_id, 'qq:group:67890');

  // 会话号不是随便什么都行：形状不对就明确拒绝，不把奇怪的东西传下去。
  const badShape = await fetch(`http://${handle.addr}/api/history?conversation_id=${encodeURIComponent('bad id!')}`);
  assert.equal(badShape.status, 400);

  // 恢复任务是在改「那个会话的当前任务指针」——属于写，只认门户自己的会话。
  const resumeForeign = await postJSON(`http://${handle.addr}/api/tasks/resume`, {
    task_id: 'task-7',
    conversation_id: 'qq:group:67890',
  });
  assert.equal(resumeForeign.status, 400);
  assert.match(((await resumeForeign.json()) as { error: string }).error, /不属于门户/);
  assert.ok(
    session.calls.every((j) => j.method !== 'task_resume'),
    '被拒的恢复不该跳到会话服务',
  );
  const resumeOwn = await postJSON(`http://${handle.addr}/api/tasks/resume`, {
    task_id: 'task-8',
    conversation_id: custom,
  });
  assert.equal(resumeOwn.status, 200);
  assert.equal(session.calls.at(-1)?.method, 'task_resume');
  assert.equal((session.calls.at(-1)?.input as { task_id: string }).task_id, 'task-8');
});

// 重试：失败的那一轮可能发生在 QQ 会话里（入口自己才是那扇门），门户只是把请求转过去；
// 但会话号仍然要过形状校验——它会被原样放进跳转。
test('GET /api/attachment：按 id 去 images / files 取，门户只转发', async (t) => {
  const images = await startStub((method) => {
    assert.equal(method, 'fetch');
    return { id: 'img-1', mime: 'image/png', data: Buffer.from('PNGDATA').toString('base64') };
  });
  t.after(images.stop);
  const files = await startStub((method) => {
    assert.equal(method, 'read');
    return { id: 'file-1', filename: '报告.md', text: '正文', next: 0, total: 2 };
  });
  t.after(files.stop);
  const { handle, center } = await startPortal([
    { name: 'images', addr: images.url },
    { name: 'files', addr: files.url },
  ]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  // 图片：直接把字节吐回来（界面用 <img src> 内联）。
  const img = await fetch(`http://${handle.addr}/api/attachment?kind=image&id=img-1`);
  assert.equal(img.status, 200);
  assert.equal(img.headers.get('content-type'), 'image/png');
  assert.equal(Buffer.from(await img.arrayBuffer()).toString(), 'PNGDATA');
  assert.deepEqual(images.calls.at(-1)?.input, { id: 'img-1' });

  // 文件：回文本预览（二进制由 files 明确报错，门户照实转达）。
  const txt = await fetch(`http://${handle.addr}/api/attachment?kind=file&id=file-1`);
  assert.equal(txt.status, 200);
  assert.deepEqual(await txt.json(), { filename: '报告.md', text: '正文', next: 0, total: 2 });
  assert.equal((files.calls.at(-1)?.input as { id: string }).id, 'file-1');

  // 形状不对就拒，且不跳出去（id 会被拼进 URL）。
  const before = images.calls.length;
  for (const bad of ['kind=video&id=x', 'kind=image&id=../etc/passwd', 'kind=image&id=']) {
    const res = await fetch(`http://${handle.addr}/api/attachment?${bad}`);
    assert.equal(res.status, 400, bad);
  }
  assert.equal(images.calls.length, before, '被拒的附件请求不该跳出去');
});

test('POST /api/retry：转给 reasoner，会话号要合法', async (t) => {
  const reasoner = await startStub((method) => {
    assert.equal(method, 'retry');
    return { retried: true };
  });
  t.after(reasoner.stop);
  const { handle, center } = await startPortal([{ name: 'reasoner', addr: reasoner.url }]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  const ok = await postJSON(`http://${handle.addr}/api/retry`, { conversation_id: 'qq:group:67890' });
  assert.equal(ok.status, 200);
  assert.deepEqual(await ok.json(), { retried: true });
  assert.equal((reasoner.calls.at(-1)?.input as { conversation_id: string }).conversation_id, 'qq:group:67890');

  // 不带会话号 = 门户自己的默认会话（老界面）。
  await postJSON(`http://${handle.addr}/api/retry`, {});
  assert.equal((reasoner.calls.at(-1)?.input as { conversation_id: string }).conversation_id, DEFAULT_CONVERSATION_ID);

  const before = reasoner.calls.length;
  const bad = await postJSON(`http://${handle.addr}/api/retry`, { conversation_id: 'bad id!' });
  assert.equal(bad.status, 400);
  assert.equal(reasoner.calls.length, before, '形状不对的会话号不该跳出去');
});

test('终端：命令发起的会话被记住，补报按该会话推送并入账', async (t) => {
  let item = 0;
  const stub = await startStub((method) => {
    if (method === 'run') {
      item++;
      return { item_id: `sh-${String(item)}`, phase: 'queued' };
    }
    return {};
  });
  t.after(stub.stop);
  const { handle, center } = await startPortal([
    { name: 'shell', addr: stub.url },
    { name: 'session', addr: stub.url },
  ]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });

  const custom = `${DEFAULT_CONVERSATION_ID}-t9`;
  const res = await postJSON(`http://${handle.addr}/api/terminal`, { command: 'echo hi', conversation_id: custom });
  assert.equal(res.status, 200);
  const body = (await res.json()) as { itemId: string };
  assert.equal(body.itemId, 'sh-1');

  await fireReport(handle.addr, {
    item_id: 'sh-1',
    phase: 'done',
    final: true,
    data: { command: 'echo hi', exit_code: 0, stdout: 'hi\n', stderr: '', duration_ms: 3 },
  });

  await waitFor(
    () => stub.calls.some((j) => j.method === 'store'),
    3000,
    '终端结果入账',
  );
  const store = stub.calls.find((j) => j.method === 'store')?.input as { conversation_id: string };
  assert.equal(store.conversation_id, custom, '入账要落在发起这条命令的会话里');

  // 没发起过（或门户重启过）的 item_id：归到默认会话，而不是丢进某个随机会话。
  await fireReport(handle.addr, {
    item_id: 'sh-unknown',
    phase: 'done',
    final: true,
    data: { command: 'pwd', exit_code: 0, stdout: '/x\n', stderr: '', duration_ms: 1 },
  });
  await waitFor(
    () => stub.calls.filter((j) => j.method === 'store').length >= 2,
    3000,
    '未知归属的补报也要入账',
  );
  const second = stub.calls.filter((j) => j.method === 'store')[1]?.input as { conversation_id: string };
  assert.equal(second.conversation_id, DEFAULT_CONVERSATION_ID);
});

test('终端：非门户会话的命令请求 400', async (t) => {
  const stub = await startStub(() => ({ item_id: 'sh-x', phase: 'queued' }));
  t.after(stub.stop);
  const { handle, center } = await startPortal([{ name: 'shell', addr: stub.url }]);
  t.after(async () => {
    await handle.close();
    await center.stop();
  });
  const res = await postJSON(`http://${handle.addr}/api/terminal`, {
    command: 'rm -rf /',
    conversation_id: 'qq:private:42',
  });
  assert.equal(res.status, 400);
  assert.equal(stub.calls.length, 0);
});
