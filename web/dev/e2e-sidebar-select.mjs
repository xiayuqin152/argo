#!/usr/bin/env node
// U139: the sidebar must show exactly one current row — the Agent being viewed,
// or its Workspace when the view shows no Agent. Real loomd + ptyd + Chromium,
// two Projects x two Workspaces x two managed fake Agents, private HOME/XDG.
//
//   node web/dev/e2e-sidebar-select.mjs [--loomd <path>] [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-sidebar-select');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'lss-ui-'));
const env = { PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
for (const d of [`${runtime}/h`, `${runtime}/c`, `${runtime}/s`, `${runtime}/d`, `${runtime}/k`, `${runtime}/r`, `${runtime}/bin`]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
// A managed Claude launch ignores every argv; the CLI only answers the two
// probes loomd uses before launching it.
const fake = `${runtime}/bin/fakecc`;
fs.writeFileSync(fake, '#!/bin/sh\ncase "$1" in\n--version) echo "2.1.289 (Claude Code)"; exit 0;;\nagents) echo "[]"; exit 0;;\nesac\nexec /usr/bin/sleep 600\n', { mode: 0o700 });
for (const name of ['claude', 'codex', 'gemcc', 'altcc', 'extcli', 'traexcc', 'code', 'openvscode-server']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, '#!/bin/sh\nif [ "$1" = agents ]; then echo "[]"; exit; fi\necho "fake"\nexit 0\n', { mode: 0o700 });
}
const config = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(config, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${config}/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [
  { name: 'Fixture Agent', engine: 'claude', command: fake },
] }), { mode: 0o600 });
const roots = [`${env.HOME}/proj-a`, `${env.HOME}/proj-b`];
for (const p of roots) fs.mkdirSync(p, { recursive: true });
const token = 'd'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const children = [];
const allPids = new Set();
let serve, ptyd, chrome, page, base = '';
const checks = [];
const errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 30000) => {
  const end = Date.now() + ms; let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(100); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const ev = (js) => page.evaluate(js);
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const until = (js, label, ms) => wait(() => ev(`!!(${js})`), label, ms);
async function click(selector) {
  const r = await ev(`(() => { const el = document.querySelector(${JSON.stringify(selector)}); if (!el) throw new Error('missing click target: ' + ${JSON.stringify(selector)}); el.scrollIntoView({block:'nearest'}); const b = el.getBoundingClientRect(); return {x:b.x+Math.min(b.width/2,40), y:b.y+b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', button: 'left', clickCount: 1, ...r });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', button: 'left', clickCount: 1, ...r });
  await sleep(400);
}
// Opening an Agent from its sidebar row is a double click (or Enter); a single
// click only selects it (设置「侧栏点击跟随」 is off by default, 11-08).
async function dblclick(selector) {
  const r = await ev(`(() => { const el = document.querySelector(${JSON.stringify(selector)}); if (!el) throw new Error('missing click target: ' + ${JSON.stringify(selector)}); el.scrollIntoView({block:'nearest'}); const b = el.getBoundingClientRect(); return {x:b.x+Math.min(b.width/2,40), y:b.y+b.height/2}; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  for (const clickCount of [1, 2]) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', button: 'left', clickCount, ...r });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', button: 'left', clickCount, ...r });
  }
  await sleep(400);
}
async function key(name, code) {
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: name, windowsVirtualKeyCode: code, nativeVirtualKeyCode: code });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: name, windowsVirtualKeyCode: code, nativeVirtualKeyCode: code });
  await sleep(200);
}
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${out}/${name}.png`;
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  return file;
}
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log); children.push(child); allPids.add(child.pid); return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await wait(() => child.exitCode !== null || child.signalCode !== null, 'process stops', 10000);
}
async function startDaemon(name = 'loomd') {
  const port = await freePort();
  base = `http://127.0.0.1:${port}`;
  serve = start(['serve', '--port', String(port), '--token-file', tokenFile], name);
  await wait(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 60000);
  return serve;
}

