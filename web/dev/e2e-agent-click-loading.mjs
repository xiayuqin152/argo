#!/usr/bin/env node
// An Agent row clicked while its workspace's terminal list is still being read.
//
// Switching to a workspace reads its terminal list (`loadWorkspaceTerminals`);
// until the answer arrives no terminal pane is mounted. The sidebar row, the
// Overview card and the "new terminal" entries all do `await switchWorkspace(
// ws, ctx)` and then act on a terminal. For the workspace the user had just
// switched to, that second switch returned at once, so the click found no pane
// and the page said 「这个 Agent 的终端已经不在了」 (it was not gone, it was not
// listed yet) and focused nothing. With a remote host the read takes hundreds
// of ms; e2e-webkit's sidebar.agent.click failed on it once per ~50 loaded runs.
//
//   1. the click during the read neither toasts nor is lost: when the list
//      lands the Agent's terminal (not the workspace's default one) has focus.
//      The workspace is entered for the first time: a revisited one is drawn
//      from its live panes before the read ends (N4, e2e-switch-cached.mjs);
//   2. a switch to the workspace already being read returns when the read ends.
//
//   node web/dev/e2e-agent-click-loading.mjs [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a
// throwaway HOME and a random port. Never touches a real Loom server.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || null;
const KEEP = argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-agent-click-loading-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });


