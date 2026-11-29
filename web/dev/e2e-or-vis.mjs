#!/usr/bin/env node
// 「一眼看懂状态」 batch (opus_review OR-004/010/015/023/024/027) on the Mac
// shell's engine (Playwright WebKit) and on Chromium, against web/dev/mock.mjs:
//
//   OR-004  one word per state: 「等你回答」/「出错」 on the sidebar, the status bar
//           and the Dock badge; the status bar aggregates every workspace
//           of the current host
//   OR-010  five type sizes (10/11/12/13 px, plus 14 px for project titles only);
//           the Agent row topic is 11 px (--fs-sm) in --foreground and the sidebar
//           row heights are 24 px (Agent), 20 px (workspace) and 28 px (project)
//   OR-023  waiting/error rows end in their state word, others add nothing;
//           a sidebar under 240 px keeps only the dot
//   OR-024  the Agent item sits left of the host numbers and is fully visible
//           at 900 and 720 px windows
//   OR-027  (D71 machine item) ordinary figures uncolored, the worst one colored; RSS and the index
//           estimate only in the tooltip
//
// The page believes it runs inside the Mac shell: window.webkit records every
// post (badge counts) and answers `hostResources` the way LoomWindow does.
//
//   node web/dev/e2e-or-vis.mjs [--engine chromium|webkit] [--shots DIR] [--keep]
//
// Without --engine both engines run. WebKit needs the private Playwright/WPE
// tree (see e2e-webkit.mjs); when it cannot launch the script prints
// 「WebKit 环境不可用：…」 and exits 3, never skipping silently.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = path.resolve(opt('--shots', '/tmp/loom-or-vis'));
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const tagged = (kind, message) => Object.assign(new Error(message), { kind });

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw tagged('unavailable', `找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}

function chromePath() {
  const home = process.env.REAL_HOME || process.env.HOME || os.homedir();
  const found = process.env.LOOM_CHROME || path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  if (!fs.existsSync(found)) throw tagged('unavailable', 'LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}

async function launchBrowser(pw, engine) {
  if (engine === 'webkit') {
    const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
    if (!fs.existsSync(cache) || !fs.readdirSync(cache).some((n) => /^webkit/.test(n))) throw tagged('unavailable', `没有找到 Playwright WebKit（${cache}）`);
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw tagged('unavailable', `Playwright WebKit 启动失败：${e.message.split('\n')[0]}`); }
  }
  try { return await pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] }); }
  catch (e) { throw tagged('unavailable', `Chromium 启动失败：${e.message.split('\n')[0]}`); }
}

async function startMock(home) {
  const roots = seed(home);
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
  let out = '', err = '';
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('mock 15s 未就绪')), 15000);
    proc.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.*)/); if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); } });
    proc.stderr.on('data', (d) => { err += d; });
    proc.once('exit', (c) => { clearTimeout(timer); reject(new Error(`mock 退出 ${c}: ${err}`)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const api = async (method, route, body) => {
    const r = await fetch(base + route, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw new Error(`${method} ${route}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const stop = async () => {
    if (proc.exitCode !== null || proc.signalCode !== null) return;
    const exited = new Promise((r) => proc.once('exit', r));
    proc.kill('SIGKILL');
    await Promise.race([exited, sleep(3000)]);
  };
  return { roots, info, api, stop };
}

// A snapshot as loomd sends it (GET /api/host/resources).
// D71 / FT25-02: loomd sends the 偏高/过高 levels with every snapshot.
const LEVELS = { cpu: { warn: 80, bad: 95 }, mem: { warn: 85, bad: 95 }, disk: { warn: 90, bad: 95 } };
const snapshot = (one, cpus, mem = 50, disk = 61, cpu = 30) => ({
  host: 'devbox', at: new Date().toISOString(), levels: LEVELS, cpu: { percent: cpu, spanSec: 5 },
  load: { one, five: one, fifteen: one, cpus },
  memory: { totalBytes: 64 << 30, usedBytes: 32 << 30, availableBytes: 32 << 30, usedPercent: mem },
  disk: { path: '/', totalBytes: 1 << 40, usedBytes: 1 << 39, availableBytes: 1 << 39, usedPercent: disk },
  processes: [{ name: 'loomd', pid: 100, rssBytes: 35 << 20, processCount: 1, running: true }, { name: 'ptyd', pid: 200, rssBytes: 17 << 20, processCount: 1, running: true }],
  index: { sharedProcess: true, rssBytes: null, roots: 1, files: 3, symbols: 9, estimatedBytes: 89, estimate: '估算' },
});

