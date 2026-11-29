#!/usr/bin/env node
// Screenshot scenes for visual review against docs/reference/{orca,herdr}.
// Seeds a throwaway HOME, runs the mock (optionally with real VS Code), builds
// a populated workspace and writes <prefix>-<scene>.png.
//
//   node web/dev/shots.mjs --prefix /tmp/loom-p2-r1 [--vscode-dir <dir> | --vscode-tar <tar>] [--mac]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createProjectFixture } from './project-fixture.mjs';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const PREFIX = opt('--prefix') || '/tmp/loom-p2-shot';
const vscodeArgs = opt('--vscode-tar') ? ['--vscode-tar', opt('--vscode-tar')] : opt('--vscode-dir') ? ['--vscode-dir', opt('--vscode-dir')] : [];
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-shots-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast', ...vscodeArgs], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const post = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body) })).json();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const ev = (js) => page.evaluate(js);
async function until(js, timeout = 60000) { const t0 = Date.now(); while (Date.now() - t0 < timeout) { try { if (await ev(js)) return; } catch { /* retry */ } await sleep(150); } throw new Error('timeout: ' + js); }
async function shot(name, w = 1440, h = 900) {
  await page.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
  await sleep(500);
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${PREFIX}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log(file);
}
try {
  await page.send('Page.enable');
  await page.send('Runtime.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  if (argv.includes('--mac')) await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage() {} } } }; Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' }); }` });
  const ws = await createProjectFixture(post, '示例项目', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools]);
  const K = (p) => 'root:' + p;
  // svc-api: a shell and an agent that ends up waiting for an answer; tools: a shell; task: an agent at work
  const sh = await post('/api/terminals', { ws: ws.id, cwd: roots.api, context: K(roots.api), cols: 80, rows: 30 });
  const ag = await post('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: K(roots.api) });
  await post('/api/terminals', { ws: ws.id, cwd: roots.tools, context: K(roots.tools), cols: 80, rows: 30 });
  const cx = await post('/api/agents', { ws: ws.id, cwd: roots.webWt, profile: 'codex', context: 'task:feat-billing' });
  await post(`/api/terminals/${sh.id}/input`, { data: 'ls\r' });
  await post(`/api/terminals/${sh.id}/input`, { data: 'echo build ok: cmd/server/main.go:14\r' });
  await post(`/api/terminals/${ag.id}/input`, { data: '把账单金额统一改成分，并补测试\r' });
  await post(`/api/terminals/${cx.id}/input`, { data: '前端价格展示跟着改\r' });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`);
  await until(`document.querySelectorAll('#center .tab').length === 2`);
  // put the agent next to the shell (split), like a working layout
  await ev(`(async () => { const c = __loom.app.ui.contexts[${JSON.stringify(K(roots.api))}]; const a = c.tabs.find((t) => t.tree.id === ${JSON.stringify(ag.id)}); const s = c.tabs.find((t) => t.tree.id === ${JSON.stringify(sh.id)}); s.tree = { d: 'h', r: 0.5, a: s.tree, b: a.tree }; c.tabs = [s]; c.active = s.id; __loom.app.ui.ctx = null; __loom.switchContext(${JSON.stringify(K(roots.api))}); })()`);
  await sleep(300);
  await ev(`location.reload()`);
  await until(`document.documentElement.dataset.ready === '1'`);
  await until(`!!document.querySelector('.t-row .needs-you')`, 20000);
  if (vscodeArgs.length) await until(`(() => { const f = document.querySelector('.code-frame:not([hidden]) iframe'); return !!f?.contentDocument?.querySelector('.monaco-workbench .explorer-folders-view'); })()`, 90000);
  await sleep(vscodeArgs.length ? 4000 : 800);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(ag.id)})`);
  await sleep(300);
  await shot('main');
  await shot('main-1280', 1280, 800);
  await ev(`__loom.agents.openDrawer(__loom.app.terms.get(${JSON.stringify(ag.id)}).agent.run)`);
  await sleep(900);
  await shot('drawer');
  await ev(`__loom.agents.closeDrawer(); document.activeElement.blur(); window.loom.command('switchContext')`);
  await sleep(300);
  await page.send('Input.insertText', { text: 'feat' });
  await sleep(300);
  await shot('switcher');
  await ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await ev(`__loom.switchContext('task:feat-billing')`);
  await sleep(800);
  await ev(`document.querySelector('.tab-new').click()`);
  await sleep(400);
  await shot('task-menu');
  await ev(`document.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))`);
  await ev(`window.loom.command('newWorkspace')`);
  await sleep(400);
  await shot('new-workspace');
} catch (e) {
  console.error(e.message);
  process.exitCode = 1;
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
}
