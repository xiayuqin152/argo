#!/usr/bin/env node
// Run the current UI/serve with a supplied old ptyd, all under a private HOME.
// --old-ptyd must name an Argo binary that predates release-agent.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import path from 'node:path';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, disposeAll, finishResources, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { registerDisposer } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const oldBinary = opt(argv, '--old-ptyd', process.env.ARGO_E2E_OLD_PTYD);
assert.ok(oldBinary && fs.existsSync(oldBinary), '--old-ptyd must name an old Argo binary');
const evidence = opt(argv, '--shots', '/tmp/argo-agent-exit-shell-shots');
fs.mkdirSync(evidence, { recursive: true });
const base = fs.mkdtempSync('/tmp/argo-agent-shell-e2e-'), env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', GOMAXPROCS: '4', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const k of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[k], { recursive: true, mode: 0o700 });
fs.mkdirSync(`${base}/bin`, { mode: 0o700 });
fs.mkdirSync(`${base}/project`, { mode: 0o700 });
fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { mode: 0o700 });
trackTestEnv(env);
fs.writeFileSync(`${base}/bin/fake-gemini`, '#!/bin/sh\nif [ ! -t 0 ]; then echo "Fake Gemini CLI 1.0"; exit 0; fi\nprintf "FAKE-GEMINI-READY cwd=%s\\n" "$PWD"\nread line\nexit 0\n', { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Gemini fixture', engine: 'other', command: `${base}/bin/fake-gemini` }] }));
const bin = loomdBinary(argv, base), port = await freePort();
const log = fs.openSync(`${base}/daemon.log`, 'a'), checks = [], errors = [], requests = [];
let browser, page, auth, old;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, ms = 30000) {
  const deadline = Date.now() + ms; let last;
  while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw Error(`${label}: ${JSON.stringify(last)}`);
}
function pass(label) { checks.push(label); console.log('PASS', label); }
async function request(method, url, body) {
  const r = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text(); return { status: r.status, text, data: text ? JSON.parse(text) : null };
}
async function api(method, url, body) { const r = await request(method, url, body); assert.ok(r.status >= 200 && r.status < 300, `${url}: ${r.status} ${r.text}`); return r.data; }
const dispose = registerDisposer(async () => {
  await disposeAll([
    () => browser?.close(),
    async () => { const owned = recordOwned(env); try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 10000 }); } catch { /* checked by private ownership below */ } assert.equal((await stopOwned(owned, env)).length, 0, 'all private processes cleaned'); },
    () => { fs.closeSync(log); fs.copyFileSync(`${base}/daemon.log`, path.join(evidence, `${engine}-daemon.log`)); },
  ]);
});
const screen = id => page.evaluate(id => { const b = __loom.term.paneOf(id)?.term?.buffer.active; return b ? Array.from({ length: b.length }, (_, i) => b.getLine(i)?.translateToString(true) || '').join('\n') : ''; }, id);
try {
  old = spawn(oldBinary, ['ptyd'], { env, stdio: ['ignore', log, log] });
  await until(() => { assert.equal(old.exitCode, null, 'private old ptyd stays alive'); return fs.existsSync(`${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`); }, 'private old ptyd socket');
  spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim(); auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private serve');
  const root = `${base}/project`, ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Old ptyd shell recovery', [root]);
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
  browser = engine === 'webkit' ? await pw.webkit.launch({ env, headless: true }) : await pw.chromium.launch({ executablePath: chromePath(), env, headless: true, args: ['--no-sandbox', '--disable-gpu'] });
  page = await browser.newPage({ viewport: { width: 1440, height: 960 } });
  await page.exposeFunction('__agentExitError', text => errors.push(text));
  await page.addInitScript(() => { window.addEventListener('error', e => { if (e.error || e.message) void window.__agentExitError(e.error?.stack || e.message); }); window.addEventListener('unhandledrejection', e => void window.__agentExitError(e.reason?.stack || String(e.reason))); });
  page.on('request', req => { requests.push({ method: req.method(), url: new URL(req.url()).pathname }); });
  await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 40000 });
  await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
  const sentinel = await page.evaluate(root => __loom.term.newTerminal(root), root);
  const sentinelBefore = await api('GET', `/api/terminals/${sentinel.id}`);
  const agent = await page.evaluate(root => __loom.term.newAgent('Gemini fixture', root), root);
  const pane = page.locator(`.pane[data-term="${agent.id}"]`), run = agent.agent.run;
  await until(() => screen(agent.id).then(text => text.includes(`FAKE-GEMINI-READY cwd=${root}`)), 'fake Gemini in old ptyd');
  assert.equal(await pane.locator('.pane-agent-shell').count(), 0); pass('running Agent offers no recovery action');
  await api('POST', `/api/terminals/${agent.id}/input`, { data: '\n' });
  await until(async () => !(await api('GET', `/api/terminals/${agent.id}`)).alive, 'old Agent PTY exited');
  await until(() => pane.getByRole('button', { name: '打开同目录终端', exact: true }).isVisible(), 'recovery action after natural exit');
  const before = await api('GET', `/api/terminals/${agent.id}`), runtime = JSON.parse(fs.readFileSync(`${env.XDG_STATE_HOME}/loom/sessions/${run}/runtime.json`, 'utf8'));
  assert.equal(before.exitCode, 0); assert.equal(before.agent.run, run); assert.ok(runtime.exited); assert.equal(runtime.end_reason, 'exit');
  assert.match(await screen(agent.id), /旧版 Argo/); pass('real old ptyd lacks handoff; natural exit is recorded and the dead Agent retains its replay');
  const note = pane.locator('.pane-note').getByRole('button', { name: '知道了', exact: true }); if (await note.isVisible()) await note.click();
  await page.screenshot({ path: path.join(evidence, `${engine}-old-agent-action.png`) });
  const ids = new Set((await api('GET', `/api/terminals?ws=${ws.id}`)).map(t => t.id));
  await pane.getByRole('button', { name: '打开同目录终端', exact: true }).click();
  const shell = await until(async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).find(t => !ids.has(t.id)), 'new ordinary shell');
  await until(() => page.evaluate(id => document.activeElement?.closest('.pane')?.dataset.term === id, shell.id), 'new shell keyboard focus');
  assert.ok(shell.alive); assert.equal(shell.agent, undefined); assert.equal(shell.cwd, root);
  assert.equal((await api('GET', `/api/terminals?ws=${ws.id}`)).filter(t => !ids.has(t.id)).length, 1);
  await api('POST', `/api/terminals/${shell.id}/input`, { data: 'printf "SHELL-USABLE-%s cwd=%s run=%s\\n" "$((6*7))" "$PWD" "${LOOM_RUN_ID-unset}"\n' });
  await until(() => screen(shell.id).then(text => text.includes(`SHELL-USABLE-42 cwd=${root} run=unset`)), 'ordinary shell executes commands without Agent identity');
  pass('action opens and focuses one ordinary shell in the same directory; real shell execution succeeds');
  const after = await api('GET', `/api/terminals/${agent.id}`), sentinelAfter = await api('GET', `/api/terminals/${sentinel.id}`);
  assert.equal(after.alive, false); assert.equal(after.agent.run, run); assert.equal(sentinelAfter.pid, sentinelBefore.pid); assert.ok(sentinelAfter.alive); assert.equal(old.exitCode, null);
  await page.evaluate(id => __loom.term.focusTerminal(id), agent.id);
  assert.match(await screen(agent.id), /FAKE-GEMINI-READY/);
  const cards = await api('GET', `/api/agents?ws=${ws.id}`); assert.ok(cards.some(c => c.run === run && c.terminal === agent.id && c.exitCode === 0 && c.endReason === 'exit'));
  const refused = await request('POST', `/api/agents/${run}/queue`, { text: 'MUST-NOT-REACH-SHELL', when: 'now', submit: true });
  assert.ok(refused.status >= 400); assert.match(refused.text, /退出/);
  await page.evaluate(id => __loom.term.focusTerminal(id), shell.id);
  assert.ok(!(await screen(shell.id)).includes('MUST-NOT-REACH-SHELL'));
  assert.ok(!requests.some(r => r.method === 'DELETE' && r.url.startsWith('/api/terminals/')));
  pass('old Agent card/replay remain; old-run delivery is refused; another live terminal and the old ptyd stay unchanged');
  await page.screenshot({ path: path.join(evidence, `${engine}-new-shell.png`) });
  await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate(id => __loom.term.focusTerminal(id), agent.id);
  await until(() => screen(agent.id).then(text => text.includes('FAKE-GEMINI-READY')), 'old replay after reload');
  assert.ok((await api('GET', `/api/terminals/${shell.id}`)).alive);
  pass('reload retains both the exited Agent history and the new shell');
  assert.deepEqual(errors, []); pass('no uncaught browser errors');
} catch (error) {
  if (page) try { await page.screenshot({ path: path.join(evidence, `${engine}-failure.png`) }); } catch { /* keep original error */ }
  fs.writeFileSync(path.join(evidence, `${engine}-failure.txt`), error.stack || String(error)); throw error;
} finally {
  try { await dispose(); } finally { const resources = await finishResources(); fs.writeFileSync(path.join(evidence, `${engine}-result.json`), JSON.stringify({ checks, errors, requests, oldBinary, resources }, null, 2)); }
}
