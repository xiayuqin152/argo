#!/usr/bin/env node
// Real terminal search acceptance: private HOME/XDG, a real loomd/ptyd and a
// real Chromium (no mock server). Three terminals print different lines; the
// third one switches to the alternate screen; a second workspace holds one
// more. Checks Cmd+F in one terminal, workspace-wide search grouping and
// clicking, the preview-only notice for full-screen output, and (FT10-01 /
// UN-L:terminal_search) ⇧⌘F, the 全部工作区 scope grouped by workspace, a jump
// into the other workspace, a jump to a match across a hard line break, and
// that a newer search or closing the box aborts the request in flight while
// the previous answer stays on screen. Saves screenshots at 1280 and 900 px.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, connectPage, CHROME, killStarted, processStart } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const shots = process.env.LOOM_SEARCH_SHOTS || fs.mkdtempSync(path.join(os.tmpdir(), 'argo-terminal-search-shots-'));
fs.mkdirSync(shots, { recursive: true });
// A fresh directory per run: a PID-named one is reused when PIDs repeat (a
// sandbox starts every run at the same PID) and the new daemon reads the last
// run's state.
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-terminal-search-'));
const KEEP = process.argv.includes('--keep');
const env = {
  ...process.env, HOME: path.join(base, 'home'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_STATE_HOME: path.join(base, 'state'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_RUNTIME_DIR: path.join(base, 'runtime'), LANG: 'C.UTF-8',
};
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const k of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[k], { recursive: true, mode: 0o700 });
// FT171-01: a Claude-engine TUI at its input box (as in e2e-quick-commands):
// raw tty, every read logged as one JSON line to $HOME/prompt-claude.log.
// Real CLIs on PATH are shadowed by stubs that exit.
const cliBin = path.join(base, 'cli');
fs.mkdirSync(cliBin, { recursive: true, mode: 0o700 });
env.PATH = safePath(cliBin);
fs.writeFileSync(path.join(cliBin, 'prompt-claude'), `#!/usr/bin/python3
import json, os, sys, tty
if sys.argv[1:2] == ['agents']: sys.exit(0)
sys.stdout.write('\\r\\n❯ ')
sys.stdout.flush()
tty.setraw(0)
log = open(os.path.join(os.environ['HOME'], 'prompt-claude.log'), 'a')
log.write('ready\\n'); log.flush()
while True:
    b = os.read(0, 4096)
    if not b: break
    log.write(json.dumps(b.decode('utf-8', 'replace')) + '\\n'); log.flush()
`, { mode: 0o700 });
for (const name of ['claude', 'codex', 'gemini', 'gemcc', 'altcc', 'dscc', 'mycc']) fs.writeFileSync(path.join(cliBin, name), '#!/bin/sh\nexit 127\n', { mode: 0o700 });
const promptLog = () => { try { return fs.readFileSync(path.join(env.HOME, 'prompt-claude.log'), 'utf8'); } catch { return ''; } };
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'), { recursive: true });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'Prompt Claude', engine: 'claude', command: path.join(cliBin, 'prompt-claude') }],
}));