// Every row: identity, the ARIA current marker, and the painted background.
const rowState = () => ev(`(() => {
  const parse = (s) => {
    const srgb = s.match(/color\\(srgb ([^)]+)\\)/);
    if (srgb) { const p = srgb[1].split(/[ /]+/).map(Number); return { r: p[0], g: p[1], b: p[2], a: p[3] ?? 1, css: s }; }
    const rgb = s.match(/rgba?\\(([^)]+)\\)/);
    if (rgb) { const p = rgb[1].split(/[ ,/]+/).map(Number); return { r: p[0] / 255, g: p[1] / 255, b: p[2] / 255, a: p[3] ?? 1, css: s }; }
    // Chromium serialises some color-mix() results as oklab().
    const lab = s.match(/oklab\\(([^)]+)\\)/);
    if (lab) {
      const p = lab[1].split(/[ /]+/).map(Number);
      const [L, A, B] = p; const alpha = p[3] ?? 1;
      const l_ = L + 0.3963377774 * A + 0.2158037573 * B;
      const m_ = L - 0.1055613458 * A - 0.0638541728 * B;
      const s_ = L - 0.0894841775 * A - 1.2914855480 * B;
      const l = l_ ** 3, m = m_ ** 3, q = s_ ** 3;
      const enc = (v) => { const c = v <= 0.0031308 ? 12.92 * v : 1.055 * (v ** (1 / 2.4)) - 0.055; return Math.min(1, Math.max(0, c)); };
      return { r: enc(4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * q),
        g: enc(-1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * q),
        b: enc(-0.0041960863 * l - 0.7034186147 * m + 1.7076147010 * q), a: alpha, css: s };
    }
    return { r: 0, g: 0, b: 0, a: 0, css: s };
  };
  return [...document.querySelectorAll('#sidebar .t-row')].map((r) => {
    const cs = getComputedStyle(r);
    // A workspace selection is painted on its containing card. Measure the
    // actual layered surface, not just the transparent row over that card.
    let bg = parse(cs.backgroundColor);
    for (let parent = r.parentElement; parent && parent.id !== 'sidebar'; parent = parent.parentElement) {
      const behind = parse(getComputedStyle(parent).backgroundColor), a = bg.a + behind.a * (1 - bg.a);
      if (a) bg = { r: (bg.r * bg.a + behind.r * behind.a * (1 - bg.a)) / a,
        g: (bg.g * bg.a + behind.g * behind.a * (1 - bg.a)) / a,
        b: (bg.b * bg.a + behind.b * behind.a * (1 - bg.a)) / a, a };
    }
    bg.css = JSON.stringify([bg.r, bg.g, bg.b, bg.a]);
    const rail = getComputedStyle(r, '::before');
    const nm = r.querySelector('.nm');
    const mutedEl = r.querySelector('.count-pill') || r.querySelector('.agent-title-field') || r.querySelector('.ic');
    return {
      id: r.dataset.id, ws: r.dataset.ws || null, kind: r.classList.contains('agent-row') ? 'agent' : r.classList.contains('ws-row') ? 'ws' : 'project',
      selected: r.getAttribute('aria-selected') === 'true', focused: document.activeElement === r,
      outline: cs.outlineStyle === 'solid' ? cs.outlineWidth : 'none',
      bg, rail: parse(rail.backgroundColor), railDisplay: rail.display,
      text: parse(nm ? getComputedStyle(nm).color : cs.color),
      muted: mutedEl ? parse(getComputedStyle(mutedEl).color) : null,
      sidebar: parse(getComputedStyle(document.getElementById('sidebar')).backgroundColor),
    };
  });
})()`);
const selectedRows = async () => (await rowState()).filter((r) => r.selected);
// Read one row while the pointer is over it; this is the real hover style the
// user sees, not a second CSS guess.
async function hoverRow(id) {
  const box = await ev(`(() => { const el = document.querySelector(${JSON.stringify('.t-row[data-id="' + id + '"]')}); if (!el) return null; el.scrollIntoView({block:'nearest'}); const b = el.getBoundingClientRect(); return {x:b.x+Math.min(b.width/2,40), y:b.y+b.height/2}; })()`);
  if (!box) return null;
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: box.x, y: box.y });
  await sleep(160);
  const row = (await rowState()).find((r) => r.id === id) || null;
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 1, y: 1 });
  await sleep(80);
  return row;
}
const workspaceRow = (ws) => `.t-row[data-id="ws:${ws}"]`;
const agentRow = (terminal) => `.t-row[data-id="agent:${terminal}"]`;
const projectRow = (project) => `.t-row[data-id="project:${project}"]`;
// WCAG AA arithmetic over the computed colours (the current row's wash is
// translucent, so composite it over the sidebar first).
const over = (fg, bg) => ({ r: fg.r * fg.a + bg.r * (1 - fg.a), g: fg.g * fg.a + bg.g * (1 - fg.a), b: fg.b * fg.a + bg.b * (1 - fg.a) });
const channel = (v) => (v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4);
const luminance = (c) => 0.2126 * channel(c.r) + 0.7152 * channel(c.g) + 0.0722 * channel(c.b);
const contrast = (a, b) => { const [x, y] = [luminance(a), luminance(b)].sort((m, n) => n - m); return (x + 0.05) / (y + 0.05); };
// The current row is unique. When it is an Agent, it is the visible terminal
// and its Workspace is no longer current; when it is a Workspace, no Agent is
// being viewed. Its surface matches Orca's WorktreeCard primary active style:
// a neutral wash (no saturated fill) and no rail at all: the focused row is
// told apart by its brighter title, not by a coloured bar. Hover must still
// look different.
async function okCurrent(label, { ws = null, agent = null } = {}) {
  await wait(async () => {
    const selected = (await rowState()).filter(r => r.selected);
    return selected.length === 1 && (agent ? selected[0].id === 'agent:' + agent : selected[0].ws === ws);
  }, label + '：目标当前态已渲染');
  const rows = await rowState();
  const selected = rows.filter((r) => r.selected);
  ok(selected.length === 1, `${label}：恰有一行当前态（实际 ${selected.length}）`);
  const cur = selected[0];
  if (agent) ok(cur.id === `agent:${agent}`, `${label}：当前行是 Agent ${agent}`);
  if (ws) ok(cur.ws === ws, `${label}：当前行属于工作区 ${ws}`);
  const plain = rows.find((r) => !r.selected && r.kind === cur.kind && r.id !== cur.id)
    || rows.find((r) => !r.selected && r.ws === cur.ws)
    || rows.find((r) => !r.selected);
  ok(cur.bg.a > 0 && cur.bg.css !== plain.bg.css, `${label}：当前行背景与普通行不同（${cur.bg.css} vs ${plain.bg.css}）`);
  const spread = Math.max(cur.bg.r, cur.bg.g, cur.bg.b) - Math.min(cur.bg.r, cur.bg.g, cur.bg.b);
  ok(spread < 0.03, `${label}：当前行是 Orca 中性洗而不是饱和色块（通道差 ${spread.toFixed(3)}）`);
  ok(cur.railDisplay === 'none', `${label}：当前行不画左侧轨道（Orca 卡片选中只用底色与标题变亮；::before display=${cur.railDisplay}）`);
  const rowBg = over(cur.bg, cur.sidebar);
  const textRatio = contrast(cur.text, rowBg);
  ok(textRatio >= 4.5, `${label}：主文字满足 WCAG AA（${textRatio.toFixed(2)}:1）`);
  if (cur.muted) {
    const mutedRatio = contrast(cur.muted, rowBg);
    ok(mutedRatio >= 4.5, `${label}：次要文字满足 WCAG AA（${mutedRatio.toFixed(2)}:1）`);
  }
  const hover = await hoverRow(plain.id);
  ok(hover && hover.bg.css !== cur.bg.css, `${label}：当前行与 hover 明显不同（${cur.bg.css} vs ${hover?.bg.css}）`);
  if (agent) {
    const wsRow = rows.find((r) => r.kind === 'ws' && r.ws === ws);
    if (wsRow) ok(!wsRow.selected, `${label}：当前 Agent 所在的工作区行不再处于当前态`);
  }
  return cur;
}

