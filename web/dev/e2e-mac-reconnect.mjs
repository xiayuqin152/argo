#!/usr/bin/env node
// MAC-04 / N11: the page side of a Mac shell reconnect. The shell no longer
// covers a loaded page with its full-window overlay; it sends its status
// ({type:"shellStatus"}) and the link state, and the page
//
//   1. keeps the old terminal output on screen and selectable (no layout shift),
//   2. shows the status in a strip over the title bar row, after 2 s for a
//      transient step (a one-second blip shows nothing) and at once for 3/3,
//      in the status-bar colours, with 「重新连接」 only when the shell asks,
//   3. sends no terminal input while the link is down and says so,
//   4. lets the sidebar switch workspaces (reads still work),
//   5. hides the strip when the link is live and typing works again.
//
//   node web/dev/e2e-mac-reconnect.mjs [--shots DIR]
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-mac-reconnect-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });

// A current Mac shell: message handler, Mac platform, live link at load.
await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
  try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
  window.__posts = [];
  window.__writes = [];
  const realFetch = window.fetch.bind(window);
  window.fetch = (input, init = {}) => {
    const method = (init.method || 'GET').toUpperCase();
    if (method !== 'GET') window.__writes.push(method + ' ' + String(input));
    return realFetch(input, init);
  };
  window.loomNative = { hostID: '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11', connection: 'live' };
  window.webkit = { messageHandlers: { loom: { postMessage: (m) => { window.__posts.push(JSON.parse(JSON.stringify(m))); } } } };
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
const native = (detail) => ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:${JSON.stringify(detail)}})); 0`);
const strip = () => ev(`(() => { const el = document.getElementById('link-strip'); if (!el) return null;
  const r = el.getBoundingClientRect(); const b = el.querySelector('.ls-retry');
  return { hidden: el.hidden, kind: el.dataset.kind || '', text: el.querySelector('.ls-text').textContent, title: el.title,
    top: r.top, height: r.height, left: r.left, color: getComputedStyle(el).color, retry: !!b && !b.hidden,
    retryRight: b && !b.hidden ? b.getBoundingClientRect().left : 0 }; })()`);
const centerRect = () => ev(`(() => { const r = document.getElementById('center').getBoundingClientRect(); return [r.top, r.height, r.width].join(','); })()`);
const screenText = () => ev(`(() => { const t = __loom.term.focusedPane()?.term; if (!t) return '';
  const b = t.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += (b.getLine(i)?.translateToString(true) || '') + '\\n'; return s; })()`);
const statusColor = (name) => ev(`(() => { const d = document.createElement('span'); d.style.color = 'var(${name})'; document.body.append(d);
  const c = getComputedStyle(d).color; d.remove(); return c; })()`);

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'reconnect', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  const ws2 = await createProjectFixture(apiPost, 'other', [roots.web], { focus: [roots.web] });
  const t = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.api, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'rc', context: 'root:' + roots.api });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}&ws=${encodeURIComponent(ws.id)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await until(`!!__loom.term.focusedPane()?.sock?.open`, '终端已连上');
  await apiPost(`/api/terminals/${t.id}/input`, { data: 'echo OLD-OUTPUT-42\r' });
  const waitScreen = async (needle) => {
    const t0 = Date.now();
    while (Date.now() - t0 < 15000) { if ((await screenText()).includes(needle)) return; await sleep(50); }
    throw new Error('等待超时：屏幕出现 ' + needle);
  };
  await waitScreen('OLD-OUTPUT-42');
  ok(await ev(`document.documentElement.classList.contains('loom-mac')`), '页面在 Mac 壳里');
  ok((await strip())?.hidden === true, '连接正常时没有状态条');
  const layoutBefore = await centerRect();

  console.log('1. 一秒内恢复的抖动不出现状态条');
  await native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  await native({ type: 'shellStatus', text: '与开发机的连接断开（1/3），自动重连中…\n心跳超时', busy: true, retry: false });
  await sleep(900);
  ok((await strip()).hidden, '900 ms 时仍不显示');
  await native({ type: 'connection', state: 'live' });
  await sleep(1500);
  ok((await strip()).hidden, 'link live 后不再显示（没有闪一下）');

  console.log('2. 持续断开：顶部状态条，旧内容可读可选，布局不变');
  await native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  await native({ type: 'shellStatus', text: '与开发机的连接断开（1/3），自动重连中…\n心跳超时', busy: true, retry: false });
  await until(`!document.getElementById('link-strip').hidden`, '2 s 后出现状态条', 5000);
  const s1 = await strip();
  ok(s1.top === 0 && s1.height === 28 && s1.left === 78, `状态条在标题栏一行（top ${s1.top} h ${s1.height} left ${s1.left}）`);
  ok(s1.kind === 'busy' && s1.color === await statusColor('--status-warn'), `重连中用 --status-warn（${s1.color}）`);
  ok(s1.text.startsWith('与开发机的连接断开（1/3），自动重连中…') && s1.text.includes('恢复前输入和操作不会发送'), `文案沿用壳的句子并提示不能输入：${s1.text}`);
  ok(s1.title.includes('心跳超时'), '完整原因在 title');
  ok(!s1.retry, '自动重连中没有「重新连接」按钮');
  ok(await centerRect() === layoutBefore, '终端区域位置和大小不变');
  ok((await screenText()).includes('OLD-OUTPUT-42'), '旧输出仍在屏幕上');
  ok(await ev(`(() => { const t = __loom.term.focusedPane().term; t.selectAll(); return t.getSelection().includes('OLD-OUTPUT-42'); })()`), '旧输出可以选中复制');
  ok(await ev(`(() => { const r = document.getElementById('center').getBoundingClientRect(); const el = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2); return !!el && !!el.closest('#center'); })()`),
    '终端区域没有被任何遮罩盖住');
  await shot('reconnecting');

  console.log('3. 断开期间输入不发送，并有提示');
  const before = (await apiGet(`/__mock/terminals/${t.id}/input-log`)).data;
  await ev(`window.__writes.length = 0; __loom.term.focusedPane().term.focus(); 0`);
  await page.send('Input.insertText', { text: 'typed-while-down' });
  await until(`[...document.querySelectorAll('.toast')].some((x) => x.textContent.includes('输入没有发送'))`, '「输入没有发送」提示');
  await sleep(300);
  ok((await apiGet(`/__mock/terminals/${t.id}/input-log`)).data === before, '开发机没有收到断开期间的输入');
  ok(await ev(`window.__writes.length === 0`), `页面没有发出任何写请求（${await ev('JSON.stringify(window.__writes)')}）`);

  console.log('4. 侧栏仍可切换工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '切到另一个工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切回来');
  ok(true, '断开期间侧栏切换工作区可用');

  console.log('5. 3/3 停止：立即显示红色状态条和「重新连接」');
  // A new outage whose first word is 「已停止」 (a wake round refused by an
  // exhausted budget says so at once), so no earlier step started the clock.
  await native({ type: 'connection', state: 'live' });
  await until(`document.getElementById('link-strip').hidden`, '先恢复一次');
  await native({ type: 'connection', state: 'unknown', attempt: 3, max: 3, exhausted: true });
  await native({ type: 'shellStatus', text: '自动重连已停止（3/3）。\n心跳超时\n终端和 Agent 仍在开发机上运行，点「重新连接」继续；合盖唤醒或网络恢复时会再自动尝试。', busy: false, retry: true });
  await until(`document.getElementById('link-strip').dataset.kind === 'stopped'`, '停止态');
  const s2 = await strip();
  ok(!s2.hidden && s2.retry && s2.color === await statusColor('--status-bad'), `停止态红色（${s2.color}）并有「重新连接」`);
  ok(s2.retryRight > 1440 * 2 / 3, `按钮在右侧三分之一，避开原生拖动区（x=${s2.retryRight}）`);
  await shot('stopped');
  await ev(`window.__posts.length = 0; document.querySelector('#link-strip .ls-retry').click(); 0`);
  await until(`window.__posts.some((m) => m.type === 'hostAction' && m.op === 'reconnect' && m.hostID === '8e1b6a44-6f0f-4c2e-9d3b-5a1f0c7d9e11')`, '点「重新连接」请壳重连');
  ok(true, '「重新连接」发出来源主机的 hostAction reconnect');

  console.log('6. 连接恢复：状态条消失，输入恢复');
  // BG1-17: the pass the click started is a continuation, not a new blip.
  await native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  await native({ type: 'shellStatus', text: '正在连接 dev…', busy: true, retry: false });
  await sleep(300);
  const s3 = await strip();
  ok(!s3.hidden && s3.kind === 'busy' && s3.text.startsWith('正在连接 dev…'), `点「重新连接」后状态条不消失，立即显示进度（${JSON.stringify([s3.hidden, s3.kind])}）`);
  await native({ type: 'connection', state: 'live' });
  await until(`document.getElementById('link-strip').hidden`, 'live 后状态条消失');
  await until(`!!__loom.term.focusedPane()?.sock?.open`, '终端重新连上', 20000);
  await ev(`__loom.term.focusedPane().term.focus(); 0`);
  await page.send('Input.insertText', { text: 'echo BACK-77\r' });
  await waitScreen('BACK-77');
  ok(true, '恢复后输入照常送达');
  ok(await centerRect() === layoutBefore, '整个过程终端区域没有变化');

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
