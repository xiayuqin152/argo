#!/usr/bin/env node
// Isolated client + real Chromium DOM test for the local-host browser pane.
// The Mac WKWebView/page engine is a fake native bridge here; no physical Mac
// and no production server browser/Chromium process are claimed.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { freePort, connectPage, killStarted, processStart } from './cdp.mjs';
import { runMarker, chromePath as installedChrome } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { seed } from './seed.mjs';
import { safePath } from './safe-path.mjs';

const dir = path.dirname(fileURLToPath(import.meta.url));
const chromePath = installedChrome();
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-local-'));
const profile = path.join(home, 'chromium');
const env = { ...runMarker(), PATH: safePath(`${home}/bin`), LANG: 'C.UTF-8', HOME: home, XDG_CONFIG_HOME: path.join(home, 'config'), XDG_CACHE_HOME: path.join(home, 'cache'), XDG_STATE_HOME: path.join(home, 'state'), XDG_DATA_HOME: path.join(home, 'data'), XDG_RUNTIME_DIR: path.join(home, 'runtime') };
fs.mkdirSync(env.XDG_RUNTIME_DIR, { mode: 0o700 });
fs.mkdirSync(path.join(home, 'bin'), { mode: 0o700 });
for (const cli of ['codex', 'claude', 'gemcc', 'altcc', 'extcli', 'traexcc', 'openvscode-server']) fs.writeFileSync(path.join(home, 'bin', cli), '#!/bin/sh\nexit 97\n', { mode: 0o700 });
let mock, chrome, page, mockStart, chromeStart;
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const checks = [];
function check(value, text) { assert.ok(value, text); checks.push(text); console.log('PASS', text); }
async function until(expression, text, timeout = 10000) {
  const deadline = Date.now() + timeout;
  let value;
  while (Date.now() < deadline) {
    // Navigation replaces the document; an early eval can see no
    // documentElement yet. Keep waiting instead of treating that as failure.
    try { value = await page.evaluate(expression); if (value) return value; }
    catch (e) { value = e.message; }
    await sleep(30);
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
  for (const [key, value] of Object.entries(env)) process.env[key] = value;
  for (const key of Object.keys(process.env)) if (!(key in env)) delete process.env[key];
  const roots = seed(home);
  mock = spawn(process.execPath, [path.join(dir, 'mock.mjs'), '--home', home, '--fast'], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  mockStart = processStart(mock.pid);
  const info = await new Promise((resolve, reject) => {
    let output = '';
    mock.stdout.on('data', (data) => { output += data; const match = output.match(/LOOM_MOCK (.+)/); if (match) resolve(JSON.parse(match[1])); });
    mock.stderr.on('data', (data) => process.stderr.write(data));
    mock.once('exit', (code) => reject(new Error(`mock exit ${code}`)));
  });
  const base = `http://127.0.0.1:${info.port}`, auth = { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' };
  const request = async (route, body, method = body === undefined ? 'GET' : 'POST') => {
    const response = await fetch(base + route, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    if (!response.ok) throw new Error(`${route}: ${response.status} ${await response.text()}`);
    return response.json();
  };
  const workspace = await createProjectFixture(request, 'Private local browser fixture', [roots.api]);
  const ws = workspace.id;
  const route = (p) => `${p}?ws=${encodeURIComponent(ws)}`;
  const getRecords = () => request(route('/__mock/browser/records'));
  const hostDenied = { connected: true, ready: true, stale: false, available: false, leaseActive: false, leaseWorkspace: '', leaseExpiresAt: null, reason: 'denied' };
  await request(route('/__mock/browser/state'), { tabs: [{ id: 't1', owner: 'user', url: 'https://example.test/a%20b?x=%2F', title: 'Local page' }, { id: 't2', owner: 'user', url: 'https://example.test/second', title: 'Second' }, { id: 't3', owner: 'agent:fixture-run', url: 'https://example.test/agent', title: 'Agent' }], active: 't1', host: hostDenied });
  const port = await freePort();
  chrome = spawn(chromePath, ['--headless', '--no-proxy-server', '--disable-gpu', '--no-first-run', `--user-data-dir=${profile}`, '--remote-debugging-address=127.0.0.1', `--remote-debugging-port=${port}`, 'about:blank'], { env, detached: true, stdio: 'ignore' });
  chromeStart = processStart(chrome.pid);
  let ready = false;
  for (let i = 0; i < 100; i++) { try { if ((await fetch(`http://127.0.0.1:${port}/json/version`)).ok) { ready = true; break; } } catch {} await sleep(50); }
  assert.ok(ready, 'test renderer started');
  page = await connectPage(port);
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 2, mobile: false });
  const errors = [];
  page.on('Runtime.exceptionThrown', (event) => errors.push(event.exceptionDetails.exception?.description || event.exceptionDetails.text));
  // Fake native shell bridge: records only; the actual Mac engine is out of
  // this test's scope.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    window.__nativeMessages = [];
    window.webkit = { messageHandlers: { loom: { postMessage: (message) => window.__nativeMessages.push({ ...message, at: performance.now() }) } } };
    window.loomNative = { hostID: 'fixture-host' };
  })();` });
  await page.send('Page.navigate', { url: info.url });
  await until(`document.documentElement.dataset.ready === '1'`, 'app ready');
  assert.equal(await page.evaluate('__loom.app.wsId'), ws);
  await until(`__loom.browser._debug.tabs.length === 3`, 'server catalog');
  await page.evaluate('__loom.browser.newBrowserPane({tab:"t1"})');
  await until(`!!document.querySelector('.bw-bar') && !!document.querySelector('.bw-control') && !document.querySelector('.bw-canvas') && !document.querySelector('.bw-inspector')`, 'native toolbar without pixel viewer');
  const pane = `[...__loom.browser._debug.panes.values()][0]`;
  const frames = async () => page.evaluate(`window.__nativeMessages.filter(m => m.type === 'browserFrame')`);
  await until(`window.__nativeMessages.some(m => m.type === 'browserFrame' && m.visible === true && m.tab === 't1' && m.rect.width > 100)`, 'browserFrame bounds/visible');
  const firstFrame = await page.evaluate(`window.__nativeMessages.filter(m => m.type === 'browserFrame' && m.visible).at(-1)`);
  check(firstFrame.ws === ws && firstFrame.tab === 't1' && firstFrame.rect.height > 100, 'native placeholder reports rect/ws/tab/visible');
  await page.evaluate(`${pane}.startPage()`);
  await until(`window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).tab === null && window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).visible === false`, 'new/start page sends null invisible frame');
  check(true, 'start/new tab clears native page with tab:null');
  await page.evaluate(`${pane}.show('t1')`);
  await until(`window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).tab === 't1' && window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).visible === true`, 'native page returns after tab selection');
  check(await page.evaluate(`document.querySelector('.bw-connection').hidden === true`), 'a connected host without an Agent grant shows no warning banner');
  check(await page.evaluate(`document.querySelector('.bw-control').textContent === '允许 Agent'`), 'native grant control is present');
  // The Web cannot grant over HTTP.
  const denied = await (await fetch(base + route('/api/browser/command'), { method: 'POST', headers: auth, body: JSON.stringify({ op: 'open', args: { url: 'https://example.test/x' } }) })).json();
  check(denied.code === 'control_required', 'HTTP page operation cannot forge a grant');
  // Native confirmation is requested; the native shell then announces the
  // acknowledged host grant through the bridge.
  await page.evaluate(`document.querySelector('.bw-control').click()`);
  await until(`window.__nativeMessages.some(m => m.type === 'browserControl' && m.action === 'grant' && m.ws === ${JSON.stringify(ws)})`, 'native grant request');
  await page.evaluate(`window.loom.browser({ type: 'host', hostID: 'fixture-host', ws: ${JSON.stringify(ws)}, host: { connected: true, ready: true, stale: false, available: true, leaseActive: true, leaseWorkspace: ${JSON.stringify(ws)}, leaseExpiresAt: null, reason: '' } })`);
  await until(`document.querySelector('.bw-control').textContent === '停止 Agent'`, 'acknowledged grant');
  // URL % escaping is preserved when the native user navigates.
  await page.evaluate(`document.querySelector('.bw-addr').focus(); document.querySelector('.bw-addr').value = 'https://example.test/a%20b?x=%2F'; document.querySelector('.bw-addr').dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));`);
  await until(`window.__nativeMessages.some(m => m.type === 'browser' && m.op === 'navigate' && m.url === 'https://example.test/a%20b?x=%2F')`, 'native navigate preserves URL escaping');
  check(true, 'native navigate preserves URL percent escaping');
  // Ordinary side-by-side focus must NOT hide the page; zero geometry and a
  // workspace change must. Overlays travel as browserOverlay rectangles (the
  // native view is a sibling above the page, so it must be told separately),
  // and are covered by the U144 section below.
  await page.evaluate(`document.querySelector('.bw-addr').value = 'https://example.test/again'; document.querySelector('.xterm')?.dispatchEvent(new FocusEvent('focusin', { bubbles: true })); document.activeElement?.blur?.(); window.dispatchEvent(new Event('resize'));`);
  await sleep(100);
  check(await page.evaluate(`window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).visible === true`), 'side-by-side/address focus does not hide the native page');
  await page.evaluate(`(() => { const p = ${pane}; p.el.hidden = true; })()`);
  await page.evaluate(`__loom.browser._debug.flushFrames()`);
  await until(`window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).visible === false`, 'pane hide hides native frame');
  check(true, 'pane hide hides native frame');
  await page.evaluate(`(() => { const p = ${pane}; p.el.hidden = false; })()`);
  await page.evaluate(`__loom.browser._debug.flushFrames()`);
  await until(`window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).visible === true`, 'native frame returns when the pane is shown');
  check(true, 'native frame returns when the pane is shown');

  // U144: 弹层画在页面里，原生页是叠在页面之上的兄弟视图。palette 一出现就
  // 必须发出 browserOverlay 矩形（在页面绘制的同一帧之前），关闭后发空列表；
  // 不相交的 toast / 侧栏菜单根本不发消息。
  const intersects = (r, p) => r.x < p.x + p.width && r.x + r.width > p.x && r.y < p.y + p.height && r.y + r.height > p.y;
  // Let any frame scheduled by the previous steps run first: the assertion is
  // about the popup's own task, not about a flush that happened to be queued.
  await page.evaluate(`new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`);
  const sameFrame = await page.evaluate(`new Promise((resolve) => {
    requestAnimationFrame(() => {
      const m = window.__nativeMessages.filter(x => x.type === 'browserOverlay').at(-1);
      const r = document.querySelector('.bw-pane .bw-view').getBoundingClientRect();
      resolve({
        palette: !!document.querySelector('.palette'),
        rects: Array.isArray(m?.rects) ? m.rects : null,
        sentAt: m?.at ?? null,
        frameAt: performance.now(),
        pane: { x: r.x, y: r.y, width: r.width, height: r.height },
      });
    });
    document.querySelector('#statusbar [data-key="context"]').click();
  })`);
  check(sameFrame.palette, '状态栏上下文按钮打开 palette');
  check(Array.isArray(sameFrame.rects) && sameFrame.rects.length > 0, 'palette 一出现就发出了 browserOverlay');
  check(sameFrame.sentAt !== null && sameFrame.sentAt <= sameFrame.frameAt, '让开消息在 palette 绘制的第一帧之前到达壳');
  check(sameFrame.rects.some((r) => intersects(r, sameFrame.pane)), 'palette 的矩形与浏览器 pane 相交');
  await page.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`window.__nativeMessages.filter(m => m.type === 'browserOverlay').at(-1)?.rects?.length === 0`, 'palette 关闭后清空 browserOverlay');
  check(true, 'palette 关闭后清空 browserOverlay，原生页恢复');

  // A toast placed away from the pane must not be announced at all.
  const toast = await page.evaluate(`(async () => {
    const ui = await import('/js/ui.js');
    ui.toast('U144 不相交的提示');
    const pane = document.querySelector('.bw-pane .bw-view').getBoundingClientRect();
    const box = document.querySelector('.toasts');
    const w = box.offsetWidth || 220;
    const h = box.offsetHeight || 40;
    const left = pane.x > 260 ? 6 : Math.max(6, Math.min(innerWidth - w - 6, pane.right + 16));
    const top = pane.y > 80 ? 6 : Math.max(6, Math.min(innerHeight - h - 40, pane.bottom + 16));
    Object.assign(box.style, { left: left + 'px', top: top + 'px', right: 'auto', bottom: 'auto' });
    await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
    const tr = box.querySelector('.toast')?.getBoundingClientRect();
    const m = window.__nativeMessages.filter(x => x.type === 'browserOverlay').at(-1);
    return {
      pane: { x: pane.x, y: pane.y, width: pane.width, height: pane.height },
      toast: tr && { x: tr.x, y: tr.y, width: tr.width, height: tr.height },
      rects: Array.isArray(m?.rects) ? m.rects : null,
    };
  })()`);
  check(!!toast.toast && !intersects(toast.toast, toast.pane), 'toast 放在浏览器 pane 之外');
  check(Array.isArray(toast.rects) && toast.rects.length === 0, '不相交的 toast 没有发出让开消息');
  await page.evaluate(`document.querySelectorAll('.toast').forEach((t) => t.remove()); document.querySelector('.toasts')?.remove();`);

  // A real sidebar context menu is anchored in the sidebar and misses the
  // centred browser pane: it also must not be announced.
  const sideMenu = await page.evaluate(`(async () => {
    const row = document.querySelector('#sidebar .t-row[data-ctx]') || document.querySelector('#sidebar .t-row');
    if (!row) return { error: 'sidebar has no context row' };
    row.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: 4, clientY: 240 }));
    await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
    const menu = document.querySelector('#overlays .menu');
    const pane = document.querySelector('.bw-pane .bw-view').getBoundingClientRect();
    const mr = menu?.getBoundingClientRect();
    const m = window.__nativeMessages.filter(x => x.type === 'browserOverlay').at(-1);
    return {
      hasMenu: !!menu,
      menu: mr && { x: mr.x, y: mr.y, width: mr.width, height: mr.height },
      pane: { x: pane.x, y: pane.y, width: pane.width, height: pane.height },
      rects: Array.isArray(m?.rects) ? m.rects : null,
    };
  })()`);
  check(sideMenu.hasMenu, '侧栏右键菜单打开');
  check(!!sideMenu.menu && !intersects(sideMenu.menu, sideMenu.pane), '侧栏菜单在浏览器 pane 之外');
  check(Array.isArray(sideMenu.rects) && sideMenu.rects.length === 0, '不相交的侧栏菜单没有发出让开消息');
  await page.evaluate(`document.querySelector('#overlays .menu')?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`!document.querySelector('#overlays .menu')`, '侧栏菜单关闭');

  // A workspace switch hides the native frame; ordinary focus above did not.
  const second = await createProjectFixture(request, 'Second local browser fixture', [roots.tools]);
  await request('/__mock/browser/state?ws=' + encodeURIComponent(second.id), { tabs: [{ id: 's1', owner: 'user', url: 'https://second.test/', title: 'Second' }], active: 's1', host: hostDenied });
  await page.evaluate(`(async()=>{ __loom.app.workspaces = await (await fetch('/api/workspaces')).json(); await __loom.switchWorkspace(${JSON.stringify(second.id)}); })()`);
  await until(`__loom.app.wsId === ${JSON.stringify(second.id)}`, 'second workspace selected');
  await page.evaluate(`__loom.browser._debug.flushFrames()`);
  await until(`window.__nativeMessages.filter(m => m.type === 'browserFrame').at(-1).visible === false`, 'workspace switch hides native frame');
  check(true, 'workspace switch hides native frame');
  await page.evaluate(`(async()=>{ await __loom.switchWorkspace(${JSON.stringify(ws)}); })()`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws)}`, 'original workspace restored');
  // The directory reloads asynchronously after the switch; a takeover for a
  // tab the page has not loaded yet is (correctly) ignored.
  await until(`__loom.browser._debug.tabs.some((t) => t.id === 't1')`, 'original directory reloaded');
  // Explicit release takeover is a native user op and does not need reconnect.
  // The server directory is authoritative and the mock's has no takeover
  // flag, so a directory push still in flight from the switch clears it;
  // the native side re-sends until the bar shows it, as the Mac re-reports.
  await until(`(() => {
    if (document.querySelector('.bw-agentbar')?.textContent.includes('交还 Agent')) return true;
    window.loom.browser({ type: 'takeover', hostID: 'fixture-host', ws: ${JSON.stringify(ws)}, tab: 't1', active: true });
    return false;
  })()`, 'takeover state visible');
  // Re-renders can replace the button between the check and the click; retry
  // the click inside the wait instead of firing at a detached node once.
  await until(`(() => {
    const sent = () => window.__nativeMessages.some((m) => m.type === 'browser' && m.op === 'releaseTakeover' && m.tab === 't1');
    if (!sent()) [...document.querySelectorAll('.bw-agentbar button')].find((b) => b.textContent === '交还 Agent')?.click();
    return sent();
  })()`, 'explicit release takeover op');
  check(true, 'explicit native release takeover op');
  // UD-04: the server marks a held tab an Agent asked for. The bar the pane
  // already shows says so, with the same hand-back, and the page does not move.
  const viewRect = `JSON.stringify(document.querySelector('.bw-pane .bw-view').getBoundingClientRect())`;
  const heldRect = await page.evaluate(viewRect);
  const fixtureTabs = (t1) => [{ id: 't1', owner: 'user', url: 'https://example.test/a%20b?x=%2F', title: 'Local page', ...t1 }, { id: 't2', owner: 'user', url: 'https://example.test/second', title: 'Second' }, { id: 't3', owner: 'agent:fixture-run', url: 'https://example.test/agent', title: 'Agent' }];
  await request(route('/__mock/browser/state'), { tabs: fixtureTabs({ takeover: true, agentWaiting: true }), active: 't1', host: hostDenied });
  await until(`document.querySelector('.bw-agentbar')?.textContent.includes('Agent 在等这个标签')`, 'Agent 在等这个标签');
  check(await page.evaluate(`[...document.querySelectorAll('.bw-agentbar button')].map((b) => b.textContent).join() === '交还'`), '标签头部显示「Agent 在等这个标签」和「交还」');
  check(await page.evaluate(viewRect) === heldRect, '等待提示在原有标签头部内联，网页区域不移动');
  const releases = `window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'releaseTakeover' && m.tab === 't1').length`;
  const before = await page.evaluate(releases);
  await until(`(() => {
    if (${releases} === ${before}) [...document.querySelectorAll('.bw-agentbar button')].find((b) => b.textContent === '交还')?.click();
    return ${releases} > ${before};
  })()`, '交还 sends releaseTakeover');
  check(true, '「交还」走同一个原生交还操作');
  await page.evaluate(`window.loom.browser({ type: 'takeover', hostID: 'fixture-host', ws: ${JSON.stringify(ws)}, tab: 't1', active: false })`);
  check(await page.evaluate(`!__loom.browser._debug.tabs.find((t) => t.id === 't1').agentWaiting`), '交还后等待标记一起清掉');
  await request(route('/__mock/browser/state'), { tabs: fixtureTabs({}), active: 't1', host: hostDenied });
  // UD04-1: Argo's own toolbar operates the tab. A real click or key there
  // tells the shell the tab is in use; a click outside every browser pane says
  // the page's focus left it.
  const uses = `window.__nativeMessages.filter((m) => m.type === 'browser' && m.op === 'use')`;
  const center = async (sel) => page.evaluate(`(() => { const r = document.querySelector(${JSON.stringify(sel)}).getBoundingClientRect(); return { x: r.x + r.width / 2, y: r.y + r.height / 2 }; })()`);
  const realClick = async (sel) => {
    const { x, y } = await center(sel);
    for (const type of ['mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x, y, button: 'left', clickCount: 1 });
  };
  let usesBefore = await page.evaluate(`${uses}.length`);
  await realClick('.bw-pane .bw-addr');
  await until(`${uses}.length > ${usesBefore} && ${uses}.at(-1).tab === 't1'`, 'address bar click is use of t1');
  check(true, '点地址栏：告诉壳 t1 正在被使用');
  await sleep(1100);
  usesBefore = await page.evaluate(`${uses}.length`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'a', text: 'a' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'a' });
  await until(`${uses}.length > ${usesBefore} && ${uses}.at(-1).tab === 't1'`, 'typing in the address bar is use of t1');
  check(true, '在地址栏打字：同样算使用');
  const burst = await page.evaluate(`${uses}.length`);
  for (const key of ['b', 'c', 'd']) { await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key, text: key }); await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key }); }
  await sleep(100);
  check(await page.evaluate(`${uses}.length`) === burst, '连续打字不逐键发送（每秒最多一次）');
  await page.evaluate(`document.querySelector('.bw-pane .bw-addr').value = ''`);
  await realClick('#sidebar');
  await until(`${uses}.at(-1)?.tab === undefined`, 'click outside the browser pane');
  check(true, '点浏览器窗格以外：告诉壳焦点离开了标签');
  // Reconnect budget: the browser directory is the "browser" feed of the
  // window's event socket. A fault ends the feed (`internal`); U049 stops after
  // three automatic attempts while the window socket itself stays open, and the
  // user's retry (manual-reconnect) gives the budget back; a revocation (4xxx
  // → forbidden) never auto-retries.
  const feed = `__loom.events().feeds.find((f) => f.src === 'browser')`;
  await until(`__loom.browser._debug.socket?.state === 'open'`, 'browser feed open before fault');
  await request(route('/__mock/browser/fault'), { count: 3, code: 1011 });
  await until(`${feed}?.failures === 3`, 'three reconnect failures counted');
  await until(`${feed}.exhausted === true && __loom.browser._debug.socket.state === 'stopped'`, 'browser reconnect stops after three failures');
  check(await page.evaluate(`${feed}.retrying === false`), 'stopped browser cycle has no retry timer');
  check(await page.evaluate(`__loom.events().open === true`), 'the window socket stays open while one feed is stopped');
  await sleep(2500);
  check(await page.evaluate(`${feed}.exhausted === true && __loom.browser._debug.socket.state === 'stopped'`), 'no fourth automatic attempt');
  await page.evaluate(`__loom.bus.emit('manual-reconnect')`);
  await until(`__loom.browser._debug.socket.state === 'open' && ${feed}.failures === 0`, 'manual retry resets budget');
  await request(route('/__mock/browser/fault'), { count: 1, code: 4000 });
  await until(`__loom.browser._debug.socket.blocked`, '400x revocation blocks auto retry');
  // Plain Web (no native bridge): metadata and external open only, no grant or
  // arbitrary-site iframe/pixel page.
  await page.evaluate(`delete window.webkit; for (const p of [...__loom.browser._debug.panes.values()]) p.dispose(); __loom.browser.newBrowserPane({tab:'t1'})`);
  await until(`(() => { const p=[...__loom.browser._debug.panes.values()][0]; return p && !p.native && p.el.querySelector('.bw-control').hidden && p.el.querySelector('.bw-connection').textContent.includes('本地 Argo 客户端'); })()`, 'plain Web honest metadata state');
  check(await page.evaluate(`!document.querySelector('.bw-view iframe') && !document.querySelector('.bw-canvas')`), 'plain Web never embeds arbitrary site/pixels');
  check(await page.evaluate(`!!document.querySelector('.bw-view .bw-start') && document.querySelector('.bw-ext, [data-op="openExternal"]') !== null`), 'plain Web shows metadata/external open');
  // Closing a pane is not a page close command.
  const beforeClose = await page.evaluate(`window.__nativeMessages.filter(m => m.type === 'browser' && m.op === 'close').length`);
  await page.evaluate(`__loom.term.closePane([...__loom.browser._debug.panes.values()][0].key)`);
  await sleep(100);
  check(await page.evaluate(`window.__nativeMessages.filter(m => m.type === 'browser' && m.op === 'close').length === ${beforeClose}`), 'closing a pane never closes the native page');
  check(errors.length === 0, `no page exceptions: ${errors.join('; ')}`);
  console.log(JSON.stringify({ checks: checks.length, profile: 'private; removed in finally', macEngine: 'fake bridge only', productionMac: 'not exercised' }));
} finally {
  page?.close();
  await stop(chrome, chromeStart); await stop(mock, mockStart);
  fs.rmSync(home, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  console.log('CLEANED private HOME/XDG/profile and own process groups');
}
