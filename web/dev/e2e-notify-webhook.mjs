#!/usr/bin/env node
// Off-machine notifications end-to-end: real private loomd + ptyd + Chromium,
// plus a local fake webhook (never a real Feishu/Lark endpoint).
//   - configure a target in 设置 → 通知 →「通知外发」 and send a test message
//   - a fake Claude agent enters 等你回答 while the page is foreground: no push
//   - 「我先走了」 (FT23-01) from the page, no test hook: loomd is away at once
//     although the page was just used; a second fake agent: one
//     agent.question push; a key afterwards is presence again
//   - EX1-09: a new target leaves agent.done off; chosen, a turn that ends
//     while away is one agent.done
//   - FT16-01: the target fails three times in a row → status bar ⚠ 1 (no
//     toast, also after a reload); 「去设置」 opens 通知, 「重试」 clears it
//   - FT14-01: the editor previews the payload; without 附带摘要 the title
//     carries no workspace or Agent name
//   - FT18-01: the sidebar Agent row, the workspace menu, the pane menu and
//     ⌘K set the notification level that loomd hands to every channel
//   - 设置 → 数据与隐私 (FT14-02): the real /api/storage rows, the target shown
//     by host only, 「清理过期」 removes only the expired upload in place;
//     a failed digest settings read is listed as 每日回顾 · 未能读取 (BG260-01)
//   - feat/notify-outbox: a failed event stays in the persisted history; the
//     settings 「投递记录」 list retries it after the webhook recovers and the
//     retried payload carries the same eventID.
// Screenshots at 1280 and 900 px.
//
//   LOOM_CHROME=/path/to/chrome-headless-shell \
//     node web/dev/e2e-notify-webhook.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import crypto from 'node:crypto';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { fakeCLI, loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-notify-webhook');
const KEEP = argv.includes('--keep');
const CHROME = process.env.LOOM_CHROME;
if (!CHROME) {
  console.error('需要 LOOM_CHROME=<chrome-headless-shell>');
  process.exit(2);
}
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-notify-webhook-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, ...['state', 'config/loom', 'cache', 'data', 'run'].map((x) => path.join(base, x))]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
  LOOM_NOTIFY_TEST_HOOK: '1', SHELL: '/bin/false',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// A Claude stand-in that reports a permission question ~1 s after its first
// input and then stays in 等你回答. No model or network is involved.
fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"
read l
hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"please continue\\"}"
echo "FAKE-WORKING"
sleep 1
hook "{\\"hook_event_name\\":\\"PermissionRequest\\",\\"session_id\\":\\"$sid\\",\\"tool_name\\":\\"Bash\\",\\"tool_input\\":{\\"command\\":\\"make test\\"}}"
echo "FAKE-ASKING"
while :; do sleep 1; done
`), { mode: 0o755 });
// EX1-09: one that finishes its turn (Stop) ~3 s after its first input. The
// Agent poll may or may not see it working in between; either way the turn
// end is one agent.done. (A turn under the 1.5 s working debounce never
// leaves done in the state model, so it has no turn end to report.)
fs.writeFileSync(path.join(BIN, 'fakeclaudedone'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
read l
hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"please finish\\"}"
sleep 3
hook "{\\"hook_event_name\\":\\"Stop\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-DONE"
while :; do sleep 1; done
`), { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'NotifyFake', engine: 'claude', command: 'fakeclaude' }, { name: 'NotifyDone', engine: 'claude', command: 'fakeclaudedone' }],
}), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

// Local fake webhook. Only 127.0.0.1; never an external service.
const received = [];
let failing = false; // FT16-01: answer 500 while set
const webhook = http.createServer((req, res) => {
  let body = '';
  req.setEncoding('utf8');
  req.on('data', (c) => { body += c; });
  req.on('end', () => {
    let json = null;
    try { json = JSON.parse(body); } catch { /* keep raw */ }
    received.push({ method: req.method, body, json });
    res.writeHead(failing ? 500 : 200, { 'Content-Type': 'application/json' });
    res.end('{"ok":true}');
  });
});
await new Promise((resolve) => webhook.listen(0, '127.0.0.1', resolve));
const webhookURL = `http://127.0.0.1:${webhook.address().port}/argo-notify`;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const checks = [];
const ok = (cond, msg) => {
  if (!cond) throw new Error('断言失败：' + msg);
  checks.push(msg);
  console.log('  ✓', msg);
};

