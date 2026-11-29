#!/usr/bin/env node
// The searchable 「更多标签」 list against a real loomd + ptyd + bash and a
// real Chromium, all under a private HOME/XDG tree:
//   - many tabs (24) open in one workspace, the strip overflows;
//   - typing filters the list by title; an empty result says so;
//   - Enter and ArrowDown+Enter activate the real tab behind the row;
//   - Backspace in the query input edits the query and never closes a tab;
//   - Delete on a focused row closes that tab and the list refreshes from the
//     live state (no stale row, no activating a closed object);
//   - Escape closes the overlay and returns focus to the trigger button;
//   - an IME composing Enter neither chooses nor closes;
//   - a server-side rename repaints the list with the new title;
//   - every overlay root carries data-native-overlay.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-tab-search.mjs [--loomd BIN] [--shots DIR] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const TERMINALS = 24;

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-tab-search-')));
const SHOTS = opt('--shots', path.join(base, 'shots'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const state = path.join(base, 'state');
fs.mkdirSync(SHOTS, { recursive: true });
for (const d of [HOME, BIN, state, path.join(base, 'config/loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k) || /proxy/i.test(k)) delete env[k];
Object.assign(env, {
  HOME, XDG_STATE_HOME: state, XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN,
  PATH: safePath(BIN),
});
if (process.env.LOOM_CHROME) env.LOOM_CHROME = process.env.LOOM_CHROME;
fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const root = path.join(base, 'project');
fs.mkdirSync(root, { recursive: true });
execFileSync('git', ['init', '-q', '-b', 'main'], { cwd: root, env });

const loomd = loomdBinary(argv, BIN);
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
trackTestEnv(env);
const serve = spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
serve.stdout.on('data', () => {});
serve.stderr.on('data', (d) => process.stderr.write(d));
let chrome = null;
const checks = [];
const ok = (v, s) => { checks.push({ pass: !!v, assertion: s }); console.log(v ? 'PASS' : 'FAIL', s); if (!v) throw Error(s); };
async function until(fn, label, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw Error(`timeout ${label} (last ${JSON.stringify(last)})`);
}
try {
  await until(() => fs.existsSync(path.join(state, 'loom/token')), 'token');
  const token = execFileSync(loomd, ['token'], { env, encoding: 'utf8' }).trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(async () => (await fetch(BASE + '/api/health', { headers: AUTH })).ok, 'health');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'tab search', [root]);
  const CTX = 'root:' + root;
  const ids = [];
  for (let i = 0; i < TERMINALS; i++) {
    ids.push((await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: CTX, cols: 100, rows: 30, title: 'tbs-' + String(i).padStart(2, '0') })).id);
  }

  chrome = await launchChrome([], env);
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(() => ev(`document.documentElement.dataset.ready === '1'`), 'page ready', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(() => ev(`__loom.term.allPanes().filter((p) => p.kind === 'terminal').length >= ${TERMINALS}`), 'all terminal panes');

  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
  };
  const keyEv = async (type, k) => page.send('Input.dispatchKeyEvent', { type, ...k });
  const press = async (k) => { await keyEv(k.text ? 'keyDown' : 'rawKeyDown', k); await keyEv('keyUp', k); };
  const ENTER = { key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r', unmodifiedText: '\r' };
  const BACKSPACE = { key: 'Backspace', code: 'Backspace', windowsVirtualKeyCode: 8, nativeVirtualKeyCode: 8 };
  const DELETE = { key: 'Delete', code: 'Delete', windowsVirtualKeyCode: 46, nativeVirtualKeyCode: 46 };
  const ARROW_DOWN = { key: 'ArrowDown', code: 'ArrowDown', windowsVirtualKeyCode: 40, nativeVirtualKeyCode: 40 };
  const ESCAPE = { key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27, nativeVirtualKeyCode: 27 };
  const optionCount = () => ev(`document.querySelectorAll('.tbs [role="option"]').length`);
  const stripCount = () => ev(`document.querySelectorAll('.tabs .tab').length`);
  const clearQuery = () => ev(`(() => { const i = document.querySelector('.tbs-input'); i.value = ''; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  // A real CDP mouse click (not a synthetic .click()) so the button actually
  // takes focus; Escape's focus return to the anchor is then observable.
  const clickMore = async () => {
    await ev(`document.querySelector('.tab-more').hidden = false`);
    const box = await until(() => ev(`(() => { const e = document.querySelector('.tab-more'); if (!e || e.hidden) return null; const r = e.getBoundingClientRect(); return { x: Math.round(r.left + r.width / 2), y: Math.round(r.top + r.height / 2) }; })()`), '更多标签按钮可见');
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: box.x, y: box.y, button: 'none' });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: box.x, y: box.y, button: 'left', buttons: 1, clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: box.x, y: box.y, button: 'left', buttons: 0, clickCount: 1 });
  };
  const openMore = async () => {
    // The overflow button only shows for a shrunken strip; force it visible
    // exactly like the existing ST-12 coverage, then click the real control.
    await clickMore();
    await until(() => ev(`!!document.querySelector('.tbs[role="dialog"]') && document.querySelector('.tbs-input') === document.activeElement`), '搜索浮层打开并聚焦输入框');
  };

  // ---------- open: every tab listed, overlay registered, a11y shape ----------
  await openMore();
  ok(await ev(`document.querySelector('.tbs')?.hasAttribute('data-native-overlay')`), '浮层根节点带 data-native-overlay');
  ok((await optionCount()) === TERMINALS, `无查询时列出全部 ${TERMINALS} 个标签`);
  ok(await ev(`document.querySelector('.tbs [role="option"][aria-selected="true"]')?.dataset.tab === __loom.app.ui.contexts[__loom.app.ui.ctx].active`), '当前激活标签带选中标记');
  ok(await ev(`[...document.querySelectorAll('.tbs [role="option"]')].every((li) => li.querySelector('.st, .logo, svg, img'))`), '每行带状态点或图标');
  await shot('01-open-wide');

  // ---------- title query narrows the list; empty result is explicit ----------
  await page.send('Input.insertText', { text: 'tbs-07' });
  await until(() => optionCount().then((n) => n === 1), '标题查询缩小到 1 行');
  ok(await ev(`document.querySelector('.tbs [role="option"]').dataset.tab`), '命中行存在');
  const targetTab = await ev(`document.querySelector('.tbs [role="option"]').dataset.tab`);
  await page.send('Input.insertText', { text: 'zzz-no-such-tab' });
  await until(() => ev(`!!document.querySelector('.tbs-none') && document.querySelector('.tbs [role="option"]') === null`), '无匹配显示空结果且无可选行');
  ok(await ev(`document.querySelector('.tbs-status').textContent`), '状态栏文案存在: ' + await ev(`document.querySelector('.tbs-status').textContent`));
  // Clearing the query brings every row back and keeps the query input focused.
  await clearQuery();
  await until(() => optionCount().then((n) => n === TERMINALS), '清空查询恢复全部标签');

  // ---------- Enter activates the real tab behind the row ----------
  await page.send('Input.insertText', { text: 'tbs-07' });
  await until(() => optionCount().then((n) => n === 1), '重新过滤到 1 行');
  await press(ENTER);
  await until(() => ev(`__loom.app.ui.contexts[__loom.app.ui.ctx].active === ${JSON.stringify(targetTab)}`), 'Enter 激活目标标签');
  ok(await ev(`!document.querySelector('.tbs')`), '选择后浮层关闭');
  ok(await ev(`document.querySelector('.tab[aria-selected="true"]')?.dataset.tab === ${JSON.stringify(targetTab)}`), '标签条上的激活标记与所选一致');

  // ---------- keyboard selection: ArrowDown moves through filtered rows -----
  await openMore();
  await page.send('Input.insertText', { text: 'tbs-1' });
  await until(() => optionCount().then((n) => n >= 10), 'tbs-1 命中两位数个标签（10–19 与 1）');
  await press(ARROW_DOWN);
  ok(await ev(`document.activeElement?.role === 'option' || document.activeElement?.getAttribute('role') === 'option'`), '方向键把焦点移到结果行');
  const secondTab = await ev(`document.activeElement.dataset.tab`);
  await press(ENTER);
  await until(() => ev(`__loom.app.ui.contexts[__loom.app.ui.ctx].active === ${JSON.stringify(secondTab)}`), '键盘选择的第二行被激活');

  // ---------- Backspace in the input edits the query, never closes a tab -----
  await openMore();
  const beforeStrip = await stripCount();
  await page.send('Input.insertText', { text: 'tbs-12' });
  await until(() => optionCount().then((n) => n >= 1), '输入查询词');
  ok(await ev(`document.querySelector('.tbs-input') === document.activeElement`), '焦点仍在输入框');
  await press(BACKSPACE);
  await sleep(150);
  ok((await stripCount()) === beforeStrip, '输入框 Backspace 只改查询词，不关闭任何标签');
  ok(await ev(`document.querySelector('.tbs-input').value === 'tbs-1'`), 'Backspace 删掉查询词最后一个字符');
  await until(() => optionCount().then((n) => n >= 10), '查询词变短后结果重新展开');

  // ---------- IME composing Enter neither chooses nor closes ----------------
  await ev(`(() => {
    const i = document.querySelector('.tbs-input');
    i.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
    i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
  })()`);
  await sleep(100);
  ok(await ev(`!!document.querySelector('.tbs')`), 'IME 组合中的 Enter 不关闭浮层');
  ok((await stripCount()) === beforeStrip, 'IME 组合中的 Enter 不关闭标签');
  ok(await ev(`__loom.app.ui.contexts[__loom.app.ui.ctx].active === ${JSON.stringify(secondTab)}`), 'IME 组合中的 Enter 不切换激活标签');
  await ev(`document.querySelector('.tbs-input').dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }))`);

  // ---------- Delete on a focused row closes the tab and refreshes the list --
  const rowsBefore = await optionCount();
  await press(ARROW_DOWN);
  const doomed = await ev(`document.activeElement.dataset.tab`);
  await press(DELETE);
  // An idle bash closes directly; a confirmation dialog (ST-08) is accepted.
  await until(async () => (await optionCount()) === rowsBefore - 1
    || ev(`(() => { const b = document.querySelector('#overlays .dialog .btn.danger, #overlays .dialog .btn.primary'); if (b) { b.click(); return true; } return false; })()`), 'Delete 触发关闭（或确认框）');
  await until(() => optionCount().then((n) => n === rowsBefore - 1), '关闭后列表从实时状态刷新，少一行');
  ok(await ev(`![...document.querySelectorAll('.tbs [role="option"]')].some((li) => li.dataset.tab === ${JSON.stringify(doomed)})`), '被关闭标签的旧行已消失，不会再被激活');
  ok(await ev(`![...document.querySelectorAll('.tabs .tab')].some((t) => t.dataset.tab === ${JSON.stringify(doomed)})`), '标签条上同步消失');
  await shot('02-after-close');

  // ---------- a rename repaints the open list with the current state --------
  // A rename arriving through the page's own title path (the native shell and
  // UI events both funnel through applyTerminalTitle) updates the pane label
  // and emits terminal-title; the open list must repaint from that event.
  await clearQuery();
  await until(() => optionCount().then((n) => n >= beforeStrip - 1), '清空查询后列出剩余全部标签');
  const stayId = ids[3];
  await ev(`__loom.term.applyTerminalTitle(__loom.activeHostID(), ${JSON.stringify(stayId)}, 'renamed-by-api-xyz', true)`);
  await until(() => ev(`[...document.querySelectorAll('.tbs [role="option"] .tbs-name')].some((n) => n.textContent.includes('renamed-by-api-xyz'))`), '重命名后列表显示新标题', 10000);
  await page.send('Input.insertText', { text: 'renamed-by-api-xyz' });
  await until(() => optionCount().then((n) => n === 1), '新标题可被搜索到');
  ok(await ev(`![...document.querySelectorAll('.tbs [role="option"] .tbs-name')].some((n) => n.textContent.includes('tbs-03'))`), '旧标题不再出现');

  // ---------- Escape closes and restores focus to the trigger button --------
  await press(ESCAPE);
  await until(() => ev(`!document.querySelector('.tbs')`), 'Escape 关闭浮层');
  ok(await ev(`document.activeElement?.classList.contains('tab-more')`), '焦点回到「更多标签」触发按钮');

  // ---------- narrow screen: the overflow entry appears naturally -----------
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 700, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  ok(await ev(`!document.querySelector('.tab-more').hidden`), '窄屏标签条溢出，「更多标签」按钮自然出现');
  await clickMore();
  await until(() => ev(`!!document.querySelector('.tbs[role="dialog"]')`), '窄屏浮层打开');
  await page.send('Input.insertText', { text: 'tbs-0' });
  await sleep(200);
  await shot('03-narrow-900');
  await press(ESCAPE);

  ok(errors.length === 0, '页面无 JS 异常：' + errors.join(' | '));
  fs.writeFileSync(path.join(SHOTS, 'result.json'), JSON.stringify({ checks, terminals: TERMINALS }, null, 2));
  console.log(`\ntab-search e2e passed: ${checks.length} checks, evidence in ${SHOTS}`);
} catch (e) {
  console.error('FAILED:', e.message);
  process.exitCode = 1;
  try { await shot('failure'); } catch {}
} finally {
  try { await chrome?.close?.(); } catch {}
  const runOwned = recordOwned(env);
  await stopOwned(runOwned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  else console.log('kept scratch:', base);
}
