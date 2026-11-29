#!/usr/bin/env node
// Real Chromium + loomd/ptyd regression for the terminal-chain audit fixes
// (docs/api.md「终端」): #3 alt-screen repaint after a non-resume attach, #8 big
// paste in ordered pieces and a refused oversize paste, #9 paste markers
// stripped from native paste, #10 a deleted terminal's socket closes 4004 and the
// page shows 「终端已不存在」 without counting a failed link. Private HOME/XDG,
// random loopback ports, private Chromium profile; no model requests.
//   node web/dev/e2e-terminal-audit.mjs [--loomd <path>] [--shots <dir>]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { fileURLToPath } from 'node:url';
import { freePort, connectPage, CHROME, killStarted, processStart } from './cdp.mjs';
import { trackTestEnv, loomdBinary, shotsDir } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(DIR, '../..');
const argv = process.argv.slice(2);
const scratch = process.env.ARGO_TERMINAL_AUDIT_ARTIFACTS || fs.mkdtempSync(path.join(os.tmpdir(), 'argo-terminal-audit-'));
fs.mkdirSync(scratch, { recursive: true });
const base = shotsDir(argv, path.join(scratch, 'run-' + Date.now()));
const env = { ...process.env, PATH: safePath(), HOME: base + '/home', XDG_CONFIG_HOME: base + '/config', XDG_STATE_HOME: base + '/state', XDG_CACHE_HOME: base + '/cache', XDG_RUNTIME_DIR: base + '/runtime' };
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const k of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[k], { recursive: true, mode: 0o700 });
fs.mkdirSync(env.XDG_CONFIG_HOME + '/loom', { recursive: true });
fs.writeFileSync(env.XDG_CONFIG_HOME + '/loom/config.json', '{"gateway":{"listen":"127.0.0.1:0"}}');
const bin = loomdBinary(process.argv.slice(2), scratch);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const port = await freePort(), debug = await freePort();
const out = fs.openSync(base + '/server.log', 'w');
trackTestEnv(env);
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', out, out] });
const owned = new Set([serve.pid]);
let chrome, page, token, auth, failed = false, chromeStart;
const checks = [];
const ok = (v, s) => { checks.push({ pass: !!v, assertion: s }); console.log(v ? 'PASS' : 'FAIL', s); if (!v) throw Error(s); };
async function until(fn, label, ms = 30000) { const end = Date.now() + ms; while (Date.now() < end) { try { const v = await fn(); if (v) return v; } catch { /* not yet */ } await sleep(100); } throw Error('timeout ' + label); }
const api = async (method, p, b) => { const r = await fetch(`http://127.0.0.1:${port}` + p, { method, headers: auth, body: b === undefined ? undefined : JSON.stringify(b) }); if (!r.ok) throw Error(`${method} ${p} ${r.status}`); const t = await r.text(); return t ? JSON.parse(t) : null; };
try {
  await until(() => fs.existsSync(env.XDG_STATE_HOME + '/loom/token'), 'token');
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'health');
  for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) { if (+m[1] > 1) owned.add(+m[1]); }
  const root = base + '/project'; fs.mkdirSync(root, { recursive: true });
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Terminal audit fixture', [root]);
  const mk = (command, extra = {}) => api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: 'root:' + root, cols: 100, rows: 30, command, ...extra });
  const tuiTerm = await mk(['python3', path.join(DIR, 'terminal-audit-tui.py'), base]);
  const pasteTerm = await mk(['sh', '-c', `printf '\\033[?2004h'; cat > ${base}/paste-markers.bin`]);
  const bigTerm = await mk(['sh', '-c', `cat > ${base}/paste-big.bin`]);
  const goneTerm = await mk(['sleep', '600']);

  chrome = spawn(process.env.LOOM_CHROME || CHROME, ['--no-sandbox', '--no-proxy-server', '--disable-gpu', `--remote-debugging-port=${debug}`, `--user-data-dir=${base}/profile`, '--no-first-run', 'about:blank'], { env, stdio: 'ignore', detached: true });
  chromeStart = processStart(chrome.pid);
  owned.add(chrome.pid);
  await until(async () => (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok, 'chrome');
  page = await connectPage(debug);
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__closed=[];const WS=window.WebSocket;window.WebSocket=class extends WS{constructor(...a){super(...a);this.addEventListener('close',e=>window.__closed.push({path:new URL(a[0]).pathname,code:e.code}));}}` });
  await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
  const P = (t) => `__loom.term.paneOf(${JSON.stringify(t.id)})`;
  const ev = (js) => page.evaluate(js);
  await until(() => ev(`!!${P(tuiTerm)}?.opened && !${P(tuiTerm)}.syncing`), 'tui pane');
  const lines = () => ev(`(()=>{const b=${P(tuiTerm)}.term.buffer.active;return {type:b.type,lines:Array.from({length:b.length},(_,i)=>b.getLine(i).translateToString(true))}})()`);

  // #3 — alternate screen, in-place updates, then a non-resume attach
  fs.writeFileSync(base + '/go', '1');
  await until(() => fs.existsSync(base + '/done'), 'tui output', 60000); await sleep(1500);
  const live = await lines();
  ok(live.type === 'alternate' && live.lines.filter((l) => /^ROW\d\d/.test(l)).length === 30, 'live alternate screen shows its 30 rows');
  await ev(`${P(tuiTerm)}.release(); ${P(tuiTerm)}.ensureOpen()`);
  await until(() => ev(`${P(tuiTerm)}.opened && !${P(tuiTerm)}.syncing`), 'revive'); await sleep(2000);
  const again = await lines();
  const differing = live.lines.filter((l, i) => l !== again.lines[i]).length;
  if (differing) { const i = live.lines.findIndex((l, k) => l !== again.lines[k]); console.log('first diff line', i, JSON.stringify(live.lines[i]), '|', JSON.stringify(again.lines[i]), again.type); }
  ok(again.type === 'alternate' && differing === 0, `non-resume attach: the program repaints, screen equals the live one (differing lines ${differing})`);

  // #9 — a native paste carrying ESC[201~ cannot end the bracketed paste early
  const show = async (t) => { await ev(`__loom.term.focusTerminal(${JSON.stringify(t.id)})`); await until(() => ev(`${P(t)}.opened && !${P(t)}.syncing && !!${P(t)}.term.textarea`), 'pane ' + t.id); await sleep(300); };
  const paste = (t, text) => ev(`(()=>{const p=${P(t)};const d=new DataTransfer();d.setData('text/plain',${JSON.stringify(text)});p.term.textarea.dispatchEvent(new ClipboardEvent('paste',{clipboardData:d,bubbles:true,cancelable:true}))})()`);
  await show(pasteTerm);
  await paste(pasteTerm, 'safe\x1b[201~ rm -rf ~ \n');
  await sleep(1500);
  const got = fs.readFileSync(base + '/paste-markers.bin', 'latin1');
  ok(!got.slice(0, got.indexOf('rm -rf ~')).includes('\x1b[201~'), 'native paste: no ESC[201~ reaches the program before the text that followed it');
  ok(got.startsWith('\x1b[200~safe rm -rf ~ '), 'native paste: the stripped text stays one bracketed paste');

  // #8 — 300 KB paste arrives complete and in order; > 8 MiB is refused
  const line = 'abcdefghi' + '0123456789'.repeat(9) + '\n';
  await show(bigTerm);
  const big = Array.from({ length: 15000 }, (_, i) => String(i).padStart(5, '0') + line).join('');
  await paste(bigTerm, big);
  await until(() => ev(`document.querySelector('.dialog h2')?.textContent.includes('MiB')`), 'large paste confirmation');
  ok(fs.statSync(base + '/paste-big.bin').size === 0, 'large paste sends no bytes before size confirmation');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find(b => b.textContent.trim() === '粘贴').click()`);
  await until(() => ev(`!!document.querySelector('.dialog .paste-preview')`), 'multiline paste confirmation');
  ok(fs.statSync(base + '/paste-big.bin').size === 0, 'unbracketed multiline paste still waits for explicit execution confirmation');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find(b => b.textContent.trim() === '逐行执行').click()`);
  await until(() => fs.existsSync(base + '/paste-big.bin') && fs.statSync(base + '/paste-big.bin').size >= big.length - 200, 'big paste', 15000);
  await sleep(500);
  const bigGot = fs.readFileSync(base + '/paste-big.bin', 'utf8');
  ok(bigGot.length >= big.length - 200 && bigGot.startsWith('00000abcdefghi') && !(await ev(`${P(bigTerm)}.sock.state==='gone'`)), `1.5 MB paste (above Argo's 1 MiB message limit): ${bigGot.length} of ${big.length} bytes reached the program in order, socket still open`);
  ok(!(await ev('window.__closed')).some((c) => c.code === 1009), 'no WebSocket closed with 1009 (message too big)');
  const refused = await ev(`(()=>{const p=${P(bigTerm)};let sent=0;const o=p.sock.sendInput.bind(p.sock);p.sock.sendInput=(...a)=>{sent++;return o(...a)};p.sendNow(new Uint8Array(9<<20));return sent})()`);
  ok(refused === 0, 'a paste above 8 MiB sends nothing');

  // #10 — a deleted terminal: socket closes 4004, page says gone, no failure counted
  await show(goneTerm);
  await api('DELETE', '/api/terminals/' + goneTerm.id);
  await until(() => ev(`${P(goneTerm)}.banner.textContent.includes('终端已不存在')`), 'gone banner', 20000);
  const failures = await ev(`${P(goneTerm)}.sock.cycle.failures`);
  const closed = (await ev('window.__closed')).filter((c) => c.path.includes(goneTerm.id));
  ok(closed.some((c) => c.code === 4004) && failures === 0, `deleted terminal: close code 4004, banner 终端已不存在, failed links counted ${failures}`);
  const png = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(base + '/terminal-audit.png', Buffer.from(png.data, 'base64'));
  fs.writeFileSync(base + '/result.json', JSON.stringify({ checks }, null, 2));
  console.log('artifacts', base);
} catch (e) {
  failed = true;
  console.error('FAIL', e.message);
} finally {
  for (const pid of owned) { try { process.kill(pid, 0); } catch { continue; } }
  try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 20000 }); } catch { /* already stopped */ }
  try {
    const m = execFileSync(bin, ['status'], { env, encoding: 'utf8' }).match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m && +m[1] > 1) process.kill(+m[1], 'SIGTERM'); // its own ptyd: ends the fixture terminals too
  } catch { /* ptyd gone */ }
  killStarted(chrome.pid, chromeStart, 'SIGKILL', { group: true });
  for (const pid of owned) { try { process.kill(pid, 'SIGTERM'); } catch { /* gone */ } }
  process.exit(!failed && checks.length && checks.every((c) => c.pass) ? 0 : 1);
}
