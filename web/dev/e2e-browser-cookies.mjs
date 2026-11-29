#!/usr/bin/env node
// U142: Settings › 浏览器 「允许第三方 Cookie」. The Mac shell owns the policy and
// pushes its state; the page shows exactly that and only asks to change it.
//
//   1. no shell state (plain browser, or a shell that does not push it): no row;
//   2. state allow/applied: the row is there and on, and says it matches Chrome;
//   3. a click posts one {type:'browserCookies', hostID, allowThirdParty:false}
//      and the switch does NOT move until the shell answers (no hopeful local value);
//      the answer re-renders it off with the Safari-like text, focus stays;
//   4. the keyboard (Space) asks for the opposite again;
//   5. a policy the shell could not deliver (unsupported / failed) shows off and
//      disabled with the reason, and a click asks for nothing;
//   6. an answer that arrives while settings are closed is shown on the next open;
//   7. Settings › Agent 「防止 Mac 休眠」: plain browsers have no row; the
//      shell pushes auto/on/off + active; mode clicks wait for that answer;
//      existing Agent state plus phone/browser control publishes
//      online/working/phone/browser only on transitions; the status bar merges
//      native reasons, says the display may sleep, and offers one-click Off.
//   8. FT65-02 Settings › 浏览器 「长时间未显示的网页休眠」, same pattern
//      (window.loomNative.browserSleep): no state → no row; on → a click asks
//      {type:'browserSleep', enabled:false} and the switch waits for the answer.
//
//   node web/dev/e2e-browser-cookies.mjs [--engine chromium|webkit] [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium or Playwright WebKit with
// a throwaway HOME and a random port. window.webkit.messageHandlers.loom is a recorder that
// plays the shell (NativeBridge.script: set window.loomNative, then dispatch
// loom:native; every state and request names its host, one window shows all of
// them: web/dev/e2e-multihost-sidebar.mjs covers two hosts). Never touches a real Loom server or a real WKWebView; whether
// WebKit really stops blocking is on the Mac checklist in the report.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchEngine } from './page-engine.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || null;
const KEEP = argv.includes('--keep');
const ENGINE = opt('--engine') || 'chromium';

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-cookies-home-'));
seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;

const engine = await launchEngine(ENGINE);
const page = await engine.connect();
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
if (ENGINE === 'chromium') {
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
  await page.send('Log.enable');
}
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

// The shell: records every browserCookies request and answers it only when the
// test says so (__hold), the way the real shell answers after it applied the
// policy to the data store. `answer` is NativeBridge.script for browserCookies.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  window.__posts = []; window.__hold = false; window.__held = [];
  const HOST = '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11';
  window.loomNative = { hostID: HOST, connection: 'live', browserCookies: { [HOST]: { allowThirdParty: true, status: 'applied' } } };
  window.__sleep = (state) => {
    window.loomNative.browserSleep = state;
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'browserSleep', ...state } }));
  };
  window.loom = { shell: { build: 1300, caps: ['agent.keepawake'] } };
  window.__awake = (state) => {
    window.loomNative.keepAwake = state;
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'keepAwake', ...state } }));
  };
  window.__answer = (state) => {
    (window.loomNative.browserCookies = window.loomNative.browserCookies || {})[HOST] = { allowThirdParty: state.allowThirdParty, status: state.status };
    window.dispatchEvent(new CustomEvent('loom:native', { detail: { type: 'browserCookies', hostID: HOST, ...state } }));
  };
  window.__bridge = { postMessage: (m) => {
    window.__posts.push(m);
    if (m.type !== 'browserCookies') return;
    const reply = () => window.__answer({ allowThirdParty: m.allowThirdParty, status: 'applied' });
    if (window.__hold) window.__held.push(reply); else setTimeout(reply, 0);
  } };
  window.webkit = { messageHandlers: { loom: window.__bridge } };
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
const SW = `document.querySelector('#settings [data-key="browserCookies"]')`;
const settingsOpen = `!!document.querySelector('#settings:not([hidden]) .settings-tab')`;
const cookiePosts = () => ev(`window.__posts.filter((p) => p.type === 'browserCookies')`);
const openBrowserSettings = async () => {
  ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
  await until(settingsOpen, '设置页可见');
  await ev(`document.querySelector('#settings .settings-tab[data-cat="browser"]').click(); 0`);
  await until(`document.querySelector('#settings-panel-browser')?.hidden === false`, '浏览器分类可见');
};
const closeSettings = async () => { await ev(`document.querySelector('.settings-back')?.click()`); await until(`document.getElementById('settings').hidden`, '设置关闭'); };
const swState = () => ev(`(() => { const s = ${SW}; return s ? { checked: s.getAttribute('aria-checked'), disabled: s.getAttribute('aria-disabled'), hint: s.closest('.set-row').querySelector('small').textContent, focused: document.activeElement === s } : null; })()`);

