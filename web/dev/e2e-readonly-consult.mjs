#!/usr/bin/env node
// Read-only multi-Agent consultation on a private real loomd + ptyd. Three
// native fake Agents: A readonly, B full, C readonly but unselected. Covers
// exact targeting, inline non-readonly confirmation, partial answers, per-column
// follow-up, persisted reopen, Chromium + WebKit, and dark/light-token shots.
// node web/dev/e2e-readonly-consult.mjs --engine both --loomd BIN --shots DIR
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, shotsDir, chromePath, recordOwned, stopOwned, opt } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-verify-1110/feat-readonly-consult');
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-consult-'));
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|GIT_)/.test(k)));
Object.assign(env, {
  HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`,
  LOOM_CLI_PATH: `${base}/bin`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`),
});
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const p of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(p, { recursive: true, mode: 0o700 });
trackTestEnv(env);
const bin = loomdBinary(argv, base);
const dev = path.dirname(new URL(import.meta.url).pathname);
for (const [name, ctl] of [['fakea', 'ctl-a'], ['fakeb', 'ctl-b'], ['fakec', 'ctl-c']]) {
  fs.mkdirSync(`${base}/${ctl}`, { recursive: true });
  fs.writeFileSync(`${base}/bin/${name}`, `#!/bin/sh\nFAKE_NAME=${name} FAKE_CTL=${base}/${ctl} FAKE_LEDGER=${base}/ledger.jsonl FAKE_LOOMD=${JSON.stringify(bin)} exec node ${JSON.stringify(path.join(dev, 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
}
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'FakeA', engine: 'claude', command: 'fakea' },
  { name: 'FakeB', engine: 'claude', command: 'fakeb' },
  { name: 'FakeC', engine: 'claude', command: 'fakec' },
] }), { mode: 0o600 });
const port = await freePort(), log = fs.openSync(`${base}/daemon.log`, 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
const checks = [], errors = [], deliveries = [];
const ok = (condition, label, engine) => { assert.ok(condition, label); checks.push({ engine, label, pass: true }); console.log('PASS', engine || '', label); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 30000) { const end = Date.now() + timeout; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); } throw Error(`${label}: ${last}`); }
let auth, browser;
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) }); const text = await r.text(); if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${text}`); return text ? JSON.parse(text) : null; };
const records = (ws) => api('GET', `/api/workspaces/${ws}/consults`).then((r) => r.items);
const LIGHT_TOKENS = `:root { color-scheme: light; --background:#fafafa; --card:#ffffff; --popover:#ffffff; --worktree-sidebar:#f4f4f5; --worktree-sidebar-accent:#e4e4e7; --worktree-sidebar-ring:#a1a1aa; --editor-surface:#ffffff; --pane:#f4f4f5; --secondary:#e4e4e7; --accent:#d4d4d8; --border:#00000018; --input:#00000026; --ring:#52525b; --foreground:#18181b; --muted-foreground:#52525b; --accent-half:#e4e4e7; --primary:#27272a; --primary-foreground:#fafafa; --link:#475569; --agent-working:#854d0e; --agent-question-text:#9a3412; --agent-done:#047857; --agent-error:#dc2626; --agent-error-text:#b91c1c; --status-warn:#854d0e; --status-ok:#047857; --status-bad:#b91c1c; }`;