async function runEngine(pw, engine) {
  const results = [];
  const prefix = `${engine}-`;
  const runHome = fs.mkdtempSync(path.join(os.tmpdir(), `loom-or-vis-${engine}-`));
  const shotDir = path.join(SHOTS, engine);
  fs.mkdirSync(shotDir, { recursive: true });
  let mock = null, browser = null, context = null, seq = 0;
  try {
    mock = await startMock(runHome);
    const { roots, info, api } = mock;
    const req = (p, body, method) => api(method || 'GET', p, body);
    browser = await launchBrowser(pw, engine);
    context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 1 });
    await context.addInitScript(() => {
      window.__native = [];
      window.__hostRows = [];
      window.webkit = { messageHandlers: { loom: { postMessage(m) {
        window.__native.push(m);
        // LoomWindow answers the page's resource request with the saved-order rows.
        if (m?.type === 'hostResources') setTimeout(() => window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hostResources', hosts: window.__hostRows, local: { cpu: { percent: 12 }, memory: { usedPercent: 40 } } } })), 0);
      } } } };
      window.loomNative = { hostID: 'or-vis-fixture' };
    });
    const page = await context.newPage();
    const pageErrors = [];
    // A deliberate reload cancels the page's in-flight reads; WebKit reports
    // each one as 「Fetch API cannot load … access control checks」. Only that
    // message, and only while reloading, is not a page error. Playwright's
    // WebKit splits it at the first colon (name 「…cannot load http」, message
    // 「/127.0.0.1…」), so match the whole String(e), never e.message.
    let reloading = false;
    const CANCELLED = /^Fetch API cannot load http: ?\/.* due to access control checks\.?$/;
    let step = 'load';
    page.on('pageerror', (e) => { if (!(reloading && CANCELLED.test(String(e)))) pageErrors.push(`[${step}] ${String(e)}`); });
    const reload = async () => { reloading = true; try { await page.goto(info.url); await sleep(300); } finally { reloading = false; } };
    const ev = (js) => page.evaluate(js);
    const until = async (js, what, timeout = 12000) => {
      const end = Date.now() + timeout;
      let last;
      while (Date.now() < end) {
        try { last = await page.evaluate(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)?.slice(0, 300)}）`);
    };
    const check = async (name, fn) => {
      step = name;
      try { await fn(); results.push({ name, ok: true }); console.log(`  ✓ ${prefix}${name}`); }
      catch (e) { results.push({ name, ok: false, error: e.message }); console.log(`  ✗ ${prefix}${name}: ${e.message}`); }
    };
    const ok = (cond, msg) => { if (!cond) throw new Error(msg); };
    const shot = async (name) => { try { await page.screenshot({ path: path.join(shotDir, `${String(++seq).padStart(2, '0')}-${name}.png`) }); } catch {} };
    const resize = async (w, h = 900) => { await page.setViewportSize({ width: w, height: h }); await sleep(250); };
    const hostRows = (snap) => ev(`window.__hostRows = ${JSON.stringify([{ id: 'h1', name: '主开发机', current: true, connected: true, resources: snap }])}`);
    const pushHosts = () => ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'hostResources', hosts: window.__hostRows, local: { cpu: { percent: 12 }, memory: { usedPercent: 40 } } } }))`);
    const agentItem = `document.querySelector('#statusbar [data-key="agents"]')`;
    const rowOf = (term) => `document.querySelector('.t-row.agent-row[data-id="agent:${term}"]')`;

    // D61 title tier: a title is 14 px and everything else in its surface is
    // at most 13 px. Measured on the page's own computed styles.
    const tier = (box, title) => ev(`(() => {
      const root = document.querySelector(${JSON.stringify(box)}); const t = root?.querySelector(${JSON.stringify(title)});
      if (!root || !t || !t.getClientRects().length) return null;
      const texts = [...root.querySelectorAll('*')].filter((e) => e !== t && !t.contains(e) && e.getClientRects().length && [...e.childNodes].some((n) => n.nodeType === 3 && n.textContent.trim()));
      return { title: getComputedStyle(t).fontSize, others: [...new Set(texts.map((e) => getComputedStyle(e).fontSize))].sort() };
    })()`);
    const titleOk = (m, what) => ok(m && m.title === '14px' && m.others.length && m.others.every((s) => parseFloat(s) <= 13), `${what}：${JSON.stringify(m)}`);
    await page.goto(info.url);
    await check('D61 empty-state title is 14 px over a 13 px-or-smaller body', async () => {
      await until(`document.querySelector('.no-project h3')`, '零项目空态');
      titleOk(await tier('.no-project', 'h3'), '空态');
      await shot('title-empty-state');
    });
    const ws1 = await createProjectFixture(req, 'Vis', [roots.container, roots.api, roots.tools], { focus: [roots.api] });
    const ws2 = await api('POST', '/api/workspaces', { name: 'Second', projectId: ws1.projectId || ws1.project });
    await api('PUT', `/api/workspaces/${ws2.id}`, { focus: [roots.tools] });
    const a1 = await api('POST', '/api/agents', { ws: ws1.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
    const a2 = await api('POST', '/api/agents', { ws: ws2.id, cwd: roots.tools, profile: 'claude', context: 'root:' + roots.tools });
    const runOf = async (ws, term) => (await api('GET', `/api/agents?ws=${encodeURIComponent(ws)}`)).find((a) => a.terminal === term)?.run;
    let run1, run2;
    for (let i = 0; i < 100 && !(run1 && run2); i++) { run1 ||= await runOf(ws1.id, a1.id); run2 ||= await runOf(ws2.id, a2.id); if (!(run1 && run2)) await sleep(50); }
    if (!run1 || !run2) throw new Error('mock Agent 没有出现');
    // mock-misc's card-state override (what loomd's state tracker would report).
    const setStatus = (run, state, extra = {}) => api('POST', `/__mock/agents/${run}/state`, { state, ...extra });
    await setStatus(run1, 'waiting');
    await setStatus(run2, 'waiting');
    // A plain shell next to Agent 1, so the strip has two tabs (ST-12/15).
    const sh1 = await api('POST', '/api/terminals', { ws: ws1.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'shell', context: 'root:' + roots.api });

    await reload();
    await hostRows(snapshot(26.46, 64));
    await until(`window.__loom?.app?.wsId === ${JSON.stringify(ws1.id)}`, '默认工作区');
    await until(`!!${rowOf(a1.id)}`, '工作区 1 的 Agent 行');

    await check('OR-004 Dock counts all workspaces while the status bar has no Agent summary', async () => {
      ok(await ev(`!${agentItem}`), '旧底栏全项目 Agent 统计入口不存在');
      const badge = await until(`(() => { const b = window.__native.filter((m) => m.type === 'badge').pop(); return b && b.waiting === 2 ? b : null; })()`, 'Dock 角标 waiting=2');
      ok(badge.count === 2 && badge.error === 0, `Dock 角标 ${JSON.stringify(badge)}`);
    });
    await check('OR-004 sidebar uses the same words', async () => {
      await until(`document.querySelector('.ws-row[data-ws="${ws1.id}"] .needs-you')?.textContent === '1 等你回答'`, '工作区 1 徽标「1 等你回答」');
      await until(`document.querySelector('.ws-row[data-ws="${ws2.id}"] .needs-you')?.textContent === '1 等你回答'`, '工作区 2 徽标「1 等你回答」');
      const all = await ev(`document.querySelector('#sidebar').innerText + document.querySelector('#statusbar').innerText + [...document.querySelectorAll('#sidebar [aria-label]')].map((e) => e.getAttribute('aria-label')).join(' ')`);
      ok(!/需要你|\d+ 异常/.test(all), `侧栏/状态栏仍有旧词`);
    });
    await check('OR-023 waiting row ends in 「等你回答」', async () => {
      await until(`${rowOf(a1.id)}?.querySelector('.agent-state-word.waiting')?.textContent === '等你回答'`, '等待行的状态词');
    });
    await shot('1440-two-waiting');

    await check('OR-023/OR-004 another workspace error reaches the sidebar and Dock', async () => {
      await setStatus(run2, 'error', { upstream: true });
      await until(`(() => { const b = window.__native.filter((m) => m.type === 'badge').pop(); return b && b.waiting === 1 && b.error === 1; })()`, 'Dock 角标 1 waiting + 1 error');
      await until(`document.querySelector('.ws-row[data-ws="${ws2.id}"]')?.getAttribute('aria-label')?.includes('1 出错')`, '工作区 2 无障碍标签「1 出错」');
      await until(`${rowOf(a2.id)}?.querySelector('.agent-state-word.error')?.textContent === '上游出错'`, '出错行的状态词「上游出错」');
      ok(await ev(`!${agentItem}`), '跨工作区状态变化后旧底栏统计入口仍不存在');
    });
    await check('OR-023 running and done rows add no state word', async () => {
      await setStatus(run1, 'working');
      await until(`${rowOf(a1.id)}?.querySelector('.status-dot, .st, [class*="status"]') && !${rowOf(a1.id)}.querySelector('.agent-state-word')`, '运行中行没有状态词');
      await setStatus(run1, 'done');
      await until(`!${rowOf(a1.id)}.querySelector('.agent-state-word') && ${rowOf(a1.id)}.classList.contains('unread')`, '做完待看的侧栏行没有状态词');
      await setStatus(run1, 'waiting');
      await setStatus(run2, 'waiting');
      await until(`${rowOf(a1.id)}?.querySelector('.agent-state-word.waiting') && ${rowOf(a2.id)}?.querySelector('.agent-state-word.waiting')`, '两个侧栏 Agent 行恢复等待');
    });

    const rowMetrics = () => ev(`(() => {
      const r = ${rowOf(a1.id)}; const topic = r.querySelector('.agent-title-topic');
      const colorToken = r.matches('[aria-selected="true"], :hover, :focus-within') ? '--foreground' : '--muted-foreground';
      const fg = getComputedStyle(document.documentElement).getPropertyValue(colorToken).trim();
      const probe = document.createElement('span'); probe.style.color = fg; document.body.append(probe); const fgRgb = getComputedStyle(probe).color; probe.remove();
      const h = (sel) => [...document.querySelectorAll(sel)].map((e) => Math.round(e.getBoundingClientRect().height));
      const pn = document.querySelector('.t-row.project-row .nm');
      return { agentFont: getComputedStyle(topic).fontSize, projectFont: getComputedStyle(pn).fontSize, projectWeight: getComputedStyle(pn).fontWeight, topicColor: getComputedStyle(topic).color, fgRgb,
        agentRows: h('.t-row.agent-row'), wsRows: h('.t-row.ws-row'), projectRows: h('.t-row.project-row') };
    })()`);
    // OR-010 measures the neutral topic colour: a waiting/error row's topic is
    // intentionally tinted (OR-008, app.css :has(> .st.waiting/.error)), so put
    // the measured row in the neutral working state while reading --foreground.
    // The font-size and row-height checks below are state-independent.
    await setStatus(run1, 'working');
    await until(`${rowOf(a1.id)} && !${rowOf(a1.id)}.querySelector('.st.waiting, .st.error')`, '测量行回到中性态');
    for (const w of [1440, 1280]) {
      await check(`OR-010 agent row 11px foreground, project title 14px/600, row heights at ${w}px`, async () => {
        await resize(w);
        const m = await rowMetrics();
        console.log(`    ${prefix}rows@${w}: ${JSON.stringify({ agent: m.agentRows, ws: m.wsRows, project: m.projectRows })}`);
        ok(m.agentFont === '11px', `Agent 行字号 ${m.agentFont}`);
        ok(m.projectFont === '14px' && m.projectWeight === '600', `项目名 ${m.projectFont}/${m.projectWeight}`);
        ok(m.topicColor === m.fgRgb, `主题颜色 ${m.topicColor} ≠ --foreground ${m.fgRgb}`);
        ok(m.agentRows.length >= 1 && m.agentRows.every((x) => x === 24), `Agent 行高 ${m.agentRows}`);
        ok(m.wsRows.length && m.wsRows.every((x) => x === 20) && m.projectRows.every((x) => x === 28), `工作区/项目行高 ${m.wsRows}/${m.projectRows}`);
        await shot(`sidebar-${w}`);
      });
    }
    await setStatus(run1, 'waiting');
    // --fs-xl (14px) is the registered exception: project titles (type-scale.test.mjs lists the rest of its users).
    await check('OR-010 every font size on the page is one of the five tokens; 14px only on project titles', async () => {
      const seen = await ev(`[...document.querySelectorAll('#sidebar *, #statusbar *, .tabbar *, .pane-head *')].filter((e) => e.childNodes.length && [...e.childNodes].some((n) => n.nodeType === 3 && n.textContent.trim())).map((e) => [getComputedStyle(e).fontSize, !!e.closest('.t-row.project-row')])`);
      const sizes = [...new Set(seen.map(([f]) => f))].sort();
      ok(sizes.every((f) => ['10px', '11px', '12px', '13px', '14px'].includes(f)), `出现的字号：${sizes}`);
      ok(seen.filter(([f]) => f === '14px').every(([, inProject]) => inProject) && sizes.includes('14px'), `14px 只出现在项目名上：${JSON.stringify(seen.filter(([f, p]) => f === '14px' && !p))}`);
    });

    await check('OR-023 a sidebar under 240 px keeps only the dot', async () => {
      await resize(1440);
      await ev(`document.querySelector('#sidebar').style.setProperty('--sb-w', '239px')`);
      await until(`getComputedStyle(${rowOf(a1.id)}.querySelector('.agent-state-word')).display === 'none'`, '窄侧栏隐藏状态词');
      const over = await ev(`[...document.querySelectorAll('#sidebar .t-row')].filter((r) => r.scrollWidth > r.clientWidth + 1).length`);
      ok(over === 0, `${over} 行溢出`);
      await shot('sidebar-239');
      await ev(`document.querySelector('#sidebar').style.setProperty('--sb-w', '240px')`);
      await until(`getComputedStyle(${rowOf(a1.id)}.querySelector('.agent-state-word')).display !== 'none'`, '240px 显示状态词');
      await ev(`document.querySelector('#sidebar').style.removeProperty('--sb-w')`);
    });

    // OR-027 under D71 (next): the bar keeps one machine reading. Ordinary
    // figures stay uncolored; the load (against the core count), process RSS
    // and index details are in the tooltip, never in the bar.
    const machine = `document.querySelector('#statusbar [data-key="hostmon"]')`;
    await check('OR-027 ordinary figures uncolored, load/RSS/index only in the tooltip', async () => {
      await hostRows(snapshot(26.46, 64)); await pushHosts();
      await until(`${machine}?.textContent === 'CPU 30%'`, '机器项读这台开发机的 CPU');
      ok(await ev(`!${machine}.classList.contains('warn') && !${machine}.classList.contains('bad')`), '常态不着色');
      const title = await ev(`${machine}.title`);
      ok(/负载 26\.46\/64/.test(title) && /loomd 35 MB/.test(title), `悬停明细：${title}`);
      { const bar = await ev(`document.querySelector('#statusbar').textContent`); ok(!/loomd \d|ptyd \d|索引 ~|负载/.test(bar), `状态栏里没有负载、进程内存和索引估算：${bar}`); }
      await shot('1440-load-64');
    });
    await check('OR-027 only a figure over its level is colored, and it is the one shown', async () => {
      await hostRows(snapshot(26.46, 8, 96)); await pushHosts();
      await until(`${machine}?.textContent === '内存 96%' && ${machine}.classList.contains('bad')`, '内存过高时显示内存并着色');
      const c = await ev(`(() => { const p = document.createElement('span'); p.style.color = 'var(--status-bad)'; document.querySelector('#statusbar').append(p); const want = getComputedStyle(p).color; p.remove(); return { got: getComputedStyle(${machine}).color, want }; })()`);
      ok(c.got === c.want, `着色 ${JSON.stringify(c)}`);
      await shot('1440-mem-bad');
      await hostRows(snapshot(26.46, 64)); await pushHosts();
      await until(`${machine}?.textContent === 'CPU 30%' && !${machine}.classList.contains('bad')`, '恢复常态');
    });

    for (const w of [900, 720]) {
      await check(`compact status bar keeps monitoring visible at ${w}px`, async () => {
        await resize(w, 700);
        const m = await until(`(() => { const bar = document.querySelector('#statusbar').getBoundingClientRect(); const it = ${machine}; if (!it) return null; const r = it.getBoundingClientRect();
          return { left: r.left, right: r.right, bar: bar.right, clipped: it.scrollWidth > it.clientWidth + 1, noAgents: !${agentItem} }; })()`, '监控项');
        ok(m.right <= m.bar + 0.5 && !m.clipped, `监控项被裁：${JSON.stringify(m)}`);
        ok(m.noAgents, '底栏没有全项目 Agent 统计入口');
        await shot(`statusbar-${w}`);
      });
    }

    await resize(1440);
    await check('D61 dialog title 14 px, dialog body 13 px', async () => {
      await ev(`window.loom.command('newProject')`);
      await until(`document.querySelector('#overlays .dialog header h2')`, '新建项目对话框');
      const m = await tier('#overlays .dialog', 'header h2');
      titleOk(m, '对话框');
      ok(await ev(`getComputedStyle(document.querySelector('#overlays .dialog .body')).fontSize`) === '13px', '对话框正文 13px');
      await shot('title-dialog');
      await ev(`document.querySelectorAll('#overlays .dialog header button').forEach((b) => b.click())`);
      await until(`!document.querySelector('#overlays .dialog')`, '对话框关闭');
    });
    await check('settings tab header uses the 13 px tabbar type scale', async () => {
      await ev(`window.loom.command('settingsPanel')`);
      await until(`!document.querySelector('#settings')?.hidden && document.querySelector('#settings .settings-title')`, '设置整页');
      const m = await tier('#settings .settings-page', '.settings-title');
      ok(m?.title === '13px', `设置标签标题：${JSON.stringify(m)}`);
      await shot('title-settings');
      await page.keyboard.press('Escape');
      await until(`document.querySelector('#settings')?.hidden !== false`, '设置关闭', 5000).catch(() => ev(`window.loom.command('settingsPanel')`));
    });
    await check('D61 session page title 14 px', async () => {
      await ev(`window.loom.command('agentsPanel')`);
      const box = await until(`(() => { const t = [...document.querySelectorAll('.asp-title')].find((e) => e.getClientRects().length); return t ? (t.closest('.agent-session-pane') ? '.agent-session-pane' : t.closest('.drawer') ? '.drawer' : 'body') : ''; })()`, '会话信息标题');
      titleOk(await tier(box, '.asp-title'), '会话页');
      await shot('title-session');
    });

    await check('long workspace and branch names give way at 720 px; monitoring stays whole', async () => {
      const longWs = '超长工作区名字用于检查状态栏收缩-Workspace-With-A-Very-Long-Name';
      const longBranch = 'feature/really-long-branch-name-for-the-status-bar-ellipsis-check';
      await api('PUT', `/api/workspaces/${ws1.id}`, { name: longWs });
      execFileSync('git', ['checkout', '-q', '-b', longBranch], { cwd: roots.api, stdio: 'pipe' });
      await resize(720, 700);
      await reload();
      await until(`(document.querySelector('#statusbar [data-key="context"]')?.textContent || '').includes('超长工作区') && (document.querySelector('#statusbar .branch')?.textContent || '').includes('feature/really')`, '长工作区名和长分支名');
      const m = await ev(`(() => { const bar = document.querySelector('#statusbar').getBoundingClientRect(); const it = ${machine}; const r = it.getBoundingClientRect();
        const c = document.querySelector('#statusbar [data-key="context"]'), b = document.querySelector('#statusbar .branch');
        return { right: r.right, bar: bar.right, clipped: it.scrollWidth > it.clientWidth + 1, noAgents: !${agentItem},
          ctxCut: c.scrollWidth > c.clientWidth, branchCut: b.scrollWidth > b.clientWidth, ctxTitle: c.title, branchTitle: b.title,
          ellipsis: getComputedStyle(c).textOverflow + '/' + getComputedStyle(b).textOverflow }; })()`);
      ok(m.right <= m.bar + 0.5 && !m.clipped && m.noAgents, `监控项完整显示，全项目统计已移除：${JSON.stringify(m)}`);
      ok(m.ctxCut && m.branchCut && m.ellipsis === 'ellipsis/ellipsis', `工作区/分支没有收缩：${JSON.stringify(m)}`);
      ok(m.ctxTitle.includes(longWs) && m.branchTitle.includes(longBranch), `悬停有全名：${JSON.stringify(m)}`);
      await shot('statusbar-720-long-names');
    });

    await resize(1440);
    // ---- S group (round 4) ----
    // Time-driven words: the page's clock is moved forward, the sidebar redraws.
    const shiftClock = (ms) => ev(`(() => { const real = window.__realNow || (window.__realNow = Date.now); Date.now = () => real() + ${ms}; __loom.bus.emit('agents'); })()`);
    const restoreClock = () => ev(`(() => { if (window.__realNow) Date.now = window.__realNow; __loom.bus.emit('agents'); })()`);
    await check('EX1-01 / UD-05: running minutes and days idle in the row\'s time column', async () => {
      await setStatus(run1, 'working');
      await until(`!${rowOf(a1.id)}?.querySelector('.agent-state-word') && ${rowOf(a1.id)}?.querySelector('.agent-time')?.textContent === 'now'`, '刚开始运行：没有状态词，时间列写 now');
      await shiftClock(25 * 60e3);
      await until(`${rowOf(a1.id)}?.querySelector('.agent-time')?.textContent === '25m'`, '运行 25 分：时间列写 25m');
      ok(await ev(`!${rowOf(a1.id)}.querySelector('.agent-state-word')`), '运行中的行没有状态词');
      ok(/\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/.test(await ev(`${rowOf(a1.id)}.getAttribute('aria-label')`)), '无障碍标签带完整时间（时间列本身对读屏隐藏）');
      // W8 merge: a render that keeps every project's rows (nothing changed)
      // must still arm the next minute's redraw for the rows it kept.
      const kept = await ev(`(() => { const n = (k) => __loom.perf.snapshot()[k] || 0; __loom.sidebar.render();
        const k0 = n('patch.sidebarGroupKept'), set = window.setTimeout, delays = [];
        window.setTimeout = (fn, ms, ...rest) => { if (fn === __loom.sidebar.render) delays.push(ms); return set(fn, ms, ...rest); };
        try { __loom.sidebar.render(); } finally { window.setTimeout = set; }
        return { kept: n('patch.sidebarGroupKept') - k0, delays }; })()`);
      ok(kept.kept > 0 && kept.delays.length === 1 && kept.delays[0] <= 61e3, `保留的行仍排下一分钟的重绘：${JSON.stringify(kept)}`);
      await restoreClock();
      await setStatus(run1, 'done');
      await shiftClock(2 * 86400e3 + 60e3);
      await until(`${rowOf(a1.id)}?.querySelector('.agent-time')?.textContent === '2d'`, '空闲 2 天：时间列写 2d');
      ok(await ev(`!${rowOf(a1.id)}.querySelector('.agent-state-word')`), '空闲的行不再写「空闲 N 天」');
      await shot('row-idle-days');
    });
    await check('UD-05: retire lists idle Agents first and skips one that started working before the confirm', async () => {
      await setStatus(run2, 'done');
      await until(`__loom.app.agentsByWs.get(${JSON.stringify(ws2.id)})?.find((a) => a.run === ${JSON.stringify(run2)})?.state === 'done' && ${rowOf(a2.id)}?.querySelector('.agent-time')?.textContent === '2d'`, 'Agent 2 也空闲（做完，时间列 2d）');
      await ev(`window.loom.command('retireIdleAgents')`);
      await until(`document.querySelectorAll('#overlays .retire-list li').length === 2`, '清单列出 2 个空闲 Agent');
      await shot('retire-list');
      ok(await ev(`[...document.querySelectorAll('#overlays .retire-list input[type=checkbox]')].every((b) => b.checked)`), '默认全选');
      await setStatus(run2, 'working'); // changes between the list and the confirmation
      await until(`__loom.app.agentsByWs.get(${JSON.stringify(ws2.id)})?.find((a) => a.run === ${JSON.stringify(run2)})?.state === 'working'`, 'Agent 2 开始工作');
      await ev(`[...document.querySelectorAll('#overlays .dialog .btn')].find((b) => b.textContent === '退役所选').click()`);
      await until(`!document.querySelector('#overlays .retire-list')`, '对话框关闭');
      await until(`(async () => { const { api } = await import('/js/api.js'); const terms = await api.terminals(); return !terms.some((t) => t.id === ${JSON.stringify(a1.id)}) && terms.some((t) => t.id === ${JSON.stringify(a2.id)}); })()`, '只关闭仍空闲的 Agent 1');
      const terms = await api('GET', '/api/terminals');
      ok(!terms.some((t) => t.id === a1.id) && terms.some((t) => t.id === a2.id), `只关闭仍空闲的 Agent 1：${terms.map((t) => t.id).join(',')}`);
      ok((await until(`[...document.querySelectorAll('.toast')].map((t) => t.textContent).join(' ')`, 'toast')).includes('1 个已不再空闲'), '提示跳过了 1 个');
      await restoreClock();
    });
    await check('ST-10: Enter in the sidebar filter opens the matching Agent', async () => {
      const filter = async (text) => {
        await ev(`(() => { const s = document.querySelector('.sb-search input'); s.value = ${JSON.stringify(text)}; s.dispatchEvent(new Event('input')); })()`);
        await page.focus('.sb-search input');
        await page.keyboard.press('Enter');
      };
      const back = async () => { await ev(`__loom.switchWorkspace(${JSON.stringify(ws1.id)})`); await until(`__loom.app.wsId === ${JSON.stringify(ws1.id)}`, '回到工作区 1'); };
      // Agent 1 was retired above; the only Agent row is Agent 2 in workspace 2.
      await filter('Claude');
      await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)} && document.querySelector('.t-row.agent-row[aria-selected="true"]')?.dataset.id === ${JSON.stringify('agent:' + a2.id)}`, '打开命中的 Agent（不是它的工作区）');
      await back();
      await filter('Second');
      await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '工作区名命中：打开工作区');
      await ev(`(() => { const s = document.querySelector('.sb-search input'); s.value = ''; s.dispatchEvent(new Event('input')); })()`);
      await back();
    });
    await check('ST-12/14/15/16: tab list states, one unread signal, Home/End, rename hint', async () => {
      await until(`document.querySelector('.tab')`, '标签');
      ok(!(await ev(`!!document.querySelector('.tab .bell')`)), '标签上没有铃铛');
      const n = await ev(`document.querySelectorAll('.tab').length`);
      await page.focus('.tab[aria-selected="true"]');
      await page.keyboard.press('End');
      await until(`document.activeElement?.dataset?.tab === [...document.querySelectorAll('.tab')].at(-1).dataset.tab && document.activeElement.getAttribute('aria-selected') === 'true'`, 'End 到最后一个标签');
      await page.keyboard.press('Home');
      await until(`document.activeElement?.dataset?.tab === document.querySelector('.tab').dataset.tab`, 'Home 到第一个标签');
      await ev(`(() => { const b = document.querySelector('.tab-more'); b.hidden = false; b.click(); })()`);
      await until(`document.querySelectorAll('.tbs [role="option"]').length === ${n}`, '更多标签列出每个标签');
      ok(await ev(`[...document.querySelectorAll('.tbs [role="option"]')].every((b) => b.querySelector('.st, .logo, svg, img'))`), '每项带状态点或图标');
      await page.focus('.tbs [role="option"]:last-child');
      await page.keyboard.press('Delete');
      // A shell without command history asks first (ST-08); confirm it.
      await until(`document.querySelectorAll('.tab').length === ${n - 1} || (() => { const b = document.querySelector('#overlays .dialog .btn.danger, #overlays .dialog .btn.primary'); if (b) b.click(); return false; })()`, 'Delete 关闭该项');
      await page.keyboard.press('Escape');
      await ev(`(() => { const t = document.querySelector('.tab .label'); t.closest('.tab').dispatchEvent(new MouseEvent('dblclick', { bubbles: true })); })()`);
      await until(`document.querySelector('.tab-rename')?.placeholder === '留空恢复自动标题'`, '改名框提示留空恢复');
      await page.keyboard.press('Escape');
    });
    await check('ST-17/18: project tooltip names the project; menus say why and group', async () => {
      ok((await ev(`document.querySelector('.project-row').title`)).startsWith('Vis\n'), '项目行悬停有项目名');
      await ev(`document.querySelector('.project-row').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 100, clientY: 100 }))`);
      const del = await until(`(() => { const b = [...document.querySelectorAll('.menu [role^=menuitem]')].find((x) => x.dataset.itemLabel === '删除空项目…'); return b ? { dis: b.getAttribute('aria-disabled'), title: b.title } : null; })()`, '项目菜单');
      ok(del.dis === 'true' && /先删除项目里的 2 个工作区/.test(del.title), `灰项说原因：${JSON.stringify(del)}`);
      await page.keyboard.press('Escape');
      await ev(`document.querySelector('.ws-row[data-ws="${ws1.id}"]').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 100, clientY: 140 }))`);
      const order = await until(`[...document.querySelectorAll('.menu > *')].map((x) => x.tagName === 'HR' ? '-' : x.dataset.itemLabel || '').filter((x, i) => i > 0).join('|')`, '工作区菜单');
      const core = ['选择工作目录…', '活动会话…', '创建检查点', '检查点…', '工作区详情…', '重命名工作区…', '复制路径', '删除工作区…'];
      const labels = order.split('|');
      ok(core.every((label, i) => labels.indexOf(label) >= 0 && (!i || labels.indexOf(core[i - 1]) < labels.indexOf(label))), `分组顺序：${order}`);
      await page.keyboard.press('Escape');
    });
    await check('ST-19: sash range for screen readers, double-click resets, a drag past 150 px collapses', async () => {
      const sash = `document.querySelector('.col-sash')`;
      ok(await ev(`${sash}.getAttribute('aria-valuemin') === '200' && ${sash}.getAttribute('aria-valuemax') === '480'`), 'aria 范围');
      const box = await ev(`(() => { const r = ${sash}.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + 200 }; })()`);
      await page.mouse.move(box.x, box.y); await page.mouse.down(); await page.mouse.move(box.x + 80, box.y, { steps: 4 }); await page.mouse.up();
      const wide = await until(`(() => { const w = document.querySelector('#sidebar').getBoundingClientRect().width; return w > 340 ? w : 0; })()`, '拖宽');
      const sash2 = await ev(`(() => { const r = ${sash}.getBoundingClientRect(); return r.left + r.width / 2; })()`);
      await page.mouse.dblclick(sash2, box.y);
      await until(`Math.abs(document.querySelector('#sidebar').getBoundingClientRect().width - 280) <= 2`, '双击复位 280');
      ok(wide < 380, `拖宽到 ${wide}`);
      await page.mouse.move(box.x, box.y); await page.mouse.down(); await page.mouse.move(80, box.y, { steps: 6 }); await page.mouse.up();
      await until(`document.querySelector('#sidebar').classList.contains('collapsed')`, '拖过 150 收起');
      await ev(`window.loom.command('toggleSidebar')`);
      await until(`!document.querySelector('#sidebar').classList.contains('collapsed')`, '⌘⇧B 复原');
    });
    await check('ST-20: a collapsed current workspace opens for an Agent started now', async () => {
      await ev(`document.querySelector('.ws-row[data-ws="${ws1.id}"] .tw').click()`);
      await until(`!document.querySelector('.t-row.agent-row[data-ws="${ws1.id}"]')`, '工作区 1 折叠');
      const a3 = await api('POST', '/api/agents', { ws: ws1.id, cwd: roots.api, profile: 'claude', context: 'root:' + roots.api });
      await until(`!!${rowOf(a3.id)}`, '新 Agent 的行可见（工作区自动展开）');
    });
    await check('FT38-01: 「增加对比度」 raises the ring and separators', async () => {
      const tok = (n) => ev(`getComputedStyle(document.documentElement).getPropertyValue('${n}').trim()`);
      await page.emulateMedia({ contrast: 'more' });
      ok((await tok('--ring')) === '#d4d4d4' && (await tok('--ring-w')) === '3px' && (await tok('--border')) === '#ffffff59', 'prefers-contrast: more 生效');
      await page.focus('.tab[aria-selected="true"]');
      await shot('contrast-more');
      await page.emulateMedia({ contrast: 'no-preference' });
      ok((await tok('--ring')) === '#a1a1a1' && (await tok('--ring-w')) === '2px', '关掉后恢复（默认环是 R-05 的 #a1a1a1）');
    });

    await check('FT112-02: 已中断 and 已完成 differ by shape in the sidebar dot', async () => {
      const glyph = (cls) => `${rowOf(a2.id)}?.querySelector('.st.${cls} svg')?.innerHTML || ''`;
      await setStatus(run2, 'done', { interrupted: true });
      const paused = await until(glyph('interrupted'), '已中断的图形');
      await setStatus(run2, 'done');
      const done = await until(glyph('complete'), '已完成的图形');
      ok(paused !== done && /M8\.5 6v12M15\.5 6v12/.test(paused), `两种图形不同：${paused} / ${done}`);
      ok((await ev(`${rowOf(a2.id)}.getAttribute('aria-label')`)).includes('已完成'), '悬停/读屏文字不变');
      await setStatus(run2, 'done', { interrupted: true });
      await until(glyph('interrupted'), '已中断');
      await shot('interrupted-vs-done');
    });
    await check('FT65-04: a hidden page reads no terminal list; shown again it reads at once', async () => {
      // The sidebar's whole-list read is the bare GET /api/terminals (the
      // current workspace's own list carries ?ws=).
      await ev(`(() => {
        window.__listReads = 0;
        const f = window.__realFetch || (window.__realFetch = window.fetch);
        window.fetch = (u, init) => { if (String(u) === '/api/terminals' && (init?.method || 'GET') === 'GET') window.__listReads++; return f(u, init); };
        window.__hide = true;
        Object.defineProperty(document, 'hidden', { configurable: true, get: () => window.__hide });
        Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => (window.__hide ? 'hidden' : 'visible') });
        document.dispatchEvent(new Event('visibilitychange'));
        __loom.bus.emit('terminals-changed');
      })()`);
      await page.waitForTimeout(1200);
      ok((await ev('window.__listReads')) === 0, '隐藏时事件触发的刷新不读终端列表');
      await ev(`(() => { window.__hide = false; document.dispatchEvent(new Event('visibilitychange')); })()`);
      try {
        await until('window.__listReads >= 1', '可见后立即读一次终端列表', 1500);
      } finally {
        await ev(`(() => { delete document.hidden; delete document.visibilityState; if (window.__realFetch) window.fetch = window.__realFetch; })()`);
      }
    });

    if (pageErrors.length) results.push({ name: 'page.errors', ok: false, error: pageErrors.slice(0, 3).join(' | ') });
    return results;
  } finally {
    try { await context?.close(); } catch {}
    try { await browser?.close(); } catch {}
    try { await mock?.stop(); } catch {}
    if (!KEEP) fs.rmSync(runHome, { recursive: true, force: true, maxRetries: 5 });
  }
}

const engines = opt('--engine') ? [opt('--engine')] : ['chromium', 'webkit'];
let pw;
try { pw = await loadPlaywright(); } catch (e) { console.error(`WebKit 环境不可用：${e.message}`); process.exit(3); }
let failed = 0;
for (const engine of engines) {
  console.log(`\n=== ${engine} ===`);
  try {
    const r = await runEngine(pw, engine);
    failed += r.filter((x) => !x.ok).length;
    for (const x of r.filter((y) => !y.ok)) console.log(`  ✗ ${engine}-${x.name}: ${x.error}`);
  } catch (e) {
    if (e.kind === 'unavailable') { console.error(`WebKit 环境不可用：${e.message}`); process.exit(3); }
    console.error(`${engine} 运行失败：${e.stack || e.message}`);
    failed++;
  }
}
console.log(failed ? `\nFAIL ${failed}` : `\nPASS（截图 ${SHOTS}）`);
process.exit(failed ? 1 : 0);
