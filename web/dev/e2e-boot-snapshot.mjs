#!/usr/bin/env node
// N1 step 1: the boot snapshot (`loom.boot.<host>`) is written, never read.
// Real loomd + ptyd + Chromium, private HOME/XDG.
//
//   * a terminal prints a marker and sets an OSC title that carries a
//     password-like argument; neither appears in any localStorage value;
//   * the record holds the structure (terminal ids, the user's renamed
//     title, the Agent row) and stays under 64 KiB;
//   * a burst of renames is one write; a rename right before a reload is in
//     the record the next document starts with (flushed with the layout);
//   * a planted record for this host/workspace never reaches the screen and is
//     replaced once the live lists are in; one of another version is deleted.
//
//   node web/dev/e2e-boot-snapshot.mjs [--loomd <path>] [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-boot-snapshot');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'lbs-'));
const env = { PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
if (process.env.ARGO_E2E_RUN) env.ARGO_E2E_RUN = process.env.ARGO_E2E_RUN;
for (const d of ['h', 'c', 's', 'd', 'k', 'r', 'bin']) fs.mkdirSync(`${runtime}/${d}`, { recursive: true, mode: 0o700 });
const fake = `${runtime}/bin/fakecc`;
fs.writeFileSync(fake, '#!/bin/sh\ncase "$1" in\n--version) echo "2.1.289 (Claude Code)"; exit 0;;\nagents) echo "[]"; exit 0;;\nesac\nexec /usr/bin/sleep 600\n', { mode: 0o700 });
for (const name of ['claude', 'codex', 'gemcc', 'altcc', 'extcli', 'traexcc', 'code', 'openvscode-server']) {
  fs.writeFileSync(`${runtime}/bin/${name}`, '#!/bin/sh\nif [ "$1" = agents ]; then echo "[]"; exit; fi\necho "fake"\nexit 0\n', { mode: 0o700 });
}
fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [
  { name: 'Fixture Agent', engine: 'claude', command: fake },
] }), { mode: 0o600 });
const root = `${env.HOME}/proj`;
fs.mkdirSync(root, { recursive: true });
const token = 'e'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const MARK = 'ARGO_SECRET_MARK_' + crypto.randomBytes(6).toString('hex');
const TITLE_MARK = 'ARGO_SECRET_TITLE_' + crypto.randomBytes(6).toString('hex');

