#!/usr/bin/env node
// Mac-shell performance regressions, asserted by counting (never by timing):
//
//   1. The shell answers every browserFrame by pushing the tab list back
//      (BrowserTabsController.handleFrame). A page that re-sent a frame on
//      every re-render and re-rendered on every push made the two sides feed
//      each other without end (U134 recurrence). With the shell stand-in below
//      one pane must settle after a handful of messages and then stay silent.
//   2. A tab push that changes nothing neither renders, saves the layout nor
//      sends a frame; a real change renders once; a real geometry change or a
//      user focus still reaches the shell.
//   3. A burst of events redraws each surface once, not once per event.
//   4. A terminal that is not on screen draws nothing while its output keeps
//      being parsed.
//   5. 性能诊断 (command): a 20 s sample, stored privately by loomd, with the
//      page's size next to the shell's and the shell's answers timed; the
//      result dialog lists the findings and key numbers, copies and saves
//      the stored file (FT155-01).
//   6. A tab whose title changes ten times a second (perf_audit M3): the page
//      redraws once per push and sends no frame and no layout save for it, so the
//      shell's 250 ms coalescing (LoomKit BrowserTabStateCoalescer) is what bounds
//      the redraw rate: 4 a second, not 10.
//   7. A shell with `layout.patch` (perf_audit M6): the first layout save carries
//      the whole set, every later one only the saved workspace.
//
//   node web/dev/e2e-mac-perf.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a
// throwaway HOME and a random port. The page believes it runs inside the Mac
// shell: window.webkit.messageHandlers.loom is a recorder that plays the
// shell's side of the frame/tabs exchange. Never touches a real Loom server.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-mac-perf-home-'));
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

// The shell's side of the exchange, installed before any page script runs.
// An answer is capped (__echoMax) so a regression shows up as a count over
// the bound instead of wedging the page.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__posts = []; window.__echo = 0; window.__echoMax = 300; window.__nativeTabs = []; window.__nativeRev = 1;
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', links: { '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11': { connection: 'live' } } };
  window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history', 'app.update', 'layout.patch'] } };
  window.__tabsEvent = (ws) => ({ type: 'tabs', hostID: window.loomNative.hostID, ws, tabs: window.__nativeTabs, revision: window.__nativeRev, active: window.__nativeTabs[0]?.id ?? null });
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push({ type: m.type, rect: m.rect, visible: m.visible, tab: m.tab, pane: m.pane, merge: m.merge,
      saved: m.type === 'layoutSave' ? Object.keys(m.snapshot?.workspaces || {}) : undefined });
    if (m.type === 'perfSnapshot' && !window.__shellSilent) {
      const w = window.__nativeWebView || { w: innerWidth, h: innerHeight };
      setTimeout(() => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'perfSnapshot', id: m.id, window: { w: w.w, h: w.h + 28 }, content: w, webView: w, scale: 2, screen: { w: 1512, h: 982 }, key: true, occluded: false, browserViews: window.__nativeViews } })), 0);
    }
    if (m.type === 'browserFrame' && window.__nativeTabs.length && window.__echo < window.__echoMax) {
      window.__echo++;
      setTimeout(() => window.loom?.browser?.(window.__tabsEvent(m.ws)), 0);
    }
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
const posts = () => ev(`window.__posts.reduce((a, p) => { a[p.type] = (a[p.type] || 0) + 1; return a; }, {})`);
const counters = () => ev(`__loom.perf.snapshot()`);
const delta = (a, b, k) => (b[k] || 0) - (a[k] || 0);

