#!/usr/bin/env node
// Page user state across a tunnel port change (D68 item 5, feat/state-page):
//   1. origin A (first boot after the upgrade, A2-era localStorage, the shell
//      has no copy yet) seeds the shell with every user key; a later settings
//      change and a sidebar fold are posted as they happen;
//   2. origin B (another port: empty localStorage) gets the shell's copy
//      before page scripts and starts with the same settings and folds;
//   3. on B a damaged `loom.settings` is kept as it is: the page says so in a
//      dialog, does not overwrite it, and 「备份后重置」 copies it aside first.
//
//   node web/dev/e2e-page-state.mjs [--keep]
//
// Two web/dev/mock.mjs servers (two ports = two origins) and headless
// Chromium over CDP with a fake shell bridge.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const KEEP = process.argv.includes('--keep');
const HOST = '6f1c2b3a-1d2e-4f50-8a9b-0c1d2e3f4a5b';
const A2 = JSON.parse(fs.readFileSync(path.join(DIR, '../../mac/Tests/LoomKitTests/Fixtures/a2-state/page.json'), 'utf8'));

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-page-state-home-'));
seed(home);
const mocks = [];
async function startMock() {
  const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
  mocks.push(mock);
  return new Promise((resolve, reject) => {
    mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
  });
}
const [infoA, infoB] = [await startMock(), await startMock()];
const url = (info) => `http://127.0.0.1:${info.port}/?t=${encodeURIComponent(info.token)}`;

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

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

// The shell's document-start bootstrap for this navigation: host id, caps
// and the page-state copy; `seedLocal` stands in for what the origin already
// held before this boot.
let script = null;
async function boot(info, { pageState, seedLocal = null }) {
  if (script) await page.send('Page.removeScriptToEvaluateOnNewDocument', { identifier: script });
  const source = `if (window === window.top) {
    window.__posts = [];
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(JSON.parse(JSON.stringify(m))) } } };
    window.loomNative = { platform: 'mac', hostID: ${JSON.stringify(HOST)}, hostLayout: null, pageState: ${JSON.stringify(pageState)} };
    window.loom = { shell: { build: 1, caps: ['layout.patch', 'agent.notify', 'page.state'] } };
    const seed = ${JSON.stringify(seedLocal)};
    if (seed && !sessionStorage.getItem('e2e.seeded')) {
      localStorage.clear();
      for (const [k, v] of Object.entries(seed)) localStorage.setItem(k, v);
      sessionStorage.setItem('e2e.seeded', '1');
    }
  }`;
  ({ identifier: script } = await page.send('Page.addScriptToEvaluateOnNewDocument', { source }));
  await page.send('Page.navigate', { url: url(info) });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
}
const saves = () => ev(`window.__posts.filter((m) => m.type === 'pageStateSave')`);
// HostPageStateStore's rule: per key the newer timestamp wins.
function fold(posts, keys = {}) {
  for (const p of posts) if (!keys[p.key] || keys[p.key].at <= p.at) keys[p.key] = { at: p.at, value: p.value };
  return keys;
}

