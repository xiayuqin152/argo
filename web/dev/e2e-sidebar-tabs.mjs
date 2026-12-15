#!/usr/bin/env node
// Sidebar and tab strip interaction details (sidebar_st: ST-01..09).
//
//   ST-01 a column-sash drag that ends without pointerup (window blur, lost
//         capture, pointercancel) still clears body.dragging, so iframes take
//         clicks again;
//   ST-09 an Agent summary field the row does not show does not replace the
//         hovered row;
//   ST-02 while the pointer is over the sidebar a row turning 「等你回答」 stays
//         in place; the new order applies on leave or after 1.5 s at rest;
//   ST-03 an Agent row has its own context menu (no rename; 关闭终端 last,
//         confirmed);
//   ST-04 closing the last tab focuses 「新终端」 and offers 「重新打开」;
//   ST-05 tabs shrink to their minimum before the strip scrolls, the wheel
//         scrolls it sideways, the current tab stays in view on resize;
//   ST-06 the tab menu closes others / to the right with one question and
//         reopens closed terminals; FT46-01 the closed tabs are one 最近关闭
//         row (one member reopens from the expanded row, the rest come back
//         together at their positions); FT156-01 an Agent started after
//         tiling is offered 「加入平铺」, an ended one 「移出平铺」, the grid
//         stays equal;
//   ST-07 tabs reorder by pointer drag (slop guards a click), dock into a pane
//         of the tab on screen, move with ⌘⇧←/→, and the order survives a
//         reload;
//   ST-08 a plain shell at its prompt (command block done) closes without a
//         question; a running command or a shell without blocks still asks;
//   FT31-03 a sidebar Agent row drags its pane: docked on a pane's edge or
//         put in the strip as a tab, moved not copied; a short press stays a
//         click, a blur abandons it, another workspace's row does not drag.
//
//   node web/dev/e2e-sidebar-tabs.mjs [--engine chromium|webkit|both] [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs (throwaway HOME, random port) in Playwright
// Chromium and/or WebKit with real pointer input. WebKit needs the private
// Playwright/WPE tree from mac_perf:
//   source /tmp/mac_perf-wk/wk-env.sh
//   LOOM_PLAYWRIGHT=/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots');
const KEEP = argv.includes('--keep');
const engineArg = argv.includes('--both') ? 'both' : opt('--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}
function chromePath() {
  const home = process.env.REAL_HOME || process.env.HOME || os.homedir();
  const found = [process.env.LOOM_CHROME, path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell')].filter(Boolean).find((c) => fs.existsSync(c));
  if (!found) throw Error('LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}
async function launch(pw, engine) {
  if (engine === 'webkit') return pw.webkit.launch({ headless: true, timeout: 60000 });
  return pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

async function startMock(home) {
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
  const info = await new Promise((resolve, reject) => {
    let out = '';
    proc.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    proc.once('exit', (c) => reject(new Error('mock exited ' + c)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
  const req = async (p, body, method = 'POST') => {
    const r = await fetch(base + p, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  return { proc, info, base, req };
}

async function runEngine(pw, engine) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), `loom-sbtabs-${engine}-`));
  const roots = seed(home);
  const mock = await startMock(home);
  const { req, base, info } = mock;
  const results = [];
  const errors = [];
  let browser = null;
  // WebKit reports a fetch that a reload or browser.close() cancels as a page
  // exception ("Fetch API cannot load … due to access control checks"),
  // although the page handles the rejection (web/dev/soak/README.md). Only
  // that message, and only while the page is being unloaded, is not a page error.
  let unloading = false;
  const unloadArtifact = (text) => unloading && engine === 'webkit' && /due to access control checks/.test(text);
  let step = 0;
  const ok = (cond, msg, detail) => {
    if (!cond) throw new Error(`断言失败：${msg}${detail === undefined ? '' : '（' + JSON.stringify(detail) + '）'}`);
    results.push(msg); console.log(`  ✓ [${engine}] ${msg}`);
  };
  try {
    // Fixture: ws1 with three Agents and ten shells (an overflowing strip),
    // ws2 with one shell (last-tab and prompt-close cases).
    const ws1 = await createProjectFixture(req, 'Tabs', [roots.api, roots.web], { focus: [roots.api, roots.web] });
    const ws2 = await req('/api/workspaces', { name: 'Solo', projectId: ws1.projectId });
    await req(`/api/workspaces/${ws2.id}`, { focus: [roots.web] }, 'PUT');
    const CTX1 = 'root:' + roots.api, CTX2 = 'root:' + roots.web;
    const agents = [];
    for (const n of ['A', 'B', 'C']) {
      const t = await req('/api/agents', { ws: ws1.id, cwd: roots.api, profile: 'claude', context: CTX1 });
      agents.push({ name: n, terminal: t.id, run: t.agent?.run || t.run });
      await sleep(15); // distinct creation times: the sidebar orders by them
    }
    for (let i = 0; i < 10; i++) await req('/api/terminals', { ws: ws1.id, cwd: roots.api, context: CTX1, cols: 100, rows: 30, title: `sh${i}` });
    await req('/api/terminals', { ws: ws2.id, cwd: roots.web, context: CTX2, cols: 100, rows: 30, title: 'solo' });
    const runs = (await req('/api/agents?ws=' + ws1.id, undefined, 'GET'));
    for (const a of agents) a.run = runs.find((x) => x.terminal === a.terminal)?.run;
    ok(agents.every((a) => a.run), '夹具：三个 Agent 都有 run', agents);

    browser = await launch(pw, engine);
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 1 });
    await context.addInitScript(({ ws }) => {
      // window errors that are not exceptions (e.g. a ResizeObserver loop) too.
      window.__windowErrors = [];
      window.addEventListener('error', (e) => window.__windowErrors.push(String(e.message || e.error)));
      // Writes the page sends, and per-route gates: `hold` keeps a request until
      // __release(route), `fail` answers the next one with a 500.
      window.__writes = []; window.__gates = {};
      const f = window.fetch;
      window.fetch = (input, init) => {
        const method = (init?.method || 'GET').toUpperCase();
        const url = new URL(String(input), location.href).pathname;
        if (method === 'GET') return f(input, init);
        window.__writes.push({ method, url, body: init?.body ?? null });
        const route = method + ' ' + url.replace(/\/(run|term)-?[\w-]+$/, '/:id').replace(/\/[0-9a-f]{12}$/, '/:id');
        const g = window.__gates[route];
        if (g?.fail) { g.fail--; return Promise.resolve(new Response(JSON.stringify({ error: '注入的失败' }), { status: 500, headers: { 'Content-Type': 'application/json' } })); }
        if (g?.hold) return new Promise((res, rej) => { g.held = () => f(input, init).then(res, rej); });
        return f(input, init);
      };
      window.__release = (route) => { const g = window.__gates[route]; delete window.__gates[route]; g?.held?.(); };
      if (!localStorage.getItem('loom.lastWs')) localStorage.setItem('loom.lastWs', JSON.stringify(ws));
    }, { ws: ws1.id });
    const page = await context.newPage();
    page.on('pageerror', (e) => { if (!unloadArtifact(e.message)) errors.push('exception: ' + (e.stack || e.message)); });
    page.on('console', (m) => {
      const text = m.text();
      if (m.type() === 'error' && !unloadArtifact(text) && !/WebSocket connection to .* failed|Failed to load resource/.test(text)) errors.push('console.error: ' + text);
    });
    const ev = (fn, arg) => page.evaluate(fn, arg);
    const until = async (fn, msg, arg, timeout = 15000) => {
      const t0 = Date.now(); let last;
      while (Date.now() - t0 < timeout) {
        try { last = await ev(fn, arg); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
    };
    const shot = async (name, clip) => {
      if (!SHOTS) return;
      const dir = path.join(SHOTS, engine);
      fs.mkdirSync(dir, { recursive: true });
      await page.screenshot({ path: path.join(dir, `${String(++step).padStart(2, '0')}-${name}.png`), ...(clip ? { clip } : {}) });
    };
    const centre = (sel) => ev((s) => { const el = document.querySelector(s); if (!el) return null; const r = el.getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; }, sel);
    const rowSel = (a) => `.agent-row[data-id="agent:${a.terminal}"]`;
    const agentOrder = () => ev(() => [...document.querySelectorAll('.agent-row')].map((r) => r.dataset.id.slice('agent:'.length)));
    const tabIds = () => ev(() => [...document.querySelectorAll('#center .tab')].map((t) => t.dataset.tab));
    const savedTabIds = () => ev(() => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.map((t) => t.id));
    const DIALOG = () => !!document.querySelector('.dialog[role="dialog"]');
    const toastText = () => ev(() => [...document.querySelectorAll('.toast')].map((t) => t.textContent).join(' | '));
    const pickWs = async (id) => {
      await ev((wsId) => __loom.switchWorkspace(wsId), id);
      await until((wsId) => __loom.app.wsId === wsId && document.querySelectorAll('#center .tab').length > 0, '工作区就绪', id);
    };

    await page.goto(`${base}/?t=${encodeURIComponent(info.token)}`);
    await until(() => document.documentElement.dataset.ready === '1', '页面就绪', undefined, 30000);
    await until((id) => __loom.app.wsId === id, '测试工作区', ws1.id);
    await until(() => document.querySelectorAll('.agent-row').length === 3, '三个 Agent 行');
    await until(() => document.querySelectorAll('#center .tab').length === 13, '13 个标签');

    // ---------------- ST-01 ----------------
    await ev(() => {
      const f = document.createElement('iframe');
      f.id = 'probe-frame';
      f.srcdoc = '<html style="height:100%"><body style="margin:0;height:100%;background:#345">probe</body></html>';
      Object.assign(f.style, { position: 'fixed', left: '700px', top: '600px', width: '200px', height: '120px', zIndex: 9999, border: '0' });
      // The page's CSP also covers a srcdoc frame: listen from here, on the
      // srcdoc document (not the initial about:blank one).
      f.addEventListener('load', () => { f.contentDocument.addEventListener('click', () => { window.__frameClicks++; }); window.__frameReady = true; });
      document.body.append(f);
      window.__frameClicks = 0;
      window.__sashPointer = null;
      document.querySelector('.col-sash').addEventListener('pointerdown', (e) => { window.__sashPointer = e.pointerId; }, true);
    });
    await until(() => window.__frameReady, 'iframe 载入');
    {
      const n0 = await ev(() => window.__frameClicks);
      await page.mouse.click(800, 660);
      await until((n) => window.__frameClicks > n, 'ST-01 夹具：拖动前 iframe 可点', n0, 3000);
    }
    for (const [how, endIt] of [
      ['window 失焦', () => ev(() => window.dispatchEvent(new Event('blur')))],
      ['指针捕获被收回', () => ev(() => document.querySelector('.col-sash').releasePointerCapture(window.__sashPointer))],
      ['pointercancel', () => ev(() => document.querySelector('.col-sash').dispatchEvent(new PointerEvent('pointercancel', { pointerId: window.__sashPointer, bubbles: true })))],
    ]) {
      const sash = await centre('.col-sash');
      await page.mouse.move(sash.x, sash.y);
      await page.mouse.down();
      await page.mouse.move(sash.x + 20, sash.y, { steps: 3 });
      ok(await ev(() => document.body.classList.contains('dragging')), `ST-01 拖动中 body.dragging（${how} 之前）`);
      await endIt();
      // lostpointercapture is dispatched with the next pointer event (WebKit
      // waits for one; Chromium sends it with the next frame).
      await page.mouse.move(sash.x + 24, sash.y);
      await until(() => !document.body.classList.contains('dragging'), `ST-01 ${how} 后 body.dragging 清除`, undefined, 2000);
      ok(true, `ST-01 ${how} 后 body.dragging 已清除（指针仍按着）`);
      await page.mouse.up();
      const before = await ev(() => window.__frameClicks);
      await page.mouse.click(800, 660);
      await until((n) => window.__frameClicks > n, `ST-01 ${how} 后 iframe 可点`, before, 3000);
      ok(true, `ST-01 ${how} 后 iframe 收到点击`);
    }
    await ev(() => document.getElementById('probe-frame').remove());

    // ---------------- ST-09 ----------------
    const [A, B, C] = agents;
    const orderBefore = await agentOrder();
    ok(orderBefore.join() === [A, B, C].map((a) => a.terminal).join(), 'U172 夹具：Agent 行按创建顺序（先建的在上）', orderBefore);
    const bPos = await centre(rowSel(B));
    await page.mouse.move(bPos.x, bPos.y);
    await page.mouse.move(bPos.x + 4, bPos.y);
    await ev((sel) => { window.__row = document.querySelector(sel); }, rowSel(B));
    const kept = await ev((run) => {
      const ws = __loom.app.wsId;
      const list = __loom.app.agentsByWs.get(ws);
      __loom.app.agentsByWs.set(ws, list.map((a) => (a.run === run ? { ...a, updated: new Date(Date.now() + 5000).toISOString(), usage: { ...a.usage, input: 99 } } : a)));
      __loom.sidebar.render();
      const now = document.querySelector(`.agent-row[data-id="${window.__row.dataset.id}"]`);
      const why = now === window.__row ? null : { sig: [window.__row._sig, now._sig], html: [window.__row.outerHTML, now.outerHTML] };
      return { same: now === window.__row, hover: now.matches(':hover'), why };
    }, B.run);
    ok(kept.same, 'ST-09 只改 updated/usage：悬停的 Agent 行节点不换', kept);
    const shownChange = await ev((run) => {
      const ws = __loom.app.wsId;
      __loom.app.agentsByWs.set(ws, __loom.app.agentsByWs.get(ws).map((a) => (a.run === run ? { ...a, title: '功能 | 新标题' } : a)));
      __loom.sidebar.render();
      const now = document.querySelector(`.agent-row[data-id="${window.__row.dataset.id}"]`);
      return { same: now === window.__row, text: now.textContent };
    }, B.run);
    ok(!shownChange.same && shownChange.text.includes('新标题'), 'ST-09 显示的字段变化仍然重画该行', shownChange);

    // ---------------- ST-02 ----------------
    await page.mouse.move(bPos.x + 8, bPos.y);
    // U172: a row that starts waiting for the user stays at its creation place —
    // with the pointer inside the sidebar, after it leaves, and at rest.
    await req(`/__mock/agents/${C.run}/state`, { state: 'waiting' });
    await until((t) => !!document.querySelector(`.agent-row[data-id="agent:${t}"] .st.waiting`), 'U172 C 行原地显示「等你回答」', C.terminal);
    ok((await agentOrder()).join() === orderBefore.join(), 'U172 指针在侧栏内：C 变成等你回答后行顺序不变');
    await shot('st02-held-order');
    const underPointer = await ev(({ x, y }) => document.elementFromPoint(x, y)?.closest('.agent-row')?.dataset.id, { x: bPos.x + 8, y: bPos.y });
    ok(underPointer === 'agent:' + B.terminal, 'ST-02 指针下仍是 B 行', underPointer);
    await ev((sel) => document.querySelector(sel).focus(), rowSel(A));
    await page.keyboard.press('ArrowDown');
    ok(await ev((sel) => document.activeElement === document.querySelector(sel), rowSel(B)), 'ST-02 ↓ 移到画面上的下一行');
    await page.mouse.move(900, 450); // leave the sidebar
    await sleep(2000);
    ok((await agentOrder()).join() === orderBefore.join(), 'U172 指针离开侧栏 2 s 后顺序仍不变（不把等你回答的行置顶）', await agentOrder());
    await req(`/__mock/agents/${C.run}/state`, { state: 'done' });
    await until((t) => !document.querySelector(`.agent-row[data-id="agent:${t}"] .st.waiting`), 'U172 C 行原地恢复', C.terminal);
    ok((await agentOrder()).join() === orderBefore.join(), 'U172 C 恢复后顺序仍不变');

    // ---------------- WOW-03 / WOW-06 ----------------
    // A seen question or error keeps its state color and weight on the row
    // (never weaker than an unseen done row); the pane head says why; both go
    // away with the state. Order stays (U172).
    const tokenColor = (name) => ev((n) => { const x = document.createElement('span'); x.style.color = `var(${n})`; document.body.append(x); const c = getComputedStyle(x).color; x.remove(); return c; }, name);
    const [QTEXT, ETEXT] = [await tokenColor('--agent-question-text'), await tokenColor('--agent-error-text')];
    const topicLook = (a) => ev((sel) => { const s = getComputedStyle(document.querySelector(sel + ' .agent-title-topic')); return { color: s.color, weight: Number(s.fontWeight) }; }, rowSel(a));
    const chipSel = (a) => `.pane[data-term="${a.terminal}"] .pane-agent-state`;
    const chip = (a) => ev((sel) => { const c = document.querySelector(sel); return c && !c.hidden ? { text: c.textContent, kind: c.dataset.kind, title: c.title } : null; }, chipSel(a));
    const focusedBefore = await ev(() => document.querySelector('.pane.focused')?.dataset.term || '');
    await req(`/__mock/agents/${A.run}/state`, { state: 'done' }); // A: done, not seen yet
    await req(`/__mock/agents/${C.run}/state`, { state: 'waiting', ask: { text: '要把同样的改动也应用到其他仓库吗？', options: ['是', '否'] } });
    await req(`/api/agents/${C.run}/seen`, {});
    await until((sel) => { const r = document.querySelector(sel); return r?.querySelector('.st.waiting') && !r.classList.contains('unread'); }, 'WOW-03 C 需要你且已看过', rowSel(C));
    await until((sel) => document.querySelector(sel)?.classList.contains('unread'), 'WOW-03 A 做完未看', rowSel(A));
    const [seenAsk, unseenDone] = [await topicLook(C), await topicLook(A)];
    ok(seenAsk.color === QTEXT && seenAsk.weight >= 600 && seenAsk.weight >= unseenDone.weight, 'WOW-03 看过的「需要你」行是问题橙字加粗，不弱于做完未看的行', { seenAsk, unseenDone, QTEXT });
    await ev((t) => __loom.term.focusTerminal(t), C.terminal);
    await until((sel) => { const c = document.querySelector(sel); return c && !c.hidden && c.textContent === '等你回答'; }, 'WOW-06 窗格头胶囊「需要你」', chipSel(C));
    ok((await chip(C)).kind === 'waiting' && (await chip(C)).title.includes('要把同样的改动'), 'WOW-06 「需要你」胶囊的提示写着问题', await chip(C));
    ok(await ev((sel) => document.querySelector(sel)?.hidden !== false, `.pane[data-term="${A.terminal}"] .pane-agent-state`), 'WOW-06 做完的 Agent 窗格头不加胶囊');
    await shot('wow-waiting');
    await req(`/__mock/agents/${C.run}/state`, { state: 'error', upstream: true, error: '上游 529 overloaded' });
    await until((sel) => document.querySelector(sel)?.textContent === '上游出错', 'WOW-06 胶囊换成「上游出错」', chipSel(C));
    ok((await chip(C)).kind === 'error' && (await chip(C)).title.includes('上游 529 overloaded'), 'WOW-06 出错胶囊的提示写着原始错误', await chip(C));
    await req(`/api/agents/${C.run}/seen`, {});
    await until((sel) => !document.querySelector(sel)?.classList.contains('unread'), 'WOW-03 出错行已看过', rowSel(C));
    const seenErr = await topicLook(C);
    ok(seenErr.color === ETEXT && seenErr.weight >= 600, 'WOW-03 看过的出错行是错误红字加粗', { seenErr, ETEXT });
    ok((await agentOrder()).join() === orderBefore.join(), 'U172 需要你、出错后行顺序不变');
    await shot('wow-error');
    const cChip = await centre(chipSel(C));
    await page.mouse.click(cChip.x, cChip.y);
    await until((run) => { const b = document.querySelector(`.agent-session-pane[data-run="${run}"] .agent-session-body`); const blk = b?.querySelector('.heal'); if (!blk) return false; const x = b.getBoundingClientRect(), y = blk.getBoundingClientRect(); return y.top >= x.top && y.top < x.bottom; }, 'WOW-06 点胶囊打开会话信息，出错块在视野里', C.run);
    ok(true, 'WOW-06 点胶囊打开会话信息的出错块');
    await ev(() => __loom.agents.closeDrawer());
    await until(id => __loom.term.paneOf(id).isOnScreen(), 'WOW-06 关闭会话信息后回到原会话', C.terminal);
    await req(`/__mock/agents/${C.run}/state`, { state: 'done' });
    await until((sel) => !document.querySelector(sel)?.querySelector('.st.error'), 'WOW-03 C 恢复', rowSel(C));
    await req(`/api/agents/${C.run}/seen`, {});
    await req(`/api/agents/${A.run}/seen`, {});
    await until((sel) => !document.querySelector(sel)?.classList.contains('unread'), 'WOW-03 C 恢复后已看过', rowSel(C));
    await until((sel) => document.querySelector(sel)?.hidden, 'WOW-06 恢复后胶囊消失', chipSel(C), 2000);
    const plain = await topicLook(C);
    ok(plain.color !== ETEXT && plain.color !== QTEXT && plain.weight < 600 && !(await chip(C)), 'WOW-03/06 恢复后行字和胶囊都回到平常', plain);
    if (focusedBefore) await ev((t) => __loom.term.focusTerminal(t), focusedBefore);

    // ---------------- ST-03 ----------------
    const cPos = await centre(rowSel(C));
    await page.mouse.click(cPos.x, cPos.y, { button: 'right' });
    const menu = await until(() => {
      const m = document.querySelector('.menu[role="menu"]');
      return m && [...m.querySelectorAll('[role^="menuitem"]')].map((b) => ({ label: b.dataset.itemLabel || b.textContent.trim(), danger: b.classList.contains('danger') }));
    }, 'ST-03 Agent 行右键菜单');
    const labels = menu.map((m) => m.label);
    const st03 = ['打开', '查看 Agent 会话信息', '重置状态', '打断', '重启（接着当前会话）', '复制标题', '关闭终端'].map((l) => labels.findIndex((x) => x?.includes(l)));
    ok(st03.every((v, i) => v >= 0 && (i === 0 || v > st03[i - 1])), 'ST-03 菜单项按序包含：打开、查看会话、重置状态、打断（FT13-01）、重启（FT13-02）、复制标题、关闭终端', labels);
    const ri = labels.findIndex((l) => l.includes('重命名'));
    ok(ri > 0 && ri < labels.findIndex((l) => l.includes('复制标题')), 'FT130-01 侧栏 Agent 菜单有「重命名…」，在复制标题之前、危险组之外', labels);
    ok(menu[menu.length - 1].danger && labels[labels.length - 1].includes('关闭终端'), 'ST-03 关闭终端是最后一项且为危险项');
    await shot('st03-agent-menu');
    await ev(() => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.textContent.includes('复制标题')).click());
    await until(() => /已复制标题|复制失败/.test([...document.querySelectorAll('.toast')].map((t) => t.textContent).join()), 'ST-03 复制标题有反馈');
    ok(true, 'ST-03 「复制标题」给出复制结果');
    await page.mouse.click(cPos.x, cPos.y, { button: 'right' });
    await until(() => document.querySelector('.menu[role="menu"]'), '菜单再次打开');
    await ev(() => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.textContent.includes('关闭终端')).click());
    await until(DIALOG, 'ST-03 关闭终端先确认');
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dialog[role="dialog"]'), '确认框关闭');
    ok((await agentOrder()).includes(C.terminal), 'ST-03 取消确认后 Agent 终端仍在');
    const blank = await ev(() => {
      const e = new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 10, clientY: 10 });
      document.querySelector('.sb-head').dispatchEvent(e);
      return e.defaultPrevented;
    });
    ok(blank, 'ST-03 侧栏空白处右键不弹 WebView 默认菜单');
    const searchKeeps = await ev(() => {
      const e = new MouseEvent('contextmenu', { bubbles: true, cancelable: true });
      document.querySelector('.sb-search input').dispatchEvent(e);
      return !e.defaultPrevented;
    });
    ok(searchKeeps, 'ST-03 筛选框保留系统右键菜单');
    await page.keyboard.press('Escape');

    // ---------------- FT130-01 ----------------
    const tabOf = (a) => `#center .tab[data-tab="tab-${a.terminal}"]`;
    // A real right button in Playwright WebKit (WPE) stops the page from
    // receiving later mouse input (seen with the sidebar's existing row menus
    // too, not a page effect); this block's menus open by the contextmenu
    // event the product handles, at the element's centre.
    const contextAt = (sel) => ev((q) => { const el = document.querySelector(q); const r = el.getBoundingClientRect(); el.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, button: 2, clientX: r.x + r.width / 2, clientY: r.y + r.height / 2 })); }, sel);
    const writesTo = (url) => ev((u) => window.__writes.filter((w) => w.url === u).map((w) => JSON.parse(w.body || '{}')), url);
    const renameBox = () => { const i = document.querySelector('#center .tab-rename'); return i && { placeholder: i.placeholder, value: i.value, focused: document.activeElement === i }; };
    const tabLabel = (a) => ev((sel) => document.querySelector(sel + ' .label')?.textContent || null, tabOf(a));
    const rowText = (a) => ev((sel) => document.querySelector(sel + ' .agent-title')?.textContent || null, rowSel(a));
    // Each way into the inline box, on an Agent tab.
    for (const [how, open] of [
      ['双击', async () => { const b = await centre(tabOf(C)); await page.mouse.dblclick(b.x, b.y); }],
      ['F2', async () => { await ev((sel) => document.querySelector(sel).focus(), tabOf(C)); await page.keyboard.press('F2'); }],
      ['右键「重命名」', async () => {
        await contextAt(tabOf(C));
        await until(() => document.querySelector('.menu[role="menu"]'), '标签菜单');
        await ev(() => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((x) => x.dataset.itemLabel === '重命名').click());
      }],
      ['命令面板「重命名当前 Agent」', async () => { await ev((id) => __loom.term.focusTerminal(id), C.terminal); await sleep(100); ok(await ev(() => window.loom.command('renameAgent')), 'FT130-01 命令面板有 renameAgent 且可用'); }],
    ]) {
      await open();
      const box = await until(renameBox, `FT130-01 Agent 标签${how}进入就地编辑`);
      ok(box.focused && box.placeholder === '留空恢复自动标题', `FT130-01 ${how}：编辑框获得焦点并提示留空恢复自动标题`, box);
      await page.keyboard.press('Escape');
      await until(() => !document.querySelector('#center .tab-rename'), 'Esc 取消');
    }
    // Save renames the Agent (PUT /api/agents/{run}), not the terminal; empty restores the automatic title.
    const autoTitle = await tabLabel(C);
    for (const [value, want] of [['BG155 返工', 'BG155 返工'], ['', autoTitle]]) {
      const b = await centre(tabOf(C));
      await page.mouse.dblclick(b.x, b.y);
      await until(renameBox, '编辑框');
      await page.keyboard.press('Control+A');
      if (value) await page.keyboard.type(value); else await page.keyboard.press('Delete');
      await page.keyboard.press('Enter');
      await until(async ({ sel, w }) => document.querySelector(sel + ' .label')?.textContent === w, `FT130-01 标签显示「${want}」`, { sel: tabOf(C), w: want });
      await until(async ({ sel, w }) => document.querySelector(sel + ' .agent-title')?.textContent === w, `FT130-01 侧栏行显示「${want}」`, { sel: rowSel(C), w: want });
      const puts = await writesTo('/api/agents/' + C.run);
      ok(puts.at(-1)?.title === value, `FT130-01 保存「${value || '空'}」走 PUT /api/agents/{run}`, puts);
    }
    ok(!(await writesTo('/api/terminals/' + C.terminal)).length, 'FT130-01 Agent 改名没有写终端标题');
    // An Agent tab whose summary has not arrived yet still renames the Agent.
    await ev((run) => { window.__heldCard = __loom.app.agents.get(run); __loom.app.agents.delete(run); }, C.run);
    {
      const b = await centre(tabOf(C)); await page.mouse.dblclick(b.x, b.y);
      await until(renameBox, '编辑框');
      await page.keyboard.press('Control+A'); await page.keyboard.type('未到摘要'); await page.keyboard.press('Enter');
      await until(async (u) => window.__writes.some((w) => w.url === u && JSON.parse(w.body).title === '未到摘要'), 'FT130-01 摘要未到时仍改 Agent', '/api/agents/' + C.run, 5000);
      ok(!(await writesTo('/api/terminals/' + C.terminal)).length, 'FT130-01 摘要未到时不退回终端标题');
      // The summary arrives: later sections need C known as an Agent again.
      await ev((run) => { __loom.app.agents.set(run, window.__heldCard); }, C.run);
    }
    // Sidebar row: 重命名… opens the dialog; a failed save keeps the old name and can be retried.
    const renameFromRow = async (a, value) => {
      await contextAt(rowSel(a));
      await until(() => document.querySelector('.menu[role="menu"]'), '行菜单');
      await ev(() => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((x) => x.dataset.itemLabel.startsWith('重命名')).click());
      await until(() => document.querySelector('.dialog input.text'), 'FT130-01 侧栏改名对话框');
      await ev((v) => { const i = document.querySelector('.dialog input.text'); i.value = v; }, value);
      await ev(() => [...document.querySelectorAll('.dialog button')].find((x) => x.textContent === '确定').click());
    };
    const beforeB = await rowText(B);
    await ev(() => { window.__gates['PUT /api/agents/:id'] = { fail: 1 }; });
    await renameFromRow(B, '失败一次');
    await until(() => /重命名失败/.test([...document.querySelectorAll('.toast')].map((t) => t.textContent).join()), 'FT130-01 注入失败：提示重命名失败');
    await ev(() => __loom.sidebar.render());
    ok((await rowText(B)) === beforeB, 'FT130-01 失败后侧栏行保持原名（重画后也是）', await rowText(B));
    await renameFromRow(B, '侧栏改名');
    await until(async ({ sel, w }) => document.querySelector(sel + ' .agent-title')?.textContent === w, 'FT130-01 重试后侧栏行显示新名', { sel: rowSel(B), w: '侧栏改名' });
    await until(async ({ sel, w }) => document.querySelector(sel + ' .label')?.textContent === w, 'FT130-01 标签同步新名', { sel: tabOf(B), w: '侧栏改名' });
    ok((await writesTo('/api/agents/' + B.run)).map((x) => x.title).join('|') === '失败一次|侧栏改名', 'FT130-01 侧栏改名两次请求都走 Agent 接口');
    // A plain shell tab: the palette command is not offered.
    await ev(() => __loom.term.focusTab(4));
    await sleep(100);
    ok(!(await ev(() => window.loom.command('renameAgent'))), 'FT130-01 当前是普通终端时「重命名当前 Agent」不可用');


    // ---------------- ST-05 ----------------
    const strip = () => ev(() => {
      const s = document.querySelector('#center .tabs'); const r = s.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, scrollLeft: s.scrollLeft, scrollWidth: s.scrollWidth, clientWidth: s.clientWidth,
        widths: [...s.querySelectorAll('.tab')].map((t) => Math.round(t.getBoundingClientRect().width)) };
    });
    const st0 = await strip();
    ok(st0.scrollWidth > st0.clientWidth && st0.widths.every((w) => w === 128), 'ST-05 13 个标签：先收缩到最小 128px，再滚动', st0);
    // Every shrunk tab keeps its own × inside its box, even a crowded one
    // (status, unread bell, pane count); otherwise the next tab covers it.
    const crowd = await ev(() => { const t = document.querySelector('#center .tab'); t.classList.add('unread'); t.querySelector('.close').before(Object.assign(document.createElement('span'), { className: 'n', textContent: '×3' })); return t.dataset.tab; });
    const xs = await ev(() => [...document.querySelectorAll('#center .tab')].filter((t) => t.getBoundingClientRect().right <= document.querySelector('#center .tabs').getBoundingClientRect().right).map((t) => {
      const tr = t.getBoundingClientRect(), b = t.querySelector('.close').getBoundingClientRect();
      const hit = document.elementFromPoint(b.x + b.width / 2, b.y + b.height / 2);
      return { tab: t.dataset.tab, inside: b.left >= tr.left && b.right <= tr.right + 0.5, own: !!hit && t.querySelector('.close').contains(hit) };
    }));
    ok(xs.length > 2 && xs.every((x) => x.inside && x.own), 'ST-05 收缩后每个标签的 × 都在自己框内且点得到（含挤满的标签）', xs.filter((x) => !x.inside || !x.own));
    await ev((id) => { const t = document.querySelector(`#center .tab[data-tab="${CSS.escape(id)}"]`); t.classList.remove('unread'); t.querySelector('.n')?.remove(); }, crowd);
    await shot('st05-shrunk-strip');
    await ev(() => { document.querySelector('#center .tabs').scrollLeft = 0; });
    await page.mouse.move(st0.left + 100, (st0.top + st0.bottom) / 2);
    await page.mouse.wheel(0, 240);
    await until(() => document.querySelector('#center .tabs').scrollLeft > 100, 'ST-05 纵向滚轮横向滚动标签栏', undefined, 3000);
    ok(true, 'ST-05 纵向滚轮让标签栏横向滚动');
    // The current tab stays in view when the strip's width changes.
    await page.keyboard.press('Escape');
    await ev(() => __loom.term.focusTab(13));
    await until(() => document.querySelector('#center .tab[aria-selected="true"]') === [...document.querySelectorAll('#center .tab')].pop(), '最后一个标签为当前');
    await ev(() => { document.querySelector('#center .tabs').scrollLeft = 0; });
    await ev(() => { const sash = document.querySelector('.col-sash'); sash.focus(); for (let i = 0; i < 6; i++) sash.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true })); });
    const visible = () => {
      const s = document.querySelector('#center .tabs').getBoundingClientRect(), t = document.querySelector('#center .tab[aria-selected="true"]').getBoundingClientRect();
      return t.left >= s.left - 1 && t.right <= s.right + 1;
    };
    await until(visible, 'ST-05 侧栏变宽后当前标签仍在可视区', undefined, 3000);
    ok(true, 'ST-05 标签栏宽度变化后当前标签仍可见');

    // ---------------- ST-07 ----------------
    await ev(() => { const sash = document.querySelector('.col-sash'); for (let i = 0; i < 6; i++) sash.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true })); });
    await ev(() => __loom.term.focusTab(1));
    await ev(() => { document.querySelector('#center .tabs').scrollLeft = 0; });
    await sleep(100);
    const tabBox = (id) => ev((t) => { const r = document.querySelector(`#center .tab[data-tab="${CSS.escape(t)}"]`).getBoundingClientRect(); return { x: r.x, y: r.y, w: r.width, h: r.height }; }, id);
    const order0 = await tabIds();
    ok(order0.join() === (await savedTabIds()).join(), 'ST-07 夹具：画面顺序即布局顺序');
    // A press that moves less than the slop is a click, not a drag. WOW-10
    // raised the shrunk minimum 96 -> 128px, shifting the logo/status/close
    // glyphs inside each tab; pick a point that lands on the tab body itself,
    // not on an inner button (status opens the team view, × closes).
    const clickOnTabBody = (id) => ev((t) => {
      const el = document.querySelector(`#center .tab[data-tab="${CSS.escape(t)}"]`);
      const r = el.getBoundingClientRect(), cy = r.y + r.height / 2;
      for (let x = r.right - 14; x > r.left + 8; x -= 4) {
        const n = document.elementFromPoint(x, cy);
        if (n && el.contains(n) && !n.closest('button')) return { x, y: cy };
      }
      return null;
    }, id);
    const p4 = await clickOnTabBody(order0[2]);
    ok(p4, 'ST-07 夹具：标签本体上有点可点（不落在内部按钮）', p4);
    await page.mouse.move(p4.x, p4.y);
    await page.mouse.down();
    await page.mouse.move(p4.x + 2, p4.y + 1);
    await page.mouse.up();
    await until((id) => document.querySelector('#center .tab[aria-selected="true"]')?.dataset.tab === id, 'ST-07 小于阈值：按点击处理，激活该标签', order0[2], 3000);
    ok((await tabIds()).join() === order0.join(), 'ST-07 小于 4px 的移动不改顺序');
    // Drag tab 1 past tab 3.
    const b1 = await tabBox(order0[1]), b3 = await tabBox(order0[3]);
    await page.mouse.move(b1.x + b1.w / 2, b1.y + b1.h / 2);
    await page.mouse.down();
    await page.mouse.move(b3.x + b3.w * 0.8, b3.y + b3.h / 2, { steps: 12 });
    const mark = await ev(() => ({ dragging: !!document.querySelector('.tab.tab-dragging'), mark: document.querySelector('.tab.drop-before, .tab.drop-after')?.dataset.tab || null }));
    ok(mark.dragging && mark.mark === order0[4], 'ST-07 拖动中：源标签变淡，插入标记在第 5 个标签前', mark);
    await shot('st07-strip-drag');
    await shot('st07-strip-drag-zoom', { x: 340, y: 0, width: 600, height: 40 });
    ok(await ev(() => !getSelection()?.toString()), 'ST-07 拖动不留下文字选区');
    await page.mouse.up();
    const want = [order0[0], order0[2], order0[3], order0[1], ...order0.slice(4)];
    await until((w) => [...document.querySelectorAll('#center .tab')].map((t) => t.dataset.tab).join() === w, 'ST-07 松开后顺序改变', want.join(), 3000);
    ok((await savedTabIds()).join() === want.join(), 'ST-07 新顺序写进布局（ctx.tabs）');
    ok(!(await ev(() => document.querySelector('.tab.tab-dragging, .tab.drop-before, .tab.drop-after, .pane-drop'))), 'ST-07 松开后拖动痕迹清除');
    // Keyboard: Ctrl+Shift+→ moves the focused tab one place right.
    await ev((id) => { __loom.term.focusTab(1); document.querySelector(`#center .tab[data-tab="${CSS.escape(id)}"]`).focus(); }, want[0]);
    await page.keyboard.press('Control+Shift+ArrowRight');
    const want2 = [want[1], want[0], ...want.slice(2)];
    await until((w) => [...document.querySelectorAll('#center .tab')].map((t) => t.dataset.tab).join() === w, 'ST-07 Ctrl+Shift+→ 右移标签', want2.join(), 3000);
    ok(await ev((id) => document.activeElement?.dataset.tab === id, want[0]), 'ST-07 键盘移动后焦点仍在该标签');
    // A cancelled drag (window blur) changes nothing.
    const c0 = await tabBox(want2[0]), c2 = await tabBox(want2[2]);
    await page.mouse.move(c0.x + c0.w / 2, c0.y + c0.h / 2);
    await page.mouse.down();
    await page.mouse.move(c2.x + c2.w * 0.8, c2.y + c2.h / 2, { steps: 8 });
    await ev(() => window.dispatchEvent(new Event('blur')));
    await page.mouse.up();
    await sleep(200);
    ok((await tabIds()).join() === want2.join() && !(await ev(() => document.body.classList.contains('tab-drag'))), 'ST-07 拖动中失焦：放弃拖动，顺序不变');
    // Dock: drag a tab into the right half of the pane on screen.
    await ev(() => __loom.term.focusTab(1));
    await sleep(150);
    const host = want2[0], guest = want2[2];
    const paneBox = await ev(() => { const r = document.querySelector('.term-tabview:not([hidden]) .pane').getBoundingClientRect(); return { x: r.x, y: r.y, w: r.width, h: r.height }; });
    const g = await tabBox(guest);
    await page.mouse.move(g.x + g.w / 2, g.y + g.h / 2);
    await page.mouse.down();
    await page.mouse.move(paneBox.x + paneBox.w * 0.9, paneBox.y + paneBox.h / 2, { steps: 12 });
    const pd = await ev(() => { const d = document.querySelector('.pane-drop'); return d && { w: parseFloat(d.style.width), l: parseFloat(d.style.left) }; });
    ok(pd && Math.abs(pd.w - paneBox.w / 2) < 2 && Math.abs(pd.l - (paneBox.x + paneBox.w / 2)) < 2, 'ST-07 拖到窗格右侧：预览占右半边', { pd, paneBox });
    await shot('st07-pane-dock-preview');
    await page.mouse.up();
    await until((gid) => !document.querySelector(`#center .tab[data-tab="${CSS.escape(gid)}"]`), 'ST-07 并入后源标签消失', guest, 3000);
    const docked = await ev((hid) => {
      const tab = __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find((t) => t.id === hid);
      return { split: tab.tree.d, panes: document.querySelectorAll('.term-tabview:not([hidden]) .pane').length, active: __loom.app.ui.contexts[__loom.app.ui.ctx].active };
    }, host);
    ok(docked.split === 'h' && docked.panes === 2 && docked.active === host, 'ST-07 跨窗格：拖入的终端在当前标签右侧拆分', docked);
    await shot('st07-docked');
    // The order survives a reload (it lives in the saved layout).
    const beforeReload = await tabIds();
    unloading = true;
    await page.reload();
    await until(() => document.documentElement.dataset.ready === '1' && document.querySelectorAll('#center .tab').length > 0, '重新载入');
    unloading = false;
    await until((w) => [...document.querySelectorAll('#center .tab')].map((t) => t.dataset.tab).join() === w, 'ST-07 重新载入后顺序不变', beforeReload.join(), 8000);
    ok(true, 'ST-07 重新载入后标签顺序与拆分保持');

    // ---------------- FT19-01 ----------------
    // The three Agents' tabs; C shares its tab with shell sh0 (docked above).
    const layout = () => ev(() => JSON.parse(JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.map(({ id, tree, focus }) => ({ id, tree, focus })))));
    const shown = () => ev(() => [...document.querySelectorAll('.term-tabview:not([hidden]) .pane')].map((p) => {
      const r = p.getBoundingClientRect();
      return { pane: p.dataset.pane, x: Math.round(r.x), y: Math.round(r.y), w: Math.round(r.width), h: Math.round(r.height) };
    }));
    const openTabMenu = (id) => page.locator(`#center .tab[data-tab=${JSON.stringify(id)}]`).click({ button: 'right' });
    const tabMenuItem = async (id, label) => {
      await openTabMenu(id);
      await until(() => document.querySelector('.menu[role="menu"]'), `${label} 所在的标签菜单`);
      await ev((l) => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((x) => x.textContent.trim() === l).click(), label);
    };
    const poll = async (fn, msg, timeout = 5000) => { const t0 = Date.now(); let v; while (!(v = await fn()) && Date.now() - t0 < timeout) await sleep(50); if (!v) throw new Error('等待超时：' + msg); return v; };
    // A real pointer on the tab's ×, then away from the strip (the strip keeps the closing width while the pointer is in it).
    const closeX19 = async (id) => {
      const r = await ev((t) => { const b = document.querySelector(`#center .tab[data-tab="${CSS.escape(t)}"] .close`).getBoundingClientRect(); return { x: b.x + b.width / 2, y: b.y + b.height / 2 }; }, id);
      await page.mouse.move(r.x, r.y); await page.mouse.click(r.x, r.y); await page.mouse.move(700, 500);
    };
    const activeId = () => ev(() => __loom.app.ui.contexts[__loom.app.ui.ctx].active);
    const agentKeys = agents.map((a) => 'terminal:' + a.terminal);
    const before19 = await layout();
    const leafList = (n) => (n.k ? [`${n.k}:${n.id}`] : [...leafList(n.a), ...leafList(n.b)]);
    const tabWith = (k) => before19.find((t) => leafList(t.tree).includes(k));
    const inOrder = before19.flatMap((t) => leafList(t.tree)).filter((k) => agentKeys.includes(k));
    const [tabA, tabB, tabC] = agentKeys.map(tabWith);
    ok(inOrder.length === 3 && leafList(tabA.tree).length === 1 && leafList(tabB.tree).length === 1 && leafList(tabC.tree).length === 2, 'FT19 夹具：A、B 各占一个标签，C 与 sh0 拆分同一标签', before19.slice(0, 3));
    // The background queue connects every terminal after the reload; start counting once every
    // stream is open. A socket that exists but is still connecting is not enough: Chromium runs
    // one WebSocket handshake per host at a time, and Playwright reports a queued socket
    // ('websocket' event) only when its handshake starts, i.e. after the listener below.
    await until(() => __loom.term.allPanes().filter((x) => x.kind === 'terminal' && x.ctx === __loom.app.ui.ctx).every((x) => x.sock?.state === 'open'), 'FT19 夹具：所有终端流已打开', undefined, 20000);
    const net = [];
    page.on('request', (r) => { if (r.method() !== 'GET' && /\/api\/terminals/.test(r.url())) net.push(r.method() + ' ' + new URL(r.url()).pathname); });
    page.on('websocket', (w) => { if (/\/api\/terminals\//.test(w.url())) net.push('WS ' + new URL(w.url()).pathname); });
    await ev(() => __loom.term.focusTab(1));
    await until((k) => document.querySelector(`.pane[data-pane="${CSS.escape(k)}"] .xterm`), 'FT19 夹具：C 的终端已打开', agentKeys[2]);
    await ev((ks) => { window.__paneA = document.querySelector(`.pane[data-pane="${CSS.escape(ks[0])}"]`); window.__xtC = document.querySelector(`.pane[data-pane="${CSS.escape(ks[2])}"] .xterm`); }, agentKeys);
    // Palette entry.
    await ev(() => __loom.term.focusTab(1));
    await page.keyboard.press('Control+Shift+P');
    await until(() => document.querySelector('.palette input'), 'FT19 命令面板');
    await page.keyboard.type('平铺显示');
    await until(() => [...document.querySelectorAll('.palette [role="option"]')].some((o) => o.textContent.includes('平铺显示同一任务的全部 Agent')), 'FT19 面板里有「平铺显示同一任务的全部 Agent」');
    await page.keyboard.press('Enter');
    const tileTab = await until(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; const t = c.tabs.find((x) => x.tile); return t && c.active === t.id && t.id; }, 'FT19 平铺标签成为当前标签');
    const grid = await poll(async () => { const s = await shown(); return s.length === 3 && s.every((r) => r.w > 0) && s; }, 'FT19 平铺标签显示 3 个窗格');
    const [g0, g1, g2] = grid;
    ok(grid.map((r) => r.pane).join() === inOrder.join(), 'FT19 三个 Agent 按标签顺序排开', grid);
    ok(g0.y === g1.y && Math.abs(g0.w - g1.w) <= 2 && g2.y > g0.y && Math.abs(g2.w - (g0.w + g1.w)) <= 12 && Math.abs(g0.h - g2.h) <= 2, 'FT19 3 个：2×2 网格（上排两格等宽，下排一格占满）', grid);
    const after19 = await layout();
    const restC = after19.find((t) => t.id === tabC.id);
    ok(!after19.some((t) => t.id === tabA.id || t.id === tabB.id) && restC && leafList(restC.tree).join() === leafList(tabC.tree).filter((k) => k !== agentKeys[2]).join(), 'FT19 A、B 的空标签消失，C 的标签只剩 sh0', after19.map((t) => t.id));
    ok(after19.findIndex((t) => t.id === tileTab) === before19.findIndex((t) => t.id === tabC.id) + 1 || after19.findIndex((t) => t.id === tileTab) === 0, 'FT19 平铺标签在第一个来源标签的位置', after19.map((t) => t.id));
    ok(await ev((ks) => document.querySelector(`.pane[data-pane="${CSS.escape(ks[0])}"]`) === window.__paneA && document.querySelector(`.pane[data-pane="${CSS.escape(ks[2])}"] .xterm`) === window.__xtC, agentKeys), 'FT19 终端是移过来的（同一个窗格和 xterm 节点），没有重建');
    await shot('ft19-tiled');
    // Equalize from the tab menu after a divider drag.
    const sash = await ev(() => { const r = document.querySelector('.term-tabview:not([hidden]) .split.v > .pane-divider').getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; });
    await page.mouse.move(sash.x, sash.y); await page.mouse.down(); await page.mouse.move(sash.x, sash.y + 150, { steps: 6 }); await page.mouse.up();
    const dragged = await shown();
    ok(dragged[2].h < g2.h - 100, 'FT19 夹具：拖动分隔条后上下不等高', dragged);
    await tabMenuItem(tileTab, '均分窗格');
    const t0e = Date.now(); while (Math.abs((await shown())[2].h - g2.h) > 1 && Date.now() - t0e < 3000) await sleep(50);
    ok(Math.abs((await shown())[2].h - g2.h) <= 1, 'FT19 均分窗格：恢复等高', await shown());
    ok(true, 'FT19 标签菜单「均分窗格」把比例重置为均分');
    // Close: 保持平铺 keeps everything.
    await closeX19(tileTab);
    await until(DIALOG, 'FT19 关闭平铺标签先询问');
    const btns = await ev(() => [...document.querySelectorAll('.dialog footer button')].map((b) => b.textContent));
    ok(btns.join('|') === '保持平铺|结束并关闭|放回原处', 'FT19 询问：保持平铺 / 结束并关闭 / 放回原处', btns);
    await shot('ft19-close-ask');
    await ev(() => [...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '保持平铺').click());
    await until(() => !document.querySelector('.dialog'), '询问关闭');
    ok((await layout()).some((t) => t.id === tileTab), 'FT19 「保持平铺」：平铺标签还在');
    // 放回原处 restores the tabs, their order, trees and ratios.
    await closeX19(tileTab);
    await until(DIALOG, 'FT19 再次询问');
    await ev(() => [...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '放回原处').click());
    await until((w) => JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.map(({ id, tree, focus }) => ({ id, tree, focus }))) === w, 'FT19 放回原处：标签、顺序、拆分和比例与平铺前相同', JSON.stringify(before19), 3000);
    ok(await activeId() === tabWith(grid[0].pane).id, 'FT19 放回后显示焦点窗格原来的标签', await activeId());
    ok((await tabIds()).join() === before19.map((t) => t.id).join(), 'FT19 标签栏与布局一致');
    ok(!net.length, 'FT19 平铺与放回没有新建/关闭终端，也没有重连终端流', net);
    // Tile again; the layout is rebuilt (A ended on the server, the list is
    // re-read) while the close question is open; 放回原处 then puts back what is left.
    await ev(() => __loom.term.focusTab(1));
    ok(await ev(() => window.loom.command('tileAgents')), 'FT19 Mac 菜单入口 loom.command(tileAgents)');
    const tile2 = await until(() => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find((x) => x.tile)?.id, 'FT19 再次平铺');
    unloading = true; // a fetch the reload cancels (e.g. /api/timezone) is WebKit's unload artifact, as for ST-07
    await page.reload();
    await until(() => document.documentElement.dataset.ready === '1' && document.querySelectorAll('#center .tab').length > 0, '重新载入');
    unloading = false;
    await until((id) => __loom.app.ui.contexts[__loom.app.ui.ctx]?.tabs.find((x) => x.id === id)?.tile?.from?.length === 3, 'FT19 重新载入后平铺标签和来处记录都在', tile2, 8000);
    ok(true, 'FT19 平铺标签和来处记录随布局保存');
    await closeX19(tile2);
    await until(DIALOG, 'FT19 询问（第三次）');
    await req(`/api/terminals/${A.terminal}`, undefined, 'DELETE');
    const list = await req(`/api/terminals?ws=${ws1.id}`, undefined, 'GET');
    ok(await ev((l) => __loom.term.showWorkspace(l), list), 'FT19 询问期间布局按新的终端列表重建');
    await ev(() => [...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '放回原处').click());
    const back2 = await until(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; return !c.tabs.some((t) => t.tile) && c.tabs.map((t) => t.id); }, 'FT19 询问期间布局变了：放回原处照样生效', undefined, 3000);
    ok(back2.join() === before19.filter((t) => t !== tabA).map((t) => t.id).join(), 'FT19 B、C 回到原处，已结束的 A 不再出现', { back2, want: before19.filter((t) => t !== tabA).map((t) => t.id), tabs: [tabA.id, tabB.id, tabC.id] });
    // 结束并关闭: one question for the whole tile tab, both Agents end.
    await ev(() => window.loom.command('tileAgents'));
    const tile2b = await until(() => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find((x) => x.tile)?.id, 'FT19 两个 Agent 平铺');
    const two = await poll(async () => { const s = await shown(); return s.length === 2 && s.every((r) => r.w > 0) && s; }, 'FT19 2 个窗格');
    ok(two[0].y === two[1].y && Math.abs(two[0].w - two[1].w) <= 2, 'FT19 2 个：左右等分（2×1）', two);
    await tabMenuItem(tile2b, '放回原处');
    await until((w) => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.map((t) => t.id).join() === w, 'FT19 标签菜单「放回原处」', back2.join(), 3000);
    ok(true, 'FT19 标签菜单「放回原处」不问直接放回');
    await ev(() => window.loom.command('tileAgents'));
    const tile3 = await until(() => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find((x) => x.tile)?.id, 'FT19 再平铺');
    await ev(() => { window.__dialogs = 0; window.__dlgObs = new MutationObserver((ms) => { for (const m of ms) for (const n of m.addedNodes) if (n.nodeType === 1 && (n.matches('.dialog') || n.querySelector('.dialog'))) window.__dialogs++; }); window.__dlgObs.observe(document.body, { childList: true, subtree: true }); });
    await closeX19(tile3);
    await until(DIALOG, 'FT19 询问（结束）');
    ok(/「.*」、「.*」 还在运行/.test(await ev(() => document.querySelector('.dialog .body').textContent)), 'FT19 询问里写明哪些还在运行');
    await ev(() => [...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '结束并关闭').click());
    await until((id) => !__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.some((t) => t.id === id || JSON.stringify(t.tree).includes(id)), 'FT19 结束并关闭：平铺标签与两个 Agent 都没了', tile3, 8000);
    ok(await ev(() => { window.__dlgObs.disconnect(); return window.__dialogs; }) === 1, 'FT19 结束并关闭只问一次', await ev(() => window.__dialogs));
    ok(net.filter((n) => n.startsWith('DELETE')).length === 2, 'FT19 两个 Agent 终端各关闭一次', net);
    await ev(() => window.loom.command('tileAgents'));
    await until(() => /没有运行中的 Agent/.test([...document.querySelectorAll('.toast')].map((t) => t.textContent).join()), 'FT19 没有 Agent 时提示');
    ok(true, 'FT19 没有 Agent 时平铺给出原因');

    // ---------------- FT156-01 ----------------
    // Two Agents tiled; a third starts afterwards in its own tab.
    // Started the way the ＋ menu starts one (newAgent opens its own tab).
    const newAgent = () => ev(async () => (await __loom.term.newAgent('claude'))?.id);
    const D = await newAgent(), E = await newAgent();
    ok(!!D && !!E, 'FT156 夹具：D、E 起在各自的标签里', [D, E]);
    await ev(() => window.loom.command('tileAgents'));
    const tile4 = await until(() => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find((x) => x.tile)?.id, 'FT156 平铺 D、E');
    const joinBtn = () => ev(() => { const b = document.querySelector('.tile-join'); return b && { hidden: b.hidden, text: b.textContent.trim(), disabled: b.disabled }; });
    ok((await joinBtn())?.hidden === true, 'FT156 没有新 Agent 时不显示「加入平铺」', await joinBtn());
    const F = await newAgent();
    await until((id) => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.some((t) => !t.tile && JSON.stringify(t.tree).includes(id)), 'FT156 F 起在自己的标签里（不自动挪进平铺）', F, 10000);
    await until(() => { const b = document.querySelector('.tile-join'); return b && !b.hidden && b.textContent.trim() === '加入平铺'; }, 'FT156 标签栏出现「加入平铺」', undefined, 5000);
    ok(!(await ev((id) => JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.find((t) => t.tile).tree).includes(id), F)), 'FT156 只出按钮，不抢布局');
    await shot('ft156-join-button');
    const jb = await ev(() => { const r = document.querySelector('.tile-join').getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; });
    // Between the paint and the click F ends (no repaint yet): the click
    // re-reads the list, moves nothing and says why.
    const tabsBeforeJoin = await layout();
    // A repaint may hide the button first; click the painted element itself.
    await ev((id) => { __loom.term.paneOf(id).info.alive = false; document.querySelector('.tile-join').click(); }, F);
    await until(() => /没有要加入平铺的 Agent/.test([...document.querySelectorAll('.toast')].map((t) => t.textContent).join()), 'FT156 点击时列表已变：提示');
    ok(JSON.stringify(await layout()) === JSON.stringify(tabsBeforeJoin), 'FT156 点击时 F 已结束：布局不动');
    await ev((id) => { __loom.term.paneOf(id).info.alive = true; __loom.term.refreshTabs(); }, F);
    await until(() => { const b = document.querySelector('.tile-join'); return b && !b.hidden; }, 'FT156 按钮重新出现');
    await page.mouse.click(jb.x, jb.y);
    await until((id) => __loom.app.ui.contexts[__loom.app.ui.ctx].active === id, 'FT156 加入后显示平铺标签', tile4);
    const grid3 = await poll(async () => { const s = await shown(); return s.length === 3 && s.every((r) => r.w > 0) && s; }, 'FT156 平铺里 3 个窗格');
    const [q0, q1, q2] = grid3;
    ok(grid3.some((r) => r.pane === 'terminal:' + F) && q0.y === q1.y && Math.abs(q0.w - q1.w) <= 2 && q2.y > q0.y && Math.abs(q0.h - q2.h) <= 2, 'FT156 F 加入后按 3 个重排为均分网格', grid3);
    ok((await joinBtn()).hidden, 'FT156 加入后按钮消失');
    ok(!(await ev((id) => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.some((t) => !t.tile && JSON.stringify(t.tree).includes(id)), F)), 'FT156 F 原来的空标签已移走');
    // E's CLI ends (Ctrl+D on an empty line): its pane head offers 移出平铺.
    const leaveChip = (id) => ev((t) => { const b = document.querySelector(`.pane[data-term="${t}"] .tile-leave`); return !!b && !b.hidden && b.getBoundingClientRect().width > 0; }, id);
    ok(!(await leaveChip(E)), 'FT156 运行中的 Agent 没有「移出平铺」');
    await req(`/api/terminals/${E}/input`, { data: '\x04' });
    await until((id) => { const b = document.querySelector(`.pane[data-term="${id}"] .tile-leave`); return b && !b.hidden && b.getBoundingClientRect().width > 0; }, 'FT156 退出的 Agent 窗格头出现「移出平铺」', E, 8000);
    await shot('ft156-leave-chip');
    const lc = await ev((id) => { const r = document.querySelector(`.pane[data-term="${id}"] .tile-leave`).getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; }, E);
    await page.mouse.click(lc.x, lc.y);
    const two156 = await poll(async () => { const s = await shown(); return s.length === 2 && !s.some((r) => r.pane === 'terminal:' + E) && s; }, 'FT156 移出后平铺剩 2 个');
    ok(Math.abs(two156[0].w - two156[1].w) <= 2 || Math.abs(two156[0].h - two156[1].h) <= 2, 'FT156 移出后其余窗格保持均分', two156);
    ok(await ev((id) => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.some((t) => !t.tile && JSON.stringify(t.tree).includes(id)), E), 'FT156 退出的 Agent 回到自己的标签（输出还在）');
    // 放回原处 still sends D and F home; nothing is left in a tile tab.
    await tabMenuItem(tile4, '放回原处');
    await until(() => !__loom.app.ui.contexts[__loom.app.ui.ctx].tabs.some((t) => t.tile), 'FT156 放回原处照常');
    ok(await ev((ids) => ids.every((id) => __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.some((t) => JSON.stringify(t.tree).includes(id))), [D, F]), 'FT156 D 和后加入的 F 都回到各自的标签');
    // Leave the strip as ST-06 expects it: D, E, F end and the list is re-read.
    for (const id of [D, E, F]) await req(`/api/terminals/${id}`, undefined, 'DELETE');
    await ev((l) => __loom.term.showWorkspace(l), await req(`/api/terminals?ws=${ws1.id}`, undefined, 'GET'));
    await until((ids) => !ids.some((id) => document.querySelector(`#center .tab[data-tab="tab-${id}"]`)), 'FT156 夹具清理', [D, E, F], 5000);

    // ---------------- ST-06 ----------------
    const ids6 = await tabIds();
    await openTabMenu(ids6[2]);
    const tm = await until(() => {
      const m = document.querySelector('.menu[role="menu"]');
      return m && [...m.querySelectorAll('[role^="menuitem"]')].map((b) => ({ label: b.textContent.trim(), danger: b.classList.contains('danger'), disabled: b.getAttribute('aria-disabled') === 'true' }));
    }, 'ST-06 标签右键菜单');
    const tl = tm.map((m) => m.label);
    ok(tl.some((l) => l.includes('重新打开关闭的终端')), 'ST-06 菜单有「重新打开关闭的终端」', tl);
    // FT156-02: no live Agent here (FT19 ended them all): greyed out, not hidden.
    ok(tm.some((m) => m.label === '平铺这个任务的 Agent' && m.disabled), 'FT156-02 没有 Agent 时「平铺这个任务的 Agent」灰掉', tl);
    ok(tm.slice(-3).map((m) => m.label).join('|') === '关闭标签|关闭其他标签|关闭右侧标签' && tm.slice(-3).every((m) => m.danger), 'ST-06 关闭、关闭其他、关闭右侧是最后一组危险项', tl);
    await shot('st06-tab-menu');
    let dialogs = 0;
    await ev(() => { window.__dialogs = 0; new MutationObserver((ms) => { for (const m of ms) for (const n of m.addedNodes) if (n.nodeType === 1 && (n.matches('.dialog') || n.querySelector('.dialog'))) window.__dialogs++; }).observe(document.body, { childList: true, subtree: true }); });
    await ev(() => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.textContent.trim() === '关闭右侧标签').click());
    await until(DIALOG, 'ST-06 关闭右侧：一次合并确认');
    const body6 = await ev(() => document.querySelector('.dialog .body').textContent);
    ok(ids6.slice(3).length > 1 && /「.*」、「/.test(body6), 'ST-06 确认里列出仍在运行的终端', body6.slice(0, 120));
    await ev(() => [...document.querySelectorAll('.dialog button')].find((b) => b.textContent.includes('结束并关闭')).click());
    await until((n) => document.querySelectorAll('#center .tab').length === n, 'ST-06 右侧标签全部关闭', 3, 8000);
    dialogs = await ev(() => window.__dialogs);
    ok(dialogs === 1, 'ST-06 只问了一次', dialogs);
    ok((await tabIds()).join() === ids6.slice(0, 3).join(), 'ST-06 左侧三个标签保留');
    // FT46-01: the tabs closed together are one 最近关闭 row; expanded, one
    // member reopens on its own.
    await ev(() => window.loom.command('recentlyClosed'));
    await until(() => document.querySelector('.dialog .closed-batch'), 'FT46-01 最近关闭列表');
    const rowsTxt = await ev(() => [...document.querySelectorAll('.dialog .session-list > [role="listitem"]')].map((r) => r.querySelector('.nm').textContent));
    ok(rowsTxt[0] === `${ids6.length - 3} 个终端 · 关闭右侧标签`, 'FT46-01 一起关闭的折成一行', rowsTxt);
    await ev(() => document.querySelector('.dialog .closed-expand').click());
    await ev(() => document.querySelector('.dialog .closed-members .closed-row').click());
    await until(() => document.querySelectorAll('#center .tab').length === 4 && !document.querySelector('.dialog'), 'FT46-01 展开后单选重开一个', undefined, 8000);
    ok(true, 'FT46-01 展开后单独重新打开其中一个');
    // Four tabs in a strip narrower than 4 × 220px: they shrink to equal
    // widths first. With WOW-10's 128px floor four of them may still exceed
    // a short strip; then it scrolls (instead of squeezing titles to a glyph),
    // keeping the active tab in view.
    const st4 = await strip();
    const full = st4.widths.length * 220 > st4.clientWidth + 1;
    const fitted = st4.scrollWidth <= st4.clientWidth + 1;
    ok(st4.widths.length === 4 && full && st4.widths.every((w) => w === st4.widths[0] && w >= 128 && w < 220), 'ST-05 标签不多时先均匀收缩', st4);
    if (fitted) ok(st4.scrollLeft <= 1, 'ST-05 收缩后放得下：不滚动', st4);
    else {
      const activeVisible = await ev(() => { const s = document.querySelector('#center .tabs').getBoundingClientRect(), t = document.querySelector('#center .tab[aria-selected="true"]').getBoundingClientRect(); return t.left >= s.left - 1 && t.right <= s.right + 1; });
      ok(activeVisible, 'ST-05 4×128 仍超出短条：可滚动且当前标签在视口内', st4);
    }
    // The rest of the batch comes back with one menu click, at the recorded positions.
    await ev(() => { document.querySelector('#center .tabs').scrollLeft = 0; });
    await sleep(100);
    const b0 = await tabBox(ids6[0]);
    await page.mouse.click(b0.x + b0.w / 2, b0.y + b0.h / 2, { button: 'right' });
    await until(() => document.querySelector('.menu[role="menu"]'), '菜单');
    await ev(() => [...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.textContent.includes('重新打开关闭的终端')).click());
    await until((n) => document.querySelectorAll('#center .tab').length === n, 'FT46-01 菜单整批重新打开', ids6.length, 8000);
    // The member reopened on its own went back to its slot too: every tab is
    // where it was, with its own id.
    const back6 = await tabIds();
    ok(back6.join() === ids6.join(), 'FT46-01 其余的整批回到原位置，单独重开的那个也在原位置', back6);
    ok(new RegExp(`已重新打开 ${ids6.length - 4} 个终端`).test(await toastText()), 'FT46-01 提示重新打开了几个', await toastText());
    await shot('ft46-batch-reopened');

    // ---------------- ST-08 + ST-04 ----------------
    await pickWs(ws2.id);
    const soloBox = await tabBox((await tabIds())[0]);
    ok(Math.round(soloBox.w) === 220, 'ST-05 标签少时保持原宽度（≥1280px 为 220px）', soloBox.w);
    const block = (state) => ev((st) => {
      const p = __loom.term.allPanes().find((x) => x.kind === 'terminal' && x.ctx === __loom.app.ui.ctx && x.el.isConnected);
      p.blocks.onBlock({ seq: (p.blocks.recs.size || 0) + 1, state: st, command: st === 'running' ? 'sleep 100' : 'ls', start: p.blocks.pos ?? 1 });
      return p.id;
    }, state);
    const closeX = async () => {
      await page.mouse.move(300, 300);
      const id = (await tabIds())[0];
      await ev((t) => document.querySelector(`#center .tab[data-tab="${CSS.escape(t)}"] .close`).click(), id);
    };
    await block('running');
    await closeX();
    await until(DIALOG, 'ST-08 命令还在跑：关闭照旧确认');
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dialog'), '确认框关闭');
    ok((await tabIds()).length === 1, 'ST-08 取消后终端还在');
    await block('done');
    await closeX();
    await until(() => document.querySelectorAll('#center .tab').length === 0, 'ST-08 停在提示符：不确认直接关闭', undefined, 5000);
    ok(!(await ev(() => !!document.querySelector('.dialog'))), 'ST-08 关闭过程没有确认框');
    ok(/重新打开/.test(await toastText()), 'ST-08 关闭后提示可重新打开', await toastText());
    // ST-04: the last tab is gone.
    await until(() => document.activeElement?.matches('.ctx-empty .start-terminal.primary'), 'ST-04 焦点落到新建终端', undefined, 3000);
    ok(true, 'ST-04 关掉最后一个标签后焦点在「新终端」按钮');
    const reopenBtn = await ev(() => document.querySelector('.ctx-empty .reopen-closed')?.textContent || null);
    ok(reopenBtn && reopenBtn.includes('重新打开'), 'ST-04 空态有「重新打开」按钮', reopenBtn);
    await shot('st04-empty-reopen');
    await ev(() => document.querySelector('.ctx-empty .reopen-closed').click());
    await until(() => document.querySelectorAll('#center .tab').length === 1, 'ST-04 点「重新打开」恢复标签', undefined, 8000);
    ok(true, 'ST-04 「重新打开」恢复刚关闭的终端');
    // A shell without blocks (no shell integration) still asks.
    await until(() => __loom.term.allPanes().some((x) => x.kind === 'terminal' && x.ctx === __loom.app.ui.ctx && x.el.isConnected), '重新打开的终端就绪');
    ok(await ev(() => __loom.term.allPanes().find((x) => x.kind === 'terminal' && x.ctx === __loom.app.ui.ctx && x.el.isConnected).blocks.recs.size === 0), 'ST-08 夹具：新终端没有命令块');
    await closeX();
    await until(DIALOG, 'ST-08 没有命令块：关闭照旧确认');
    await ev(() => [...document.querySelectorAll('.dialog button')].find((b) => b.textContent.includes('结束并关闭')).click());
    await until(() => document.activeElement?.matches('.ctx-empty .start-terminal.primary'), 'ST-04 确认关闭后焦点落到新建终端', undefined, 5000);
    ok(true, 'ST-04 经确认关闭最后一个标签后焦点同样在「新终端」');
    await page.keyboard.press('Enter');
    await until(() => document.querySelectorAll('#center .tab').length === 1, 'ST-04 回车即新建终端', undefined, 8000);
    ok(true, 'ST-04 在「新终端」上回车即开新终端');

    // ---------------- FT135-02 ----------------
    // Created after 「后台继续」: stay where the user went back to, show the new
    // row and offer 「打开」; created with the dialog open: switch as before.
    const createInBackground = async (kind, fill) => {
      const route = kind === 'ws' ? 'POST /api/workspaces' : 'POST /api/projects';
      await ev((r) => { window.__gates[r] = { hold: true }; }, route);
      await ev((k) => [...document.querySelectorAll('.sb-head button')].find((b) => b.getAttribute('aria-label') === (k === 'ws' ? '新建工作区' : '新建项目')).click(), kind);
      await until(() => document.querySelector('.dialog input.text'), `FT135-02 ${kind} 对话框`);
      await fill();
      await ev(() => [...document.querySelectorAll('.dialog footer button')].find((x) => x.textContent === '创建').click());
      await until(() => document.querySelector('.dialog .dlg-close.dlg-bg'), 'FT135-02 「后台继续」出现', undefined, 3000);
      await ev(() => document.querySelector('.dialog .dlg-close.dlg-bg').click());
      await until(() => !document.querySelector('.dialog'), '对话框关闭');
      await ev((r) => window.__release(r), route);
    };
    const toastOpen = () => [...document.querySelectorAll('.toast')].find((t) => t.querySelector('.toast-action')?.textContent === '打开' && /已创建/.test(t.textContent))?.textContent || null;
    const hereWs = await ev(() => __loom.app.wsId);
    const typeName = (v) => () => ev((x) => { const i = document.querySelector('.dialog input.text'); i.value = x; i.dispatchEvent(new Event('input', { bubbles: true })); }, v);
    await createInBackground('ws', typeName('Late'));
    const lateId = await until(() => __loom.app.workspaces.find((w) => w.name === 'Late')?.id, 'FT135-02 新工作区加进侧栏');
    await sleep(300);
    ok((await ev(() => __loom.app.wsId)) === hereWs, 'FT135-02 后台完成不切换工作区');
    ok(await ev((id) => document.querySelector(`.ws-row[data-ws="${id}"]`)?.classList.contains('fresh'), lateId), 'FT135-02 新工作区行高亮');
    ok(/Late/.test(await until(toastOpen, 'FT135-02 toast 带「打开」')), 'FT135-02 toast 写出新工作区名');
    await shot('ft135-late-workspace');
    await ev(() => [...document.querySelectorAll('.toast .toast-action')].find((b) => b.textContent === '打开' && /已创建/.test(b.closest('.toast').textContent)).click());
    await until((id) => __loom.app.wsId === id, 'FT135-02 点「打开」切到新工作区', lateId);
    ok(true, 'FT135-02 「打开」切到新工作区');
    // The workspace went away between the toast and the click.
    await pickWs(ws1.id);
    await createInBackground('ws', typeName('Gone'));
    const goneId = await until(() => __loom.app.workspaces.find((w) => w.name === 'Gone')?.id, 'Gone 已建');
    await until(toastOpen, 'toast');
    await ev((id) => { __loom.app.workspaces = __loom.app.workspaces.filter((w) => w.id !== id); }, goneId);
    await ev(() => [...document.querySelectorAll('.toast .toast-action')].find((b) => b.textContent === '打开' && /Gone/.test(b.closest('.toast').textContent)).click());
    await sleep(300);
    ok((await ev(() => __loom.app.wsId)) === ws1.id, 'FT135-02 工作区已不在时「打开」不切换', await ev(() => __loom.app.wsId));
    ok(/已经不存在/.test(await toastText()), 'FT135-02 并提示它已经不存在', await toastText());
    // A project created in the background: same rule.
    await createInBackground('project', async () => {
      await ev((pth) => {
        const set = (sel, v) => { const i = document.querySelector(sel); i.value = v; i.dispatchEvent(new Event('input', { bubbles: true })); };
        set('#np-name', 'LateProj'); set('#np-path', pth);
      }, roots.tools || roots.web);
    });
    const lpWs = await until(() => { const p = __loom.app.projects.find((x) => x.name === 'LateProj'); return p && __loom.app.workspaces.find((w) => w.projectId === p.id)?.id; }, 'FT135-02 新项目加进侧栏');
    await sleep(300);
    ok((await ev(() => __loom.app.wsId)) === ws1.id, 'FT135-02 项目后台完成不切换');
    ok(/LateProj/.test(await until(toastOpen, 'FT135-02 项目 toast 带「打开」')), 'FT135-02 项目 toast 写出项目名');
    await ev(() => [...document.querySelectorAll('.toast .toast-action')].find((b) => b.textContent === '打开' && /LateProj/.test(b.closest('.toast').textContent)).click());
    await until((id) => __loom.app.wsId === id, 'FT135-02 项目「打开」切到它的工作区', lpWs);
    ok(true, 'FT135-02 项目「打开」切到它的默认工作区');
    // With the dialog still open the new workspace is opened at once.
    await ev(() => [...document.querySelectorAll('.sb-head button')].find((b) => b.getAttribute('aria-label') === '新建工作区').click());
    await until(() => document.querySelector('.dialog input.text'), '对话框');
    await typeName('Now')();
    await ev(() => [...document.querySelectorAll('.dialog footer button')].find((x) => x.textContent === '创建').click());
    const nowId = await until(() => __loom.app.workspaces.find((w) => w.name === 'Now')?.id, 'Now 已建');
    await until((id) => __loom.app.wsId === id, 'FT135-02 对话框开着时直接切过去', nowId);
    ok(true, 'FT135-02 对话框开着时完成：仍直接切换');
    // ---------------- FT31-03 ----------------
    // The approved default (sidebar_polish_s-prompt.md:32) is select-only
    // on a single click. Dragging still uses its own movement threshold.
    await ev(() => { __loom.app.settings.sidebarFollowOnPress = false; });
    // A sidebar Agent row drags its pane: onto a pane's edge it docks there,
    // onto the strip it becomes a tab, and it always moves (one leaf in the
    // layout); a press under the slop stays a click; a row of another
    // workspace does not drag.
    const leafCount = (k) => ev((key) => {
      const ls = (n) => (!n ? [] : n.k ? [`${n.k}:${n.id}`] : [...ls(n.a), ...ls(n.b)]);
      return __loom.app.ui.contexts[__loom.app.ui.ctx].tabs.flatMap((t) => ls(t.tree)).filter((x) => x === key).length;
    }, k);
    const tabHolding = (k) => ev((key) => {
      const ls = (n) => (!n ? [] : n.k ? [`${n.k}:${n.id}`] : [...ls(n.a), ...ls(n.b)]);
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
      const i = c.tabs.findIndex((t) => ls(t.tree).includes(key));
      return i < 0 ? null : { i, id: c.tabs[i].id, leaves: ls(c.tabs[i].tree), d: c.tabs[i].tree.d || null, active: c.active === c.tabs[i].id, focus: c.tabs[i].focus };
    }, k);
    // Both row kinds: P a managed Agent, Q a CLI started by hand in a shell
    // (unmanaged row); R a managed Agent of ws1's other context.
    const P = { terminal: (await req('/api/agents', { ws: ws1.id, cwd: roots.api, profile: 'claude', context: CTX1 })).id };
    await sleep(15);
    const Q = { terminal: (await req('/api/terminals', { ws: ws1.id, cwd: roots.api, context: CTX1, cols: 100, rows: 30 })).id };
    await req(`/__mock/terminals/${Q.terminal}/foreground`, { process: 'claude', title: '手动 Q' });
    const R = { terminal: (await req('/api/agents', { ws: ws1.id, cwd: roots.web, profile: 'claude', context: CTX2 })).id };
    for (const x of [P, Q, R]) x.key = 'terminal:' + x.terminal;
    // Created while another workspace is on screen: switching to ws1 reads them with its list.
    await req('/api/agents', { ws: ws2.id, cwd: roots.web, profile: 'claude', context: CTX2 });
    await pickWs(ws1.id);
    await ev((c) => __loom.switchContext(c), CTX1);
    await until((c) => __loom.app.ui.ctx === c, 'FT31 夹具：上下文 CTX1', CTX1);
    await until((ks) => ks.every((k) => document.querySelector(`.agent-row[data-id="agent:${k}"]`) && __loom.term.allPanes().some((p) => p.key === 'terminal:' + k)), 'FT31 夹具：三个新行和它们的窗格', [P.terminal, Q.terminal, R.terminal]);
    ok(await ev((id) => document.querySelector(`.agent-row[data-id="agent:${id}"]`).classList.contains('unmanaged'), Q.terminal), 'FT31 夹具：Q 是手动启动的 CLI 行');
    const rowBox = (t) => ev((id) => { const r = document.querySelector(`.agent-row[data-id="agent:${id}"]`).getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; }, t.terminal);
    const shownPane = () => ev(() => { const r = document.querySelector('.term-tabview:not([hidden]) .pane').getBoundingClientRect(); return { x: r.x, y: r.y, w: r.width, h: r.height }; });
    // Under the slop: a click. A single click only selects the row (设置「侧栏点击跟随」 is off by
    // default, 11-08), nothing moves and no tab comes up; a double click then opens P's tab.
    // Select a different existing terminal explicitly: auto-adoption can
    // already leave P current, which cannot demonstrate a select-only click.
    await ev((id) => __loom.term.focusTerminal(id), Q.terminal);
    await until((k) => { const c=__loom.app.ui.contexts[__loom.app.ui.ctx]; return c.tabs.find(t=>t.id===c.active)?.focus===k; }, 'FT31 夹具：先显示 Q', Q.key, 3000);
    const layout31 = JSON.stringify(await layout());
    const focused31 = () => ev(() => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; return c.tabs.find((t) => t.id === c.active)?.focus || null; });
    const focus0 = await focused31();
    const pr = await rowBox(P);
    await page.mouse.move(pr.x, pr.y);
    await page.mouse.down();
    await page.mouse.move(pr.x + 2, pr.y + 1);
    await page.mouse.up();
    await until((id) => document.querySelector(`.agent-row[data-id="agent:${id}"]`)?.getAttribute('aria-selected') === 'true', 'FT31 小于阈值：单击只选中 P 的行', P.terminal, 3000);
    await sleep(300);
    ok(JSON.stringify(await layout()) === layout31 && (await focused31()) === focus0 && focus0 !== P.key, 'FT31 小于 4px：单击只选中行，不打开 Agent，布局不变');
    const pr1 = await rowBox(P);
    await page.mouse.dblclick(pr1.x, pr1.y);
    await until((k) => { const c = __loom.app.ui.contexts[__loom.app.ui.ctx]; return c.tabs.find((t) => t.id === c.active)?.focus === k; }, 'FT31 小于阈值：双击打开 P', P.key, 3000);
    ok(JSON.stringify(await layout()) === layout31, 'FT31 双击打开 Agent，布局不变');
    const pTab = await tabHolding(P.key), qTab0 = await tabHolding(Q.key);
    ok(pTab.leaves.length === 1 && qTab0.id !== pTab.id, 'FT31 夹具：P 独占当前标签，Q 在另一个标签', { pTab, qTab0 });
    // Released over the sidebar (no target): nothing moves and the release is no click on Q.
    const qr = await rowBox(Q);
    await page.mouse.move(qr.x, qr.y);
    await page.mouse.down();
    await page.mouse.move(qr.x + 12, qr.y + 3, { steps: 4 });
    ok(await ev((id) => document.querySelector(`.agent-row[data-id="agent:${id}"]`).classList.contains('row-dragging') && document.body.classList.contains('tab-drag'), Q.terminal), 'FT31 拖动中：行变淡');
    await page.mouse.up();
    await sleep(250);
    ok(JSON.stringify(await layout()) === layout31 && (await tabHolding(P.key)).active, 'FT31 松在侧栏：不移动，也不当作点击切到 Q');
    // Dock: Q's row onto the right half of P's pane.
    const pb = await shownPane();
    await page.mouse.move(qr.x, qr.y);
    await page.mouse.down();
    await page.mouse.move(pb.x + pb.w * 0.9, pb.y + pb.h / 2, { steps: 12 });
    const pd31 = await ev(() => { const d = document.querySelector('.pane-drop'); return d && { w: parseFloat(d.style.width), l: parseFloat(d.style.left) }; });
    ok(pd31 && Math.abs(pd31.w - pb.w / 2) < 2 && Math.abs(pd31.l - (pb.x + pb.w / 2)) < 2, 'FT31 拖到窗格右侧：同一套停靠预览占右半边', { pd31, pb });
    ok(await ev(() => !getSelection()?.toString()), 'FT31 拖动不留下文字选区');
    await shot('ft31-row-dock-preview');
    await page.mouse.up();
    const docked31 = await until((k) => {
      const ls = (n) => (!n ? [] : n.k ? [`${n.k}:${n.id}`] : [...ls(n.a), ...ls(n.b)]);
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
      const t = c.tabs.find((x) => x.id === c.active);
      return ls(t.tree).length === 2 && ls(t.tree)[1] === k && { tab: t.id, d: t.tree.d, focus: t.focus, panes: document.querySelectorAll('.term-tabview:not([hidden]) .pane').length };
    }, 'FT31 松开：Q 在 P 右侧拆分', Q.key, 3000);
    ok(docked31.tab === pTab.id && docked31.d === 'h' && docked31.panes === 2 && docked31.focus === Q.key, 'FT31 Q 并入当前标签右侧并获得焦点', docked31);
    ok((await leafCount(Q.key)) === 1, 'FT31 已开着的终端是移动，不是复制');
    ok(qTab0.leaves.length > 1 || !(await ev((id) => !!document.querySelector(`#center .tab[data-tab="${CSS.escape(id)}"]`), qTab0.id)), 'FT31 Q 独占的原标签随之消失', qTab0);
    ok(!(await ev(() => document.querySelector('.row-dragging, .tab.tab-dragging, .tab.drop-before, .tab.drop-after, .pane-drop'))), 'FT31 松开后拖动痕迹清除');
    await shot('ft31-row-docked');
    // Strip: Q's row before the first tab takes Q out of the split into a tab of its own.
    await ev(() => { document.querySelector('#center .tabs').scrollLeft = 0; });
    const first = (await tabIds())[0];
    const fb = await tabBox(first);
    const qr2 = await rowBox(Q);
    await page.mouse.move(qr2.x, qr2.y);
    await page.mouse.down();
    await page.mouse.move(fb.x + 6, fb.y + fb.h / 2, { steps: 12 });
    ok((await ev(() => document.querySelector('.tab.drop-before')?.dataset.tab)) === first, 'FT31 拖到标签栏：插入标记在第一个标签前');
    await page.mouse.up();
    const own = await until((k) => {
      const ls = (n) => (!n ? [] : n.k ? [`${n.k}:${n.id}`] : [...ls(n.a), ...ls(n.b)]);
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
      return ls(c.tabs[0].tree).join() === k && c.active === c.tabs[0].id && c.tabs[0].id;
    }, 'FT31 Q 成为第一个标签并激活', Q.key, 3000);
    ok((await tabHolding(P.key)).leaves.length === 1 && (await leafCount(Q.key)) === 1, 'FT31 Q 从拆分中移出，P 的标签只剩 P', own);
    ok((await savedTabIds())[0] === own && (await tabIds())[0] === own, 'FT31 新标签位置写进布局');
    // A cancelled drag (window blur) moves nothing.
    const layoutC = JSON.stringify(await layout());
    const pr2 = await rowBox(P);
    await page.mouse.move(pr2.x, pr2.y);
    await page.mouse.down();
    await page.mouse.move(pb.x + pb.w * 0.9, pb.y + pb.h / 2, { steps: 8 });
    await ev(() => window.dispatchEvent(new Event('blur')));
    await page.mouse.up();
    await sleep(200);
    ok(JSON.stringify(await layout()) === layoutC && !(await ev(() => document.body.classList.contains('tab-drag') || !!document.querySelector('.row-dragging'))), 'FT31 拖动中失焦：放弃，布局不变');
    // Rows of another workspace or of another context of this one do not drag.
    await until((w) => document.querySelector(`.agent-row[data-ws="${w}"]`), 'FT31 夹具：另一个工作区的 Agent 行', ws2.id, 15000);
    for (const [what, sel] of [['跨工作区', `.agent-row[data-ws="${ws2.id}"]`], ['另一个上下文', `.agent-row[data-id="agent:${R.terminal}"]`]]) {
      const layoutX = JSON.stringify(await layout());
      const xr = await ev((q) => { const r = document.querySelector(q).getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; }, sel);
      await page.mouse.move(xr.x, xr.y);
      await page.mouse.down();
      await page.mouse.move(pb.x + pb.w * 0.9, pb.y + pb.h / 2, { steps: 8 });
      const xdrag = await ev(() => ({ row: !!document.querySelector('.row-dragging'), mark: !!document.querySelector('.pane-drop'), body: document.body.classList.contains('tab-drag') }));
      await page.mouse.up();
      await sleep(200);
      ok(!xdrag.row && !xdrag.mark && !xdrag.body, `FT31 ${what}的行不可拖：没有拖动和停靠预览`, xdrag);
      ok(JSON.stringify(await layout()) === layoutX && (await ev(() => [__loom.app.wsId, __loom.app.ui.ctx]))?.join() === [ws1.id, CTX1].join(), `FT31 ${what}的行：布局、工作区和上下文都不变`);
    }
    const werr = await ev(() => window.__windowErrors);
    ok(!werr.length, '页面没有 window error（含 ResizeObserver loop）', werr);
  } finally {
    unloading = true;
    if (browser && !KEEP) await browser.close().catch(() => {});
    mock.proc.kill('SIGTERM');
    if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  }
  if (errors.length) throw new Error('页面错误：\n' + errors.join('\n'));
  return results;
}

const pw = await loadPlaywright();
let failed = 0;
for (const engine of ENGINES) {
  console.log(`\n=== ${engine} ===`);
  try { const r = await runEngine(pw, engine); console.log(`[${engine}] ${r.length} 项通过`); }
  catch (e) { failed++; console.error(`[${engine}] 失败：${e.stack || e.message}`); }
}
process.exit(failed ? 1 : 0);