let chrome = null;
let serve = null;
let failed = null;
let sealed = null; // a directory the test made read-only; reopened before cleanup
try {
  const port = await freePort();
  serve = spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  serve.stdout.on('data', () => {});
  serve.stderr.on('data', () => {});
  for (let i = 0; i < 200 && !fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')); i++) await sleep(50);
  const token = run('token').stdout.trim();
  const BASE = `http://127.0.0.1:${port}`;
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: HTTP ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  for (let i = 0; i < 200; i++) {
    try { if ((await fetch(BASE + '/api/health', { headers: AUTH })).ok) break; } catch { /* starting */ }
    await sleep(50);
  }
  const health = await api('GET', '/api/health');

  const ws = await createProjectFixture((p, b, m) => api(m, p, b), '通知外发演示', [proj]);
  await api('PUT', `/api/workspaces/${ws.id}`, { name: '演示工作区' });
  const CTX = 'root:' + proj;

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  const viewport = (width, height = 900) => page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
  let step = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  };
  async function until(fn, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const clickAt = async (sel, text) => {
    const r = await ev(`(() => {
      const root = typeof ${JSON.stringify(sel)} === 'string' ? document.querySelector(${JSON.stringify(sel)}) : null;
      const list = root ? [...root.querySelectorAll('button')] : [...document.querySelectorAll('button')];
      const el = list.find((b) => b.textContent.trim().includes(${JSON.stringify(text)}));
      if (!el) return null;
      el.scrollIntoView({ block: 'center' });
      const b = el.getBoundingClientRect();
      return { x: b.left + b.width / 2, y: b.top + b.height / 2 };
    })()`);
    if (!r) throw new Error(`找不到按钮：${text}`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await sleep(250);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), '页面就绪', 30000);
  await page.send('Page.bringToFront');
  await viewport(1280, 900);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws.id)}`), '切到演示工作区');
  // A real click is the presence signal; then the server must see us present.
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: 640, y: 500, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: 640, y: 500, button: 'left', clickCount: 1 });
  let status = null;
  try {
    status = await until(async () => {
      const st = await api('GET', '/api/notify/status');
      return st.present ? st : null;
    }, '页面通过窗口事件连接的 ui 订阅上报 present', 15000);
  } catch (e) {
    throw new Error(e.message + '（页面焦点=' + await ev('document.hasFocus()') + '，可见=' + await ev('document.visibilityState') + '）');
  }
  ok(status.present && !status.away, '前台页面已上报 present');

  // 设置 → 通知 → 通知外发：新建目标并通过页面发测试消息。
  await ev(`window.loom.command('settingsPanel')`);
  await until(() => ev(`!!document.querySelector('.settings-tab[data-cat="notify"]')`), '设置页出现');
  await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
  await until(() => ev(`!!document.querySelector('.nw-group')`), '「通知外发」分组出现');
  await clickAt('.nw-group', '新建通知目标');
  await until(() => ev(`!!document.querySelector('.nw-dialog')`), '新建目标对话框');
  ok(await ev(`document.querySelector('.nw-dialog input[aria-label="名称"]') !== null`), '对话框有名称输入');
  await ev(`(() => {
    const q = (s) => document.querySelector(s);
    q('.nw-dialog input[aria-label="名称"]').value = '研发群机器人';
    q('.nw-dialog input[aria-label="Webhook 地址"]').value = ${JSON.stringify(webhookURL)};
  })()`);
  ok(await ev(`[...document.querySelectorAll('.nw-dialog .nw-check')].filter((l) => l.textContent.includes('附带摘要')).every((l) => !l.querySelector('input').checked)`), 'includeBody 默认关闭');
  ok(await ev(`(() => { const labels = [...document.querySelectorAll('.nw-dialog .nw-checks label')].map((l) => l.textContent); return labels.length === 12 && labels.some((s) => s.includes('Agent 超出预算')) && labels.some((s) => s.includes('后台任务提问或受阻')) && labels.some((s) => s.includes('SCM 编译失败或超时')) && labels.some((s) => s.includes('SCM 编译通过')); })()`), '十二个事件可多选（含预算、后台任务提问及两类 SCM 结果）');
  ok(await ev(`(() => { const c = [...document.querySelectorAll('.nw-dialog .nw-checks label')].find((l) => l.textContent.includes('做完一轮')); return !!c && !c.querySelector('input').checked; })()`), '「Agent 做完一轮」默认不勾');
  // FT14-01: the preview is loomd's rendering of the unsaved choices; a
  // toggle replaces the text without an empty or loading frame.
  const preview = () => ev(`document.querySelector('.nw-preview')?.textContent || ''`);
  await until(async () => (await preview()).includes('"title": "Argo · Agent 等你回答"'), '预览显示不带名字的标题');
  ok(!(await preview()).includes('示例工作区'), `不附带摘要时预览不含工作区和 Agent 名：${await preview()}`);
  await ev(`(() => {
    const pre = document.querySelector('.nw-preview');
    window.__emptyPreview = 0;
    new MutationObserver(() => { if (!pre.textContent) window.__emptyPreview++; }).observe(pre, { childList: true, characterData: true, subtree: true });
  })()`);
  const toggleBody = () => ev(`(() => { const cb = [...document.querySelectorAll('.nw-dialog .nw-check')].find((l) => l.textContent.includes('附带摘要')).querySelector('input'); cb.click(); })()`);
  await toggleBody();
  await until(async () => (await preview()).includes('Argo · 示例工作区 · 修复登录页报错 等你回答'), '勾选附带摘要后预览带名字');
  ok((await preview()).includes('token=***') && !(await preview()).includes('abc123'), `预览里的摘要已脱敏：${await preview()}`);
  await toggleBody();
  await until(async () => (await preview()).includes('"title": "Argo · Agent 等你回答"'), '取消附带摘要后预览恢复');
  ok(await ev(`window.__emptyPreview === 0`), '切换时预览没有空白帧');
  await shot('preview-1280');
  // A host-setting synchronization must preserve the feature group and
  // its in-flight editor/save closure. The notification page itself is
  // stateful, just like the other registered settings sections.
  await ev(`window.__notifyGroup = document.querySelector('.nw-group'); window.dispatchEvent(new CustomEvent('loom:native', {detail:{type:'notifyAuth',state:'granted'}}))`);
  await until(() => ev(`document.querySelector('.nw-group') === window.__notifyGroup`), '同步设置保留通知目标分组');
  await clickAt('.dialog footer', '保存');
  await until(() => ev(`!document.querySelector('.nw-dialog') && document.querySelectorAll('.nw-row').length === 1`), '单次保存完成并更新可见通知目标列表');
  await until(() => ev(`document.querySelectorAll('.nw-row').length === 1`), '目标出现在列表');
  ok(await ev(`document.querySelector('.nw-row').textContent.includes('通用 Webhook')`), '列表显示目标类型');
  ok(await ev(`document.querySelector('.nw-row').textContent.includes('仅离开时')`), '默认仅离开时发送');

  await clickAt('.nw-row', '发送测试消息');
  await until(() => ev(`document.querySelector('.nw-row .nw-last')?.textContent.includes('成功')`), '测试消息同步成功');
  ok(true, '测试消息按钮返回成功并显示「最近一次」');
  ok(received.some((r) => r.json?.event === 'notify.test'), `本地 Webhook 收到测试消息：${JSON.stringify(received.map((r) => r.json?.event))}`);
  await shot('settings-1280');

  // 第一个 fake Agent：页面在前台，等待状态不应外发。
  const agent1 = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'NotifyFake', context: CTX, cols: 120, rows: 30 });
  const run1 = agent1.agent.run;
  await api('POST', `/api/terminals/${agent1.id}/input`, { data: 'go\n' });
  await until(async () => {
    const list = await api('GET', `/api/agents?ws=${ws.id}`);
    return list.some((a) => a.run === run1 && a.state === 'waiting');
  }, '第一个 Agent 进入等你回答', 20000);
  await sleep(2500);
  ok(!received.some((r) => r.json?.event === 'agent.question'), '前台时「等你回答」不外发');

  // 「我先走了」：页面在窗口事件连接的 ui 订阅上说 leave，loomd 立即按离开处理
  // （刚点过页面，presence 还新鲜），再让第二个 fake Agent 进入等待。
  await ev(`window.loom.command('leaveNow')`);
  await until(() => ev(`!!document.querySelector('.dialog .leave-form')`), '「我先走了」确认框');
  await clickAt('.dialog footer', '我先走了');
  await until(async () => (await api('GET', '/api/notify/status')).away === true, '确认后 Argo 立即视为离开', 5000);
  ok(await ev(`!!document.querySelector('#statusbar .sb-item.leave')`), '状态栏显示「离开中 · 回来」');
  const agent2 = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'NotifyFake', context: CTX, cols: 120, rows: 30 });
  const run2 = agent2.agent.run;
  await api('POST', `/api/terminals/${agent2.id}/input`, { data: 'go\n' });
  const push = await until(() => received.find((r) => r.json?.event === 'agent.question'), '离开后收到 agent.question', 25000);
  ok(push.json.ws === ws.id && push.json.run === run2, `通知带工作区与 run：${push.json.ws}/${push.json.run}`);
  ok(push.json.title === 'Argo · Agent 等你回答', `不附带摘要时标题不含工作区和 Agent 名：${push.json.title}`);
  ok(push.json.body === '', 'includeBody 关闭时正文为空');
  ok(!String(push.json.url || '').includes('publicUrl'), '未配置外部地址时不带链接');
  // EX1-09: the editor's default leaves agent.done off; once chosen, a turn
  // that ends while away is exactly one agent.done.
  const saved = (await api('GET', '/api/notify/targets')).targets[0];
  ok(!saved.events.includes('agent.done') && saved.events.includes('agent.stuck'), `新建目标默认不勾「做完一轮」，勾了「疑似卡住」：${saved.events}`);
  await api('PUT', '/api/notify/targets', { targets: [{ id: saved.id, name: saved.name, kind: saved.kind, url: saved.url, events: [...saved.events, 'agent.done'], includeBody: saved.includeBody, onlyWhenAway: saved.onlyWhenAway, enabled: true }] });
  const agent3 = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'NotifyDone', context: CTX, cols: 120, rows: 30 });
  await api('POST', `/api/terminals/${agent3.id}/input`, { data: 'go\n' });
  const done = await until(() => received.find((r) => r.json?.event === 'agent.done'), '离开后收到 agent.done', 25000);
  ok(done.json.run === agent3.agent.run && done.json.title === 'Argo · Agent 做完了', `真实 Argo 的做完一轮：${done.json.run} ${done.json.title}`);
  await sleep(1500);
  ok(received.filter((r) => r.json?.event === 'agent.done').length === 1, '同一轮只发一次 agent.done');
  await sleep(1600); // past the confirm's grace
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Shift', code: 'ShiftLeft', windowsVirtualKeyCode: 16 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Shift', code: 'ShiftLeft', windowsVirtualKeyCode: 16 });
  await until(async () => (await api('GET', '/api/notify/status')).present === true, '回来后 Argo 又收到 present', 15000);
  await until(() => ev(`!document.querySelector('#statusbar .sb-item.leave')`), '按键回来，「离开中」消失');
  ok(true, '按键回来：Argo 又收到 present，「离开中」消失');
  await shot('list-1280');

  // FT16-01：目标连续失败进状态栏 ⚠，不弹 toast（刷新后也不弹）；
  // 「去设置」打开通知设置，「重试」发测试消息，恢复后 ⚠ 消失。
  const targetId = (await api('GET', '/api/notify/targets')).targets[0].id;
  const warnSel = `document.querySelector('#statusbar [data-key="health-warnings"]')`;
  const noWarnToast = () => ev(`![...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('连续'))`);
  failing = true;
  for (let i = 0; i < 3; i++) await fetch(`${BASE}/api/notify/targets/${targetId}/test`, { method: 'POST', headers: AUTH });
  await until(() => ev(`${warnSel}?.textContent === '⚠ 1'`), '连续 3 次失败后状态栏推送出 ⚠ 1');
  ok(await noWarnToast(), '运行中警告不弹 toast');
  await page.send('Page.reload');
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), '刷新后页面就绪', 30000);
  await until(() => ev(`${warnSel}?.textContent === '⚠ 1'`), '刷新后 ⚠ 1 仍在');
  await sleep(500);
  ok(await noWarnToast(), '刷新后也不弹 toast');
  await clickAt('#statusbar', '⚠ 1');
  await until(() => ev(`document.querySelector('.menu')?.textContent.includes('「研发群机器人」连续 3 次发送失败')`), '⚠ 菜单显示警告原文');
  ok(await ev(`[...document.querySelectorAll('.menu button')].map((b) => b.textContent).join('|') === '重试（发一条测试消息）|去设置 → 通知'`), '菜单给出「重试」与「去设置」');
  await shot('health-menu');
  await clickAt('.menu', '去设置');
  await until(() => ev(`document.querySelector('.settings-tab[data-cat="notify"]')?.getAttribute('aria-selected') === 'true'`), '「去设置」打开设置 › 通知');
  failing = false;
  const tests = received.filter((r) => r.json?.event === 'notify.test').length;
  await clickAt('#statusbar', '⚠ 1');
  await until(() => ev(`!!document.querySelector('.menu')`), '再次打开 ⚠ 菜单');
  await clickAt('.menu', '重试');
  await until(() => ev(`!${warnSel}`), '重试成功后 ⚠ 消失');
  ok(received.filter((r) => r.json?.event === 'notify.test').length === tests + 1, '重试只发了一条测试消息');
  ok(await ev(`!document.querySelector('.toast.err')`), '重试成功不报错');

  // feat/notify-outbox：真实事件的失败记录留在持久 outbox 里；webhook 恢复后
  // 从设置页的「投递记录」手动重试，记录变已送达且 eventID 不变。
  failing = true;
  await api('POST', '/api/notify/_test/away');
  const agent4 = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'NotifyFake', context: CTX, cols: 120, rows: 30 });
  await api('POST', `/api/terminals/${agent4.id}/input`, { data: 'go\n' });
  const failedRec = await until(async () => {
    const h = await api('GET', `/api/notify/history?target=${targetId}&status=pending`);
    return h.records.find((r) => r.payload.run === agent4.agent.run && r.error && r.attempts >= 1);
  }, '失败的外发记录进入持久历史', 20000);
  ok(failedRec.eventID && failedRec.payload.title.includes('等你回答'), `历史记录带 eventID 与标题：${failedRec.eventID}`);
  await until(async () => {
    const h = await api('GET', `/api/notify/history?target=${targetId}`);
    const r = h.records.find((x) => x.id === failedRec.id);
    return r && Date.parse(r.nextAttempt || 0) - Date.now() > 1500;
  }, '下一次自动重试还在未来，手动重试不会被自动重试抢先', 20000);
  // The health flow may have closed the settings panel; open it explicitly.
  await ev(`document.querySelector('.settings-back')?.click()`);
  await ev(`window.loom.command('settingsPanel')`);
  await until(() => ev(`!!document.querySelector('.settings-tab[data-cat="notify"]')`), '设置页重新打开');
  await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
  await until(() => ev(`document.querySelectorAll('.nw-row').length === 1`), '通知列表已显示');
  await clickAt('.nw-row', '投递记录');
  await until(() => ev(`!!document.querySelector('.nw-history .nw-hist-row')`), '打开逐条投递记录');
  ok(await ev(`[...document.querySelectorAll('.nw-history .nw-hist-row')].some((r) => r.textContent.includes('待投递'))`), '历史显示待投递状态与原因');
  // A real filesystem failure must reach the page as an error; the failed
  // manual retry must neither send nor alter the prior pending decision.
  const outboxPath = path.join(base, 'state', 'loom', 'notify-outbox.json');
  const outboxSaved = outboxPath + '.e2e-saved';
  const beforeWriteFailure = (await api('GET', `/api/notify/history?target=${targetId}`)).records.find((r) => r.id === failedRec.id);
  const sendsBeforeWriteFailure = received.length;
  fs.renameSync(outboxPath, outboxSaved);
  fs.mkdirSync(outboxPath, { mode: 0o700 });
  try {
    await clickAt('.nw-history .nw-hist-row', '立即重试');
    await until(() => ev(`document.querySelector('.nw-dialog .error-text')?.textContent.includes('重试失败')`), '写盘失败显示重试失败');
    await until(() => ev(`[...document.querySelectorAll('.nw-history button')].some((b) => b.textContent === '立即重试' && !b.disabled)`), '失败后重试按钮可再次点击');
    const afterWriteFailure = (await api('GET', `/api/notify/history?target=${targetId}`)).records.find((r) => r.id === failedRec.id);
    ok(JSON.stringify(afterWriteFailure) === JSON.stringify(beforeWriteFailure), '写盘失败保留原投递记录，不返回重新排队的假成功');
    ok(received.length === sendsBeforeWriteFailure, '写盘失败期间 webhook 零新增外发');
    await shot('outbox-retry-write-failure');
  } finally {
    fs.rmdirSync(outboxPath);
    fs.renameSync(outboxSaved, outboxPath);
  }
  // Exercise the actual appearance module while the delivery dialog is open.
  for (const mode of ['light', 'dark']) {
    await ev(`(async () => { const s = await import('/js/state.js'); s.app.settings.uiAppearance = '${mode}'; s.saveSettings(); })()`);
    await until(() => ev(`document.documentElement.dataset.theme === '${mode}'`), `投递记录切换${mode}外观`);
    await shot(`outbox-history-${mode}`);
  }
  failing = false;
  const histBefore = received.length;
  await clickAt('.nw-history .nw-hist-row', '立即重试');
  await until(async () => {
    const h = await api('GET', `/api/notify/history?target=${targetId}`);
    return h.records.find((r) => r.id === failedRec.id && r.status === 'sent');
  }, '手动重试后记录变成已送达', 20000);
  await until(() => received.slice(histBefore).some((r) => r.json?.eventID === failedRec.eventID), 'webhook 收到重试消息并带同一 eventID');
  ok(true, '手动重试复用同一条 outbox 记录与 eventID');
  await clickAt('.dialog footer', '刷新');
  await until(() => ev(`[...document.querySelectorAll('.nw-history .nw-hist-row')].some((r) => r.textContent.includes('已送达'))`), '刷新后显示已送达');
  ok(await ev(`document.querySelector('.nw-dialog .error-text')?.textContent === ''`), '重试成功后清掉上次的失败提示');
  await shot('outbox-retry-sent');
  await clickAt('.dialog footer', '关闭');
  await until(() => ev(`!document.querySelector('.nw-history')`), '关闭投递记录');
  await api('POST', '/api/notify/_test/present');

  // FT141-01: deleting a signed target is immediate; 撤销 brings it back in
  // place with the secret the page never had.
  const first = (await api('GET', '/api/notify/targets')).targets[0];
  await api('PUT', '/api/notify/targets', { targets: [{ id: first.id, name: first.name, kind: first.kind, url: first.url, events: first.events },
    { name: '签名机器人', kind: 'lark', url: webhookURL + '/lark', events: ['agent.question'], secret: 'e2e-s3cr3t', onlyWhenAway: false }] });
  const listedIds = (await api('GET', '/api/notify/targets')).targets.map((t) => t.id);
  await ev(`document.querySelector('.settings-back').click()`);
  await ev(`window.loom.command('settingsPanel')`);
  await until(() => ev(`!!document.querySelector('.settings-tab[data-cat="notify"]')`), '设置页重新打开');
  await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
  await until(() => ev(`document.querySelectorAll('.nw-row').length === 2`), '列表里有两个目标');
  const signedRow = `[...document.querySelectorAll('.nw-row')].find((r) => r.textContent.includes('签名机器人'))`;
  const del = await ev(`(() => { const b = ${signedRow}.querySelector('button[aria-label^="删除 "]'); b.scrollIntoView({ block: 'center' }); const r = b.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: del.x, y: del.y, button: 'left', clickCount: 1 });
  await until(async () => (await api('GET', '/api/notify/targets')).targets.length === 1, '服务端已删除');
  await until(() => ev(`!${signedRow}`), '列表里那一行消失');
  ok(!(await ev(`!!document.querySelector('.dialog')`)), '删除通知目标立即生效，不弹确认框');
  await clickAt(`.toast.has-action`, '撤销');
  await until(async () => (await api('GET', '/api/notify/targets')).targets.map((t) => t.id).join() === listedIds.join(), '撤销后同一 id 回到原位置');
  const restored = (await api('GET', '/api/notify/targets')).targets[1];
  ok(restored.name === '签名机器人' && restored.hasSecret && restored.kind === 'lark', '撤销恢复同一 id、原位置，密钥仍在（hasSecret）');
  await until(() => ev(`!!${signedRow}`), '列表显示恢复的目标');
  const before = received.length;
  await api('POST', `/api/notify/targets/${restored.id}/test`);
  const signed = received.slice(before).find((r) => r.json?.sign);
  ok(signed && signed.json.sign === crypto.createHmac('sha256', `${signed.json.timestamp}\n` + 'e2e-s3cr3t').update('').digest('base64'), '恢复后的飞书目标仍按原密钥签名');
  await api('PUT', '/api/notify/targets', { targets: [{ id: first.id, name: first.name, kind: first.kind, url: first.url, events: first.events }] });

  await viewport(900, 900);
  await sleep(400);
  await shot('list-900');
  ok(await ev(`!!document.querySelector('.nw-row')`), '窄宽度下通知目标仍可见');

  // 设置 → 数据与隐私：真实 loomd 的存储清单与外发清单。
  await viewport(1280, 900);
  const form = new FormData();
  form.append('file', new Blob(['fresh-upload']), 'fresh.txt');
  const up = await fetch(BASE + '/api/upload', { method: 'POST', headers: { Authorization: 'Bearer ' + token }, body: form });
  ok(up.ok, `真实上传一个文件：HTTP ${up.status}`);
  // An expired upload in the pre-BG7-01 location ($XDG_RUNTIME_DIR): counted
  // in the same row and expired by 「清理过期」 (BG67-03).
  const expired = path.join(env.XDG_RUNTIME_DIR, 'loom', 'uploads', '2026-01-01', 'aaaaaaaaaaaaaaaa');
  fs.mkdirSync(expired, { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(expired, 'old.png'), 'x'.repeat(5000));
  const longAgo = new Date(Date.now() - 9 * 86400e3);
  fs.utimesSync(expired, longAgo, longAgo);
  const storage = await api('GET', '/api/storage');
  ok(storage.items.find((i) => i.id === 'uploads')?.files === 2 && storage.items.some((i) => i.id === 'sessions' && i.files > 0), '真实 /api/storage：上传 2 个文件，Agent 运行记录非空');
  await ev(`document.querySelector('.settings-tab[data-cat="privacy"]').click()`);
  await until(() => ev(`!!document.querySelector('[data-item="uploads"] .dp-size')`), '数据与隐私列表出现');
  const rowText = (sel) => ev(`document.querySelector(${JSON.stringify(sel)})?.textContent || ''`);
  const upSize = await rowText('[data-item="uploads"] .dp-size');
  ok(upSize === '4.9 KB', `上传大小与接口一致：${upSize}`);
  ok((await rowText('[data-item="uploads"]')).includes('7 天后自动删除'), '上传写明保留规则');
  ok((await rowText('[data-item="uploads"]')).includes(path.join(env.XDG_RUNTIME_DIR, 'loom', 'uploads') + '（旧版本的位置）'), '旧位置的上传列在同一行');
  ok(!(await ev(`!!document.querySelector('[data-item="legacyBrowser"]')`)), '没有旧版浏览器数据时不显示该项');
  const target = await rowText('[data-out^="target:"]');
  ok(target.includes('127.0.0.1:') && !target.includes('/argo-notify'), `通知目标只显示主机：${target}`);
  ok((await rowText('[data-out="preview"]')).includes('未启用') && (await rowText('[data-out="chatBot"]')).includes('未启用'), '预览与飞书私聊机器人显示「未启用」');
  ok(await ev(`document.querySelector('#settings-panel-privacy p.hint[role=status]').hidden`), '读完后不再显示「正在统计…」');
  await ev(`document.querySelector('[data-item="uploads"]')._e2e = 1`);
  await ev(`document.querySelector('.settings-tab[data-cat="notify"]').click()`);
  await ev(`document.querySelector('.settings-tab[data-cat="privacy"]').click()`);
  ok(await ev(`document.querySelector('[data-item="uploads"]')._e2e === 1`), '切换类别回来不重读、不重建');
  await shot('privacy-1280');
  // BG260-01: a failed digest settings read is listed with its reason, not dropped.
  // The fake fails only the exact request the page makes and records it.
  ok((await rowText('[data-out="digest"]')).includes('未开启'), '每日回顾列在外发清单里');
  await ev(`(() => { window.__dpCalls = []; window.__dpFetch = window.fetch; window.fetch = (u, o) => {
    if (String(u) !== '/api/digest/settings') return window.__dpFetch(u, o);
    window.__dpCalls.push([o?.method, String(u)]);
    return Promise.resolve(new Response(JSON.stringify({ error: '回顾设置文件损坏' }), { status: 500, headers: { 'Content-Type': 'application/json' } }));
  }; })()`);
  await ev(`document.querySelector('[data-key="dp-refresh"]').click()`);
  await until(() => ev(`(document.querySelector('[data-out="digest"]')?.textContent || '').includes('未能读取')`), '读取失败时每日回顾显示「未能读取」');
  ok((await rowText('[data-out="digest"]')).includes('读取每日回顾设置失败：回顾设置文件损坏'), '写明失败原因');
  ok((await ev(`JSON.stringify(window.__dpCalls)`)) === '[["GET","/api/digest/settings"]]', '页面只发了一次 GET /api/digest/settings');
  await ev(`window.fetch = window.__dpFetch`);
  await ev(`document.querySelector('[data-key="dp-refresh"]').click()`);
  await until(() => ev(`(document.querySelector('[data-out="digest"]')?.textContent || '').includes('未开启')`), '恢复后重新统计显示真实设置');
  // A removal that fails is reported (BG67-04) and the row shows what is left.
  fs.chmodSync(sealed = expired, 0o500); // its file cannot be removed
  await clickAt('[data-item="uploads"]', '清理过期');
  await until(() => ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('清理失败：部分过期上传没有删掉'))`), '删除失败时提示失败');
  await until(() => ev(`!document.querySelector('[data-item="uploads"] button')?.hasAttribute('aria-busy')`), '失败后重读结束');
  ok((await rowText('[data-item="uploads"] .dp-size')) === '4.9 KB', '失败后行内仍是实际大小');
  ok(fs.existsSync(expired), '删不掉的目录仍在，没有显示「已清理」');
  fs.chmodSync(expired, 0o700);
  await clickAt('[data-item="uploads"]', '清理过期');
  await until(() => ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已清理 1 个文件'))`), '清理过期的提示');
  ok(!fs.existsSync(expired), '过期上传已删除');
  ok((await rowText('[data-item="uploads"] .dp-size')) === '12 B', '未过期的上传保留，行内数字更新');
  ok(await ev(`document.querySelector('[data-item="uploads"]')._e2e === 1 && document.activeElement?.textContent === '清理过期'`), '清理后原行原位更新，焦点仍在按钮上');
  await clickAt('[data-item="checkpoints"]', '检查点…');
  await until(() => ev(`!!document.querySelector('.ck-dialog')`), '检查点按钮打开已有的检查点列表');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(() => ev(`!document.querySelector('.ck-dialog')`), '关闭检查点列表');
  await viewport(900, 900);
  await sleep(300);
  await shot('privacy-900');
  ok(await ev(`(() => { const r = document.querySelector('[data-item="uploads"] .dp-size').getBoundingClientRect(); return r.right <= innerWidth && r.width > 0; })()`), '窄宽度下大小列可见');

  // FT18-01: every entry point stores the level loomd resolves for the shell
  // snapshot (/api/attention), run first, then workspace.
  const level = async (run) => (await api('GET', '/api/attention')).agents.find((a) => a.run === run)?.notify || '';
  const pickMenu = async (label) => {
    await until(() => ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].some((b) => b.dataset.itemLabel === ${JSON.stringify(label)})`), `菜单里有「${label}」`);
    await ev(`[...document.querySelectorAll('.menu [role=menuitemradio]')].find((b) => b.dataset.itemLabel === ${JSON.stringify(label)}).click()`);
  };
  // The page lists a context's terminals when it loads; these two Agents
  // were started over the API, so load it again to get their panes.
  await viewport(1280, 900);
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), '页面重新就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  if (await ev('__loom.app.ui.ctx') !== CTX) await ev(`__loom.switchContext(${JSON.stringify(CTX)})`);
  await until(() => ev(`!!document.querySelector('.t-row.agent-row[data-id="agent:${agent2.id}"]')`), '侧栏出现第二个 Agent');
  await ev(`(() => { const r = document.querySelector('.t-row.agent-row[data-id="agent:${agent2.id}"]').getBoundingClientRect();
    document.querySelector('.t-row.agent-row[data-id="agent:${agent2.id}"]').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: r.left + 20, clientY: r.top + 5 })); })()`);
  ok(await until(() => ev(`document.querySelector('.menu [role=menuitemradio][aria-checked=true]')?.dataset.itemLabel`), '侧栏菜单有通知档位') === '跟随全局', '侧栏菜单默认「跟随全局」');
  await pickMenu('只在需要我时通知');
  await until(async () => (await level(run2)) === 'needs', '侧栏菜单把第二个 Agent 设为只在需要我时');
  ok(true, '侧栏 Agent 行右键设置了 Agent 级别');

  await ev(`document.querySelector('.row-more[aria-label="演示工作区：工作区操作"]').click()`);
  await pickMenu('做完也通知我');
  await until(async () => (await level(run1)) === 'all', '工作区菜单让第一个 Agent 跟随工作区「做完也通知我」');
  // The backend can answer attention before the save response reaches the
  // page. Pane menus snapshot the page's current workspace setting at open.
  await until(() => ev(`__loom.app.workspaces.find((w) => w.id === ${JSON.stringify(ws.id)})?.notify === 'all'`), '页面收到工作区通知设置的保存结果');
  ok((await level(run2)) === 'needs', 'Agent 自己的级别优先于工作区');

  await ev(`document.querySelector('.t-row.agent-row[data-id="agent:${agent1.id}"]').click()`);
  const paneMore = `.pane-term[data-term="${agent1.id}"] .pane-more`;
  await until(() => ev(`(() => { const b = document.querySelector(${JSON.stringify(paneMore)}); return !!b && !b.hidden && b.getClientRects().length > 0; })()`), '第一个 Agent 的窗格头菜单按钮可见');
  await ev(`document.querySelector(${JSON.stringify(paneMore)}).click()`);
  await until(() => ev(`document.querySelector('.menu [role=menuitemradio][aria-checked=true]')?.dataset.itemLabel === '跟随工作区（做完也通知我）'`), '窗格头菜单显示已保存的工作区通知档位');
  ok(true, '窗格头菜单写明跟随的是工作区');
  await shot('pane-menu-1280');
  await pickMenu('只在需要我时通知');
  await until(async () => (await level(run1)) === 'needs', '窗格头菜单把第一个 Agent 设为只在需要我时');

  await ev(`document.querySelector('.pane-term[data-term="${agent1.id}"] .xterm-helper-textarea')?.focus()`);
  ok(await ev(`window.loom.command('agentNotifyFollow')`), '⌘K「当前 Agent 通知：跟随全局」可用');
  await until(async () => (await level(run1)) === 'all', '⌘K 清掉 Agent 级别后回到工作区级别');

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  try { run('stop'); } catch { /* already gone */ }
  await new Promise((resolve) => webhook.close(resolve));
  await stopOwned(owned, env);
  if (sealed && fs.existsSync(sealed)) fs.chmodSync(sealed, 0o700);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log(`E2E（真实 Argo）通过，${checks.length} 项断言`);
