#!/usr/bin/env node
// Private mock + the real toolbar on Chromium/WebKit; the Mac bridge is recorded.
// Native WKWebView calls are checked separately by browser-hard-reload.test.mjs.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt, shotsDir, trackTestEnv, recordOwned, stopOwned, disposeAll } from './e2e-args.mjs';
import { ownedTempDir, registerProcess } from './test-resources.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const shots = shotsDir(argv, '/tmp/argo-browser-hard-reload');
const dir = path.dirname(fileURLToPath(import.meta.url));
const home = ownedTempDir('argo-browser-hard-reload-');
const env = { ...process.env, HOME: home };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'run' })) {
  env[key] = path.join(home, suffix);
  fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
}
trackTestEnv(env);
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const checks = [];
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('PASS', label); };
let mock, browser, page;
try {
  const roots = seed(home);
  mock = spawn(process.execPath, [path.join(dir, 'mock.mjs'), '--home', home, '--fast'], { env, stdio: ['ignore', 'pipe', 'inherit'] });
  registerProcess(mock, env);
  const info = await new Promise((resolve, reject) => {
    let output = '';
    const timer = setTimeout(() => reject(new Error('mock readiness timeout')), 15000);
    mock.stdout.on('data', (data) => {
      output += data;
      const match = output.match(/LOOM_MOCK (.+)/);
      if (match) { clearTimeout(timer); resolve(JSON.parse(match[1])); }
    });
    mock.once('exit', (code) => { clearTimeout(timer); reject(new Error(`mock exit ${code}`)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const request = async (route, body, method = body === undefined ? 'GET' : 'POST') => {
    const response = await fetch(base + route, {
      method,
      headers: { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' },
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    });
    assert.ok(response.ok, `${route}: ${response.status} ${await response.clone().text()}`);
    return response.json();
  };
  const ws = await createProjectFixture(request, '刷新菜单', [roots.api]);
  const tabs = [{ id: 't1', owner: 'user', url: 'https://example.test/page', title: '示例页面' }];
  const setLoading = (loading) => request(`/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, { tabs: tabs.map((t) => ({ ...t, loading })), active: 't1' });
  await setLoading(false);
  browser = await launchEngine(engine, [], env);
  page = await browser.connect();
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  const errors = [];
  page.on('Runtime.exceptionThrown', (event) => errors.push(event.exceptionDetails.exception?.description || event.exceptionDetails.text));
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' });
    window.__posts = [];
    window.loomNative = { hostID: 'reload-fixture' };
    window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__posts.push(JSON.parse(JSON.stringify(m))); } } } };
  ` });
  await page.send('Page.navigate', { url: info.url });
  const ev = (source) => page.evaluate(source);
  const wait = async (source, label) => {
    const end = Date.now() + 15000;
    while (Date.now() < end) {
      if (await ev(source)) return;
      await sleep(40);
    }
    throw new Error(`timeout: ${label}`);
  };
  await wait(`document.documentElement?.dataset.ready === '1' && window.__loom?.browser._debug.tabs.length === 1`, 'app/catalog ready');
  await ev(`__loom.browser.newBrowserPane({tab:'t1'})`);
  await wait(`!!document.querySelector('.bw-bar [data-op="reload"]:not(:disabled)')`, 'reload button');
  const pane = `__loom.browser._debug.panes.values().next().value`;
  const button = `${pane}.reloadBtn`;
  const messages = () => ev(`window.__posts.filter(m => m.type === 'browser' && ['reload','stop'].includes(m.op))`);
  const clear = () => ev(`window.__posts.length = 0`);
  const center = async (selector) => ev(`(() => { const r = document.querySelector(${JSON.stringify(selector)}).getBoundingClientRect(); return {x:r.x+r.width/2, y:r.y+r.height/2}; })()`);
  const mouse = async (type, point, which = 'left') => {
    await page.send('Input.dispatchMouseEvent', { type, ...point, button: which, clickCount: 1 });
  };
  const click = async (selector, which = 'left') => {
    const point = await center(selector);
    await mouse('mouseMoved', point);
    await mouse('mousePressed', point, which);
    await mouse('mouseReleased', point, which);
  };
  const menu = `.menu[aria-label="刷新网页"]`;
  const openMenu = async () => { await click('.bw-bar [data-op="reload"], .bw-bar [data-op="stop"]', 'right'); await wait(`!!document.querySelector('${menu}')`, 'reload menu'); };
  const closeMenu = () => ev(`document.querySelector('${menu}').dispatchEvent(new KeyboardEvent('keydown', {key:'Escape',bubbles:true,cancelable:true}))`);
  await clear();
  await openMenu();
  ok((await messages()).length === 0, '右键只开菜单，不刷新');
  const items = await ev(`[...document.querySelectorAll('${menu} [role="menuitem"]')].map(el => ({label:el.querySelector('.lbl').textContent,key:el.querySelector('.k')?.textContent}))`);
  assert.deepEqual(items.map((i) => i.label), ['刷新', '硬刷新（忽略缓存）']);
  ok(items[0].key.includes('⌘') && items[1].key.includes('⇧') && items[1].key.includes('⌘'), '菜单两项带普通/硬刷新快捷键');
  ok(await ev(`document.querySelector('${menu}').hasAttribute('data-native-overlay') && ${button}.getAttribute('aria-expanded') === 'true'`), '复用原生浮层登记和菜单展开状态');
  for (const theme of ['light', 'dark']) {
    await ev(`__loom.app.settings.uiAppearance = '${theme}'; import('/js/appearance.js').then(m => m.applyAppearance(false))`);
    await wait(`document.documentElement.dataset.theme === '${theme}'`, 'appearance');
    const shot = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(shots, `${engine}-${theme}-reload-menu.png`), Buffer.from(shot.data, 'base64'));
  }
  await closeMenu();
  ok(await ev(`${button}.getAttribute('aria-expanded') === 'false' && document.activeElement === ${button}`), 'Esc 关闭并回到刷新按钮');
  await ev(`${button}.dispatchEvent(new KeyboardEvent('keydown', {key:'ArrowDown',bubbles:true,cancelable:true}))`);
  await wait(`!!document.querySelector('${menu}')`, 'keyboard menu');
  await click(`${menu} button:last-child`);
  let sent = await messages();
  ok(sent.length === 1 && sent[0].op === 'reload' && sent[0].hard === true && sent[0].tab === 't1', '菜单硬刷新传 hard:true 到当前标签');
  await clear(); await openMenu(); await click(`${menu} button:first-child`);
  sent = await messages();
  ok(sent.length === 1 && sent[0].op === 'reload' && !sent[0].hard, '菜单普通刷新不带硬刷新参数');
  await clear();
  const point = await center('.bw-bar [data-op="reload"]');
  await mouse('mouseMoved', point); await mouse('mousePressed', point);
  await wait(`!!document.querySelector('${menu}')`, 'hold menu');
  await mouse('mouseReleased', point);
  ok((await messages()).length === 0, '长按菜单松手后没有误触普通刷新');
  await closeMenu();
  await clear(); await click('.bw-bar [data-op="reload"]');
  ok((await messages()).length === 1 && !(await messages())[0].hard, '短按仍普通刷新');
  await clear();
  await mouse('mousePressed', point); await mouse('mouseMoved', {x:point.x+100,y:point.y+100});
  await sleep(650); await mouse('mouseReleased', {x:point.x+100,y:point.y+100});
  ok(!await ev(`!!document.querySelector('${menu}')`) && (await messages()).length === 0, '移出按钮取消长按');
  // Shortcuts also apply while loading; only the toolbar's short click stops.
  await setLoading(true);
  await wait(`${button}.dataset.op === 'stop'`, 'loading stop');
  await click('.bw-bar [data-op="stop"]');
  ok((await messages()).at(-1)?.op === 'stop', '加载中短按仍停止');
  await clear(); await openMenu(); await click(`${menu} button:last-child`);
  ok((await messages()).at(-1)?.hard === true, '加载中菜单仍可硬刷新');
  for (const hard of [false, true]) {
    await clear();
    await ev(`${pane}.addr.focus(); ${pane}.addr.dispatchEvent(new KeyboardEvent('keydown', {key:'r',code:'KeyR',metaKey:true,shiftKey:${hard},bubbles:true,cancelable:true}))`);
    sent = await messages();
    ok(sent.length === 1 && sent[0].op === 'reload' && !!sent[0].hard === hard, hard ? '⇧⌘R 硬刷新' : '⌘R 普通刷新');
  }
  // The Mac native browser view's ⇧⌘R key equivalent carries keyDown=true;
  // it still hard reloads.
  await clear();
  await ev(`window.loom.browser({type:'focus',hostID:'reload-fixture',ws:${JSON.stringify(ws.id)},pane:${pane}.key,tab:'t1'}); window.loom.command('reviewAgent', 'key')`);
  ok((await messages()).at(-1)?.hard === true, '原生网页焦点下的 ⇧⌘R 键盘仍硬刷新');
  // The page's own keydown is the only page source that follows browser focus
  // into hard reload; a menu/palette review must stay a review.
  await ev(`(async () => {
    const c = await import('/js/commands.js');
    const cmd = c.get('reviewAgent');
    window.__reviewRuns = 0;
    const orig = cmd.run;
    cmd.run = (...a) => { window.__reviewRuns++; return orig(...a); };
    const seen = [];
    c.register('__sourceProbe', { run: () => { seen.push(c.commandSource()); return true; } });
    c.run('__sourceProbe'); c.runFrom('__sourceProbe', 'key'); c.runFrom('__sourceProbe', 'command'); c.runFrom('__sourceProbe', 'menu');
    window.__sources = seen;
  })()`);
  ok(JSON.stringify(await ev('window.__sources')) === '["programmatic","key","command","menu"]', '命令来源：面板/按钮=programmatic，网页键盘=key，编辑器桥=command，Mac 菜单=menu');
  // AppKit forwards the Go menu's review item while the native page owns focus:
  // it must review, not reload.
  await clear();
  await ev(`document.activeElement.blur(); window.loom.browser({type:'focus',hostID:'reload-fixture',ws:${JSON.stringify(ws.id)},pane:${pane}.key,tab:'t1'}); window.loom.command('reviewAgent', 'menu')`);
  ok((await messages()).length === 0 && await ev('window.__reviewRuns') === 1, '原生网页焦点下点击审阅菜单只审阅，不刷新网页');
  // The command palette uses the programmatic source, so it also reviews.
  await clear();
  await ev(`window.loom.command('commandPalette')`);
  await wait(`!!document.querySelector('.palette input')`, 'command palette');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = '>审阅 Agent 改动'; i.dispatchEvent(new Event('input', {bubbles:true})); })()`);
  await wait(`[...document.querySelectorAll('.palette li[role=option]')].some((li) => li.textContent.includes('审阅 Agent 改动'))`, 'palette review');
  await ev(`[...document.querySelectorAll('.palette li[role=option]')].find((li) => li.textContent.includes('审阅 Agent 改动')).click()`);
  ok((await messages()).length === 0 && await ev('window.__reviewRuns') === 2, '命令面板审阅只审阅，不刷新网页');
  // The explicit View-menu hard reload still refreshes the focused page.
  await clear();
  await ev(`window.loom.browser({type:'focus',hostID:'reload-fixture',ws:${JSON.stringify(ws.id)},pane:${pane}.key,tab:'t1'}); window.loom.command('browserHardReload', 'menu')`);
  ok((await messages()).at(-1)?.hard === true, '显式硬刷新菜单仍硬刷新');
  // Other areas: the page's ⇧⌘R reviews, and does not reload the browser.
  await clear();
  await ev(`document.querySelector('#sidebar').setAttribute('tabindex','0'); document.querySelector('#sidebar').focus(); document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'r',code:'KeyR',metaKey:true,shiftKey:true,bubbles:true,cancelable:true}))`);
  ok((await messages()).length === 0 && await ev('window.__reviewRuns') === 3, '其他区域焦点仍审阅，不刷新网页');
  assert.deepEqual(errors, [], 'no uncaught page errors');
  fs.writeFileSync(path.join(shots, `${engine}-results.json`), JSON.stringify({ engine, checks }, null, 2));
  console.log(`${engine}: ${checks.length} checks passed`);
} catch (error) {
  if (page) {
    const shot = await page.send('Page.captureScreenshot', { format: 'png' }).catch(() => null);
    if (shot) fs.writeFileSync(path.join(shots, `${engine}-failure.png`), Buffer.from(shot.data, 'base64'));
  }
  throw error;
} finally {
  const exited = !mock || mock.pid === undefined || mock.exitCode !== null || mock.signalCode !== null
    ? Promise.resolve() : new Promise((resolve) => mock.once('exit', resolve));
  await disposeAll([
    () => page?.close(),
    () => browser?.close(),
    async () => { await stopOwned(recordOwned(env), env); await exited; },
    () => { if (!argv.includes('--keep')) fs.rmSync(home, { recursive: true, force: true }); },
  ]);
}
