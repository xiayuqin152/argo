#!/usr/bin/env node
// The two Agent notification switches between the page and the Mac shell
// (R2-4, notify_tests round 2):
//   1. the shell's stored pair, sent in reply to the boot query, is shown,
//      persisted, and the user's later toggles still reach the shell; the
//      FT79-01 sub-switch travels with them;
//   2. BH-NEXT-09: a toggle made before that reply arrives is not undone by
//      it (the shell processes messages in order, so it already holds the
//      toggle);
//   4. FT16-03: macOS refused notifications (notifyAuth denied): a banner
//      with 「打开系统设置」, the switches say they do nothing; allowed
//      again, all of it goes without a reload; a dropped needs-you notice
//      (notifyDropped) shows one clickable hint.
//   3. skew_next F3: a shell without agent.notify (or without a `shell`
//      object at all) never answers the query. The page shows only D57's
//      upgrade hint, offers no switches, and sends the shell nothing else.
//   5. V17 (D58/N-3): a window blur reports no visible Agent at once, focus
//      reports the one on screen again.
//
//   node web/dev/e2e-notify-settings.mjs [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a fake
// shell bridge (window.webkit.messageHandlers.loom records every message).
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const KEEP = process.argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-notify-settings-home-'));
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
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
// A shell that records every bridge message. It announces agent.notify unless
// sessionStorage 'e2e.shell' says 'nocap' (a shell object without it) or
// 'old' (no shell object, a shell from before D49).
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) {
  window.__posts = [];
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(JSON.parse(JSON.stringify(m))) } } };
  const kind = sessionStorage.getItem('e2e.shell');
  if (kind !== 'old') window.loom = { shell: { build: 1, caps: kind === 'nocap' ? [] : kind === 'nosound' ? ['agent.notify'] : ['agent.notify', 'agent.notify.sound'] } };
}` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
// What the shell's evaluate() runs in reply to notifySettingsQuery.
const reply = (needsYou, done) => ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'notifySettings',needsYou:${needsYou},done:${done}}})); 0`);
const switchOf = (key) => `document.querySelector('#settings .switch[data-key="${key}"]')`;
const checked = (key) => ev(`${switchOf(key)}?.getAttribute('aria-checked')`);
const published = () => ev(`window.__posts.filter((m) => m.type === 'notifySettings').map((m) => [m.needsYou, m.done])`);
const stored = () => ev(`(() => { const s = JSON.parse(localStorage.getItem('loom.settings') || '{}'); return [s.notifyNeedsYou, s.notifyDone]; })()`);
const boot = async () => {
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`window.__posts.some((m) => m.type === 'notifySettingsQuery')`, '页面启动时向壳查询开关');
};
const openNotify = async () => {
  await ev(`window.loom.command('settingsPanel'); 0`);
  await until(`!!document.querySelector('#settings:not([hidden]) .settings-tab')`, '设置页可见');
  await ev(`[...document.querySelectorAll('#settings .settings-tab')].find((t) => t.textContent.includes('通知'))?.click(); 0`);
  await until(`!!${switchOf('notifyNeedsYou')}`, '通知开关可见');
};

