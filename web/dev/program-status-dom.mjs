#!/usr/bin/env node
// Private real-browser acceptance for UX-C01 (OSC 7501 Program Status).
//
// Real Loom page, real loomd + ptyd, private HOME, fake CLI only. The fake
// `claude` probes like Claude Code 2.1.318 (OSC 7501 ; ? followed by DA1) and
// records whether the 7501 answer arrived before the DA1 answer, which is what
// the CLI requires. It then reports idle, and blocked / working / done on the
// keys a / w / d. The page runs inside a stub Mac-shell bridge so the
// terminalSignal messages it posts (D58) are visible.
//
// Usage: node web/dev/program-status-dom.mjs --base <url> --token <t> --home <dir>
//   --ws <id> --cwd <dir> [--shots <prefix>]
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { launchChrome, connectPage } from './cdp.mjs';

const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const BASE = opt('--base');
const TOKEN = opt('--token');
const HOME = opt('--home');
const WS = opt('--ws');
const CWD = opt('--cwd');
const SHOTS = opt('--shots') || path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-program-status-')), 'program-status');
if (!BASE || !TOKEN || !HOME || !WS || !CWD) {
  console.error('missing arguments');
  process.exit(2);
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
let step = 0;
const ev = (js) => page.evaluate(js);

function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 10000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${String(++step).padStart(2, '0')}-${name}.png`;
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
async function focus(id) {
  await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
  for (let i = 0; i < 50; i++) {
    if (await ev(`document.activeElement?.classList?.contains('xterm-helper-textarea')`)) return;
    await sleep(50);
  }
  throw new Error('terminal did not take focus');
}
const type = (s) => page.send('Input.insertText', { text: s });
async function enter() {
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
}
async function ctrlC() {
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'c', code: 'KeyC', windowsVirtualKeyCode: 67, modifiers: 2 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'c', code: 'KeyC', windowsVirtualKeyCode: 67, modifiers: 2 });
}
const unmanaged = (id) => `__loom.app.terms.get(${JSON.stringify(id)})?.unmanaged`;
const stateIs = (id, st, text) => `(() => { const u = ${unmanaged(id)}; return !!u && u.state === ${JSON.stringify(st)} && u.stateText === ${JSON.stringify(text)}; })()`;
const signals = (id, kind) => `(window.__sig || []).filter((m) => m.type === 'terminalSignal' && m.terminal === ${JSON.stringify(id)} && m.kind === ${JSON.stringify(kind)}).length`;
const probeFile = path.join(HOME, 'probe.txt');

try {
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => {
    if (p.entry.level === 'error' && !(p.entry.url || '').includes('/api/ext/example/')) errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  // The Mac shell's bridge, recorded: the page reports terminal signals to it.
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `window.__sig = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__sig.push(JSON.parse(JSON.stringify(m))) } } }; window.loom = { shell: { build: 1, caps: ['agent.notify'] } };`,
  });
  await page.send('Page.navigate', { url: `${BASE}/?t=${TOKEN}` });
  await until(`!!(window.__loom && __loom.app && __loom.app.wsId)`, 'page booted', 15000);
  await ev(`__loom.switchWorkspace(${JSON.stringify(WS)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(WS)} && __loom.term.workspaceStatus() === 'ready'`, 'workspace ready');

  const t = await ev(`__loom.term.newTerminal(${JSON.stringify(CWD)})`);
  ok(!!t?.id, 'terminal created through the page');
  await focus(t.id);
  await type(`${HOME}/bin/claude`);
  await enter();

  await until(`!!${unmanaged(t.id)}?.engine`, 'the hand-started CLI is recognised', 8000);
  for (let i = 0; i < 50 && !fs.existsSync(probeFile); i++) await sleep(100);
  const probe = fs.existsSync(probeFile) ? fs.readFileSync(probeFile, 'utf8').trim() : '(none)';
  ok(probe === '7501-first', `the terminal answered the OSC 7501 probe before DA1 (${probe})`);
  await until(stateIs(t.id, 'done', '空闲'), 'idle report reads 空闲', 8000);
  ok((await ev(signals(t.id, 'done'))) === 0, 'idle posts no completion signal');

  await type('a');
  await until(stateIs(t.id, 'waiting', '等你回答'), 'blocked report reads 等你回答', 8000);
  await until(`${signals(t.id, 'waiting')} === 1`, 'the page reports the waiting signal to the shell once', 5000);
  await shot('blocked');

  await type('w');
  await until(stateIs(t.id, 'working', '运行中'), 'working report reads 运行中', 8000);
  await type('d');
  await until(stateIs(t.id, 'done', '已完成'), 'done report reads 已完成', 8000);
  await until(`${signals(t.id, 'done')} === 1`, 'the page reports the done signal to the shell once', 5000);
  await shot('done');

  await ctrlC();
  await until(`!${unmanaged(t.id)}?.engine`, 'Ctrl+C returns to the shell', 8000);

  ok(errors.length === 0, 'no page exceptions or console errors' + (errors.length ? ': ' + errors.join(' | ') : ''));
  console.log('PROGRAM_STATUS_DOM_OK');
} finally {
  try { page.close(); } catch { /* already closed */ }
  try { await chrome.close(); } catch { /* already gone */ }
}
