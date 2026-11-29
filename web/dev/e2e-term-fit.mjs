#!/usr/bin/env node
// U146: a terminal's PTY columns must follow its pane width when the sibling
// browser pane closes, including inside the Mac shell where a native browser
// pane can hold the WKWebView's first responder (document.hasFocus() false
// while the window is the one the user is working in).
//
// Real loomd + ptyd in a private HOME/XDG, random loopback port and a
// SIGWINCH-aware fixture that records the kernel grid. Runs on Playwright
// WebKit (the Mac shell's engine) and Chromium; never silently skips WebKit.
//
//   node web/dev/e2e-term-fit.mjs [--engine webkit|chromium|both] [--loomd PATH]
//                                 [--shots DIR] [--keep]
//
// Covered:
//  1. terminal + browser horizontal split -> switch to another tab -> close the
//     browser pane in the background -> switch back (through the native
//     command path, so no DOM focus event). The fixture's kernel size, the
//     terminal's grid and /api/terminals must all equal the fitted grid.
//  2. `stty size` typed into a real shell terminal reports the same rows/cols.
//  3. two clients on one terminal: a visible-but-unfocused client and a
//     background client cannot resize the PTY; the active window's refit
//     claims its own grid and the other client adopts it.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(DIR, '..', '..');
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const flag = (k) => argv.includes(k);
const engineArg = argv.includes('--both') ? 'both' : opt('--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['webkit', 'chromium'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt('--shots', '/tmp/loom-term-fit'));
fs.mkdirSync(SHOTS, { recursive: true });
const KEEP = flag('--keep');

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const tagged = (kind, message) => Object.assign(new Error(message), { kind });

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw tagged('unavailable', `找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ') || '无'}）`);
}

function chromePath() {
  const home = process.env.HOME || os.homedir();
  const found = process.env.LOOM_CHROME || [
    path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),
    path.join(home, '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome'),
  ].find((c) => fs.existsSync(c));
  if (!found || !fs.existsSync(found)) throw tagged('unavailable', 'LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}

async function launchBrowser(pw, engine) {
  if (engine === 'webkit') {
    const cache = process.env.PLAYWRIGHT_BROWSERS_PATH || path.join(process.env.REAL_HOME || os.homedir(), '.cache/ms-playwright');
    if (!fs.existsSync(cache) || !fs.readdirSync(cache).some((n) => /^webkit/.test(n))) {
      throw tagged('unavailable', `没有找到 Playwright WebKit（${cache}）`);
    }
    try {
      return await pw.webkit.launch({ headless: true, timeout: 60000 });
    } catch (e) {
      throw tagged('unavailable', `Playwright WebKit 启动失败：${e.message.split('\n')[0]}`);
    }
  }
  try {
    return await pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
  } catch (e) {
    throw tagged('unavailable', `Chromium 启动失败：${e.message.split('\n')[0]}`);
  }
}

// The private env. Every child (loomd, ptyd, the fixture, Chromium) inherits it,
// so nothing can reach the user's live state or daemons.
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-term-fit-'));
const env = { ...process.env, PATH: safePath(), HOME: base + '/home', XDG_CONFIG_HOME: base + '/config', XDG_STATE_HOME: base + '/state', XDG_CACHE_HOME: base + '/cache', XDG_RUNTIME_DIR: base + '/runtime' };
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const k of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[k], { recursive: true, mode: 0o700 });
const tui = path.join(DIR, 'terminal-geometry-tui.py');
fs.chmodSync(tui, 0o755);
const profiles = [];
for (const engine of ENGINES) {
  profiles.push({ name: `TermFit ${engine}`, engine: 'other', command: tui, args: [path.join(base, 'tui-' + engine)] });
}
fs.mkdirSync(env.XDG_CONFIG_HOME + '/loom', { recursive: true });
fs.writeFileSync(env.XDG_CONFIG_HOME + '/loom/config.json', JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles,
}));
trackTestEnv(env);

