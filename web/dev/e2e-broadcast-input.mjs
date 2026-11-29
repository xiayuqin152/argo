#!/usr/bin/env node
// Real Chromium acceptance for v1.37 terminal broadcast input (docs/api.md).
// Private HOME/XDG, random loopback ports, a real loomd/ptyd and a private
// Chromium profile; no model requests. One tab holds three interactive bash
// panes plus one terminal running a fake `codex` (recognised as an unmanaged
// Agent) so exclusion is decided from the product's own detection.
//
//   node web/dev/e2e-broadcast-input.mjs [--loomd <prebuilt>] [--shots <dir>]
//
// Checks: keyboard broadcast, Agent/exited exclusion, mouse reports (X10 and
// SGR) staying local, a >64 KiB paste arriving complete and in order in every
// target, typing into an Agent pane staying local, and turning broadcast off;
// FT160-01 one pane excluded (header switch, menu, palette, auto stop) and
// FT160-02 busy targets marked and named on a broadcast Enter; BG238-02 a
// pane excluded while the many-receivers Enter dialog is open gets no Enter.
// Screenshots at 1280 and 900 px are written to --shots (default: temp dir).
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, connectPage, CHROME, killStarted, processStart } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', fs.mkdtempSync(path.join(os.tmpdir(), 'argo-broadcast-input-shots-')));
fs.mkdirSync(SHOTS, { recursive: true });
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-broadcast-input-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, path.join(base, 'state'), path.join(base, 'config/loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
const AGENT_LOG = path.join(base, 'agent-stdin.log');
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
  SHELL: '/bin/false', BROADCAST_AGENT_LOG: AGENT_LOG,
});
// A fake public `codex` CLI: reads stdin lines into BROADCAST_AGENT_LOG. ptyd's
// process detection sees the shell script entrypoint and reports unmanaged
// engine=codex, exactly like a CLI typed by hand.
fs.writeFileSync(path.join(BIN, 'codex'), `#!/bin/sh
echo AGENT_READY
while IFS= read -r line; do printf '%s\\n' "$line" >> "$BROADCAST_AGENT_LOG"; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [] }), { mode: 0o600 });

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const port = await freePort();
const debug = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
trackTestEnv(env);
const serve = spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
let chrome, page, token, auth, ws, failed = false, chromeStart;
const checks = [];
const errors = [];
const ownedPIDs = new Set([serve.pid]);
const ok = (v, text) => { checks.push({ pass: !!v, text }); console.log(v ? 'PASS' : 'FAIL', text); if (!v) throw new Error('FAIL ' + text); };
const ev = (js) => page.evaluate(js);
async function until(fn, text, timeout = 20000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch { /* starting */ }
    await sleep(80);
  }
  throw new Error('timeout: ' + text + '; last=' + JSON.stringify(last));
}
const api = async (method, p, b) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: b === undefined ? undefined : JSON.stringify(b) });
  if (!r.ok) throw new Error(`${method} ${p} ${r.status} ${await r.text()}`);
  return r.json();
};
const type = async (text) => page.send('Input.insertText', { text });
const key = async (code, k, vk, text) => {
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', code, key: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', code, key: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
};
const enter = () => key('Enter', 'Enter', 13, '\r');
const send = (id, data) => api('POST', `/api/terminals/${encodeURIComponent(id)}/input`, { data });
const shot = async (name) => {
  const png = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, name), Buffer.from(png.data, 'base64'));
  return path.join(SHOTS, name);
};
const P = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
const hits = async (q) => {
  const r = await api('GET', `/api/terminals/search?ws=${encodeURIComponent(ws.id)}&q=${encodeURIComponent(q)}`);
  return new Set((r.terminals || []).filter((t) => (t.matches || []).length).map((t) => t.id));
};

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')), 'token');
  token = execFileSync(loomd, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'health');
  try { for (const m of execFileSync(loomd, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 1) ownedPIDs.add(+m[1]); } catch { /* ptyd not listed yet */ }
  const root = path.join(base, 'project');
  fs.mkdirSync(root, { recursive: true });
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Broadcast input fixture', [root]);
  const ctx = 'root:' + root;
  const mk = (title) => api('POST', '/api/terminals', {
    ws: ws.id, cwd: root, context: ctx, cols: 100, rows: 30, title,
    command: ['/bin/bash', '--noprofile', '--norc', '-i'],
  });

  chrome = spawn(process.env.LOOM_CHROME || CHROME, ['--no-sandbox', '--no-proxy-server', '--disable-gpu', `--remote-debugging-port=${debug}`,
    `--user-data-dir=${path.join(base, 'profile')}`, '--no-first-run', '--hide-scrollbars', 'about:blank'], { env, stdio: 'ignore', detached: true });
  chromeStart = processStart(chrome.pid);
  ownedPIDs.add(chrome.pid);
  await until(async () => (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok, 'chrome');
  page = await connectPage(debug);
  page.on('Runtime.exceptionThrown', (e) => errors.push(e.exceptionDetails.exception?.description || e.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });` });
  await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
  await until(() => ev(`document.documentElement?.dataset.ready === '1'`), 'app ready');
  await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  await sleep(300);

  // Created after the page loaded: the page does not know these terminals yet,
  // so adoptTerminal can place all four into one split tree.
  const s1 = await mk('shell-1');
  const s2 = await mk('shell-2');
  const s3 = await mk('shell-3');
  const ag = await mk('agent-1');

  // One tab: shell-1 | shell-2 | shell-3 | agent-1 (a real split tree).
  await ev(`(()=>{const t=__loom.term;
    t.adoptTerminal(${JSON.stringify(s1)},{placement:'tab',focus:true});
    t.adoptTerminal(${JSON.stringify(s2)},{nextTo:${JSON.stringify(s1.id)},placement:'right'});
    t.adoptTerminal(${JSON.stringify(s3)},{nextTo:${JSON.stringify(s2.id)},placement:'right'});
    t.adoptTerminal(${JSON.stringify(ag)},{nextTo:${JSON.stringify(s3.id)},placement:'right'});
  })()`);
  for (const t of [s1, s2, s3, ag]) await until(() => ev(`!!${P(t.id)}?.opened && !${P(t.id)}.syncing`), 'pane ' + t.title);
  ok(await ev(`__loom.term.leafKeysOf(__loom.term.tabOfPane(${JSON.stringify('terminal:' + s1.id)})).length === 4`), 'one tab holds all four panes');

  // Each shell is ready; start the fake agent in the fourth pane.
  for (const [i, t] of [s1, s2, s3].entries()) await send(t.id, `echo READY_${i}\r`);
  for (const [i, t] of [s1, s2, s3].entries()) await until(async () => (await hits(`READY_${i}`)).has(t.id), `shell ${i + 1} prompt`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(ag.id)})`);
  await sleep(250);
  await type('codex'); await enter();
  await until(() => ev(`${P(ag.id)}.info?.unmanaged?.engine === 'codex'`), 'fake codex recognised as an unmanaged Agent', 25000);

  // ---------- enable ----------
  ok(await ev(`window.loom.commands().includes('broadcastInput') && window.loom.commands().includes('stopBroadcast')`), 'both palette commands are registered');
  ok(await ev(`window.loom.command('broadcastInput')`), 'broadcast command starts');
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.includes('广播 3/3 个终端')`), 'status bar shows 广播 3/3 个终端');
  ok(await ev(`document.querySelector('.tab .bcast-badge')?.textContent === '广播'`), 'the tab carries the 广播 badge');
  ok(await ev(`document.querySelectorAll('.pane.bcast').length === 3`), 'exactly the three shell panes carry the broadcast line');
  ok(await ev(`!${P(ag.id)}.el.classList.contains('bcast')`), 'the Agent pane is not a broadcast participant');
  ok(await ev(`!document.querySelector('[data-term="${ag.id}"] .pane-bcast-hint').hidden && document.querySelector('[data-term="${ag.id}"] .pane-bcast-hint').textContent === '不接收广播'`), 'the Agent pane says 不接收广播');
  ok(await ev(`(()=>{const el=${P(s1.id)}.el;return getComputedStyle(el,'::before').backgroundColor === 'rgb(249, 248, 113)'})()`), 'the receiving pane has the 1px --status-warn top line');
  ok(await ev(`[...document.querySelectorAll('.toasts .toast')].some(t=>t.textContent.includes('广播已开启')&&t.textContent.includes('3 个终端'))`), 'one toast names the three participating terminals');
  await shot('01-broadcast-1280.png');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(350);
  ok(await ev(`document.querySelector('.sb-item.bcast')?.getBoundingClientRect().right <= 900 && document.querySelector('.tab .bcast-badge') !== null`), 'badge and status item stay inside 900 px');
  await shot('02-broadcast-900.png');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(250);

  // ---------- keyboard broadcast ----------
  await ev(`__loom.term.focusTerminal(${JSON.stringify(s1.id)})`);
  await sleep(250);
  await type('echo hi-$RANDOM'); await enter();
  await until(async () => { const h = await hits('hi-'); return h.has(s1.id) && h.has(s2.id) && h.has(s3.id); }, 'all three shells ran the typed command', 20000);
  ok(!(await hits('hi-')).has(ag.id), 'the Agent pane received no broadcast keyboard input');
  ok(!fs.existsSync(AGENT_LOG) || !fs.readFileSync(AGENT_LOG, 'utf8').includes('hi-'), 'the fake Agent stdin log has no broadcast text');

  // ---------- mouse reports stay local ----------
  const mouse = async (name, enable) => {
    const srcFile = path.join(base, `mouse-${name}-src.bin`);
    const otherFiles = [path.join(base, `mouse-${name}-2.bin`), path.join(base, `mouse-${name}-3.bin`)];
    await send(s1.id, `printf '${enable}'\r`);
    await until(() => ev(`${P(s1.id)}.term.modes.mouseTrackingMode !== 'none'`), `mouse tracking ${name} on`);
    await send(s1.id, `cat > ${srcFile}\r`);
    await send(s2.id, `cat > ${otherFiles[0]}\r`);
    await send(s3.id, `cat > ${otherFiles[1]}\r`);
    await sleep(350);
    const r = await ev(`(()=>{const b=${P(s1.id)}.host.querySelector('.xterm-screen').getBoundingClientRect();return {x:b.left+b.width/2,y:b.top+b.height/2}})()`);
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await sleep(400);
    // Flush the canonical-mode line, then end `cat`.
    for (const t of [s1, s2, s3]) await send(t.id, '\r');
    await sleep(400);
    for (const t of [s1, s2, s3]) await send(t.id, '\x04');
    await sleep(500);
    const src = fs.existsSync(srcFile) ? fs.readFileSync(srcFile, 'latin1') : '';
    const others = otherFiles.map((f) => (fs.existsSync(f) ? fs.readFileSync(f, 'latin1') : ''));
    await send(s1.id, `printf '\\033[?1000l\\033[?1006l'\r`);
    await until(() => ev(`${P(s1.id)}.term.modes.mouseTrackingMode === 'none'`), `mouse tracking ${name} off`);
    return { src, others };
  };
  const x10 = await mouse('x10', '\\033[?1000h');
  ok(/^\x1b\[M/.test(x10.src.replace(/[\r\n]+$/, '')), 'the click really produced an X10 mouse report in the clicked pane');
  ok(x10.others.every((s) => !s.includes('\x1b[M')), 'the X10 mouse report did not reach the other shells');
  const sgr = await mouse('sgr', '\\033[?1000h\\033[?1006h');
  ok(/^\x1b\[<\d+;\d+;\d+[Mm]/.test(sgr.src.replace(/[\r\n]+$/, '')), 'the click really produced an SGR mouse report in the clicked pane');
  ok(sgr.others.every((s) => !s.includes('\x1b[<')), 'the SGR mouse report did not reach the other shells');

  // ---------- >64 KiB paste, complete and in order ----------
  const lines = [];
  for (let i = 0; i < 900; i++) lines.push(`line-${String(i).padStart(4, '0')}-` + '0123456789abcdef'.repeat(5));
  const big = lines.join('\n') + '\n';
  ok(big.length > (64 << 10), `paste fixture is larger than 64 KiB (${big.length} bytes)`);
  await ev(`window.__bigPaste = ${JSON.stringify(big)}`);
  const pasteFiles = [];
  for (const [i, t] of [s1, s2, s3].entries()) {
    const f = path.join(base, `paste-${i}.bin`);
    pasteFiles.push(f);
    await send(t.id, `printf '\\033[?2004l'\r`);
    await send(t.id, `cat > ${f}\r`);
  }
  await sleep(400);
  for (const t of [s1, s2, s3]) await until(() => ev(`!${P(t.id)}.term.modes.bracketedPasteMode`), 'bracketed paste off in ' + t.title);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(s1.id)})`);
  await sleep(200);
  await ev(`(()=>{const p=${P(s1.id)};const d=new DataTransfer();d.setData('text/plain',window.__bigPaste);
    p.term.textarea.dispatchEvent(new ClipboardEvent('paste',{clipboardData:d,bubbles:true,cancelable:true}))})()`);
  // FT59-01: `cat` has no bracketed paste, so the source pane asks once and
  // names the receivers; nothing is written before the answer.
  const pasteDlg = `[...document.querySelectorAll('.dialog')].find((d) => d.querySelector('h2')?.textContent === '粘贴 900 行到终端？')`;
  await until(() => ev(`!!${pasteDlg}`), 'multi-line paste confirmation in the source pane');
  ok(await ev(`${pasteDlg}.textContent.includes('广播中，另外 2 个终端也会收到')`), 'the paste confirmation names the 2 broadcast receivers');
  await shot('03-paste-guard-1280.png');
  ok(pasteFiles.every((f) => !fs.existsSync(f) || fs.statSync(f).size === 0), 'no pane received the paste before the answer');
  await ev(`[...${pasteDlg}.querySelectorAll('footer .btn')].find((b) => b.textContent === '逐行执行').click()`);
  await sleep(2500);
  for (const t of [s1, s2, s3]) await send(t.id, '\x04');
  await sleep(800);
  // xterm normalises LF to CR before sending; the tty's ICRNL turns each CR
  // back into a newline for `cat`, so the file is byte-for-byte the fixture.
  const expected = big;
  for (const [i, f] of pasteFiles.entries()) {
    const got = fs.existsSync(f) ? fs.readFileSync(f, 'utf8') : '';
    ok(got === expected, `paste arrived complete and in order in shell ${i + 1} (${Buffer.byteLength(got)} / ${Buffer.byteLength(expected)} bytes)`);
  }

  // ---------- BG126-01: targets are judged by their own 2004 mode ----------
  // The source sits at bash's prompt (2004 on, so its own copy just waits for
  // Enter) while both receivers run `cat` (2004 off): they would run every
  // line, so the source asks and names them.
  const dlg = (title) => `[...document.querySelectorAll('.dialog')].find((d) => d.querySelector('h2')?.textContent === ${JSON.stringify(title)})`;
  const answer = (title, label) => ev(`[...${dlg(title)}.querySelectorAll('footer .btn')].find((b) => b.textContent === ${JSON.stringify(label)}).click()`);
  const pasteInto = (id, text) => ev(`(()=>{const p=${P(id)};const d=new DataTransfer();d.setData('text/plain',${JSON.stringify(text)});
    p.term.textarea.dispatchEvent(new ClipboardEvent('paste',{clipboardData:d,bubbles:true,cancelable:true}))})()`);
  const readAll = (files) => files.map((f) => (fs.existsSync(f) ? fs.readFileSync(f, 'utf8') : ''));
  const twoFiles = [path.join(base, 'bg126-2.txt'), path.join(base, 'bg126-3.txt')];
  for (const [i, t] of [s2, s3].entries()) await send(t.id, `cat > ${twoFiles[i]}\r`);
  await until(() => ev(`!${P(s2.id)}.term.modes.bracketedPasteMode && !${P(s3.id)}.term.modes.bracketedPasteMode`), 'both receivers in cat');
  await until(() => ev(`${P(s1.id)}.term.modes.bracketedPasteMode`), 'source at the bash prompt with 2004 on');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(s1.id)})`);
  await sleep(200);
  await pasteInto(s1.id, 'bg-a\nbg-b\n');
  await until(() => ev(`!!${dlg('粘贴 2 行到终端？')}`), 'a source in 2004 mode asks when its receivers would run the lines');
  ok(await ev(`(()=>{const t=${dlg('粘贴 2 行到终端？')}.textContent;return t.includes('这个终端里不会直接执行')&&t.includes('其中 2 个没开括号粘贴，会逐行执行：shell-2、shell-3')})()`), 'the confirmation names the two receivers that would run the lines');
  await shot('04-paste-guard-targets-1280.png');
  await sleep(300);
  ok(readAll(twoFiles).every((x) => x === ''), 'no receiver got the paste before the answer');
  await answer('粘贴 2 行到终端？', '取消');
  await sleep(500);
  ok(readAll(twoFiles).every((x) => x === ''), '取消 sends nothing to any receiver');
  await send(s1.id, '\x03');
  await pasteInto(s1.id, 'bg-a\nbg-b\n');
  await until(() => ev(`!!${dlg('粘贴 2 行到终端？')}`), 'asked again');
  await answer('粘贴 2 行到终端？', '逐行执行');
  await until(() => readAll(twoFiles).every((x) => x === 'bg-a\nbg-b\n'), '逐行执行 reaches both receivers once');
  for (const t of [s2, s3]) await send(t.id, '\x04');
  await send(s1.id, '\x03');
  await sleep(300);

  // ---------- FT59-01: a paste that runs lines counts as a broadcast Enter ----------
  // Nine receivers running `cat`. With the guard switched off, the >8 Enter
  // confirmation is what holds the paste back; with it on, the source dialog
  // lists the nine receivers (and answers the >8 question too).
  const extra = [];
  for (let i = 0; i < 7; i++) extra.push(await mk('shell-x' + i));
  let prevId = s3.id;
  for (const t of extra) { await ev(`void __loom.term.adoptTerminal(${JSON.stringify(t)},{nextTo:${JSON.stringify(prevId)},placement:"down"})`); prevId = t.id; }
  for (const t of extra) await until(() => ev(`!!${P(t.id)}?.opened && !${P(t.id)}.syncing`), 'pane ' + t.title);
  const receivers = [s2, s3, ...extra];
  const nineFiles = receivers.map((t, i) => path.join(base, `nine-${i}.txt`));
  for (const [i, t] of receivers.entries()) await send(t.id, `cat > ${nineFiles[i]}\r`);
  await until(() => ev(`${JSON.stringify(receivers.map((t) => t.id))}.every((id) => !__loom.term.paneOf(id).term.modes.bracketedPasteMode)`), 'receivers in cat');
  await until(() => ev(`${P(s1.id)}.term.modes.bracketedPasteMode`), 'source at the bash prompt with 2004 on');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(s1.id)})`);
  await sleep(200);
  await ev(`__loom.app.settings.pasteGuard = false`);
  await pasteInto(s1.id, 'nine-a\nnine-b\n');
  const enterDlg = dlg('广播回车到很多终端？');
  await until(() => ev(`!!${enterDlg}`), 'the >8 Enter confirmation for a line-running paste');
  ok(await ev(`${enterDlg}.textContent.includes('另外 9 个终端')`), 'the Enter confirmation counts the 9 receivers that would run the lines');
  ok(!(await ev(`!!document.querySelector('.paste-preview')`)), 'with the guard off the source did not ask about the paste itself');
  await sleep(300);
  ok(readAll(nineFiles).every((x) => x === ''), 'no receiver got the paste before the answer');
  await answer('广播回车到很多终端？', '继续广播');
  await until(() => readAll(nineFiles).every((x) => x === 'nine-a\nnine-b\n'), 'after 继续广播 all nine receivers got the pasted lines');
  await ev(`__loom.app.settings.pasteGuard = true`);
  await send(s1.id, '\x03');
  await pasteInto(s1.id, 'nine-c\nnine-d\n');
  await until(() => ev(`!!${dlg('粘贴 2 行到终端？')}`), 'the guard on: the source asks for nine receivers');
  ok(await ev(`(()=>{const t=${dlg('粘贴 2 行到终端？')}.textContent;return t.includes('另外 9 个终端也会收到，其中 9 个')&&t.includes('等 9 个')})()`), 'the confirmation counts nine receivers and shortens the name list');
  await answer('粘贴 2 行到终端？', '取消');
  await sleep(500);
  for (const t of receivers) await send(t.id, '\x04');
  await send(s1.id, '\x03');
  await sleep(500);
  ok(readAll(nineFiles).every((x) => x === 'nine-a\nnine-b\n'), 'each receiver got the first paste exactly once and nothing after 取消');
  for (const t of extra) await api('DELETE', '/api/terminals/' + t.id);

  // ---------- typing into an Agent pane is local ----------
  await ev(`__loom.term.focusTerminal(${JSON.stringify(ag.id)})`);
  await sleep(250);
  await type('AGENT_ONLY_MARK'); await enter();
  await until(() => fs.existsSync(AGENT_LOG) && fs.readFileSync(AGENT_LOG, 'utf8').includes('AGENT_ONLY_MARK'), 'the Agent pane received its own typing');
  // FT59-01 leaves Agent panes alone: the fake codex has no 2004, yet a
  // multi-line paste goes straight in without a confirmation.
  await ev(`(()=>{const p=${P(ag.id)};const d=new DataTransfer();d.setData('text/plain','AG_PASTE_1\\nAG_PASTE_2\\n');
    p.term.textarea.dispatchEvent(new ClipboardEvent('paste',{clipboardData:d,bubbles:true,cancelable:true}))})()`);
  await until(() => fs.readFileSync(AGENT_LOG, 'utf8').includes('AG_PASTE_1\nAG_PASTE_2\n'), 'the Agent pane got the multi-line paste');
  ok(!(await ev(`!!document.querySelector('.dialog')`)), 'a multi-line paste into an Agent pane asks nothing');
  ok(!(await hits('AGENT_ONLY_MARK')).has(s1.id) && !(await hits('AGENT_ONLY_MARK')).has(s2.id) && !(await hits('AGENT_ONLY_MARK')).has(s3.id), 'typing into the Agent pane was not broadcast to the shells');

  // ---------- turn off ----------
  ok(await ev(`window.loom.command('stopBroadcast')`), 'stop command runs');
  await until(() => ev(`!document.querySelector('.sb-item.bcast') && !document.querySelector('.tab .bcast-badge') && document.querySelectorAll('.pane.bcast').length === 0`), 'badge, status item and top lines disappear');
  ok(await ev(`document.querySelector('[data-term="${ag.id}"] .pane-bcast-hint').hidden`), 'the 不接收广播 hint disappears');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(s1.id)})`);
  await sleep(200);
  await type('echo ONLY_CURRENT_MARK'); await enter();
  await until(async () => (await hits('ONLY_CURRENT_MARK')).has(s1.id), 'current pane still receives input normally');
  ok(!(await hits('ONLY_CURRENT_MARK')).has(s2.id) && !(await hits('ONLY_CURRENT_MARK')).has(s3.id), 'after stopping, input goes only to the current pane');

  // ---------- FT160-01/02: one pane sits out; busy targets ----------
  // A new tab: two shells with Loom's shell integration (command blocks) and
  // one `bash --norc`, which has none (like fish: busy cannot be told).
  const mkLogin = (title) => api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: ctx, cols: 100, rows: 30, title });
  const i1 = await mkLogin('int-1'), i2 = await mkLogin('int-2'), n1 = await mk('norc-1');
  await ev(`(()=>{const t=__loom.term;
    t.adoptTerminal(${JSON.stringify(i1)},{placement:'tab',focus:true});
    t.adoptTerminal(${JSON.stringify(i2)},{nextTo:${JSON.stringify(i1.id)},placement:'right'});
    t.adoptTerminal(${JSON.stringify(n1)},{nextTo:${JSON.stringify(i2.id)},placement:'right'});
  })()`);
  for (const t of [i1, i2, n1]) await until(() => ev(`!!${P(t.id)}?.opened && !${P(t.id)}.syncing`), 'pane ' + t.title);
  for (const t of [i1, i2]) { await send(t.id, 'true\r'); await until(() => ev(`${P(t.id)}.blocks.recs.size > 0`), 'command blocks in ' + t.title); }
  await ev(`__loom.term.focusTerminal(${JSON.stringify(i1.id)})`);
  ok(await ev(`window.loom.command('broadcastInput')`), 'FT160 broadcast on in the second tab');
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.includes('广播 3/3 个终端')`), '3/3');
  const head = (id, sel) => `document.querySelector('[data-term="${id}"] ${sel}')`;
  ok(await ev(`[${[i1, i2, n1].map((t) => head(t.id, '.pane-bcast')).join(',')}].every((b) => b.checkVisibility() && b.textContent === '参与广播' && b.getAttribute('aria-pressed') === 'true')`), 'FT160-01 每个普通 shell 窗格头有「参与广播」开关（拆分窗格也显示窗格头）');
  // FT160-02: int-2 still runs its previous command when Enter is broadcast.
  await send(i2.id, 'sleep 6\r');
  await until(() => ev(`${head(i2.id, '.pane-bcast-busy')}.checkVisibility()`), 'busy mark on int-2');
  ok(await ev(`!${head(i1.id, '.pane-bcast-busy')}.checkVisibility() && !${head(n1.id, '.pane-bcast-busy')}.checkVisibility()`), 'FT160-02 只有还在跑上一条命令的窗格标「忙」；没有命令块的不判忙');
  await sleep(200);
  await type('echo busy-$((40+2))'); await enter();
  const note = await until(() => ev(`document.querySelector('.sb-bcast-note')?.textContent || null`), 'busy note in the status bar');
  ok(note === ' · 这次回车有 1 个终端还在跑上一条命令（第 2 格）；第 3 格无法判断', 'FT160-02 回车时状态栏短暂提示忙的目标（按格序号），没有命令块的照实写无法判断：' + note);
  await until(async () => { const h = await hits('busy-42'); return h.has(i1.id) && h.has(n1.id); }, 'Enter not held back for the idle targets');
  await until(async () => (await hits('busy-42')).has(i2.id), 'the busy target gets it after its command', 15000);
  ok(true, 'FT160-02 不拦截：忙的终端在上一条结束后照样执行');
  await until(() => ev(`!${head(i2.id, '.pane-bcast-busy')}.checkVisibility()`), 'busy mark leaves when the command ends', 15000);
  await until(() => ev(`!document.querySelector('.sb-bcast-note')`), 'the note goes after a few seconds', 8000);
  ok(true, 'FT160-02 命令结束后「忙」消失，提示几秒后消失');
  // FT160-01: take norc-1 out with a real click on its header switch.
  const r = await ev(`(()=>{const b=${head(n1.id, '.pane-bcast')}.getBoundingClientRect();return{x:b.left+b.width/2,y:b.top+b.height/2}})()`);
  for (const t of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type: t, x: r.x, y: r.y, button: 'left', buttons: t === 'mousePressed' ? 1 : 0, clickCount: 1 });
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.startsWith('广播 2/3 个终端')`), 'status bar 2/3');
  ok(await ev(`${head(n1.id, '.pane-bcast')}.textContent === '已排除' && ${head(n1.id, '.pane-bcast')}.getAttribute('aria-pressed') === 'false' && !${P(n1.id)}.el.classList.contains('bcast')`), 'FT160-01 点窗格头开关排除：显示「已排除」，去掉广播线，状态栏「广播 2/3 个终端」');
  await shot('03-excluded-1280.png');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(i1.id)})`); await sleep(200);
  await type('echo ex1-$RANDOM'); await enter();
  await until(async () => { const h = await hits('ex1-'); return h.has(i1.id) && h.has(i2.id); }, 'members got it');
  await sleep(500);
  ok(!(await hits('ex1-')).has(n1.id), 'FT160-01 被排除的窗格收不到广播');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(n1.id)})`); await sleep(200);
  await type('echo own3-$RANDOM'); await enter();
  await until(async () => (await hits('own3-')).has(n1.id), 'excluded pane keeps its own input');
  await sleep(500);
  ok(!(await hits('own3-')).has(i1.id) && !(await hits('own3-')).has(i2.id), 'FT160-01 在被排除的窗格里打字只留在本窗格');
  // Back in through its menu; the palette takes another out; down to one: stop.
  const box = await ev(`(()=>{const b=${P(n1.id)}.host.getBoundingClientRect();return{x:b.left+40,y:b.top+40}})()`);
  for (const t of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type: t, x: box.x, y: box.y, button: 'right', buttons: t === 'mousePressed' ? 2 : 0, clickCount: 1 });
  await until(() => ev(`[...document.querySelectorAll('[role=menuitem]')].some((m) => m.textContent.includes('本窗格重新参与广播'))`), 'menu item');
  await ev(`[...document.querySelectorAll('[role=menuitem]')].find((m) => m.textContent.includes('本窗格重新参与广播')).click()`);
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.startsWith('广播 3/3 个终端')`), 'back to 3/3');
  ok(true, 'FT160-01 右键菜单「本窗格重新参与广播」');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(i2.id)})`); await sleep(150);
  ok(await ev(`window.loom.command('excludeBroadcastPane')`) !== false, 'FT160-01 命令面板「本窗格不参与广播」');
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.startsWith('广播 2/3 个终端')`), '2/3 again');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(n1.id)})`); await sleep(150);
  await ev(`window.loom.command('excludeBroadcastPane')`);
  await until(() => ev(`!document.querySelector('.sb-item.bcast')`), 'one member left: broadcast stops');
  ok(await ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已停止广播'))`) && await ev(`${head(i1.id, '.pane-bcast')}.hidden`), 'FT160-01 排除到只剩 1 个时自动停止广播，开关隐藏');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(i1.id)})`);
  ok(await ev(`window.loom.command('broadcastInput')`), 'broadcast on again');
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.startsWith('广播 3/3 个终端')`), 'exclusions cleared with the stop');
  ok(true, 'FT160-01 排除只在这次广播里有效：重新开启后 3/3');
  await ev(`window.loom.command('stopBroadcast')`);

  // BG238-02: ten shells (nine receivers) ask before an Enter; a pane taken
  // out while the dialog is open gets no Enter after 「继续广播」.
  const many = [];
  for (let i = 0; i < 10; i++) many.push(await mk('many-' + i));
  await ev(`(()=>{const t=__loom.term;const m=${JSON.stringify(many)};
    t.adoptTerminal(m[0],{placement:'tab',focus:true});
    for(let i=1;i<m.length;i++) t.adoptTerminal(m[i],{nextTo:m[i-1].id,placement:i%2?'right':'down'});
  })()`);
  for (const t of many) await until(() => ev(`!!${P(t.id)}?.opened && !${P(t.id)}.syncing`), 'pane ' + t.title);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(many[0].id)})`); await sleep(200);
  ok(await ev(`window.loom.command('broadcastInput')`), 'broadcast over ten shells');
  await until(() => ev(`document.querySelector('.sb-item.bcast')?.textContent.startsWith('广播 10/10 个终端')`), '10/10');
  await type('echo many-$((6*7))'); await enter();
  const okBtn = `[...document.querySelectorAll('.dialog button')].find((b) => b.textContent === '继续广播')`;
  await until(() => ev(`!!${okBtn}`), 'Enter to nine receivers asks first');
  ok(await ev(`__loom.term.setBroadcastMember(${P(many[5].id)}, false)`), 'pane 6 taken out while the dialog is open');
  await ev(`${okBtn}.click()`);
  await until(async () => { const h = await hits('many-42'); return many.filter((_, i) => i !== 5).every((t) => h.has(t.id)); }, 'the members ran it');
  await sleep(500);
  ok(!(await hits('many-42')).has(many[5].id), 'BG238-02 确认框打开期间排除的格子收不到回车');
  await ev(`window.loom.command('stopBroadcast')`);

  ok(errors.length === 0, 'no browser runtime exceptions' + (errors.length ? ': ' + errors.join(' | ') : ''));
} catch (e) {
  failed = true;
  errors.push(e.stack || String(e));
  console.error(e.message);
  try {
    const diag = await ev(`(()=>{try{return {text:document.body.innerText.slice(0,4000),bcast:document.querySelectorAll('.pane.bcast').length,status:document.querySelector('.sb-item.bcast')?.textContent,tab:document.querySelector('.tab .bcast-badge')?.textContent}}catch(e){return {error:String(e)}}})()`);
    fs.writeFileSync(path.join(SHOTS, 'failure.json'), JSON.stringify({ checks, errors, diag }, null, 2));
  } catch { /* page may be gone */ }
} finally {
  fs.writeFileSync(path.join(SHOTS, 'result.json'), JSON.stringify({ checks, errors, passed: checks.filter((c) => c.pass).length, failed: checks.filter((c) => !c.pass).length }, null, 2));
  page?.close();
  if (chrome) { killStarted(chrome.pid, chromeStart, 'SIGKILL', { group: true }); await sleep(300); }
  if (ws) { try { for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id); } catch { /* gone */ } }
  try { execFileSync(loomd, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* already stopped */ }
  try {
    const s = execFileSync(loomd, ['status'], { env, encoding: 'utf8' });
    const m = s.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) process.kill(+m[1], 'SIGTERM');
  } catch { /* no ptyd */ }
  await sleep(400);
  fs.rmSync(path.join(base, 'profile'), { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  const residue = [...ownedPIDs].filter((pid) => { try { return fs.readFileSync('/proc/' + pid + '/stat', 'utf8').split(') ')[1][0] !== 'Z'; } catch { return false; } });
  fs.writeFileSync(path.join(SHOTS, 'cleanup.json'), JSON.stringify({ ownedPIDs: [...ownedPIDs], liveResidualPIDs: residue, agentLogTail: fs.existsSync(AGENT_LOG) ? fs.readFileSync(AGENT_LOG, 'utf8').slice(-500) : null }, null, 2));
  if (residue.length) { process.exitCode = 1; console.error('residual PIDs', residue); }
  if (failed) process.exitCode = 1;
  console.log('Screenshots:', SHOTS);
}