const argv = process.argv.slice(2);
const bin = loomdBinary(argv, base);

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const port = await freePort();
const debug = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
trackTestEnv(env);
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
let chrome, page, token, ws, ws2, alpha, beta, tui, gamma, agent, chromeStart;
const checks = [];
const errors = [];
const ownedPIDs = new Set([serve.pid]);
const ok = (v, text) => { checks.push({ pass: !!v, text }); console.log(v ? 'PASS' : 'FAIL', text); if (!v) throw new Error('FAIL ' + text); };
async function until(fn, text, timeout = 15000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch { /* starting */ } await sleep(50); }
  throw new Error('timeout: ' + text + '; last=' + JSON.stringify(last));
}
let auth;
const api = async (method, p, b) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: b === undefined ? undefined : JSON.stringify(b) });
  if (!r.ok) throw new Error(`${method} ${p} ${r.status} ${await r.text()}`);
  return r.json();
};
const key = async (code, k, mods = 0, vk = 0) => {
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', code, key: k, modifiers: mods, windowsVirtualKeyCode: vk });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', code, key: k, modifiers: mods, windowsVirtualKeyCode: vk });
};
const shot = async (name) => {
  const png = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(shots, name), Buffer.from(png.data, 'base64'));
  return path.join(shots, name);
};
const ev = (js) => page.evaluate(js);

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')));
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'));
  try { for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) ownedPIDs.add(+m[1]); } catch { /* ptyd not listed yet */ }
  const root = path.join(base, 'project');
  fs.mkdirSync(root, { recursive: true });
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Terminal search fixture', [root]);
  const ctx = 'root:' + root;
  const mk = (title, script) => api('POST', '/api/terminals', {
    ws: ws.id, cwd: root, context: ctx, cols: 100, rows: 30, title,
    command: ['/bin/sh', '-c', script],
  });
  alpha = await mk('alpha-search', "printf 'alpha start\\nALPHA_PANIC logid=AAA111\\nalpha end\\n'; exec sleep 120");
  beta = await mk('beta-search', "printf 'beta start\\nBETA_PANIC logid=BBB222\\nbeta end\\n'; exec sleep 120");
  tui = await mk('tui-search', "printf '\\033[?1049h\\033[2J\\033[HTUI_PANIC logid=CCC333'; exec sleep 120");
  // FT60-04: ptyd keeps this line (1 MiB replay), xterm's 5000-row scrollback does not.
  const gone = await mk('gone-search', "printf 'GONE_MARK logid=DDD444\\n'; seq 1 6000; exec sleep 120");
  // FT168-01: two terminals full of a common word and one with a single hit.
  const many = (n) => `i=0; while [ $i -lt ${n} ]; do echo "COMMON_HIT $i"; i=$((i+1)); done; exec sleep 120`;
  await mk('many-1', many(60));
  await mk('many-2', many(70));
  await mk('rare', "printf 'COMMON_HIT only\\n'; exec sleep 120");
  const root2 = path.join(base, 'project2');
  fs.mkdirSync(root2, { recursive: true });
  ws2 = await createProjectFixture((p, b, m) => api(m, p, b), 'Second search fixture', [root2]);
  gamma = await api('POST', '/api/terminals', {
    ws: ws2.id, cwd: root2, context: 'root:' + root2, cols: 100, rows: 30, title: 'gamma-search',
    command: ['/bin/sh', '-c', "printf 'gamma start\\nGAMMA_PANIC build FAIL\\nTestStyleMerge\\n'; exec sleep 120"],
  });
  agent = await api('POST', '/api/agents', { ws: ws2.id, cwd: root2, context: 'root:' + root2, profile: 'Prompt Claude' });
  await until(() => promptLog().startsWith('ready'), 'prompt-claude at its input box');
  const serverSearch = await until(async () => {
    const r = await api('GET', `/api/terminals/search?ws=${encodeURIComponent(ws.id)}&q=PANIC`);
    return r.terminals?.length === 3 && r.terminals.every((t) => t.matches.length) ? r : null;
  }, 'ptyd sees three terminals');
  ok(serverSearch.terminals.find((t) => t.id === tui.id)?.matches?.[0]?.alt === true, 'server marks the alternate-screen terminal');
  ok(serverSearch.terminals.find((t) => t.id === alpha.id)?.matches?.[0]?.offset >= 0, 'server returns original stream offsets');

  chrome = spawn(process.env.LOOM_CHROME || CHROME, ['--no-sandbox', '--no-proxy-server', '--disable-gpu', `--remote-debugging-port=${debug}`,
    `--user-data-dir=${path.join(base, 'profile')}`, '--no-first-run', '--hide-scrollbars', 'about:blank'], { env, stdio: 'ignore', detached: true });
  chromeStart = processStart(chrome.pid);
  ownedPIDs.add(chrome.pid);
  await until(async () => (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok);
  page = await connectPage(debug);
  page.on('Runtime.exceptionThrown', (e) => errors.push(e.exceptionDetails.exception?.description || e.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });` });
  await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
  await until(() => ev(`document.documentElement?.dataset.ready === '1'`), 'app ready');
  const P = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
  await until(() => ev(`!!${P(alpha.id)}?.opened && !${P(alpha.id)}.syncing`), 'alpha pane opened', 30000);
  await ev(`(async()=>{await __loom.switchContext(${JSON.stringify(ctx)});__loom.term.focusTerminal(${JSON.stringify(alpha.id)})})()`);
  await sleep(300);

  // ---------- single terminal: Cmd+F ----------
  await key('KeyF', 'f', 4, 70); // Meta on the simulated Mac
  await until(() => ev(`!!document.querySelector('.term-search:not([hidden])')`), 'search bar opens');
  ok(await ev(`document.activeElement?.classList.contains('ts-input')`), 'Cmd+F focuses the search input');
  await page.send('Input.insertText', { text: 'ALPHA_PANIC' });
  await until(() => ev(`document.querySelector('.term-search .ts-count')?.textContent === '1/1'`), 'single-terminal match count');
  ok(await ev(`(()=>{const p=${P(alpha.id)};return p.term.hasSelection() && p.term.getSelection().includes('ALPHA_PANIC')})()`), 'single-terminal search selects and highlights the match');
  await shot('01-single-1280.png');
  // The case option is a real toggle and reruns the search.
  await ev(`document.querySelector('.term-search .ts-opt[aria-label="区分大小写"]').click()`);
  ok(await ev(`document.querySelector('.term-search .ts-opt[aria-label="区分大小写"]').getAttribute('aria-pressed') === 'true'`), 'case-sensitive option toggles');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  await shot('02-single-900.png');
  ok(await ev(`(()=>{const b=document.querySelector('.term-search').getBoundingClientRect();return b.width<=880 && b.right<=900})()`), 'search bar stays inside the 900 px window');
  await key('Escape', 'Escape', 0, 27);
  await until(() => ev(`!document.querySelector('.term-search')`), 'Esc closes the search bar');
  ok(await ev(`document.activeElement === ${P(alpha.id)}.term.textarea`), 'Esc returns focus to the terminal');

  // ---------- workspace-wide search ----------
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  ok(await ev(`window.loom.command('search')`), 'command palette command runs');
  await until(() => ev(`!!document.querySelector('.ts-global')`), 'global search opens');
  await ev(`(()=>{const i=document.querySelector('.ts-global .ts-input');i.value='PANIC';i.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 3`), 'three grouped results');
  const groups = await ev(`[...document.querySelectorAll('.ts-global .ts-group-title')].map(x=>x.textContent)`);
  ok(groups.join(',') === 'alpha-search,beta-search,tui-search', 'results are grouped by terminal title: ' + groups.join(','));
  ok(await ev(`[...document.querySelectorAll('.ts-global .ts-row')].some(r=>r.textContent.includes('TUI_PANIC')&&r.textContent.includes('仅供预览'))`), 'full-screen result says 仅供预览');
  ok(await ev(`[...document.querySelectorAll('.ts-global mark')].map(x=>x.textContent).filter(x=>x==='PANIC').length===3`), 'keyword is highlighted in every row');
  await shot('03-global-1280.png');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(250);
  await shot('04-global-900.png');
  ok(await ev(`(()=>{const b=document.querySelector('.ts-global').getBoundingClientRect();return b.width<=876 && b.right<=900})()`), 'global search stays inside the 900 px window');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  // Click the alpha row: switch to that terminal and select the occurrence.
  await ev(`(()=>{const r=[...document.querySelectorAll('.ts-global .ts-row')].find(x=>x.textContent.includes('ALPHA_PANIC'));r.click()})()`);
  await until(() => ev(`!document.querySelector('.ts-global')`), 'jump closes the overlay');
  await until(() => ev(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(alpha.id)}`), 'jump switches to alpha');
  await until(() => ev(`(()=>{const p=${P(alpha.id)},b=p.term.buffer.active;return p.term.hasSelection() && p.term.getSelection() === 'PANIC' && b.viewportY<=1})()`), 'jump selects ALPHA_PANIC');
  ok(true, 'jump scrolls to and selects ALPHA_PANIC');
  await shot('05-jump-1280.png');

  // Alternate screen: preview only, no fake jump.
  await ev(`window.loom.command('search')`);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'global search reopens');
  // FT10-02's conversation answer is held until after the click: its late
  // repaint must keep the preview (merge of FT60-04 with FT10-02).
  await ev(`(async () => { const { api } = await import('/js/api.js'); const real = api.searchSessionBodies; const held = [];
    api.searchSessionBodies = (...a) => new Promise((r, j) => held.push(() => real.apply(api, a).then((v) => { window.__convoDone = true; r(v); }, j)));
    window.__releaseConvo = () => { api.searchSessionBodies = real; for (const f of held.splice(0)) f(); }; return true; })()`);
  await ev(`(()=>{const i=document.querySelector('.ts-global .ts-input');i.value='TUI_PANIC';i.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'TUI result listed');
  await ev(`document.querySelector('.ts-global .ts-row').click()`);
  // FT60-04: the search stays open and the row opens into its preview, with the reason.
  const preview = () => ev(`(()=>{const p=document.querySelector('.ts-global .ts-preview');return p&&p.checkVisibility()?p.textContent:null})()`);
  await until(preview, 'full-screen click opens the preview in the search', 8000);
  await ev(`window.__releaseConvo(); true`);
  await until(() => ev(`window.__convoDone === true`), 'the held conversation answer arrived', 8000);
  await sleep(200);
  const tuiPreview = await preview();
  ok(!!tuiPreview, 'the preview stays when the conversation answer arrives after the click');
  ok(tuiPreview.includes('全屏界面') && tuiPreview.includes('TUI_PANIC logid=CCC333'), 'full-screen result: preview with reason and the whole line in the open search: ' + tuiPreview);
  ok(await ev(`!!document.querySelector('.ts-global') && document.activeElement === document.querySelector('.ts-global .ts-input')`), 'the search stays open with the keyboard in it');
  ok(await ev(`${P(tui.id)}.term.buffer.active.type === 'alternate'`), 'TUI terminal is really on the alternate screen');
  ok(!(await ev(`${P(tui.id)}.term.hasSelection()`)), 'no selection is claimed for full-screen output');
  await shot('06-preview-1280.png');
  // A line ptyd has but xterm's scrollback lost.
  await ev(`(()=>{const i=document.querySelector('.ts-global .ts-input');i.value='GONE_MARK';i.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1 && document.querySelector('.ts-global .ts-row').textContent.includes('GONE_MARK')`), 'GONE_MARK listed from the replay');
  await key('Enter', 'Enter', 0, 13);
  const gonePreview = await until(preview, 'scrolled-out result opens the preview', 10000);
  ok(gonePreview.includes('已不在终端缓冲里') && gonePreview.includes('GONE_MARK logid=DDD444'), 'scrolled-out result: preview with reason in the open search: ' + gonePreview);
  ok(await ev(`!!document.querySelector('.ts-global') && document.activeElement === document.querySelector('.ts-global .ts-input')`), 'the search is still open, keyboard in its input');
  ok(await ev(`!${P(gone.id)}.term.hasSelection()`), 'nothing is selected in the terminal');
  await shot('07-gone-preview-1280.png');
  await key('Escape', 'Escape', 0, 27);
  await until(() => ev(`!document.querySelector('.ts-global')`), 'Esc closes the search');
  // Its xterm is live now: the same result is checked without switching away from alpha.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(alpha.id)})`);
  await until(() => ev(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(alpha.id)}`), 'alpha in front');
  await ev(`window.loom.command('search')`);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'global search reopens');
  await ev(`(()=>{const i=document.querySelector('.ts-global .ts-input');i.value='GONE_MARK';i.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'GONE_MARK listed again');
  await key('Enter', 'Enter', 0, 13);
  await until(preview, 'preview again', 8000);
  ok(await ev(`document.querySelector('.pane.focused')?.dataset.term === ${JSON.stringify(alpha.id)}`), 'a result the live terminal cannot show does not switch the terminal behind the search');
  await key('Escape', 'Escape', 0, 27);
  await until(() => ev(`!document.querySelector('.ts-global')`), 'Esc closes the search again');

  // ---------- FT10-01: ⇧⌘F, all workspaces, cross-workspace jump ----------
  await ev(`__loom.term.focusTerminal(${JSON.stringify(alpha.id)})`);
  await key('KeyF', 'F', 4 | 8, 70); // Shift+Meta on the simulated Mac
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), '⇧⌘F opens the all-terminal search');
  ok(await ev(`document.activeElement?.matches('.ts-global .ts-input')`), '⇧⌘F focuses the search input');
  // A slow answer for the next search requests (the page wraps fetch): the
  // request in flight must be aborted, and the kept answer stays on screen.
  await ev(`(()=>{const f=window.fetch;window.__srch=[];window.__hold=false;window.fetch=async(u,i)=>{if(String(u).includes('/api/terminals/search')){window.__srch.push({u:String(u),signal:i?.signal});if(window.__hold)await new Promise(r=>setTimeout(r,1500));}return f(u,i)}})()`);
  const type = (q) => ev(`(()=>{const i=document.querySelector('.ts-global .ts-input');i.value=${JSON.stringify(q)};i.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  await ev(`document.querySelector('.ts-global .ts-scope-opt[data-scope="all"]').click()`);
  ok(await ev(`document.querySelector('.ts-global .ts-scope-opt[data-scope="all"]').getAttribute('aria-pressed') === 'true'`), '全部工作区 scope toggles');
  await type('PANIC');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 4`), 'all-workspace results');
  ok(await ev(`window.__srch.at(-1).u.includes('scope=all')`), 'the all-workspace scope reaches the server');
  const wsHeads = await ev(`[...document.querySelectorAll('.ts-global .ts-ws-name')].map(x=>x.textContent)`);
  ok(wsHeads.join('|') === 'Terminal search fixture|Second search fixture', 'results are grouped by workspace, current first: ' + wsHeads.join('|'));
  await shot('07-all-workspaces-1280.png');
  await ev(`window.__hold=true`);
  const sent = await ev(`window.__srch.length`);
  await type('GAMMA');
  await until(() => ev(`window.__srch.length === ${sent + 1}`), 'held search sent');
  // The Agent-conversation hint (FT10-02: this fixture's PATH has no rg) is part of the kept answer.
  ok(await ev(`document.querySelectorAll('.ts-global .ts-row').length === 4 && !document.querySelector('.ts-global .ts-note:not(.ts-convo-note)')`), 'the previous answer stays while the next search runs (no 正在搜索… flash)');
  await type('GAMMA_PANIC');
  await until(() => ev(`window.__srch.length === ${sent + 2}`), 'newer search sent');
  ok(await ev(`window.__srch[${sent}].signal?.aborted === true`), 'a newer search aborts the request in flight');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'newer answer lands', 8000);
  ok(!(await ev(`!!document.querySelector('.ts-global .ts-note.err')`)), 'an aborted search shows no error');
  await type('PANIC');
  await until(() => ev(`window.__srch.length === ${sent + 3}`), 'search before close sent');
  await key('Escape', 'Escape', 0, 27);
  await until(() => ev(`!document.querySelector('.ts-global')`), 'Esc closes the global search');
  ok(await ev(`window.__srch[${sent + 2}].signal?.aborted === true`), 'closing the box aborts the request in flight');
  await ev(`window.__hold=false`);

  await key('KeyF', 'F', 4 | 8, 70);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'global search reopens with ⇧⌘F');
  ok(await ev(`document.querySelector('.ts-global .ts-scope-opt[data-scope="all"]').getAttribute('aria-pressed') === 'true'`), 'the scope is kept for the session');
  await type('GAMMA_PANIC');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'gamma result');
  await ev(`document.querySelector('.ts-global .ts-row').click()`);
  await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`), 'jump switches to the other workspace');
  await until(() => ev(`(()=>{const p=${P(gamma.id)};return !!p?.term?.hasSelection() && p.term.getSelection() === 'GAMMA_PANIC'})()`), 'jump selects GAMMA_PANIC in the other workspace');
  ok(true, 'a result from another workspace switches there and selects it');

  // UN-L:terminal_search: a regex match across a hard line break.
  await key('KeyF', 'F', 4 | 8, 70);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'global search opens in the second workspace');
  await ev(`document.querySelector('.ts-global .ts-opt[aria-label="正则表达式"]').click()`);
  await type('FAIL\\nTest');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'cross-line regex result');
  // The jump must select on the pane's final grid. Hold animation frames and
  // resize the window so the pane's refit is pending when the row is
  // clicked (what a workspace switch leaves behind); the frames then run in
  // order and a selection made on the old grid would be dropped by the fit.
  await ev(`(()=>{window.__rafQ=[];window.__raf=window.requestAnimationFrame;window.requestAnimationFrame=(f)=>window.__rafQ.push(f)})()`);
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1100, height: 800, deviceScaleFactor: 1, mobile: false });
  await sleep(200);
  await ev(`document.querySelector('.ts-global .ts-row').click()`);
  await sleep(300);
  await ev(`(()=>{window.requestAnimationFrame=window.__raf;const q=window.__rafQ;while(q.length)q.shift()(performance.now())})()`);
  await until(() => ev(`(()=>{const s=${P(gamma.id)}.term.getSelection();return /^FAIL\\s*\\nTest$/.test(s)})()`), 'cross-line selection');
  ok(true, 'a match across a hard line break is selected from FAIL to Test');
  await shot('08-cross-line-1100.png');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  // ---------- FT168-01: every terminal with a hit is listed ----------
  await key('KeyF', 'F', 4 | 8, 70);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'global search opens for the common word');
  if (await ev(`document.querySelector('.ts-global .ts-opt[aria-label="正则表达式"]').getAttribute('aria-pressed') === 'true'`)) await ev(`document.querySelector('.ts-global .ts-opt[aria-label="正则表达式"]').click()`);
  await type('COMMON_HIT');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-group').length === 3`), 'three terminals listed for the common word');
  ok(await ev(`document.querySelector('.ts-global .ts-count').textContent === '3 个终端命中'`), 'the header says 3 个终端命中');
  const counts = await ev(`[...document.querySelectorAll('.ts-global .ts-group')].map(g=>g.querySelector('.ts-group-title').textContent+'='+g.querySelector('.ts-group-count').textContent)`);
  ok(counts.join('|') === 'many-1=共 60 处 · 显示 50|many-2=共 70 处 · 显示 49|rare=1', 'the single hit is listed and the full ones say 共 M 处 · 显示 K: ' + counts.join('|'));
  await shot('09-common-word-1280.png');
  await ev(`[...document.querySelectorAll('.ts-global .ts-group-more')].find(g=>g.textContent.includes('many-2')).click()`);
  await until(() => ev(`[...document.querySelectorAll('.ts-global .ts-group')].find(g=>g.textContent.includes('many-2'))?.querySelector('.ts-group-count').textContent === '70'`), 'many-2 expands to its 70 matches');
  ok(await ev(`document.querySelectorAll('.ts-global .ts-row').length === 50 + 70 + 1`), 'the expanded group lists all its rows, the others stay');
  await key('Escape', 'Escape', 0, 27);
  await until(() => ev(`!document.querySelector('.ts-global')`), 'Esc closes after the common word');

  // ---------- FT171-01: copy the results, or hand them to an Agent ----------
  await until(() => ev(`__loom.app.agents.has(${JSON.stringify(agent.agent.run)})`), 'the Agent card is known to the page');
  await key('KeyF', 'F', 4 | 8, 70);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'global search opens for FT171-01');
  await type('GAMMA_PANIC');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'one gamma row');
  await ev(`(()=>{window.__copied=[];navigator.clipboard.writeText=async(t)=>{window.__copied.push(t)}})()`);
  const want = `终端搜索「GAMMA_PANIC」：1 个终端命中，列出 1 处\n\ngamma-search · ${root2} · 工作区 Second search fixture\n第 2 行：GAMMA_PANIC build FAIL`;
  await ev(`document.querySelector('.ts-global .ts-foot .ts-act').click()`);
  await until(() => ev(`window.__copied.length === 1`), 'copy writes the clipboard');
  ok(await ev(`window.__copied[0] === ${JSON.stringify(want)}`), '复制结果 writes the grouped results with their source: ' + JSON.stringify(await ev(`window.__copied[0]`)));
  // Row menu → 发给 Agent… → the Agent: the text lands in its box, no Enter.
  await ev(`(()=>{const r=document.querySelector('.ts-global .ts-row').getBoundingClientRect();document.querySelector('.ts-global .ts-row').dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,clientX:r.left+20,clientY:r.top+5}))})()`);
  await until(() => ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].map(x=>x.textContent).join('|').includes('发给 Agent…')`), 'row menu lists 定位 / 复制结果 / 发给 Agent…');
  await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].find(x=>x.textContent.includes('发给 Agent…')).click()`);
  await until(() => ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].some(x=>x.textContent.includes('Prompt Claude'))`), 'the Agent picker lists the Agent');
  await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].find(x=>x.textContent.includes('Prompt Claude')).click()`);
  const reads = await until(() => { const r = promptLog().trim().split('\n').slice(1).map((l) => JSON.parse(l)); return r.join('').includes('GAMMA_PANIC') ? r : null; }, 'the Agent received the results');
  ok(reads.join('') === '\x1b[200~' + want + '\x1b[201~', '发给 Agent pastes exactly the results into the box and does not press Enter: ' + JSON.stringify(reads));
  ok(await ev(`!document.querySelector('.ts-global')`), 'sending closes the search box');
  // The Agent ends between the pick and the click: nothing is typed, the
  // page says why.
  await key('KeyF', 'F', 4 | 8, 70);
  await until(() => ev(`!!document.querySelector('.ts-global .ts-input')`), 'search reopens after sending');
  await type('GAMMA_PANIC');
  await until(() => ev(`document.querySelectorAll('.ts-global .ts-row').length === 1`), 'the gamma row again');
  await ev(`[...document.querySelectorAll('.ts-global .ts-foot .ts-act')].find(b=>b.textContent.includes('发给 Agent')).click()`);
  await until(() => ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].some(x=>x.textContent.includes('Prompt Claude'))`), 'the foot button opens the Agent picker');
  const before = promptLog();
  await api('DELETE', '/api/terminals/' + agent.id);
  await until(async () => !(await api('GET', '/api/terminals')).some((t) => t.id === agent.id && t.alive), 'the Agent terminal ended');
  await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].find(x=>x.textContent.includes('Prompt Claude')).click()`);
  await until(() => ev(`[...document.querySelectorAll('.toasts .toast')].some(t=>/失败|已结束|已关闭|不存在/.test(t.textContent))`), 'a gone Agent is reported');
  ok(promptLog() === before, 'nothing is typed when the Agent is gone by the time of the click: ' + await ev(`[...document.querySelectorAll('.toasts .toast')].map(t=>t.textContent).filter(t=>/失败|已结束|已关闭|不存在/.test(t)).join(' | ')`));

  ok(errors.length === 0, 'no browser runtime exceptions' + (errors.length ? ': ' + errors.join(' | ') : ''));
} catch (e) {
  errors.push(e.stack);
  console.error(e.message);
  try {
    const diag = await ev(`(()=>{try{const p=__loom.term.paneOf(${JSON.stringify(alpha.id)}),b=p?.term?.buffer?.active;const t=b?.translateToString?null:null;return {opened:p?.opened,syncing:p?.syncing,sock:p?.sock?.state,flow:p?.flow?{offset:p.flow.offset,replayEnd:p.flow.replayEnd,stats:p.flow.stats}:null,selection:p?.term?.getSelection?.(),viewportY:b?.viewportY,baseY:b?.baseY,lines:b?Array.from({length:b.length},(_,i)=>b.getLine(i)?.translateToString(true)):null,search:!!document.querySelector('.term-search'),global:!!document.querySelector('.ts-global'),toasts:[...document.querySelectorAll('.toasts .toast')].map(t=>t.textContent),wsId:__loom.app.wsId,gamma:(()=>{const g=__loom.term.paneOf(${JSON.stringify(gamma?.id)});return g?{opened:g.opened,syncing:g.syncing,sel:g.term?.getSelection(),cols:g.term?.cols,rows:g.term?.rows,lines:g.term?Array.from({length:g.term.buffer.active.length},(_,i)=>g.term.buffer.active.getLine(i)?.translateToString(true)).filter(Boolean):null}:null})()}}catch(e){return {error:String(e)}}})()`);
    fs.writeFileSync(path.join(shots, 'failure.json'), JSON.stringify({ checks, errors, diag, html: await ev(`document.body.innerText.slice(0,4000)`) }, null, 2));
  } catch { /* page may be gone */ }
  process.exitCode = 1;
} finally {
  fs.writeFileSync(path.join(shots, 'result.json'), JSON.stringify({ checks, errors }, null, 2));
  page?.close();
  if (chrome) { killStarted(chrome.pid, chromeStart, 'SIGKILL', { group: true }); await sleep(300); }
  if (ws) { try { for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id); } catch { /* gone */ } }
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* already stopped */ }
  try {
    const s = execFileSync(bin, ['status'], { env, encoding: 'utf8' });
    const m = s.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) process.kill(+m[1], 'SIGTERM');
  } catch { /* no ptyd */ }
  await sleep(400);
  const residue = [...ownedPIDs].filter((pid) => { try { return fs.readFileSync('/proc/' + pid + '/stat', 'utf8').split(') ')[1][0] !== 'Z'; } catch { return false; } });
  fs.writeFileSync(path.join(shots, 'cleanup.json'), JSON.stringify({ ownedPIDs: [...ownedPIDs], liveResidualPIDs: residue }, null, 2));
  if (residue.length) process.exitCode = 1;
  if (process.exitCode) { try { fs.copyFileSync(path.join(base, 'server.log'), path.join(shots, 'server.log')); } catch { /* not started */ } }
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  console.log('Screenshots:', shots);
}