let failed = null;
try {
  await createProjectFixture(apiPost, 'alpha', [roots.api], { focus: [roots.api] });

  console.log('1. 壳的回复生效、写入本地，之后用户的切换仍然发给壳');
  await boot();
  // Global notification/automation subscriptions outlive a settings page.
  // They must release its DOM when a new page replaces it.
  await openNotify();
  await until(`!document.querySelector('.nw-group')?.textContent.includes('正在读取')`, '首个通知分组读取完成');
  await ev(`window.__firstNotificationGroup = new WeakRef(document.querySelector('.nw-group')); 0`);
  await ev(`import('/js/settings.js').then(m => { m.closeSettings(); m.openSettings('notify'); });`);
  await until(`!!document.querySelector('#settings:not([hidden]) .nw-group') && !document.querySelector('.nw-group').textContent.includes('正在读取')`, '重开后的通知分组读取完成');
  ok(await ev(`__firstNotificationGroup.deref() !== document.querySelector('.nw-group')`), '重开设置构建了新的通知分组');
  let firstGroupCollected = false;
  for (let attempt = 0; attempt < 5; attempt++) {
    await page.send('HeapProfiler.collectGarbage');
    firstGroupCollected = await ev(`__firstNotificationGroup.deref() === undefined`);
    if (firstGroupCollected) break;
    await ev(`new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true))))`);
  }
  ok(firstGroupCollected, '通知与自动化的全局订阅不保留已移除的首个设置页');
  await ev(`import('/js/settings.js').then(m => { m.closeSettings(); delete window.__firstNotificationGroup; });`);
  await until(`document.getElementById('settings').hidden`, '回收检查后关闭设置');
  await reply(false, true);
  await openNotify();
  ok(await checked('notifyNeedsYou') === 'false' && await checked('notifyDone') === 'true', '开关显示壳保存的值');
  ok(JSON.stringify(await stored()) === JSON.stringify([false, true]), '壳的值写入本地设置');
  ok((await published()).length === 0, '应用壳的值时不回发给壳');
  await ev(`${switchOf('notifyDone')}.click(); 0`);
  await until(`window.__posts.some((m) => m.type === 'notifySettings')`, '用户切换后发给壳', 3000);
  ok(JSON.stringify(await published()) === JSON.stringify([[false, false]]), `用户的切换发给壳：${JSON.stringify(await published())}`);

  console.log('1b. FT79-01：「需要你时通知」下的子开关随两个开关一起往返');
  await boot();
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'notifySettings',needsYou:true,done:true,asking:false}})); 0`);
  await openNotify();
  ok(await checked('notifyAsking') === 'false', '子开关显示壳保存的「关」');
  ok(await ev(`${switchOf('notifyAsking')}.closest('.set-row').classList.contains('set-sub')`), '子开关缩进在「需要你时通知」之下');
  await ev(`${switchOf('notifyAsking')}.click(); 0`);
  await until(`window.__posts.some((m) => m.type === 'notifySettings' && m.asking === true)`, '只切子开关也发给壳', 3000);
  ok(await ev(`JSON.parse(localStorage.getItem('loom.settings')).notifyAsking === true`), '子开关写入本地设置');

  console.log('1c. 两类声音、音量、试听与真实测试通知都走 Mac 桥');
  await boot();
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'notifySettings',needsYou:true,done:true,asking:true,reply:true,needsYouSound:'hero',needsYouVolume:65,doneSound:'none',doneVolume:100}})); 0`);
  await openNotify();
  const soundOf = (key) => `document.querySelector('#settings select[data-key="${key}"]')`;
  const volumeOf = (key) => `document.querySelector('#settings input[data-key="${key}"]')`;
  ok(await ev(`${soundOf('notifyNeedsYouSound')}.value`) === 'hero', '等你回答显示壳保存的声音');
  ok(await ev(`${soundOf('notifyDoneSound')}.value`) === 'none', '已完成默认保持静音');
  ok(await ev(`${volumeOf('notifyNeedsYouVolume')}.value`) === '65' && !(await ev(`${volumeOf('notifyNeedsYouVolume')}.disabled`)), '自定义声音音量可调');
  ok(await ev(`${volumeOf('notifyDoneVolume')}.disabled`), '静音时不调音量');
  await ev(`${soundOf('notifyNeedsYouSound')}.value = 'ping'; ${soundOf('notifyNeedsYouSound')}.dispatchEvent(new Event('change',{bubbles:true})); 0`);
  await until(`window.__posts.some((m) => m.type === 'notifySettings' && m.needsYouSound === 'ping')`, '声音选择同步到壳');
  await ev(`${volumeOf('notifyNeedsYouVolume')}.value = '35'; ${volumeOf('notifyNeedsYouVolume')}.dispatchEvent(new Event('input',{bubbles:true})); ${volumeOf('notifyNeedsYouVolume')}.dispatchEvent(new Event('change',{bubbles:true})); 0`);
  await until(`window.__posts.some((m) => m.type === 'notifySettings' && m.needsYouVolume === 35)`, '音量同步到壳');
  ok(await ev(`JSON.parse(localStorage.getItem('loom.settings')).notifyNeedsYouVolume`) === 35, '音量写入本地设置');
  await ev(`${soundOf('notifyNeedsYouSound')}.closest('.set-row').querySelector('.notify-preview').click(); 0`);
  ok(await ev(`window.__posts.some((m) => m.type === 'notifySoundPreview' && m.kind === 'waiting')`), '试听只发声音预览，不发系统通知');
  await ev(`document.querySelector('#settings .notify-test-kind').value = 'done'; document.querySelector('#settings [data-action="notify-test"]').click(); 0`);
  ok(await ev(`window.__posts.some((m) => m.type === 'notifyTest' && m.kind === 'done')`), '测试按钮走真实 Mac 通知桥');

  console.log('1d. 只有旧通知能力的壳保留原开关，不显示声音与测试控件');
  await ev(`sessionStorage.setItem('e2e.shell', 'nosound'); 0`);
  await boot();
  await openNotify();
  ok(await ev(`!!${switchOf('notifyNeedsYou')}`) && !(await ev(`!!document.querySelector('#settings .notify-sound-settings, #settings .notify-test')`)), '旧壳不显示声音与测试控件');
  await ev(`sessionStorage.removeItem('e2e.shell'); 0`);

  console.log('2. BH-NEXT-09：回复到达前用户已经切换，迟到的回复不能把开关改回去');
  await boot();
  await openNotify();
  const before = await checked('notifyNeedsYou');
  await ev(`${switchOf('notifyNeedsYou')}.click(); 0`);
  const mine = before === 'true' ? 'false' : 'true';
  await until(`window.__posts.some((m) => m.type === 'notifySettings')`, '用户切换后发给壳', 3000);
  // The shell answers the boot query with what it held at that moment.
  await reply(before === 'true', false);
  await sleep(100);
  ok(await checked('notifyNeedsYou') === mine, `迟到的回复没有改回用户的切换（现在 ${await checked('notifyNeedsYou')}，用户选的 ${mine}）`);
  ok(String((await stored())[0]) === mine, '本地设置保留用户的切换');

  console.log('3. skew F3：壳不支持 agent.notify、不回查询时，只显示升级提示，没有开关');
  const hint = '把这台 Mac 上的 Argo 升级到新版本才能收到 Agent 通知。';
  for (const kind of ['nocap', 'old']) {
    await ev(`sessionStorage.setItem('e2e.shell', ${JSON.stringify(kind)}); 0`);
    await boot();
    await ev(`window.loom.command('settingsPanel'); 0`);
    await until(`!!document.querySelector('#settings:not([hidden]) .settings-tab')`, '设置页可见');
    await ev(`[...document.querySelectorAll('#settings .settings-tab')].find((t) => t.textContent.includes('通知'))?.click(); 0`);
    await until(`[...document.querySelectorAll('#settings .settings-desc')].some((p) => p.textContent === ${JSON.stringify(hint)})`, `${kind}：升级提示`);
    ok(!(await ev(`!!document.querySelector('#settings .switch[data-key="notifyNeedsYou"], #settings .switch[data-key="notifyDone"]')`)), `${kind}：没有两个 Agent 通知开关可看可点`);
    await sleep(300);
    const sent = await ev(`window.__posts.filter((m) => m.type === 'notifySettings' || m.type === 'notify').length`);
    ok(sent === 0, `${kind}：没有收到回复，也不向壳写开关、不自己发通知（${sent} 条）`);
  }
  await ev(`sessionStorage.removeItem('e2e.shell'); 0`);

  console.log('4. FT16-03：macOS 未允许通知时设置页如实显示，重新允许后恢复，丢掉的第一条「需要你」提示一次');
  const auth = (state) => ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'notifyAuth',state:${JSON.stringify(state)}}})); 0`);
  const banner = `document.querySelector('#settings .notify-denied')`;
  const ineffective = `[...document.querySelectorAll('#settings .set-row small')].filter((e) => e.textContent.includes('当前不会生效')).length`;
  await boot();
  await reply(true, true);
  await openNotify();
  ok(!(await ev(`!!${banner}`)) && await ev(ineffective) === 0, '壳没说被拒绝时没有提示（旧壳也一样）');
  await auth('denied');
  await until(`!!${banner}`, '被拒绝的提示');
  ok(await ev(ineffective) === 2 && await checked('notifyNeedsYou') === 'true', '两个开关保持用户的选择，并写明当前不会生效');
  await ev(`${banner}.querySelector('button').click(); 0`);
  ok(await ev(`window.__posts.some((m) => m.type === 'openNotificationSettings')`), '「打开系统设置」交给壳');
  const testsBeforeDenied = await ev(`window.__posts.filter((m) => m.type === 'notifyTest').length`);
  await ev(`document.querySelector('#settings [data-action="notify-test"]').click(); 0`);
  ok(await ev(`window.__posts.filter((m) => m.type === 'notifyTest').length`) === testsBeforeDenied, '权限被拒绝时不假装已发送测试通知');
  ok(await ev(`window.__posts.filter((m) => m.type === 'openNotificationSettings').length`) >= 2, '测试按钮沿用现有系统权限引导');
  await auth('granted');
  await until(`!${banner}`, '重新允许后提示消失');
  ok(await ev(ineffective) === 0, '重新允许后不用重启，开关说明恢复');
  await ev(`[...document.querySelectorAll('#settings .settings-tab')].find((t) => t.textContent.includes('终端'))?.click(); 0`);
  await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'notifyDropped'}})); 0`);
  const toastEl = `[...document.querySelectorAll('.toast')].find((t) => t.textContent.includes('macOS 未允许 Argo 发通知'))`;
  await until(`!!${toastEl}`, '丢掉的「需要你」通知有一次提示');
  await ev(`${toastEl}.click(); 0`);
  await until(`document.querySelector('#settings .settings-tab[data-cat="notify"]')?.getAttribute('aria-selected') === 'true'`, '点提示打开设置 › 通知');
  ok(!(await ev(`!!${toastEl}`)), '点过后提示关闭');
  // Mac checklist V17 (D58/N-3): the shell suppresses notices only for runs
  // the page reports on screen in a focused window. ⌘Tab away is a window
  // blur in WKWebView; the report must go empty at once and come back on
  // focus. Headless engines never change focus by themselves, so the blur is
  // a seam: document.hasFocus() answers what the OS would, then the event.
  console.log('5. V17：窗口失焦立刻上报「没有在看」，回来立刻上报正在看的 Agent');
  await boot();
  await ev(`__loom.term.newAgent('claude'); 0`);
  const agentTerm = (await until(`(async () => (await (await fetch('/api/terminals?ws=' + __loom.app.wsId)).json()).find((t) => t.agent))()`, 'Agent 终端')).id;
  const run = (await (await fetch(`${BASE}/api/terminals/${agentTerm}`, { headers: AUTH })).json()).agent.run;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentTerm)}); 0`);
  const visible = `window.__posts.filter((m) => m.type === 'visibleAgents').at(-1)?.runs`;
  await until(`${visible}?.includes(${JSON.stringify(run)})`, '正看着：上报这个 run');
  // Read the posts in the same task as the event: a debounced report would
  // arrive only after it.
  const flip = (focused) => ev(`(() => {
    const before = window.__posts.length;
    document.hasFocus = () => ${focused};
    window.dispatchEvent(new FocusEvent(${JSON.stringify(focused ? 'focus' : 'blur')}));
    return window.__posts.slice(before).filter((m) => m.type === 'visibleAgents').map((m) => m.runs);
  })()`);
  const away = await flip(false);
  ok(JSON.stringify(away) === '[[]]', `失焦的同一刻上报空集合：${JSON.stringify(away)}`);
  const back = await flip(true);
  ok(back.length === 1 && back[0].includes(run), `回到窗口的同一刻再报这个 run：${JSON.stringify(back)}`);
  await ev(`delete document.hasFocus; 0`);

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  if (errors.length) console.error('页面异常：' + errors.join(' | '));
} finally {
  await chrome.close?.();
  mock.kill();
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（notify-settings）通过');
