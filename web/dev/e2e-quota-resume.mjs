#!/usr/bin/env node
// cli_gaps 缺口 4 against dev/mock.mjs in headless Chromium: an Agent whose
// quota is exhausted shows 「额度用尽 · HH:MM 重置」. Automatic 「续跑」 is
// loomd's own since FT154-01 (it waits for the reset itself:
// TestLoomdResumesAnUpstreamErrorWithNoPageOpen), so the page sends no
// automatic claim at all, before the reset, after it, or without one.
//
//   node web/dev/e2e-quota-resume.mjs [--shots /tmp/loom-quota] [--keep]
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
const SHOTS = opt('--shots') || '/tmp/loom-quota';
const KEEP = argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-quota-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 860, deviceScaleFactor: 1, mobile: false });
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.settings', JSON.stringify({ autoResume: true }))` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 10000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function shot(name) {
  fs.mkdirSync(path.dirname(SHOTS + '-x'), { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
const claims = async (run) => (await apiGet('/__mock/resume-claims')).filter((c) => c.run === run && c.auto);

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'demo', [roots.api], { focus: [roots.api] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  const term = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
  const run = term.agent?.run;
  ok(!!run, 'mock Agent 已启动 ' + (run || JSON.stringify(term).slice(0, 300)));
  await until(`!!__loom.app.agents.get(${JSON.stringify(run)})`, '页面看到这个 Agent');

  console.log('1. 额度用尽且重置时间已知：侧栏写明重置时间，页面不自己认领续跑');
  const resetMs = Date.now() + 4000;
  await apiPost(`/__mock/agents/${run}/state`, { state: 'error', upstream: true, quota: true, quotaResetsAt: new Date(resetMs).toISOString() });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.quota === true`, '卡片收到额度用尽');
  const label = await until(`[...document.querySelectorAll('.t-row.agent-row')].map((e) => e.getAttribute('aria-label') || '').find((l) => l.includes('额度用尽'))`, '侧栏 Agent 行显示额度用尽');
  ok(/额度用尽 · \d{2}:\d{2} 重置/.test(label), '侧栏写明额度用尽与重置时间：' + label);
  await shot('quota-before-reset');
  await sleep(Math.max(0, resetMs - Date.now()) + 2500);
  ok((await claims(run)).length === 0, '重置前后页面都没有发自动续跑请求（Argo 自己续跑，FT154-01）');

  console.log('2. 额度用尽但重置时间未知：不自动续跑');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'working' });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'working'`, 'working');
  await apiPost(`/__mock/agents/${run}/state`, { state: 'error', upstream: true, quota: true });
  await until(`__loom.app.agents.get(${JSON.stringify(run)})?.quota === true && !__loom.app.agents.get(${JSON.stringify(run)})?.quotaResetsAt`, '无重置时间的额度用尽');
  await sleep(3000);
  ok((await claims(run)).length === 0, '没有重置时间时也不发自动续跑请求');
  ok(errors.length === 0, '没有页面异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  console.log('quota resume e2e passed');
} catch (e) {
  failed = e;
  console.error('FAIL', e.message);
} finally {
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  mock.kill();
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
}
process.exit(failed ? 1 : 0);
