// 主人登录页（第四步 D）：服务端渲染的极简页面 + 一小段同源脚本。
//
// 为什么不用 React 页面：登录发生在「还没有会话语义」的时候，让门户的前端产物参与进来
// 意味着未构建的 dist/web 连登录都做不了；而入口一旦被挡住，用户就没有任何补救手段。
// 这里只有一段 HTML 和一个外置脚本，鉴权行为与其它页面共用同一套 CSP（script-src 'self'，
// 因此脚本走 /login.js，不写内联 <script>；style-src 'self'，所以页面不带样式）。

/** 登录页脚本的路径（与 api.ts 的路由、CSP 的 'self' 一致）。 */
export const loginScriptPath = '/login.js';

/** escapeHTML 把要嵌进 HTML 的文本转义：配置里的路径不该有能力改页面结构。 */
function escapeHTML(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}

/** loginPageHTML 生成登录页：一个输入框（粘贴主人令牌）、一个提交按钮、文件位置提示。 */
export function loginPageHTML(tokenFile: string): string {
  const hint = escapeHTML(tokenFile);
  return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>SUMP 门户登录</title>
<meta name="referrer" content="no-referrer">
</head>
<body>
<h1>SUMP 门户登录</h1>
<p>本机单主人模式：把主人令牌粘贴进来即可进入门户。</p>
<form id="login-form">
  <label for="token">主人令牌</label>
  <input id="token" name="token" type="password" autocomplete="off" spellcheck="false" size="60" autofocus>
  <button id="submit" type="submit">登录</button>
</form>
<p id="error" role="alert"></p>
<p>主人令牌文件位于 <code>${hint}</code>。</p>
<script src="${loginScriptPath}" defer></script>
</body>
</html>
`;
}

/**
 * loginDisabledPageHTML 是「门禁没开」时 /login 的说明页（未配置主人令牌文件的本地调试口径）。
 *
 * 门户不假装这是一个登录入口：没有令牌文件就没有可比较的对象，如实说明并给出首页链接。
 */
export function loginDisabledPageHTML(): string {
  return `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>SUMP 门户</title>
<meta name="referrer" content="no-referrer">
</head>
<body>
<h1>门户未启用登录门禁</h1>
<p>本实例没有配置主人令牌文件，因此不要求登录（仅供本地调试）。</p>
<p><a href="/">进入门户</a></p>
</body>
</html>
`;
}

/**
 * loginScript 是登录页的脚本：POST /api/login 成功后整页跳到门户首页。
 *
 * 令牌只在内存里过一手（表单值 → 请求体），不落 localStorage / Cookie / URL；
 * 失败时只显示服务端给的原因（服务端不会回显令牌内容）。
 */
export const loginScript = `(function () {
  var form = document.getElementById('login-form');
  var input = document.getElementById('token');
  var button = document.getElementById('submit');
  var error = document.getElementById('error');

  function fail(message) {
    error.textContent = message;
    button.disabled = false;
  }

  function submit(event) {
    if (event) event.preventDefault();
    var token = input.value.trim();
    if (token === '') {
      fail('请粘贴主人令牌');
      return;
    }
    button.disabled = true;
    error.textContent = '';
    fetch('/api/login', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ token: token }),
    })
      .then(function (res) {
        return res
          .json()
          .catch(function () {
            return {};
          })
          .then(function (body) {
            return { ok: res.ok, status: res.status, body: body };
          });
      })
      .then(function (r) {
        input.value = '';
        if (r.ok) {
          window.location.assign('/');
          return;
        }
        var reason = r.body && typeof r.body.error === 'string' ? r.body.error : '登录失败（HTTP ' + r.status + '）';
        fail(reason);
      })
      .catch(function () {
        fail('门户没有响应（网络错误）');
      });
  }

  form.addEventListener('submit', submit);
})();
`;
