#!/usr/bin/env node
// FT28-03 沿用另一台 Mac 的布局, against a real loomd: two "Macs" (two
// Chromium profiles, each with its own shell host id) open the same
// workspace. Mac A arranges two terminals side by side and puts a third in a
// tab; its copy reaches loomd. The third terminal then ends. Mac B opens the
// workspace with its own (default) layout, is offered A's once, applies it
// (the ended terminal is skipped) and undoes it; a reload does not offer the
// same copy again.
//
//   node web/dev/e2e-layout-sync.mjs [--loomd <prebuilt loomd>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const KEEP = argv.includes('--keep');
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-layout-sync-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), PATH: safePath(BIN) });
const loomd = fs.realpathSync(loomdBinary(argv, BIN));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const chromes = [];
let failed = null;
try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'sync', [proj], { focus: [proj] });
  const CTX = 'root:' + proj;
  const bash = ['/bin/bash', '--norc', '--noprofile'];
  const T = [];
  for (const title of ['one', 'two', 'three']) T.push((await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: bash, cols: 100, rows: 30, title, context: CTX })).id);

  async function mac(hostID) {
    const chrome = await launchChrome();
    chromes.push(chrome);
    const page = await connectPage(chrome.port);
    const errors = [];
    page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
    await page.send('Runtime.enable');
    await page.send('Page.enable');
    await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; window.loomNative = { platform: 'mac', hostID: ${JSON.stringify(hostID)}, hostLayout: null };
      window.__reads = []; const f = window.fetch; window.fetch = (u, o) => f(u, o).then((r) => { window.__reads.push(String(u)); return r; }); }` });
    await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
    const ev = (js) => page.evaluate(js);
    const until = async (js, msg, timeout = 15000) => {
      const t0 = Date.now();
      let last;
      while (Date.now() - t0 < timeout) {
        try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
    };
    const open = async () => {
      await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
      await until(`document.documentElement.dataset.ready === '1'`, `${hostID} 页面就绪`, 30000);
      if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
      await until(`__loom.term.workspaceStatus() === 'ready' && window.__reads.some((u) => u.includes('/layouts'))`, `${hostID} 读过其它设备的布局`, 20000);
      await sleep(100); // the read's answer sets the baseline right after it lands
    };
    return { page, ev, until, open, errors, close: async () => { page.close(); await chrome.close(); chromes.splice(chromes.indexOf(chrome), 1); } };
  }
  const tabsOf = (m) => m.ev(`JSON.stringify(__loom.app.ui.contexts[${JSON.stringify(CTX)}].tabs.map((t) => t.tree.k ? t.tree.id : [t.tree.a.id, t.tree.b.id]))`).then(JSON.parse);
  const offerToast = `[...document.querySelectorAll('.toasts .toast')].find((t) => t.textContent.includes('另一台 Mac 上这个工作区的布局更新'))`;

  console.log('Mac A：两个终端左右分屏，第三个单独一个标签');
  const A = await mac('aaaaaaaa-0000-4000-8000-00000000000a');
  await A.open();
  await A.ev(`(() => {
    const c = __loom.app.ui.contexts[${JSON.stringify(CTX)}];
    c.tabs = [{ id: 'tab-pair', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: ${JSON.stringify(T[0])} }, b: { k: 'terminal', id: ${JSON.stringify(T[1])} } }, focus: 'terminal:${T[1]}' },
      { id: 'tab-three', tree: { k: 'terminal', id: ${JSON.stringify(T[2])} }, focus: 'terminal:${T[2]}' }];
    c.active = 'tab-pair';
    window.__loomFlushLayout();
  })()`);
  let stored = null;
  for (let i = 0; i < 100 && !stored; i++) { stored = (await api('GET', `/api/workspaces/${ws.id}/layouts`)).devices.find((d) => d.device.endsWith('0a')); if (!stored) await sleep(100); }
  ok(stored && JSON.stringify(stored.layout).includes('tab-pair') && !JSON.stringify(stored.layout).includes('sizes'), 'Mac A 的布局快照已存到 Argo（只有标签和分屏）');

  // A’s persisted snapshot is all the later independent devices need.
  await A.close();
  await api('DELETE', `/api/terminals/${T[2]}`);
  console.log('Mac B：第一次打开，提示一次，点了才应用');
  const B = await mac('bbbbbbbb-0000-4000-8000-00000000000b');
  await B.open();
  const before = await tabsOf(B);
  ok(before.length === 2 && before.every((t) => typeof t === 'string'), `Mac B 原来是自己的默认布局：${JSON.stringify(before)}`);
  const text = await B.until(`${offerToast}?.textContent`, '出现沿用提示');
  ok(text.includes('其中 1 个终端已不在') && text.includes('沿用另一台 Mac 的布局'), `提示写明有终端已不在并给出按钮：${text}`);
  ok(JSON.stringify(await tabsOf(B)) === JSON.stringify(before), '没点之前布局没有改动');
  // Same workspace and terminal IDs on a different focused host: the old
  // offer is still on screen, but its action must not affect this host.
  await B.ev(`(async () => { const h = await import('/js/host-client.js');
    const entries = [...__loom.app.terms.entries()];
    h.setHostDirectory([{ id: ${JSON.stringify('bbbbbbbb-0000-4000-8000-00000000000b')}, kind: 'local' }, { id: 'collision-host', kind: 'remote' }]);
    h.setActiveHost('collision-host');
    for (const [id, value] of entries) __loom.app.terms.set(id, value);
  })()`);
  await B.ev(`${offerToast}.querySelector('button.toast-action').click()`);
  ok(JSON.stringify(await tabsOf(B)) === JSON.stringify(before), '切到同工作区/终端 ID 的另一台主机后，旧提示不会替换布局');
  await B.ev(`(async () => { const h = await import('/js/host-client.js'); h.setActiveHost(${JSON.stringify('bbbbbbbb-0000-4000-8000-00000000000b')}); })()`);

  // A fresh device applies normally, then we test that its undo cannot act
  // after the host changed even when the IDs collide.
  const C = await mac('cccccccc-0000-4000-8000-00000000000c');
  await C.open();
  await C.until(`!!${offerToast}`, '另一设备出现沿用提示');
  await C.ev(`${offerToast}.querySelector('button.toast-action').click()`);
  await C.until(`__loom.term.workspaceStatus() === 'ready' && __loom.app.ui.contexts[${JSON.stringify(CTX)}].tabs.length === 1`, '应用后只剩分屏的那个标签');
  ok(JSON.stringify(await tabsOf(C)) === JSON.stringify([[T[0], T[1]]]), '沿用左右分屏，已结束的终端被跳过');
  await C.until(`!!__loom.term.paneOf(${JSON.stringify(T[0])})?.opened && !!__loom.term.paneOf(${JSON.stringify(T[1])})?.opened`, '两个窗格都连上了');
  const undo = `[...document.querySelectorAll('.toasts .toast')].find((t) => t.textContent.includes('已沿用另一台 Mac 的布局'))`;
  ok((await C.ev(`${undo}?.textContent`)).includes('跳过 1 个已不在的终端'), '应用后的提示写明跳过了 1 个终端');
  const applied = await tabsOf(C);
  await C.ev(`(async () => { const h = await import('/js/host-client.js'); const entries = [...__loom.app.terms.entries()];
    h.setHostDirectory([{ id: ${JSON.stringify('cccccccc-0000-4000-8000-00000000000c')}, kind: 'local' }, { id: 'collision-host', kind: 'remote' }]);
    h.setActiveHost('collision-host'); for (const [id, value] of entries) __loom.app.terms.set(id, value); })()`);
  await C.ev(`${undo}.querySelector('button.toast-action').click()`);
  ok(JSON.stringify(await tabsOf(C)) === JSON.stringify(applied), '切到同 ID 的另一台主机后，旧撤销不会替换布局');
  await C.ev(`(async () => { const h = await import('/js/host-client.js'); h.setActiveHost(${JSON.stringify('cccccccc-0000-4000-8000-00000000000c')}); })()`);

  await C.close(); // B stays alive for the final reload; C's checks are complete.

  // An independent fresh device checks normal apply and undo; neither local
  // nor remote timestamps are modified to manufacture a second offer.
  const D = await mac('dddddddd-0000-4000-8000-00000000000d');
  await D.open();
  const beforeD = await tabsOf(D);
  await D.until(`!!${offerToast}`, '同主机正常操作仍可沿用');
  await D.ev(`${offerToast}.querySelector('button.toast-action').click()`);
  await D.until(`__loom.term.workspaceStatus() === 'ready' && !!${undo}`, '同主机沿用后提供撤销');
  await D.ev(`${undo}.querySelector('button.toast-action').click()`);
  await D.until(`__loom.term.workspaceStatus() === 'ready' && JSON.stringify(__loom.app.ui.contexts[${JSON.stringify(CTX)}].tabs.map((t) => t.tree.id || null)) === ${JSON.stringify(JSON.stringify(beforeD))}`, '撤销后回到原来的布局');

  console.log('Mac B 重新加载：同一份快照不再提示');
  await B.open();
  await sleep(1500);
  ok(!(await B.ev(`!!${offerToast}`)), '重新加载后不再提示同一份布局');
  for (const m of [A, B, C, D]) ok(m.errors.length === 0, `页面没有异常${m.errors.length ? '：' + m.errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  for (const c of chromes) await c.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo）通过');
