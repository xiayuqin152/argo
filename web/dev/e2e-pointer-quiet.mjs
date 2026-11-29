#!/usr/bin/env node
// U147 「鼠标移动或滚动时经常闪」：移动或滚动指针不应该让页面或壳做任何事。
//
// With the pointer moving or the wheel turning over the sidebar, a terminal and the browser pane
// (a native view is open beside the terminal), the page must not rebuild a node, render a surface,
// post to the shell, or flush the browser pane's frame. xterm rewrites its root's class on every
// pointer move without changing it; that used to wake the pane-frame flush (a layout read and a
// frame comparison for every browser pane) once per mouse move over a terminal.
//
// Counting only (mutation records, render counters, bridge posts): never a timing.
//
//   node web/dev/e2e-pointer-quiet.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a throwaway HOME and a random
// port. window.webkit.messageHandlers.loom records every post in full and plays the shell's side;
// the tab catalog is seeded through the mock server. Never touches a real Loom server.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-pointer-quiet-home-'));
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

// The shell's side of the exchange, installed before any page script runs: every post is kept whole.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__posts = [];
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', links: { '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11': { connection: 'live' } } };
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push(JSON.parse(JSON.stringify(m)));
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
const tabOf = (id) => ({ id, owner: 'user', url: `https://console.example.com/${id}`, title: `控制台 ${id}` });
const pane = `__loom.browser._debug.panes.values().next().value`;
const mouse = (type, x, y, extra = {}) => page.send('Input.dispatchMouseEvent', { type, x, y, button: 'none', ...extra });

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'ptr', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const shell = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.web, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'plain', context: 'root:' + roots.web });
  const agent = await apiPost('/api/agents', { ws: ws.id, cwd: roots.web, profile: 'claude', context: 'root:' + roots.web });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})?.el?.isConnected`, '终端窗格挂载');
  await until(`__loom.browser._debug.revision >= 1`, '目录');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: [tabOf('tab-a')], active: 'tab-a' });
  await until(`__loom.browser._debug.tabs.length === 1`, '标签');
  await ev(`__loom.bus.emit('open-url', { url: 'https://console.example.com/tab-a', force: 'argo', ctx: ${JSON.stringify('root:' + roots.web)}, key: ${JSON.stringify('terminal:' + shell.id)} })`);
  await until(`!!__loom.browser._debug.panes.size`, '浏览器窗格');
  await ev(`${pane}.show('tab-a', { quiet: true })`);
  await until(`${pane}?.cur()?.id === 'tab-a' && ${pane}.view.getBoundingClientRect().width > 0`, '窗格显示 tab-a');
  // Scrollback in the terminal.
  const frame = '\x1b[38;5;75m● 构建输出\x1b[0m 一行很长的日志 0123456789 abcdefghij\r\n';
  for (let i = 0; i < 6; i++) await apiPost(`/__mock/terminals/${shell.id}/output`, { data: frame, repeat: 40 });
  await until(`(() => { const b = __loom.term.paneOf(${JSON.stringify(shell.id)}).term.buffer.active; let n = 0; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes('构建输出')) n++; return n === 240; })()`, '终端里有 6×40 行回滚');
  await sleep(1200);

  const rect = (sel) => ev(`(() => { const r = document.querySelector(${JSON.stringify(sel)}).getBoundingClientRect(); return { x: r.left, y: r.top, w: r.width, h: r.height }; })()`);
  const regions = {
    sidebar: await rect('.sb-tree, #sidebar .tree, .sidebar'),
    terminal: await rect(`.pane[data-term="${shell.id}"] .xterm, .pane[data-term="${shell.id}"]`),
    browser: await ev(`(() => { const r = ${pane}.view.getBoundingClientRect(); return { x: r.left, y: r.top, w: r.width, h: r.height }; })()`),
  };
  // What the page does is read from the DOM (mutation records with their old values), the perf
  // counters (render.*, browser.frameSkipped) and what it posts to the shell.
  await ev(`(async () => {
    window.__liveTps = await import('/js/tps-live.js');
    window.__muts = [];
    window.__pointerEvents = []; const emit = __loom.bus.emit; __loom.bus.emit = function(name, ...args) { window.__pointerEvents.push({at:performance.now(), name, rate:window.__liveTps.liveRate(), stack:new Error().stack?.split('\\n').slice(1,5)}); return emit.call(this,name,...args); };
    // \`bar\`: xterm's own scrollbar (its slider moves when the terminal scrolls).
    window.__rec = (r) => ({ type: r.type, target: r.target.nodeName, html: r.target.outerHTML?.slice(0, 250), parent: r.target.parentElement?.outerHTML.slice(0, 350), name: r.attributeName, old: r.oldValue, now: r.type === 'attributes' ? r.target.getAttribute(r.attributeName) : null, in: r.target.nodeType === 1 ? r.target.closest('.sidebar, #sidebar') ? 'sidebar' : r.target.closest('.pane[data-term]') ? 'terminal' : r.target.closest('.bw-pane') ? 'browser' : 'other' : 'other', rows: !!(r.target.nodeType === 1 ? r.target : r.target.parentElement)?.closest('.xterm-rows'), bar: r.target.nodeType === 1 && !!r.target.closest('.xterm-scrollable-element > .scrollbar') });
    const mo = new MutationObserver((recs) => { for (const r of recs) window.__muts.push(window.__rec(r)); });
    mo.observe(document, { subtree: true, childList: true, attributes: true, characterData: true, attributeOldValue: true });
    window.__mo = mo;
  })()`);
  // Keep all normal pollers running. Drive real TPS reads with just their
  // rate field controlled: the live panel must receive every answer, while
  // equal status-bar text/title must not emit another full-bar refresh.
  await ev(`(() => {
    const fetch = window.fetch;
    const probe = window.__tpsProbe = { rate: { rate: 0, estimated: 0, inFlight: 0 }, reads: 0, updates: 0, events: 0 };
    window.fetch = async (u, o) => {
      const response = await fetch(u, o);
      if (new URL(String(u), location.href).pathname !== '/api/tps/history') return response;
      const data = await response.json();
      probe.reads++;
      return new Response(JSON.stringify({ ...data, rate: probe.rate }), { status: response.status, headers: { 'Content-Type': 'application/json' } });
    };
    const unsubscribe = window.__liveTps.subscribe(() => { probe.updates++; });
    const off = __loom.bus.on('tps', () => { probe.events++; });
    probe.restore = () => { window.fetch = fetch; unsubscribe(); off(); window.__liveTps.setLivePanelOpen(false); };
  })()`);
  const sampleSpeed = async (rate, events, suffix, label) => {
    const before = await ev(`(() => {
      const p = window.__tpsProbe;
      p.rate = ${JSON.stringify(rate)};
      const before = { updates: p.updates, reads: p.reads, events: p.events };
      window.__liveTps.setLivePanelOpen(true);
      return before;
    })()`);
    await until(`window.__tpsProbe.updates > ${before.updates} && window.__tpsProbe.reads > ${before.reads}`, label + '：真实 TPS 读取已交给订阅者');
    const after = await ev(`({ events: window.__tpsProbe.events, suffix: window.__liveTps.speedSuffixText(), title: window.__liveTps.speedSuffixTitle(), rate: window.__liveTps.liveRate() })`);
    console.log('TPS_REFRESH', JSON.stringify({ label, before, after }));
    ok(after.events - before.events === events && after.suffix === suffix, `${label}：状态栏刷新事件 ${after.events - before.events} = ${events}，速度后缀 ${JSON.stringify(after.suffix)}`);
    await until(`document.querySelector('#statusbar [data-key="usage"]')?.textContent.endsWith(${JSON.stringify(suffix)})`, label + '：状态栏显示当前速度');
  };
  await sampleSpeed({ rate: 0, estimated: 0, inFlight: 0 }, 0, '', '相同空闲读数');
  await sampleSpeed({ rate: 85.2, estimated: 0, inFlight: 0 }, 1, ' · 85 tok/s', '速度发生变化');
  await sampleSpeed({ rate: 85.3, estimated: 0, inFlight: 0 }, 0, ' · 85 tok/s', '原始速度变化但显示相同');
  await sampleSpeed({ rate: 60, estimated: 25.3, inFlight: 1 }, 1, ' · 85 tok/s', '仅估算说明变化');
  await sampleSpeed({ rate: 0, estimated: 85.3, inFlight: 1 }, 1, ' · ~85 tok/s', '改为进行中的估算');
  await sampleSpeed({ rate: 0, estimated: 0, inFlight: 0 }, 1, '', '生成结束清除速度');
  await ev('window.__tpsProbe.restore()');
  const unchangedPorts = await ev(`(async () => {
    const {portsItem} = await import('/js/ports.js'); portsItem();
    window.__muts.length = 0; window.__mo.takeRecords(); portsItem();
    return window.__mo.takeRecords().map(window.__rec).filter(m=>m.type !== 'attributes' || m.old !== m.now);
  })()`);
  ok(unchangedPorts.length === 0, '未变化的端口状态保留原节点：' + JSON.stringify(unchangedPorts));
  const unchangedSidebar = await ev(`(async () => {
    const {render} = await import('/js/sidebar.js'); render();
    window.__muts.length = 0; window.__mo.takeRecords(); render();
    return window.__mo.takeRecords().map(window.__rec).filter(m=>m.type !== 'attributes' || m.old !== m.now);
  })()`);
  ok(unchangedSidebar.length === 0, '未变化的侧栏快照保留原节点：' + JSON.stringify(unchangedSidebar));
  const unchangedHeader = await ev(`(() => {
    window.__muts.length = 0; window.__mo.takeRecords();
    __loom.term.paneOf(${JSON.stringify(shell.id)}).update();
    return window.__mo.takeRecords().map(window.__rec).filter(m=>m.type !== 'attributes' || m.old !== m.now);
  })()`);
  ok(unchangedHeader.length === 0, '未变化的终端元数据重绘保留原头部节点：' + JSON.stringify(unchangedHeader));
  const snap = async () => ({
    perf: await ev(`__loom.perf.snapshot()`),
    // The host resource bar asks the shell for its sample every 30 s
    // (hostres.js); that timer, not the pointer, may land in either window.
    posts: await ev(`window.__posts.filter((p) => p.type !== 'hostResources').length`),
  });
  const mutated = () => ev(`(window.__muts.push(...window.__mo.takeRecords().map(window.__rec)), window.__muts.filter((m) => m.type !== 'attributes' || m.old !== m.now).length)`);
  const renderedKeys = (a, b) => Object.keys(b.perf).filter((k) => /^render\./.test(k) && b.perf[k] - (a.perf[k] || 0));

  // Let the page's own work stop first: a periodic refresh that lands in one window and
  // not the other is the noise a baseline comparison must not count as the pointer's.
  const settleQuiet = async () => {
    for (let i = 0; i < 40; i++) {
      await ev('window.__muts.length = 0; window.__mo.takeRecords()');
      const a = await snap();
      await sleep(400);
      const n = await mutated();
      const b = await snap();
      if (!n && !renderedKeys(a, b).length && b.posts === a.posts) return;
    }
  };
  // One window of exactly `ms`: what the page did while `tick` ran. Both the baseline and
  // the movement window get the same duration and the same 80 ms tail, so the only
  // difference between them is the pointer.
  const record = async (ms, tick, { scrolls = false } = {}) => {
    await ev('window.__muts.length = 0; window.__pointerEvents.length = 0; window.__mo.takeRecords()');
    const a = await snap();
    const end = Date.now() + ms;
    while (Date.now() < end) await tick();
    const rest = end - Date.now();
    if (rest > 0) await sleep(rest);
    await sleep(80);
    const b = await snap();
    // Wheeling a terminal with scrollback scrolls it: xterm moves its own
    // scrollbar slider. Those records are counted apart, everything else as usual.
    const all = await mutated();
    const bar = await ev(`window.__muts.filter((m) => m.bar && (m.type !== 'attributes' || m.old !== m.now)).length`);
    // The DOM renderer repaints terminal lines on a real scroll (WPE uses
    // it rather than the canvas renderer). Only during a proven scroll,
    // account for those native rows alongside the moving scrollbar.
    const rows = scrolls && bar > 0 ? await ev(`window.__muts.filter((m) => m.rows && (m.type !== 'attributes' || m.old !== m.now)).length`) : 0;
    const changed = scrolls ? all - bar - rows : all;
    const details = await ev(`window.__muts.filter((m) => (m.type !== 'attributes' || m.old !== m.now) && !(${scrolls} && (m.bar || (${bar} > 0 && m.rows)))).slice(0, 6)`);
    const keys = renderedKeys(a, b);
    if (keys.length) console.log('POINTER_RENDER_EVENTS', await ev('JSON.stringify(window.__pointerEvents)'));
    // Magnitudes, not just "a key moved": one sidebar refresh is exactly one render.
    const rendered = keys.reduce((n, k) => n + (b.perf[k] - (a.perf[k] || 0)), 0);
    return {
      changed,
      bar,
      details,
      rendered,
      keys,
      posts: b.posts - a.posts,
      skipped: (b.perf['browser.frameSkipped'] || 0) - (a.perf['browser.frameSkipped'] || 0),
    };
  };
  const WINDOW = 2500;
  const compare = async (name, tick, opts) => {
    await settleQuiet();
    const base = await record(WINDOW, async () => sleep(40), opts);
    await settleQuiet();
    const move = await record(WINDOW, tick, opts);
    if (opts?.scrolls) ok(move.bar > 0, `${name}：滚轮确实滚动了回滚（滚动条移动 ${move.bar} 次）`);
    // A background refresh can land in either window, so the comparison
    // still allows it once. Unchanged TPS reads were verified above and do
    // not spend that allowance. The U147 regression woke the frame comparison 60
    // times in a window (and flushed once per rAF), far beyond that.
    ok(move.changed <= base.changed + 2, `${name}：移动窗口的 DOM 变化 ${move.changed} ≤ 基线 ${base.changed} + 2${move.changed > base.changed + 2 ? '（' + JSON.stringify(move.details) + '）' : ''}`);
    ok(move.rendered <= base.rendered + 1, `${name}：移动窗口的重绘 ${move.rendered} ≤ 基线 ${base.rendered} + 1${move.keys.length ? '（' + move.keys.join(',') + '）' : ''}`);
    ok(move.posts <= base.posts, `${name}：移动窗口发给壳的消息 ${move.posts} ≤ 基线 ${base.posts}`);
    ok(move.skipped <= base.skipped + 1, `${name}：移动窗口的 frame 比较 ${move.skipped} ≤ 基线 ${base.skipped} + 1`);
  };
  const glide = (r) => {
    let i = 0;
    return async () => { await mouse('mouseMoved', r.x + 20 + (i++ % 60) * 2, r.y + r.h / 2); await sleep(16); };
  };
  const wheel = (r) => {
    let i = 0;
    return async () => { await mouse('mouseWheel', r.x + r.w / 2, r.y + r.h / 2, { deltaX: 0, deltaY: i++ % 40 < 20 ? -80 : 80 }); await sleep(16); };
  };
  const hover = async (r) => { await mouse('mouseMoved', r.x + r.w / 2, r.y + r.h / 2); await sleep(120); };
  await sleep(2500); // the terminal's output has been parsed, the sidebar's and status bar's follow-up refreshes are done
  console.log('1. 指针在侧栏、终端和浏览器窗格上移动（与不动指针的同样时长基线比较）');
  for (const [name, region] of [['侧栏', 'sidebar'], ['终端', 'terminal'], ['浏览器窗格', 'browser']]) {
    await hover(regions[region]);
    await compare(name, glide(regions[region]));
  }
  console.log('2. 滚轮滚动（与不动指针的同样时长基线比较）');
  for (const [name, region] of [['侧栏', 'sidebar'], ['终端', 'terminal'], ['浏览器窗格', 'browser']]) {
    await hover(regions[region]);
    await compare(name, wheel(regions[region]), { scrolls: region === 'terminal' });
  }

} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed ? 'E2E（pointer-quiet）失败' : `E2E（pointer-quiet）通过（${results.length} 项断言）`);
  process.exitCode = failed ? 1 : 0;
}
