// A private daemon and native transcript fixtures; never touches real Agent homes.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = opt(argv, '--shots', '/tmp/argo-terminal-continue');
fs.mkdirSync(shots, { recursive: true });
const base = fs.mkdtempSync('/tmp/argo-terminal-continue-e2e-'), env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|http_proxy$|https_proxy$|all_proxy$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/transcripts`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(d, { recursive: true });
trackTestEnv(env);
const bin = loomdBinary(argv, base), root = `${base}/project`;
fs.mkdirSync(root);
const q = (s) => `'${String(s).replaceAll("'", "'\\''")}'`;
for (const [engine, sid] of [['claude', '11111111-2222-4333-8444-555555555555'], ['codex', 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee']]) {
  const transcript = `${base}/transcripts/${engine}-${sid}.jsonl`;
  const meta = engine === 'claude' ? { type: 'ai-title', sessionId: sid, cwd: root, aiTitle: 'Retry fixture' } : { type: 'session_meta', payload: { id: sid, cwd: root } };
  fs.writeFileSync(transcript, JSON.stringify(meta) + '\n');
  const fail = engine === 'claude'
    ? `printf '{"type":"assistant","timestamp":"%s","isApiErrorMessage":true,"error":"server_error","message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"503 no eligible upstream account"}]}}\\n' "$at" >&3`
    : `printf '{"type":"event_msg","timestamp":"%s","payload":{"type":"task_complete","error":{"message":"503 upstream failed"}}}\\n' "$at" >&3`;
  fs.writeFileSync(`${base}/bin/${engine}`, `#!/bin/bash
if [[ "$1" != --fixture-native ]]; then echo 'Native retry fixture 1.0'; exit 0; fi
stty -echo
exec 3>>${q(transcript)}
mark=${engine === 'claude' ? '❯' : '›'}
draw() { printf '\\033[2J\\033[H%s\\r\\n%s ' "$1" "$mark"; }
fail() { at=$(date -u +%Y-%m-%dT%H:%M:%S.%NZ); ${fail}; draw 'Upstream error'; }
fail
while IFS= read -r line; do
 printf '%s\\n' "$line" >> ${q(`${base}/${engine}-input.log`)}
 case "$line" in
 fail) fail ;;
 draft) draw 'Upstream error'; printf '用户草稿' ;;
 esac
done
`, { mode: 0o755 });
}
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' } }));
const port = await freePort(), daemonLog = fs.openSync(`${base}/daemon.log`, 'a');
let auth, browser;
const checks = [], errors = [], sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 30000) { let last; const end = Date.now() + timeout; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw new Error(`${label}: ${JSON.stringify(last)}`); }
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
const ok = (v, text) => { assert.ok(v, text); checks.push(text); console.log('PASS', text); };
const wakes = async (t) => (await api('GET', `/api/terminals/${t.id}/wakes`)).items.filter((it) => it.source === 'auto-continue');
try {
  spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', daemonLog, daemonLog] });
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Retry project', [root]);
  const terms = [];
  for (const engine of ['claude', 'codex']) {
    const t = await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: `root:${root}`, cols: 120, rows: 30 });
    await api('POST', `/api/terminals/${t.id}/input`, { data: `${q(`${base}/bin/${engine}`)} --fixture-native\n` });
    await until(async () => (await api('GET', `/api/terminals/${t.id}`)).unmanaged?.state === 'error', `${engine} bound native error`);
    terms.push(t);
  }
  ok((await Promise.all(terms.map(wakes))).every((v) => !v.length), 'auto-retry defaults off for native upstream failures');
  const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  browser = await (pw.default || pw).chromium.launch({ headless: true, executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] });
  const page = await browser.newPage({ viewport: { width: 1920, height: 1000 } });
  page.on('pageerror', (e) => errors.push(e.message));
  await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
  await api('PUT', '/api/agents/continue/settings', { errors: true });
  const pending = await until(async () => { const v = await Promise.all(terms.map(wakes)); return v.every((a) => a.some((it) => it.status === 'pending')) && v.map((a) => a.find((it) => it.status === 'pending')); }, 'both scheduled by daemon');
  await page.locator('.agent-row.unmanaged .terminal-continue').filter({ hasText: /上游中断，\d\d:\d\d 第 1\/3 次自动续跑/ }).first().waitFor();
  ok(await page.locator('.agent-row.unmanaged .terminal-continue').count() === 2, 'Claude and Codex sidebar cards show bounded retry time');
  ok(Math.abs(Date.parse(pending[0].notBefore) - Date.parse(pending[1].notBefore)) >= 5000, 'same-host schedules stagger at least five seconds');
  ok(await page.locator('.agent-row.unmanaged .terminal-continue').evaluateAll((nodes) => nodes.every((n) => { const r = n.getBoundingClientRect(); return r.left >= 0 && r.right <= n.closest('.ws-card').getBoundingClientRect().right + 1; })), 'retry controls fit within the sidebar card');
  await page.screenshot({ path: `${shots}/pending.png` });
  const row = (id) => page.locator(`.agent-row[data-id="agent:${id}"]`);
  await row(terms[0].id).getByRole('button', { name: '取消', exact: true }).click();
  await until(async () => (await wakes(terms[0]))[0]?.status === 'cancelled', 'cancelled receipt');
  ok(true, 'card cancel persists without rearming the same native error');
  await row(terms[1].id).getByRole('button', { name: '立即继续', exact: true }).click();
  await until(async () => (await wakes(terms[1]))[0]?.status === 'delivered', 'immediate shared delivery');
  ok(fs.readFileSync(`${base}/codex-input.log`, 'utf8').includes('[Argo 自动续跑]'), 'continue-now writes source-prefixed message to failing native session');
  await api('POST', `/api/terminals/${terms[0].id}/input`, { data: 'fail\n' });
  const next = await until(async () => (await wakes(terms[0])).find((it) => it.status === 'pending'), 'new error scheduled');
  await row(terms[0].id).locator(`.terminal-continue[data-wake="${next.id}"]`).waitFor();
  await api('POST', `/api/terminals/${terms[0].id}/input`, { data: 'draft\n' });
  const response = page.waitForResponse((r) => r.request().method() === 'POST' && r.url().endsWith(`/wakes/${next.id}/continue`));
  await row(terms[0].id).getByRole('button', { name: '立即继续', exact: true }).click();
  assert.equal((await response).status(), 200);
  await until(async () => (await wakes(terms[0])).some((it) => it.status === 'discarded' && it.reason.includes('输入框')), 'draft refuses retry');
  await row(terms[0].id).locator('.terminal-continue').filter({ hasText: '输入框' }).waitFor();
  ok(!fs.readFileSync(`${base}/claude-input.log`, 'utf8').includes('[Argo 自动续跑]'), 'draft remains intact and card keeps the stop reason');
  ok(errors.length === 0, 'Chromium has no runtime errors');
  await page.screenshot({ path: `${shots}/stopped.png` });
} catch (e) {
  errors.push(e.stack); console.error(e.stack); process.exitCode = 1;
  if (browser) await browser.contexts()[0]?.pages()[0]?.screenshot({ path: `${shots}/failure.png` });
} finally {
  if (browser) await browser.close();
  fs.writeFileSync(`${shots}/result.json`, JSON.stringify({ checks, errors }, null, 2));
  const owned = recordOwned(env);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* private marker cleanup below */ }
  const residual = await stopOwned(owned, env);
  fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, residualPIDs: residual }, null, 2));
  if (residual.length) process.exitCode = 1;
  if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
  if (!argv.includes('--keep') && !process.exitCode) fs.rmSync(base, { recursive: true, force: true });
}
