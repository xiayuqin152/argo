#!/usr/bin/env node
// UD-01: a private daemon/registry/transcript and Chromium or WebKit
// (--engine, default chromium). The initial page does not subscribe; expanding
// the sidebar group observes external sessions, opening a row reads a
// transcript, and an occupied resume cannot stop its CLI. F2 (uxload1): a row
// bubbling to the front reorders the list in place and keeps the user's row
// where it was on screen.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { freePort, processStart } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { disposeAll, finishResources, ownedTempDir, processIdentity, registerDisposer, registerProcess, signalIdentity } from './test-resources.mjs';

const argv = process.argv.slice(2), binary = loomdBinary(argv), out = shotsDir(argv, '/tmp/argo-external-sessions-e2e');
const engine = opt(argv, '--engine', 'chromium');
assert.ok(['chromium', 'webkit'].includes(engine), `--engine 需要 chromium 或 webkit，收到 ${engine}`);
// Give the private fixture an interactive parent without a user terminal.
process.title = '-bash';
const runtime = ownedTempDir('argo-external-sessions-');
const env = { ...runMarker(), PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/home`, LOOM_CLI_PATH: `${runtime}/bin`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'run' })) env[key] = `${runtime}/${suffix}`;
// WPE needs the software EGL paths (mac_perf's wk-env.sh, sourced by run-e2e
// --engine webkit) in its own environment; the scrubbed daemon env lacks them
// and the browser would launch without a working renderer.
const WPE_ENV = /^(EGL_|LIBGL_|GALLIUM_|MESA_|__EGL_|PLAYWRIGHT_|LOOM_PLAYWRIGHT$|XDG_DATA_DIRS$|LD_LIBRARY_PATH$)/;
const browserEnv = engine === 'webkit'
  ? { ...env, ...Object.fromEntries(Object.entries(process.env).filter(([key]) => WPE_ENV.test(key))) }
  : env;
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_DATA_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, `${runtime}/bin`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
const config = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(config, { recursive: true });
fs.writeFileSync(`${runtime}/bin/fake-cc`, '#!/bin/sh\nif [ "$1" = --version ]; then echo "2.1.289 (Claude Code)"; exit; fi\nexec sleep 600\n', { mode: 0o700 });
fs.writeFileSync(`${config}/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [{ name: 'Fixture Claude', command: 'fake-cc', engine: 'claude' }] }), { mode: 0o600 });
fs.writeFileSync(`${runtime}/bin/tmux`, '#!/bin/sh\nprintf "fixture.2.1\\n"\n', { mode: 0o700 });
// This scenario never launches rg or VSCode. Satisfy their readiness probes
// with private placeholders so the real daemon never downloads optional tools.
fs.writeFileSync(`${runtime}/bin/rg`, `#!/bin/sh\nexit 0\n`, { mode: 0o700 });
const vscodeInstall = `${env.XDG_DATA_HOME}/loom/vscode/openvscode-server-v1.109.5-linux-x64`;
for (const [file, mode] of [[`${vscodeInstall}/bin/openvscode-server`, 0o700], [`${vscodeInstall}/node`, 0o700], [`${vscodeInstall}/out/server-main.js`, 0o600]]) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, '# fixture only: optional editor is not exercised\n', { mode });
}
const token = 'c'.repeat(64), tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const port = await freePort(), base = `http://127.0.0.1:${port}`, socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const children = [], checks = [], errors = [];
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('PASS ' + label); };
const wait = async (fn, label, ms = 20000) => {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const api = async (method, url, body, expected = 200) => {
  const response = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json', Origin: base }, ...(body === undefined ? {} : { body: JSON.stringify(body) }) });
  const text = await response.text();
  assert.equal(response.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
function own(child, label) {
  const entry = { label, closed: new Promise(resolve => {
    child.once('error', error => resolve({ error: String(error) }));
    child.once('close', (code, signal) => resolve({ code, signal }));
  }) };
  children.push(entry);
  entry.identity = registerProcess(child, env);
  assert.ok(entry.identity, `private ${label} process identity`);
  return entry;
}
function start(args, name) {
  const fd = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, args, { env, stdio: ['ignore', fd, fd], detached: true });
  fs.closeSync(fd); own(child, name); return child;
}
trackTestEnv(env);
let browser, page, failed = null;
const closeBrowser = registerDisposer(() => browser?.close());
const closeChildren = registerDisposer(() => disposeAll([
  () => stopOwned(new Map([...recordOwned(env), ...children.filter(entry => entry.identity).map(entry => [entry.identity.pid, entry.identity])]), env),
  async () => {
  const exits = await Promise.all(children.map(async entry => {
    const exit = await entry.closed, current = processIdentity(entry.identity?.pid);
    const alive = current && ['pid', 'uid', 'start', 'boot'].every(key => current[key] === entry.identity[key]);
    return { label: entry.label, identity: entry.identity, exit, alive: !!alive };
  }));
  fs.writeFileSync(`${out}/fixture-processes.json`, JSON.stringify(exits, null, 2));
  const failures = exits.filter(entry => entry.exit.error || entry.alive);
  assert.equal(failures.length, 0, `private processes exit: ${JSON.stringify(failures)}`);
  },
]));
try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { return await api('GET', '/api/health'); } catch { return false; } }, 'private daemon', 60000);
  const root = `${runtime}/project`;
  fs.mkdirSync(root);
  const { workspace: ws } = await api('POST', '/api/projects', { name: '其他会话验收', path: root });
  const id = `5f0c6a7e-3333-4000-8000-${String(process.pid * 100).padStart(12, '0')}`;
  const extraIDs = Array.from({ length: 11 }, (_, i) => `5f0c6a7e-5555-4000-8000-${String(process.pid * 100 + 60 + i).padStart(12, '0')}`);
  const native = `${env.HOME}/.claude`;
  const projectDir = `${native}/projects/${root.replace(/[^A-Za-z0-9]/g, '-')}`;
  fs.mkdirSync(projectDir, { recursive: true }); fs.mkdirSync(`${native}/sessions`, { recursive: true });
  const waitingAt = Date.now() - 45 * 60 * 1000;
  const at = new Date(waitingAt).toISOString();
  const transcript = `${projectDir}/${id}.jsonl`;
  fs.writeFileSync(transcript, [
    { type: 'user', sessionId: id, cwd: root, timestamp: at, uuid: 'u1', message: { role: 'user', content: '外部会话只读验收' } },
    { type: 'assistant', sessionId: id, cwd: root, timestamp: at, uuid: 'a1', message: { role: 'assistant', content: [{ type: 'text', text: 'EXTERNAL_TRANSCRIPT_VISIBLE' }] } },
  ].map((r) => JSON.stringify(r)).join('\n') + '\n', { mode: 0o600 });
  fs.utimesSync(transcript, new Date(waitingAt), new Date(waitingAt));
  const outside = spawn('/bin/sleep', ['600'], { env: { ...env, TMUX: `${runtime}/tmux.sock,123,4`, TMUX_PANE: '%9' }, detached: true, stdio: 'ignore' });
  const outsideOwned = own(outside, 'outside');
  await wait(() => processStart(outside.pid), 'outside process start');
  const register = (status, statusAt = Date.now()) => fs.writeFileSync(`${native}/sessions/${outside.pid}.json`, JSON.stringify({ pid: outside.pid, procStart: processStart(outside.pid), sessionId: id, cwd: root, kind: 'interactive', entrypoint: 'cli', status, waitingFor: status === 'waiting' ? 'input needed' : undefined, statusUpdatedAt: statusAt, updatedAt: statusAt }), { mode: 0o600 });
  register('busy');
  const secondary = [];
  const cacheUntil = new Date(Date.now() + 240_000).toISOString();
  for (let i = 0; i < 26; i++) {
    const sid = `5f0c6a7e-3333-4000-8000-${String(process.pid * 100 + i + 1).padStart(12, '0')}`;
    const childEnv = i % 2 ? { ...env, STY: '123.review' } : { ...env, ORCA_TERMINAL_HANDLE: 'fixture-only' };
    const child = spawn('/bin/sleep', ['600'], { env: childEnv, detached: true, stdio: 'ignore' });
    own(child, `secondary ${i}`);
    await wait(() => processStart(child.pid), 'private additional process');
    const sidAt = new Date(Date.now() - (i + 35) * 60_000).toISOString();
    const usageAt = i === 0 ? new Date(Date.parse(cacheUntil) - 300_000).toISOString() : sidAt;
    const file = `${projectDir}/${sid}.jsonl`;
    fs.writeFileSync(file, [
      { type: 'user', sessionId: sid, cwd: root, timestamp: sidAt, uuid: 'u', message: { role: 'user', content: `缓存验收 ${i}` } },
      { type: 'assistant', sessionId: sid, cwd: root, timestamp: usageAt, uuid: 'a', message: { role: 'assistant', stop_reason: 'end_turn', content: 'Ready for review.', usage: { input_tokens: 1000, cache_read_input_tokens: 411000, cache_creation: { ephemeral_5m_input_tokens: 50 } } } },
    ].map((r) => JSON.stringify(r)).join('\n') + '\n', { mode: 0o600 });
    fs.utimesSync(file, new Date(sidAt), new Date(sidAt));
    fs.writeFileSync(`${native}/sessions/${child.pid}.json`, JSON.stringify({ pid: child.pid, procStart: processStart(child.pid), sessionId: sid, cwd: root, kind: 'interactive', entrypoint: 'cli', status: i === 0 ? 'waiting' : 'idle', waitingFor: i === 0 ? 'input needed' : undefined, statusUpdatedAt: Date.parse(sidAt), updatedAt: Date.parse(sidAt) }), { mode: 0o600 });
    secondary.push({ id: sid, child, file });
  }
  // Warm only this private library before the UI starts.
  await api('GET', '/api/sessions?ws=' + ws.id);

  browser = await launchEngine(engine, [], engine === 'webkit' ? browserEnv : env);
  page = await browser.connect();
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    localStorage.setItem('loom.lastWs.self', ${JSON.stringify(JSON.stringify(ws.id))});
    window.externalFrames = [];
    window.fixtureExternalIDs = new Set(${JSON.stringify([id, ...extraIDs, ...secondary.map(row => row.id)])});
    // The daemon may see other CLIs on the shared host. Keep this browser
    // fixture on its own external rows, including the F2 reorder fixtures,
    // without changing feed protocol/state.
    const onmessage = Object.getOwnPropertyDescriptor(WebSocket.prototype, 'onmessage');
    if (!onmessage?.set) throw new Error('WebKit/Chromium onmessage fixture unavailable');
    Object.defineProperty(WebSocket.prototype, 'onmessage', {
      configurable: true,
      get() { return onmessage.get?.call(this); },
      set(fn) {
        const wrapped = function(ev) {
          try {
            const m = JSON.parse(ev.data);
            if (m.src === 'external' && Array.isArray(m.data?.sessions)) {
              const data = { ...m, data: { ...m.data, sessions: m.data.sessions.filter((r) => window.fixtureExternalIDs.has(r.id)) } };
              ev = new MessageEvent('message', { data: JSON.stringify(data) });
            }
          } catch { /* non-JSON frames use the original event */ }
          return fn.call(this, ev);
        };
        onmessage.set.call(this, wrapped);
      },
    });
    const send = WebSocket.prototype.send;
    WebSocket.prototype.send = function(data) { try { const m = JSON.parse(data); if (m.src === 'external') window.externalFrames.push(m); } catch {} return send.call(this, data); };
  ` });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  const ev = (js) => page.evaluate(js);
  await wait(() => ev(`document.documentElement.dataset.ready === '1' && document.querySelector('.external-sessions')`), 'page ready');
  await sleep(300);
  ok(await ev(`!document.querySelector('.external-sessions').open && externalFrames.length === 0`), 'default collapsed: no external subscription');
  ok((await api('GET', '/api/terminals')).length === 0, 'default view starts no terminal');
  await ev(`document.querySelector('.external-sessions > summary').click()`);
  const row = `.external-session-row[data-session="${id}"]`;
  await wait(() => ev(`!!document.querySelector(${JSON.stringify(row)})`), 'external row');
  ok(await ev(`externalFrames.filter((m) => m.type === 'subscribe').length === 1`), 'expanding subscribes once');
  ok(await ev(`document.querySelector(${JSON.stringify(row)}).dataset.key.startsWith('self\0external\0')`), 'row identity includes host');
  ok(await ev(`document.querySelector(${JSON.stringify(row)}).textContent.includes('运行中')`), 'busy row displays CLI, directory and state');
  ok(await ev(`/tmux:(fixture\.2\.1|4\.%9)/.test(document.querySelector(${JSON.stringify(row)}).textContent)`), 'private tmux environment displays its pane identity (name or numeric socket fallback)');
  ok(await ev(`document.querySelectorAll('.external-session-list .external-session-row').length >= 27`), 'all 27 live rows are available beyond the old 20-row limit');
  ok(await ev(`[...document.querySelectorAll('.external-session-list .external-session-row')].some((r) => r.textContent.includes('Orca 终端')) && [...document.querySelectorAll('.external-session-list .external-session-row')].some((r) => r.textContent.includes('screen:123.review'))`), 'private Orca and screen launch environments display generic host names');
  const cacheRow = `.external-session-row[data-session="${secondary[0].id}"]`;
  await wait(() => ev(`document.querySelector('.external-session-list .external-session-row').dataset.session === ${JSON.stringify(secondary[0].id)} && /缓存 [1-4] 分/.test(document.querySelector(${JSON.stringify(cacheRow)}).textContent)`), 'native cache enrichment');
  ok(await ev(`document.querySelector('.external-session-list .external-session-row').dataset.session === ${JSON.stringify(secondary[0].id)} && /缓存 [1-4] 分/.test(document.querySelector(${JSON.stringify(cacheRow)}).textContent)`), 'warm cache sorts first with its countdown');
  ok(await ev(`document.querySelector(${JSON.stringify(cacheRow)}).querySelector('.external-cache').title.includes('估算')`), 'cache tooltip states transcript inference');
  const section = '.external-session-list .external-session-section';
  await ev(`document.querySelector(${JSON.stringify(section)}).open = false`);
  register('shell');
  await wait(() => ev(`document.querySelector(${JSON.stringify(row)})?.textContent.includes('后台任务中')`), 'shell has distinct background state');
  ok(await ev(`!document.querySelector(${JSON.stringify(section)}).open`), 'group collapse survives observations');
  await ev(`document.querySelector(${JSON.stringify(section)}).open = true`);
  register('busy');
  await wait(() => ev(`document.querySelector(${JSON.stringify(row)})?.textContent.includes('运行中')`), 'busy restored');
  const capture = async (theme, name) => {
    await ev(`document.documentElement.dataset.theme = ${JSON.stringify(theme)}`);
    await sleep(150);
    const shot = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(`${out}/${name}-${theme}.png`, Buffer.from(shot.data, 'base64'));
  };
  await capture('light', 'live-cache');
  await capture('dark', 'live-cache');
  await ev(`window.originalExternalNow = Date.now; Date.now = () => originalExternalNow() + 360000; document.dispatchEvent(new Event('visibilitychange'));`);
  // Visibility does not close a visible feed. The local minute timer updates
  // an unchanged server observation using the advanced page clock.
  await wait(() => ev(`document.querySelector(${JSON.stringify(cacheRow)})?.textContent.includes('缓存已过期，下一问会重读约 41.2万')`), 'local countdown expires without changed transcript', 65000);
  await capture('light', 'expired-cache');
  await capture('dark', 'expired-cache');
  await ev(`Date.now = originalExternalNow`);

  const cachedAttention = await api('GET', '/api/attention');
  const cachedAgent = cachedAttention.agents.find((a) => a.run === `external:${JSON.stringify(['claude', secondary[0].id])}`);
  ok(cachedAgent?.cacheTokens === 412000 && cachedAgent?.cacheTTLSeconds === 300 && cachedAgent.cacheExpiresAt === cacheUntil, 'needs-you snapshot carries inferred expiry and input size');
  await ev(`window.keptExternalRow = document.querySelector(${JSON.stringify(row)}); keptExternalRow.click()`);
  await wait(() => ev(`document.querySelector('.session-view-pane')?.textContent.includes('EXTERNAL_TRANSCRIPT_VISIBLE')`), 'read-only transcript');
  ok(await ev(`document.querySelector('.session-view-pane').textContent.includes('其他会话 · 只读') && !document.querySelector('.session-view-pane textarea, .session-view-pane input')`), 'row opens read-only transcript without an input');
  ok((await api('GET', '/api/terminals')).length === 0, 'reading transcript launches no CLI');
  await ev(`[...document.querySelectorAll('.session-view-pane button')].find((b) => b.textContent === '在 Argo 里续接').click()`);
  await wait(() => ev(`!!document.querySelector('[role="dialog"]')`), 'resume confirmation');
  await ev(`[...document.querySelectorAll('[role="dialog"] button')].find((b) => b.textContent === '取消').click()`);
  ok((await api('GET', '/api/terminals')).length === 0, 'cancelled resume has no side effects');
  const refusal = await api('POST', `/api/sessions/${id}/resume`, { ws: ws.id, engine: 'claude', profile: 'Fixture Claude' }, 409);
  ok(refusal.error.includes(String(outside.pid)) && processStart(outside.pid), 'occupied resume returns 409 and leaves outside process alive');
  register('waiting', waitingAt);
  await wait(() => ev(`document.querySelector(${JSON.stringify(row)})?.dataset.state === 'waiting'`), 'waiting observation');
  ok(await ev(`keptExternalRow === document.querySelector(${JSON.stringify(row)}) && keptExternalRow.title.includes('input needed')`), 'observation retains row and synchronizes its attributes');
  const attention = await api('GET', '/api/attention');
  const run = `external:${JSON.stringify(['claude', id])}`;
  const question = attention.waiting.find((q) => q.run === run);
  ok(question?.question === 'input needed' && question.terminalOnly && attention.working === 0, 'waiting uses notification path; external work does not keep Mac awake');
  ok(Date.parse(question.at) <= waitingAt && processStart(outside.pid), '45-minute pending question remains visible while its CLI lives');
  const again = await api('GET', '/api/attention');
  ok(again.waiting.find((q) => q.run === run)?.questionID === question.questionID, 'same waiting question retains notification identity');
  register(undefined);
  await wait(() => ev(`document.querySelector(${JSON.stringify(row)})?.dataset.state === 'unknown'`), 'unreported state');
  ok(await ev(`keptExternalRow.textContent.includes('状态未知') && !document.querySelector('.external-sessions > summary').textContent.includes('运行中')`), 'unreported state stays unknown and does not inflate the busy count');
  const unknown = await api('GET', '/api/attention');
  ok(unknown.agents.find((a) => a.run === run)?.state === 'unknown' && !unknown.waiting.some((q) => q.run === run) && unknown.working === 0, 'sidebar and notification agree on unknown state without keep-awake');
  // F2 (uxload1): a sooner cache expiry moves its live session to the front.
  // The list must reorder in place (the rows that did not cross keep their
  // elements and handlers) and the first visible row must stay where the user
  // saw it; WebKit has no overflow-anchor, so the page compensates itself.
  const extras = [];
  for (let i = 0; i < 11; i++) {
    const uid = extraIDs[i];
    const file = `${projectDir}/${uid}.jsonl`;
    fs.writeFileSync(file, [
      { type: 'user', sessionId: uid, cwd: root, timestamp: at, uuid: 'u1', message: { role: 'user', content: `排序夹具 ${i}` } },
      { type: 'assistant', sessionId: uid, cwd: root, timestamp: at, uuid: 'a1', message: { role: 'assistant', content: [{ type: 'text', text: `F2 ${i}` }] } },
    ].map((r) => JSON.stringify(r)).join('\n') + '\n', { mode: 0o600 });
    fs.utimesSync(file, new Date(waitingAt), new Date(waitingAt));
    const proc = spawn('/bin/sleep', ['600'], { env, detached: true, stdio: 'ignore' });
    own(proc, `extra ${i}`);
    await wait(() => processStart(proc.pid), `extra process ${i} start`);
    const seen = Date.now() - (i + 1) * 1000;
    fs.writeFileSync(`${native}/sessions/${proc.pid}.json`, JSON.stringify({ pid: proc.pid, procStart: processStart(proc.pid), sessionId: uid, cwd: root, kind: 'interactive', entrypoint: 'cli', status: 'idle', statusUpdatedAt: seen, updatedAt: seen, startedAt: waitingAt }), { mode: 0o600 });
    extras.push({ pid: proc.pid, id: uid });
  }
  // Other Claude sessions of the machine may be listed too (no workspace
  // context); wait for the fixture's own rows in the workspace section.
  await wait(() => ev(`[...document.querySelectorAll('.external-session-list .external-session-row')].filter((r) => r.dataset.session.startsWith('5f0c6a7e-5555')).length === 11`), 'fixture rows in the workspace section');
  const anchor = await ev(`(() => {
    const group = document.querySelector('.external-sessions');
    group.style.overflowAnchor = 'none';
    // The status hint above the list reflects other Claude sessions of this
    // machine; its appearance would move every row for a reason unrelated to
    // the reorder.
    group.querySelector('.hint[role="status"]').style.display = 'none';
    group.scrollTop = 160;
    const box = group.getBoundingClientRect();
    const rows = [...group.querySelectorAll('.external-session-list .external-session-row')].filter((r) => r.dataset.session.startsWith('5f0c6a7e-'));
    const node = rows.find((r) => { const b = r.getBoundingClientRect(); return b.top >= box.top && b.bottom <= box.bottom; });
    window.__f2 = { node, top: node.getBoundingClientRect().top, rows: new Map(rows.map((r) => [r.dataset.session, r])) };
    return { session: node.dataset.session, scrollTop: group.scrollTop, count: rows.length };
  })()`);
  ok(anchor.scrollTop > 0 && anchor.count === 38, `a scrolled workspace list of ${anchor.count} rows anchors on ${anchor.session}`);
  await ev(`(() => {
    window.__f2removed = 0;
    window.__f2obs = new MutationObserver((records) => {
      for (const r of records) for (const n of r.removedNodes) if (n.nodeType === 1 && window.__f2.rows.has(n.querySelector?.('.external-session-row')?.dataset.session)) window.__f2removed++;
    });
    window.__f2obs.observe(document.querySelector('.external-session-list'), { childList: true, subtree: true });
  })()`);
  const bubbleAt = Date.now() + 5000, moved = extras[extras.length - 1];
  fs.appendFileSync(`${projectDir}/${moved.id}.jsonl`, JSON.stringify({ type: 'assistant', sessionId: moved.id, cwd: root, timestamp: new Date(Date.now() - 180_000).toISOString(), uuid: 'f2-cache', message: { role: 'assistant', content: 'F2 cache reorder', usage: { input_tokens: 100 } } }) + '\n');
  fs.writeFileSync(`${native}/sessions/${moved.pid}.json`, JSON.stringify({ pid: moved.pid, procStart: processStart(moved.pid), sessionId: moved.id, cwd: root, kind: 'interactive', entrypoint: 'cli', status: 'idle', statusUpdatedAt: bubbleAt, updatedAt: bubbleAt, startedAt: waitingAt }), { mode: 0o600 });
  await wait(() => ev(`document.querySelector('.external-session-list .external-session-row')?.dataset.session === ${JSON.stringify(moved.id)}`), 'bubbled row first');
  const reordered = await ev(`(() => {
    const rows = [...document.querySelectorAll('.external-session-list .external-session-row')].filter((r) => window.__f2.rows.has(r.dataset.session));
    return {
      same: rows.length === window.__f2.rows.size && rows.every((r) => window.__f2.rows.get(r.dataset.session) === r),
      first: document.querySelector('.external-session-list .external-session-row')?.dataset.session,
      delta: window.__f2.node.getBoundingClientRect().top - window.__f2.top,
      removed: window.__f2removed,
    };
  })()`);
  ok(reordered.same && reordered.first === moved.id, 'a reorder keeps every row element and its handlers');
  ok(reordered.removed <= 2, `a reorder moves only the rows that crossed, not the segment between them (${reordered.removed} removed)`);
  ok(Math.abs(reordered.delta) <= 2, `the first visible row keeps its screen position when a row bubbles above it (${reordered.delta.toFixed(1)} px)`);

  const target = await ev(`(async () => { const t = await __loom.term.newAgent('Fixture Claude', ${JSON.stringify(root)}); return { id: t.id, run: t.agent.run }; })()`);
  await wait(() => ev(`__loom.term.paneOf(${JSON.stringify(target.id)})?.agent?.run === ${JSON.stringify(target.run)}`), 'live target Agent');
  const replyAt = new Date().toISOString();
  fs.appendFileSync(transcript, JSON.stringify({ type: 'assistant', sessionId: id, cwd: root, timestamp: replyAt, uuid: 'a-completed', message: { role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '**EXTERNAL_REPLY_FULL**\n\nCompleted with token=secret-value' }] } }) + '\n');
  register('idle');
  await wait(() => ev(`!document.querySelector(${JSON.stringify(row)}).parentElement.querySelector('.external-answer').hidden`), 'completed native reply');
  const done = await wait(async () => { const d = await api('GET', '/api/attention'); return d.agents.find((a) => a.run === run)?.lastReply ? d : false; }, 'native completion notification');
  ok(done.agents.find((a) => a.run === run)?.lastReply.includes('EXTERNAL_REPLY_FULL') && !done.agents.find((a) => a.run === run)?.lastReply.includes('secret-value') && done.working === 0, 'completion notification includes masked native reply without keep-awake');
  await ev(`document.querySelector(${JSON.stringify(row)}).parentElement.querySelector('.external-answer').click()`);
  await wait(() => ev(`document.querySelector('.answer-body strong')?.textContent === 'EXTERNAL_REPLY_FULL'`), 'external answer markdown');
  ok(await ev(`!!document.querySelector('.answer-copy') && !!document.querySelector('.answer-forward')`), 'external answer reuses full view, copy and forwarding');
  await ev(`Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (text) => { window.externalCopied = text; } } }); document.querySelector('.answer-copy').click()`);
  await wait(() => ev(`window.externalCopied?.includes('**EXTERNAL_REPLY_FULL**')`), 'copy native markdown');
  ok(await ev(`externalCopied.includes('secret-value')`), 'local copy preserves the full native Markdown');
  await ev(`document.querySelector('.answer-forward').click()`);
  await wait(() => ev(`!!document.querySelector('.menu [data-item-key="quote-to:${target.id}"]')`), 'forward target menu');
  await ev(`document.querySelector('.menu [data-item-key="quote-to:${target.id}"]').click()`);
  await wait(() => ev(`!!__loom.term.paneOf(${JSON.stringify(target.id)}).el.querySelector('.ac-quote')`), 'forwarded quote chip');
  const quoted = await ev(`import('/js/code-context.js').then((m) => m.pinnedCodeContexts(${JSON.stringify(target.id)}).map((e) => e.text).join(String.fromCharCode(10)))`);
  ok(quoted.includes('EXTERNAL_REPLY_FULL') && quoted.includes(id) && !quoted.includes('secret-value'), 'forwarding carries source identity and masks secrets');
  ok((await api('GET', `/api/agents/${target.run}/queue`)).items.length === 0, 'forwarding leaves the target draft unsent');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await wait(() => ev(`!document.querySelector('.answer-dialog')`), 'close answer');
  const errorAt = new Date().toISOString();
  fs.appendFileSync(transcript, JSON.stringify({ type: 'assistant', sessionId: id, cwd: root, timestamp: errorAt, uuid: 'failed-worker', isApiErrorMessage: true, error: 'server_error', message: { role: 'assistant', content: [{ type: 'text', text: 'API Error: 503 upstream token=secret-value' }] } }) + '\n');
  signalIdentity(outsideOwned.identity);
  await outsideOwned.closed;
  await wait(() => !processStart(outside.pid), 'owned worker exit');
  await wait(() => ev(`document.querySelector(${JSON.stringify(row)})?.dataset.state === 'error'`), 'ended worker row');
  ok(await ev(`keptExternalRow === document.querySelector(${JSON.stringify(row)}) && keptExternalRow.textContent.includes('503') && !keptExternalRow.textContent.includes('secret-value')`), 'failed worker retains its row with a masked cause and observed exit time');
  const exited = await api('GET', '/api/attention');
  const exitQ = exited.waiting.find((q) => q.run === run);
  ok(exitQ?.kind === 'ended-error' && exitQ.question.includes('503') && exited.working === 0, 'ended worker enters needs-you without keep-awake');
  const exitAgain = await api('GET', '/api/attention');
  ok(exitAgain.waiting.find((q) => q.run === run)?.questionID === exitQ.questionID, 'same failed exit does not create a second notification identity');
  await ev(`document.querySelector(${JSON.stringify(row)}).parentElement.querySelector('.external-resume').click()`);
  await wait(() => ev(`window.externalCopied?.includes('--resume ${id}')`), 'copy resume command');
  ok(await ev(`externalCopied.includes('fake-cc') && externalCopied.includes('CLAUDE_CONFIG_DIR=')`), 'resume command retains the actual CLI and native home');
  ok((await api('GET', '/api/terminals')).length === 1, 'exit alert and command copy do not restart the worker');
  await ev(`document.querySelector(${JSON.stringify(row)}).click()`);
  await wait(() => ev(`document.querySelector('.session-cli')?.value === 'Fixture Claude'`), 'resume CLI selection');
  await ev(`[...document.querySelectorAll('.session-view-pane button')].find((b) => b.textContent === '在 Argo 里续接').click()`);
  await wait(() => ev(`!!document.querySelector('[role="dialog"]')`), 'explicit resume confirmation');
  await ev(`[...document.querySelectorAll('[role="dialog"] button')].find((b) => b.textContent === '续接').click()`);
  await wait(async () => (await api('GET', '/api/terminals')).length === 2, 'explicit new resume terminal');
  ok(!processStart(outside.pid), 'confirmed resume opens a new private terminal without reviving the exited process');
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/external-sessions.png`, Buffer.from(shot.data, 'base64'));
  await ev(`document.querySelector('.external-sessions > summary').click()`);
  await wait(() => ev(`externalFrames.at(-1)?.type === 'unsubscribe'`), 'collapse unsubscribes');
  const subscribed = await ev(`externalFrames.filter((m) => m.type === 'subscribe').length`);
  await sleep(1000);
  ok(await ev(`externalFrames.filter((m) => m.type === 'subscribe').length === ${subscribed}`), 'collapsed group has no page polling timer');
  // The real host bus closes and restores only this opt-in subscription on
  // page visibility changes; neither transition changes managed Agent state.
  await ev(`document.querySelector('.external-sessions > summary').click()`);
  await wait(() => ev(`externalFrames.at(-1)?.type === 'subscribe'`), 'reopen subscription');
  await ev(`Object.defineProperty(document, 'hidden', { configurable: true, value: true }); document.dispatchEvent(new Event('visibilitychange'));`);
  await wait(() => ev(`externalFrames.at(-1)?.type === 'unsubscribe'`), 'hidden page unsubscribes');
  await ev(`Object.defineProperty(document, 'hidden', { configurable: true, value: false }); document.dispatchEvent(new Event('visibilitychange'));`);
  await wait(() => ev(`externalFrames.at(-1)?.type === 'subscribe'`), 'visible expanded page subscribes again');
  ok(errors.length === 0, 'no JavaScript exceptions: ' + errors.join('\n'));
} catch (e) {
  failed = e; console.error(e.stack || e);
  if (page) { try { console.error('UI diagnostic', JSON.stringify(await page.evaluate(`({ tail: document.body.innerText.slice(-1600), menu: document.querySelector('.menu')?.outerHTML, panes: __loom.term.allPanes().map((p) => ({id:p.id,ws:p.ws,agent:p.agent,ctx:p.ctx})) })`))); } catch {} }
} finally {
  try { await disposeAll([closeBrowser, closeChildren]); } catch (e) { failed ||= e; console.error(e.stack || e); }
  try { await finishResources(); } catch (e) { failed ||= e; console.error(e.stack || e); }
  fs.writeFileSync(`${out}/result.json`, JSON.stringify({ pass: !failed, checks, errors, error: failed?.message }, null, 2));
}
if (failed) process.exitCode = 1;