const bin = loomdBinary(argv, path.join(base, 'bin'));
const port = await freePort();
const serverLog = fs.openSync(base + '/server.log', 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
let token = null;
let ws = null;
let ctx = null;
let root = null;
let auth = null;
const owned = new Set([serve.pid]);
const checks = [];
const errors = [];
const ok = (v, s) => { checks.push({ pass: !!v, assertion: s }); console.log(v ? 'PASS' : 'FAIL', s); if (!v) throw Error(s); };
async function until(fn, label, ms = 30000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { const v = await fn(); if (v) return v; } catch (e) { last = e; }
    await sleep(100);
  }
  throw Error('timeout: ' + label + (last?.message ? ': ' + last.message : ''));
}
const api = async (method, p, b) => {
  const r = await fetch(`http://127.0.0.1:${port}` + p, { method, headers: auth, body: b === undefined ? undefined : JSON.stringify(b) });
  if (!r.ok) throw Error(`${method} ${p} ${r.status} ${await r.text()}`);
  const t = await r.text();
  return t ? JSON.parse(t) : null;
};
const readPty = (id) => api('GET', '/api/terminals/' + id);

// The seam models the Mac shell: WebKit's page reports document.hasFocus()
// false while a native browser pane (a sibling WKWebView) holds the first
// responder, although the window stays key. The shell now pushes that key
// state as {type:"windowFocus"}; the page must treat it as ownership evidence.
const SEAM = `
  window.__tf = { focus: true, visibility: 'visible' };
  Object.defineProperty(document, 'hasFocus', { configurable: true, value: () => window.__tf.focus });
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => window.__tf.visibility });
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => window.__tf.visibility !== 'visible' });
`;
const pushWindowKey = (page, key) => page.evaluate(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'windowFocus',key:${key}}}))`);

const paneRef = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
function paneState(page, id) {
  return page.evaluate(`(()=>{const p=${paneRef(id)},t=p?.term,h=p?.host;if(!t||!h)return null;const r=h.getBoundingClientRect();let proposed=null;try{proposed=p.fit.proposeDimensions()||null}catch{}return {hostW:r.width,hostH:r.height,cols:t.cols,rows:t.rows,proposed,opened:p.opened,syncing:p.syncing,focus:document.hasFocus(),vis:document.visibilityState}})()`);
}
const paneReady = (page, id) => until(() => page.evaluate(`!!${paneRef(id)}?.opened && !${paneRef(id)}?.syncing`), 'pane ready');
const reveal = (page, id, focus = false) => page.evaluate(`(()=>{const p=${paneRef(id)};if(!p)return false;__loom.term.revealPane(p.key,{focus:${focus}});p.ensureOpen();p.refit();return true})()`);
// B1/R2: the text block starts at Orca's 4px left inset. The scrollbar is
// overlaid, so only the sub-cell rounding remainder remains on the right; the
// composer includes that remainder and ends in the same column.
function paneLayout(page, id) {
  return page.evaluate(`(()=>{
    const p=${paneRef(id)},t=p?.term,h=p?.host;
    if(!t||!h||!p.opened)return null;
    const hr=h.getBoundingClientRect();
    const xe=h.querySelector('.xterm'); if(!xe)return null;
    const xr=xe.getBoundingClientRect(), cs=getComputedStyle(xe);
    const sc=h.querySelector('.xterm-screen'); if(!sc)return null;
    const sr=sc.getBoundingClientRect(), scs=getComputedStyle(sc);
    const cell=t._core?._renderService?.dimensions?.css?.cell?.width||0;
    const box=p.el.querySelector('.dq-box'); const br=box?.getBoundingClientRect();
    return {hostL:hr.left,hostR:hr.right,xtermW:xr.width,
      padL:parseFloat(cs.paddingLeft)||0,padR:parseFloat(cs.paddingRight)||0,
      screenL:sr.left,screenR:sr.right,shiftL:parseFloat(scs.marginLeft)||0,
      cell,reserve:t.options.scrollback===0?0:(t.options.overviewRuler?.width||14),cols:t.cols,
      boxL:br?br.left:null,boxR:br?br.right:null};
  })()`);
}
// The two gaps from the pane edge to the xterm text block.
const paneGaps = (g) => ({ left: g.screenL - g.hostL, right: g.hostR - g.screenR });
async function checkEdges(page, id, label) {
  const g = await paneLayout(page, id);
  ok(!!g, `${label}: xterm measured`);
  const gaps = paneGaps(g);
  ok(Math.abs(gaps.left - 4) <= 0.05 && g.shiftL === 0,
    `${label}: xterm starts at the 4px left inset (left ${gaps.left.toFixed(2)}px, margin ${g.shiftL}px)`);
  ok(gaps.right >= 3.95 && gaps.right < 4 + g.cell + 0.05,
    `${label}: xterm right gap is 4px plus less than one cell (right ${gaps.right.toFixed(2)}px, cell ${g.cell.toFixed(2)}px)`);
  return g;
}
const samePTY = async (page, id) => {
  const [s, p] = await Promise.all([paneState(page, id), readPty(id)]);
  return !!s?.proposed && s.cols === s.proposed.cols && s.rows === s.proposed.rows && s.cols === p.cols && s.rows === p.rows;
};
async function settleGrid(page, id) {
  await until(() => page.evaluate(`!!${paneRef(id)}?.opened && !${paneRef(id)}?.syncing && ${paneRef(id)}.host.offsetWidth > 0`), 'pane measurable');
  let last = null;
  for (let i = 0; i < 80; i++) {
    const s = await paneState(page, id);
    if (s?.proposed && last?.cols === s.proposed.cols && last?.rows === s.proposed.rows) {
      await page.evaluate('__loom.term.refitAll()');
      await until(() => samePTY(page, id), 'grid settled to the PTY');
      return s.proposed;
    }
    last = s?.proposed || null;
    await sleep(100);
  }
  throw Error('terminal grid did not settle');
}
// A page opened after the terminal exists can reconcile before its context is
// restored; reload once, which is also what a returning window does.
async function ensurePane(page, id, label) {
  const state = () => page.evaluate(`(()=>{const p=${paneRef(id)};return p?{ctx:p.ctx||null}:null})()`);
  await until(async () => !!(await state()), `${label} pane exists`, 60000);
  if ((await state()).ctx === ctx) return;
  await page.reload();
  await until(() => page.evaluate('!!window.__loom'), `${label} app after reload`, 60000);
  await until(() => page.evaluate(`__loom.term.workspaceStatus()==='ready'`), `${label} list after reload`, 60000);
  await until(() => page.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), `${label} workspace`);
  await page.evaluate(`window.__loom.switchContext(${JSON.stringify(ctx)})`);
  await sleep(500);
  if ((await state()).ctx !== ctx) throw Error(`${label}: pane context ${(await state()).ctx} != ${ctx}`);
}
function tuiSizes(engine) {
  const f = path.join(base, 'tui-' + engine, 'sizes.jsonl');
  return fs.existsSync(f) ? fs.readFileSync(f, 'utf8').trim().split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
}
async function shellStty(page, id) {
  const p = paneRef(id);
  await page.evaluate(`${p}.term.focus()`);
  await page.keyboard.type('stty size');
  await page.keyboard.press('Enter');
  return until(async () => {
    const lines = await page.evaluate(`(()=>{const b=${p}.term.buffer.active;const out=[];for(let i=0;i<b.length;i++)out.push(b.getLine(i).translateToString(true));return out})()`);
    const hits = lines.map((l) => l.trim()).filter((l) => /^\d+ \d+$/.test(l));
    return hits.length ? hits[hits.length - 1] : null;
  }, 'stty size output', 15000);
}

let pw = null;
let browser = null;
const contexts = [];
try {
  await until(() => fs.existsSync(env.XDG_STATE_HOME + '/loom/token'), 'token');
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'health');
  for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) owned.add(+m[1]);
  root = base + '/project';
  fs.mkdirSync(root, { recursive: true });
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'TermFit private fixture', [root]);
  ctx = 'root:' + root;

  pw = await loadPlaywright();
  for (const engine of ENGINES) {
    console.log(`\n== ${engine} ==`);
    const profile = `TermFit ${engine}`;
    browser = await launchBrowser(pw, engine);
    const context = await browser.newContext({ viewport: { width: 1600, height: 1000 }, deviceScaleFactor: 1 });
    contexts.push(context);
    await context.addInitScript(SEAM);
    const page = await context.newPage();
    page.on('pageerror', (e) => errors.push(`${engine}: ${e}`));
    page.on('console', (m) => {
      // Terminal teardown closes the page's sockets; that is not a failure.
      if (m.type() === 'error' && !/WebSocket connection/.test(m.text())) errors.push(`${engine} console: ${m.text()}`);
    });
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await until(() => page.evaluate('!!window.__loom'), 'app');
    await until(() => page.evaluate(`__loom.term.workspaceStatus()==='ready'`), 'terminal list');
    await page.evaluate(`window.__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(() => page.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), 'workspace');
    await page.evaluate(`window.__loom.switchContext(${JSON.stringify(ctx)})`);
    await until(() => page.evaluate(`__loom.app.ui.ctx===${JSON.stringify(ctx)}`), 'context');
    // What the shell sends in didFinish: this window is key.
    await pushWindowKey(page, true);

    // ---- 1. `stty size` follows the fitted grid in a real shell ----
    const shell = await page.evaluate('__loom.term.newTerminal()');
    await paneReady(page, shell.id);
    const shellGrid = await settleGrid(page, shell.id);
    const shellPty = await readPty(shell.id);
    const stty = await shellStty(page, shell.id);
    ok(stty === `${shellPty.rows} ${shellPty.cols}`, `stty size reports the PTY grid (${stty} == ${shellPty.rows} ${shellPty.cols})`);
    ok(shellGrid.cols === shellPty.cols && shellGrid.rows === shellPty.rows, `shell pane fits its PTY (${shellGrid.cols}x${shellGrid.rows})`);
    await checkEdges(page, shell.id, 'shell at 1600');
    await page.screenshot({ path: path.join(SHOTS, `${engine}-01-shell.png`) });

    // ---- 2. Agent pane gets a browser split, then the split goes away in a
    //         background tab while a native pane holds the first responder ----
    const agent = await page.evaluate(`__loom.term.newAgent(${JSON.stringify(profile)})`);
    await paneReady(page, agent.id);
    await settleGrid(page, agent.id);
    const wide = await settleGrid(page, agent.id);
    // B1/R2 across pane widths: the grid keeps Orca's 4px left inset, and the
    // composer box starts and ends in the terminal's column.
    await page.evaluate(`${paneRef(agent.id)}.focus()`);
    ok(await page.evaluate(`window.loom.command('agentComposer')`) === true, 'Agent composer opens');
    await until(() => page.evaluate(`!!${paneRef(agent.id)}.el.querySelector('.dq-box')`), 'composer box');
    for (const width of [1600, 1100, 900]) {
      await page.setViewportSize({ width, height: 1000 });
      await settleGrid(page, agent.id);
      const g = await checkEdges(page, agent.id, `Agent at viewport ${width}`);
      const gaps = paneGaps(g);
      ok(Math.abs((g.boxL - g.hostL) - gaps.left) <= 1 && Math.abs((g.hostR - g.boxR) - gaps.right) <= 1,
        `Agent at viewport ${width}: composer box is in the terminal's column (box ${(g.boxL - g.hostL).toFixed(1)}/${(g.hostR - g.boxR).toFixed(1)}px, xterm ${gaps.left.toFixed(1)}/${gaps.right.toFixed(1)}px)`);
      if (width !== 1600) await page.screenshot({ path: path.join(SHOTS, `${engine}-06-gap-${width}.png`) });
    }
    await page.setViewportSize({ width: 1600, height: 1000 });
    await settleGrid(page, agent.id);
    const added = await page.evaluate(`(()=>{const p=${paneRef(agent.id)};return !!__loom.term.addPane({k:'browser',id:'tf-browser'},{ctx:p.ctx,nextTo:p.key,dir:'h',focus:false})})()`);
    ok(added, 'browser pane split to the right of the Agent terminal');
    await until(() => page.evaluate(`!!document.querySelector('[data-pane="browser:tf-browser"]')`), 'browser pane mounted');
    const narrow = await settleGrid(page, agent.id);
    const narrowPty = await readPty(agent.id);
    ok(narrow.cols < wide.cols && narrowPty.cols === narrow.cols, `split narrows both the pane and the PTY (${narrow.cols} < ${wide.cols})`);
    await checkEdges(page, agent.id, 'Agent after split');
    await page.screenshot({ path: path.join(SHOTS, `${engine}-02-split.png`) });

    // The user clicks into the native browser pane: the shell window stays
    // key, the page's document.hasFocus() becomes false.
    await page.evaluate('window.__tf.focus=false');
    await reveal(page, shell.id); // switch to another tab; no DOM focus event
    await until(() => page.evaluate(`document.hasFocus()===false`), 'native pane owns the responder');
    const marker = Date.now();
    await page.evaluate(`__loom.term.closePane('browser:tf-browser')`);
    await until(() => page.evaluate(`!document.querySelector('[data-pane="browser:tf-browser"]')`), 'browser pane closed in the background');

    // Back to the Agent tab through the native command path: activate() runs
    // but no DOM focus event fires, so the pre-fix build dropped the refit.
    await reveal(page, agent.id, false);
    await until(async () => {
      const p = await readPty(agent.id);
      const s = await paneState(page, agent.id);
      return p.cols === s?.proposed?.cols && p.cols > narrow.cols;
    }, 'PTY follows the widened pane', 20000);
    const back = await paneState(page, agent.id);
    const backPty = await readPty(agent.id);
    ok((await page.evaluate('document.hasFocus()')) === false, 'the page still reports no DOM focus (native pane case)');
    ok(back.cols === back.proposed.cols && backPty.cols === back.proposed.cols, `PTY follows the widened pane (${backPty.cols} == ${back.proposed.cols})`);
    const observed = await until(() => {
      const rows = tuiSizes(engine).filter((x) => x.t * 1000 > marker && x.cols === back.proposed.cols);
      return rows.length ? rows[rows.length - 1] : null;
    }, 'fixture observed the widened grid');
    ok(observed.cols === backPty.cols, `fixture kernel size is the fitted width (${observed.cols})`);
    await page.screenshot({ path: path.join(SHOTS, `${engine}-03-after-close.png`) });

    // ---- 3. Second client: passive/background views do not steal the size;
    //         the active window re-claims its own grid ----
    const other = await browser.newContext({ viewport: { width: 900, height: 800 }, deviceScaleFactor: 1 });
    contexts.push(other);
    await other.addInitScript(SEAM);
    const pageB = await other.newPage();
    pageB.on('pageerror', (e) => errors.push(`${engine} B: ${e}`));
    await pageB.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await until(() => pageB.evaluate('!!window.__loom'), 'second app');
    await until(() => pageB.evaluate(`__loom.term.workspaceStatus()==='ready'`), 'second list');
    await pageB.evaluate(`window.__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(() => pageB.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), 'second workspace');
    await pageB.evaluate(`window.__loom.switchContext(${JSON.stringify(ctx)})`);
    await ensurePane(pageB, agent.id, 'second view');
    await reveal(pageB, agent.id, false);
    await paneReady(pageB, agent.id);
    await pushWindowKey(pageB, true);
    const bWide = await settleGrid(pageB, agent.id);
    ok(bWide.cols < back.cols, `second client proposes its own narrower grid (${bWide.cols} < ${back.cols})`);
    // A passive (visible but not the active window) view must not resize the PTY.
    await pageB.evaluate('window.__tf.focus=false');
    await pushWindowKey(pageB, false);
    await sleep(300);
    const passive = await readPty(agent.id);
    ok(passive.cols === bWide.cols, 'a passive second view keeps the PTY at its owner grid');
    // The first window (still no DOM focus) is the active one: a local refit
    // reclaims the wide grid.
    await page.evaluate('__loom.term.refitAll()');
    await until(async () => (await readPty(agent.id)).cols === back.cols, 'active window reclaims its grid', 20000);
    ok((await readPty(agent.id)).cols === back.cols, 'the active window re-claims the wide grid');
    ok(!!await until(async () => (await paneState(pageB, agent.id))?.cols === back.cols, 'passive view adopts the owner grid'), 'passive view adopts the owner grid');
    await page.screenshot({ path: path.join(SHOTS, `${engine}-04-multiclient.png`) });

    // ---- 4. The same flow inside a real shell: stty size must report the
    //         widened fit after the sibling pane closed in the background. ----
    await page.evaluate('window.__tf.focus=true'); // the split is created while the page has keyboard focus
    await reveal(page, shell.id);
    await page.evaluate(`(()=>{const p=${paneRef(shell.id)};return !!__loom.term.addPane({k:'browser',id:'tf-shell-browser'},{ctx:p.ctx,nextTo:p.key,dir:'h',focus:false})})()`);
    await until(() => page.evaluate(`!!document.querySelector('[data-pane="browser:tf-shell-browser"]')`), 'shell browser pane mounted');
    const shellNarrow = await settleGrid(page, shell.id);
    await page.evaluate('window.__tf.focus=false');
    await reveal(page, agent.id); // background the shell's tab
    await page.evaluate(`__loom.term.closePane('browser:tf-shell-browser')`);
    await reveal(page, shell.id, false);
    const shellBack = await until(async () => {
      const p = await readPty(shell.id);
      const s = await paneState(page, shell.id);
      return p.cols === s?.proposed?.cols && p.cols > shellNarrow.cols ? { pty: p, pane: s } : null;
    }, 'shell PTY follows the widened pane', 20000);
    ok(shellBack.pty.cols === shellBack.pane.proposed.cols, `shell PTY follows the widened pane (${shellBack.pty.cols} == ${shellBack.pane.proposed.cols})`);
    const sttyBack = await shellStty(page, shell.id);
    ok(sttyBack === `${shellBack.pty.rows} ${shellBack.pty.cols}`, `stty size after the flow reports the fitted grid (${sttyBack} == ${shellBack.pty.rows} ${shellBack.pty.cols})`);
    await page.screenshot({ path: path.join(SHOTS, `${engine}-05-shell-after-flow.png`) });

    // Delete this engine's terminals so the next engine starts clean.
    for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id);
    await browser.close();
    browser = null;
  }

  ok(errors.length === 0, `no page errors (${errors.length})`);
} catch (e) {
  errors.push(e.stack || e.message);
  console.error(e.message);
  process.exitCode = 1;
  try {
    fs.writeFileSync(path.join(base, 'failure.json'), JSON.stringify({ checks, errors, pty: await api('GET', '/api/terminals') }, null, 2));
  } catch { /* diagnostics only */ }
} finally {
  try { for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id); } catch { /* gone */ }
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* stopped */ }
  try {
    const s = execFileSync(bin, ['status'], { env, encoding: 'utf8' });
    const m = s.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) process.kill(+m[1], 'SIGTERM');
  } catch { /* ptyd gone */ }
  for (const c of contexts) { try { await c.close(); } catch { /* gone */ } }
  try { await browser?.close(); } catch { /* gone */ }
  const leftover = await stopOwned(recordOwned(env), env);
  fs.writeFileSync(path.join(base, 'result.json'), JSON.stringify({ engines: ENGINES, checks, errors, leftover }, null, 2));
  console.log('Artifacts:', base);
  if (leftover.length) { console.error('residual PIDs:', leftover); process.exitCode = 1; }
}
