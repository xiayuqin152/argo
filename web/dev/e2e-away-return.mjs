#!/usr/bin/env node
// FT5-01 「离开一阵再回来」 against web/dev/mock.mjs in a private HOME and
// headless Chromium:
//   - focus moving into an iframe (the editor) is not leaving: a return from
//     it shows nothing, even with Agent changes and the clock 30 min later;
//   - after a 72-minute blur the sidebar top says 「离开 1 小时 12 分：1 个做完
//     · 1 个出错 · 1 个等你」, leaving out an Agent that already waited before;
//   - a part opens the overview with only those cards; 「显示全部」 lifts it;
//   - after a hidden page returns, the next key typed into an Agent terminal
//     removes the line.
// FT23-01 「我先走了」, first as a plain browser (no keep-awake choice), then
// with the Mac shell's bridge simulated (window.webkit + shell caps):
//   - the status bar's connection menu and window.loom.command open the
//     confirm; choices default on, working Agents are pre-selected;
//   - an Agent that finishes and one that is deleted while the confirm is open:
//     the finished one gets the note at once, the deleted one is reported;
//   - {type:"leave"} reaches the socket, no presence while away, a reload
//     keeps the departure and says leave again, the shell gets away on/off;
//   - a key typed into an Agent terminal is the return and leaves the summary
//     (from the departure) on screen; the shell's relayed away needs no
//     confirm and its return is not posted back; choices are remembered;
//   - BG41-01: another host served from the same tunnel port (same origin,
//     same localStorage) neither leaves nor sees host A's choices.
// The page clock is shifted with a Date.now offset; leaving is simulated by
// overriding document.hasFocus / visibilityState and firing the real events
// (headless Chromium has no window to blur). The iframe case uses real focus.
//
//   node web/dev/e2e-away-return.mjs [--shots DIR]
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
const SHOTS = opt('--shots') || '';
const W = 1280, H = 800;
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-away-return-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  if (window !== window.top) return;
  const now = Date.now.bind(Date);
  window.__skew = 0; window.__away = false; window.__hidden = false;
  Date.now = () => now() + window.__skew;
  // The summary's 60 s timer, shortened only while a step asks for it.
  const st = window.setTimeout;
  window.setTimeout = (fn, ms, ...rest) => st(fn, ms === 60000 && window.__fast60 ? 300 : ms, ...rest);
  const hasFocus = Document.prototype.hasFocus;
  document.hasFocus = () => !window.__away && hasFocus.call(document);
  const vis = Object.getOwnPropertyDescriptor(Document.prototype, 'visibilityState');
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => (window.__hidden ? 'hidden' : vis.get.call(document)) });
  if (sessionStorage.getItem('e2e-shell')) {
    window.__posts = [];
    window.loom = { shell: { build: 1300, caps: ['agent.notify', 'away'] } };
    window.loomNative = { hostID: sessionStorage.getItem('e2e-host') || 'host-a' };
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } };
  }
})()` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
// The bridge now stamps every shell post with the active hostID (routing
// envelope). The Mac-shell away checks compare the away payload and verify the
// stamp separately instead of baking the envelope into the business assertion.
const awaySent = () => ev(`window.__posts.filter((m) => m.type === 'away').map((m) => { const { hostID, ...biz } = m; return biz; })`);
const awayHosts = () => ev(`window.__posts.filter((m) => m.type === 'away').map((m) => m.hostID)`);
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(60);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
const MIN = 60000;
const tip = `document.querySelector('.sb-away')`;
const tipText = `(${tip}.hidden ? '' : ${tip}.textContent)`;
const card = (run) => `[...__loom.app.agentsByWs.values()].flat().find((a) => a.run === ${JSON.stringify(run)})`;
async function setState(run, state) {
  await apiPost(`/__mock/agents/${run}/state`, { state });
  await until(`${card(run)}?.state === ${JSON.stringify(state)}`, `${run} → ${state}`);
}
const leave = (how) => ev(how === 'hidden'
  ? `window.__hidden = true; document.dispatchEvent(new Event('visibilitychange'))`
  : `window.__away = true; window.dispatchEvent(new Event('blur'))`);
const back = (how, skew) => ev(`window.__skew = ${skew}; ` + (how === 'hidden'
  ? `window.__hidden = false; document.dispatchEvent(new Event('visibilitychange'))`
  : `window.__away = false; window.dispatchEvent(new Event('focus'))`));

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'away', [roots.web], { focus: [roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  ok(await ev(`document.hasFocus() && document.visibilityState === 'visible'`), '起始：页面可见且有焦点');
  const runs = [], terms = [];
  for (let i = 0; i < 4; i++) {
    const id = await ev(`(async () => (await __loom.term.newAgent('claude', ${JSON.stringify(roots.web)}))?.id)()`);
    terms.push(id);
    runs.push((await apiGet(`/api/terminals/${id}`)).agent.run);
  }
  const [already, finishes, fails, asks] = runs;
  await setState(already, 'waiting');
  for (const r of [finishes, fails, asks]) await setState(r, 'working');

  console.log('焦点进入 iframe（编辑器）不算离开');
  await ev(`(() => { const f = document.createElement('iframe'); f.id = 'e2e-frame'; f.srcdoc = '<input id=x>'; document.body.append(f); })()`);
  await until(`document.querySelector('#e2e-frame').contentDocument?.querySelector('#x')`, 'iframe 加载');
  await ev(`(() => { window.__blurs = 0; window.addEventListener('blur', () => window.__blurs++); const f = document.querySelector('#e2e-frame'); f.contentWindow.focus(); f.contentDocument.querySelector('#x').focus(); })()`);
  await until(`window.__blurs > 0`, 'iframe 取得焦点时窗口收到 blur');
  await setState(finishes, 'done');
  await ev(`window.__skew = ${30 * MIN}; document.querySelector('#e2e-frame').remove(); window.focus(); window.dispatchEvent(new Event('focus'))`);
  await sleep(500);
  ok(await ev(tipText) === '', '从 iframe 回来（时钟 +30 分）不出现摘要');
  await setState(finishes, 'working');

  console.log('失焦 72 分钟后回来');
  await ev(`window.__skew = 0`);
  await leave('blur');
  await setState(finishes, 'done');
  await setState(fails, 'error');
  await setState(asks, 'waiting');
  ok(await ev(tipText) === '', '离开期间不出现');
  await back('blur', 72 * MIN);
  await until(tipText, '回来后出现摘要');
  ok(await ev(tipText) === '离开 1 小时 12 分：1 个做完·1 个出错·1 个等你', `摘要：「${await ev(tipText)}」（离开前就在等的不算）`);
  ok(await ev(`${tip}.previousElementSibling?.classList.contains('sb-head') && ${tip}.nextElementSibling?.classList.contains('sb-tree')`), '位置：项目标题下、项目树上（A2 侧栏布局）');
  ok(await ev(`(() => { const r = ${tip}.getBoundingClientRect(), x = ${tip}.querySelector('.sb-away-close').getBoundingClientRect(), segs = [...${tip}.querySelectorAll('.sb-away-seg')].map((b) => b.getBoundingClientRect());
    return r.height <= 50 && x.right <= r.right && x.width > 0 && segs.every((b) => b.right <= x.left + 1 && b.width > 0); })()`), '280 px 侧栏里最多两行，各段和 × 都完整可见');
  await shot('away-tip');
  await ev(`window.__seg = ${tip}.querySelector('.sb-away-seg'); __loom.bus.emit('agents')`);
  await sleep(200);
  ok(await ev(`window.__seg.isConnected`), 'Agent 事件计数不变时不重建（不重复播报、不闪）');

  console.log('点「1 个等你」：总览只显示这张卡片');
  await ev(`${tip}.querySelector('.sb-away-seg[data-kind="waiting"]').click()`);
  await until(`!document.querySelector('#overview').hidden && document.querySelectorAll('.ov-card').length > 0`, '总览打开');
  const shown = await ev(`[...document.querySelectorAll('.ov-card')].map((c) => c.dataset.run)`);
  ok(JSON.stringify(shown) === JSON.stringify([asks]), `只有离开后开始等你的 Agent：${shown.join(',')}`);
  ok((await ev(`document.querySelector('.ov-away')?.textContent`)).startsWith('离开后等你回答的'), '总览标题行标出「离开后等你回答的」');
  ok(await ev(tipText) === '', '点了以后摘要收起');
  await shot('overview-filtered');
  await ev(`document.querySelector('.ov-away-clear').click()`);
  await until(`document.querySelectorAll('.ov-card').length === 4 && !document.querySelector('.ov-away')`, '「显示全部」后 4 张卡片');
  ok(true, '「显示全部」恢复所有 Agent');
  await ev(`(async () => (await import('/js/overview.js')).closeOverview())()`);

  console.log('页面隐藏 25 分钟后回来，在 Agent 终端里打字收起');
  await setState(finishes, 'working');
  await ev(`window.__skew = 0`); // the cards carry the mock's real clock
  await leave('hidden');
  await setState(finishes, 'error');
  await back('hidden', 25 * MIN);
  await until(tipText, '回来后出现摘要');
  ok(await ev(tipText) === '离开 25 分钟：1 个出错', `摘要：「${await ev(tipText)}」`);
  await ev(`(() => { const i = document.querySelector('.sb-search input'); i.focus(); })()`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'b', code: 'KeyB', text: 'b', windowsVirtualKeyCode: 66 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'b', code: 'KeyB', windowsVirtualKeyCode: 66 });
  await ev(`(() => { const i = document.querySelector('.sb-search input'); i.value = ''; i.dispatchEvent(new Event('input')); })()`);
  ok(await ev(tipText) === '离开 25 分钟：1 个出错', '在侧栏筛选框里打字不算操作 Agent');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(terms[1])})`);
  await until(`document.activeElement?.closest('.pane-term')?.dataset.term === ${JSON.stringify(terms[1])}`, 'Agent 终端取得焦点');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'a', code: 'KeyA', text: 'a', windowsVirtualKeyCode: 65 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'a', code: 'KeyA', windowsVirtualKeyCode: 65 });
  await until(`${tip}.hidden`, '打字后收起');
  ok(true, '向 Agent 打字后摘要收起');

  // One more absence per remaining exit; `run` changes while away.
  async function round(run, state, how = 'blur') {
    await setState(run, 'working');
    await ev(`window.__skew = 0`);
    await leave(how);
    await setState(run, state);
    await back(how, 30 * MIN);
    await until(tipText, '回来后出现摘要');
  }
  console.log('其余收起方式：×、点 Agent 行、60 秒');
  await round(finishes, 'done');
  await ev(`${tip}.querySelector('.sb-away-close').click()`);
  ok(await ev(`${tip}.hidden`), '点 × 收起');
  await round(finishes, 'done');
  await sleep(1100); // past the window-activation click
  const row = await ev(`(() => { const b = document.querySelector('.t-row[data-kind="agent"]').getBoundingClientRect(); return { x: b.left + 60, y: b.top + b.height / 2 }; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: row.x, y: row.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: row.x, y: row.y, button: 'left', clickCount: 1 });
  await until(`${tip}.hidden`, '点 Agent 行后收起');
  ok(true, '点侧栏 Agent 行收起');
  await ev(`window.__fast60 = true`);
  await round(finishes, 'done');
  await until(`${tip}.hidden`, '60 秒（测试里缩短）后收起', 5000);
  await ev(`window.__fast60 = false`);
  ok(true, '到时自动收起');

  console.log('打开总览前后状态又变了');
  await round(fails, 'error');
  await ev(`${tip}.querySelector('.sb-away-seg[data-kind="error"]').click()`);
  await until(`[...document.querySelectorAll('.ov-card')].map((c) => c.dataset.run).join() === ${JSON.stringify(fails)}`, '总览只显示出错的 Agent');
  await setState(fails, 'working');
  await until(`document.querySelector('#overview .ov-empty h3')?.textContent === '没有符合的 Agent'`, '状态变了以后总览更新');
  ok(await ev(`!!document.querySelector('.ov-away-clear')`), '它回到运行中后总览显示「没有符合的 Agent」，「显示全部」仍在');
  await shot('overview-empty');

  // ---------------- FT23-01 「我先走了」 ----------------
  const NOTE = '我不在，按你的建议继续；遇到对外写操作或权限确认就停下等我。';
  const dialog = `document.querySelector('#overlays .dialog, .dialog')`;
  const opts = `[...${dialog}.querySelectorAll('.leave-opt input')]`;
  const picks = `[...${dialog}.querySelectorAll('.leave-agent input')]`;
  const leaveItem = `document.querySelector('#statusbar .sb-item.leave')`;
  const presence = () => apiGet('/__mock/presence');
  const button = (label) => ev(`[...${dialog}.querySelectorAll('footer .btn')].find((b) => b.textContent === ${JSON.stringify(label)}).click()`);
  async function key(k = 'x') {
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: k, code: 'Key' + k.toUpperCase(), text: k, windowsVirtualKeyCode: k.toUpperCase().charCodeAt(0) });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code: 'Key' + k.toUpperCase(), windowsVirtualKeyCode: k.toUpperCase().charCodeAt(0) });
  }

  console.log('我先走了：普通浏览器里没有「不睡」这一项');
  await ev(`window.__skew = 0`);
  await ev(`window.loom.command('leaveNow')`);
  await until(`${dialog}?.querySelector('.leave-form')`, '确认框打开');
  ok(await ev(`${opts}.length`) === 2, '浏览器里只有通知和交代两项（没有 Mac 唤醒）');
  await button('取消');
  await until(`!${dialog}`, '取消关闭');
  ok(!(await ev(leaveItem)), '取消后不进入离开状态');
  // Outside the shell the host is the dev machine's name from /api/health,
  // known only after boot: a reload still restores the departure.
  await ev(`window.loom.command('leaveNow')`);
  await until(`${dialog}?.querySelector('.leave-form')`, '确认框打开');
  await ev(`${opts}[1].click()`); // no note: keep the Agents' queues for later steps
  await button('我先走了');
  await until(leaveItem, '浏览器里离开中');
  ok(await ev(`!!localStorage.getItem('loom.leave.active:mock-devbox')`), '浏览器里按 /api/health 的主机名存');
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && !!${leaveItem}`, '浏览器刷新后仍是离开中', 30000);
  await sleep(1600);
  await key('x');
  await until(`!${leaveItem}`, '浏览器里回来');
  await ev(`${tip}.querySelector('.sb-away-close')?.click()`);

  console.log('我先走了：Mac 壳');
  await ev(`sessionStorage.setItem('e2e-shell', '1')`);
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && !!window.__posts`, '页面（Mac 壳桥）就绪', 30000);
  const gone = await ev(`(async () => (await __loom.term.newAgent('claude', ${JSON.stringify(roots.web)}))?.id)()`);
  const goneRun = (await apiGet(`/api/terminals/${gone}`)).agent.run;
  for (const r of [finishes, fails, goneRun]) await setState(r, 'working');
  await setState(asks, 'done');
  await ev(`window.__skew = 0`);
  await until(`!!document.querySelector('#statusbar [data-key="conn"]')`, '状态栏「已连接」是按钮');
  await ev(`document.querySelector('#statusbar [data-key="conn"]').click()`);
  await until(`[...document.querySelectorAll('.menu button')].some((b) => b.textContent.includes('我先走了'))`, '连接菜单里有「我先走了…」');
  await ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('我先走了')).click()`);
  await until(`${dialog}?.querySelector('.leave-form')`, '确认框打开');
  ok(await ev(`${opts}.length === 3 && ${opts}.every((i) => i.checked)`), '三项都在，默认都勾上');
  ok(await ev(`${dialog}.querySelector('.leave-text').value`) === NOTE, '交代是默认文字');
  const chosen = await ev(`${picks}.filter((i) => i.checked).map((i) => i.value).sort()`);
  ok(JSON.stringify(chosen) === JSON.stringify([finishes, fails, goneRun].sort()), '默认只选在跑的 Agent');
  ok(await ev(`${picks}.length`) === 5, '列出这台开发机的全部 Agent');
  await shot('leave-confirm');
  // While the confirm is open: one finishes, one is deleted.
  await setState(finishes, 'done');
  await apiPost(`/api/terminals/${gone}`, {}, 'DELETE');
  const before = (await presence()).length;
  await button('我先走了');
  await until(leaveItem, '状态栏显示「离开中 · 回来」');
  ok(await ev(`${leaveItem}.textContent`) === '离开中 · 回来', '状态栏：离开中 · 回来');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('没排上'))`, '交代结果提示');
  const toastText = await ev(`[...document.querySelectorAll('.toast')].map((t) => t.textContent).find((t) => t.includes('没排上'))`);
  ok(toastText.startsWith('已给 2 个 Agent 排好交代；1 个没排上：'), `提示：${toastText}`);
  const q = await apiGet(`/api/agents/${fails}/queue`);
  ok(q.items.length === 1 && q.items[0].text === NOTE && q.items[0].source === 'away' && q.items[0].submit, '在跑的 Agent：交代排在队列里，带 Enter');
  ok((await apiGet(`/__mock/terminals/${terms[1]}/input-log`)).data.includes(NOTE) && (await apiGet(`/api/agents/${finishes}/queue`)).items.length === 0, '确认前做完的 Agent：交代直接送达');
  ok((await apiGet(`/__mock/terminals/${terms[2]}/input-log`)).data.includes(NOTE) === false, '还在跑的不会提前写进终端');
  const after = await presence();
  ok(after.slice(before).includes('leave'), '页面发出 {type:"leave"}');
  ok(JSON.stringify(await awaySent()) === JSON.stringify([{ type: 'away', on: true, notify: true, keepAwake: true }]), '告诉 Mac 壳：离开 + 本机不睡');
  ok(JSON.stringify(await awayHosts()) === JSON.stringify(['host-a']), 'away 请求按当前壳主机 host-a 路由');
  await setState(fails, 'done');
  await until(`(async () => (await fetch('/api/agents/${fails}/queue', { headers: { Authorization: 'Bearer ${info.token}' } }).then((r) => r.json())).items.length === 0)()`, '这一轮结束后交代送达');
  ok((await apiGet(`/__mock/terminals/${terms[2]}/input-log`)).data.includes(NOTE), '这一轮结束后才送达');
  await setState(asks, 'error'); // happens while away
  await sleep(1700); // past the grace; nothing typed
  const quiet = (await presence()).length;
  // 31 s on the page clock: past the 30 s presence throttle, still inside the
  // 60 s after the confirming click, so only the hold keeps presence quiet.
  await ev(`window.__skew = 31000; window.dispatchEvent(new Event('focus'))`);
  await sleep(300);
  ok((await presence()).length === quiet, '离开中窗口回到前台也不报在场');
  ok(!!(await ev(leaveItem)), '只是回到前台不算回来');
  await ev(`window.__skew = 0`);
  await leave('blur');
  await setState(already, 'done');
  await back('blur', 30 * MIN);
  await sleep(300);
  ok(await ev(tipText) === '', '离开中失焦 30 分钟、其间有 Agent 做完，回到前台也不另出一条摘要');

  console.log('离开中刷新页面');
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && !!${leaveItem}`, '刷新后仍是离开中', 30000);
  await sleep(1700);
  ok((await presence()).slice(quiet).includes('leave'), '新连接再说一次 leave');

  console.log('在 Agent 终端里按键回来');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(terms[1])})`);
  await until(`document.activeElement?.closest('.pane-term')?.dataset.term === ${JSON.stringify(terms[1])}`, 'Agent 终端取得焦点');
  const backAt = (await presence()).length;
  await key('x');
  await until(`!${leaveItem}`, '按键后不再离开中');
  await until(tipText, '回来后出现摘要');
  // fails finished its turn after the note, already finished, asks failed:
  // all while away.
  ok(/^离开 (不到 1|\d+) 分钟：2 个做完·1 个出错$/.test(await ev(tipText)), `摘要从离开时刻算起：「${await ev(tipText)}」`);
  await sleep(300);
  ok(!(await ev(`${tip}.hidden`)), '回来的那一下按键不会把摘要关掉');
  ok((await presence()).slice(backAt).includes('present'), '回来后恢复报在场');
  ok(JSON.stringify((await awaySent()).at(-1)) === JSON.stringify({ type: 'away', on: false }), '告诉 Mac 壳回来了');
  await shot('leave-back');
  await ev(`${tip}.querySelector('.sb-away-close').click()`);

  console.log('别的窗口说「我先走了」（Mac 壳转发）');
  const posted = await ev(`window.__posts.length`);
  const relayAt = (await presence()).length;
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'away', on: true, notify: true } }))`);
  await until(leaveItem, '转发后进入离开中');
  ok(!(await ev(dialog)), '转发的离开不弹确认框');
  await sleep(300);
  ok((await presence()).slice(relayAt).includes('leave'), '转发的离开也发 leave');
  await ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'away', on: false } }))`);
  await until(`!${leaveItem}`, '转发的回来');
  ok(await ev(`window.__posts.length`) === posted, '转发来的离开和回来不再发回 Mac 壳');
  await until(tipText, '转发的回来也出现摘要');
  ok((await ev(tipText)).endsWith('没有 Agent 有新结果'), `没有变化时也说一声：「${await ev(tipText)}」`);

  console.log('记住上次的选择');
  await ev(`window.loom.command('leaveNow')`);
  await until(`${dialog}?.querySelector('.leave-form')`, '确认框打开');
  await ev(`(() => { const o = ${opts}; o[1].click(); o[2].click(); })()`);
  ok(await ev(`${dialog}.querySelector('.leave-text').disabled && ${picks}.every((i) => i.disabled)`), '不勾交代时文字和 Agent 列表不可编辑');
  await button('我先走了');
  await until(leaveItem, '离开中');
  ok(JSON.stringify((await awaySent()).at(-1)) === JSON.stringify({ type: 'away', on: true, notify: true, keepAwake: false }), '不勾「不睡」：告诉 Mac 壳 keepAwake false');
  ok((await awayHosts()).at(-1) === 'host-a', 'keepAwake=false 的 away 也按 host-a 路由');
  await sleep(1700);
  await ev(`document.querySelector('#statusbar .sb-item.leave').click()`);
  await until(`!${leaveItem}`, '点「回来」');
  await ev(`window.loom.command('leaveNow')`);
  await until(`${dialog}?.querySelector('.leave-form')`, '确认框打开');
  ok(JSON.stringify(await ev(`${opts}.map((i) => i.checked)`)) === JSON.stringify([true, false, false]), '再打开时按上次的选择');
  await button('我先走了');
  await until(leaveItem, '主机 A 离开中');

  console.log('BG41-01：同一隧道端口换成主机 B');
  const reload = async (host) => {
    await ev(`sessionStorage.setItem('e2e-host', ${JSON.stringify(host)})`);
    await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
    await until(`document.documentElement.dataset.ready === '1' && window.loomNative?.hostID === ${JSON.stringify(host)}`, `主机 ${host} 的页面就绪`, 30000);
    await sleep(1500);
  };
  const beforeB = (await presence()).length;
  await reload('host-b');
  ok(!(await ev(leaveItem)), '主机 B 不进入离开中');
  ok(!(await presence()).slice(beforeB).includes('leave'), '主机 B 的 Argo 没收到 leave');
  await ev(`window.loom.command('leaveNow')`);
  await until(`${dialog}?.querySelector('.leave-form')`, '主机 B 的确认框');
  ok(JSON.stringify(await ev(`${opts}.map((i) => i.checked)`)) === JSON.stringify([true, true, true]), '主机 B 用自己的默认选择，不是主机 A 上次的');
  await button('取消');
  await reload('host-a');
  ok(!!(await ev(leaveItem)), '回到主机 A：离开状态还在');
  await key('x');
  await until(`!${leaveItem}`, '主机 A 回来');

  ok(errors.length === 0, '没有页面错误' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('FAIL', e.message);
  if (errors.length) console.error(errors.join('\n'));
  await shot('failure').catch(() => {});
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
}
console.log(failed ? `E2E（away-return）失败（${checks.length} 项通过后）` : `E2E（away-return）通过（${checks.length} 项断言）`);
process.exit(failed ? 1 : 0);