let failed = false;
try {
  console.log('1. 升级后第一次启动（A 端口，带 A2 的本地状态，壳里还没有副本）');
  const a2Local = Object.fromEntries(Object.entries(A2.localStorage).filter(([k]) => !k.startsWith('loom.ws.') && !k.startsWith('loom.layout.') && k !== 'loom.lastWs'));
  await boot(infoA, { pageState: { status: 'absent' }, seedLocal: a2Local });
  const seeded = await saves();
  const { OTHER_PER_HOST, OTHER_PER_WORKSPACE } = await import('../js/host-storage.js');
  const scoped = (key) => {
    if (OTHER_PER_HOST.includes(key)) return `${key}.${HOST}`;
    for (const prefix of OTHER_PER_WORKSPACE) if (key.startsWith(prefix + '.')) return `${prefix}.${HOST}.${key.slice(prefix.length + 1)}`;
    return key;
  };
  ok(Object.keys(a2Local).every((k) => seeded.some((p) => p.hostID === HOST && p.key === scoped(k) && p.value === a2Local[k])), `A2 的 ${Object.keys(a2Local).length} 个用户键按主机归属原样送到壳里`);
  ok(await ev(`(async () => (await import('/js/state.js')).app.settings.termFont)()`) === 16, 'A 上字号是 A2 保存的 16');
  await ev(`(async () => { const s = await import('/js/state.js'); s.app.settings.termFont = 18; s.app.settings.termLineHeight = 1.4; s.saveSettings(); })()`);
  await ev(`(async () => { const { store } = await import('/js/util.js'); store.set('loom.sidebar.workspaces.collapsed.${HOST}', ['ws-beta', 'ws-gamma']); })()`);
  const keys = fold(await saves());
  ok(JSON.parse(keys['loom.settings'].value).termFont === 18, '设置改动立刻发给壳');

  console.log('2. 端口变了（B 端口，空的 localStorage），壳注入副本');
  await boot(infoB, { pageState: { status: 'ok', keys } });
  const settings = await ev(`(async () => { const s = (await import('/js/state.js')).app.settings; return [s.termFont, s.termLineHeight, s.notifyNeedsYou, s.browserAutoOpen]; })()`);
  ok(JSON.stringify(settings) === JSON.stringify([18, 1.4, false, false]), `B 上设置与 A 相同（字号 18、行高 1.4、A2 关掉的通知、浏览器自动打开），实际 ${JSON.stringify(settings)}`);
  ok(await ev(`localStorage.getItem('loom.sidebar.workspaces.collapsed.${HOST}')`) === JSON.stringify(['ws-beta', 'ws-gamma']), 'B 上侧栏折叠与 A 相同');
  ok(await ev(`localStorage.getItem('loom.closed.${HOST}.ws-alpha')`) === A2.localStorage['loom.closed.ws-alpha'], 'B 上最近关闭的终端原样恢复');
  ok(await ev(`localStorage.getItem('loom.agent.recent.${HOST}')`) === A2.localStorage['loom.agent.recent'], 'B 上 ＋ 菜单排序原样恢复');
  ok((await saves()).length === 0, 'B 没有需要回送的键');

  console.log('3. B 上的设置记录损坏：保留原值，提示，备份后才可写');
  await ev(`localStorage.setItem('loom.settings', '{"termFont":18,'); 0`);
  await boot(infoB, { pageState: { status: 'absent' } });
  await until(`[...document.querySelectorAll('.dialog h2')].some((e) => e.textContent === '有保存的状态无法读取')`, '损坏提示对话框');
  ok(await ev(`document.querySelector('.dialog .body').textContent.includes('设置无法读取')`), '对话框写明是「设置」');
  await ev(`(async () => { const s = await import('/js/state.js'); s.app.settings.termFont = 13; s.saveSettings(); })()`);
  ok(await ev(`localStorage.getItem('loom.settings')`) === '{"termFont":18,', '本页的保存没有覆盖原值');
  ok(!(await saves()).some((p) => p.key === 'loom.settings'), '损坏的值不发给壳');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '备份后重置').click(); 0`);
  await until(`localStorage.getItem('loom.unreadable.loom.settings') === '{"termFont":18,'`, '原值备份到 loom.unreadable.loom.settings');
  await ev(`(async () => { const s = await import('/js/state.js'); s.saveSettings(); })()`);
  ok(JSON.parse(await ev(`localStorage.getItem('loom.settings')`)).termFont === 13, '备份后设置照常保存');
  ok(errors.length === 0, '无页面异常' + (errors.length ? '：' + errors.join('; ') : ''));
  console.log('通过');
} catch (e) {
  failed = true;
  console.error(e.message);
  if (errors.length) console.error(errors.join('\n'));
} finally {
  await chrome.close?.();
  for (const m of mocks) m.kill();
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
}
if (failed) process.exit(1);
