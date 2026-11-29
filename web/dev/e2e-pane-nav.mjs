#!/usr/bin/env node
// MAC-08 / MAC-13 against web/dev/mock.mjs in headless Chromium with the Mac
// platform: ⌘⇧] ⌘⇧[ and ⌃Tab ⌃⇧Tab step through the context's tabs (wrapping),
// ⌘⌥←→↑↓ move the focus between split panes, ⌘N opens 「新 Agent」 like ⌘⇧N,
// 帮助 › 键盘快捷键 (FT8-01) lists only commands with a key.
// None of these keys reach the terminal program. Private HOME, mock backend.
//
//   node web/dev/e2e-pane-nav.mjs [--shots /tmp/loom-pane-nav]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || '/tmp/loom-pane-nav';
const W = 1440, H = 900;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-pane-nav-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const api = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
// The Mac shell's platform: Cmd is Mod, Ctrl stays Ctrl (commands.js).
await page.send('Emulation.setUserAgentOverride', { userAgent: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 (KHTML, like Gecko)', platform: 'MacIntel' });

const ev = (js) => page.evaluate(js);
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 12000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
// CDP modifier bits: Alt 1, Ctrl 2, Meta 4, Shift 8.
const MOD = { alt: 1, ctrl: 2, meta: 4, shift: 8 };
const KEYS = {
  ']': { code: 'BracketRight', vk: 221 }, '[': { code: 'BracketLeft', vk: 219 }, Tab: { code: 'Tab', vk: 9 },
  ArrowLeft: { code: 'ArrowLeft', vk: 37 }, ArrowUp: { code: 'ArrowUp', vk: 38 }, ArrowRight: { code: 'ArrowRight', vk: 39 }, ArrowDown: { code: 'ArrowDown', vk: 40 },
  n: { code: 'KeyN', vk: 78 },
};
async function press(k, mods = []) {
  const { code, vk } = KEYS[k];
  const modifiers = mods.reduce((a, m) => a | MOD[m], 0);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await sleep(150);
}
const CTX = `__loom.app.ui.contexts[__loom.app.ui.ctx]`;
const activeTab = () => ev(`${CTX}.active`);
const focusedPane = () => ev(`document.activeElement?.closest?.('.pane')?.dataset?.pane || null`);
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${SHOTS}-${name}.png`, Buffer.from(r.data, 'base64'));
}
let failed = null;

try {
  const { workspace } = await api('/api/projects', { name: 'pane-nav', path: roots.api });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(workspace.id))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1' && !!__loom.app.ui.ctx`, '页面就绪');
  ok(await ev(`__loom.isMac`), '页面按 Mac 平台运行（⌘ 是 Mod）');

  console.log('1. 三个标签，第一个标签拆成左 | 右上 / 右下');
  for (let i = 0; i < 3; i++) {
    const n = i + 1;
    await ev(`__loom.term.newTerminal()`);
    await until(`${CTX}?.tabs.length === ${n} && !!document.querySelector('.pane.focused .xterm')`, `第 ${n} 个标签`);
  }
  const tabs = await ev(`${CTX}.tabs.map((t) => t.id)`);
  await ev(`__loom.term.focusTab(1)`);
  await until(`${CTX}.active === ${JSON.stringify(tabs[0])}`, '回到第 1 个标签');
  await ev(`__loom.term.splitFocused('h')`);
  await until(`document.querySelectorAll('.tab-body:not([hidden]) .pane, [data-tab]:not([hidden]) .pane').length >= 2 || ${CTX}.tabs[0].tree?.d`, '左右拆分');
  await until(`(() => { const l = (n) => !n ? [] : n.k ? [n] : [...l(n.a), ...l(n.b)]; return l(${CTX}.tabs[0].tree).length === 2; })()`, '两个窗格');
  await until(`!!document.activeElement?.closest?.('.pane') && document.activeElement.closest('.pane').dataset.pane === ${CTX}.tabs[0].focus`, '新窗格得到焦点');
  await ev(`__loom.term.splitFocused('v')`);
  await until(`(() => { const l = (n) => !n ? [] : n.k ? [n] : [...l(n.a), ...l(n.b)]; return l(${CTX}.tabs[0].tree).length === 3; })()`, '三个窗格');
  await until(`document.activeElement?.closest?.('.pane')?.dataset?.pane === ${CTX}.tabs[0].focus`, '右下窗格得到焦点');
  const rect = (key) => ev(`(() => { const r = document.querySelector('.pane[data-pane=${JSON.stringify(key)}]').getBoundingClientRect(); return { l: r.left, t: r.top, r: r.right, b: r.bottom }; })()`);
  const keys = await ev(`(() => { const l = (n) => !n ? [] : n.k ? [n.k + ':' + n.id] : [...l(n.a), ...l(n.b)]; return l(${CTX}.tabs[0].tree); })()`);
  const boxes = await Promise.all(keys.map(rect));
  const byPos = keys.map((k, i) => ({ k, ...boxes[i] }));
  const left = byPos.reduce((a, b) => (b.l < a.l ? b : a));
  const rights = byPos.filter((x) => x !== left).sort((a, b) => a.t - b.t);
  const [topRight, bottomRight] = rights;
  ok(left.r <= topRight.l + 2 && topRight.b <= bottomRight.t + 2, '布局是左 | 右上 / 右下');
  ok(await focusedPane() === bottomRight.k, '焦点在右下');
  const inputLog = async () => {
    const all = [];
    for (const k of keys) all.push((await api(`/__mock/terminals/${k.slice('terminal:'.length)}/input-log`, undefined, 'GET')).data);
    return all.join('');
  };
  const before = await inputLog();
  await shot('split');

  console.log('2. ⌘⌥ 方向键在窗格间移动焦点');
  await press('ArrowUp', ['meta', 'alt']);
  await until(`document.activeElement?.closest?.('.pane')?.dataset?.pane === ${JSON.stringify(topRight.k)}`, '⌘⌥↑ 到右上');
  ok(true, '⌘⌥↑：右下 → 右上');
  await press('ArrowLeft', ['meta', 'alt']);
  await until(`document.activeElement?.closest?.('.pane')?.dataset?.pane === ${JSON.stringify(left.k)}`, '⌘⌥← 到左');
  ok(true, '⌘⌥←：右上 → 左');
  await press('ArrowLeft', ['meta', 'alt']);
  ok(await focusedPane() === left.k, '⌘⌥← 在最左边不回绕，焦点不动');
  await press('ArrowRight', ['meta', 'alt']);
  await until(`[${JSON.stringify(topRight.k)}, ${JSON.stringify(bottomRight.k)}].includes(document.activeElement?.closest?.('.pane')?.dataset?.pane)`, '⌘⌥→ 到右侧');
  ok(true, '⌘⌥→：左 → 右侧窗格');
  await press('ArrowDown', ['meta', 'alt']);
  await until(`document.activeElement?.closest?.('.pane')?.dataset?.pane === ${JSON.stringify(bottomRight.k)}`, '⌘⌥↓ 到右下');
  ok(true, '⌘⌥↓：→ 右下');
  ok(await ev(`${CTX}.tabs[0].focus`) === bottomRight.k, '标签记住了新的焦点窗格');

  console.log('3. ⌘⇧] ⌘⇧[ 与 ⌃Tab ⌃⇧Tab 切换相邻标签并回绕');
  await press(']', ['meta', 'shift']);
  await until(`${CTX}.active === ${JSON.stringify(tabs[1])}`, '⌘⇧] → 第 2 个');
  ok(true, '⌘⇧]：第 1 → 第 2 个标签');
  await until(`document.activeElement?.closest?.('.pane')?.dataset?.pane === ${CTX}.tabs[1].focus || !!document.activeElement?.closest?.('[data-tab]')`, '第 2 个标签的终端得到焦点');
  await press('Tab', ['ctrl']);
  await until(`${CTX}.active === ${JSON.stringify(tabs[2])}`, '⌃Tab → 第 3 个');
  ok(true, '⌃Tab：第 2 → 第 3 个标签');
  await press('Tab', ['ctrl']);
  await until(`${CTX}.active === ${JSON.stringify(tabs[0])}`, '⌃Tab 回绕到第 1 个');
  ok(true, '⌃Tab 在最后一个标签回绕到第 1 个');
  await press('Tab', ['ctrl', 'shift']);
  await until(`${CTX}.active === ${JSON.stringify(tabs[2])}`, '⌃⇧Tab 反向回绕');
  ok(true, '⌃⇧Tab：第 1 → 第 3 个标签');
  await press('[', ['meta', 'shift']);
  await until(`${CTX}.active === ${JSON.stringify(tabs[1])}`, '⌘⇧[ → 第 2 个');
  ok(true, '⌘⇧[：第 3 → 第 2 个标签');
  await press('[', ['meta', 'shift']);
  await until(`${CTX}.active === ${JSON.stringify(tabs[0])}`, '⌘⇧[ → 第 1 个');
  await until(`document.activeElement?.closest?.('.pane')?.dataset?.pane === ${JSON.stringify(bottomRight.k)}`, '回到第 1 个标签时焦点还在右下');
  ok(true, '回到拆分标签时焦点回到它记住的窗格');
  await sleep(300);
  ok(await inputLog() === before, '这些键没有一个字节写进终端程序');

  console.log('4. ⌘N 打开「新 Agent」菜单（MAC-13），⌘⇧N 仍然可用');
  await press('n', ['meta']);
  await until(`!!document.querySelector('.menu')`, '⌘N 打开新 Agent 菜单');
  ok(true, '⌘N 打开「新 Agent」菜单');
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.menu')`, '菜单关闭');
  await press('n', ['meta', 'shift']);
  await until(`!!document.querySelector('.menu')`, '⌘⇧N 打开新 Agent 菜单');
  ok(true, '⌘⇧N 打开同一个菜单');
  ok(await ev(`__loom.term && typeof __loom.term.cycleTab === 'function'`), '页面导出 cycleTab / focusPaneToward');

  console.log('5. 页面隐藏时侧栏不读终端列表，回到可见时补读一次（MAC-10/MAC-12）');
  await ev(`(() => {
    window.__termReads = 0;
    const orig = window.fetch;
    window.fetch = (u, ...a) => { const s = String(u && u.url ? u.url : u).replace(location.origin, ''); if (s === '/api/terminals' || s.startsWith('/api/terminals?')) window.__termReads++; return orig(u, ...a); };
    window.__vis = 'hidden';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => window.__vis });
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => window.__vis === 'hidden' });
    document.dispatchEvent(new Event('visibilitychange'));
  })()`);
  await sleep(500);
  await ev(`(() => { window.__termReads = 0; __loom.bus.emit('terminals-changed'); })()`);
  await sleep(900);
  ok(await ev(`window.__termReads`) === 0, '隐藏时终端列表变化不触发读取');
  await ev(`(() => { window.__vis = 'visible'; document.dispatchEvent(new Event('visibilitychange')); })()`);
  await until(`window.__termReads >= 1`, '回到可见后补读', 3000);
  ok(true, '回到可见后补读一次终端列表');
  await ev(`(() => { window.__termReads = 0; window.__vis = 'hidden'; document.dispatchEvent(new Event('visibilitychange')); window.__vis = 'visible'; document.dispatchEvent(new Event('visibilitychange')); })()`);
  await sleep(900);
  ok(await ev(`window.__termReads`) === 0, '隐藏期间什么都没错过时，回到可见不多读');
  console.log('6. 帮助 › 键盘快捷键（FT8-01）：命令面板只列有快捷键的命令');
  await ev(`window.loom.command('keyboardShortcuts')`);
  await until(`!!document.querySelector('.palette li[role=option]')`, '快捷键列表');
  const rows = await ev(`[...document.querySelectorAll('.palette li[role=option]')].map((li) => ({ t: li.querySelector('.base')?.textContent, k: li.querySelector('.key kbd')?.textContent || '' }))`);
  ok(rows.length > 10 && rows.every((r) => r.k), `每一行都有快捷键（${rows.length} 行）`);
  ok(rows.some((r) => r.t === '下一个标签' && r.k === '⇧⌘]') && !rows.some((r) => r.t === '新建工作区…'), '有键的命令在，没有键的命令不在');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = '>拆分'; i.dispatchEvent(new Event('input')); })()`);
  await until(`[...document.querySelectorAll('.palette li[role=option] .base')].every((b) => /拆/.test(b.textContent)) && !!document.querySelector('.palette li[role=option]')`, '输入筛选');
  ok(await ev(`[...document.querySelectorAll('.palette li[role=option]')].every((li) => !!li.querySelector('.key kbd'))`), '筛选后仍只列有快捷键的命令');
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.palette')`, '关闭');
  ok(errors.length === 0, '无页面异常/console.error：' + errors.join(' | '));
  fs.writeFileSync(`${SHOTS}-assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} pane/tab navigation assertions; Chromium errors 0`);
} catch (e) {
  failed = e;
  console.error(e.stack);
  try { await shot('failure'); } catch { /* ignore */ }
  process.exitCode = 1;
} finally {
  try { page?.close(); } catch { /* ignore */ }
  try { await chrome?.close(); } catch { /* ignore */ }
  try { mock.kill('SIGTERM'); } catch { /* ignore */ }
  await sleep(300);
  fs.rmSync(home, { recursive: true, force: true });
}
