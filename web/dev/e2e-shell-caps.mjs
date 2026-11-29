#!/usr/bin/env node
// The page side of the shell capability contract (D49 S-2): a new page inside
// an OLD Mac shell, which has no `window.loom.shell` (A never sent one).
//
//   1. ⌘F (browser pane) and ⌘= reach a command, are not silently swallowed,
//      and show 「需要把 Mac 上的 Argo 升级到新版本才能使用…」; no `find`/`zoom`
//      operation is posted to the shell that would drop it.
//   2. Settings' 「清除这台远程在本地的浏览历史」 still renders (the page is in
//      a shell) but the click toasts instead of posting `browserHistory clear`.
//   3. The shell's persistent loomd mismatch warning is a status-bar item and
//      clears when the shell says the builds match again (S-1/S-3).
//   4. The same build from another commit offers 「替换…」 (IN-05); a version
//      the dev machine rolled back is explained without a push entry (IN-06).
//
//   node web/dev/e2e-shell-caps.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a throwaway
// HOME and a random port. Never touches a real Loom server.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || null;

const MISMATCH = '开发机上的 Argo 不是这个 Argo 自带的版本，部分快捷键和浏览器功能可能不可用';
const MISMATCH_SHORT = '开发机上的 Argo 较新';

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-shell-caps-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

