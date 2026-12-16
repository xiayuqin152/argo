#!/usr/bin/env node
// Navigation that happens later must not undo what the user did since.
//
// A workspace switch reads the terminal list (`loadWorkspaceTerminals`) and,
// when the answer arrives, redraws the current context. That redraw is a
// refresh, not a navigation, but it went through switchContext(), which closes
// the settings page "because the user navigated". So switching context and
// pressing ⌘, within the list read (a remote host: hundreds of ms) opened
// settings that closed themselves a moment later, and the deferred terminal
// focus of the same switch then pulled keyboard focus out of the settings page.
//
//   1. a slow terminal list arrives while settings are open: they stay open
//      and keep focus (workspace switch, and the resync after a reconnect);
//   2. user navigation (switchContext / switchWorkspace) still leaves settings.
//
// FT52-01 settings search, on a fresh page:
//   4. the command palette finds a setting before the page was ever opened;
//      choosing it opens the category, flashes the row (kept across the
//      re-render the async syncs do right after open) and focuses its switch;
//      a row its module renders only after a load is listed by an open
//      palette (the option the user selected stays selected though it moved,
//      BG141-01) and revealed
//      once it lands;
//      a capability change while settings are closed reaches the palette;
//   5. the page's search: ⌘F focuses it, a query follows to the category with
//      hits, keeps only hit rows with marks, survives a re-render under it,
//      ANDs words, a category name keeps its whole page, no hit says so, and
//      the first Esc clears, the second leaves.
//   6. FT154-02: a host switch loomd does not answer is undetermined with a
//      「缓存值」 note; a click reads again first and writes nothing when the
//      read still fails or the host already holds what the user wanted;
//   7. FT154-03: changed rows are marked against loomd's defaults (host
//      switches) or the page's (local ones), 恢复默认 writes the default, the
//      search finds 「已改」;
//   8. FT154-04: the palette flips a switch in place (state in the title,
//      focus given back, 撤销 that refuses after a later change), reads a
//      host value before writing, and a failed write leaves nothing behind.
//
//   node web/dev/e2e-settings-nav.mjs [--shots DIR] [--keep]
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-settings-nav-home-'));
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


