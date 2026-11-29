#!/usr/bin/env node
// a11y_keys (K-01, K-02, R-01/R-02) against web/dev/mock.mjs in a private
// HOME and headless Chromium, with the Mac shell's page-side entry points
// (navigator.platform, window.loomNative, window.webkit) simulated:
//   K-01  while a confirm dialog is open, window.loom.command (the Mac menu's
//         entry) and a real ⌘W are consumed and act on nothing behind it: no
//         second dialog, no new terminal, no tab switch; after the dialog the
//         same entry works again.
//   K-02  ⌘↑/⌘↓ (Ctrl+Shift+↑/↓ off Mac) in the Agent composer, a browser
//         pane's address bar and the sidebar filter stay with the field
//         (not prevented, no command-block jump); in the terminal they jump.
//   R-01/R-02  the status bar is not a live region; one hidden live region
//         speaks a link change and an Agent starting to wait / failing, once
//         per window, and never RTT.
//   FT8-05  使用说明 opens at once from the Mac menu entry (loom.command) and
//         from the palette, shows this platform's shortcuts from the command
//         table, never stacks, and Esc gives focus back.
//
//   node web/dev/e2e-a11y-keys.mjs [--shots DIR]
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
const SHOTS = opt('--shots') || '';
const W = 1440, H = 900;
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-a11y-keys-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) });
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
// The platform for this load comes from sessionStorage so one page can run
// the Mac pass and then the Linux pass. Mac also gets the shell's entry points.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  if (window !== window.top) return;
  const plat = sessionStorage.getItem('e2e-platform') || 'MacIntel';
  Object.defineProperty(navigator, 'platform', { configurable: true, get: () => plat });
  // loomNative.hostID identifies the dev-machine daemon and is independent of
  // the Mac native bridge (window.webkit) and navigator.platform. The non-Mac
  // pass keeps the same host so host-scoped panes (the browser split) restore
  // as the same host viewed from a plain browser; it drops only the webkit
  // bridge/shell caps below, which is what makes the pass non-Mac.
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', connection: 'live', rtt: 38 };
  if (plat !== 'MacIntel') return;
  window.loom = { shell: { build: 1264, caps: ['browser.find', 'browser.zoom', 'browser.history'] } };
  window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } };
})()` });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(60);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
// CDP modifier bits: Alt 1, Ctrl 2, Meta 4, Shift 8.
const KEYS = { ArrowUp: ['ArrowUp', 38], ArrowDown: ['ArrowDown', 40], w: ['KeyW', 87], Enter: ['Enter', 13], Escape: ['Escape', 27] };
async function press(k, modifiers) {
  const [code, vk] = KEYS[k];
  await ev(`window.__lastKey = null`);
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
  await sleep(120);
  return ev(`window.__lastKey`);
}
const pane = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
const dialogs = `document.querySelectorAll('#overlays .dialog').length`;
const termCount = `__loom.app.terms.size`;

// One command block in a pane, and a spy on its jumps (both reset by a reload).
async function withBlock(id) {
  await apiPost(`/__mock/terminals/${id}/output`, { data: 'a11y-keys output line\r\n' });
  await until(`(() => { const b = ${pane(id)}?.blocks; return !!b && (b.pos === null || b.pos > 0); })()`, `${id} 收到输出`);
  await ev(`(() => { const p = ${pane(id)}, b = p.blocks;
    b.onBlock({ seq: 900, state: 'done', exit: 0, command: 'echo a11y', start: b.pos ?? 1, cwd: '/' });
    window.__jumps ||= [];
    if (!b.__spied) { const orig = b.jump; b.jump = function (d) { window.__jumps.push([p.id, d]); return orig.call(this, d); }; b.__spied = true; }
  })()`);
  await until(`${pane(id)}.blocks.targets().length > 0`, `${id} 有可跳转的命令块`);
}
const jumps = () => ev(`(window.__jumps || []).length`);

// FT8-05: `open` runs in the page and must leave the guide on screen
// synchronously (bundled, no loading state).
const guide = `[...document.querySelectorAll('#overlays .dialog')].find((d) => d.querySelector('h2')?.textContent === '使用说明')`;
async function guideCheck(how, open, wantKey, mac) {
  ok(await ev(`(() => { ${open}; return !!${guide}; })()`), `${how}：使用说明当场打开，没有加载态`);
  await shot('guide-' + (mac ? 'mac' : 'other'));
  const view = await ev(`(() => { const d = ${guide}; return {
    rows: [...d.querySelectorAll('.guide-keys tr')].map((r) => [r.cells[0].textContent, r.cells[1].textContent]),
    text: d.textContent, sections: d.querySelectorAll('section h3').length, figure: d.querySelector('.guide-figure')?.getAttribute('aria-hidden') }; })()`);
  ok(view.rows.length === 10 && view.rows.every(([t, k]) => t && k), `10 个常用快捷键都有名字和按键（${view.rows.map((r) => r.join(' ')).join('，')}）`);
  ok(view.rows.find(([t]) => t === '切换上下文…')?.[1] === wantKey, `切换上下文显示 ${wantKey}`);
  ok(view.sections === 4 && view.figure === 'true', '四节，概念图对读屏隐藏（定义列表承载同样内容）');
  ok(!view.text.includes('开发机') && view.text.includes('「Argo › 体检…」'), '没有「开发机」，体检入口写明菜单');
  ok(view.text.includes('普通的 Ctrl+字母留给 shell') === !mac, mac ? 'Mac 上不显示 Ctrl 说明' : '非 Mac 显示终端里 Ctrl 的说明');
  ok(await ev(`(() => { window.loom.command('userGuide'); return document.querySelectorAll('#overlays .dialog').length; })()`) === 1, '已打开时再触发不叠第二层');
  await press('Escape', 0);
  await until(`${dialogs} === 0`, 'Esc 关闭使用说明');
  // From the palette the dialog opens after the palette closed; only the menu entry has a focus to give back.
  if (mac) ok(await ev(`document.activeElement === ${pane(shell.id)}.term.textarea`), '焦点回到打开前的终端');
}

let failed = null;
let shell, agentId, runId;
try {
  const ws = await createProjectFixture(apiPost, 'a11y', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const ctx = 'root:' + roots.web;
  shell = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.web, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'plain', context: ctx });

  async function load(platform) {
    await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
    if (await ev(`sessionStorage.getItem('e2e-platform') || 'MacIntel'`) !== platform) {
      await ev(`sessionStorage.setItem('e2e-platform', ${JSON.stringify(platform)})`);
      return load(platform);
    }
    await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
    await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
    await until(`!!${pane(shell.id)}?.el?.isConnected`, '终端窗格挂载');
    await ev(`window.addEventListener('keydown', (e) => { window.__lastKey = { key: e.key, prevented: e.defaultPrevented, target: e.target.className || e.target.tagName }; }, true)`);
    ok(await ev(`__loom.isMac`) === (platform === 'MacIntel'), `平台：${platform}`);
  }

  // ---------------- Mac pass ----------------
  await load('MacIntel');

  console.log('K-01 对话框打开时，菜单命令与快捷键不作用于后面');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
  const before = await ev(termCount);
  const tabBefore = await ev(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active`);
  ok(await ev(`window.loom.command('closeTab')`) === true, 'loom.command(closeTab) 被页面处理');
  await until(`${dialogs} === 1`, '「结束并关闭？」确认框打开');
  await shot('confirm-open');
  // FT61-03: the real ⌘W confirmation starts on 「取消」 and its text is the description a screen reader reads.
  ok(await ev(`document.activeElement?.closest('#overlays .dialog footer') !== null && document.activeElement.textContent === '取消'`), '「结束并关闭？」初始焦点在「取消」，不在标题栏 ×');
  ok(await ev(`(() => { const d = document.querySelector('#overlays .dialog'); const body = document.getElementById(d.getAttribute('aria-describedby') || ''); return !!body && body === d.querySelector('.body') && body.textContent.trim().length > 0; })()`), '确认框正文是 aria-describedby');
  ok(await ev(`window.loom.command('closeTab')`) === true, '确认框打开时再触发 closeTab：返回 true（Mac 壳不会回落去关窗口）');
  await sleep(300);
  ok(await ev(dialogs) === 1, '没有叠出第二层确认框');
  ok(await ev(`window.loom.command('newTerminal')`) === true, '确认框打开时 newTerminal 被吃掉');
  ok(await ev(`window.loom.command('focusTab1')`) === true, '确认框打开时 focusTab1 被吃掉');
  await sleep(600);
  ok(await ev(termCount) === before, `对话框后面没有多出终端（${before}）`);
  ok(await ev(`__loom.app.ui.contexts[${JSON.stringify(ctx)}].active`) === tabBefore, '对话框后面没有切换标签');
  await press('w', 4);
  await sleep(300);
  ok(await ev(dialogs) === 1, '确认框打开时按 ⌘W 也不叠第二层');
  ok(await ev(`document.activeElement?.closest('.dialog') !== null`), '焦点仍在确认框里');
  // The dialog's own buttons keep working.
  await ev(`[...document.querySelectorAll('#overlays .dialog footer .btn')].find((b) => b.textContent === '取消').click()`);
  await until(`${dialogs} === 0`, '取消关闭确认框');
  ok(!!(await ev(`${pane(shell.id)}?.el?.isConnected`)), '取消后终端还在');
  ok(await ev(`window.loom.command('newTerminal')`) === true, '对话框关闭后 newTerminal 照常');
  await until(`${termCount} === ${before + 1}`, '对话框关闭后菜单命令照常新建终端');

  console.log('FT8-05 使用说明（Mac 菜单入口）');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
  await until(`document.activeElement === ${pane(shell.id)}.term.textarea`, '终端获得焦点');
  await guideCheck('loom.command(userGuide)', `window.loom.command('userGuide')`, '⌘K', true);

  console.log('K-02 输入框里的 ⌘↑/⌘↓ 留给输入框');
  const agent = await ev(`(async () => { const t = await __loom.term.newAgent('claude', ${JSON.stringify(roots.web)}); return t && t.id; })()`);
  agentId = agent;
  runId = (await apiGet(`/api/terminals/${agentId}`)).agent.run;
  await until(`!!${pane(agentId)}?.el?.isConnected`, 'Agent 窗格挂载');
  await withBlock(shell.id);
  await withBlock(agentId);
  await ev(`__loom.bus.emit('open-url', { url: 'https://console.example.com/a', force: 'argo', ctx: ${JSON.stringify(ctx)}, key: ${JSON.stringify('terminal:' + shell.id)} })`);
  await until(`!!__loom.browser._debug.panes.size && !!__loom.browser._debug.panes.values().next().value.addr?.isConnected`, '浏览器窗格（地址栏）出现');

  async function keysStay(MOD, label) {
    // Control: the terminal takes the key (so the next asserts are not vacuous).
    await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
    await until(`document.activeElement === ${pane(shell.id)}.term.textarea`, '终端获得焦点');
    let n = await jumps();
    const k0 = await press('ArrowUp', MOD);
    ok(k0?.prevented === true && await jumps() === n + 1, `${label}↑ 在终端里跳到上一条命令`);

    await ev(`__loom.term.focusTerminal(${JSON.stringify(agentId)})`);
    await until(`document.activeElement === ${pane(agentId)}.term.textarea`, 'Agent 终端获得焦点');
    if (!(await ev(`!!${pane(agentId)}.el.querySelector('.dq-input')`))) ok(await ev(`window.loom.command('agentComposer')`) === true, '打开 Agent 多行输入框');
    await until(`!!${pane(agentId)}.el.querySelector('.dq-input')`, 'Agent 多行输入框出现');
    const fields = [
      ['Agent 多行输入框', `(() => { const t = ${pane(agentId)}.el.querySelector('.dq-input'); t.value = '第一行\\n第二行'; t.focus(); t.setSelectionRange(5, 5); return document.activeElement === t; })()`],
      // The browser pane shares the shell's tab: show that tab first.
      ['地址栏', `(() => { __loom.term.focusTerminal(${JSON.stringify(shell.id)}); const a = __loom.browser._debug.panes.values().next().value.addr; a.focus(); return document.activeElement === a; })()`],
      ['筛选框', `(() => { const s = document.querySelector('.sb-search input'); s.focus(); return document.activeElement === s; })()`],
    ];
    // A11Y_FIELD=<name> checks one field only (mutation runs: see each one go red).
    for (const [name, focus] of fields.filter(([n]) => !process.env.A11Y_FIELD || n === process.env.A11Y_FIELD)) {
      ok(await ev(focus), `${name} 获得焦点`);
      for (const dir of ['ArrowUp', 'ArrowDown']) {
        n = await jumps();
        const k = await press(dir, MOD);
        ok(k && k.prevented === false && await jumps() === n, `${name}：${label}${dir === 'ArrowUp' ? '↑' : '↓'} 没被截获（未 preventDefault，没有跳命令）`);
      }
    }
    await shot(`text-keys-${label}`);
  }
  await keysStay(4, '⌘');

  console.log('R-01/R-02 状态栏不是 live region；隐藏 live region 只播连接与 Agent 状态');
  // Page load, the workspace's sockets connecting and the context switch are
  // not a disconnect, and Agents already present are the baseline.
  ok(await ev(`document.getElementById('sb-live')?.textContent`) === '', '载入与切换上下文时 live region 什么都没播');
  ok(await ev(`!document.querySelector('#statusbar').hasAttribute('role') && !document.querySelector('#statusbar').hasAttribute('aria-live')`), '状态栏不再是 role=status');
  ok(await ev(`(() => { const l = document.getElementById('sb-live'); return !!l && l.getAttribute('role') === 'status' && l.getAttribute('aria-live') === 'polite' && !l.closest('#statusbar') && l.classList.contains('sr-only') && !l.querySelector('button'); })()`), '状态栏外有一个隐藏的 polite live region，里面没有按钮');
  await ev(`window.__spoken = []; new MutationObserver(() => { const t = document.getElementById('sb-live').textContent; if (t) window.__spoken.push(t); }).observe(document.getElementById('sb-live'), { childList: true, characterData: true, subtree: true })`);
  const spoken = () => ev(`window.__spoken.slice()`);
  const native = (detail) => ev(`window.dispatchEvent(new CustomEvent('loom:native', { detail: ${JSON.stringify(detail)} }))`);
  for (const ms of [41, 57, 63, 120]) { await native({ type: 'rtt', ms }); await sleep(120); }
  ok(await ev(`document.querySelector('#statusbar .rtt')?.textContent`) === '120 ms', '状态栏显示了新的 RTT');
  ok((await spoken()).length === 0, 'RTT 变化不播报');

  // The repeat window is wall time (5 s). On a loaded machine each sequence
  // below can take longer than that (int44), so the page's clock stands still
  // while one runs: the window is the input here, not the machine's speed.
  const freezeClock = () => ev(`(() => { const t = Date.now(); window.__realNow ||= Date.now; Date.now = () => t; })()`);
  const thawClock = () => ev(`Date.now = window.__realNow`);
  await freezeClock();
  await native({ type: 'connection', state: 'unknown', attempt: 1, max: 3, message: '开发机无响应' });
  await until(`window.__spoken.length === 1`, '断开播报');
  ok((await spoken())[0] === '与远程断开，正在重连', '断开：「与远程断开，正在重连」');
  await native({ type: 'connection', state: 'unknown', attempt: 2, max: 3 });
  await sleep(400);
  ok((await spoken()).length === 1, '重连次数变化不重复播报');
  await native({ type: 'connection', state: 'live' });
  await until(`window.__spoken.length === 2`, '恢复播报');
  ok((await spoken())[1] === '已连接', '恢复：「已连接」');
  // Far enough apart that the status bar renders each one (it batches a burst).
  await native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  await until(`document.querySelector('#statusbar').textContent.includes('重新连接中')`, '状态栏显示重连中');
  await native({ type: 'connection', state: 'live' });
  await until(`document.querySelector('#statusbar').textContent.includes('已连接')`, '状态栏显示已连接');
  await sleep(300);
  ok((await spoken()).length === 2, '5 秒内的同一次断开/恢复不重复播报：' + JSON.stringify(await spoken()));
  await thawClock();

  const card = `__loom.app.agents.get(${JSON.stringify(runId)})`;
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'working' });
  await until(`${card}?.state === 'working'`, 'Agent 运行中');
  await sleep(300);
  const base = (await spoken()).length;
  await freezeClock();
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'waiting' });
  await until(`window.__spoken.length === ${base + 1}`, 'Agent 等你回答播报');
  const asked = (await spoken())[base];
  ok(asked.endsWith(' 等你回答'), `Agent 进入等你回答：「${asked}」`);
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'working' });
  await until(`${card}?.state === 'working'`, 'Agent 回到运行中');
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'waiting' });
  await until(`${card}?.state === 'waiting'`, 'Agent 又等你回答');
  await sleep(400);
  ok((await spoken()).length === base + 1, '5 秒内同一个 Agent 再次等你回答不重复播报：' + JSON.stringify(await spoken()));
  await thawClock();
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'error' });
  await until(`window.__spoken.length === ${base + 2}`, 'Agent 出错播报');
  ok((await spoken())[base + 1].endsWith(' 出错'), `Agent 出错：「${(await spoken())[base + 1]}」`);
  // FT61-01: a finished turn is spoken with its reply summary, also while the user looks at that Agent.
  ok((await fetch(`${BASE}/__mock/agents/${runId}/state`, { method: 'POST', headers: AUTH, body: JSON.stringify({ state: 'done', reply: 7 }) })).status === 400, 'mock 状态钩子拒绝非字符串 reply');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(agentId)})`);
  await until(`document.activeElement?.closest('.pane')?.dataset.pane === ${pane(agentId)}.key`, '焦点在这个 Agent 的终端');
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'working' });
  await until(`${card}?.state === 'working'`, 'Agent 再次运行');
  const reply = '已修好登录超时：会话过期后自动刷新令牌，并补了两条回归测试，覆盖并发刷新和离线恢复两种情况，另外顺手清理了旧的重试逻辑和两处日志';
  await apiPost(`/__mock/agents/${runId}/state`, { state: 'done', reply });
  await until(`window.__spoken.length === ${base + 3}`, 'Agent 完成播报');
  const fin = (await spoken())[base + 2];
  ok(fin.endsWith(' 完成：' + Array.from(reply).slice(0, 60).join('') + '…'), `Agent 完成，念回答摘要前 60 字：「${fin}」`);
  ok((await spoken()).every((t) => !/ms|毫秒|CPU|内存/.test(t)), '播报里没有 RTT/CPU/内存');
  await shot('live-region');

  // ---------------- Linux pass: Ctrl+Shift+↑/↓ ----------------
  console.log('K-02（非 Mac）Ctrl+Shift+↑/↓');
  await load('Linux x86_64');
  await until(`!!${pane(agentId)}?.el?.isConnected`, 'Agent 窗格挂载');
  await withBlock(shell.id);
  await withBlock(agentId);
  await until(`!!__loom.browser._debug.panes.size && !!__loom.browser._debug.panes.values().next().value.addr?.isConnected`, '浏览器窗格（地址栏）恢复');
  await keysStay(2 | 8, 'Ctrl+Shift+');

  console.log('FT8-05 使用说明（非 Mac，命令面板）');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(shell.id)})`);
  await until(`document.activeElement === ${pane(shell.id)}.term.textarea`, '终端获得焦点');
  await ev(`window.loom.command('commandPalette')`);
  await until(`!!document.querySelector('.palette input')`, '命令面板打开');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = '>使用说明'; i.dispatchEvent(new Event('input')); })()`);
  await until(`document.querySelector('.palette li[aria-selected="true"]')?.getAttribute('aria-label') === '使用说明'`, '命令面板第一项是「使用说明」');
  await guideCheck('命令面板回车', `document.querySelector('.palette input').dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))`, 'Ctrl+Alt+K', false);

  ok(errors.length === 0, '没有页面错误' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('FAIL', e.message);
  if (errors.length) console.error(errors.join('\n'));
  await shot('failure').catch(() => {});
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
}
console.log(failed ? `E2E（a11y-keys）失败（${checks.length} 项通过后）` : `E2E（a11y-keys）通过（${checks.length} 项断言）`);
process.exit(failed ? 1 : 0);