// An OLD shell: the message handler exists (so the page is in a native shell),
// but there is no `window.loom.shell` object. The shell's own warning is
// delivered through window.loomNative, as NativeBridge does at page load.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
  window.__posts = [];
  // One window shows every host: the link and the argo warning are per host.
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', links: { '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11': { connection: 'live',
    mismatch: ${JSON.stringify(MISMATCH_SHORT)},
    mismatchTitle: ${JSON.stringify(MISMATCH)},
    mismatchDowngrade: true } } };
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    window.__posts.push(JSON.parse(JSON.stringify(m)));
  } } } };
})()` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}
const posts = (op) => ev(`window.__posts.filter((m) => m.type === 'browser' && m.op === ${JSON.stringify(op)})`);
const toastText = () => ev(`[...document.querySelectorAll('.toast')].map((t) => t.textContent).join(' | ')`);
async function waitToast(text) {
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes(${JSON.stringify(text)}))`, `toast 包含「${text}」`);
}
// A real key press on the focused pane, so the page's own keydown path (not
// only window.loom.command from the native menu) is covered.
const press = (key, code, repeat = false) => ev(`(() => {
  const target = document.activeElement || document.body;
  const e = new KeyboardEvent('keydown', { key: ${JSON.stringify(key)}, code: ${JSON.stringify(code)}, metaKey: true, repeat: ${repeat}, bubbles: true, cancelable: true });
  target.dispatchEvent(e);
  return { prevented: e.defaultPrevented };
})()`);

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'caps', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await apiPost('/api/terminals', { ws: ws.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'caps', context: 'root:' + roots.api });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await until(`__loom.browser._debug.revision >= 1`, '页面读完了初始标签目录');
  await apiPost(`/__mock/browser/state?ws=${encodeURIComponent(ws.id)}`, {
    tabs: [{ id: 'tab-a', owner: 'user', url: 'https://console.example.com/a', title: '控制台 A' }], active: 'tab-a',
  });
  await until(`__loom.browser._debug.tabs.length === 1`, '页面收到标签');
  ok(await ev(`__loom.browser.newBrowserPane({ tab: 'tab-a' })`), '创建浏览器窗格');
  await until(`__loom.browser._debug.panes.values().next().value?.cur()?.id === 'tab-a'`, '窗格显示 tab-a');
  await ev(`__loom.term.revealPane('browser:' + __loom.browser._debug.panes.keys().next().value, { focus: true }); 0`);
  await until(`__loom.term.focusedPane()?.kind === 'browser'`, '焦点在浏览器窗格');
  await ev(`document.querySelector('.bw-view')?.focus(); 0`);

  console.log('0. 这是一个旧壳');
  ok(await ev(`typeof window.loom === 'object' && window.loom.shell === undefined`), '没有 window.loom.shell：页面判定为旧壳');
  const before = (await posts('find')).length + (await posts('zoom')).length + (await posts('browserHistory')).length;

  console.log('1. ⌘F：命令被处理，toast 说明缺能力，不发 find');
  const f = await press('f', 'KeyF');
  await waitToast('网页查找');
  ok(f.prevented, '⌘F 被页面处理（不是静默吞键，因为 toast 已出现）');
  ok((await posts('find')).length === 0, '没有把 find 发给会忽略它的旧壳');
  ok(await ev(`window.loom.command('find') === true`), '原生菜单的 find 命令同样返回 handled');
  await shot('find-old-shell');

  console.log('2. ⌘=：命令被处理，toast 说明缺能力，不发 zoom');
  const z = await press('=', 'Equal');
  await waitToast('网页缩放');
  ok(z.prevented, '⌘= 被页面处理');
  ok((await posts('zoom')).length === 0, '没有把 zoom 发给旧壳');
  ok(await ev(`[window.loom.command('browserZoomIn'), window.loom.command('browserZoomOut'), window.loom.command('browserZoomReset')].every((r) => r === true)`),
    '⌘= ⌘- ⌘0 都返回 handled（toast 而不是无反应）');
  ok((await posts('zoom')).length === 0, '三个缩放命令都没有发操作');
  // K-9: the same unavailable entry must not stack while its toast is alive,
  // including key auto-repeat.
  for (let i = 0; i < 3; i++) await press('=', 'Equal', i > 0);
  await sleep(100);
  const zoomToasts = await ev(`[...document.querySelectorAll('.toast')].filter((t) => t.textContent.includes('网页缩放')).length`);
  ok(zoomToasts === 1, `重复按键期间只有一条「网页缩放」toast（实际 ${zoomToasts}）`);
  await shot('zoom-old-shell');

  console.log('3. 设置里的「清除浏览历史」：保留入口，点击 toast，不发 browserHistory');
  ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
  await until(`[...document.querySelectorAll('button')].some((b) => b.textContent.includes('清除这台远程在本地的浏览历史'))`, '设置里有清除按钮');
  ok(await ev(`(() => { const b = [...document.querySelectorAll('button')].find((x) => x.textContent.includes('清除这台远程在本地的浏览历史')); return b.getAttribute('aria-disabled'); })()`) === 'true',
    '按钮标成 aria-disabled（入口可见但不可用）');
  await ev(`[...document.querySelectorAll('button')].find((x) => x.textContent.includes('清除这台远程在本地的浏览历史')).click()`);
  await waitToast('清除浏览历史');
  ok(true, '点击后 toast 说明缺能力');
  ok((await posts('browserHistory')).length === 0, '没有把 browserHistory clear 发给旧壳');
  await shot('clear-history-old-shell');

  console.log('4. 状态栏只放短句，整句在 title；降级方向提供「降级…」入口');
  const mismatchItem = `[...document.querySelectorAll('.sb-item')].find((x) => x.textContent === ${JSON.stringify(MISMATCH_SHORT)})`;
  ok(await ev(`!!(${mismatchItem})`), '状态栏显示短句（方向）');
  ok(await ev(`(${mismatchItem})?.getAttribute('title') === ${JSON.stringify(MISMATCH)}`), '完整句子在 title 里');
  ok(await ev(`[...document.querySelectorAll('.sb-item')].some((x) => x.textContent === '降级…')`), '降级方向提供「降级…」入口');
  await ev(`[...document.querySelectorAll('.sb-item')].find((x) => x.textContent === '降级…').click()`);
  await until(`window.__posts.some((m) => m.type === 'allowDowngrade' && m.hostID === window.loomNative.hostID)`, '点击「降级…」发给壳，并指明是哪台主机');
  ok(true, '「降级…」只发一次 allowDowngrade 请求');
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'loomdMismatch',short:null,title:null,downgrade:false}}))`);
  await until(`!(${mismatchItem})`, '推送成功后提示被清除');
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'loomdMismatch',short:${JSON.stringify(MISMATCH_SHORT)},title:${JSON.stringify(MISMATCH)},downgrade:true}}))`);
  await until(`!!(${mismatchItem})`, '再次不匹配时提示回来');
  await shot('statusbar-mismatch');

  console.log('5. 同 build 不同提交给「替换…」入口（IN-05）；已回滚的版本只说明原因，没有推送入口（IN-06）');
  const item = (text) => `[...document.querySelectorAll('.sb-item')].find((x) => x.textContent === ${JSON.stringify(text)})`;
  const native = (detail) => ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:${JSON.stringify({ type: 'loomdMismatch', ...detail })}}))`);
  await native({ short: 'Argo 来自另一个提交', title: '开发机上的 Argo 和这台 Argo 自带的 build 号相同（build 1264），但提交不同（aaaaaaa → bbbbbbb）', downgrade: false, replace: true });
  await until(`!!(${item('替换…')})`, '同 build 不同提交显示「替换…」');
  ok(await ev(`!(${item('降级…')})`), '替换方向不显示「降级…」');
  const allowBefore = await ev(`window.__posts.filter((m) => m.type === 'allowDowngrade').length`);
  await ev(`(${item('替换…')}).click()`);
  await until(`window.__posts.filter((m) => m.type === 'allowDowngrade').length === ${allowBefore + 1}`, '点击「替换…」请壳重新确认');
  await shot('statusbar-replace');
  const ROLLED = '这台 Argo 自带的 Argo（build 1264（bbbbbbb））在开发机上启动失败，已回滚：没有在时限内通过健康检查。';
  await native({ short: '这个版本已回滚', title: ROLLED, downgrade: false, replace: false });
  await until(`!!(${item('这个版本已回滚')})`, '状态栏显示「这个版本已回滚」');
  ok(await ev(`(${item('这个版本已回滚')}).getAttribute('title') === ${JSON.stringify(ROLLED)}`), '回滚原因在 title 里');
  ok(await ev(`!(${item('替换…')}) && !(${item('降级…')})`), '已回滚的版本没有推送入口');
  await shot('statusbar-rolled-back');

  console.log('6. FT45-03：壳推来「Agent 都空闲了」时页面 toast 一次');
  const IDLE = 'Agent 都空闲了，可以更新 Argo 到 build 1214：菜单栏 Argo 图标 →「Agent 都空闲了 · 更新到 build 1214」';
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'appUpdateIdle',message:''}}))`);
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'appUpdateIdle',message:${JSON.stringify(IDLE)}}}))`);
  await waitToast('Agent 都空闲了');
  ok(await ev(`[...document.querySelectorAll('.toast')].filter((t) => t.textContent.includes('Agent 都空闲了')).length`) === 1,
    '只有一条 toast（空消息不显示）');

  const after = (await posts('find')).length + (await posts('zoom')).length + (await posts('browserHistory')).length;
  ok(after === before, '整个流程没有向旧壳发任何它会忽略的操作');

  if (errors.length) throw new Error('页面有错误：\n' + errors.join('\n'));
  console.log(`\n通过 ${results.length} 项。`);
} catch (e) {
  failed = e;
  console.error('\n失败：' + e.message);
  if (errors.length) console.error(errors.join('\n'));
} finally {
  page.close();
  try { mock.kill('SIGTERM'); } catch { /* already gone */ }
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  try { fs.rmSync(home, { recursive: true, force: true }); } catch { /* evidence may keep it */ }
}
process.exit(failed ? 1 : 0);