const TAB = { id: 'tab-g1', order: 0, active: true, url: 'https://accounts.google.com/v3/signin/identifier', title: '登录 - Google 账号', name: '', context: '', loading: true, canGoBack: false, canGoForward: false, owner: 'user', favicon: null, takeover: false };

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'perf', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);

  console.log('1. 壳对每个 browserFrame 回推标签目录：一个窗格必须收敛');
  await ev(`window.__nativeTabs = [{ ...${JSON.stringify(TAB)}, ws: __loom.app.wsId }]`);
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-g1' })`), '创建浏览器窗格');
  await sleep(300);
  const setup = await posts();
  await ev(`window.loom.browser(window.__tabsEvent(__loom.app.wsId))`);
  await until(`!!document.querySelector('.bw-pane .bw-tab')`, '窗格显示壳推来的标签');
  await sleep(1500);
  const settled1 = await posts();
  const echoes1 = await ev('window.__echo');
  await sleep(1500);
  const settled2 = await posts();
  const echoes2 = await ev('window.__echo');
  const saves1 = (settled1.layoutSave || 0) - (setup.layoutSave || 0);
  console.log(`    建窗格后 layoutSave=${setup.layoutSave || 0}；推送标签目录之后 browserFrame +${settled1.browserFrame - (setup.browserFrame || 0)} layoutSave +${saves1} 壳回推=${echoes1}（再过 1.5 s：${settled2.browserFrame} / ${settled2.layoutSave || 0} / ${echoes2}）`);
  ok(settled1.browserFrame >= 1, '窗格把 frame 发给了壳');
  ok(settled1.browserFrame <= 6 && echoes1 <= 6, `一个窗格只发出少量 browserFrame（${settled1.browserFrame}），壳只回推 ${echoes1} 次，没有放大`);
  ok(saves1 <= 1, `壳推来标签目录后布局镜像没有被反复写入（layoutSave +${saves1}）`);
  ok(settled2.browserFrame === settled1.browserFrame && settled2.layoutSave === settled1.layoutSave && echoes2 === echoes1, '之后 1.5 s 内壳与页面之间没有任何消息：循环已停');

  console.log('2. 没有变化的标签推送：不渲染、不保存、不发 frame');
  const c0 = await counters(), p0 = await posts();
  await ev(`(() => { for (let i = 0; i < 30; i++) window.loom.browser(window.__tabsEvent(__loom.app.wsId)); })()`);
  await sleep(300);
  const c1 = await counters(), p1 = await posts();
  ok(delta(c0, c1, 'render.browser') === 0, `30 次相同的标签推送没有重绘窗格（render.browser +${delta(c0, c1, 'render.browser')}）`);
  ok(delta(p0, p1, 'layoutSave') === 0 && delta(p0, p1, 'browserFrame') === 0, '也没有 layoutSave / browserFrame');

  console.log('3. 真实变化：渲染一次，几何没变就不再发 frame');
  await ev(`(() => { window.__nativeRev = 2; window.__nativeTabs = [{ ...window.__nativeTabs[0], loading: false, title: '已加载的新标题' }]; window.loom.browser(window.__tabsEvent(__loom.app.wsId)); })()`);
  await until(`document.querySelector('.bw-pane .bw-tab .label')?.textContent.includes('已加载的新标题')`, '新标题显示出来');
  await sleep(300);
  const c2 = await counters(), p2 = await posts();
  ok(delta(c1, c2, 'render.browser') === 1, `一次标签变化只重绘窗格一次（render.browser +${delta(c1, c2, 'render.browser')}）`);
  ok(delta(p1, p2, 'browserFrame') === 0, '几何没变，没有再发 frame');

  console.log('4. 真实几何变化与用户聚焦仍然到达壳');
  const before = await ev(`window.__posts.filter((p) => p.type === 'browserFrame').at(-1).rect.width`);
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1100, height: 1000, deviceScaleFactor: 1, mobile: false });
  await until(`window.__posts.filter((p) => p.type === 'browserFrame').at(-1).rect.width !== ${before}`, '窗口变窄后新的 rect 发给了壳');
  await sleep(300);
  const p3 = await posts();
  await ev(`document.querySelector('.bw-pane').dispatchEvent(new FocusEvent('focusin', { bubbles: true }))`);
  await sleep(100);
  const p4 = await posts();
  ok(delta(p3, p4, 'browserFrame') === 1, '用户聚焦窗格时 frame 照发（壳据此把这个窗格设为视图的拥有者）');
  await sleep(500);
  const p5 = await posts();
  ok(delta(p4, p5, 'browserFrame') === 0, '聚焦之后没有后续消息');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  await shot('browser-pane');

  console.log('4b. 标题每 100 ms 变一次：页面每收到一次推送重绘一次，不多发 frame、不写布局');
  const flapTitles = (times, label) => ev(`new Promise((resolve) => {
    const times = ${JSON.stringify(times)}, tab = window.__nativeTabs[0]; let n = 0;
    times.forEach((t, i) => setTimeout(() => {
      window.__nativeRev += 1;
      window.__nativeTabs = [{ ...tab, title: ${JSON.stringify(label)} + ' ' + (i + 1) }];
      window.loom.browser(window.__tabsEvent(__loom.app.wsId));
      if (++n === times.length) resolve(n);
    }, t));
  })`);
  const raw = Array.from({ length: 30 }, (_, i) => i * 100);               // what WKWebView's title KVO delivers
  const coalesced = Array.from({ length: 13 }, (_, i) => i * 250);         // what the shell pushes for the same 3 s
  await flapTitles([0], '预热'); // the resize back to 1440 px above leaves one frame pending until the pane next renders
  await sleep(500);
  const f0 = await counters(), q0 = await posts();
  await flapTitles(raw, '未读');
  await sleep(300);
  const f1 = await counters(), q1 = await posts();
  await flapTitles(coalesced, '合并后');
  await sleep(300);
  const f2 = await counters(), q2 = await posts();
  const rawRenders = delta(f0, f1, 'render.browser'), coalescedRenders = delta(f1, f2, 'render.browser');
  console.log(`    30 次推送 → 重绘 ${rawRenders} 次；合并后 13 次推送 → 重绘 ${coalescedRenders} 次；browserFrame +${delta(q0, q2, 'browserFrame')} layoutSave +${delta(q0, q2, 'layoutSave')}`);
  // One redraw per push; the page's own once-a-second housekeeping may add one over a 3 s run.
  ok(rawRenders >= 30 && rawRenders <= 32 && coalescedRenders >= 13 && coalescedRenders <= 15, `每次推送重绘窗格一次，没有多画（${rawRenders} / ${coalescedRenders}）`);
  ok(coalescedRenders <= Math.ceil(3 / 0.25) + 1 + 2 && coalescedRenders * 2 < rawRenders, `壳按 250 ms 合并后，3 秒内的重绘从 ${rawRenders} 次降到 ${coalescedRenders} 次（≤ 4 次/秒）`);
  ok(delta(q0, q2, 'browserFrame') === 0 && delta(q0, q2, 'layoutSave') === 0, '标题变化不产生 browserFrame，也不写布局');
  ok(await ev(`document.querySelector('.bw-pane .bw-tab .label')?.textContent.includes('合并后 13')`), '页面最后显示的是最后一个标题');

  console.log('4c. 壳声明 layout.patch：第一次布局保存带全集，之后只带被保存的工作区；关窗/退出的 flush 也是');
  await ev(`(() => { for (let i = 0; i < 5; i++) { localStorage.setItem('loom.ws.extra' + i, JSON.stringify({ ctx: 'root:/extra/' + i, contexts: {} })); localStorage.setItem('loom.layout.savedAt.extra' + i, '1'); } })()`);
  const wsNow = await ev(`__loom.app.wsId`);
  const savesBefore = await ev(`window.__posts.filter((p) => p.type === 'layoutSave').length`);
  const postsBefore = await ev(`window.__posts.length`);
  for (let i = 0; i < 3; i++) { await ev(`window.__loomFlushLayout('perf-flush-${i}')`); await sleep(60); }
  const layoutPosts = await ev(`window.__posts.filter((p) => p.type === 'layoutSave').map((p) => ({ merge: p.merge, saved: p.saved }))`);
  const afterFlush = await ev(`window.__posts.slice(${postsBefore}).filter((p) => p.type === 'layoutSave' || p.type === 'layoutFlush').map((p) => p.type)`);
  console.log(`    本页累计 ${layoutPosts.length} 次 layoutSave；第一次 ${JSON.stringify(layoutPosts[0])}；最后一次 ${JSON.stringify(layoutPosts.at(-1))}`);
  ok(layoutPosts.length - savesBefore === 3, '三次 flush 各保存了一次布局');
  ok(afterFlush.join(',') === 'layoutSave,layoutFlush,layoutSave,layoutFlush,layoutSave,layoutFlush', `每次 flush 都是先 layoutSave 后 layoutFlush（${afterFlush.join(',')}）`);
  ok(layoutPosts.every((p) => p.merge === true), '每次保存都带 merge: true（壳把它并进已有快照）');
  ok(layoutPosts.slice(1).every((p) => p.saved.length === 1 && p.saved[0] === wsNow), `第一次之后每次只带当前工作区（${wsNow}），localStorage 里另有 5 个不被重发`);
  await ev(`(() => { for (let i = 0; i < 5; i++) { localStorage.removeItem('loom.ws.extra' + i); localStorage.removeItem('loom.layout.savedAt.extra' + i); } })()`);

  console.log('5. 事件风暴：每个界面只重绘一次');
  await sleep(600); // let the sidebar's debounced terminal-list refresh from earlier steps finish
  const s0 = await counters();
  await ev(`(() => { for (let i = 0; i < 50; i++) { __loom.bus.emit('agents'); __loom.bus.emit('terminals-changed'); } })()`);
  await sleep(200); // before that debounced refresh (350 ms) adds its own sidebar render
  const s1 = await counters();
  console.log('     浏览器窗格数', await ev(`document.querySelectorAll('.bw-pane').length`));
  const surfaces = ['sidebar', 'statusbar', 'tabs', 'delivery', 'browser'];
  console.log('    ', surfaces.map((k) => `${k}+${delta(s0, s1, 'render.' + k)}`).join(' '), `agents事件+${delta(s0, s1, 'event.agents')}`);
  ok(delta(s0, s1, 'event.agents') === 50 && delta(s0, s1, 'event.terminals-changed') === 50, '50 次 agents + 50 次 terminals-changed 确实发出了');
  for (const k of surfaces) ok(delta(s0, s1, 'render.' + k) === 1, `一次风暴只重绘一次：${k}（+${delta(s0, s1, 'render.' + k)}）`);

  console.log('6. 不在屏幕上的终端不绘制，输出仍被解析');
  await ev(`__loom.term.newTerminal()`);
  await until(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').length >= 1`, '第一个终端');
  const first = await ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').at(-1).id`);
  await ev(`__loom.term.newTerminal()`);
  await until(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').length >= 2`, '第二个终端（新标签，第一个被盖住）');
  const second = await ev(`__loom.term.focusedPane().id`);
  await until(`(() => { const a = __loom.term.paneOf(${JSON.stringify(first)}), b = __loom.term.paneOf(${JSON.stringify(second)}); return !!a?.opened && !!b?.opened && !a.el.offsetParent && !!b.el.offsetParent; })()`, '第二个终端显示、第一个在后台标签');
  await ev(`(() => { window.__r = {}; for (const id of [${JSON.stringify(first)}, ${JSON.stringify(second)}]) { window.__r[id] = 0; __loom.term.paneOf(id).term.onRender(() => { window.__r[id]++; }); } })()`);
  const t0 = await ev(`__loom.perf.termSnapshot()`);
  const frame = '\x1b[2K\x1b[1G\x1b[38;5;75m● 构建中\x1b[0m \x1b[48;5;236m 重绘 \x1b[0m\r\n'.repeat(6);
  for (let i = 0; i < 20; i++) {
    for (const id of [first, second]) await apiPost(`/__mock/terminals/${id}/output`, { data: frame, repeat: 10 });
    await sleep(60);
  }
  // 20 calls × 10 frames each: every byte arrives and is parsed, hidden or not.
  const want = 20 * 10 * Buffer.byteLength(frame);
  const grew = (s, id, k) => s[id][k] - t0[id][k];
  const t1 = await until(`(() => { const s = __loom.perf.termSnapshot(), t0 = ${JSON.stringify(t0)};
    return [${JSON.stringify(first)}, ${JSON.stringify(second)}].every((id) => s[id].writeBytes - t0[id].writeBytes >= ${want}) && s; })()`, `两个终端各写入 ${want} 字节`, 10000);
  const renders = await ev('window.__r');
  console.log(`    写入 xterm：后台 ${grew(t1, first, 'writeBytes')} 字节 / 前台 ${grew(t1, second, 'writeBytes')} 字节；绘制：后台 ${renders[first]} 次 / 前台 ${renders[second]} 次`);
  ok([first, second].every((id) => grew(t1, id, 'bytes') === want && grew(t1, id, 'writeBytes') === want), `两个终端都收到并写入 20×10 帧（${want} 字节），后台终端的状态保持最新`);
  ok(renders[second] > 0, '前台终端在绘制');
  ok(renders[first] === 0, `后台终端绘制 0 次（实际 ${renders[first]}）`);

  console.log('6a. 同一帧的多条输出只有一次 xterm 写入（perf_storm）');
  const squashed = await ev(`(async () => {
    const out = {};
    let want = 0;
    for (let i = 0; i < 20; i++) want += ('batch-' + i + '\\r\\n').length;
    for (const id of [${JSON.stringify(first)}, ${JSON.stringify(second)}]) {
      const p = __loom.term.paneOf(id);
      const rec = { n: 0, bytes: 0 };
      out[id] = rec;
      const orig = p.writeStream.bind(p);
      p.writeStream = (b, cb) => { rec.n++; rec.bytes += b.length; return orig(b, cb); };
      for (let i = 0; i < 20; i++) p.write(new TextEncoder().encode('batch-' + i + '\\r\\n'));
    }
    // Off-screen panes are parsed at most every 100 ms (termbatch.js), so the
    // batch that holds these 20 writes may be one cadence away.
    await new Promise((r) => setTimeout(r, 180));
    return { out, want };
  })()`);
  const hiddenBatch = squashed.out[first], shownBatch = squashed.out[second];
  console.log(`    20 条同帧输出 → xterm 写入：后台 ${hiddenBatch.n} 次 / 可见 ${shownBatch.n} 次（各 ${hiddenBatch.bytes}/${shownBatch.bytes} 字节，期望 ${squashed.want}）`);
  ok(hiddenBatch.n === 1 && hiddenBatch.bytes === squashed.want, '后台窗格一帧只写一次，字节一个不少');
  ok(shownBatch.n === 20 && shownBatch.bytes === squashed.want, '可见窗格仍是到达即写（和 A2 相同，20 条 20 次）');

  console.log('6c. 洪峰输出逐行内容与顺序（perf_storm）');
  const stormLines = Array.from({ length: 200 }, (_, i) => `SEQ${String(i).padStart(4, '0')}-${'abcdefghij'.repeat(3)}`);
  for (const line of stormLines) await apiPost(`/__mock/terminals/${first}/output`, { data: line + '\r\n' });
  await sleep(300); // it is the hidden pane: one frame batch, then xterm parses
  await ev(`__loom.term.focusTerminal(${JSON.stringify(first)})`);
  await until(`__loom.term.focusedPane()?.id === ${JSON.stringify(first)}`, '切回被输出淹没的终端', 5000);
  await ev('new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))');
  const bufferLines = await ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(first)}).term.buffer.active; const out = []; for (let i = 0; i < b.length; i++) out.push(b.getLine(i)?.translateToString(true) || ''); return out; })()`);
  const gotStorm = bufferLines.filter((l) => /^SEQ\d{4}-/.test(l));
  console.log(`    收到 ${gotStorm.length}/${stormLines.length} 行；首 ${JSON.stringify(gotStorm[0])}；尾 ${JSON.stringify(gotStorm.at(-1))}`);
  ok(gotStorm.length === stormLines.length && gotStorm.join('\n') === stormLines.join('\n'), '200 行洪峰输出逐行一致、顺序一致、没有丢行或重复');

  console.log('6d. 200 KB 中文/emoji 输出在 64 KiB 处切在字符中间：xterm 缓冲区与搜索逐字一致（perf_storm 第 2 轮，审查 F1/F2）');
  // TermBatch cuts a message into 64 KiB pieces and ptyd's frames are cut by
  // size too (the flow mock pumps 64 KiB frames the same way: everything sent
  // before, so the frames start at the payload), so a cut can fall inside a
  // UTF-8 character. The pieces stay
  // bytes into xterm's write(Uint8Array), whose UTF-8 decoder keeps a split
  // character across writes. Three ways in: (a) the visible pane, one xterm
  // write per frame; (b) the background pane, frames joined by the batch;
  // (c) a TermBatch with a 64 KiB budget, so pieces of one message land in
  // different xterm writes (the review's case), then a drop + reset between
  // the halves of a character.
  const u8Lines = [];
  let u8Size = 0;
  for (let i = 0; u8Size < 200 << 10; i++) {
    const s = `U${String(i).padStart(5, '0')} 中文输出🙂测试😀混排·终端批次✅校验${'汉'.repeat(i % 5)}`;
    u8Lines.push(s);
    u8Size += Buffer.byteLength(s) + 2;
  }
  let u8 = null, u8Cuts = null;
  for (let pad = 0; pad < 64 && !u8; pad++) {
    const b = Buffer.from('p'.repeat(pad) + '\r\n' + u8Lines.map((l) => l + '\r\n').join(''), 'utf8');
    const cuts = [];
    for (let at = 64 << 10; at < b.length; at += 64 << 10) cuts.push(at);
    if (cuts.every((at) => (b[at] & 0xc0) === 0x80)) { u8 = b; u8Cuts = cuts; }
  }
  ok(u8 && u8.length >= 200 << 10 && u8Cuts.length >= 3, `负载 ${u8?.length} 字节，${u8Cuts?.length} 个 64 KiB 切点都落在多字节字符中间`);
  // The line a cut falls in, to search for it.
  const u8Straddle = u8Cuts.map((at) => u8.subarray(u8.lastIndexOf(10, at) + 1, u8.indexOf(13, at)).toString('utf8'));
  // Logical lines of a pane's buffer (wrapped rows joined).
  const u8Read = (id) => ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(id)}).term.buffer.active; const out = []; for (let i = 0; i < b.length; i++) { const l = b.getLine(i); const s = l?.translateToString(true) || ''; if (l?.isWrapped && out.length) out[out.length - 1] += s; else out.push(s); } return out; })()`);
  const u8Check = async (id, label) => {
    const lines = await u8Read(id);
    const got = lines.filter((l) => /^U\d{5} /.test(l));
    const bad = got.findIndex((l, i) => l !== u8Lines[i]);
    console.log(`    ${label}：${got.length}/${u8Lines.length} 行，U+FFFD ${lines.filter((l) => l.includes('�')).length} 行${bad >= 0 ? `，第 ${bad} 行不一致：${JSON.stringify(got[bad])} ≠ ${JSON.stringify(u8Lines[bad])}` : ''}`);
    ok(got.length === u8Lines.length && bad < 0 && !lines.some((l) => l.includes('�')), `${label}：缓冲区逐行逐字一致，没有 U+FFFD`);
  };
  const u8Search = async (id, label) => {
    const r = await ev(`(() => { const s = __loom.term.paneOf(${JSON.stringify(id)}).searchAddon; return { hit: ${JSON.stringify(u8Straddle)}.map((q) => s.findNext(q, { caseSensitive: true })), miss: s.findNext('U99999 不存在的行', { caseSensitive: true }) }; })()`);
    ok(r.hit.every(Boolean) && r.miss === false, `${label}：搜索跨切点的整行都能找到（${r.hit.filter(Boolean).length}/${r.hit.length}），不存在的行找不到`);
  };
  const u8Settle = (id) => ev(`(async () => {
    for (let i = 0; i < 400 && __loom.term.termBatchStats().queued; i++) await new Promise((r) => setTimeout(r, 25));
    await new Promise((r) => __loom.term.paneOf(${JSON.stringify(id)}).term.write('', r));
    return __loom.term.termBatchStats().queued;
  })()`);
  const u8Record = (id) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const rec = window.__u8rec = { sizes: [], ends: [] }; const orig = p.writeStream.bind(p); p.writeStream = (b, cb) => { rec.sizes.push(b.length); rec.ends.push(b.length ? b[b.length - 1] : -1); return orig(b, cb); }; window.__u8undo = () => { p.writeStream = orig; }; })()`);
  // Clear the earlier steps' lines so 200 KB fits the 5,000-row scrollback.
  for (const id of [first, second]) { await u8Settle(id); await ev(`__loom.term.paneOf(${JSON.stringify(id)}).term.clear()`); }

  // (a) first is the pane on screen after 6c.
  await u8Record(first);
  await apiPost(`/__mock/terminals/${first}/output`, { data: u8.toString('utf8') });
  await until(`window.__u8rec.sizes.reduce((s, n) => s + n, 0) >= ${u8.length}`, '可见窗格收齐 200 KB', 15000);
  await u8Settle(first);
  const recA = await ev('(() => { const r = window.__u8rec; window.__u8undo(); return r; })()');
  console.log(`    (a) 可见窗格：${recA.sizes.length} 次 xterm 写入（${recA.sizes.join('/')} 字节），${recA.ends.filter((x) => x >= 0x80).length} 次在多字节字符中间结束`);
  ok(recA.sizes.length >= 4 && recA.ends.slice(0, -1).filter((x) => x >= 0x80).length >= 3, '(a) 切点确实分成了多次 xterm 写入，且写入结束在字符中间');
  await u8Check(first, '(a) 可见窗格');
  await u8Search(first, '(a) 可见窗格');

  // (b) second is in the background tab.
  await u8Record(second);
  await apiPost(`/__mock/terminals/${second}/output`, { data: u8.toString('utf8') });
  await until(`window.__u8rec.sizes.reduce((s, n) => s + n, 0) >= ${u8.length}`, '后台窗格收齐 200 KB', 15000);
  await u8Settle(second);
  const recB = await ev('(() => { const r = window.__u8rec; window.__u8undo(); return r; })()');
  console.log(`    (b) 后台窗格：${recB.sizes.length} 次 xterm 写入（${recB.sizes.join('/')} 字节）`);
  await u8Check(second, '(b) 后台窗格');

  // (c) The review's case: a 64 KiB budget, so one message's pieces go to
  // xterm in separate writes. Same TermBatch class, into first's xterm.
  await ev(`__loom.term.paneOf(${JSON.stringify(first)}).term.clear()`);
  const recC = await ev(`(async () => {
    const { TermBatch } = await import('/js/termbatch.js');
    const t = __loom.term.paneOf(${JSON.stringify(first)}).term;
    const frames = [], sizes = [], ends = [];
    const schedule = (fn) => { frames.push(fn); return fn; };
    const cancel = (fn) => { const at = frames.indexOf(fn); if (at >= 0) frames.splice(at, 1); };
    const owner = { isOnScreen: () => false, writeStream: (b, cb) => { sizes.push(b.length); ends.push(b[b.length - 1]); t.write(b, cb); }, writeOp: (fn, cb) => t.write('', () => { fn(); cb?.(); }) };
    const batch = new TermBatch({ schedule, cancel, scheduleHidden: schedule, cancelHidden: cancel, hiddenGapMs: 0, frameBytes: 64 << 10, chunk: 64 << 10, forceBytes: 1 << 30 });
    try {
      const b = Uint8Array.from(atob(${JSON.stringify(u8.toString('base64'))}), (c) => c.charCodeAt(0));
      let done = false;
      batch.push(owner, b, () => { done = true; });
      for (let i = 0; i < 50 && batch.pending; i++) { frames.splice(0).forEach((fn) => fn()); await new Promise((r) => setTimeout(r, 0)); }
      for (let i = 0; i < 200 && !done; i++) await new Promise((r) => setTimeout(r, 25));
      return { sizes, ends, done };
    } finally { batch.drop(owner); }
  })()`);
  console.log(`    (c) 64 KiB 预算：${recC.sizes.length} 次 xterm 写入（${recC.sizes.join('/')} 字节），${recC.ends.filter((x) => x >= 0x80).length} 次在多字节字符中间结束`);
  ok(recC.done && recC.sizes.length >= 4 && recC.sizes.every((n) => n <= 64 << 10) && recC.ends.slice(0, -1).filter((x) => x >= 0x80).length >= 3, '(c) 一条消息被预算拆成多次 xterm 写入，写入结束在字符中间');
  await u8Check(first, '(c) 拆批写入');
  await u8Search(first, '(c) 拆批写入');
  const afterReset = await ev(`(async () => {
    const { TermBatch } = await import('/js/termbatch.js');
    const t = __loom.term.paneOf(${JSON.stringify(first)}).term;
    const frames = [];
    const schedule = (fn) => { frames.push(fn); return fn; };
    const cancel = (fn) => { const at = frames.indexOf(fn); if (at >= 0) frames.splice(at, 1); };
    const owner = { isOnScreen: () => false, writeStream: (b, cb) => t.write(b, cb), writeOp: (fn, cb) => t.write('', () => { fn(); cb?.(); }) };
    const batch = new TermBatch({ schedule, cancel, scheduleHidden: schedule, cancelHidden: cancel, hiddenGapMs: 0, frameBytes: 8, chunk: 8, forceBytes: 1 << 30 });
    try {
      batch.push(owner, new TextEncoder().encode('前半中尾\\r\\n')); // the first 8-byte write ends inside '中' (0xe4 0xb8)
      // A drop + reset between the two halves of a character: the reset screen
      // must start with the next stream's bytes, not with the stale half.
      frames.splice(0).forEach((fn) => fn());
      await new Promise((r) => t.write('', r)); // the first half is parsed
      batch.drop(owner); // the reset path: TermFlow.io.reset drops, then term.reset()
      t.reset();
      batch.push(owner, new TextEncoder().encode('重置后 RESET-OK 🙂\\r\\n'));
      for (let i = 0; i < 20 && batch.pending; i++) frames.splice(0).forEach((fn) => fn());
      await new Promise((r) => t.write('', r));
      return t.buffer.active.getLine(0).translateToString(true);
    } finally { batch.drop(owner); }
  })()`);
  console.log(`    (c) 字符中间 drop + reset 后第一行：${JSON.stringify(afterReset)}`);
  ok(afterReset === '重置后 RESET-OK 🙂', '(c) reset 之后的第一行完整，没有残留半个字符或 U+FFFD');

  console.log('6b. 侧栏重绘落在终端聚焦请求与它的动画帧之间：焦点仍然落到终端');
  // A click on an Agent row requests the terminal's focus for the next frame,
  // which only runs if nobody else took focus since. A debounced sidebar redraw
  // that lands in between used to focus a new row and cancel it.
  await ev(`document.querySelector('.sb-tree .t-row')?.focus()`);
  ok(await ev(`!!document.activeElement?.closest('.sb-tree')`), '焦点在侧栏的行上');
  await ev(`(() => { __loom.term.focusTerminal(${JSON.stringify(first)}); __loom.sidebar.render(); })()`);
  await until(`document.activeElement?.closest('[data-pane]')?.dataset.pane === ${JSON.stringify('terminal:' + first)}`, '焦点落到被请求的终端', 3000);
  ok(true, '重绘之后焦点仍落到被请求的终端');

  console.log('7. 性能诊断：命令采样 20 s，Argo 存成私有文件，结果对话框列出结论和关键数字（FT155-01）');
  const hasCmd = await ev(`window.loom.command('perfDiag')`);
  ok(hasCmd === true, '命令「性能诊断」已注册并被页面处理');
  await until(`!!document.querySelector('.toasts .toast')?.textContent.includes('开始采样 20 秒')`, '开始提示');
  await sleep(500);
  await ev(`(() => { for (let i = 0; i < 12; i++) __loom.bus.emit('agents'); })()`); // something to count while sampling
  const file = await until(`document.querySelector('.dialog .perf-result [data-perf-path]')?.dataset.perfPath`, '采样结束弹出结果对话框', 40000);
  ok(await ev(`document.querySelector('.dialog h2')?.textContent`) === '性能诊断结果', '对话框标题「性能诊断结果」');
  ok(!(await ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.startsWith('性能诊断已保存：'))`)), '不再只给一条带路径的提示');
  const diagDir = path.join(fs.realpathSync(home), '.local', 'state', 'loom', 'diag');
  ok(path.dirname(file) === diagDir && /^perf-\d{8}-?\d{6}\.json$/.test(path.basename(file)), `文件在私有目录 diag 下：${path.basename(file)}`);
  ok((fs.statSync(file).mode & 0o777) === 0o600 && (fs.statSync(diagDir).mode & 0o777) === 0o700, '文件 0600、目录 0700');
  const shown = await ev(`document.querySelector('.dialog .perf-result').innerText`);
  ok(shown.includes('这 20 秒里没发现明显问题') && shown.includes('定时器迟到 p95 / 最大') && shown.includes('终端'), '没有发现项时写明「没发现明显问题」，并列出关键数字');
  const stored = fs.readFileSync(file, 'utf8');
  await ev(`window.__copied = null; navigator.clipboard.writeText = async (t) => { window.__copied = t; };
    window.__saved = null; const create = URL.createObjectURL; URL.createObjectURL = function (b) { b.text().then((t) => { window.__saved = { ...(window.__saved || {}), text: t }; }); return create.call(URL, b); };
    const click = HTMLAnchorElement.prototype.click; HTMLAnchorElement.prototype.click = function () { if (this.download) { window.__saved = { ...(window.__saved || {}), name: this.download }; return; } return click.call(this); };`);
  await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '复制报告').click()`);
  ok(await until(`window.__copied`, '复制报告') === stored, '「复制报告」复制的就是 Argo 存下的整份文件');
  fs.rmSync(file); // gone on the dev machine after the dialog opened (pruned): the report in hand is still saved
  await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '保存到本地').click()`);
  const saved = await until(`window.__saved?.name && window.__saved?.text && window.__saved`, '保存到本地');
  ok(saved.name === path.basename(file) && saved.text === stored, `「保存到本地」以同名文件交给浏览器 / Mac 壳的下载（${saved.name}），内容与存档一致`);
  fs.writeFileSync(file, stored, { mode: 0o600 });
  await ev(`[...document.querySelectorAll('.dialog .btn')].find((b) => b.textContent === '关闭').click()`);
  await until(`!document.querySelector('.dialog .perf-result')`, '关闭对话框');
  const rep = JSON.parse(fs.readFileSync(file, 'utf8')).client;
  console.log(`    定时器迟到 p50/p95/max ${rep.mainThread.timers.lateness.p50}/${rep.mainThread.timers.lateness.p95}/${rep.mainThread.timers.lateness.max} ms；rAF ${rep.mainThread.frames.count} 帧；壳探测 ${rep.mainThread.nativeRtt.answered}/${rep.mainThread.nativeRtt.sent}；DOM ${rep.dom.nodes} 个节点`);
  ok(rep.durationMs >= 19900 && rep.durationMs < 23000, `采样时长 ≈ 20 s（${rep.durationMs} ms）`);
  ok(rep.mainThread.timers.lateness.n > 500 && rep.mainThread.frames.count > 100, '主线程探针采到了足够多的样本');
  ok(rep.mainThread.nativeRtt.sent >= 9 && rep.mainThread.nativeRtt.answered === rep.mainThread.nativeRtt.sent, `壳的每次探测都有回复（${rep.mainThread.nativeRtt.answered}/${rep.mainThread.nativeRtt.sent}）`);
  ok(rep.counters.delta['event.agents'] >= 12, `计数器增量落进报告（event.agents +${rep.counters.delta['event.agents']}）`);
  ok(rep.layout.inner.w === 1440 && rep.layout.native.webView.w === 1440 && rep.findings.length === 0, '页面尺寸与壳报告的 WKWebView 尺寸一致，没有发现项');
  ok(rep.panes.some((x) => x.kind === 'terminal') && rep.dom.nodes > 100 && Array.isArray(rep.panes), '报告带有窗格与 DOM 规模');

  console.log('    壳报告更大的 WKWebView（放大不铺满的情形）和壳不回应：报告点名');
  await ev(`window.__nativeWebView = { w: 1512, h: 872 }`);
  const wide = await ev(`__loom.perfdiag.sample({ ms: 1200 })`);
  ok(wide.findings.some((x) => x.includes('1440×') && x.includes('1512×872')), '页面 1440 宽而 WKWebView 1512 宽：报告写明页面没有跟上窗口尺寸');
  console.log('    壳报告某个浏览器标签的页面缩放不是 100%（U148：页面按窗格宽度自适应）：报告点名并写明原因');
  await ev(`window.__nativeViews = [{ tab: 'tab-g1', pageZoom: 0.67, magnification: 1, mode: 'adaptive', fitMin: 1250, w: 815, h: 912, shown: true }, { tab: 'tab-g2', pageZoom: 1, magnification: 1, mode: 'adaptive', w: 800, h: 600, shown: false }]`);
  const zoomed = await ev(`__loom.perfdiag.sample({ ms: 1200 })`);
  ok(zoomed.findings.some((x) => x.includes('tab-g1') && x.includes('67%') && x.includes('页面最小宽度约 1250 px') && !x.includes('不是自适应')) && !zoomed.findings.some((x) => x.includes('tab-g2')),
    '67% 的标签被点名并写明页面最小宽度、100% 的标签没有');
  ok(zoomed.layout.native.browserViews.length === 2 && zoomed.layout.native.browserViews[0].pageZoom === 0.67 && zoomed.layout.native.browserViews[0].fitMin === 1250, '报告里带着每个浏览器标签的 pageZoom / magnification / 模式 / 页面最小宽度');
  await ev(`window.__nativeViews = [{ tab: 'tab-g1', pageZoom: 1, magnification: 1.35, mode: 'adaptive', w: 815, h: 912, shown: true }]`);
  const pinched = await ev(`__loom.perfdiag.sample({ ms: 1200 })`);
  ok(pinched.findings.some((x) => x.includes('tab-g1') && x.includes('135%') && x.includes('触控板捏合/智能缩放') && !x.includes('不是自适应')), '捏合是用户的缩放：写清自适应暂停，不标成自适应产生不了的级别');
  await ev(`window.__nativeViews = [{ tab: 'tab-g1', pageZoom: 1, magnification: 1, mode: 'adaptive', w: 815, h: 912, shown: true }]`);
  const actual = await ev(`__loom.perfdiag.sample({ ms: 1200 })`);
  ok(!actual.findings.some((x) => x.includes('页面缩放')), '都在 100%：没有缩放相关的 finding');
  await ev(`window.__nativeViews = undefined`);
  await ev(`window.__nativeWebView = null; window.__shellSilent = true`);
  const mute = await ev(`__loom.perfdiag.sample({ ms: 1200 })`);
  ok(mute.mainThread.nativeRtt.answered === 0 && mute.findings.some((x) => x.includes('只回了 0 次')), '壳不回应：报告点名壳的主线程或通道被占满');
  await ev(`window.__shellSilent = false`);

  console.log('    结果对话框列出发现项；Argo 存失败时只提示错误、不弹对话框，重试成功');
  await ev(`window.__nativeWebView = { w: 1512, h: 872 }`);
  await ev(`(() => { const f = window.fetch; window.__failPerf = 1; window.fetch = function (u, o) { if (String(u).includes('/api/diag/perf') && window.__failPerf-- > 0) return Promise.resolve(new Response('{"error":"磁盘已满"}', { status: 500, headers: { 'Content-Type': 'application/json' } })); return f.call(this, u, o); }; })()`);
  await ev(`__loom.perfdiag.run({ ms: 1200 })`);
  ok(await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.startsWith('性能诊断失败'))`, '保存失败提示') && !(await ev(`!!document.querySelector('.dialog .perf-result')`)), '保存失败：错误提示，没有结果对话框');
  await ev(`__loom.perfdiag.run({ ms: 1200 })`);
  const listed = await until(`[...document.querySelectorAll('.dialog .perf-result li')].map((li) => li.textContent).join('\\n')`, '重试后弹出结果对话框');
  ok(listed.includes('1440×') && listed.includes('1512×872'), '对话框逐条列出报告里的发现项');
  await shot('perf-result');
  await ev(`document.querySelector('.dialog [aria-label="关闭"]').click(); window.__nativeWebView = null`);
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
  console.log(failed || realErrors.length ? 'E2E（mac-perf）失败' : `E2E（mac-perf）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
