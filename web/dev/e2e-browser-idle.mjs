#!/usr/bin/env node
// An idle page must stay idle (freeze_s: the user's Mac showed the page's WebContent process at
// 100 % CPU for 53 minutes). Build 1131 had a browser pane that re-wrote its toolbar's `hidden`
// attributes on every animation frame; the MutationObserver on #main took each write (even one
// that changes nothing) as news, scheduled another frame, and so on forever. Nothing was posted
// to the shell, so the exchange counters of e2e-mac-perf could not see it.
//
// Counted, never timed: with the browser pane in every toolbar state (width, tab, history,
// recording, visible or parked in a background tab) the page must run (almost) no animation-frame,
// MutationObserver or ResizeObserver callback over an idle window. A loop runs tens per second.
//
//   node web/dev/e2e-browser-idle.mjs [--shots DIR] [--keep]
//
// web/dev/mock.mjs in headless Chromium over CDP, throwaway HOME, random port. The page believes
// it runs inside the Mac shell (window.webkit.messageHandlers.loom). Never touches a real Loom.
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
const WINDOW_MS = 1500;
const MAX_CALLBACKS = 4; // per window and per kind; an idle page runs 0-2, a loop runs ~90 (60 Hz)

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-idle-home-'));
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

// The shell's side, installed before any page script runs, plus the callback counters: every
// animation-frame, MutationObserver and ResizeObserver callback the page runs is counted by kind.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  const N = window.__idle = { raf: 0, mo: 0, ro: 0 };
  const raf = window.requestAnimationFrame.bind(window);
  window.requestAnimationFrame = (cb) => raf((t) => { N.raf++; return cb(t); });
  for (const [name, key] of [['MutationObserver', 'mo'], ['ResizeObserver', 'ro']]) {
    const Native = window[name];
    window[name] = function (cb, opts) { return new Native(function () { N[key]++; return cb.apply(this, arguments); }, opts); };
    window[name].prototype = Native.prototype;
  }
  window.__nativeTabs = [];
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', links: { '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11': { connection: 'live' } } };
  window.__tabsEvent = (ws) => ({ type: 'tabs', hostID: window.loomNative.hostID, ws, tabs: window.__nativeTabs, revision: 1, active: window.__nativeTabs[0]?.id ?? null });
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    if (m.type === 'browserFrame' && window.__nativeTabs.length) setTimeout(() => window.loom?.browser?.(window.__tabsEvent(m.ws)), 0);
  } } } };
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
const callbacks = () => ev('({ ...window.__idle })');
const TAB = { id: 'tab-g1', order: 0, active: true, url: 'https://accounts.google.com/v3/signin/identifier', title: '登录 - Google 账号', name: '', context: '', loading: false, canGoBack: false, canGoForward: false, owner: 'user', favicon: null, takeover: false };

