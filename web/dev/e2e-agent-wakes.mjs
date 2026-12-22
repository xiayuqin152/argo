#!/usr/bin/env node
// Real private daemon + PTY + authenticated CLI + Chromium. No model or user terminal.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { ownedTempDir, registerProcess, registerDisposer, disposeAll } from './test-resources.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const shots = opt(argv, '--shots', '/tmp/argo-agent-wakes');
const engine = opt(argv, '--engine', 'chromium');
if (!['chromium', 'webkit'].includes(engine)) throw new Error('--engine must be chromium or webkit');
fs.mkdirSync(shots, { recursive: true });
const base = ownedTempDir('argo-wakes-e2e-');
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|http_proxy$|https_proxy$|all_proxy$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(d, { recursive: true });
trackTestEnv(env);
const bin = loomdBinary(argv, base);
fs.symlinkSync(bin, `${base}/bin/argo`);
const root = `${base}/project`;
fs.mkdirSync(root);
const q = (s) => `'${String(s).replaceAll("'", "'\\''")}'`;
const CODEX_SID = '01a1c0de-0000-7000-8000-00000000a11e';
for (const [command, label, managed] of [['wakecc', '托管复查', true], ['codex', 'list', false]]) {
  fs.writeFileSync(`${base}/bin/${command}`, `#!/bin/bash
${managed ? 'if [[ -z "$LOOM_RUN_ID" ]]; then' : 'if [[ "$1" != --fixture-native ]]; then'} echo 'Wake fixture 1.0'; exit 0; fi
stty -echo
${managed ? '' : `# A hand-started Codex is bound to its native session through the rollout it
# holds open; a wake from a CLI without that evidence is refused.
f="$HOME/.codex/sessions/2026/11/01/rollout-${CODEX_SID}.jsonl"
mkdir -p "\${f%/*}"
printf '%s\\n' '{"type":"session_meta","payload":{"id":"${CODEX_SID}","cwd":"${root}"}}' > "$f"
exec 3>>"$f"
`}${q(bin)} agent wake --in 1h ${q(label)} > ${q(`${base}/${command}-wake.json`)} 2> ${q(`${base}/${command}-error`)}
${q(bin)} agent wake list > ${q(`${base}/${command}-list.json`)}
${managed ? `${q(bin)} agent queue list > ${q(`${base}/queue-list.json`)}` : ''}
${q(bin)} cli api GET ${managed ? '/api/agents/not-my-run/queue' : '/api/terminals/not-my-terminal/wakes'} > ${q(`${base}/${command}-foreign.json`)} 2> ${q(`${base}/${command}-foreign-error`)}
${managed ? '' : `${q(bin)} cli api PUT /api/agents/lead-prompt --data '{"text":"SELFWAKE-PRIVATE-BODY"}' > ${q(`${base}/codex-approval.json`)}`}
printf '\\033[2J\\033[H处理完成。\\r\\n${managed ? '❯' : '›'} '
printf '\\033]7501;state=done:app=${managed ? 'claude-code' : 'codex'}\\033\\\\'
while IFS= read -r line; do printf '%s\\n' "$line" >> ${q(`${base}/${command}-input.log`)}; done
`, { mode: 0o755 });
}
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Wake fixture', engine: 'claude', command: 'wakecc' }] }));
const port = await freePort();
const daemonLog = fs.openSync(`${base}/daemon.log`, 'a');
let serve, auth, browser, closeBrowser = () => {};
const start = () => { serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', daemonLog, daemonLog] }); registerProcess(serve, env); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 30000) { let last; const end = Date.now() + timeout; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw new Error(`${label}: ${JSON.stringify(last)}`); }
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
const checks = [], errors = [];
const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('PASS', label); };
try {
  start();
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Wake project', [root]);
  const managed = await api('POST', '/api/agents', { ws: ws.id, cwd: root, profile: 'Wake fixture', context: `root:${root}`, cols: 100, rows: 30 });
  const term = await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: `root:${root}`, cols: 100, rows: 30 });
  await api('POST', `/api/terminals/${term.id}/input`, { data: `${base}/bin/codex --fixture-native\n` });
  await until(() => ['wakecc', 'codex'].every((c) => fs.existsSync(`${base}/${c}-list.json`) && fs.statSync(`${base}/${c}-list.json`).size), 'CLI wake and list');
  await until(() => ['wakecc', 'codex'].every((c) => fs.existsSync(`${base}/${c}-foreign-error`) && fs.statSync(`${base}/${c}-foreign-error`).size), 'authenticated ownership rejections');
  ok(['wakecc', 'codex'].every((c) => fs.readFileSync(`${base}/${c}-foreign-error`, 'utf8').includes('403')), 'socket-derived Agent identities reject foreign runs and terminals');
  const m = await until(() => JSON.parse(fs.readFileSync(`${base}/wakecc-wake.json`, 'utf8')), 'managed wake receipt');
  const u = await until(() => JSON.parse(fs.readFileSync(`${base}/codex-wake.json`, 'utf8')), 'unmanaged wake receipt');
  ok(m.item?.text === '[Argo 定时] 托管复查' && u.text === '[Argo 定时] list', 'authenticated managed and hand-started CLI schedule their own messages');
  await until(() => fs.existsSync(`${base}/queue-list.json`) && fs.statSync(`${base}/queue-list.json`).size, 'queue list completed');
  ok((await until(() => JSON.parse(fs.readFileSync(`${base}/queue-list.json`, 'utf8')), 'queue receipt')).later.length === 1, 'agent queue list uses existing managed schedule');
  await until(() => fs.existsSync(`${base}/codex-approval.json`) && fs.statSync(`${base}/codex-approval.json`).size, 'unmanaged approval pending');
  const approval = await until(() => JSON.parse(fs.readFileSync(`${base}/codex-approval.json`, 'utf8')), 'approval receipt');
  ok(approval.pending === true && approval.id, 'unmanaged global writes create user approval cards');
  const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  browser = await (pw.default || pw)[engine].launch({ headless: true, env, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
  closeBrowser = registerDisposer(() => browser.close());
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
  page.on('pageerror', (e) => errors.push(e.message));
  await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
  await page.getByRole('button', { name: /^定时 1 条，下一条/ }).first().waitFor();
  ok(await page.locator('.agent-row.unmanaged .agent-scheduled').count() === 1, 'unmanaged sidebar shows timer count and next time');
  ok(await page.locator('.agent-row:not(.unmanaged) .agent-scheduled').count() >= 1, 'managed sidebar shows timer count and next time');
  await page.screenshot({ path: `${shots}/scheduled.png` });
  const approvalCard = page.locator(`.agent-approval[data-approval="${approval.id}"]`);
  await approvalCard.getByRole('button', { name: '拒绝', exact: true }).click();
  const receipt = await until(async () => (await api('GET', `/api/terminals/${term.id}/wakes`)).items.find((it) => it.source === 'approval' && it.text.includes(approval.id)), 'approval feedback receipt');
  ok(receipt.text.includes('已拒绝') && !receipt.text.includes('SELFWAKE-PRIVATE-BODY'), 'unmanaged approval returns a status template without its body');
  // A real daemon restart keeps the same terminal and pending message.
  execFileSync(bin, ['stop'], { env, timeout: 15000, stdio: 'pipe' });
  start();
  await until(() => api('GET', '/api/health'), 'daemon restarted');
  const restored = await api('GET', `/api/terminals/${term.id}/wakes`);
  ok(restored.items.some((it) => it.id === u.id && it.status === 'pending'), 'unmanaged timer survives daemon restart');
  await page.reload();
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
  for (const selector of ['.agent-row.unmanaged .agent-scheduled', '.agent-row:not(.unmanaged) .agent-scheduled']) {
    const timer = page.locator(selector).first();
    await timer.waitFor();
    assert.match(await timer.getAttribute('aria-label'), /^定时 1 条，下一条/);
    assert.match(await timer.innerText(), /\d{1,2}:\d{2}/);
    await timer.click();
    const dialog = page.getByRole('dialog');
    await dialog.getByRole('button', { name: '取消', exact: true }).click();
    await dialog.getByText('没有待发的定时消息').waitFor();
    await timer.waitFor({ state: 'detached' });
    await dialog.getByRole('button', { name: '关闭', exact: true }).last().click();
  }
  ok((await api('GET', `/api/terminals/${term.id}/wakes`)).items.find((it) => it.id === u.id).status === 'cancelled', 'page cancels unmanaged timer and retains receipt');
  ok((await api('GET', `/api/agents/${managed.agent.run}/queue`)).later.length === 0, 'page cancels managed timer through existing queue');
  ok(errors.length === 0, `${engine} has no runtime errors`);
  await page.screenshot({ path: `${shots}/cancelled.png` });
} catch (e) {
  errors.push(e.stack); console.error(e.stack); process.exitCode = 1;
  if (browser) await browser.contexts()[0]?.pages()[0]?.screenshot({ path: `${shots}/failure.png` });
} finally {
  await disposeAll([
    () => closeBrowser(),
    () => fs.writeFileSync(`${shots}/result.json`, JSON.stringify({ engine, checks, errors }, null, 2)),
    async () => {
      const owned = recordOwned(env);
      try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* exact private owner cleanup follows */ }
      const residual = await stopOwned(owned, env);
      fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, residualPIDs: residual }, null, 2));
      if (residual.length) process.exitCode = 1;
    },
    () => fs.closeSync(daemonLog),
    () => {
      if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
      else if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
    },
  ]);
}
