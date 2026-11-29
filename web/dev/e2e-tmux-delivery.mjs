#!/usr/bin/env node
// A real private tmux socket, private CLI fixture and daemon. No real CLI
// home, socket or terminal is used by this scenario.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { freePort, processStart } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { safePath } from './safe-path.mjs';
import { disposeAll, finishResources, ownedTempDir, registerDisposer, registerProcess } from './test-resources.mjs';
import { REPO, loomdBinary, opt, runMarker, shotsDir, stopOwned, recordOwned, trackTestEnv } from './e2e-args.mjs';

const args = process.argv.slice(2), binary = loomdBinary(args), out = shotsDir(args, '/tmp/argo-tmux-delivery-e2e'), engine = opt(args, '--engine', 'chromium');
process.title = '-bash';
const runtime = ownedTempDir('argo-hosted-e2e-');
const env = { ...runMarker(), TMUX_TMPDIR: runtime, HOME: `${runtime}/home`, PATH: safePath(`${runtime}/bin`), SHELL: '/bin/bash', TERM: 'xterm-256color', LANG: 'C.UTF-8', LOOM_CLI_PATH: `${runtime}/bin` };
for (const [key, dir] of Object.entries({ XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'run' })) env[key] = `${runtime}/${dir}`;
for (const dir of [...Object.values(env).filter((v) => v.startsWith(runtime) && !v.includes(':')), `${runtime}/bin`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
fs.symlinkSync('/usr/bin/tmux', `${runtime}/bin/tmux`);
// Optional tool readiness is satisfied locally; this scenario never opens the editor.
fs.writeFileSync(`${runtime}/bin/rg`, '#!/bin/sh\nexit 0\n', { mode: 0o700 });
const vscodeInstall = `${env.XDG_DATA_HOME}/loom/vscode/openvscode-server-v1.109.5-linux-x64`;
for (const [file, mode] of [[`${vscodeInstall}/bin/openvscode-server`, 0o700], [`${vscodeInstall}/node`, 0o700], [`${vscodeInstall}/out/server-main.js`, 0o600]]) {
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, '# fixture only: editor is not exercised\n', { mode });
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const wait = async (fn, what, ms = 30000) => { const end = Date.now() + ms; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(60); } throw new Error(`timeout ${what}: ${JSON.stringify(last)}`); };
const checks = [], errors = [], children = [];
const ok = (v, text) => { assert.ok(v, text); checks.push(text); console.log('PASS ' + text); };
const token = 'd'.repeat(64), port = await freePort(), base = `http://127.0.0.1:${port}`, tokenfile = `${runtime}/token`;
fs.writeFileSync(tokenfile, token, { mode: 0o600 });
fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { recursive: true });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [{ name: 'Fixture Claude', command: 'claude', engine: 'claude' }] }));
const api = async (method, url, body, expected = 200) => {
  const res = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, Origin: base, 'Content-Type': 'application/json' }, ...(body === undefined ? {} : { body: JSON.stringify(body) }) });
  const text = await res.text(); assert.equal(res.status, expected, `${method} ${url}: ${text}`); return text ? JSON.parse(text) : null;
};
const start = (argv, name) => {
  const fd = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', fd, fd], detached: true });
  fs.closeSync(fd);
  children.push({ closed: new Promise(resolve => child.once('close', resolve)), identity: registerProcess(child, env) });
  return child;
};
const socketName = `argo-private-e2e-${process.pid}`;
const tm = (...argv) => execFileSync('/usr/bin/tmux', ['-L', socketName, ...argv], { env, encoding: 'utf8', timeout: 4000 });
trackTestEnv(env);
let browser, page, failed, pane, ws;
const closeBrowser = registerDisposer(() => browser?.close());
const closeChildren = registerDisposer(() => disposeAll([
  () => stopOwned(new Map([...recordOwned(env), ...children.filter(child => child.identity).map(child => [child.identity.pid, child.identity])]), env),
  () => Promise.all(children.map(child => child.closed)),
]));
try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`), 'private ptyd');
  start(['serve', '--port', String(port), '--token-file', tokenfile], 'loomd');
  await wait(async () => { try { return await api('GET', '/api/health'); } catch { return false; } }, 'private daemon', 60000);
  const root = `${runtime}/project`; fs.mkdirSync(root);
  ({ workspace: ws } = await api('POST', '/api/projects', { name: 'tmux 会话验收', path: root }));
  const sid = `5f0c6a7e-3333-4000-8000-${String(process.pid).padStart(12, '0')}`, native = `${env.HOME}/.claude`, project = `${native}/projects/${root.replace(/[^A-Za-z0-9]/g, '-')}`;
  fs.mkdirSync(project, { recursive: true }); fs.mkdirSync(`${native}/sessions`, { recursive: true });
  const at = new Date(Date.now() - 60000).toISOString(), transcript = `${project}/${sid}.jsonl`, raw = `${runtime}/input.raw`, mode = `${runtime}/mode`, pidfile = `${runtime}/cli.pid`;
  fs.writeFileSync(transcript, [
    { type: 'user', sessionId: sid, cwd: root, timestamp: at, uuid: 'u', message: { role: 'user', content: '请完成这一步' } },
    { type: 'assistant', sessionId: sid, cwd: root, timestamp: at, uuid: 'a', message: { role: 'assistant', stop_reason: 'end_turn', content: 'Finished.', usage: { input_tokens: 190000 } } },
  ].map((v) => JSON.stringify(v)).join('\n') + '\n');
  const cli = `${runtime}/bin/claude`;
  fs.symlinkSync(binary, `${runtime}/bin/argo`);
  fs.copyFileSync(`${REPO}/internal/server/testdata/hosted_cli.py`, cli); fs.chmodSync(cli, 0o700);
  fs.writeFileSync(raw, ''); fs.writeFileSync(mode, 'idle');
  pane = tm('-f', '/dev/null', 'new-session', '-d', '-P', '-F', '#{pane_id}', '-s', 'private-review', '-c', root, '-x', '100', '-y', '30', cli, 'claude', sid, transcript, mode, raw, pidfile).trim();
  await wait(() => fs.existsSync(pidfile), 'private CLI');
  const pid = Number(fs.readFileSync(pidfile, 'utf8'));
  fs.writeFileSync(`${native}/sessions/${pid}.json`, JSON.stringify({ pid, procStart: processStart(pid), sessionId: sid, cwd: root, kind: 'interactive', entrypoint: 'cli', status: 'idle', statusUpdatedAt: Date.now() }));
  await api('GET', '/api/sessions?ws=' + ws.id);
  const query = `?ws=${ws.id}&engine=claude`, sendPath = `/api/sessions/${sid}/send${query}`;
  const view = await wait(async () => { const v = await api('GET', '/api/sessions/external?ws=' + ws.id); return v.sessions.find((r) => r.id === sid && r.delivery === 'tmux'); }, 'tmux binding');
  ok(view.host === 'tmux:private-review:0.0', 'custom -L socket resolves a readable session/window/pane');

  const WPE_ENV = /^(EGL_|LIBGL_|GALLIUM_|MESA_|__EGL_|PLAYWRIGHT_|LOOM_PLAYWRIGHT$|XDG_DATA_DIRS$|LD_LIBRARY_PATH$)/;
  const browserEnv = { ...env, ...Object.fromEntries(Object.entries(process.env).filter(([key]) => WPE_ENV.test(key))) };
  browser = await launchEngine(engine, [], browserEnv); page = await browser.connect();
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 950, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs.self', ${JSON.stringify(JSON.stringify(ws.id))});` });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  const ev = (js) => page.evaluate(js);
  await wait(() => ev(`document.documentElement.dataset.ready === '1' && document.querySelector('.external-sessions')`), 'page');
  await ev(`document.querySelector('.external-sessions > summary').click()`);
  const row = `.external-session-row[data-session="${sid}"]`;
  await wait(() => ev(`!!document.querySelector(${JSON.stringify(row)})?.parentElement.querySelector('.external-send:not([hidden])')`), 'send button');
  const open = async () => { await ev(`document.querySelector(${JSON.stringify(row)}).parentElement.querySelector('.external-send').click()`); await wait(() => ev(`!!document.querySelector('.external-delivery textarea')`), 'delivery editor'); };
  const click = (label) => ev(`[...document.querySelectorAll('[role="dialog"] footer button')].find((b) => b.textContent === ${JSON.stringify(label)}).click()`);
  ok(await ev(`document.querySelector(${JSON.stringify(row)}).getBoundingClientRect().width > 200 && document.querySelector(${JSON.stringify(row)}).getBoundingClientRect().height < 180`), 'host location remains readable above its action buttons');
  await open();
  ok(await ev(`document.querySelector('.external-delivery textarea').getBoundingClientRect().height >= 80`), 'reply editor has room for a multiline answer');
  ok(await ev(`document.querySelector('[role="dialog"]').textContent.includes('现在压缩')`), 'idle external CLI offers manual compaction');
  for (const theme of ['light', 'dark']) {
    await ev(`document.documentElement.dataset.theme = ${JSON.stringify(theme)}`); await sleep(120);
    const shot = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(`${out}/tmux-delivery-${theme}.png`, Buffer.from(shot.data, 'base64'));
  }
  const text = '第一行中文 (括号)\n第二行 /compact 是文字';
  await ev(`document.querySelector('.external-delivery textarea').value = ${JSON.stringify(text)}`); await click('发送');
  await wait(() => ev(`!document.querySelector('.external-delivery')`), 'send complete');
  await wait(() => fs.readFileSync(raw, 'utf8') === '\x1b[200~' + text + '\x1b[201~\r', 'literal bytes');
  ok(true, 'Chinese multiline answer uses bracketed paste and a separate Enter');

  fs.writeFileSync(mode, 'draft-home'); await wait(() => tm('capture-pane', '-p', '-t', pane).includes('已有草稿'), 'draft screen');
  const before = fs.readFileSync(raw, 'utf8');
  await open(); await ev(`document.querySelector('.external-delivery textarea').value = '不要覆盖草稿'`); await click('发送');
  await wait(() => ev(`!document.querySelector('.external-delivery [role="alert"]').hidden`), 'guard reason');
  ok(fs.readFileSync(raw, 'utf8') === before, 'existing CLI draft refuses without any keys');
  await wait(() => ev(`document.querySelector('.external-delivery-history').textContent.includes('已停止发送')`), 'refusal history refresh');
  ok(true, 'refusal stays visible with a reason and history');
  ok(await ev(`getComputedStyle(document.querySelector('.external-delivery [role="alert"]')).color !== getComputedStyle(document.querySelector('.external-delivery .hint')).color`), 'refusal uses the error color in the dialog');
  for (const theme of ['light', 'dark']) { await ev(`document.documentElement.dataset.theme = ${JSON.stringify(theme)}`); const shot = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(`${out}/tmux-refusal-${theme}.png`, Buffer.from(shot.data, 'base64')); }
  await click('关闭');
  fs.writeFileSync(mode, 'dialog'); await wait(() => tm('capture-pane', '-p', '-t', pane).includes('Enter to confirm'), 'dialog');
  await api('POST', sendPath, { text: '继续', expected: view.expected }, 409);
  ok(fs.readFileSync(raw, 'utf8') === before, 'permission/question dialog receives no keys');
  fs.writeFileSync(mode, 'idle'); await wait(() => tm('capture-pane', '-p', '-t', pane).includes('›') || tm('capture-pane', '-p', '-t', pane).includes('❯'), 'idle'); await sleep(80);
  await open(); await click('现在压缩'); await wait(() => ev(`!document.querySelector('.external-delivery')`), 'compaction complete');
  await wait(() => fs.readFileSync(raw, 'utf8').includes('\x1b[200~/compact\x1b[201~\r'), 'compact bytes');
  ok(true, 'manual compaction goes to the original tmux CLI');
  fs.writeFileSync(mode, 'run:argo agent wake --in 1h \"来自原会话\" > ' + `${runtime}/self-wake.json`);
  await wait(() => fs.existsSync(`${mode}.result`), 'self-wake command');
  await wait(() => fs.existsSync(`${runtime}/self-wake.json`) && fs.readFileSync(`${runtime}/self-wake.json`, 'utf8').includes('pending'), 'authenticated external CLI self-wake');
  const selfWake = JSON.parse(fs.readFileSync(`${runtime}/self-wake.json`, 'utf8'));
  ok(selfWake.destination.pane === pane, 'argo agent wake binds its actual outside CLI through the control socket');
  await api('DELETE', `/api/sessions/${sid}/wakes/${selfWake.id}${query}`);
  fs.writeFileSync(mode, 'idle');
  const wake = await api('POST', `/api/sessions/${sid}/wakes${query}`, { text: '稍后检查', expected: view.expected, notBefore: new Date(Date.now() + 3600000).toISOString() });
  await open(); await wait(() => ev(`document.querySelector('.external-delivery-history').textContent.includes('等待发送')`), 'scheduled message');
  await ev(`document.querySelector('.external-delivery-history button').click()`); await wait(() => ev(`!document.querySelector('.external-delivery-history button')`), 'cancel wake');
  ok((await api('GET', `/api/sessions/${sid}/wakes${query}`)).items.find((it) => it.id === wake.id)?.status === 'cancelled', 'private scheduled wake can be inspected and cancelled');
  await click('关闭');
  const activity = await api('GET', '/api/activity?ws=' + ws.id);
  ok(activity.items.filter((it) => it.id.startsWith('delivery/')).length === 6 && activity.items.some((it) => it.failed), 'all sends, refusals and cancellation appear in the activity timeline');
  await ev(`window.loom.command('activityTimeline')`);
  await wait(() => ev(`document.querySelector('#activity-timeline .at-row[data-id^="delivery/"]')`), 'delivery timeline row');
  await ev(`document.querySelector('#activity-timeline .at-row[data-id^="delivery/"]').click()`);
  await wait(() => ev(`document.querySelector('#activity-timeline').hidden && document.querySelector('.session-view-pane')`), 'timeline opens outside conversation');
  ok(true, 'timeline receipt opens its outside conversation as a read-only view');
  ok((await api('GET', '/api/terminals')).length === 0, 'hosted delivery creates no Argo PTY and leaves the outside CLI alive');
  ok(errors.length === 0, 'no JavaScript exceptions: ' + errors.join('\n'));
} catch (e) {
  failed = e; console.error(e.stack || e);
  if (page) { try { console.error(await page.evaluate(`document.body.innerText.slice(-2500)`)); } catch {} }
} finally {
  try { await disposeAll([closeBrowser, closeChildren]); } catch (error) { failed ||= error; console.error(error.stack || error); }
  try { await finishResources(); } catch (error) { failed ||= error; console.error(error.stack || error); }
  fs.writeFileSync(`${out}/result.json`, JSON.stringify({ pass: !failed, checks, errors, error: failed?.message }, null, 2));
}
if (failed) process.exitCode = 1;
