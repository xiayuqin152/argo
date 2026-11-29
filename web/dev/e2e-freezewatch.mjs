#!/usr/bin/env node
// The page half of the freeze watchdog (freeze_s), asserted by what the page does:
//
//   1. window.loomPing() — what the Mac shell calls once a second — answers at once with a JSON
//      summary of the page (editor, browser panes, terminals).
//   2. loom:native {type:"hangReports"} — incidents the shell kept — become reports stored by
//      loomd (<state>/diag/perf-*.json, "kind":"page-hang") and are acknowledged to the shell.
//      A report loomd could not take for now is not acknowledged; one it refuses for what it is
//      (413) is, so it is not redelivered for ever.
//   3. A page whose main thread stays blocked stores a "page-busy" report that names the
//      counters that grew fastest; a calm page stores nothing; one report per cooldown.
//
//   node web/dev/e2e-freezewatch.mjs [--shots DIR] [--keep]
//
// web/dev/mock.mjs in headless Chromium over CDP with a throwaway HOME and a random port; the page
// believes it runs inside the Mac shell. The 30 s window and 250 ms cadence are shortened by
// freezewatch.configure(); nothing else differs from production.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-freezewatch-home-'));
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
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__posts = [];
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', connection: 'live' };
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => { window.__posts.push(m); } } } };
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
const diagDir = path.join(fs.realpathSync(home), '.local', 'state', 'loom', 'diag');
const stored = (kind) => {
  if (!fs.existsSync(diagDir)) return [];
  return fs.readdirSync(diagDir).filter((f) => f.endsWith('.json')).sort()
    .map((f) => ({ file: f, ...JSON.parse(fs.readFileSync(path.join(diagDir, f), 'utf8')) }))
    .filter((r) => r.client?.kind === kind);
};
const acks = () => ev(`window.__posts.filter((m) => m.type === 'hangReportsAck').flatMap((m) => m.ids)`);