const children = [];
const allPids = new Set();
let chrome, page, base = '';
const checks = [];
const errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 30000) => {
  const end = Date.now() + ms; let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(100); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const ev = (js) => page.evaluate(js);
const until = (js, label, ms) => wait(() => ev(`!!(${js})`), label, ms);
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/${name}.png`, Buffer.from(r.data, 'base64'));
}
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log); children.push(child); allPids.add(child.pid); return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await wait(() => child.exitCode !== null || child.signalCode !== null, 'process stops', 10000);
}

// In every document, before the page's modules: count boot-record writes,
// keep the record the document started with, and note any planted text that
// reaches the DOM.
const PROBE = `(() => {
  const P = window.__bs = { writes: [], startRecord: null, planted: false };
  for (let i = 0; i < localStorage.length; i++) { const k = localStorage.key(i); if (k.startsWith('loom.boot.')) P.startRecord = localStorage.getItem(k); }
  const set = Storage.prototype.setItem;
  Storage.prototype.setItem = function (k, v) { if (String(k).startsWith('loom.boot.')) P.writes.push({ t: Math.round(performance.now()), len: String(v).length }); return set.call(this, k, v); };
  new MutationObserver(() => { if (!P.planted && document.body && document.body.innerText.includes('PLANTED_ONLY_IN_SNAPSHOT')) P.planted = true; })
    .observe(document, { childList: true, subtree: true, characterData: true });
})();`;
// Page.reload returns before the old document is gone; wait for the new one.
async function reload() {
  await ev('window.__oldDocument = true');
  await page.send('Page.reload', {});
  await until('!window.__oldDocument && !!window.__bs', 'new document');
}
const record = () => ev(`(() => { for (let i = 0; i < localStorage.length; i++) { const k = localStorage.key(i); if (k.startsWith('loom.boot.')) return { key: k, raw: localStorage.getItem(k) }; } return null; })()`);
const allStorage = () => ev(`(() => { const o = {}; for (let i = 0; i < localStorage.length; i++) { const k = localStorage.key(i); o[k] = localStorage.getItem(k); } return o; })()`);
const settled = async (label) => {
  // Live: lists, terminal list and the workspace's Agent rows are in; then
  // give the 2 s coalescing window time to close.
  await until(`document.documentElement.dataset.ready === '1' && __loom.term.workspaceStatus() === 'ready' && __loom.app.agentsByWs.has(__loom.app.wsId)`, label);
  await sleep(2600);
};

try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  const port = await freePort();
  base = `http://127.0.0.1:${port}`;
  start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 60000);
  const host = (await api('GET', '/api/health')).host;
  ok(typeof host === 'string' && host, `Argo 报告了 host（${host}）`);

  const p = await api('POST', '/api/projects', { name: '快照项目', path: root });
  const ws = p.workspace;
  const ctx = 'root:' + ws.path;
  const sh = (title) => api('POST', '/api/terminals', { ws: ws.id, cwd: ws.path, context: ctx, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 100, rows: 30, ...(title ? { title } : {}) });
  const t1 = await sh(); allPids.add(t1.pid);
  const t2 = await sh(); allPids.add(t2.pid);
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: ws.path, profile: 'Fixture Agent', context: ctx, cols: 100, rows: 30 });
  if (agent.pid) allPids.add(agent.pid);
  await api('PUT', `/api/terminals/${t2.id}`, { title: '我的构建' });

  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', (e) => errors.push('exception: ' + (e.exceptionDetails.exception?.description || e.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (e) => { if (e.type === 'error') errors.push('console: ' + e.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1400, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: PROBE });
  await page.send('Page.navigate', { url: `${base}/?t=${token}&ws=${ws.id}` });
  await settled('first boot live');

  // 1. Output and an automatic title with a password-like argument.
  await api('POST', `/api/terminals/${t1.id}/input`, { data: `printf '\\033]0;mysql -p${TITLE_MARK} prod\\007'; echo ${MARK}\r` });
  await until(`__loom.app.terms.get(${JSON.stringify(t1.id)})?.title?.includes(${JSON.stringify(TITLE_MARK)}) || [...document.querySelectorAll('.tab')].some((t) => t.textContent.includes(${JSON.stringify(TITLE_MARK)}))`, 'OSC title reached the page');
  await until(`__loom.term.allPanes().some((p) => p.term && p.term.buffer.active.length && (() => { const b = p.term.buffer.active; for (let i = 0; i < b.length; i++) if ((b.getLine(i)?.translateToString(true) || '').includes(${JSON.stringify(MARK)})) return true; return false; })())`, 'marker printed in the terminal');
  // A structural change after the secret arrived forces a fresh write.
  await api('PUT', `/api/terminals/${t2.id}`, { title: '我的构建 2' });
  await until(`__loom.app.terms.get(${JSON.stringify(t2.id)})?.title === '我的构建 2'`, 'rename reached the page');
  await sleep(2600);
  const rec = await record();
  ok(rec && rec.key === 'loom.boot.' + host, `快照写在按 host 分槽的键 loom.boot.<host> 下（${rec?.key}）`);
  const r = JSON.parse(rec.raw);
  ok(r.v === 1 && r.hostID === host && r.wsId === ws.id, '记录带版本、host 和工作区');
  ok(rec.raw.length <= 64 * 1024, `记录 ≤ 64 KiB（${rec.raw.length}）`);
  const term1 = r.terminals.find((t) => t.id === t1.id), term2 = r.terminals.find((t) => t.id === t2.id);
  ok(term1 && !('title' in term1), '未改名终端的自动标题没有存');
  ok(term2 && term2.pinned === true && term2.title === '我的构建 2', '用户改过名的标题已存（最新一次改名）');
  ok(r.agents.some((a) => a.terminal === agent.id && !('title' in a) && !('state' in a)), 'Agent 行只有结构，没有标题和状态');
  const storage = await allStorage();
  const leaks = Object.entries(storage).filter(([, v]) => v.includes(MARK) || v.includes(TITLE_MARK)).map(([k]) => k);
  ok(leaks.length === 0, `localStorage 的任何值都不含终端正文标记和自动标题里的密码参数（命中：${leaks.join(',') || '无'}）`);
  await shot('01-live');

  // 2. A burst of renames is one write.
  const before = (await ev('__bs.writes.length'));
  for (let i = 0; i < 8; i++) { await api('PUT', `/api/terminals/${t2.id}`, { title: '连续改名 ' + i }); await sleep(120); }
  await until(`__loom.app.terms.get(${JSON.stringify(t2.id)})?.title === '连续改名 7'`, 'burst reached the page');
  await sleep(2600);
  const burst = (await ev('__bs.writes.length')) - before;
  ok(burst >= 1 && burst <= 2, `8 次改名（约 1 s 内）合并成 ${burst} 次写入`);
  ok(JSON.parse((await record()).raw).terminals.find((t) => t.id === t2.id).title === '连续改名 7', '合并后的记录是最后一次的结果');

  // 2b. `workspace` also fires without a switch (a workspace created or
  // removed elsewhere); it must not withdraw the confirmed sections.
  await ev(`(async () => (await import('/js/util.js')).bus.emit('workspace'))()`);
  await api('PUT', `/api/terminals/${t2.id}`, { title: '同一工作区内的事件之后' });
  await until(`__loom.app.terms.get(${JSON.stringify(t2.id)})?.title === '同一工作区内的事件之后'`, 'rename after workspace event reached the page');
  await sleep(2600);
  ok(JSON.parse((await record()).raw).terminals.find((t) => t.id === t2.id).title === '同一工作区内的事件之后', '不切换工作区的 workspace 事件不撤销确认，之后的改名照常写入');

  // 3. A rename right before the reload is flushed with the layout.
  await api('PUT', `/api/terminals/${t2.id}`, { title: '退出前改名' });
  await until(`__loom.app.terms.get(${JSON.stringify(t2.id)})?.title === '退出前改名'`, 'last rename reached the page');
  await reload();
  await until(`window.__bs && __bs.startRecord !== null`, 'new document read the start record');
  const startRec = JSON.parse(await ev('__bs.startRecord'));
  ok(startRec.terminals.find((t) => t.id === t2.id)?.title === '退出前改名', '2 s 窗口内的改动在页面卸载时随布局一起落盘');
  await settled('reload live');

  // 4. N1 step 2: the planted record hydrates the first screen before live
  // lists settle, and live lists replace both the screen and the stored record.
  const planted = { ...r, terminals: [...r.terminals, { id: 'tPLANTED', context: ctx, cwd: ws.path, pinned: true, title: 'PLANTED_ONLY_IN_SNAPSHOT' }],
    workspaces: r.workspaces.map((w) => ({ ...w, name: 'PLANTED_ONLY_IN_SNAPSHOT' })) };
  await ev(`localStorage.setItem(${JSON.stringify(rec.key)}, ${JSON.stringify(JSON.stringify(planted))})`);
  await reload();
  await settled('planted reload live');
  ok(await ev('__bs.planted'), '启动首屏从快照水合了工作区和终端结构（N1 step 2）');
  ok(await ev("!document.body.innerText.includes('PLANTED_ONLY_IN_SNAPSHOT')"), '实时列表到达后屏幕上的快照占位已被实时数据替换');
  const after = JSON.parse((await record()).raw);
  ok(!after.terminals.some((t) => t.id === 'tPLANTED') && after.workspaces.every((w) => w.name !== 'PLANTED_ONLY_IN_SNAPSHOT'), '实时数据确认后记录被实时结构覆盖');

  // 5. Another version is deleted at boot, not migrated.
  await ev(`localStorage.setItem(${JSON.stringify(rec.key)}, ${JSON.stringify(JSON.stringify({ ...r, v: 99 }))})`);
  await reload();
  await until(`document.documentElement.dataset.ready === '1'`, 'old-version reload ready');
  const vNow = await ev(`(() => { const raw = localStorage.getItem(${JSON.stringify(rec.key)}); return raw === null ? null : JSON.parse(raw).v; })()`);
  ok(vNow === null || vNow === 1, `版本不符的记录启动时被删除（现在：${vNow}）`);
  await settled('old-version reload live');
  ok(JSON.parse((await record()).raw).v === 1, '确认后重新写入当前版本');

  // 6. A switch moves the record to the new workspace with only its rows.
  const ws2 = await api('POST', '/api/workspaces', { projectId: p.project.id, name: '第二个工作区' });
  const t3 = await api('POST', '/api/terminals', { ws: ws2.id, cwd: ws2.path, context: 'root:' + ws2.path, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 100, rows: 30 });
  allPids.add(t3.pid);
  await ev(`(async () => { await (await import('/js/state.js')).refreshProjectViews(); await __loom.switchWorkspace(${JSON.stringify(ws2.id)}); })()`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, 'switched');
  await settled('second workspace live');
  const r2 = JSON.parse((await record()).raw);
  ok(r2.wsId === ws2.id && r2.terminals.map((t) => t.id).join() === t3.id && r2.agents.length === 0, `切换后记录只描述新工作区（${r2.terminals.map((t) => t.id).join()}）`);

  assert.deepEqual(errors, []);
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, count: checks.length }, null, 2));
  console.log(`PASS ${checks.length} boot snapshot assertions; Chromium errors 0`);
} catch (e) {
  console.error(e.stack);
  if (page) { try { await shot('failure'); } catch {} }
  fs.writeFileSync(`${out}/assertions.json`, JSON.stringify({ checks, errors, failure: String(e), count: checks.length }, null, 2));
  process.exitCode = 1;
} finally {
  if (page) page.close();
  if (chrome) await chrome.close();
  for (const child of children.reverse()) { try { await stop(child); } catch { try { process.kill(-child.pid, 'SIGKILL'); } catch {} } }
  await sleep(350);
  for (const pid of allPids) { try { process.kill(pid, 'SIGTERM'); } catch {} }
  await sleep(400);
  const alive = [];
  for (const pid of allPids) { try { process.kill(pid, 0); const stat = fs.readFileSync(`/proc/${pid}/stat`, 'utf8'); if (!stat.includes(') Z ')) alive.push(pid); } catch {} }
  fs.rmSync(runtime, { recursive: true, force: true });
  const cleanup = { runtimePath: runtime, runtimeRemoved: !fs.existsSync(runtime), checkedPids: [...allPids], remainingPids: alive };
  fs.writeFileSync(`${out}/cleanup.json`, JSON.stringify(cleanup, null, 2));
  console.log('CLEANUP ' + JSON.stringify(cleanup));
  if (alive.length) process.exitCode = 1;
}