// One browser pane in the given toolbar state; `width` fixes the toolbar's width (what sendFrame reads
// as bar.clientWidth), `visible:false` parks the pane in a background tab (width 0).
async function pane({ width = null, tab = false, loading = false, history = false, recording = false, visible = true }) {
  await ev(`(async () => {
    const ws = __loom.app.wsId;
    window.__nativeTabs = ${tab ? `[{ ...${JSON.stringify(TAB)}, ws, loading: ${loading} }]` : '[]'};
    __loom.browser.newBrowserPane({ tab: ${tab ? "'tab-g1'" : 'null'}, focus: ${visible} });
    const p = [...__loom.browser._debug.panes.values()].at(-1);
    ${width != null ? `p.bar.style.width = '${width}px';` : ''}
    ${tab ? `window.loom.browser(window.__tabsEvent(ws));` : ''}
    ${history ? `window.loom.browser({ type: 'history', hostID: window.loomNative.hostID, ws, tab: 'tab-g1', entries: [{ seq: 1 }, { seq: 2 }] });` : ''}
    ${recording ? `window.loom.browser({ type: 'demo', hostID: window.loomNative.hostID, active: true, ws, tab: 'tab-g1', count: 1 });` : ''}
  })()`);
}
const clearPanes = () => ev(`(() => { for (const p of [...__loom.browser._debug.panes.values()]) __loom.term.closePane(p.key); window.__nativeTabs = []; })()`);

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'idle', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  await sleep(1500);

  async function idle() {
    await sleep(500); // the pane's own settling (tab push, one frame to the shell) is not idle yet
    const a = await callbacks();
    await sleep(WINDOW_MS);
    const b = await callbacks();
    return { raf: b.raf - a.raf, mo: b.mo - a.mo, ro: b.ro - a.ro };
  }
  const quiet = (d) => d.raf <= MAX_CALLBACKS && d.mo <= MAX_CALLBACKS && d.ro <= MAX_CALLBACKS;
  const show = (d) => `rAF ${d.raf} / MutationObserver ${d.mo} / ResizeObserver ${d.ro}`;

  console.log(`0. 没有浏览器窗格时的空闲底线（${WINDOW_MS} ms）`);
  const base = await idle();
  ok(quiet(base), `空闲页面几乎没有回调（${show(base)}）`);
  // W9: with no browser pane, #main changes (a DOM-rendered terminal rewrites rows every frame)
  // are nobody's business: browser.js does not observe them. With a pane it does again.
  const mutations = () => ev(`__loom.perf.snapshot()['browser.mutation'] || 0`);
  const poke = async () => { for (let i = 0; i < 5; i++) { await ev(`(() => { const d = document.createElement('div'); document.getElementById('main').append(d); d.hidden = true; d.remove(); })()`); await sleep(30); } };
  let m0 = await mutations(); await poke();
  ok((await mutations()) === m0, '没有浏览器窗格时，#main 的变化不产生 browser.mutation');
  await pane({ width: 800 }); await sleep(300);
  m0 = await mutations(); await poke();
  ok((await mutations()) > m0, '有浏览器窗格时，#main 的变化照常触发帧同步');
  await clearPanes(); await sleep(300);
  m0 = await mutations(); await poke();
  ok((await mutations()) === m0, '最后一个浏览器窗格关闭后，#main 的变化不再产生 browser.mutation');

  // build 1131: a pane narrower than 460 px (or in a background tab, width 0) re-wrote
  // inspect/open `hidden = true` on every frame
  const states = [
    ['宽窗格，没有标签（恢复出的空窗格）', { width: 800 }],
    ['宽窗格，有标签', { width: 800, tab: true }],
    ['窄窗格（< 460），没有标签', { width: 400 }],
    ['窄窗格（< 460），有标签', { width: 400, tab: true }],
    ['窄窗格，标签正在加载', { width: 400, tab: true, loading: true }],
    ['窄窗格 + Agent 操作记录（紧凑历史）', { width: 400, tab: true, history: true }],
    ['很窄的窗格（< 340）+ Agent 操作记录（后退/前进也隐藏）', { width: 300, tab: true, history: true }],
    ['边界 459 / 460 px', { width: 459, tab: true }],
    ['边界 339 / 340 px', { width: 339, tab: true, history: true }],
    ['窄窗格，正在演示录制', { width: 400, tab: true, recording: true }],
    ['宽窗格，正在演示录制', { width: 800, tab: true, recording: true }],
    ['停在后台标签里的窗格（宽度 0）', { visible: false, tab: true }],
    ['停在后台标签里的空窗格（宽度 0）', { visible: false }],
  ];
  let n = 0;
  for (const [name, spec] of states) {
    console.log(`${++n}. ${name}`);
    await clearPanes();
    await pane(spec);
    const d = await idle();
    ok(quiet(d), `空闲 ${WINDOW_MS} ms 内回调数不超过 ${MAX_CALLBACKS}（${show(d)}）`);
  }

  console.log(`${++n}. 两个窗格同时：一个窄一个宽`);
  await clearPanes();
  await pane({ width: 400, tab: true });
  await pane({ width: 800 });
  const two = await idle();
  ok(quiet(two), `空闲时回调数不超过 ${MAX_CALLBACKS}（${show(two)}）`);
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
  console.log(failed || errors.length ? 'E2E（browser-idle）失败' : `E2E（browser-idle）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