let failed = null;
try {
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);

  console.log('1. 没有壳的状态：没有这一行');
  await ev(`delete window.loomNative.browserCookies; 0`);
  await openBrowserSettings();
  ok(await ev(`${SW} === null`), '没有 browserCookies 状态时设置里没有「允许第三方 Cookie」');
  ok(await ev(`!!document.querySelector('#settings-panel-browser [data-key="browserAutoOpen"]')`), '浏览器分类里原有的开关仍在');
  await closeSettings();

  console.log('2. 壳报告 允许/已生效：开着，并说明和 Chrome 一致');
  await ev(`window.__answer({ allowThirdParty: true, status: 'applied' }); 0`);
  await openBrowserSettings();
  let s = await swState();
  ok(s && s.checked === 'true' && s.disabled === 'false', '开关是开的且可操作');
  ok(/和 Chrome 一致/.test(s.hint), '说明里写了和 Chrome 一致：' + s.hint);
  ok(await ev(`${SW}.getAttribute('role') === 'switch' && ${SW}.getAttribute('aria-label') === '允许第三方 Cookie' && ${SW}.tabIndex === 0`), '角色、名称、可聚焦');
  await shot('allow-applied');

  console.log('3. 点击只发请求；壳回答之前开关不动，回答之后才变');
  await ev(`window.__hold = true; 0`);
  await ev(`${SW}.focus(); ${SW}.click(); 0`); // a real click focuses the switch first
  ok((await cookiePosts()).length === 1, '只发了一条 browserCookies 请求');
  const first = (await cookiePosts())[0];
  ok(first.hostID === '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11' && first.allowThirdParty === false && Object.keys(first).length === 3, '请求是 {type:browserCookies, hostID:这台宿主, allowThirdParty:false}');
  await sleep(150);
  s = await swState();
  ok(s.checked === 'true', '壳还没回答：开关没有被本地乐观改成关');
  await ev(`window.__hold = false; window.__held.splice(0).forEach((f) => f()); 0`);
  await until(`${SW}?.getAttribute('aria-checked') === 'false'`, '壳回答之后开关变成关');
  s = await swState();
  ok(s.disabled === 'false' && /Safari/.test(s.hint) && /第三方 Cookie 被阻止/.test(s.hint), '关着时说明像 Safari 一样阻止，并点出用户看到的提示：' + s.hint);
  ok(s.focused, '重绘之后焦点仍在这个开关上');
  await shot('blocked');

  console.log('4. 键盘 Space 再请求回来');
  await ev(`${SW}.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true, cancelable: true })); 0`);
  await until(`${SW}?.getAttribute('aria-checked') === 'true'`, '开关回到开');
  const posts = await cookiePosts();
  ok(posts.length === 2 && posts[1].allowThirdParty === true, '第二条请求是 allowThirdParty:true');

  console.log('5. 壳做不到：关着、禁用、写明原因，点击不再发请求');
  for (const [status, reason] of [['unsupported', /没有提供放开的开关/], ['failed', /没有生效/]]) {
    await ev(`window.__answer({ allowThirdParty: true, status: ${JSON.stringify(status)} }); 0`);
    await until(`${SW}?.getAttribute('aria-disabled') === 'true'`, `${status}：开关被禁用`);
    s = await swState();
    ok(s.checked === 'false', `${status}：不显示成「开」（数据存储实际还在阻止）`);
    ok(reason.test(s.hint) && /系统浏览器/.test(s.hint), `${status}：写明原因并给出替代办法：` + s.hint);
    const before = (await cookiePosts()).length;
    await ev(`${SW}.click(); ${SW}.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })); 0`);
    await sleep(150);
    ok((await cookiePosts()).length === before, `${status}：点击和回车都不发请求`);
  }
  await shot('unsupported');

  console.log('6. 设置关着时壳回答：下次打开看到的是最新状态');
  await closeSettings();
  await ev(`window.__answer({ allowThirdParty: false, status: 'applied' }); 0`);
  await openBrowserSettings();
  s = await swState();
  ok(s.checked === 'false' && s.disabled === 'false', '重新打开设置后显示壳的最新状态（关、可操作）');
  await closeSettings();

  console.log('7. 防止 Mac 休眠：三模式、Agent 状态上报、状态栏快速关闭');
  const AW = `document.querySelector('#settings [data-key="keepAwake"]')`;
  const AW_AUTO = `document.querySelector('#settings [data-key="keepAwake:auto"]')`;
  const AW_ON = `document.querySelector('#settings [data-key="keepAwake:on"]')`;
  const AW_OFF = `document.querySelector('#settings [data-key="keepAwake:off"]')`;
  const SB_AWAKE = `document.querySelector('#statusbar [data-key="keepAwake"]')`;
  const awakePosts = () => ev(`window.__posts.filter((p) => p.type === 'keepAwake')`);
  const pagePosts = () => ev(`window.__posts.filter((p) => p.type === 'keepAwake' && typeof p.online === 'boolean')`);
  const modePosts = () => ev(`window.__posts.filter((p) => p.type === 'keepAwake' && typeof p.mode === 'string')`);
  const openAgentSettings = async () => {
    ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
    await until(settingsOpen, '设置页可见');
    await ev(`document.querySelector('#settings .settings-tab[data-cat="agent"]').click(); 0`);
    await until(`document.querySelector('#settings-panel-agent')?.hidden === false`, 'Agent 分类可见');
  };
  await openAgentSettings();
  ok(await ev(`${AW} === null && !!document.querySelector('#settings-panel-agent [data-key="uiAgentTools"]')`), '没有 keepAwake 状态（旧壳）时没有这一行，原有开关仍在');
  await ev(`window.__savedBridge = window.webkit; delete window.webkit; 0`);
  await closeSettings(); await openAgentSettings();
  ok(await ev(`${AW} === null`), '普通浏览器没有 Mac 壳时不显示防休眠设置');
  await ev(`window.webkit = window.__savedBridge; 0`);
  await closeSettings(); await openAgentSettings();

  await ev(`window.__awake({ mode: 'auto', active: false }); 0`);
  await until(`${AW_AUTO}?.getAttribute('aria-pressed') === 'true'`, '壳推送后出现设置，默认是 Agent 运行时（自动）');
  ok(await ev(`${AW}.getAttribute('role') === 'group' && ${AW}.getAttribute('aria-label') === '防止 Mac 休眠'`), '三模式组的角色和名称正确');
  ok(await ev(`${AW_ON}?.textContent === '始终' && ${AW_OFF}?.textContent === '关闭'`), '另外两项是始终和关闭');
  await ev(`window.__marker = document.querySelector('#settings-panel-agent [data-key="uiAgentTools"]'); ${AW_ON}.focus(); ${AW_ON}.click(); 0`);
  ok(JSON.stringify(await modePosts()) === JSON.stringify([{ hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', type: 'keepAwake', mode: 'on' }]), '选择始终只发一条 keepAwake mode 请求');
  ok(await ev(`${AW_AUTO}.getAttribute('aria-pressed') === 'true'`), '壳回答之前不乐观切换模式');
  // Another shell setting (or startup settings sync) may legitimately render
  // Settings between two driver calls. Judge only the keepAwake push: capture
  // the sibling immediately before it in the same browser task.
  await ev(`window.__answer(window.loomNative.browserCookies[window.loomNative.hostID]); 0`);
  const awakeRefresh = await ev(`(() => {
    const sibling = document.querySelector('#settings-panel-agent [data-key="uiAgentTools"]');
    const focused = document.activeElement === ${AW_ON};
    window.__awake({ mode: 'on', active: true });
    return { focused, focusKept: document.activeElement === ${AW_ON}, siblingKept: sibling.isConnected };
  })()`);
  await until(`${AW_ON}?.getAttribute('aria-pressed') === 'true'`, '壳回答后切到始终');
  ok(awakeRefresh.focused && awakeRefresh.focusKept && awakeRefresh.siblingKept, '只换这一行，焦点和其它控件都保留');
  await until(`!!${SB_AWAKE}`, '真实 active 时状态栏低调显示保持唤醒中');
  await shot('keep-awake-on');
  await ev(`${SB_AWAKE}.click(); 0`);
  ok((await modePosts()).at(-1).mode === 'off', '状态栏一键发送关闭');
  await ev(`window.__awake({ mode: 'off', active: false }); 0`);
  await until(`!${SB_AWAKE}`, '壳释放后状态栏提示消失');
  await until(`${AW_OFF}?.getAttribute('aria-pressed') === 'true'`, '设置同步到关闭');

  await ev(`window.__awake({ mode: 'auto', active: false }); 0`);
  await until(`${AW_AUTO}?.getAttribute('aria-pressed') === 'true'`, '恢复自动模式');
  const beforeStates = (await pagePosts()).length;
  await ev(`(() => {
    __loom.app.agentsByWs.clear();
    __loom.app.agentsByWs.set('awake-e2e', [{ run: 'idle-awake-e2e', ws: 'awake-e2e', state: 'waiting' }]);
    __loom.bus.emit('agents');
  })()`);
  await until(`window.__posts.filter((p) => p.type === 'keepAwake' && p.online === true && p.working === false).length >= 1`, '全部等待你回答：上报 working=false');
  await ev(`(() => { __loom.app.agentsByWs.set('awake-e2e', [{ run: 'work-awake-e2e', ws: 'awake-e2e', state: 'working' }]); __loom.bus.emit('agents'); })()`);
  await until(`window.__posts.filter((p) => p.type === 'keepAwake' && p.online === true && p.working === true).length >= 1`, 'Agent 开始工作：上报 working=true');
  await ev(`window.__awake({ mode: 'auto', active: true }); 0`);
  await until(`!!${SB_AWAKE}`, '自动模式保持唤醒时状态栏出现');
  await ev(`window.__awake({ mode: 'auto', active: true }); __loom.bus.emit('agents'); 0`);
  const afterWorking = (await pagePosts()).length;
  ok(afterWorking > beforeStates && (await pagePosts()).length === afterWorking, '相同 Agent 状态不重复发 bridge 消息');
  await ev(`(() => { __loom.app.agentsByWs.set('awake-e2e', [{ run: 'wait-awake-e2e', ws: 'awake-e2e', state: 'waiting' }]); __loom.bus.emit('agents'); })()`);
  await until(`window.__posts.filter((p) => p.type === 'keepAwake' && p.online === true && p.working === false).length >= 2`, '全部等你回答后再次上报释放');
  await ev(`window.__awake({ mode: 'auto', active: false }); 0`);
  await until(`!${SB_AWAKE}`, '自动模式释放后提示消失');

  const postMac = (body) => ev(`fetch('/__mock/mac/activity', { method: 'POST', headers: { 'content-type': 'application/json', authorization: 'Bearer ${info.token}' }, body: ${JSON.stringify(JSON.stringify(body))} }).then((r) => r.json())`);
  await postMac({ type: 'macActivity', id: 9101, run: 'phone-awake-e2e', op: 'phone.tap' });
  await until(`window.__posts.filter((p) => p.type === 'keepAwake' && p.phone === true && p.working === false).length >= 1`, 'Agent 手机命令开始：上报 phone=true');
  await ev(`window.__awake({ mode: 'auto', active: true, reason: 'Agent 正在操控手机' }); 0`);
  await until(`${SB_AWAKE}?.title.includes('Agent 正在操控手机，已阻止睡眠（屏幕可熄灭）')`, '状态栏写明手机操控原因且允许熄屏');
  await postMac({ type: 'phoneControl', active: true });
  await postMac({ type: 'macActivity', id: 9101, run: 'phone-awake-e2e', op: 'phone.tap', done: true, ok: true });
  await sleep(200);
  ok((await pagePosts()).at(-1).phone === true, 'Agent 命令结束后用户接管仍保持 phone=true');
  await postMac({ type: 'phoneControl', active: false });
  await until(`(() => { const p = window.__posts.filter((p) => p.type === 'keepAwake' && typeof p.online === 'boolean').at(-1); return p && p.phone === false && p.browser === false && p.working === false; })()`, '手机命令与接管都结束后上报释放');

  await ev(`(() => { const old = __loom.app.settings.browserAutoOpen; __loom.app.settings.browserAutoOpen = false; __loom.browser._debug.onEvent({ type: 'browserActivity', ws: __loom.app.wsId, run: 'browser-awake-e2e', tab: 't-browser', op: 'click' }); __loom.app.settings.browserAutoOpen = old; })()`);
  await until(`window.__posts.filter((p) => p.type === 'keepAwake' && p.browser === true && p.working === false).length >= 1`, 'Agent 浏览器命令：上报 browser=true');
  await ev(`window.__awake({ mode: 'auto', active: true, reason: 'Agent 正在操控浏览器' }); 0`);
  await until(`${SB_AWAKE}?.title === 'Agent 正在操控浏览器，已阻止睡眠（屏幕可熄灭）；点击关闭防休眠'`, '状态栏写明浏览器原因与可熄屏');
  ok(await ev(`document.querySelectorAll('#statusbar [data-key="keepAwake"]').length === 1`), '手机/浏览器/Agent 原因只显示一个状态项');

  await postMac({ type: 'phoneControl', active: true });
  await ev(`(() => { __loom.app.agentsByWs.set('awake-e2e', [{ run: 'work-awake-e2e', ws: 'awake-e2e', state: 'working' }]); __loom.bus.emit('agents'); })()`);
  await until(`window.__posts.some((p) => p.type === 'keepAwake' && p.working === true && p.phone === true && p.browser === true)`, 'Agent 工作、手机与浏览器原因同时上报');
  await ev(`window.__awake({ mode: 'auto', active: true, reason: 'Agent 正在工作、Agent 正在操控手机、Agent 正在操控浏览器' }); 0`);
  await until(`${SB_AWAKE}?.title.includes('Agent 正在工作、Agent 正在操控手机、Agent 正在操控浏览器')`, '三种原因合并显示且不重复');
  ok(await ev(`document.querySelector('#settings [data-row="keepAwake"] small').textContent.includes('手机或 Argo 内置浏览器')`), '设置说明 auto 包含手机/浏览器操控');
  ok(await ev(`document.querySelector('#settings [data-row="keepAwake"] small').textContent.includes('合上笔记本盖子且没有外接显示器')`), '设置说明合盖仍按系统策略睡眠');
  ok((await pagePosts()).every((p) => typeof p.phone === 'boolean' && typeof p.browser === 'boolean'), '每次页面状态上报都带 phone/browser 布尔值');
  ok((await awakePosts()).every((p) => p.hostID === '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11'), '所有 keepAwake 消息都带当前页面 hostID 路由信封');
  await closeSettings();

  console.log('8. 网页休眠开关：壳推送才出现，点击只发请求，回答后才变');
  const SL = `document.querySelector('#settings [data-key="browserSleep"]')`;
  await openBrowserSettings();
  ok(await ev(`${SL} === null`), '没有 browserSleep 状态（旧壳）时没有这一行');
  await closeSettings();
  await ev(`window.__sleep({ enabled: true }); 0`);
  await openBrowserSettings();
  ok(await ev(`${SL}?.getAttribute('aria-checked') === 'true' && ${SL}.getAttribute('aria-label') === '长时间未显示的网页休眠'`), '默认开，名称正确');
  ok(await ev(`/再次打开会重新加载/.test(${SL}.closest('.set-row').querySelector('small').textContent)`), '说明写了再次打开会重新加载');
  await ev(`${SL}.click(); 0`);
  ok(JSON.stringify(await ev(`window.__posts.filter((p) => p.type === 'browserSleep')`)) === JSON.stringify([{ hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', type: 'browserSleep', enabled: false }]), '点击只发一条 {type:browserSleep, enabled:false}');
  await sleep(150);
  ok(await ev(`${SL}.getAttribute('aria-checked') === 'true'`), '壳还没回答：开关不动');
  await ev(`window.__sleep({ enabled: false }); 0`);
  await until(`${SL}?.getAttribute('aria-checked') === 'false'`, '壳回答之后开关变成关');
  await closeSettings();
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  if (errors.length) console.error('页面错误：\n' + errors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await engine.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（browser-cookies）失败' : `E2E（browser-cookies）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