try {
  ptyd = start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  await startDaemon();

  const projects = [];
  for (let i = 0; i < 2; i++) {
    const p = await api('POST', '/api/projects', { name: `项目 ${i + 1}`, path: roots[i] });
    const ws2 = await api('POST', '/api/workspaces', { projectId: p.project.id, name: `项目 ${i + 1} · 工作区 2` });
    projects.push({ project: p.project, ws1: p.workspace, ws2 });
  }
  const agents = [];
  for (const p of projects) {
    for (const ws of [p.ws1, p.ws2]) {
      for (let i = 1; i <= 2; i++) {
        const t = await api('POST', '/api/agents', { ws: ws.id, cwd: ws.path, profile: 'Fixture Agent', context: 'root:' + ws.path, cols: 100, rows: 30 });
        agents.push({ project: p.project.id, ws: ws.id, terminal: t.id, pid: t.pid });
        if (t.pid) allPids.add(t.pid);
      }
    }
  }
  const shell = await api('POST', '/api/terminals', { ws: projects[0].ws2.id, cwd: projects[0].ws2.path, context: 'root:' + projects[0].ws2.path, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 100, rows: 30 });
  if (shell.pid) allPids.add(shell.pid);
  const first = projects[0].ws1;
  // Start with a real plain terminal: Agent auto-adoption at boot would
  // otherwise make an Agent, rather than its Workspace, current.
  const initialShell = await api('POST', '/api/terminals', { ws: first.id, cwd: first.path, context: 'root:' + first.path, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 100, rows: 30 });
  if (initialShell.pid) allPids.add(initialShell.pid);
  const ui = { ctx: 'root:' + first.path, codeHidden: true, editorState: 1, editorTabs: { tabs: [], active: null, manual: true }, contexts: {}, sizes: { sidebar: 300, code: 0.46 }, selected: [], collapsed: [] };

  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text); });
  await page.send('Runtime.enable'); await page.send('Log.enable'); await page.send('Page.enable'); await page.send('Network.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1200, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.ws.${first.id}', ${JSON.stringify(JSON.stringify(ui))}); localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(first.id))});` });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, 'app ready');
  await ev(`__loom.app.settings.sidebarFollowOnPress = false; true`);
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 8`, '8 Agent rows');
  await until(`document.querySelectorAll('#sidebar .ws-row').length === 4`, '4 Workspace rows');
  await until(`document.querySelectorAll('#sidebar .project-row').length === 2`, '2 Project rows');
  await until(`__loom.term.focusTerminal(${JSON.stringify(initialShell.id)})`, 'initial plain terminal is available');
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(initialShell.id)}`, 'initial plain terminal is visible');
  await shot('01-initial');
  await okCurrent('初始视图', { ws: first.id });

  // Project rows are containers: keyboard focus highlights them, a click only
  // toggles the disclosure and never makes a Project the current row.
  const search = q('#sidebar .sb-search input');
  await ev(`${search}.focus()`);
  await key('ArrowDown', 40);
  const projectFocus = await ev(`(() => { const r = ${q(projectRow(projects[0].project.id))}; return r && document.activeElement === r ? getComputedStyle(r).outlineStyle + ' ' + getComputedStyle(r).outlineWidth : 'not-focused'; })()`);
  ok(projectFocus.startsWith('solid'), '键盘焦点落在项目行时显示焦点环');
  const beforeProject = await selectedRows();
  await click(projectRow(projects[0].project.id));
  const afterProject = await selectedRows();
  ok(afterProject.length <= 1, '点击项目行不会新增第二个当前行');
  ok((await rowState()).find((r) => r.kind === 'project' && r.id === `project:${projects[0].project.id}`)?.selected === false, '项目行本身不算当前态');
  if (beforeProject.length && afterProject.length) ok(afterProject[0].id === beforeProject[0].id, '折叠项目不改变当前项的身份');
  await shot('02-project-focused-collapsed');
  await click(projectRow(projects[0].project.id)); // re-open
  await until(`document.querySelectorAll('#sidebar .agent-row').length === 8`, 'project reopened');

  // Clicking a Workspace switches the view; its visible Agent (if any) is the
  // one current row.
  await click(workspaceRow(projects[0].ws2.id));
  await until(`__loom.app.wsId === ${JSON.stringify(projects[0].ws2.id)}`, 'workspace switched');
  const ws2Agents = agents.filter((a) => a.ws === projects[0].ws2.id);
  const ws2Current = await okCurrent('点击工作区后', { ws: projects[0].ws2.id });
  await shot('03-after-workspace');

  // Clicking each Agent moves the one current row, never leaving the
  // Workspace row or the previous Agent selected.
  const before = await ev('__loom.term.currentTerminalId()');
  await click(agentRow(ws2Agents[0].terminal));
  ok(await ev(`document.querySelector(${JSON.stringify(agentRow(ws2Agents[0].terminal))}).getAttribute('aria-selected') === 'true' && __loom.term.currentTerminalId() === ${JSON.stringify(before)}`), '单击 Agent 行只选中它，可见终端不变');
  await dblclick(agentRow(ws2Agents[0].terminal));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(ws2Agents[0].terminal)}`, 'first Agent is the visible terminal');
  await okCurrent('打开 Agent 1 后', { ws: projects[0].ws2.id, agent: ws2Agents[0].terminal });
  // OR-020: before the first usage report the pane header must not show
  // 「上下文 — · 压缩 —」 (it reads like a read failure and squeezes the title).
  ok(await ev(`(() => { const p = document.querySelector('.pane[data-term="${ws2Agents[0].terminal}"]'); const u = p?.querySelector('.pane-usage'); return !!u && !u.textContent.includes('—') && !p.textContent.includes('上下文 —'); })()`), '用量尚未报告时不显示「上下文 — · 压缩 —」');
  await shot('04-after-agent-1');
  await dblclick(agentRow(ws2Agents[1].terminal));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(ws2Agents[1].terminal)}`, 'second Agent is the visible terminal');
  await okCurrent('打开 Agent 2 后', { ws: projects[0].ws2.id, agent: ws2Agents[1].terminal });
  await shot('05-after-agent-2');

  // OR-006: a completed, unseen Agent is pinned, and opening it must not move
  // the row (marking it seen used to drop it to the bottom mid-click).
  const firstAgent = ws2Agents[0].terminal;
  const rowOrder = () => ev(`[...document.querySelectorAll('#sidebar .agent-row')].map(r=>r.dataset.id).join(',')`);
  await ev(`(async () => {
    const m = __loom.app.agentsByWs.get(${JSON.stringify(projects[0].ws2.id)});
    const a = m.find((x) => x.terminal === ${JSON.stringify(firstAgent)});
    const b = m.find((x) => x.terminal === ${JSON.stringify(ws2Agents[1].terminal)});
    // A completed unseen Agent used to outrank the running one; opening it
    // clears unread and dropped it below. The running peer makes that visible.
    a.state = 'done'; a.stateText = '已完成'; a.stateStartedAt = new Date(Date.now() - 60000).toISOString(); a.unread = true;
    b.state = 'working'; b.stateText = '运行中'; b.stateStartedAt = new Date().toISOString();
    (await import('/js/util.js')).bus.emit('agents');
  })()`);
  await until(`!!document.querySelector(${JSON.stringify('.agent-row[data-id="agent:' + firstAgent + '"].unread')})`, 'done-unread Agent rendered');
  const pinned = await rowOrder();
  await dblclick(agentRow(firstAgent));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(firstAgent)}`, 'reopened Agent is visible');
  await sleep(500);
  // The row must actually have been marked seen; otherwise the order check
  // below could pass without exercising the bug.
  ok(await ev(`(() => { const run = [...__loom.app.agents].find(([, a]) => a.terminal === ${JSON.stringify(firstAgent)})?.[0]; return !!run && __loom.app.agents.get(run)?.unread === false; })()`), 'OR-006：打开 Agent 会清除未读');
  ok((await rowOrder()) === pinned, 'OR-006：查看已完成的 Agent 不改变侧栏顺序');

  // An Agent event redraws the whole tree; the current identity must survive.
  await ev(`(async () => { (await import('/js/util.js')).bus.emit('agents'); })()`);
  await sleep(900);
  await okCurrent('Agent 事件重绘后', { ws: projects[0].ws2.id, agent: firstAgent });
  await shot('06-after-redraw');

  // A plain shell terminal has no Agent row: the Workspace becomes current.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(shell.id)}`, 'shell is the visible terminal');
  await okCurrent('当前终端不是 Agent 时', { ws: projects[0].ws2.id });
  await shot('07-shell-visible-workspace-current');

  // Switching to another Project/Workspace recomputes from that view, not
  // from the previous highlight.
  await click(workspaceRow(projects[1].ws1.id));
  await until(`__loom.app.wsId === ${JSON.stringify(projects[1].ws1.id)}`, 'second project workspace switched');
  await okCurrent('切换项目与工作区后', { ws: projects[1].ws1.id });
  await shot('08-other-workspace');

  await ev(`__loom.switchWorkspace(${JSON.stringify(projects[0].ws2.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(projects[0].ws2.id)}`, 'back to first project workspace');
  await dblclick(agentRow(ws2Agents[0].terminal));
  await until(`__loom.term.currentTerminalId() === ${JSON.stringify(ws2Agents[0].terminal)}`, 'Agent restored');
  await okCurrent('切回后再次打开 Agent', { ws: projects[0].ws2.id, agent: ws2Agents[0].terminal });

  assert.deepEqual(errors, []);
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} sidebar current-row assertions; Chromium errors 0`);
} catch (e) {
  console.error(e.stack);
  if (page) { try { await shot('failure'); fs.writeFileSync(`${out}/failure-dom.txt`, await ev('document.body.innerText')); } catch {} }
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, failure: String(e), count: checks.length }, null, 2));
  process.exitCode = 1;
} finally {
  if (page) page.close();
  if (chrome) await chrome.close();
  for (const child of children.reverse()) { try { await stop(child); } catch { try { process.kill(-child.pid, 'SIGKILL'); } catch {} } }
  await sleep(350);
  for (const pid of allPids) { try { process.kill(pid, 'SIGTERM'); } catch {} }
  await sleep(400);
  const alive = [];
  for (const pid of allPids) { try { process.kill(pid, 0); const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8'); if (!stat.includes(') Z ')) alive.push(pid); } catch {} }
  fs.rmSync(runtime, { recursive: true, force: true });
  const cleanup = { runtimePath: runtime, runtimeRemoved: !fs.existsSync(runtime), checkedPids: [...allPids], remainingPids: alive, profilesRemoved: !chrome || !fs.existsSync(chrome.profile) };
  fs.writeFileSync(`${out}/cleanup.json`, JSON.stringify(cleanup, null, 2));
  console.log('CLEANUP ' + JSON.stringify(cleanup));
  if (alive.length) process.exitCode = 1;
}
