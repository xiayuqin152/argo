#!/usr/bin/env node
// Real Chromium + xterm terminal-link test against the synthetic mock PTY.
// It exercises the production link-actions/terminals/browser/bridge modules,
// captures the native bridge messages, and never launches or navigates a real
// system browser. Private HOME/XDG and exact process groups only.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage, killStarted, processStart } from './cdp.mjs';
import { runMarker, chromePath as installedChrome, shotsDir } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const dir = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const chromePath = installedChrome();
// Caller-owned output directory, or a unique temp dir; never a public fixed
// artifact path shared with other workers.
const shots = shotsDir(argv, fs.mkdtempSync(path.join(os.tmpdir(), 'loom-terminal-links-shots-')));
// The platform is simulated for the Mac chord test (Linux Chromium has no
// physical Cmd key); run with LOOM_TEST_PLATFORM=linux to exercise the real
// Ctrl / Shift+Ctrl route. The bridge is always a recorder, never an OS launch.
const mac = process.env.LOOM_TEST_PLATFORM !== 'linux';
const platform = mac ? 'MacIntel' : 'Linux x86_64';
const PRIMARY = mac ? 4 : 2; // CDP modifiers: Meta / Ctrl
const ALTERNATE = mac ? 12 : 10; // Meta+Shift / Ctrl+Shift
const primaryHint = mac ? '⌘+点击' : 'Ctrl+点击';
const alternateHint = mac ? '⇧⌘+点击' : 'Shift+Ctrl+点击';
const altLabel = mac ? 'Shift+Cmd' : 'Shift+Ctrl';
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-terminal-links-'));
const env = { ...runMarker(), PATH: safePath(`${home}/bin`), LANG: 'C.UTF-8', HOME: home, XDG_CONFIG_HOME: path.join(home, 'config'), XDG_CACHE_HOME: path.join(home, 'cache'), XDG_STATE_HOME: path.join(home, 'state'), XDG_DATA_HOME: path.join(home, 'data'), XDG_RUNTIME_DIR: path.join(home, 'runtime') };
fs.mkdirSync(env.XDG_RUNTIME_DIR, { recursive: true, mode: 0o700 });
fs.mkdirSync(path.join(home, 'bin'), { recursive: true, mode: 0o700 });
for (const cli of ['codex', 'claude', 'gemcc', 'altcc', 'extcli', 'traexcc', 'openvscode-server']) fs.writeFileSync(path.join(home, 'bin', cli), '#!/bin/sh\nexit 97\n', { mode: 0o700 });
const roots = seed(home);
let mock, chrome, page, mockStart;
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const checks = [];
function check(value, text) { assert.ok(value, text); checks.push(text); console.log('PASS', text); }
async function until(fn, text, timeout = 12000) {
  const deadline = Date.now() + timeout; let value;
  while (Date.now() < deadline) {
    try { value = await fn(); if (value) return value; } catch (e) { value = e.message; }
    await sleep(40);
  }
  throw new Error(`Timeout: ${text}; last=${JSON.stringify(value)}`);
}
async function stop(proc, start) {
  if (!proc) return;
  if (proc.exitCode === null) {
    const exited = new Promise((resolve) => proc.once('exit', resolve));
    killStarted(proc.pid, start, 'SIGTERM', { group: true });
    const timer = setTimeout(() => killStarted(proc.pid, start, 'SIGKILL', { group: true }), 2000);
    await exited; clearTimeout(timer);
  }
  killStarted(proc.pid, start, 'SIGKILL', { group: true });
}