// Holds every GET /api/terminals?ws=<gateWs> until __release(): the slow list
// read of a remote host, made deterministic.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__held = []; window.__gateWs = null;
  const f = window.fetch;
  window.fetch = (input, init) => {
    const url = String(input);
    if (window.__gateWs && url.includes('/api/terminals?ws=' + window.__gateWs) && (init?.method || 'GET') === 'GET') {
      return new Promise((res, rej) => window.__held.push(() => f(input, init).then(res, rej)));
    }
    return f(input, init);
  };
  window.__release = () => { for (const go of window.__held.splice(0)) go(); };
})()` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}
const settingsOpen = `!!document.querySelector('#settings:not([hidden]) .settings-tab') && document.getElementById('main').classList.contains('settings-active')`;
const focusInSettings = `!!document.activeElement?.closest('#settings')`;
const closeSettings = async () => { await ev(`document.querySelector('.settings-back')?.click()`); await until(`document.getElementById('settings').hidden`, '设置关闭'); };

let failed = null;
try {
  const a = await createProjectFixture(apiPost, 'alpha', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const b = await createProjectFixture(apiPost, 'beta', [roots.tools], { focus: [roots.tools] });
  const g = await createProjectFixture(apiPost, 'gamma', [roots.web], { focus: [roots.web] });
  const CTX = 'root:' + roots.web;
  const shell = ['/bin/bash', '--norc', '--noprofile'];
  await apiPost('/api/terminals', { ws: a.id, cwd: roots.api, command: shell, cols: 100, rows: 30, title: 'api', context: 'root:' + roots.api });
  const core = await apiPost('/api/terminals', { ws: g.id, cwd: roots.web, command: shell, cols: 100, rows: 30, title: 'core', context: CTX });
  const agent = await apiPost('/api/agents', { ws: g.id, cwd: roots.web, profile: 'claude', context: CTX });
  await apiPost('/api/terminals', { ws: b.id, cwd: roots.tools, command: shell, cols: 100, rows: 30, title: 'tools', context: 'root:' + roots.tools });
  const row = `.agent-row[data-ws="${g.id}"]`;
  const focusedTerm = `document.querySelector('.pane.focused')?.dataset.term`;
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(a.id)}`, '进入 alpha');
  await until(`__loom.term.workspaceStatus() === 'ready'`, 'alpha 的终端列表已读完');
  await until(`!!document.querySelector('${row}')`, '侧栏 Agent 行');

  console.log('1. 第一次进入的工作区，终端列表还在读时点 Agent 行');
  await ev(`window.__gateWs = ${JSON.stringify(g.id)}`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(b.id)}, null, { focus: true }); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(b.id)} && __loom.term.workspaceStatus() === 'ready'`, '切到 beta 并读完');
  await ev(`window.__nav = __loom.switchWorkspace(${JSON.stringify(g.id)}, null, { focus: true }); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(g.id)} && window.__held.length === 1`, '第一次进入 gamma，终端列表请求被扣住');
  ok(await ev(`__loom.term.workspaceStatus() === 'loading'`), '读取期间状态是 loading');
  ok(await ev(`!__loom.term.paneOf(${JSON.stringify(agent.id)})`), '读取期间 Agent 的终端面板还没有挂载');
  await until(`!!document.querySelector('${row}')`, '侧栏 Agent 行（读取中）');
  await ev(`document.querySelector('${row}').click(); 0`);
  await sleep(400);
  ok(await ev(`![...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已经不在了'))`), '点击没有弹出「终端已经不在了」');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await ev(`window.__nav`);
  await until(`__loom.term.workspaceStatus() === 'ready'`, 'gamma 的终端列表读完');
  await until(`${focusedTerm} === ${JSON.stringify(agent.id)}`, '列表到达后聚焦的是 Agent 的终端');
  ok(await ev(`document.querySelector('.pane.focused')?.contains(document.activeElement)`), '键盘焦点在这个终端面板里');
  ok(await ev(`${focusedTerm} !== ${JSON.stringify(core.id)}`), '没有落在工作区的默认终端上');
  ok(await ev(`![...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已经不在了'))`), '读完之后也没有「终端已经不在了」');

  console.log('2. 对正在读取的工作区再切一次：读完才返回（beta 已访问过：先出画，读完才返回）');
  await ev(`window.__gateWs = ${JSON.stringify(b.id)}`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(b.id)}, null, { focus: true }); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(b.id)} && window.__held.length === 1`, '切到 beta，终端列表请求被扣住');
  await ev(`window.__again = false; __loom.switchWorkspace(${JSON.stringify(b.id)}).then(() => { window.__again = true; }); 0`);
  await sleep(300);
  ok(await ev(`window.__again === false`), '列表读完之前，对同一工作区的再次切换没有返回');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await until(`window.__again === true`, '列表读完之后再次切换返回');
  ok(await ev(`__loom.term.workspaceStatus() === 'ready'`), '返回时终端列表已读完');

  console.log('3. 没有子 Agent 的普通 Agent：会话信息里直接列出改动与提交（FT84-01 / FT87-01）');
  const run = agent.agent.run, team = `.agent-session-pane[data-run="${run}"][data-view="team"]`;
  await apiPost(`/__mock/agents/${run}/files`, { changes: [{ path: roots.web + '/src/app.js' }, { path: path.join(home, 'workspaces', 'demo', 'memory', 'r-report.md'), kind: 'add' }],
    commits: [{ sha: 'c'.repeat(40), subject: '修复：普通 Agent 的提交', at: new Date().toISOString(), action: 'commit' }], earlier: true });
  // The Agent lives in gamma (scenario 1 needs a first visit there).
  await ev(`__loom.switchWorkspace(${JSON.stringify(g.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(g.id)} && __loom.term.workspaceStatus() === 'ready'`, '回到 gamma');
  await ev(`__loom.agents.openAgentSession(${JSON.stringify(run)}, 'team')`);
  await until(`!!document.querySelector('${team} .cm-row') && !!document.querySelector('${team} .ch-group')`, '会话信息出现「改动」（含检出外）和「提交」');
  ok(await ev(`(() => { const t = document.querySelector('${team}'); const secs = [...t.querySelectorAll('.sec')].map((e) => e.firstChild.textContent);
    return secs.indexOf('改动') >= 0 && secs.indexOf('改动') < secs.indexOf('提交') && t.querySelector('.cm-row').textContent.includes('修复：普通 Agent 的提交'); })()`), '「提交」在「改动」下面');
  ok(await ev(`(() => { const n = document.querySelector('${team} .cm-earlier'); const rows = document.querySelectorAll('${team} .cm-row');
    return !!n && n.textContent.includes('更早的提交未计入') && !!(rows[rows.length - 1].compareDocumentPosition(n) & Node.DOCUMENT_POSITION_FOLLOWING); })()`), 'reflog 没读完时，提交列表末尾提示「更早的提交未计入」（BG135-02）');
  await shot('final');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors;
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（agent-click-loading）失败' : `E2E（agent-click-loading）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
