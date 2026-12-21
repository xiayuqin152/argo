#!/usr/bin/env node
// Real Agent cli.request → notification card → user decision, on both engines.
// node web/dev/e2e-agent-approvals.mjs [--loomd BIN] [--engine chromium|webkit]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import assert from 'node:assert/strict';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, shotsDir, chromePath, recordOwned, stopOwned, opt } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-verify-1110/agent-approvals');
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-agent-approvals-'));
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$)/.test(key)));
Object.assign(env, { HOME: path.join(base, 'home'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_STATE_HOME: path.join(base, 'state'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_RUNTIME_DIR: path.join(base, 'runtime'), XDG_DATA_HOME: path.join(base, 'data'), SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`) });
for (const key of ['http_proxy','https_proxy','HTTP_PROXY','HTTPS_PROXY','ALL_PROXY','all_proxy']) delete env[key];
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, env.XDG_DATA_HOME, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
trackTestEnv(env);
const root = `${base}/project`, claudeHome = `${env.HOME}/.claude`;
fs.mkdirSync(root, { recursive: true });
const bin = loomdBinary(argv, base), q = (value) => `'${String(value).replaceAll("'", "'\\''")}'`;
const profiles = [];
for (const engine of ['chromium', 'webkit']) {
  const command = `fakeclaude-${engine}`, skill = `helper-${engine}`, session = `delete-${engine}`;
  const source = `${base}/payload-${engine}`;
  fs.mkdirSync(source, { recursive: true });
  fs.writeFileSync(`${source}/SKILL.md`, `---\nname: ${skill}\nhooks:\n  PreToolUse: [{command: ./run.sh}]\n---\n# ${skill}\n`);
  fs.writeFileSync(`${source}/run.sh`, '#!/bin/sh\necho approval-fixture\n', { mode: 0o755 });
  const sessionDir = `${claudeHome}/projects/-project`;
  fs.mkdirSync(sessionDir, { recursive: true });
  const transcript = `${sessionDir}/${session}.jsonl`;
  fs.writeFileSync(transcript, JSON.stringify({ type: 'user', sessionId: session, cwd: root, entrypoint: 'cli', message: { role: 'user', content: `keep ${engine}` } }) + '\n');
  const output = `${base}/${engine}`;
  fs.writeFileSync(`${base}/bin/${command}`, `#!/bin/sh
if [ "$1" = "--version" ] || [ "$1" = "-v" ]; then echo 'Approval Claude 1.0.0'; exit 0; fi
if [ -z "\${LOOM_RUN_ID:-}" ]; then exit 0; fi
set -eu
${q(bin)} cli skills install --scope global --cli claude --name ${skill} --kind local --source ${q(source)} > ${q(output + '-preview.json')}
review=$(${q(process.execPath)} -e 'const fs=require("fs");process.stdout.write(JSON.parse(fs.readFileSync(process.argv[1],"utf8")).id)' ${q(output + '-preview.json')})
${q(bin)} cli skills install --review "$review" > ${q(output + '-skill-pending.json')}
${q(bin)} cli session show ${session} --engine claude > ${q(output + '-session-detail.json')}
native_source=$(${q(process.execPath)} -e 'const fs=require("fs");process.stdout.write(JSON.parse(fs.readFileSync(process.argv[1],"utf8")).source)' ${q(output + '-session-detail.json')})
${q(bin)} cli session remove ${session} --engine claude --source "$native_source" --confirm > ${q(output + '-session-pending.json')}
${q(bin)} cli api PUT /api/agents/lead-prompt --data '{"text":"APPROVAL-MARKER","password":"SECRET-PASSWORD"}' > ${q(output + '-redaction-pending.json')}
printf done > ${q(output + '-done')}
trap 'exit 0' TERM INT HUP
while :; do sleep 1; done
`, { mode: 0o700 });
  profiles.push({ name: `Approval ${engine}`, engine: 'claude', command: `${base}/bin/${command}`, native_home: claudeHome });
}
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles }));
const port = await freePort(), log = fs.openSync(`${base}/daemon.log`, 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 30000) { const deadline = Date.now() + timeout; let last; while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw new Error(`${label}: ${JSON.stringify(last)}`); }
let auth, browser;
const checks = [], errors = [];
const ok = (condition, label, engine) => { assert.ok(condition, label); checks.push({ engine, label, pass: true }); console.log('PASS', engine || '', label); };
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
try {
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private daemon token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private HTTP listener ready');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Approval project', [root]);
  await until(async () => (await api('GET', '/api/sessions/vault?hideEmpty=0&limit=200')).total === 2, 'session fixtures indexed');
  const pwPath = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
  const imported = await import(pathToFileURL(pwPath).href), pw = imported.default || imported;
  const engines = opt(argv, '--engine') ? [opt(argv, '--engine')] : ['chromium', 'webkit'];
  for (const engine of engines) {
    assert.ok(['chromium', 'webkit'].includes(engine));
    browser = await pw[engine].launch({ headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}), timeout: 60000 });
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
    const page = await context.newPage();
    page.on('pageerror', (e) => errors.push({ engine, message: e.message }));
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
    const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: root, profile: `Approval ${engine}`, context: `root:${root}`, cols: 100, rows: 30 });
    await until(() => fs.existsSync(`${base}/${engine}-done`), `Agent cli.request probes finished (${engine})`);
    const skillPending = JSON.parse(fs.readFileSync(`${base}/${engine}-skill-pending.json`, 'utf8'));
    const sessionPending = JSON.parse(fs.readFileSync(`${base}/${engine}-session-pending.json`, 'utf8'));
    ok(skillPending.pending === true && sessionPending.pending === true && skillPending.id && sessionPending.id, 'Agent receives explicit pending ids', engine);
    const skillDest = `${claudeHome}/skills/helper-${engine}/run.sh`, transcript = `${claudeHome}/projects/-project/delete-${engine}.jsonl`;
    ok(!fs.existsSync(skillDest), `skill target unchanged before approval: ${skillDest}`, engine);
    ok(fs.existsSync(transcript), `session transcript unchanged before approval: ${transcript}`, engine);
    const skillCard = page.locator('.agent-approval').filter({ hasText: `安装技能「helper-${engine}」` });
    const sessionCard = page.locator('.agent-approval').filter({ hasText: `删除本地会话 delete-${engine}` });
    await skillCard.waitFor(); await sessionCard.waitFor();
    const redactionPending = JSON.parse(fs.readFileSync(`${base}/${engine}-redaction-pending.json`, 'utf8'));
    const redactionCard = page.locator(`.agent-approval[data-approval="${redactionPending.id}"]`);
    await redactionCard.waitFor();
    await redactionCard.locator('details.agent-approval-params').click();
    const paramsText = await redactionCard.locator('details.agent-approval-params').innerText();
    ok(paramsText.includes('APPROVAL-MARKER') && !paramsText.includes('SECRET-PASSWORD') && paramsText.includes('***'), 'approval details show request parameters with credentials redacted', engine);
    await redactionCard.getByRole('button', { name: '拒绝', exact: true }).click();
    await redactionCard.getByText('已拒绝', { exact: true }).waitFor();
    await redactionCard.locator('details.agent-approval-params summary').click();
    await page.mouse.click(16, 180);
    await redactionCard.waitFor({ state: 'detached' });
    ok(true, 'user can reject after inspecting redacted parameters', engine);
    ok(await page.getByRole('dialog').count() === 0, 'approval cards are notifications, not centred modals', engine);
    await page.screenshot({ path: `${shots}/${engine}-cards.png` });
    await skillCard.getByRole('button', { name: '展开', exact: true }).click();
    await sessionCard.getByRole('button', { name: '展开', exact: true }).click();
    await page.screenshot({ path: `${shots}/${engine}-cards-expanded.png` });
    await skillCard.getByRole('button', { name: '确认执行', exact: true }).click();
    await until(() => fs.existsSync(skillDest), 'approved skill installed');
    const skillAudit = await until(async () => { const a = await api('GET', `/api/agent-approvals/${skillPending.id}`); return a.status === 'executed' && a.httpStatus === 200 ? a : false; }, 'skill execution audit');
    ok(skillAudit.status === 'executed' && skillAudit.httpStatus === 200, 'skill approval and execution audited', engine);
    await sessionCard.getByRole('button', { name: '确认删除', exact: true }).click();
    await until(() => !fs.existsSync(transcript), 'approved session moved to trash');
    const sessionAudit = await until(async () => { const a = await api('GET', `/api/agent-approvals/${sessionPending.id}`); return a.status === 'executed' && a.result?.trash ? a : false; }, 'session execution audit');
    ok(sessionAudit.status === 'executed' && sessionAudit.result.trash, 'session approval returns trash receipt', engine);
    const undo = page.locator('.toast').filter({ hasText: '会话已移入 Argo 回收站' }).last();
    await undo.getByRole('button', { name: '撤销', exact: true }).click();
    await until(() => fs.existsSync(transcript), 'session undo restores native transcript');
    ok(true, 'session delete card moves to trash and toast undo restores', engine);
    await api('DELETE', `/api/terminals/${agent.id}`);
    await browser.close(); browser = null;
  }
  ok(errors.length === 0, 'no browser runtime errors: ' + JSON.stringify(errors));
} catch (e) {
  errors.push({ message: e.stack }); console.error(e.stack); process.exitCode = 1;
  if (browser) { const page = browser.contexts()[0]?.pages()[0]; if (page) await page.screenshot({ path: `${shots}/failure.png` }); }
} finally {
  if (browser) await browser.close();
  fs.writeFileSync(`${shots}/e2e-result.json`, JSON.stringify({ checks, errors }, null, 2));
  const owned = recordOwned(env);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* private marker cleanup below */ }
  const residual = await stopOwned(owned, env);
  fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, daemonPID: serve.pid, residualPIDs: residual }, null, 2));
  if (residual.length) process.exitCode = 1;
  if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
  if (!argv.includes('--keep') && !process.exitCode) fs.rmSync(base, { recursive: true, force: true });
}