try {
  mock = spawn(process.execPath, [path.join(dir, 'mock.mjs'), '--home', home, '--fast'], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
mockStart = processStart(mock.pid);
  const info = await new Promise((resolve, reject) => {
    let out = '';
    mock.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.+)/); if (m) resolve(JSON.parse(m[1])); });
    mock.stderr.on('data', (d) => process.stderr.write(d));
    mock.once('exit', (code) => reject(new Error('mock exit ' + code)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const request = async (route, body, method = body === undefined ? 'GET' : 'POST') => {
    const response = await fetch(base + route, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    if (!response.ok) throw new Error(`${route}: ${response.status} ${await response.text()}`);
    return response.json();
  };
  const workspace = await createProjectFixture(request, 'Terminal links', [roots.api]);
  chrome = await launchChrome([], env);
  if (process.env.LOOM_LINKS_DEBUG) console.log(JSON.stringify({ ownedChromePID: chrome.proc.pid, ownedChromeProfile: chrome.profile }));
  page = await connectPage(chrome.port);
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  const errors = [];
  page.on('Runtime.exceptionThrown', (event) => errors.push(event.exceptionDetails.exception?.description || event.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (event) => { if (event.type === 'warning' || event.type === 'error' || event.type === 'assert') { const text = event.args.map((a) => a.value ?? a.description).join(' '); errors.push('console.' + event.type + ': ' + text); } });
  // Simulated Mac native shell: record every production bridge message and
  // every plain-Web window.open. This does not launch any OS browser.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    Object.defineProperty(navigator, 'platform', { configurable: true, get: () => ${JSON.stringify(platform)} });
    window.__nativeMessages = [];
    window.__windowOpens = [];
    window.webkit = { messageHandlers: { loom: { postMessage: (message) => window.__nativeMessages.push({ ...message, at: performance.now() }) } } };
    window.loomNative = { hostID: 'fixture-host' };
    window.open = (...args) => { window.__windowOpens.push(args); return null; };
  })();` });
  await page.send('Page.navigate', { url: info.url });
  const ev = (js) => page.evaluate(js);
  await until(() => ev(`document.documentElement?.dataset.ready === '1' && !!window.__loom`), 'app ready');
  const ctx = 'root:' + roots.api;
  const created = await ev(`(async () => { await __loom.switchContext(${JSON.stringify(ctx)}); return __loom.term.newTerminal(); })()`);
  assert.ok(created?.id, 'terminal created');
  const termId = created.id;
  await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(termId)})`), 'terminal pane mounted');
  const termText = () => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(termId)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`);
  await until(async () => (await termText()).includes('@mock:'), 'prompt');
  await request(`/api/terminals/${termId}/input`, { data: 'links\r' });
  await until(async () => { const t = await termText(); return t.includes('BARE ') && t.includes('OSC ') && t.includes('WRAP ') && t.includes('PATH '); }, 'link fixture output');
  const inputLog = async () => (await request(`/__mock/terminals/${termId}/input-log`)).data || '';
  async function pointFor(needle, { offset = 0, occurrence = 0, fromStart = false } = {}, paneId = termId) {
    return ev(`(() => {
      const p = __loom.term.paneOf(${JSON.stringify(paneId)});
      const b = p.term.buffer.active;
      let found = -1, n = -1, last = -1;
      for (let i = 0; i < b.length; i++) {
        const line = b.getLine(i); if (!line) continue;
        const text = line.translateToString(true);
        if (!text.includes(${JSON.stringify(needle)})) continue;
        n++; last = i; if (n === ${occurrence}) { found = i; break; }
      }
      if (${occurrence} < 0) found = last;
      if (found < 0) return null;
      const text = b.getLine(found).translateToString(true);
      const col = (${fromStart} ? 0 : text.indexOf(${JSON.stringify(needle)})) + ${offset};
      const screen = p.el.querySelector('.xterm-screen').getBoundingClientRect();
      const cw = screen.width / p.term.cols, ch = screen.height / p.term.rows;
      return { x: screen.left + (col + 0.5) * cw, y: screen.top + (found - b.viewportY + 0.5) * ch, row: found, col, text, wrapped: !!b.getLine(found).isWrapped };
    })()`);
  }
  async function clickPoint(p, modifiers = 0) {
    assert.ok(p, 'link point exists');
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: p.x, y: p.y, modifiers });
    await sleep(80);
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: p.x, y: p.y, button: 'left', clickCount: 1, modifiers });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: p.x, y: p.y, button: 'left', clickCount: 1, modifiers });
    await sleep(180);
  }
  async function keyEscape() {
    await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27, nativeVirtualKeyCode: 27 });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27, nativeVirtualKeyCode: 27 });
    await sleep(100);
  }
  async function keyNamed(key, code, vk) {
    const text = key === 'Enter' ? '\r' : undefined;
    await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
    await sleep(60);
  }
  const menu = () => ev(`(() => { const m = document.querySelector('.menu'); if (!m) return null; const h = m.querySelector('.mh.url'); const r = m.getBoundingClientRect(); return { header: h && h.textContent, title: h && h.title, labels: [...m.querySelectorAll('[role^="menuitem"]')].map((b) => b.textContent), keys: [...m.querySelectorAll('[role^="menuitem"] .k')].map((e) => e.textContent), rect: { left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height }, focusInTerm: !!document.activeElement?.closest?.('.xterm') }; })()`);
  const RAW_LINK = 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F';
  // A terminal can scroll between reading the link's pixel and pressing it
  // (a shell prompt redraw after the pane resize, delayed output under load).
  // Re-point and retry until the menu names the intended link, so the test
  // asserts the product's menu target instead of a stale screen coordinate.
  async function openLinkMenuAt(needle, opts, expected, attempts = 5) {
    let m = null;
    for (let i = 0; i < attempts; i++) {
      await clickPoint(await pointFor(needle, opts));
      m = await until(menu, 'link menu', 2000).catch(() => null);
      if (m && m.header === expected) return m;
      if (m) await keyEscape();
      await sleep(120);
    }
    return m;
  }
  async function clickMenu(label) {
    const p = await ev(`(() => { const b = [...document.querySelectorAll('.menu [role^="menuitem"]')].find((x) => x.textContent.includes(${JSON.stringify(label)})); if (!b) return null; const r = b.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
    assert.ok(p, `menu item ${label}`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: p.x, y: p.y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: p.x, y: p.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: p.x, y: p.y, button: 'left', clickCount: 1 });
    await sleep(150);
  }
  const counts = () => ev(`({ external: window.__nativeMessages.filter((m) => m.type === 'openExternal').length, browserOpen: window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'open').length, windowOpens: window.__windowOpens.length, browserPanes: __loom.browser._debug.panes.size })`);

  console.log('1. Bare URL plain primary click only opens the compact menu');
  const before = await counts();
  const inputBefore = (await inputLog()).length;
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  let m = await until(menu, 'bare-link menu');
  check(m.labels.some((x) => x.includes('Argo 浏览器')) && m.labels.some((x) => x.includes('系统浏览器')) && m.labels.some((x) => x.includes('复制链接')), 'bare URL menu has Argo/system/copy rows');
  check(m.header === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F' && m.title === m.header, 'menu shows raw URL as text and full title');
  check(JSON.stringify(await counts()) === JSON.stringify(before), 'plain primary click opens no browser and posts nothing');
  check((await inputLog()).length === inputBefore, 'plain link click sends no PTY input');
  await keyEscape();
  check(!(await menu()), 'Escape closes the menu');
  check(await ev(`!!document.activeElement?.closest?.('.xterm')`), 'Escape restores terminal focus');

  console.log('2. Same URL/position in a different pane is a new gesture');
  const pane2 = await ev(`__loom.term.newTerminal()`);
  assert.ok(pane2?.id, 'second terminal created');
  await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(pane2.id)})?.el.querySelector('.xterm-screen') && __loom.term.paneOf(${JSON.stringify(pane2.id)})?.el.offsetParent !== null`), 'second terminal visible and xterm mounted');
  await request(`/api/terminals/${pane2.id}/input`, { data: 'links\r' });
  await until(async () => { const t = await ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(pane2.id)}); const b = p.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + String.fromCharCode(10); return s; })()`); return t.includes('BARE '); }, 'second pane link output');
  await clickPoint(await pointFor('BARE https', { offset: 5 }, pane2.id));
  check(!!(await until(menu, 'second pane menu')), 'second pane opens its own menu');
  await keyEscape();
  await ev(`__loom.term.focusTerminal(${JSON.stringify(termId)})`);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)})?.el.offsetParent !== null`), 'first terminal visible again');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  check(!!(await until(menu, 'first pane menu after second pane')), 'same URL/position in another pane is not swallowed');
  await keyEscape();

  console.log('2b. Focus ownership follows the user, not a delayed terminal restore');
  await ev(`(() => {
    const input = document.createElement('input');
    input.id = 'focus-fixture-input'; input.placeholder = 'focus fixture';
    input.style.cssText = 'position:fixed;left:900px;top:180px;width:180px;height:30px;z-index:1200';
    const frame = document.createElement('iframe');
    frame.id = 'focus-fixture-frame';
    frame.style.cssText = 'position:fixed;left:900px;top:260px;width:180px;height:90px;z-index:1200;border:1px solid #888';
    document.body.append(input, frame);
  })()`);
  // Real CDP click into an outside input, then type; the old terminal must
  // not steal focus after the click/typing.
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'menu before outside input');
  const inputPoint = await ev(`(() => { const r = document.getElementById('focus-fixture-input').getBoundingClientRect(); return { x: r.left + 20, y: r.top + 15 }; })()`);
  await clickPoint(inputPoint);
  await page.send('Input.insertText', { text: 'focus-kept' });
  await sleep(120);
  check(await ev(`document.activeElement?.id === 'focus-fixture-input' && document.getElementById('focus-fixture-input').value === 'focus-kept'`), 'outside input keeps focus and typed text');
  check(!(await menu()), 'outside input closes the menu');
  // Real tab + terminal click: selecting another pane must keep that pane's
  // terminal focus after the old menu restore timer would have fired.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(termId)})`);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)})?.el.offsetParent !== null`), 'pane1 visible for focus switch');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'menu before pane switch');
  const tabPoint = await ev(`(() => { const el = document.querySelector('.tab[data-tab="tab-${pane2.id}"]'); if (!el) return null; const r = el.getBoundingClientRect(); return { x: r.left + Math.min(r.width / 2, 30), y: r.top + r.height / 2 }; })()`);
  assert.ok(tabPoint, 'second pane tab');
  await clickPoint(tabPoint);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(pane2.id)})?.el.offsetParent !== null`), 'pane2 active after tab click');
  const p2Screen = await ev(`(() => { const p=__loom.term.paneOf(${JSON.stringify(pane2.id)}); const r=p.el.querySelector('.xterm-screen').getBoundingClientRect(); return { x: r.left + 8, y: r.top + 8 }; })()`);
  await clickPoint(p2Screen);
  await sleep(120);
  check(await ev(`document.activeElement?.closest?.('.pane')?.dataset.term === ${JSON.stringify(pane2.id)}`), 'another pane keeps its own terminal focus');
  // VS Code/iframe-like focus: a real iframe click must survive the close.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(termId)})`);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)})?.el.offsetParent !== null`), 'pane1 visible for iframe test');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'menu before iframe');
  const framePoint = await ev(`(() => { const r = document.getElementById('focus-fixture-frame').getBoundingClientRect(); return { x: r.left + 20, y: r.top + 20 }; })()`);
  await clickPoint(framePoint);
  await sleep(120);
  check(await ev(`document.activeElement?.id === 'focus-fixture-frame'`), 'iframe keeps focus after outside close');
  // Window blur while the menu is open must not pull focus back.
  await ev(`__loom.term.focusTerminal(${JSON.stringify(termId)})`);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)})?.el.offsetParent !== null`), 'pane1 visible for blur');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'menu before blur');
  await ev(`document.getElementById('focus-fixture-input').focus(); window.dispatchEvent(new Event('blur'));`);
  await sleep(120);
  check(await ev(`document.activeElement?.id === 'focus-fixture-input'`), 'window blur keeps the user focus');
  // Opening a second link menu must keep the new menu's focus. Use a link
  // below the first menu so the click is not intercepted by the open overlay.
  await clickPoint(await pointFor('长标签', { fromStart: true, occurrence: -1 }));
  await until(menu, 'first menu before second menu');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  m = await until(menu, 'second menu');
  check(m.title === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', 'second menu opens with its own target');
  check(await ev(`document.activeElement?.closest?.('.menu') === document.querySelector('.menu')`), 'second menu keeps its keyboard focus');
  await keyEscape();
  await ev(`document.getElementById('focus-fixture-input')?.remove(); document.getElementById('focus-fixture-frame')?.remove();`);

  console.log('3. Menu system row posts the production bridge message with the raw URL');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'bare-link menu again');
  await clickMenu('系统浏览器');
  const external = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > before.external && xs; }, 'openExternal bridge message');
  check(external.at(-1).url === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', 'system row posts the exact raw URL');
  check(!(await ev(`window.__windowOpens.length`)), 'native system row never calls window.open');
  check((await ev(`__loom.browser._debug.panes.size`)) === before.browserPanes, 'system row creates no embedded Argo tab');
  check(await ev(`location.href.startsWith(${JSON.stringify(base)})`), 'system row never navigates the user page');
  check((await counts()).browserOpen === before.browserOpen, 'system row sends no Argo browser open');

  console.log('4. Keyboard menu navigation activates the same system row');
  const keyboardBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'keyboard menu');
  await keyNamed('ArrowDown', 'ArrowDown', 40);
  await keyNamed('ArrowDown', 'ArrowDown', 40);
  await keyNamed('Enter', 'Enter', 13);
  const keyboardOpen = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > keyboardBefore.external && xs; }, 'keyboard system open');
  check(keyboardOpen.at(-1).url === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', 'keyboard activates the system row with the raw URL');
  check(!(await menu()), 'keyboard activation closes the menu');

  console.log('5. OSC 8 uses the hidden destination, not the visible Chinese label');
  await clickPoint(await pointFor('中文链接'));
  m = await until(menu, 'OSC menu');
  check(m.header === 'https://example.test/osc%2Ftarget?q=%2F#z', 'OSC menu target is the OSC 8 URI, not 中文链接');
  await keyEscape();
  const unsafeBefore = await counts();
  await clickPoint(await pointFor('坏链接'));
  await sleep(100);
  check(!(await menu()), 'unsafe OSC 8 javascript: label opens no menu');
  check(JSON.stringify(await counts()) === JSON.stringify(unsafeBefore), 'unsafe OSC 8 javascript: opens nothing');

  console.log('5b. Uppercase bare HTTP URL uses the same raw recognition');
  await clickPoint(await pointFor('UPBARE ', { offset: 7 }));
  m = await until(menu, 'uppercase bare menu');
  check(m.header === 'HTTP://Example.TEST/Bare%2F?x=%2F#F', 'uppercase bare URL target preserves case/query/fragment');
  await keyEscape();

  console.log('6. Wrapped OSC 8 link is usable from its continuation row');
  const wrapped = await pointFor('长标签', { fromStart: true, occurrence: 1 });
  check(wrapped && wrapped.wrapped, 'wrapped continuation row found');
  await clickPoint(wrapped);
  m = await until(menu, 'wrapped OSC menu');
  check(m.header === 'https://example.test/wrap?x=%2F&y=%25', 'wrapped-row OSC target is the original URI');
  await keyEscape();

  console.log('7. Long target truncates visually but keeps the full title');
  await clickPoint(await pointFor('LONG ', { offset: 5 }));
  m = await until(menu, 'long URL menu');
  const longUrl = 'https://example.test/' + 'seg%2F'.repeat(14) + '?q=%2F#f%2F';
  check(m.title === longUrl && m.header !== longUrl && m.header.includes('…'), 'long URL is truncated with full title');

  console.log('8. Copy entry copies exact characters and restores terminal focus');
  await ev(`Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (s) => { window.__copied = s; } } })`);
  const copyBefore = await counts();
  await clickMenu('复制链接');
  check(await until(() => ev(`window.__copied === ${JSON.stringify(longUrl)}`), 'clipboard exact'), 'copy writes the exact raw URL');
  check(!(await menu()), 'copy closes the menu');
  check(await ev(`!!document.activeElement?.closest?.('.xterm')`), 'copy restores terminal focus');
  check(JSON.stringify(await counts()) === JSON.stringify(copyBefore), 'copy never opens a browser');

  console.log('9. Escape/outside close and modifier routing');
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'menu for outside click');
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: 4, y: 400, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: 4, y: 400, button: 'left', clickCount: 1 });
  await sleep(120);
  check(!(await menu()), 'outside click closes the menu');
  // A blank, non-focusable target has no user focus to preserve; the real
  // input/pane/iframe tests above own the focus-ownership regression.
  check(!(await ev(`!!document.activeElement?.closest?.('.menu')`)), 'outside close leaves no menu focus');
  const immediateBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  await until(menu, 'menu before immediate modifier click');
  await clickPoint(await pointFor('BARE https', { offset: 5 }), ALTERNATE);
  const immediate = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > immediateBefore.external && xs; }, 'immediate modifier after plain click');
  check(immediate.at(-1).url === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', 'immediate modifier click runs independently of the plain menu');
  check(!(await menu()), 'immediate modifier click closes the plain menu');
  const sysBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5 }), ALTERNATE); // primary browser chord + Shift
  const sys = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > sysBefore.external && xs; }, `${altLabel} system open`);
  check(sys.at(-1).url === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', `${altLabel} opens the system browser target`);
  check((await counts()).external === sysBefore.external + 1, `${altLabel} opens exactly once`);

  console.log('10. Swap reorders the menu and swaps direct modifier routing');
  await ev(`__loom.app.settings.browserLinkSwap = true`);
  await clickPoint(await pointFor('BARE https', { offset: 5 }));
  m = await until(menu, 'swapped menu');
  check(m.labels.slice(1).some((x, i, a) => x.includes('系统浏览器') && a[i + 1]?.includes('Argo 浏览器')), 'swap puts system browser first');
  check(m.keys[0] === primaryHint && m.keys[1] === alternateHint, 'swap keeps chord hints attached to menu position');
  const swapMenuBefore = await counts();
  await clickMenu('系统浏览器');
  const swapMenuOpen = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > swapMenuBefore.external && xs; }, 'swap menu system open');
  check(swapMenuOpen.at(-1).url === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', 'swap does not affect the system menu row');
  check((await counts()).browserOpen === swapMenuBefore.browserOpen, 'swap system menu row never opens Argo');
  const swapBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5 }), PRIMARY); // primary chord
  const swappedExternal = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > swapBefore.external && xs; }, `swap ${mac ? 'Cmd' : 'Ctrl'} system open`);
  check(swappedExternal.at(-1).url === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', `swap makes bare ${mac ? 'Cmd' : 'Ctrl'} open system browser`);
  check((await counts()).browserOpen === swapBefore.browserOpen, `swap primary chord does not open Argo`);
  const argoBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5 }), ALTERNATE); // primary browser chord + Shift
  await until(() => ev(`window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'open').length > ${argoBefore.browserOpen}`), `swap ${altLabel} Argo open`);
  check((await ev(`window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'open').at(-1).url`)) === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', `swap ${altLabel} opens Argo with the raw URL`);
  await ev(`__loom.app.settings.browserLinkSwap = false`);

  console.log('11. Menu Argo row opens an embedded pane, only on demand');
  // The current layout may have gained a browser pane from the previous direct
  // action; close it so the menu row is tested as a fresh action.
  await ev(`Promise.all([...__loom.browser._debug.panes.values()].map(p => __loom.term.closePane(p.key, { keepBrowser: true })))`);
  await sleep(120);
  const argoMenuBefore = await counts();
  const m11 = await openLinkMenuAt('BARE https', { offset: 5 }, RAW_LINK);
  check(m11?.header === RAW_LINK, 'menu Argo row targets the raw URL');
  await clickMenu('Argo 浏览器');
  await until(() => ev(`window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'open').length > ${argoMenuBefore.browserOpen}`), 'menu Argo open');
  check((await ev(`window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'open').at(-1).url`)) === RAW_LINK, 'menu Argo sends the raw URL');
  check((await counts()).external === argoMenuBefore.external, 'menu Argo never uses the system bridge');
  check((await ev(`__loom.browser._debug.panes.size`)) > argoMenuBefore.browserPanes, 'menu Argo creates the embedded pane');
  // Return the terminal to full geometry before coordinate-based path/drag
  // checks; the browser split and focus fixtures above intentionally resized it.
  await ev(`Promise.all([...__loom.browser._debug.panes.values()].map(p => __loom.term.closePane(p.key, { keepBrowser: true })))`);
  await ev(`__loom.term.refitAll()`);
  await sleep(120);

  console.log('12. Path links and drag selection remain terminal-owned');
  const pathBefore = await counts();
  await clickPoint(await pointFor('PATH ', { offset: 5 }));
  // FT3-02: a plain click on a path opens the file menu (e2e-file-links
  // covers its rows), never the URL menu or a browser action.
  const pathMenu = await until(async () => { const m = await menu(); return m && { ...m, label: await ev(`document.querySelector('.menu')?.getAttribute('aria-label')`) }; }, 'path link file menu');
  check(pathMenu.label === '文件操作' && pathMenu.header === null, 'path link plain click opens the file menu, not the URL menu');
  check(JSON.stringify(await counts()) === JSON.stringify(pathBefore), 'path link plain click opens nothing');
  await keyEscape();
  await until(async () => !(await menu()), 'file menu closes on Escape');
  const bare = await pointFor('BARE https', { offset: 5 });
  await ev(`__loom.term.paneOf(${JSON.stringify(termId)}).term.clearSelection()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: bare.x, y: bare.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: bare.x, y: bare.y, button: 'left', clickCount: 1, buttons: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: bare.x + 200, y: bare.y, button: 'left', buttons: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: bare.x + 200, y: bare.y, button: 'left', clickCount: 1, buttons: 0 });
  await sleep(150);
  check(!(await menu()), 'drag selection does not open the link menu');
  const selection = await ev(`__loom.term.paneOf(${JSON.stringify(termId)}).term.getSelection()`);
  check(selection.length > 0, 'drag still selects terminal text');
  check(JSON.stringify(await counts()) === JSON.stringify(pathBefore), 'drag sends no browser action');

  console.log('13. Shift-only, Alt and non-primary clicks stay terminal-owned');
  for (const [label, modifiers, button] of [['Shift-only', 8, 'left'], ['Alt', 1, 'left'], ['right button', 0, 'right']]) {
    const inertBefore = await counts();
    const inertInput = (await inputLog()).length;
    const p = await pointFor('BARE https', { offset: 5 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: p.x, y: p.y, modifiers });
    await sleep(60);
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: p.x, y: p.y, button, clickCount: 1, modifiers });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: p.x, y: p.y, button, clickCount: 1, modifiers });
    await sleep(150);
    // A right click opens the ordinary terminal menu (copy/split/close), never
    // the link menu; the other modifiers open nothing.
    const m = await menu();
    check(label === 'right button' ? !!m && !m.header && m.labels.includes('复制全部输出') : !m, `${label} click opens no link menu`);
    if (m) { await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 }); await until(async () => !(await menu()), 'terminal menu closed'); }
    check(JSON.stringify(await counts()) === JSON.stringify(inertBefore), `${label} click opens no browser`);
    if (label === 'Shift-only') check((await inputLog()).length === inertInput, 'Shift-only click sends no PTY input');
  }

  console.log('14. Narrow viewport clamps the menu and screenshot');
  await ev(`Promise.all([...__loom.browser._debug.panes.values()].map(p => __loom.term.closePane(p.key, { keepBrowser: true })))`);
  await sleep(120);
  await page.send('Emulation.setDeviceMetricsOverride', { width: 480, height: 800, deviceScaleFactor: 1, mobile: false });
  await sleep(120);
  await request(`/api/terminals/${termId}/input`, { data: 'links\r' });
  await until(async () => (await termText()).split('BARE ').length >= 3, 'fixture output after narrow resize');
  const narrowPoint = await pointFor('BARE https', { offset: 5, occurrence: -1 });
  await clickPoint(narrowPoint);
  m = await until(menu, 'narrow menu');
  check(m.rect.left >= 3 && m.rect.right <= 480 - 5, 'narrow menu is clamped to the viewport');
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(shots, 'terminal-link-menu-narrow.png'), Buffer.from(shot.data, 'base64'));
  await keyEscape();
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(120);

  console.log('15. Alternate-screen links work; SGR and classic mouse reports stay terminal-owned');
  const enterAlt = (mouse, sgr = true) => ev(`(() => {
    const E = String.fromCharCode(27), ST = E + String.fromCharCode(92), NL = String.fromCharCode(13, 10);
    const p = __loom.term.paneOf(${JSON.stringify(termId)});
    p.term.write(E + '[?1049h' + E + '[H' + E + '[2J'
      + 'TUI-BARE https://example.test/tui?q=%2F' + NL
      + 'TUI-TEXT plain tui text' + NL
      + 'TUI-OSC ' + E + ']8;;https://example.test/tui%2Fosc?q=%2F#f' + ST + '中文TUI' + E + ']8;;' + ST + NL
      + (${mouse} ? E + '[?1000h' : '')
      + (${mouse} && ${sgr} ? E + '[?1006h' : ''));
  })()`);
  const exitAlt = (sgr = true) => ev(`(() => {
    const E = String.fromCharCode(27);
    __loom.term.paneOf(${JSON.stringify(termId)}).term.write(E + '[?1000l' + (${sgr} ? E + '[?1006l' : '') + E + '[?1049l');
  })()`);
  // Record what actually leaves the pane: a dropped mouse report must not
  // leave the origin marker set for the following automatic DA/DSR reply.
  await ev(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(termId)});
    window.__sent = [];
    window.__claims = 0;
    const send = p.sendInput.bind(p);
    p.sendInput = (bytes, user) => { window.__sent.push({ user, text: new TextDecoder().decode(bytes) }); return send(bytes, user); };
    const claim = p.claimOnActivity.bind(p);
    p.claimOnActivity = () => { window.__claims++; return claim(); };
  })()`);
  await enterAlt(false);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)}).term.buffer.active.type === 'alternate'`), 'alternate screen active');
  const altInput = (await inputLog()).length;
  await clickPoint(await pointFor('TUI-BARE ', { offset: 9, occurrence: -1 }));
  m = await until(menu, 'alternate bare menu');
  check(m.header === 'https://example.test/tui?q=%2F', 'alternate screen (no mouse tracking) still opens the menu');
  await keyEscape();
  const altExtBefore = await counts();
  await clickPoint(await pointFor('中文TUI'), ALTERNATE);
  const altExt = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > altExtBefore.external && xs; }, 'alternate OSC system open');
  check(altExt.at(-1).url === 'https://example.test/tui%2Fosc?q=%2F#f', 'alternate Shift+modifier uses the hidden OSC target');
  check((await inputLog()).length === altInput, 'alternate non-mouse link click sends no PTY input');

  await enterAlt(true, true);
  await sleep(80);
  const sgrInput = (await inputLog()).length;
  await ev(`window.__sent = []; window.__claims = 0;`);
  await clickPoint(await pointFor('TUI-BARE ', { offset: 9, occurrence: -1 }));
  m = await until(menu, 'SGR link menu');
  check(m.header === 'https://example.test/tui?q=%2F', 'SGR mouse-reporting TUI link opens the menu');
  check((await inputLog()).length === sgrInput, 'SGR mouse link click sends no PTY bytes');
  await keyEscape();
  await ev(`(() => { const E=String.fromCharCode(27); __loom.term.paneOf(${JSON.stringify(termId)}).term.write(E+'[c'); })()`);
  const sgrReply = await until(() => ev(`window.__sent.find((x) => x.text.includes('[?'))`), 'automatic DA reply');
  check(sgrReply.user === false, 'automatic DA reply after dropped SGR report is not marked human');
  check((await ev('window.__claims')) === 0, 'dropped SGR report does not claim terminal activity');
  const sgrNoLeakBase = (await inputLog()).length;
  const sgrExtBefore = await counts();
  await clickPoint(await pointFor('中文TUI'), ALTERNATE);
  const sgrExt = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > sgrExtBefore.external && xs; }, 'SGR OSC system open');
  check(sgrExt.at(-1).url === 'https://example.test/tui%2Fosc?q=%2F#f', 'SGR mouse Shift+modifier uses the hidden OSC target');
  check((await inputLog()).length === sgrNoLeakBase, 'SGR mouse Shift+modifier link sends no PTY bytes');
  await clickPoint(await pointFor('TUI-TEXT', { occurrence: -1 }));
  const sgrBytes = await until(async () => { const d = await inputLog(); return d.length > sgrNoLeakBase && d; }, 'SGR non-link mouse report');
  check(/^(?:\x1b\[<\d+;\d+;\d+[Mm])+$/.test(sgrBytes.slice(sgrNoLeakBase)), 'SGR non-link click forwards complete SGR mouse bytes to the PTY');
  await exitAlt(true);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)}).term.buffer.active.type !== 'alternate'`), 'normal screen restored after SGR');

  await enterAlt(true, false);
  await sleep(80);
  const classicInput = (await inputLog()).length;
  await ev(`window.__sent = []; window.__claims = 0;`);
  await clickPoint(await pointFor('TUI-BARE ', { offset: 9, occurrence: -1 }));
  m = await until(menu, 'classic mouse link menu');
  check(m.header === 'https://example.test/tui?q=%2F', 'classic mouse-reporting TUI link opens the menu');
  check((await inputLog()).length === classicInput, 'classic (DEFAULT/onBinary) mouse link click sends no PTY bytes');
  await keyEscape();
  await ev(`(() => { const E=String.fromCharCode(27); __loom.term.paneOf(${JSON.stringify(termId)}).term.write(E+'[c'); })()`);
  const classicReply = await until(() => ev(`window.__sent.find((x) => x.text.includes('[?'))`), 'automatic DA reply after classic');
  check(classicReply.user === false, 'automatic DA reply after dropped classic report is not marked human');
  const classicNoLeakBase = (await inputLog()).length;
  const classicExtBefore = await counts();
  await clickPoint(await pointFor('中文TUI'), ALTERNATE);
  const classicExt = await until(async () => { const xs = await ev(`window.__nativeMessages.filter((m) => m.type === 'openExternal')`); return xs.length > classicExtBefore.external && xs; }, 'classic OSC system open');
  check(classicExt.at(-1).url === 'https://example.test/tui%2Fosc?q=%2F#f', 'classic mouse Shift+modifier uses the hidden OSC target');
  check((await inputLog()).length === classicNoLeakBase, 'classic mouse Shift+modifier link sends no PTY bytes');
  await clickPoint(await pointFor('TUI-TEXT', { occurrence: -1 }));
  const classicBytes = await until(async () => { const d = await inputLog(); return d.length > classicNoLeakBase && d; }, 'classic non-link mouse report');
  check(/^(?:\x1b\[M[\s\S]{3})+$/.test(classicBytes.slice(classicNoLeakBase)), 'classic non-link click forwards complete classic binary mouse bytes to the PTY');
  await exitAlt(false);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)}).term.buffer.active.type !== 'alternate'`), 'normal screen restored after classic');

  console.log('16. Plain Web uses accurate new-tab semantics and one http(s) validator');
  await ev(`delete window.webkit; __loom.app.settings.browserLinkSwap = false;`);
  await sleep(80);
  await request(`/api/terminals/${termId}/input`, { data: 'links\r' });
  await until(async () => (await termText()).includes('BARE '), 'normal link output after TUI');
  const webBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5, occurrence: -1 }));
  m = await until(menu, 'plain Web menu');
  check(m.labels.some((x) => x.includes('在新标签页打开')), 'plain Web menu says new tab, not system browser');
  check(!m.labels.some((x) => x.includes('系统浏览器')), 'plain Web menu does not claim a system browser');
  check(!m.labels.some((x) => x.includes('Argo 浏览器')), 'plain Web menu never offers Argo');
  await clickMenu('在新标签页打开');
  await until(() => ev(`window.__windowOpens.length > ${webBefore.windowOpens}`), 'plain Web window.open');
  const opened = await ev(`window.__windowOpens.at(-1)`);
  check(opened[0] === 'https://example.test/a%20b?x=%2F%25&y=1#frag%2F', 'plain Web opens the exact URL in a new tab');
  check((await counts()).browserOpen === webBefore.browserOpen, 'plain Web menu never opens an embedded tab');
  check((await counts()).external === webBefore.external, 'plain Web does not post a native system-browser message');
  check(await ev(`!document.querySelector('.bw-canvas, .bw-view iframe')`), 'plain Web has no server pixel/iframe fallback');
  await clickPoint(await pointFor('大写目标', { occurrence: -1 }));
  m = await until(menu, 'uppercase OSC menu');
  check(m.header === 'HTTP://Example.TEST/UP%2F?x=%2F#F', 'uppercase HTTP OSC target is preserved');
  await clickMenu('在新标签页打开');
  const upper = await ev(`window.__windowOpens.at(-1)`);
  check(upper[0] === 'HTTP://Example.TEST/UP%2F?x=%2F#F', 'plain Web bridge accepts uppercase HTTP and preserves bytes');

  console.log('17. Path links still use the editor route, not a URL action');
  await ev(`(async()=>{ const { bus } = await import('/js/util.js'); window.__pathOpens = []; bus.on('file-selected', (e) => window.__pathOpens.push(e)); })()`);
  const pathCount = await counts();
  await clickPoint(await pointFor('PATH ', { offset: 5, occurrence: -1 }), PRIMARY);
  const pathOpen = await until(() => ev('window.__pathOpens.at(-1)'), 'path file tab open');
  check(pathOpen.path.endsWith('/cmd/server/main.go') && pathOpen.line === 1, 'Cmd/Ctrl path click opens the Argo file tab at the source path and line');
  check(!(await menu()), 'path modifier click opens no URL menu');
  check(JSON.stringify(await counts()) === JSON.stringify(pathCount), 'path modifier click sends no browser action');
  check(await ev(`__loom.term.allPanes().some((p) => p.kind === 'file' && p.current.endsWith('/cmd/server/main.go') && p.activeDocument?.targetLine === 1)`), 'the path has its own Argo file pane');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(termId)})`);
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)})?.el.offsetParent !== null`), 'return to the terminal for the next link cases');

  console.log('18. One DOM event is one gesture, not a URL/position key');
  const sameEventBefore = await counts();
  const sameEvent = await ev(`(async () => {
    const { handleTerminalLink } = await import('/js/link-actions.js');
    const event = { button: 0, metaKey: ${mac}, ctrlKey: ${!mac}, shiftKey: false, altKey: false, clientX: 7, clientY: 9, preventDefault() {}, stopPropagation() {} };
    return [
      handleTerminalLink('https://example.test/same-event?x=%2F#f', event, { native: true, mac: ${mac}, swap: true, ctx: __loom.app.ui.ctx }),
      handleTerminalLink('https://example.test/same-event?x=%2F#f', event, { native: true, mac: ${mac}, swap: true, ctx: __loom.app.ui.ctx })
    ];
  })()`);
  check(sameEvent[0] === true && sameEvent[1] === true, 'both callbacks for the same DOM event are consumed');
  const sameEventOpen = await until(async () => { const xs = await ev(`window.__windowOpens`); return xs.length > sameEventBefore.windowOpens && xs; }, 'same-event single action');
  check((await counts()).windowOpens === sameEventBefore.windowOpens + 1, 'same DOM event opens exactly once');
  check(sameEventOpen.at(-1)[0] === 'https://example.test/same-event?x=%2F#f', 'same-event action preserves the raw URL');

  console.log('19. FT66-04: on another machine, localhost asks first and paths say they are local');
  // The mock refuses a malformed remote, as loomd never sends one.
  const bad = await fetch(`${base}/__mock/terminals/${termId}/foreground`, { method: 'POST', headers: auth, body: JSON.stringify({ process: '', remote: { via: 'telnet', host: 'x' } }) });
  check(bad.status === 400, 'mock rejects a remote without a known via');
  await request(`/api/terminals/${termId}/input`, { data: 'echo LOCAL http://localhost:8080/x\r' });
  await until(async () => (await termText()).includes('LOCAL http://localhost:8080/x'), 'localhost line');
  const setRemote = async (remote) => {
    await request(`/__mock/terminals/${termId}/foreground`, { process: '', remote });
    await ev(`__loom.term.paneOf(${JSON.stringify(termId)}).refreshCwd()`);
    await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(termId)}).remote() === ${!!remote}`), 'pane remote state');
  };
  await setRemote({ via: 'ssh', host: 'ppe-1', target: 'deploy@ppe-1' });
  // Leave and re-enter: xterm only reports a hover on a move onto the link.
  // The leave goes off the terminal: a code peek opened by an earlier path
  // hover sits below its line and stays while the pointer is on it, covering
  // the newest lines.
  const hoverTitle = async (needle, offset) => {
    for (let i = 0; i < 5; i++) {
      const p = await pointFor(needle, { offset, occurrence: -1 });
      await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 2, y: 2 });
      await until(() => ev(`!document.querySelector('.code-peek')`), 'peek gone', 2000);
      await sleep(120);
      await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: p.x, y: p.y });
      const t = await until(() => ev(`__loom.term.paneOf(${JSON.stringify(termId)}).host.title || null`), 'hover title ' + needle, 1500).catch(() => null);
      if (t) return t;
    }
    const p = await pointFor(needle, { offset, occurrence: -1 });
    console.log('hover failed: point', JSON.stringify(p), 'remote', await ev(`JSON.stringify(__loom.term.paneOf(${JSON.stringify(termId)}).info.remote)`), 'hovered', await ev(`document.querySelectorAll('.xterm-cursor-pointer, .xterm-underline-5').length`), 'under the point', await ev(`document.elementFromPoint(${p.x}, ${p.y})?.className`));
    throw new Error('no hover title for ' + needle);
  };
  check((await hoverTitle('LOCAL http', 6)).startsWith('这是 ppe-1 上的地址；'), 'remote pane: localhost hover names the remote host');
  check((await hoverTitle('LOCAL http', 6)).startsWith('这是 ppe-1 上的地址；'), 'returning to the same terminal cell restores its link hint');
  check((await hoverTitle('PATH ', 5)).startsWith('这是 ppe-1 上的路径；'), 'remote pane: path hover says it opens the local same-named file');
  await sleep(1200);
  check(!(await ev(`!!document.querySelector('.code-peek')`)), 'remote pane: no peek of the local file');
  const remoteBefore = await counts();
  await clickPoint(await pointFor('LOCAL http', { offset: 6, occurrence: -1 }), PRIMARY);
  m = await until(menu, 'remote localhost menu');
  check(m.header === 'ppe-1 上的地址：http://localhost:8080/x' && JSON.stringify(m.labels) === JSON.stringify(['复制链接', '仍在远程打开']), `remote pane: ${primaryHint} on localhost asks first: ${JSON.stringify(m)}`);
  check(JSON.stringify(await counts()) === JSON.stringify(remoteBefore), 'remote pane: nothing opened before the choice');
  await clickMenu('仍在远程打开');
  await until(async () => JSON.stringify(await counts()) !== JSON.stringify(remoteBefore), 'still-open action');
  check(true, '「仍在远程打开」 runs the usual destination');
  // A non-loopback URL in the same remote pane keeps its direct route.
  const directBefore = await counts();
  await clickPoint(await pointFor('BARE https', { offset: 5, occurrence: -1 }), PRIMARY);
  await until(async () => JSON.stringify(await counts()) !== JSON.stringify(directBefore), 'remote pane non-loopback direct');
  check(!(await menu()), 'remote pane: a public URL opens directly, no question');
  // Back on this machine: the path peek and the direct localhost route return.
  await setRemote(null);
  const lp = await pointFor('PATH ', { offset: 5, occurrence: -1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: lp.x + 300, y: lp.y + 200 });
  await sleep(200);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: lp.x, y: lp.y });
  await until(() => ev(`!!document.querySelector('.code-peek')`), 'local path peek', 5000);
  check(true, 'local pane: the path peek is back');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: lp.x + 300, y: lp.y + 200 });
  await keyEscape();
  await until(() => ev(`!document.querySelector('.code-peek')`), 'peek closed', 5000);
  const localBefore = await counts();
  await clickPoint(await pointFor('LOCAL http', { offset: 6, occurrence: -1 }), PRIMARY);
  await until(async () => JSON.stringify(await counts()) !== JSON.stringify(localBefore), 'local localhost direct');
  check(!(await menu()), 'local pane: localhost opens directly as before');

  // After the remote steps: this one ends with a cleared screen.
  console.log('20. Link hints (EX1-08): ⌘⇧U labels the visible links, a letter clicks, ⇧ copies, Esc leaves');
  // This checks single-letter hints, so show only this bounded fixture.
  // Previous link scenarios leave repeated sets in the visible buffer.
  await ev(`__loom.term.paneOf(${JSON.stringify(termId)}).term.clear()`);
  const fixtures = (await termText()).split('PATH ').length;
  await request(`/api/terminals/${termId}/input`, { data: 'links\r' });
  await until(async () => (await termText()).split('PATH ').length > fixtures, 'fresh fixture at the bottom');
  await sleep(200);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(termId)})`);
  await until(() => ev(`!!document.activeElement?.closest?.('.xterm')`), 'terminal focused for hints');
  const letter = async (ch, modifiers = 0) => {
    const key = modifiers & 8 ? ch.toUpperCase() : ch;
    const vk = ch.toUpperCase().charCodeAt(0);
    const text = modifiers & ~8 ? undefined : key;
    await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key, code: 'Key' + ch.toUpperCase(), windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, text, modifiers });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key, code: 'Key' + ch.toUpperCase(), windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
    await sleep(60);
  };
  const HINTS_CHORD = mac ? 12 : 10; // ⇧⌘ / Ctrl+Shift
  // label → {title, left, top} of every hint drawn, plus the pane's visible rows.
  const hintsShown = () => ev(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(termId)});
    if (!p.el.querySelector('.term-hints')) return null;
    const out = {};
    for (const el of p.el.querySelectorAll('.xterm-decoration.term-hint')) { const r = el.getBoundingClientRect(); out[el.dataset.hint] = { title: el.title, left: r.left, top: r.top, dim: el.classList.contains('dim') }; }
    return out;
  })()`);
  const openHints = async () => {
    await letter('u', HINTS_CHORD);
    return until(async () => { const x = await hintsShown(); return x && Object.keys(x).length && x; }, 'hints drawn');
  };
  const visibleRows = (needle) => ev(`(() => {
    const p = __loom.term.paneOf(${JSON.stringify(termId)}); const b = p.term.buffer.active; let n = 0;
    for (let i = b.viewportY; i < b.viewportY + p.term.rows; i++) if (b.getLine(i)?.translateToString(true).includes(${JSON.stringify(needle)})) n++;
    return n;
  })()`);
  const cell = () => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(termId)}); const r = p.el.querySelector('.xterm-screen').getBoundingClientRect(); return { w: r.width / p.term.cols, h: r.height / p.term.rows }; })()`);
  const near = (hint, pt, c) => Math.abs(hint.left - (pt.x - c.w / 2)) < c.w / 2 && Math.abs(hint.top - (pt.y - c.h / 2)) < c.h / 2;
  const byTitle = (shown, title) => Object.entries(shown).filter(([, v]) => v.title === title);
  const hintInput = (await inputLog()).length;
  let shown = await openHints();
  const c = await cell();
  check(await ev(`document.activeElement?.classList.contains('term-hints')`), 'hints take the keyboard off the xterm');
  check(Object.keys(shown).every((k) => /^[a-z]$/.test(k)) && Object.keys(shown).includes('a'), 'hints are single letters from a');
  check(byTitle(shown, RAW_LINK).length === await visibleRows('BARE https'), 'one hint per visible bare URL, none for the scrollback');
  check(byTitle(shown, 'https://example.test/osc%2Ftarget?q=%2F#z').length >= 1, 'OSC 8 link is hinted with its hidden destination');
  check(!Object.values(shown).some((v) => v.title.startsWith('javascript:')), 'unsafe OSC 8 target gets no hint');
  check(byTitle(shown, 'cmd/server/main.go:1').length >= 1, 'file:line path is hinted');
  const [bareKey, bareHint] = byTitle(shown, RAW_LINK).at(-1);
  check(near(bareHint, await pointFor('BARE https', { offset: 5, occurrence: -1 }), c), 'bare URL label sits on the link start');
  const [, oscHint] = byTitle(shown, 'https://example.test/osc%2Ftarget?q=%2F#z').at(-1);
  check(near(oscHint, await pointFor('中文链接', { occurrence: -1 }), c), 'OSC label sits on its first wide (CJK) cell');

  // Output arrives between showing the labels and pressing one: the label
  // rides on its text, and the letter still opens that link.
  await request(`/api/terminals/${termId}/input`, { data: 'echo moved\r' });
  await until(async () => (await termText()).includes('moved'), 'output after hints');
  await sleep(150);
  shown = await hintsShown();
  check(!!shown && near(shown[bareKey], await pointFor('BARE https', { offset: 5, occurrence: -1 }), c), 'labels follow their text when output scrolls the screen');
  const afterEcho = (await inputLog()).length;
  await letter(bareKey);
  m = await until(menu, 'hint opens the link menu');
  check(m.header === RAW_LINK && m.labels.some((x) => x.includes('在新标签页打开')), 'a hint letter does what a plain click does (link menu)');
  check(!(await hintsShown()), 'hints leave after the action');
  check((await inputLog()).length === afterEcho, 'the hint letter never reaches the PTY');
  await keyEscape();

  shown = await openHints();
  const [pathKey] = byTitle(shown, 'cmd/server/main.go:1').at(-1);
  await letter(pathKey, 8);
  check(await until(() => ev(`window.__copied === 'cmd/server/main.go:1'`), 'hint copy'), '⇧+letter copies the link text');
  check(!(await menu()) && !(await hintsShown()), '⇧+letter opens nothing and leaves');
  check(await ev(`!!document.activeElement?.closest?.('.xterm')`), 'copy gives the keyboard back to the terminal');

  // A refused clipboard (injected failure) says so; nothing is left behind.
  await ev(`navigator.clipboard.writeText = async () => { throw new Error('denied'); }`);
  shown = await openHints();
  await letter(byTitle(shown, RAW_LINK).at(-1)[0], 8);
  check(await until(() => ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('复制失败'))`), 'copy failure toast'), 'a refused copy shows an error toast');
  check(!(await hintsShown()) && !(await ev(`!!document.querySelector('.xterm-decoration.term-hint')`)), 'a failed copy leaves no labels behind');
  await ev(`navigator.clipboard.writeText = async (s) => { window.__copied = s; }`);

  await openHints();
  await keyEscape();
  check(!(await hintsShown()) && await ev(`!!document.activeElement?.closest?.('.xterm')`), 'Esc leaves and refocuses the terminal');
  await openHints();
  await keyNamed('Enter', 'Enter', 13);
  check(!(await hintsShown()), 'another key leaves the hints');
  await openHints();
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1200, height: 900, deviceScaleFactor: 1, mobile: false });
  await until(async () => !(await hintsShown()), 'resize ends hints');
  check(true, 'a resize (reflow) ends the hints');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(150);
  check((await inputLog()).length === hintInput + 'echo moved\r'.length, 'hint keys sent nothing to the PTY');
  await request(`/api/terminals/${termId}/input`, { data: 'clear\r' });
  await until(async () => !(await visibleRows('https://')), 'cleared screen');
  await letter('u', HINTS_CHORD);
  check(await until(() => ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('没有可打开的链接'))`), 'no-link toast'), 'no visible link: a toast, no hint bar (the scrollback is not read)');
  check(!(await hintsShown()), 'no hint bar without links');

  check(errors.length === 0, `no page exceptions: ${errors.join('; ')}`);
  console.log(JSON.stringify({ checks: checks.length, termId, workspace: workspace.id, nativeBridge: 'simulated recorder; no OS browser launch claimed', screenshot: path.join(shots, 'terminal-link-menu-narrow.png'), shotsDir: shots }));
} finally {
  page?.close();
  // launchChrome returns {port, proc, profile, close}; close the wrapper that
  // owns the process group/profile. Do not pass it to the ChildProcess helper.
  if (chrome?.proc && process.env.LOOM_LINKS_DEBUG) console.log(JSON.stringify({ stoppingChromePID: chrome.proc.pid, stoppingChromeProfile: chrome.profile }));
  await chrome?.close();
  await stop(mock, mockStart);
  fs.rmSync(home, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  console.log('CLEANED private HOME/XDG/profile and own Chrome process group');
}