try {
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'daemon token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private listener');
  const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  const requested = opt(argv, '--engine', 'chromium'), engines = requested === 'both' ? ['chromium', 'webkit'] : [requested];
  for (const engine of engines) {
    for (const ctl of ['ctl-a', 'ctl-b', 'ctl-c']) for (const f of fs.readdirSync(`${base}/${ctl}`)) fs.rmSync(`${base}/${ctl}/${f}`, { force: true });
    const root = `${base}/repo-${engine}`;
    fs.mkdirSync(root, { recursive: true });
    const ws = await createProjectFixture((p, b, m) => api(m, p, b), `Consult ${engine}`, [root]);
    browser = await pw[engine].launch({ env, headless: true, timeout: 60000, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
    const context = await browser.newContext({ viewport: { width: 1500, height: 1000 } }), page = await context.newPage();
    page.on('pageerror', (e) => errors.push({ engine, message: e.stack || e.message }));
    page.on('request', (r) => { const u = new URL(r.url()); const m = u.pathname.match(/^\/api\/agents\/([^/]+)\/queue$/); if (m && r.method() === 'POST') deliveries.push({ engine, run: decodeURIComponent(m[1]), body: r.postData() }); });
    const shot = async (name) => { await page.screenshot({ path: `${shots}/${engine}-${name}.png`, fullPage: true }); };
    try {
      await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
      await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
      await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
      const launch = async (profile, autonomy) => page.evaluate(async ({ profile, autonomy, root }) => {
        const i = await __loom.term.newAgent(profile, root, autonomy ? { autonomy } : {});
        return { id: i.id, run: i.agent?.run };
      }, { profile, autonomy, root });
      const A = await launch('FakeA', 'readonly'), B = await launch('FakeB', ''), C = await launch('FakeC', 'readonly');
      for (const a of [A, B, C]) await until(() => page.evaluate((run) => __loom.app.agents.get(run)?.engine === 'claude', a.run), `card ${a.run}`);
      const cards = await api('GET', `/api/agents?ws=${ws.id}`);
      const cardA = cards.find((x) => x.run === A.run), cardB = cards.find((x) => x.run === B.run);
      ok(cardA.autonomy === 'readonly' && !cardB.autonomy, 'card exposes the explicit readonly level without widening B', engine);
      await page.evaluate((id) => __loom.term.focusTerminal(id), A.id);
      await page.evaluate(async (id) => {
        const m = await import('/js/code-context.js');
        m.addQuote(id, { kind: 'terminal', label: '引用 lock.go · 2 行', title: 'lock.go', text: 'mu.Lock()\ndefer mu.Unlock()' });
        const ta = document.querySelector('.dq-composer .dq-input');
        ta.value = '来自当前输入框的会诊草稿';
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      }, A.id);
      await page.locator('.consult-from-composer:visible').click();
      const pane = page.locator('.consult-pane:visible');
      await pane.getByLabel('会诊问题', { exact: true }).waitFor();
      ok(await pane.getByLabel('会诊问题', { exact: true }).inputValue() === '来自当前输入框的会诊草稿' && (await pane.getByLabel('会诊引用或证据（可选）', { exact: true }).inputValue()).includes('mu.Lock()\ndefer mu.Unlock()'), 'composer draft and selected quote are carried into the consult form', engine);
      ok(await page.getByRole('tab', { name: '只读会诊', exact: true }).count() === 1 && await page.locator('.dialog:visible').count() === 0, 'consult opens as a regular main-area tab, not a modal', engine);
      const question = '比较这个只读方案 [fake {"hold":"wait-consult","sleep":1}]';
      await pane.getByLabel('会诊问题', { exact: true }).fill(question);
      await pane.locator(`.consult-target[data-run="${A.run}"] input`).check();
      await pane.locator(`.consult-target[data-run="${B.run}"] input`).check();
      await pane.locator(`.consult-target[data-run="${C.run}"] input`).uncheck();
      ok(!await pane.locator(`.consult-target[data-run="${C.run}"] input`).isChecked(), 'C is explicitly excluded from the selected targets', engine);
      await pane.locator('.consult-send').click();
      await pane.locator('.consult-confirm').waitFor();
      ok((await pane.locator('.consult-confirm').innerText()).includes('权限档保持不变'), 'non-readonly B requires an inline explicit warning', engine);
      ok((await records(ws.id)).length === 0 && deliveries.filter((x) => x.engine === engine).length === 0, 'nothing is persisted or delivered before confirmation', engine);
      await shot('01-non-readonly-confirm-dark');
      await pane.getByRole('button', { name: '确认只读会诊并发送', exact: true }).click();
      await until(async () => (await records(ws.id)).length === 1, 'consult record created', 30000);
      const record = (await records(ws.id))[0];
      ok(record.targets.length === 2 && record.targets.some((t) => t.run === A.run) && record.targets.some((t) => t.run === B.run) && !record.targets.some((t) => t.run === C.run), 'record and delivery contain exactly A and B, never C', engine);
      await until(async () => {
        const [a, b] = await Promise.all([api('GET', `/api/agents/${A.run}/answer`), api('GET', `/api/agents/${B.run}/answer`)]);
        return a.prompt?.text.includes('只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。') && b.prompt?.text.includes('只读调查，不修改文件。只回答，不执行修改或会改变外部状态的命令。') && a.prompt.text.includes(record.id) && b.prompt.text.includes(record.id) && a.prompt.text.includes('mu.Lock()\ndefer mu.Unlock()');
      }, 'same readonly prompt and evidence reached both selected native turns');
      const untouched = await api('GET', `/api/agents/${C.run}/answer`);
      ok(!untouched.prompt?.text.includes(record.id) && !deliveries.some((x) => x.engine === engine && x.run === C.run), 'unselected C receives neither queue write nor native prompt', engine);
      const afterSendCards = await api('GET', `/api/agents?ws=${ws.id}`);
      ok(afterSendCards.find((x) => x.run === B.run).autonomy !== 'readonly' && afterSendCards.find((x) => x.run === A.run).autonomy === 'readonly', 'confirmation did not change either permission level', engine);

      fs.writeFileSync(`${base}/ctl-a/wait-consult`, 'release A only');
      await until(async () => (await records(ws.id))[0].targets.find((t) => t.run === A.run).replies[0].status === 'answered', 'A answer collected');
      await pane.locator(`.consult-column[data-run="${A.run}"][data-status="answered"]`).waitFor();
      await pane.locator(`.consult-column[data-run="${B.run}"][data-status="waiting"]`).waitFor();
      ok(true, 'A answered while B is still held: partial columns render independently', engine);
      await shot('02-partial-answers-dark');
      fs.writeFileSync(`${base}/ctl-b/wait-consult`, 'release B');
      await until(async () => (await records(ws.id))[0].targets.every((t) => t.replies[0].status === 'answered'), 'both initial answers collected');
      const sentA = deliveries.filter((x) => x.engine === engine && x.run === A.run).length;
      const sentB = deliveries.filter((x) => x.engine === engine && x.run === B.run).length;
      const colA = pane.locator(`.consult-column[data-run="${A.run}"]`);
      await colA.locator('.consult-follow').click();
      await colA.getByLabel(`追问 ${record.targets.find((t) => t.run === A.run).name}`, { exact: true }).fill('补充甲的只读依据 [fake {"sleep":1}]');
      await colA.getByRole('button', { name: '发送追问', exact: true }).click();
      await until(async () => { const r = (await records(ws.id))[0]; return r.targets.find((t) => t.run === A.run).replies.length === 2 && r.targets.find((t) => t.run === A.run).replies[1].status === 'answered'; }, 'A follow-up collected');
      ok((await records(ws.id))[0].targets.find((t) => t.run === B.run).replies.length === 1 && deliveries.filter((x) => x.engine === engine && x.run === B.run).length === sentB, 'A follow-up does not create a reply or delivery for B', engine);
      ok(deliveries.filter((x) => x.engine === engine && x.run === A.run).length === sentA + 1, 'A follow-up is delivered once to A only', engine);
      await colA.locator('.consult-previous summary').click();
      ok(await colA.locator('.consult-previous .consult-answer').count() === 1, 'the initial A answer remains available after the follow-up', engine);

      const colB = pane.locator(`.consult-column[data-run="${B.run}"]`);
      await colB.locator('.consult-follow').click();
      await colB.getByLabel(`追问 ${record.targets.find((t) => t.run === B.run).name}`, { exact: true }).fill('补充乙的只读依据 [fake {"sleep":1}]');
      await colB.getByRole('button', { name: '发送追问', exact: true }).click();
      await colB.locator('.consult-confirm').waitFor();
      ok((await records(ws.id))[0].targets.find((t) => t.run === B.run).replies.length === 1 && deliveries.filter((x) => x.engine === engine && x.run === B.run).length === sentB, 'B follow-up also waits for non-readonly confirmation', engine);
      await colB.getByRole('button', { name: '确认只读会诊并发送', exact: true }).click();
      await until(async () => { const r = (await records(ws.id))[0]; return r.targets.find((t) => t.run === B.run).replies.length === 2 && r.targets.find((t) => t.run === B.run).replies[1].status === 'answered'; }, 'B confirmed follow-up collected');
      ok((await records(ws.id))[0].targets.find((t) => t.run === A.run).replies.length === 2, 'B follow-up leaves A replies unchanged', engine);
      await shot('03-all-answers-dark');

      await page.getByRole('tab', { name: '只读会诊', exact: true }).getByRole('button', { name: '关闭标签', exact: true }).click();
      await page.locator('.consult-pane').waitFor({ state: 'detached' });
      await page.getByRole('button', { name: '更多工具', exact: true }).click(); await page.locator('.menu [data-item-key="只读会诊"]').click();
      await page.locator('.consult-pane:visible .consult-record').waitFor();
      ok(await page.locator('.consult-pane:visible .consult-column').count() === 2, 'closing and reopening the tab restores the saved record', engine);
      const beforeReload = deliveries.filter((x) => x.engine === engine).length;
      await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
      if (await page.evaluate((id) => __loom.app.wsId !== id, ws.id)) await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
      await page.getByRole('button', { name: '更多工具', exact: true }).click(); await page.locator('.menu [data-item-key="只读会诊"]').click();
      await page.locator('.consult-pane:visible .consult-record').waitFor();
      await page.locator('.consult-pane:visible .consult-column[data-status="answered"]').first().waitFor();
      ok(await page.locator('.consult-pane:visible .consult-history-row').count() === 1 && deliveries.filter((x) => x.engine === engine).length === beforeReload, 'page reload reopens persisted answers without resending', engine);
      const onDisk = fs.readFileSync(`${env.XDG_CONFIG_HOME}/loom/workspaces.json`, 'utf8');
      ok(onDisk.includes(record.id) && onDisk.includes('补充甲的只读依据') && onDisk.includes('补充乙的只读依据'), 'workspace record on disk contains the consultation and both follow-ups', engine);
      await shot('04-reopened-dark');
      await page.addStyleTag({ content: LIGHT_TOKENS });
      await shot('05-reopened-light-tokens');
      ok(errors.filter((x) => x.engine === engine).length === 0, 'no browser runtime errors', engine);
    } finally {
      fs.writeFileSync(`${shots}/${engine}-deliveries.json`, JSON.stringify(deliveries.filter((x) => x.engine === engine), null, 2));
      await browser.close(); browser = null;
    }
  }
} catch (e) {
  errors.push({ message: e.stack }); console.error(e.stack); process.exitCode = 1;
  const page = browser?.contexts()[0]?.pages()[0];
  if (page) { await page.screenshot({ path: `${shots}/failure.png` }); fs.writeFileSync(`${shots}/failure-dom.txt`, await page.locator('body').innerText()); }
} finally {
  fs.writeFileSync(`${shots}/e2e-result.json`, JSON.stringify({ checks, errors }, null, 2));
  const owned = recordOwned(env);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* reap this private marker below */ }
  const residualPIDs = await stopOwned(owned, env);
  fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, daemonPID: serve.pid, residualPIDs }, null, 2));
  if (residualPIDs.length) process.exitCode = 1;
  if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
  if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
}