const incident = (id, over = {}) => ({
  id, startedAtMs: Date.UTC(2026, 10, 3, 12, 0, 0), lastAliveAtMs: Date.UTC(2026, 10, 3, 11, 59, 59), prompted: true, reloadedByUser: false, recovered: false,
  window: { visible: true, key: true, occluded: false, webView: { w: 1512, h: 916 }, nativeBrowserViews: 1, scale: 2 },
  pageState: { editor: { shown: true, frames: 1 }, browserPanes: 2, terminals: 4 }, appVersion: '0.1.0 build 1131', ...over,
});

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'fw', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);

  console.log('1. window.loomPing()：壳每秒调一次，要立刻回页面摘要');
  const before = JSON.parse(await ev(`window.loomPing()`));
  ok(typeof before.uptimeMs === 'number' && before.ws === ws.id && before.visible === 'visible', `返回 JSON 摘要（工作区 ${before.ws.slice(0, 6)}…、可见）`);
  ok(before.browserPanes === 0 && typeof before.editor.shown === 'boolean' && Number.isInteger(before.editor.frames) && before.editor.shown === (before.editor.frames > 0) && Number.isInteger(before.terminals), `没有浏览器面板；编辑器 ${before.editor.frames} 个窗口、${before.editor.shown ? '显示中' : '未显示'}；终端窗格 ${before.terminals} 个`);
  await ev(`__loom.browser.newBrowserPane({ tab: null })`);
  await sleep(200);
  const after = JSON.parse(await ev(`window.loomPing()`));
  ok(after.browserPanes === 1, '开了一个浏览器面板之后，摘要里是 1 个');
  const cost = await ev(`(() => { const t = performance.now(); for (let i = 0; i < 200; i++) window.loomPing(); return (performance.now() - t) / 200; })()`);
  ok(cost < 2, `一次回答不到 2 ms（${cost.toFixed(3)} ms），不读布局`);

  console.log('2. 壳留下的卡死记录：存到 Argo，并回执给壳');
  const reports = [
    incident('rec-1', { recovered: true, endedAtMs: Date.UTC(2026, 10, 3, 12, 0, 14) + 500, durationMs: 14500 }),
    incident('abn-1', { endedAtMs: Date.UTC(2026, 10, 3, 12, 0, 20), durationMs: 20000, reloadedByUser: true }),
    incident('open-1'),
  ];
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hangReports', reports: ${JSON.stringify(reports)} } }))`);
  await until(`window.__posts.filter((m) => m.type === 'hangReportsAck').flatMap((m) => m.ids).length >= 3`, '三条都回执了');
  ok(JSON.stringify((await acks()).sort()) === JSON.stringify(['abn-1', 'open-1', 'rec-1']), '三条记录都回执给壳');
  const hangs = stored('page-hang');
  ok(hangs.length === 3, `Argo 存了 3 份 page-hang 报告（${hangs.map((h) => h.file).join(', ')}）`);
  const by = Object.fromEntries(hangs.map((h) => [h.client.id, h.client]));
  ok(by['rec-1'].recovered === true && by['rec-1'].durationMs === 14500 && /14\.5 s 没有收到页面的回复，之后页面恢复了/.test(by['rec-1'].findings[0]), '恢复了的那条：时长 14.5 s、findings 写明页面恢复了');
  ok(by['abn-1'].reloadedByUser === true && by['abn-1'].findings.some((f) => f.includes('重新载入')), '用户点了重新载入的那条：写明了');
  ok(by['open-1'].endedAt === null && by['open-1'].durationMs === null && /一直没有收到页面的回复/.test(by['open-1'].findings[0]), '没有结束的那条：没有结束时间和时长，findings 写明');
  ok(by['rec-1'].startedAt === '2026-11-03T12:00:00.000Z' && by['rec-1'].lastAliveAt === '2026-11-03T11:59:59.000Z', '开始时间和最后一次回复时间');
  ok(by['rec-1'].pageStateAtHang.browserPanes === 2 && by['rec-1'].findings.some((f) => f.includes('编辑器显示中（1 个窗口）') && f.includes('浏览器面板 2 个')), '页面最后一次回复里有编辑器和浏览器面板');
  ok(by['rec-1'].shellWindow.nativeBrowserViews === 1 && by['rec-1'].findings.some((f) => f.includes('1512×916')), '壳看到的窗口信息在报告里');
  ok(by['rec-1'].reportingPage.state.browserPanes === 1 && Array.isArray(by['rec-1'].reportingPage.hotCountersSinceLoad) && by['rec-1'].reportingPage.hotCountersSinceLoad.length > 0, '上报的页面自己的状态和启动以来的计数器速率');

  console.log('3. Argo 暂时收不下：不回执；Argo 因内容拒收（413）：回执，不再重发');
  await ev(`(() => { window.__realFetch = window.fetch; window.__diagPosts = 0; window.fetch = (u, o) => { const diag = String(u).includes('/api/diag/perf'); if (diag) window.__diagPosts++; return diag && window.__diagStatus ? Promise.resolve(new Response('{"error":"x"}', { status: window.__diagStatus, headers: { 'Content-Type': 'application/json' } })) : diag && window.__diagDelay ? new Promise((r) => setTimeout(r, window.__diagDelay)).then(() => window.__realFetch(u, o)) : window.__realFetch(u, o); }; })()`);
  const base = (await acks()).length;
  await ev(`window.__diagStatus = 500; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hangReports', reports: ${JSON.stringify([incident('retry-1', { endedAtMs: Date.UTC(2026, 10, 3, 12, 0, 5), durationMs: 5000, recovered: true })])} } }))`);
  await sleep(800);
  ok((await acks()).length === base, '服务端 500：没有回执，壳保留记录');
  await ev(`window.__diagStatus = 413; window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hangReports', reports: ${JSON.stringify([incident('toobig-1', { endedAtMs: Date.UTC(2026, 10, 3, 12, 0, 5), durationMs: 5000, recovered: true })])} } }))`);
  await until(`window.__posts.filter((m) => m.type === 'hangReportsAck').flatMap((m) => m.ids).includes('toobig-1')`, '413 回执了');
  ok(!(await acks()).includes('retry-1'), '413 回执，500 那条仍然没有回执');
  await ev(`window.__diagStatus = 0`);
  const hangsBefore = stored('page-hang').length;
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hangReports', reports: ${JSON.stringify([incident('retry-1', { endedAtMs: Date.UTC(2026, 10, 3, 12, 0, 5), durationMs: 5000, recovered: true })])} } }))`);
  await until(`window.__posts.filter((m) => m.type === 'hangReportsAck').flatMap((m) => m.ids).includes('retry-1')`, '重发成功后回执');
  ok(stored('page-hang').length === hangsBefore + 1, '壳重发后存下并回执');
  // the shell may hand the same pending records over twice while the first upload is still on the wire
  // (a second didFinish, a reload): that must not store them twice
  const postsBefore = Number(await ev(`window.__diagPosts`));
  const dupSent = JSON.stringify([incident('dup-1', { endedAtMs: Date.UTC(2026, 10, 3, 12, 0, 5), durationMs: 5000, recovered: true })]);
  await ev(`window.__diagDelay = 400; for (let i = 0; i < 2; i++) window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hangReports', reports: ${dupSent} } }))`);
  await until(`window.__posts.filter((m) => m.type === 'hangReportsAck').flatMap((m) => m.ids).includes('dup-1')`, '重复交付的那条回执了');
  await sleep(700);
  await ev(`window.__diagDelay = 0`);
  ok(Number(await ev(`window.__diagPosts`)) === postsBefore + 1 && stored('page-hang').length === hangsBefore + 2, '同一条记录在上传途中又交付一次：只上传、只存一份');

  console.log('4. 页面自己测主线程：安静的页面不存，持续被占住的页面存一份并点名计数器');
  await ev(`__loom.freezewatch.configure({ windowMs: 3000, ratio: 0.8, cooldownMs: 600000, tick: 50 })`);
  await sleep(4500);
  ok(stored('page-busy').length === 0, '安静的页面 4.5 s（超过窗口）：没有 page-busy 报告');
  // block the thread ~90 % of the time and make one counter climb
  await ev(`window.__block = true; (function spin() { if (!window.__block) return; const end = performance.now() + 450; while (performance.now() < end) __loom.perf.count('test.hot'); setTimeout(spin, 0); })()`);
  const t0 = Date.now();
  while (Date.now() - t0 < 15000 && stored('page-busy').length === 0) await sleep(250);
  const busy = stored('page-busy');
  ok(busy.length === 1, `被占住的页面存了 1 份 page-busy 报告（${busy.map((b) => b.file).join(', ')}）`);
  const b = busy[0].client;
  ok(b.busyPct >= 80 && /连续 3 s 里有 \d+% 的时间被占住/.test(b.findings[0]), `findings 写明忙碌比例（${b.busyPct}%）：${b.findings[0]}`);
  ok(b.topCounters[0].name === 'test.hot' && b.topCounters[0].perSec > 1000 && b.topCounters.length <= 10, `增长最快的计数器排第一：${b.topCounters[0].name} ${b.topCounters[0].perSec}/s`);
  ok(b.findings.some((f) => f.includes('test.hot')), 'findings 点名了这个计数器');
  ok(b.page.browserPanes === 1 && b.layout.inner.w === 1440 && Array.isArray(b.panes) && b.dom.nodes > 100, '报告带页面摘要、布局、窗格和 DOM 规模');
  await sleep(4500); // still blocked, cooldown 10 min
  ok(stored('page-busy').length === 1, '冷却期内仍然忙碌：不再存第二份');
  await ev(`window.__block = false`);
  await shot('final');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  if (errors.length) console.error('页面错误：\n' + errors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（freezewatch）失败' : `E2E（freezewatch）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