// Holds every GET /api/terminals?ws=<gateWs> (or any GET whose URL contains
// __gatePath) until __release(): the slow list read of a remote host, made
// deterministic.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__held = []; window.__gateWs = null; window.__gatePath = null;
  // __fail {path, method, status, body} answers that request itself (an old
  // or failing Argo); __writes records every non-GET; __defaults[path]
  // merges into that path's answers' defaults (a host configured otherwise).
  window.__fail = null; window.__writes = []; window.__defaults = {};
  // __lateAnswer: a GET whose URL contains it is sent now but its answer is
  // held until __release() (an answer that arrives after a later write's).
  window.__lateAnswer = null;
  const f = window.fetch;
  window.fetch = (input, init) => {
    const url = String(input), method = init?.method || 'GET';
    const gated = (window.__gateWs && url.includes('/api/terminals?ws=' + window.__gateWs)) || (window.__gatePath && url.includes(window.__gatePath));
    if (gated && method === 'GET') {
      return new Promise((res, rej) => window.__held.push(() => f(input, init).then(res, rej)));
    }
    if (window.__lateAnswer && url.includes(window.__lateAnswer) && method === 'GET') {
      const sent = f(input, init);
      return new Promise((res, rej) => window.__held.push(() => sent.then(res, rej)));
    }
    if (method !== 'GET') window.__writes.push(method + ' ' + url.split('?')[0]);
    const x = window.__fail;
    if (x && url.includes(x.path) && method === x.method) return Promise.resolve(new Response(x.body, { status: x.status }));
    const d = Object.keys(window.__defaults).find((p) => url.includes(p));
    if (d) return f(input, init).then(async (r) => { const j = await r.json(); j.defaults = { ...j.defaults, ...window.__defaults[d] }; return new Response(JSON.stringify(j), { status: r.status }); });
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
async function key(k, code, vk) {
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
}
const typeText = (text) => page.send('Input.insertText', { text });
// Titles of the rows a user can see in the shown settings panel.
const shownRows = `[...document.querySelectorAll('#settings .settings-panel:not([hidden]) .set-row')].filter((r) => r.getClientRects().length).map((r) => r.dataset.setting?.split(':').slice(2).join(':'))`;
const closeSettings = async () => { await ev(`document.querySelector('.settings-back')?.click()`); await until(`document.getElementById('settings').hidden`, '设置关闭'); };

let failed = null;
try {
  const a = await createProjectFixture(apiPost, 'alpha', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const b = await createProjectFixture(apiPost, 'beta', [roots.tools], { focus: [roots.tools] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(a.id)}`, '进入 alpha');
  await until(`__loom.term.workspaceStatus() === 'ready'`, 'alpha 的终端列表已读完');

  console.log('1. 慢的终端列表在设置打开之后才到：设置不能被它关掉');
  await ev(`window.__gateWs = ${JSON.stringify(b.id)}`);
  await ev(`window.__nav = __loom.switchWorkspace(${JSON.stringify(b.id)}, null, { focus: true }); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(b.id)} && window.__held.length === 1`, '切到 beta，终端列表请求被扣住');
  ok(await ev(`window.loom.command('settingsPanel')`), '⌘, 打开设置');
  await until(settingsOpen, '设置页可见');
  await until(focusInSettings, '焦点在设置页');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await ev(`window.__nav`);
  await until(`__loom.term.workspaceStatus() === 'ready'`, 'beta 的终端列表读完');
  await ev(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`); // the deferred terminal focus of the switch
  ok(await ev(settingsOpen), '终端列表到达之后设置仍然打开');
  ok(await ev(focusInSettings), '焦点仍在设置页（切换带来的延后终端聚焦没有把它抢走）');
  await shot('settings-after-late-list');
  await closeSettings();

  console.log('2. 断线重连后的重新读取（resync）同样不关设置');
  await ev(`window.__gateWs = ${JSON.stringify(b.id)}`);
  await ev(`__loom.bus.emit('manual-reconnect'); 0`);
  await until(`window.__held.length >= 1`, '重新读取终端列表的请求被扣住');
  ok(await ev(`window.loom.command('settingsPanel')`), '再次打开设置');
  await until(settingsOpen, '设置页可见');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready'`, '重新读取完成');
  await sleep(200);
  ok(await ev(settingsOpen), '重新读取完成之后设置仍然打开');
  await closeSettings();

  console.log('2b. 当前上下文消失后的自动修复（不是导航）同样不关设置');
  ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
  await until(settingsOpen, '设置页可见');
  await ev(`__loom.app.ui.ctx = 'root:/gone/for/good'; __loom.bus.emit('workspace-updated', { ws: __loom.app.ws }); 0`);
  await until(`__loom.app.ui.ctx !== 'root:/gone/for/good'`, '页面把当前上下文修复到一个存在的上下文');
  ok(await ev(settingsOpen), '修复上下文之后设置仍然打开');
  await closeSettings();

  console.log('2c. 合并重绘的 16 ms 窗口里打开设置：设置不受影响');
  await ev(`(() => { for (let i = 0; i < 20; i++) { __loom.bus.emit('agents'); __loom.bus.emit('terminals-changed'); } window.loom.command('settingsPanel'); })()`);
  await until(settingsOpen, '设置页可见');
  await sleep(300); // the coalesced redraws, the sidebar's own refresh
  ok(await ev(settingsOpen) && await ev(focusInSettings), '合并重绘落地之后设置仍然打开、焦点仍在设置页');
  await closeSettings();

  console.log('3. 用户主动导航仍然离开设置页');
  ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
  await until(settingsOpen, '设置页可见');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.tools)}, { force: true }); 0`);
  await until(`document.getElementById('settings').hidden`, '切换上下文离开设置');
  ok(await ev(`window.loom.command('settingsPanel')`), '再打开设置');
  await until(settingsOpen, '设置页可见');
  await ev(`__loom.switchWorkspace(__loom.app.wsId); 0`); // the current workspace's row, no context named
  await until(`document.getElementById('settings').hidden`, '点当前工作区本身也离开设置');
  ok(await ev(`window.loom.command('settingsPanel')`), '再打开设置');
  await until(settingsOpen, '设置页可见');
  await ev(`__loom.switchWorkspace(${JSON.stringify(a.id)}); 0`);
  await until(`document.getElementById('settings').hidden && __loom.app.wsId === ${JSON.stringify(a.id)}`, '切换工作区离开设置');

  console.log('4. 命令面板直接搜到设置（设置页从没打开过）');
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '重新加载页面就绪', 30000);
  ok(await ev(`!document.querySelector('#settings .settings-page')`), '新页面还没有建过设置页');
  ok(await ev(`window.loom.command('commandPalette')`), '打开命令面板');
  await until(`document.activeElement?.closest('.palette')`, '焦点在命令面板输入框');
  await typeText('续跑');
  const pal = `[...document.querySelectorAll('#pal-list li[role=option]')].map((li) => li.getAttribute('aria-label'))`;
  const labels = await until(`(() => { const l = ${pal}; return l.includes('设置：每个 Agent 最多自动续跑几次') && l; })()`, '命令面板列出「设置：每个 Agent 最多自动续跑几次」');
  await shot('palette-settings');
  ok(labels.includes('设置：出错后自动续跑 · 关') && labels.includes('设置：计划没做完时自动续跑 · 关'), '开关项带着当前状态列出：' + labels.filter((l) => l.startsWith('设置：')).join('、'));
  ok(await ev(`document.getElementById('settings').hidden`), '搜索时设置页没有被打开（隐藏建页）');
  // A row that is not a switch still opens the page at it.
  await ev(`[...document.querySelectorAll('#pal-list li[role=option]')].find((li) => li.getAttribute('aria-label') === '设置：每个 Agent 最多自动续跑几次').click()`);
  await until(settingsOpen, '选中后设置页打开');
  const row = `document.querySelector('#settings [data-setting="row:resume:每个 Agent 最多自动续跑几次"]')`;
  await until(`${row}?.classList.contains('set-flash')`, '目标行在闪');
  await ev(`window.__flashRow = ${row}; 0`);
  ok(await ev(`document.querySelector('#settings .settings-tab[aria-selected=true]')?.dataset.cat === 'resume'`), '打开的是「出错与续跑」类别');
  ok(await ev(`document.activeElement?.dataset.key === 'continuePlanLimit'`), '焦点在这一行的输入框上');
  ok(await ev(`(() => { const r = ${row}.getBoundingClientRect(); return r.top >= 0 && r.bottom <= innerHeight; })()`), '目标行在可视区');
  // The async syncs after open re-render the category (timing varies); a
  // local switch does the same render deterministically.
  await ev(`document.querySelector('#settings .switch[data-key=usageIndicator]').click()`);
  ok(await ev(`${row} !== window.__flashRow && ${row}.classList.contains('set-flash')`), '闪烁期间类别重绘，新行仍在闪');
  await ev(`document.querySelector('#settings .switch[data-key=usageIndicator]').click()`);
  await closeSettings();

  console.log('4b. 目标行要等模块读取：读取完成后命令面板自己补上，选中后再滚到并聚焦');
  // Opened with the query (as e2e-checkpoints does): typed text would race
  // the focus give-back of the settings close above.
  const openPal = (text) => ev(`import('/js/palette.js').then((m) => { m.openPalette('commands', ${JSON.stringify(text)}); })`);
  // A capability change makes the closed page stale: the palette rebuilds it
  // and the network rows wait for their read. The list must really differ:
  // setCaps ignores an unchanged one (B2).
  // GETs in flight are shared: finish the preceding page's network read before
  // installing the next read's gate, so it cannot reuse an already-sent read.
  await until(`!!document.querySelector('#settings [role=radiogroup][aria-label="代理模式"]')`, '上一个设置页完成网络读取');
  await ev(`window.__gatePath = '/api/network/proxy'; __loom.setCaps(['editor', 'stale.' + Date.now()]); 0`);
  await openPal('目标地址');
  await until(`window.__held.length === 1`, '隐藏重建，网络设置的读取被扣住');
  ok(!(await ev(pal)).includes('设置：目标地址'), '读取完成前还列不出「设置：目标地址」');
  await ev(`window.__gatePath = null; window.__release(); 0`);
  await until(`${pal}.includes('设置：目标地址')`, '读取完成后，开着的命令面板不用再输入就列出「设置：目标地址」');
  await key('Escape', 'Escape', 27);
  await until(`!document.querySelector('.palette')`, '命令面板关闭');

  // BG141-01: the late rows re-run the query; the option the user moved to
  // must stay selected (Enter runs what is highlighted), not jump to row 1.
  const selected = `document.querySelector('#pal-list li[role=option][aria-selected=true]')?.getAttribute('aria-label')`;
  await ev(`window.__gatePath = '/api/network/proxy'; __loom.setCaps(['editor', 'stale.' + Date.now()]); 0`);
  await openPal('设置');
  await until(`window.__held.length === 1`, '隐藏重建，网络设置的读取被扣住');
  // Other sections (CLIs, quick commands) land too; select once they did.
  let early = await ev(pal);
  for (let prev = null; JSON.stringify(prev) !== JSON.stringify(early); ) { prev = early; await sleep(300); early = await ev(pal); }
  ok(early.length >= 2 && !early.includes('设置：目标地址'), '读取完成前「设置」已有多项（' + early.length + '）');
  const lastEarly = early[early.length - 1];
  await ev(`[...document.querySelectorAll('#pal-list li[role=option]')].find((li) => li.getAttribute('aria-label') === ${JSON.stringify(lastEarly)}).dispatchEvent(new MouseEvent('mousemove', { bubbles: true, clientX: 129, clientY: 180 }))`);
  // Select the target, then move through the keyboard path without depending
  // on hundreds of key round trips while unrelated sections are loading.
  await key('ArrowUp', 'ArrowUp', 38);
  await key('ArrowDown', 'ArrowDown', 40);
  const picked = await ev(selected);
  ok(picked === early[early.length - 1], '按 ↓ 选到最后一项：' + picked);
  await ev(`window.__gatePath = null; window.__release(); 0`);
  await until(`${pal}.includes('设置：目标地址')`, '晚到的行补进列表');
  const late = await ev(pal);
  ok(late.indexOf(picked) > early.length - 1, `晚到的行排到了它前面（第 ${early.length} 项 → 第 ${late.indexOf(picked) + 1} 项）`);
  ok(await ev(selected) === picked, '补列之后选中的仍是「' + picked + '」（当前：' + await ev(selected) + '）');
  // Typing is a new query: it still starts from the top.
  const long = '设置：每个 Agent 最多自动续跑几次';
  await ev(`[...document.querySelectorAll('#pal-list li[role=option]')].find((li) => li.getAttribute('aria-label') === ${JSON.stringify(long)}).dispatchEvent(new MouseEvent('mousemove', { bubbles: true, clientX: 73, clientY: 105 }))`);
  ok(await ev(selected) === long, '鼠标移到「' + long + '」');
  await typeText('续');
  await until(`document.querySelector('.palette input').value === '>设置续'`, '再输入一个字');
  const first = await ev(`document.querySelector('#pal-list li[role=option]')?.getAttribute('aria-label')`);
  ok(first !== long && await ev(selected) === first, '输入新字后选中回到第一项（' + first + '）');
  await key('Escape', 'Escape', 27);
  await until(`!document.querySelector('.palette')`, '命令面板关闭');
  await openPal('目标地址');
  await until(`${pal}.includes('设置：目标地址')`, '命令面板列出「设置：目标地址」');
  await ev(`window.__gatePath = '/api/network/proxy'; 0`);
  await ev(`[...document.querySelectorAll('#pal-list li[role=option]')].find((li) => li.getAttribute('aria-label') === '设置：目标地址').click()`);
  await until(`window.__held.length === 1`, '设置页重建，网络设置的读取被扣住');
  ok(await ev(`document.querySelector('#settings .settings-tab[aria-selected=true]')?.dataset.cat === 'network' && !document.querySelector('#settings [data-setting="row:network:目标地址"]')`), '已打开网络类别，目标行还没渲染');
  await ev(`window.__gatePath = null; window.__release(); 0`);
  const proxy = `document.querySelector('#settings [data-setting="row:network:目标地址"]')`;
  await until(`${proxy}?.classList.contains('set-flash')`, '读取完成后目标行出现并闪');
  ok(await ev(`${proxy}.contains(document.activeElement) && document.activeElement.tagName === 'INPUT'`), '焦点在目标地址输入框');

  await closeSettings();

  console.log('4c. 设置关着时命令面板也列出各类别');
  const palQuery = async (text) => {
    await openPal(text);
    await until(`document.querySelectorAll('#pal-list li').length`, '命令面板有结果');
    const l = await ev(pal);
    await key('Escape', 'Escape', 27);
    await until(`!document.querySelector('.palette')`, '命令面板关闭');
    return l;
  };
  // B2: schedules is no capability (loomd always serves it), so the category is always listed.
  ok((await palQuery('定时任务')).includes('设置：定时任务'), '「设置：定时任务」总是列出');
  await ev(`window.loom.command('settingsPanel')`);
  await until(settingsOpen, '设置页可见');

  console.log('5. 设置页搜索');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 570, height: 860, deviceScaleFactor: 1, mobile: false });
  await ev(`document.querySelector('#settings .settings-tab[aria-selected=true]').focus();
    document.querySelector('#settings .settings-tab[data-cat=terminal]').click()`);
  ok(await ev(`document.activeElement === document.querySelector('#settings .settings-tab[data-cat=terminal][aria-selected=true]')`), '选择新分类后焦点同步到选中项');
  ok(await ev(`window.loom.command('find')`), '⌘F（find）在设置页里被接住');
  ok(await ev(`document.activeElement?.classList.contains('settings-search')`), '焦点到设置搜索框');
  // 「续跑」 alone also hits the team roles' permission notes (Agent); the
  // three switches share 「自动续跑」.
  await typeText('自动续跑');
  await until(`document.querySelector('#settings .settings-tab[aria-selected=true]')?.dataset.cat === 'resume'`, '当前类别没有命中，自动展开有命中的「出错与续跑」');
  ok(await ev(`(() => {
    const nav = document.querySelector('#settings .settings-nav');
    const selected = nav.querySelector('[aria-selected=true]').getBoundingClientRect();
    const bounds = nav.getBoundingClientRect();
    return nav.getAttribute('aria-orientation') === 'horizontal' && selected.left >= bounds.left && selected.right <= bounds.right &&
      document.activeElement.classList.contains('settings-search');
  })()`), '窄窗搜索时选中的分类完整可见，输入焦点保留');
  await shot('search-narrow');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });
  const expect = ['出错后自动续跑', '计划没做完时自动续跑', '每个 Agent 最多自动续跑几次'];
  ok(JSON.stringify(await ev(shownRows)) === JSON.stringify(expect), '只留命中的三行');
  ok(await ev(`[...document.querySelectorAll('#settings .settings-panel:not([hidden]) mark.set-hit')].every((m) => m.textContent === '自动续跑') && document.querySelectorAll('#settings .settings-panel:not([hidden]) mark.set-hit').length >= 3`), '命中的关键词高亮');
  ok(await ev(`document.querySelector('#settings .settings-tab[data-cat=resume] .set-count')?.firstChild.textContent === '4' && document.querySelector('#settings .settings-tab[data-cat=terminal]').classList.contains('set-none') && !document.querySelector('#settings .settings-tab[data-cat=terminal] .set-count')`), '「出错与续跑」类别显示 4 个命中（「自动续跑」组和组里三行），终端类别变淡、不显示数字');
  ok(await ev(`document.activeElement?.classList.contains('settings-search')`), '过滤期间焦点留在搜索框');
  await shot('search-hits');
  await key('Enter', 'Enter', 13);
  ok(await ev(`document.activeElement?.dataset.key === 'autoResume'`), 'Enter 聚焦第一个留下的控件');
  await ev(`document.querySelector('.settings-search').focus()`);
  // A setting changing under the query re-renders the category.
  await ev(`(window.__row = document.querySelector('#settings [data-setting="row:resume:出错后自动续跑"]'), 0)`);
  await ev(`document.querySelector('#settings .switch[data-key=autoResume]').click()`);
  await until(`document.querySelector('#settings [data-setting="row:resume:出错后自动续跑"]') !== window.__row`, '切开关后类别重绘');
  ok(JSON.stringify(await ev(shownRows)) === JSON.stringify(expect) && await ev(`document.querySelectorAll('#settings .settings-panel:not([hidden]) mark.set-hit').length >= 3`), '重绘后过滤和高亮仍在');
  await ev(`document.querySelector('#settings .switch[data-key=autoResume]').click()`);
  await ev(`(() => { const q = document.querySelector('.settings-search'); q.value = ''; q.focus(); })()`);
  await typeText('自动 检查点');
  // next's 「每类检查点保留几个」 note says 「手动、自动……检查点」, so it hits too.
  await until(`JSON.stringify(${shownRows}) === JSON.stringify(['自动创建检查点', '每类检查点保留几个'])`, '多个词同时命中才留下（自动 检查点）');
  await ev(`(() => { const q = document.querySelector('.settings-search'); q.value = ''; q.focus(); })()`);
  await typeText('自定义代理');
  await until(`document.querySelector('#settings .settings-tab[aria-selected=true]')?.dataset.cat === 'network'`, '搜「自定义代理」展开网络类别');
  await until(`!!document.querySelector('#settings [role=radiogroup][aria-label=代理模式]')`, '网络设置加载完成');
  const proxyRows = await ev(shownRows);
  const proxyVisible = await ev(`!!document.querySelector('#settings [role=radiogroup][aria-label=代理模式]')?.getClientRects().length`);
  ok(JSON.stringify(proxyRows) === JSON.stringify(['代理地址', '新开的终端和 Agent 也用这个代理']) && proxyVisible, `说明匹配的代理地址、终端代理开关和代理模式单选组都留下：${JSON.stringify(proxyRows)}，模式可见=${proxyVisible}`);
  await ev(`(() => { const q = document.querySelector('.settings-search'); q.value = ''; q.focus(); })()`);
  await typeText('通知');
  await until(`document.querySelector('#settings .settings-tab[aria-selected=true]')?.dataset.cat === 'notify'`, '搜类别名「通知」展开通知类别');
  ok(await ev(`!document.querySelector('#settings .settings-panel:not([hidden]) .set-miss')`), '类别名命中时整页保留');
  await ev(`(() => { const q = document.querySelector('.settings-search'); q.value = ''; q.focus(); })()`);
  await typeText('zz找不到qq');
  await until(`document.querySelector('.set-search-status')?.textContent === '没有找到，试试『通知』『Agent』'`, '没有命中时给出提示');
  ok(await ev(`![...document.querySelectorAll('#settings .settings-panel')].some((p) => p.getClientRects().length)`), '没有命中时不显示任何类别内容');
  await shot('search-none');
  await key('Escape', 'Escape', 27);
  await until(`document.querySelector('.settings-search').value === ''`, '第一次 Esc 清空搜索');
  ok(await ev(settingsOpen) && await ev(`!document.querySelector('#settings .set-miss, #settings mark.set-hit, #settings .set-count') && !document.querySelector('.set-search-status').textContent`), '清空后设置页仍开着，过滤、高亮、计数都撤掉');
  await key('Escape', 'Escape', 27);
  await until(`document.getElementById('settings').hidden`, '第二次 Esc 离开设置');

  const hostGet = async (p, f) => (await (await fetch(BASE + p, { headers: AUTH })).json())[f];
  // An error toast (toastError) is its summary; 「详情」/「复制」 are labels.
  const toastHas = (text) => `[...document.querySelectorAll('.toasts .toast')].some((t) => (t.querySelector('.err-summary') || t.querySelector('.toast-text') || t).textContent === ${JSON.stringify(text)})`;
  const swOf = (k) => `document.querySelector('#settings .switch[data-key=${k}]')`;
  const rowOf = (k) => `document.querySelector('#settings [data-key=${k}]:not(.set-reset)')?.closest('.set-row')`;
  const tab = (cat) => ev(`document.querySelector('#settings .settings-tab[data-cat=${cat}]').click()`);
  const openSettings = async () => { await ev(`window.loom.command('settingsPanel')`); await until(settingsOpen, '设置页可见'); };

  console.log('6. FT154-02 读不到主机上的开关值：标出缓存值，点了先重读');
  const BR = 'browserAgentTools', BR_LABEL = '为 Agent 自动注册浏览器工具';
  ok(await hostGet('/api/browser/settings', 'agentTools') === true && await ev(`__loom.app.settings.${BR}`) === true, '主机和页面缓存都是「开」');
  await ev(`window.__fail = { path: '/api/browser/settings', method: 'GET', status: 404, body: '404 page not found\\n' }; window.__writes = []; 0`);
  await openSettings();
  await tab('browser');
  await until(`${swOf(BR)}?.getAttribute('aria-checked') === 'mixed'`, '读取失败：开关是不确定态');
  ok(await ev(`${swOf(BR)}.dataset.cached === 'on' && document.getElementById(${swOf(BR)}.getAttribute('aria-describedby'))?.textContent === '未能读取，显示的是缓存值：请求失败（HTTP 404）'`), '开关保留缓存位置，并由一行小字说明（屏幕阅读器经 aria-describedby 读到）');
  ok(await ev(`${swOf('browserAutoOpen')}.getAttribute('aria-checked') === 'true' && !${rowOf('browserAutoOpen')}.querySelector('.set-read-err')`), '同页的本地开关不受影响');
  await shot('read-failed');
  await ev(`${swOf(BR)}.click()`);
  await until(toastHas(`还是没能读到「${BR_LABEL}」的当前值，没有修改：请求失败（HTTP 404）`), '重读仍失败：提示没有修改');
  ok(await ev(`window.__writes.length === 0 && ${swOf(BR)}.getAttribute('aria-checked') === 'mixed'`) && await hostGet('/api/browser/settings', 'agentTools') === true, '重读失败时不写入，主机仍是「开」，开关仍是不确定态');
  // Between what the page showed and the click, the host changed to off.
  await apiPost('/api/browser/settings', { agentTools: false }, 'PUT');
  await ev(`window.__fail = null; 0`);
  await ev(`${swOf(BR)}.click()`);
  await until(toastHas(`「${BR_LABEL}」在这台主机上已经是关`), '重读到主机已是用户要的「关」');
  ok(await ev(`${swOf(BR)}.getAttribute('aria-checked') === 'false' && !${swOf(BR)}.hasAttribute('aria-describedby') && !${rowOf(BR)}.querySelector('.set-read-err') && window.__writes.length === 0`), '读到后恢复为真实值、小字撤掉，且没有多写一次');

  console.log('7. FT154-03 改过默认值的项：标记、恢复默认、搜「已改」');
  // browserAgentTools is off on the host; loomd's default (on) marks it.
  ok(await ev(`${rowOf(BR)}.querySelector('.set-changed')?.title === '默认：开' && ${rowOf(BR)}.querySelector('.set-changed').getAttribute('aria-label') === '已改，默认：开'`), '主机开关改过：标题旁有「已改」点，悬停写「默认：开」');
  ok(await ev(`!${rowOf('browserAutoOpen')}.querySelector('.set-changed, .set-reset')`), '没改过的行没有标记和按钮');
  await shot('changed-mark');
  await ev(`window.__writes = []; ${rowOf(BR)}.querySelector('.set-reset').click()`);
  await until(`${swOf(BR)}?.getAttribute('aria-checked') === 'true' && !${rowOf(BR)}.querySelector('.set-changed, .set-reset')`, '恢复默认后开关回到「开」，标记和按钮消失');
  ok(await hostGet('/api/browser/settings', 'agentTools') === true && await ev(`JSON.stringify(window.__writes) === '["PUT /api/browser/settings"]' && document.activeElement?.dataset.key === '${BR}'`), '恢复默认写到了主机，焦点落在开关上');
  // A host whose default differs from the page's copy: the mark follows loomd.
  await tab('agent');
  ok(await ev(`${swOf('continuePlan')}.getAttribute('aria-checked') === 'false' && !${rowOf('continuePlan')}.querySelector('.set-changed')`), '「计划没做完时自动续跑」关，主机默认也是关：不标记');
  await closeSettings();
  await ev(`window.__defaults = { '/api/agents/continue/settings': { plan: true } }; 0`);
  await openSettings();
  await tab('agent');
  await until(`${rowOf('continuePlan')}?.querySelector('.set-changed')?.title === '默认：开'`, '主机默认改成开：同一个值被标为已改，默认取自主机');
  await ev(`window.__defaults = {}; 0`);
  // The retention count (a host number) on a host whose Keep option is 50.
  await closeSettings();
  await apiPost('/api/checkpoints/settings', { keep: 12 }, 'PUT');
  await ev(`window.__defaults = { '/api/checkpoints/settings': { keep: 50 } }; 0`);
  await openSettings();
  await tab('agent');
  await until(`${rowOf('checkpointKeep')}?.querySelector('.set-changed')?.title === '默认：50'`, '检查点保留数 12：标为已改，默认取自主机（50），不是页面的 30');
  await ev(`${rowOf('checkpointKeep')}.querySelector('.set-reset').click()`);
  await until(`__loom.app.settings.checkpointKeep === 50 && !${rowOf('checkpointKeep')}.querySelector('.set-changed')`, '恢复默认后保留数回到 50，标记消失');
  ok(await hostGet('/api/checkpoints/settings', 'keep') === 50, '恢复默认写到了主机');
  await ev(`window.__defaults = {}; 0`);
  await apiPost('/api/checkpoints/settings', { keep: 30 }, 'PUT');
  await tab('terminal');
  await ev(`(() => { const i = document.querySelector('#settings input[data-key=termFont]'); i.value = '16'; i.dispatchEvent(new Event('change')); })()`);
  ok(await ev(`${rowOf('termFont')}.querySelector('.set-changed')?.title === '默认：14' && !!${rowOf('termFont')}.querySelector('.set-reset') && !${rowOf('termLineHeight')}.querySelector('.set-changed')`), '本地数字改成 16：只这一行标记，默认取自页面默认值 14');
  await ev(`(() => { const q = document.querySelector('.settings-search'); q.value = ''; q.focus(); })()`);
  await typeText('已改');
  await until(`JSON.stringify(${shownRows}) === JSON.stringify(['终端字号'])`, '搜「已改」只留终端字号，会话字号仍为默认');
  ok(await ev(`['agent', 'browser'].every((c) => document.querySelector('#settings .settings-tab[data-cat=' + c + ']').classList.contains('set-none'))`), 'Agent、浏览器的改动都已恢复默认：这两类没有「已改」');
  await key('Escape', 'Escape', 27);
  await until(`document.querySelector('.settings-search').value === ''`, '清空搜索');
  await ev(`${rowOf('termFont')}.querySelector('.set-reset').click()`);
  ok(await ev(`__loom.app.settings.termFont === 14 && document.querySelector('#settings input[data-key=termFont]').value === '14' && !${rowOf('termFont')}.querySelector('.set-changed') && document.activeElement?.dataset.key === 'termFont'`), '字号恢复默认 14，标记消失，焦点回到输入框');
  await closeSettings();

  console.log('8. FT154-04 命令面板直接开关');
  const choosePal = (label) => ev(`[...document.querySelectorAll('#pal-list li[role=option]')].find((li) => li.getAttribute('aria-label') === ${JSON.stringify(label)}).click()`);
  const undo = (text) => ev(`[...document.querySelectorAll('.toasts .toast')].find((t) => t.querySelector('.toast-text')?.textContent === ${JSON.stringify(text)}).querySelector('.toast-action').click()`);
  await ev(`(() => { const b = [...document.querySelectorAll('aside button')].find((x) => x.getClientRects().length); b.focus(); window.__before = b; })()`);
  await openPal('出错后自动续跑');
  await until(`${pal}.includes('设置：出错后自动续跑 · 关')`, '面板里显示「设置：出错后自动续跑 · 关」');
  await choosePal('设置：出错后自动续跑 · 关');
  await until(toastHas('已打开「出错后自动续跑」'), '直接打开并提示');
  ok(await ev(`__loom.app.settings.autoResume === true && document.getElementById('settings').hidden && document.activeElement === window.__before`), '没有打开设置页，焦点回到面板之前的位置');
  ok(await ev(`[...document.querySelectorAll('.toasts .toast')].find((t) => t.querySelector('.toast-text')?.textContent === '已打开「出错后自动续跑」')?.querySelector('.toast-action')?.textContent === '撤销'`), '提示带「撤销」');
  await shot('palette-toggled');
  await undo('已打开「出错后自动续跑」');
  await until(`__loom.app.settings.autoResume === false`, '撤销后回到关');
  // Changed again after the flip: its undo must not overwrite that.
  await openPal('出错后自动续跑');
  await until(`${pal}.includes('设置：出错后自动续跑 · 关')`, '再打开面板');
  await choosePal('设置：出错后自动续跑 · 关');
  await until(`__loom.app.settings.autoResume === true`, '再次直接打开');
  await until(`!!document.querySelector('.toasts .toast') && ${toastHas('已打开「出错后自动续跑」')}`, '再次打开的提示');
  // Opening the page reads loomd again. That read is answered (「开」) but
  // its answer arrives only after the click's write (「关」) was answered:
  // it must not put the old 「开」 back.
  await ev(`window.__writes = []; window.__lateAnswer = '/api/agents/continue/settings'; 0`);
  await openSettings();
  await tab('agent');
  await until(`window.__held.length >= 1`, '打开设置页的重读已发出、回答被扣住');
  await ev(`window.__lateAnswer = null; ${swOf('autoResume')}.click()`);
  await until(`window.__writes.includes('PUT /api/agents/continue/settings')`, '设置页里关掉');
  await sleep(300);
  await ev(`window.__release(); 0`);
  await sleep(300);
  ok(await ev(`__loom.app.settings.autoResume === false && ${swOf('autoResume')}.getAttribute('aria-checked') === 'false'`) && await hostGet('/api/agents/continue/settings', 'errors') === false, '写之前开始的重读晚到：不把旧的「开」写回');
  await closeSettings();
  await undo('已打开「出错后自动续跑」');
  await until(toastHas('「出错后自动续跑」之后又改过，没有撤销'), '之后在设置页又改过：撤销拒绝');
  ok(await ev(`__loom.app.settings.autoResume === false`), '值保持设置页改的「关」');

  // A host switch: the palette reads loomd again before writing.
  const PH_LABEL = '为 Agent 自动注册手机工具';
  ok(await ev(`__loom.app.settings.phoneAgentTools === true`), '页面缓存的手机工具开关是「开」');
  await apiPost('/api/phone/settings', { agentTools: false }, 'PUT');
  await ev(`window.__writes = []; window.__gatePath = '/api/phone/settings'; 0`);
  await openPal('自动注册手机工具');
  await until(`${pal}.includes('设置：${PH_LABEL} · 开')`, '面板显示缓存的「开」');
  await choosePal(`设置：${PH_LABEL} · 开`);
  await until(`window.__held.length >= 1`, '写之前先重读主机值（被扣住）');
  ok(await ev(`window.__writes.length === 0`), '重读完成前没有写');
  await ev(`window.__gatePath = null; window.__release(); 0`);
  await until(toastHas(`「${PH_LABEL}」已经是关`), '重读到主机已是关：只提示');
  ok(await ev(`window.__writes.length === 0 && __loom.app.settings.phoneAgentTools === false`), '没有写入，页面值更新为主机的「关」');
  // A failed write: nothing left behind, and a retry goes through.
  await ev(`window.__fail = { path: '/api/phone/settings', method: 'PUT', status: 500, body: '{"error":"磁盘已满"}' }; 0`);
  await openPal('自动注册手机工具');
  await until(`${pal}.includes('设置：${PH_LABEL} · 关')`, '面板显示「关」');
  await choosePal(`设置：${PH_LABEL} · 关`);
  await until(toastHas(`没有保存「${PH_LABEL}」：磁盘已满`), '写入失败给出原因');
  ok(await ev(`__loom.app.settings.phoneAgentTools === false && !${toastHas(`已打开「${PH_LABEL}」`)}`) && await hostGet('/api/phone/settings', 'agentTools') === false, '失败后页面和主机都还是「关」，也没有「已打开」提示');
  await ev(`window.__fail = null; 0`);
  await openPal('自动注册手机工具');
  await until(`${pal}.includes('设置：${PH_LABEL} · 关')`, '重试：面板仍显示「关」');
  await choosePal(`设置：${PH_LABEL} · 关`);
  await until(toastHas(`已打开「${PH_LABEL}」`), '重试成功');
  ok(await hostGet('/api/phone/settings', 'agentTools') === true && await ev(`__loom.app.settings.phoneAgentTools === true`), '主机和页面都是「开」');
  // FT169-01's ui switch is a host switch too: opening the page reads it, a click writes it.
  await apiPost('/api/ui/settings', { agentTools: false }, 'PUT');
  await openSettings();
  await tab('agent');
  await until(`__loom.app.settings.uiAgentTools === false && ${swOf('uiAgentTools')}.getAttribute('aria-checked') === 'false'`, '打开设置页读到主机的界面工具「关」');
  await ev(`${swOf('uiAgentTools')}.click()`);
  await until(`__loom.app.settings.uiAgentTools === true`, '点开关后页面是「开」');
  ok(await hostGet('/api/ui/settings', 'agentTools') === true, '主机的界面工具开关写成「开」');
  await closeSettings();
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
  console.log(failed || realErrors.length ? 'E2E（settings-nav）失败' : `E2E（settings-nav）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
