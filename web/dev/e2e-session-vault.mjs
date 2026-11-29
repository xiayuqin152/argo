#!/usr/bin/env node
// Real Chromium + WebKit acceptance against a private daemon and native homes.
// node web/dev/e2e-session-vault.mjs [--loomd BIN] [--engine chromium|webkit]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import assert from 'node:assert/strict';
import { freePort } from './cdp.mjs';
import { observePageExceptions } from './page-engine.mjs';
import { loomdBinary, trackTestEnv, shotsDir, chromePath, recordOwned, stopOwned, disposeAll, opt } from './e2e-args.mjs';
import { ownedTempDir, registerProcess } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-verify-1110/session-vault');
const base = ownedTempDir('argo-vault-');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$)/.test(key)));
Object.assign(env, { HOME: path.join(base, 'home'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_STATE_HOME: path.join(base, 'state'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_RUNTIME_DIR: path.join(base, 'runtime'), XDG_DATA_HOME: path.join(base, 'data'), SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`) });
for (const key of ['http_proxy','https_proxy','HTTP_PROXY','HTTPS_PROXY','ALL_PROXY','all_proxy']) delete env[key];
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, env.XDG_DATA_HOME, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
provideRipgrep(env.HOME); // the conversation search runs ripgrep; the daemon must not download one
trackTestEnv(env, { root: base });
const rootA = `${base}/alpha`, rootB = `${base}/beta`, other = `${base}/outside`;
for (const dir of [rootA, rootB, other]) fs.mkdirSync(dir);
fs.writeFileSync(`${other}/notes.txt`, 'unassigned directory');
const claudeHome = `${env.HOME}/.claude`, codexHome = `${env.HOME}/.codex`, wrapperHome = `${env.HOME}/.fake-cc`;
for (const [command, label] of [['fakeclaude','Claude Code'],['fakecodex','codex-cli'],['fake-cc','fake-cc']]) fs.writeFileSync(`${base}/bin/${command}`, `#!/bin/sh
if [ "$1" = "--version" ] || [ "$1" = "-v" ]; then echo '${label} 1.0.0'; exit 0; fi
trap 'exit 0' TERM INT HUP
echo "VAULT-RESUME $0 $*"
while :; do sleep 1; done
`, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'Vault Claude', engine: 'claude', command: `${base}/bin/fakeclaude`, native_home: claudeHome },
  { name: 'Vault Codex', engine: 'codex', command: `${base}/bin/fakecodex`, native_home: codexHome },
  { name: 'fake-cc', engine: 'claude', command: `${base}/bin/fake-cc`, native_home: wrapperHome },
] }));
function claude(id, cwd, text, home = claudeHome, empty = false) {
  const dir = `${home}/projects/${cwd.replace(/[^A-Za-z0-9]/g, '-')}`; fs.mkdirSync(dir, { recursive: true });
  const file = `${dir}/${id}.jsonl`;
  const records = empty ? [{ type: 'system', sessionId: id, cwd }] : [
    { type: 'user', sessionId: id, cwd, entrypoint: 'cli', timestamp: '2026-11-10T08:00:00Z', message: { role: 'user', content: text } },
    { type: 'assistant', sessionId: id, cwd, timestamp: '2026-11-10T08:00:01Z', message: { role: 'assistant', content: [{ type: 'text', text: `Latest answer ${id}` }] } },
  ];
  fs.writeFileSync(file, records.map((r) => JSON.stringify(r)).join('\n') + '\n'); return file;
}
const A = '11111111-1111-4111-8111-000000000001', C = '22222222-2222-4222-8222-000000000002', W = '33333333-3333-4333-8333-000000000003', E = '44444444-4444-4444-8444-000000000004', O = '55555555-5555-4555-8555-000000000005';
const bigLog = claude(A, rootA, 'Large Claude session first prompt');
const fd = fs.openSync(bigLog, 'a');
fs.writeSync(fd, '{"type":"progress","data":"');
const chunk = Buffer.alloc(1 << 20, 'x'); for (let i = 0; i < 51; i++) fs.writeSync(fd, chunk);
fs.writeSync(fd, '"}\n');
fs.writeSync(fd, JSON.stringify({ type: 'user', sessionId: A, cwd: rootA, message: { role: 'user', content: 'Most recent large-session question' } }) + '\n');
fs.writeSync(fd, JSON.stringify({ type: 'assistant', sessionId: A, cwd: rootA, message: { role: 'assistant', content: [{ type: 'text', text: 'BODY_ONLY_NEEDLE final answer from large log' }] } }) + '\n'); fs.closeSync(fd);
claude(W, rootB, 'Wrapper fake-cc session', wrapperHome);
claude(E, rootA, '', claudeHome, true);
claude(O, other, 'Unassigned session');
for (let i = 0; i < 105; i++) claude(`page-${String(i).padStart(3, '0')}`, rootA, `Paging fixture ${String(i).padStart(3, '0')}`);
fs.mkdirSync(`${codexHome}/sessions/2026/11/10`, { recursive: true });
fs.writeFileSync(`${codexHome}/sessions/2026/11/10/rollout-${C}.jsonl`, [
  { type: 'session_meta', timestamp: '2026-11-10T08:01:00Z', payload: { id: C, cwd: rootB, source: 'cli', originator: 'codex_cli_rs' } },
  { type: 'response_item', timestamp: '2026-11-10T08:01:01Z', payload: { type: 'message', role: 'user', content: [{ type: 'input_text', text: 'Manual Codex session first prompt' }] } },
  { type: 'response_item', timestamp: '2026-11-10T08:01:02Z', payload: { type: 'message', role: 'assistant', content: [{ type: 'output_text', text: 'Codex latest answer' }] } },
].map((r) => JSON.stringify(r)).join('\n') + '\n');

const bin = loomdBinary(argv, base), port = await freePort();
const log = fs.openSync(`${base}/daemon.log`, 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
registerProcess(serve, env);
const serveClosed = new Promise((resolve) => serve.once('close', resolve));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 20000) { const deadline = Date.now() + timeout; let last; while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw new Error(`${label}: ${JSON.stringify(last)}`); }
let auth, browser;
const checks = [], errors = [];
const ok = (condition, label, engine) => { assert.ok(condition, label); checks.push({ engine, label, pass: true }); console.log('PASS', engine || '', label); };
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
try {
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private daemon token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private HTTP listener ready');
  const wsA = await createProjectFixture((p, b, m) => api(m, p, b), 'Alpha project', [rootA]);
  const wsB = await createProjectFixture((p, b, m) => api(m, p, b), 'Beta project', [rootB]);
  const indexed = await until(async () => { const r = await api('GET', '/api/sessions/vault?hideEmpty=0&limit=200'); return !r.scan.scanning && r.total === 110 ? r : false; }, 'all native homes indexed');
  ok(indexed.sessions.some((s) => s.id === W && s.profile === 'fake-cc'), 'wrapper native home indexed with original CLI');
  ok(fs.statSync(bigLog).size > 50 * 1024 * 1024, '50+ MiB transcript fixture');
  const pwPath = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
  const imported = await import(pathToFileURL(pwPath).href), pw = imported.default || imported;
  const engines = opt(argv, '--engine') ? [opt(argv, '--engine')] : ['chromium', 'webkit'];
  for (const engine of engines) {
    assert.ok(['chromium', 'webkit'].includes(engine));
    browser = await pw[engine].launch({ headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}), timeout: 60000 });
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
    const page = await context.newPage();
    await observePageExceptions(page, (e) => errors.push({ engine, message: e.exceptionDetails.exception?.description || e.exceptionDetails.text }));
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), wsA.id);
    let vaultReads = 0;
    const sessionRequests = [];
    page.on('request', (r) => {
      const u = new URL(r.url());
      if (u.pathname === '/api/sessions/vault') vaultReads++;
      if (u.pathname.startsWith('/api/sessions/')) sessionRequests.push({ method: r.method(), url: r.url(), body: r.postData() });
    });
    page.on('response', (r) => { if (new URL(r.url()).pathname.startsWith('/api/sessions/') && !r.ok()) sessionRequests.push({ status: r.status(), url: r.url() }); });
    page.on('requestfailed', (r) => { if (new URL(r.url()).pathname.startsWith('/api/sessions/')) sessionRequests.push({ failed: r.failure(), url: r.url() }); });
    const pane = page.locator('.session-vault-pane:visible');
    const panel = page.locator('.ahp');
    const historyTab = () => page.getByRole('tab', { name: '历史会话', exact: true });
    const open = async ({ reset = true } = {}) => {
      // feat/agent-history-panel: the sidebar now opens the right-sidebar
      // panel; the full-page library is its 「在整页中管理」 view.
      await page.locator('.sb-nav-item').filter({ hasText: '历史会话' }).click();
      await panel.waitFor();
      if (await pane.count() === 0) {
        await panel.getByRole('button', { name: '在整页中管理', exact: true }).click();
      }
      await pane.waitFor();
      if (reset) {
        for (const name of ['Agent 类型', '项目', '工作区', '来源']) await pane.getByRole('combobox', { name, exact: true }).selectOption('');
        await pane.getByRole('combobox', { name: '时间', exact: true }).selectOption('0');
        await pane.getByRole('combobox', { name: '搜索范围', exact: true }).selectOption('metadata');
        await pane.getByRole('checkbox', { name: '隐藏空会话' }).check();
        await pane.getByRole('searchbox', { name: '搜索历史会话', exact: true }).fill('');
      }
      await until(() => pane.locator('.vault-status').innerText().then((s) => s.startsWith('共 ')), 'history pane loaded');
    };
    const search = async (q) => {
      const input = page.getByRole('searchbox', { name: '搜索历史会话', exact: true });
      if (await input.inputValue() !== q) {
        // Status still says 共… during the 200 ms debounce. Wait for the
        // response for this query so a drag cannot start on the old page.
        const response = page.waitForResponse((r) => { const u = new URL(r.url()); return u.pathname === '/api/sessions/vault' && u.searchParams.get('q') === q.trim() && r.ok(); });
        await input.fill(q); await response;
      }
      await until(() => page.locator('.vault-status').innerText().then((s) => s.startsWith('共 ')), 'filtered rows');
    };
    const selectRow = async (id) => { await page.locator(`.vault-row[data-session="${id}"] .vault-row-title`).click(); await page.locator('.vault-details .session-cli').waitFor(); };
    const shot = async (name) => page.screenshot({ path: `${shots}/${engine}-${name}.png` });
    await open();
    ok(await page.locator('#center .term-tabview .session-vault-pane').count() === 1 && await historyTab().getAttribute('aria-selected') === 'true', 'sidebar opens history as an active main-area tab', engine);
    ok(await page.locator('.right-panel-tab[data-panel="history"][aria-selected="true"]').count() === 1, 'sidebar switches the right column to 智能体会话历史', engine);
    ok(await page.getByRole('dialog').count() === 0, 'history opens without a modal or backdrop', engine);
    await open({ reset: false });
    await page.evaluate(() => window.loom.command('sessionLibrary'));
    ok(await historyTab().count() === 1 && await page.locator('.session-vault-pane').count() === 1, 'repeated sidebar and command actions focus the same history tab', engine);
    await page.reload();
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await pane.waitFor();
    await until(() => pane.locator('.vault-row').count().then((n) => n === 100), 'saved history tab restored after reload');
    ok(await historyTab().getAttribute('aria-selected') === 'true', 'saved layout restores and activates history through the pane registry', engine);
    await until(() => page.locator('.vault-row').count().then((n) => n === 100), 'bounded first page');
    ok(await page.locator(`.vault-row[data-session="${E}"]`).count() === 0, 'empty session hidden by default', engine);
    // F1 (uxload1): the 30-second re-read (and the scan poll) must update rows
    // in place. Rebuilding the list took keyboard focus off the row the user
    // was on and lost the selection.
    const f1Row = page.locator('.vault-row').first();
    await f1Row.focus();
    await f1Row.press('Enter');
    await page.locator('.vault-details .session-cli').waitFor();
    await page.evaluate(() => { window.__f1Row = document.querySelector('.vault-row.selected'); });
    ok(await page.evaluate(() => !!window.__f1Row && document.activeElement === window.__f1Row), 'selecting a row keeps keyboard focus on it', engine);
    const reread = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/sessions/vault' && r.ok());
    await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
    await reread;
    await until(() => page.evaluate(() => document.querySelector('.vault-row.selected') === window.__f1Row && document.activeElement === window.__f1Row), 'row kept across re-read');
    ok(await page.evaluate(() => window.__f1Row.classList.contains('selected')), 'a re-read updates the row in place and keeps focus and selection', engine);
    await page.getByRole('button', { name: '刷新', exact: true }).click();
    await page.locator('.vault-status').filter({ hasText: 'Scanning sessions' }).waitFor();
    ok(true, 'refresh exposes live scan progress without blocking the list', engine);
    await shot('00-scanning');
    await until(() => page.locator('.vault-status').innerText().then((v) => v.startsWith('共 ')), 'refresh finished');
    await shot('01-list');
    const secondResponse = page.waitForResponse((r) => { const u = new URL(r.url()); return u.pathname === '/api/sessions/vault' && u.searchParams.get('offset') === '100' && r.ok(); });
    await page.getByRole('button', { name: '下一页', exact: true }).click();
    const secondURL = (await secondResponse).url(), secondTarget = new URL(secondURL);
    const secondPayload = await api('GET', secondTarget.pathname + secondTarget.search);
    ok(secondPayload.total === 109 && secondPayload.sessions.length === 9, `second page keeps hideEmpty filter: ${secondURL} total=${secondPayload.total}`, engine);
    await until(() => page.locator('.vault-row').count().then((n) => n === secondPayload.sessions.length), 'second page');
    ok(await page.locator('.vault-row').count() === 9, 'pagination replaces mounted rows', engine);
    await page.getByRole('button', { name: '上一页', exact: true }).click();
    await page.getByRole('combobox', { name: 'Agent 类型', exact: true }).selectOption('codex');
    await page.locator(`.vault-row[data-session="${C}"]`).waitFor();
    await until(() => page.locator('.vault-row').count().then((n) => n === 1), 'Codex filter response');
    ok(await page.locator('.vault-row').count() === 1, 'Agent filter includes manual Codex', engine);
    await page.getByRole('combobox', { name: 'Agent 类型', exact: true }).selectOption('');
    await page.getByRole('combobox', { name: '项目', exact: true }).selectOption('other');
    await page.locator(`.vault-row[data-session="${O}"]`).waitFor();
    await until(() => page.locator('.vault-row').count().then((n) => n === 1), 'Other project filter response');
    ok(await page.locator('.vault-row').count() === 1, 'unassigned cwd appears in Other', engine);
    await page.getByRole('combobox', { name: '项目', exact: true }).selectOption('');
    await page.getByRole('checkbox', { name: '隐藏空会话' }).uncheck();
    await search(E);
    await page.locator(`.vault-row[data-session="${E}"]`).waitFor();
    ok(true, 'empty session can be revealed', engine);
    await search('Wrapper fake-cc');
    await selectRow(W);
    ok((await page.locator('.vault-details').innerText()).includes('Wrapper fake-cc session'), 'wrapper detail first/recent prompt', engine);
    ok(await page.getByRole('combobox', { name: '恢复使用的 CLI' }).inputValue() === 'fake-cc', 'resume keeps the original wrapper', engine);
    await shot('02-wrapper-detail');
    await search('BODY_ONLY_NEEDLE');
    await page.getByRole('combobox', { name: '搜索范围', exact: true }).selectOption('body');
    await page.locator(`.vault-row[data-session="${A}"]`).waitFor();
    await selectRow(A);
    ok(await page.locator('.vault-details .session-cli option[value="fake-cc"]').evaluate((o) => o.disabled && o.textContent.includes('会话目录不同')), 'a CLI with another native home is marked and disabled for this session', engine);
    const receipt = await page.locator('.vault-details').innerText();
    ok(receipt.includes('Large Claude session first prompt') && receipt.includes('Most recent large-session question') && receipt.includes('BODY_ONLY_NEEDLE') && receipt.includes(bigLog), 'large transcript body search and bounded detail receipt', engine);
    ok(/创建时间\n2026-11-10 \d{2}:00:00/.test(receipt) && !receipt.includes('11/10/2026'), 'detail time uses the shared 24-hour date format', engine);
    ok((await page.locator('.vault-details').innerText()).split('\n').every((line) => line !== 'null'), 'detail omits absent DOM children', engine);
    ok(await page.locator(`.vault-row[data-session="${A}"]`).getAttribute('class').then((v) => v.includes('selected')), 'selected row is visibly marked', engine);
    await page.locator('.vault-details').getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '显示日志位置', exact: true }).click();
    const location = page.getByRole('dialog', { name: '日志所在文件夹', exact: true });
    await location.waitFor();
    ok((await location.locator('.vault-location .selected').innerText()).includes(A), 'reveal log selects the indexed file in its folder', engine);
    await location.locator('footer button').click();
    await shot('03-large-detail');
    await page.getByRole('button', { name: '打开日志', exact: true }).click();
    await page.locator(`.file-view-pane[data-file="${bigLog}"] .file-code`).waitFor();
    ok((await page.locator('.file-view-pane').innerText()).includes('Large Claude session first prompt'), 'log opens in Argo file tab', engine);
    await shot('04-log-tab');
    const readsWhileHidden = vaultReads;
    await page.evaluate(() => document.dispatchEvent(new Event('visibilitychange')));
    await page.waitForTimeout(800);
    ok(vaultReads === readsWhileHidden, 'hidden history pane pauses scan polling', engine);
    await open({ reset: false });
    ok(await pane.getByRole('searchbox', { name: '搜索历史会话', exact: true }).inputValue() === 'BODY_ONLY_NEEDLE' && await pane.getByRole('combobox', { name: '搜索范围', exact: true }).inputValue() === 'body', 'returning from a log tab preserves search and filters', engine);
    await page.locator('.vault-details .session-cli').waitFor();
    ok(await page.locator(`.vault-row[data-session="${A}"].selected`).count() === 1 && (await page.locator('.vault-details').innerText()).includes(bigLog), 'returning to history preserves the selected receipt', engine);
    await open();
    await page.getByRole('combobox', { name: 'Agent 类型', exact: true }).selectOption('codex');
    await selectRow(C);
    const before = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await page.getByRole('button', { name: '在新 tab 恢复', exact: true }).click();
    const resumed = await until(async () => (await api('GET', '/api/terminals')).find((t) => !before.has(t.id)), 'new-tab resume');
    ok(resumed.ws === wsA.id && resumed.cwd === rootA && resumed.command.join(' ').includes(`resume ${C}`), 'new-tab resume uses the current workspace and Codex command', engine);
    await shot('05-new-tab-resume');
    await open(); await page.getByRole('combobox', { name: 'Agent 类型', exact: true }).selectOption('codex'); await selectRow(C);
    await page.getByRole('button', { name: '跳到原窗格', exact: true }).click();
    await page.waitForFunction((id) => __loom.app.wsId === id, wsA.id);
    ok(true, 'original-pane jump follows terminal workspace after cross-workspace new-tab resume', engine);
    await api('DELETE', `/api/terminals/${resumed.id}`);
    await open(); await search('Wrapper fake-cc'); await selectRow(W);
    const beforeOriginal = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await page.getByRole('button', { name: '在原 worktree 恢复', exact: true }).click();
    const original = await until(async () => (await api('GET', '/api/terminals')).find((t) => !beforeOriginal.has(t.id)), 'original-worktree resume');
    await page.waitForFunction((id) => __loom.app.wsId === id, wsB.id);
    ok(original.ws === wsB.id && original.cwd === rootB && original.command.join(' ').includes('fake-cc') && original.command.join(' ').includes(`--resume ${W}`), 'original-worktree resume switches workspace and keeps wrapper', engine);
    await open(); await search('Wrapper fake-cc'); await selectRow(W);
    await page.getByRole('button', { name: '跳到原窗格', exact: true }).click();
    await pane.waitFor({ state: 'hidden' });
    ok(await historyTab().count() === 1, 'jump to live original pane keeps history as a background tab', engine);
    await api('DELETE', `/api/terminals/${original.id}`);
    // Allow the wrapper to exit before the next browser resumes it.
    await until(async () => (await api('GET', `/api/sessions/${W}/details?engine=claude`)).deletable, 'original wrapper released');
    await open(); await search(A);
    const beforeDrag = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    const dragRow = page.locator(`.vault-row[data-session="${A}"]`);
    ok(await dragRow.evaluate((el) => el.draggable), 'session row enables native HTML drag', engine);
    await page.evaluate(() => { window.__vaultDragEvents=[]; for (const type of ['mousedown','dragstart','dragover','drop','dragend']) document.addEventListener(type, (e) => window.__vaultDragEvents.push({ type, target:e.target.id||e.target.className, tabBar:!!e.target.closest('#center .tabs'), x:e.clientX, y:e.clientY, data:[...(e.dataTransfer?.types||[])] }), true); });
    const from = await dragRow.boundingBox();
    await page.mouse.move(from.x + 40, from.y + from.height / 2); await page.mouse.down();
    await page.mouse.move(from.x + 60, from.y + from.height / 2, { steps: 5 });
    // Use the tab strip's current geometry and let WebKit deliver dragover
    // before releasing the native drag.
    const target = page.locator('#center .tabs');
    await target.hover({ position: { x: 30, y: 10 } });
    await target.hover({ position: { x: 35, y: 10 } });
    await until(() => page.evaluate(() => window.__vaultDragEvents.some((e) => e.type === 'dragover' && e.tabBar)), 'native drag reaches the tab strip');
    await page.mouse.up();
    let dragged;
    try { dragged = await until(async () => (await api('GET', '/api/terminals')).find((t) => !beforeDrag.has(t.id)), 'drag to a new tab'); }
    catch (e) { fs.writeFileSync(`${shots}/${engine}-session-requests.json`, JSON.stringify(sessionRequests.slice(-30), null, 2)); throw e; }
    ok(dragged.ws === wsB.id && dragged.cwd === rootB && dragged.command.join(' ').includes(`--resume ${A}`), 'native drag resumes in a new tab of the current workspace', engine);
    await api('DELETE', `/api/terminals/${dragged.id}`);
    await until(async () => (await api('GET', `/api/sessions/${A}/details?engine=claude`)).deletable, 'dragged session released');
    // The detail panel owns the second confirmation. Deletion moves the native
    // record into Argo's recycle bin and the toast restores it in place.
    const deleteID = `delete-${engine}`, deleteLog = claude(deleteID, other, `Disposable ${engine} session`);
    ok((await api('GET', '/api/sessions/trash')).total === 0, 'recycle bin starts empty for this engine', engine);
    await until(async () => { const r = await api('GET', '/api/sessions/vault?refresh=1&limit=200'); return r.sessions.some((v) => v.id === deleteID); }, 'new disposable log indexed');
    await open(); await search(deleteID); await selectRow(deleteID);
    await page.locator('.vault-details').getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '打开工作目录', exact: true }).click();
    const directory = page.getByRole('dialog', { name: '工作目录', exact: true });
    await directory.waitFor();
    ok((await directory.innerText()).includes('notes.txt'), 'unassigned session working directory can be opened', engine);
    await directory.locator('footer button').click();
    await page.locator('.vault-details').getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '删除本地会话…', exact: true }).click();
    const confirm = page.locator('.vault-details .vault-delete-confirm');
    await confirm.waitFor();
    ok(await page.getByRole('dialog', { name: '删除本地会话？', exact: true }).count() === 0 && fs.existsSync(deleteLog), 'delete uses inline detail confirmation and waits', engine);
    await page.screenshot({ path: `${shots}/${engine}-trash-confirm.png` });
    await confirm.getByRole('button', { name: '取消', exact: true }).click();
    ok(fs.existsSync(deleteLog) && await confirm.count() === 0, 'inline cancel keeps native transcript', engine);
    await page.locator('.vault-details').getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '删除本地会话…', exact: true }).click();
    await confirm.getByRole('button', { name: '移入回收站', exact: true }).click();
    await until(() => !fs.existsSync(deleteLog), 'confirmed native log moved to trash');
    const deletedToast = page.locator('.toast').filter({ hasText: '会话已移入 Argo 回收站' }).last();
    await page.screenshot({ path: `${shots}/${engine}-trash-undo.png` });
    await deletedToast.getByRole('button', { name: '撤销', exact: true }).click();
    await until(() => fs.existsSync(deleteLog), 'toast undo restores native log');
    ok(fs.existsSync(bigLog), 'delete and undo only touch the confirmed local record', engine);
    // The durable receipt list remains available after the toast and page are
    // gone. Keyboard restore uses the same original-host endpoint and refreshes
    // both the recycle bin and the underlying history pane.
    await open(); await search(deleteID); await selectRow(deleteID);
    await page.locator('.vault-details').getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '删除本地会话…', exact: true }).click();
    await confirm.getByRole('button', { name: '移入回收站', exact: true }).click();
    await until(() => !fs.existsSync(deleteLog), 'second deletion leaves a durable receipt');
    await page.reload();
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await pane.waitFor();
    await until(() => pane.locator('.vault-status').innerText().then((s) => s.startsWith('共 ')), 'history restored after trash reload');
    ok(await page.locator('.toast').filter({ hasText: '会话已移入 Argo 回收站' }).count() === 0, 'reload removes the temporary undo toast', engine);
    const trashButton = pane.getByRole('button', { name: '回收站', exact: true });
    await trashButton.click();
    const trashDialog = page.getByRole('dialog', { name: '会话回收站', exact: true });
    await trashDialog.waitFor();
    const trashRow = trashDialog.locator(`.session-trash-row[data-session="${deleteID}"]`);
    await trashRow.waitFor();
    ok((await trashRow.innerText()).includes(deleteLog) && (await trashRow.innerText()).includes('过期时间'), 'durable trash view shows session identity, original path and expiry', engine);
    ok(await trashDialog.locator('..').getAttribute('data-native-overlay') !== null, 'trash modal is registered with the native overlay layer', engine);
    const restore = trashDialog.getByRole('button', { name: `恢复 ${deleteID}`, exact: true });
    await restore.focus(); await restore.press('Enter');
    await until(() => fs.existsSync(deleteLog), 'keyboard restore returns native log');
    await trashDialog.getByText('回收站为空', { exact: true }).waitFor();
    await page.keyboard.press('Escape');
    await trashDialog.waitFor({ state: 'detached' });
    ok(await trashButton.evaluate((el) => document.activeElement === el), 'closing trash restores focus to its toolbar opener', engine);
    await open(); await search(deleteID);
    await page.locator(`.vault-row[data-session="${deleteID}"]`).waitFor();
    ok(true, 'restored session is visible in the original history list after reload', engine);
    // A newer record at the exact destination is never overwritten. The server
    // reason stays beside the receipt and the same action works after it clears.
    await api('DELETE', `/api/sessions/${deleteID}`, { engine: 'claude', source: (await api('GET', `/api/sessions/${deleteID}/details?engine=claude`)).source, confirm: true });
    await until(() => !fs.existsSync(deleteLog), 'occupied-path fixture moved to trash');
    fs.writeFileSync(deleteLog, 'newer private fixture\n');
    await trashButton.click(); await trashDialog.waitFor();
    const occupiedRestore = trashDialog.getByRole('button', { name: `恢复 ${deleteID}`, exact: true });
    await occupiedRestore.click();
    const restoreError = trashDialog.getByRole('alert');
    await restoreError.waitFor();
    ok((await restoreError.innerText()).includes('原会话日志路径已存在') && fs.readFileSync(deleteLog, 'utf8') === 'newer private fixture\n', 'occupied restore shows the server reason without overwriting', engine);
    fs.rmSync(deleteLog);
    await occupiedRestore.click();
    await until(() => fs.existsSync(deleteLog) && fs.readFileSync(deleteLog, 'utf8').includes(`Disposable ${engine} session`), 'retry restores after occupied path clears');
    await page.keyboard.press('Escape'); await trashDialog.waitFor({ state: 'detached' });
    // Remove the disposable fixture again so the next engine starts with the
    // same 110 native records as this one did.
    const cleanup = await api('DELETE', `/api/sessions/${deleteID}`, { engine: 'claude', source: (await api('GET', `/api/sessions/${deleteID}/details?engine=claude`)).source, confirm: true });
    await until(() => !fs.existsSync(deleteLog), 'disposable fixture cleanup');
    // The bin has no purge call and every engine shares this daemon. Drop the
    // receipt that cleanup just made, or the next engine's 「回收站为空」 can
    // never appear after it restores its own session.
    fs.rmSync(`${env.XDG_STATE_HOME}/loom/session-trash/${cleanup.trash}`, { recursive: true });
    ok((await api('GET', '/api/sessions/trash')).total === 0, 'fixture cleanup leaves the recycle bin empty for the next engine', engine);
    // A cleanup plan reviews the whole server-side filter snapshot, not just
    // the visible page. Deselect one exact identity, then prove that its later
    // edit is rejected until the user reviews a fresh fingerprint.
    const batchIDs = ['a', 'b', 'c'].map((suffix) => `batch-${suffix}-${engine}`);
    const batchLogs = batchIDs.map((id) => claude(id, other, `Batch cleanup ${engine}`));
    await until(async () => { const r = await api('GET', '/api/sessions/vault?refresh=1&limit=200'); return batchIDs.every((id) => r.sessions.some((v) => v.id === id)); }, 'batch cleanup fixtures indexed');
    await open();
    await pane.getByRole('combobox', { name: '搜索范围', exact: true }).selectOption('body');
    await search(`Batch cleanup ${engine}`);
    for (const id of batchIDs) await pane.locator(`.vault-row[data-session="${id}"]`).waitFor();
    ok(true, 'three body-filtered sessions are ready for cleanup', engine);
    await pane.getByRole('button', { name: '批量清理', exact: true }).click();
    const cleanupDialog = page.getByRole('dialog', { name: '批量清理计划', exact: true });
    await cleanupDialog.waitFor();
    ok(await cleanupDialog.locator('.session-cleanup-row').count() === 3 && (await cleanupDialog.innerText()).includes(batchLogs[0]) && (await cleanupDialog.innerText()).includes('快照'), 'cleanup plan shows exact filtered identities, paths, sizes and generation', engine);
    const originalAppearance = await page.evaluate(() => __loom.app.settings.uiAppearance);
    const originalTheme = await page.evaluate(() => document.documentElement.dataset.theme);
    for (const theme of ['dark', 'light']) {
      await page.evaluate(async (mode) => {
        const { applyAppearance } = await import('/js/appearance.js');
        __loom.app.settings.uiAppearance = mode; applyAppearance();
      }, theme);
      await page.waitForFunction((mode) => document.documentElement.dataset.theme === mode, theme);
      await shot(`cleanup-plan-${theme}`);
    }
    await page.evaluate(async (mode) => {
      const { applyAppearance } = await import('/js/appearance.js');
      __loom.app.settings.uiAppearance = mode; applyAppearance();
    }, originalAppearance);
    await page.waitForFunction((mode) => document.documentElement.dataset.theme === mode, originalTheme);
    await cleanupDialog.getByRole('checkbox', { name: `选择 claude ${batchIDs[1]}`, exact: true }).uncheck();
    const confirmCleanup = cleanupDialog.getByRole('button', { name: '确认批量清理', exact: true });
    await confirmCleanup.focus(); await confirmCleanup.press('Enter');
    await until(() => !fs.existsSync(batchLogs[0]) && !fs.existsSync(batchLogs[2]), 'selected batch moved to trash');
    ok(fs.existsSync(batchLogs[1]), 'deselected session remains untouched', engine);
    const executionBodies = sessionRequests.filter((r) => r.method === 'POST' && r.url.includes('/cleanup-plans/') && r.url.includes('/execute')).map((r) => JSON.parse(r.body));
    ok(executionBodies.length === 1 && executionBodies[0].items.length === 2 && executionBodies[0].items.every((item) => item.id !== batchIDs[1]) && executionBodies[0].confirm === true, 'execute request contains only exact selected engine/id pairs', engine);
    ok(await confirmCleanup.innerText() === '已移入 2 个，剩余 1 个', 'partial selection completion reports successes and remaining entries', engine);
    fs.appendFileSync(batchLogs[1], JSON.stringify({ type: 'user', sessionId: batchIDs[1], cwd: other, message: { role: 'user', content: 'Edited after cleanup review' } }) + '\n');
    await cleanupDialog.getByRole('checkbox', { name: `选择 claude ${batchIDs[1]}`, exact: true }).check();
    await confirmCleanup.click();
    const changedError = cleanupDialog.getByRole('alert');
    await changedError.waitFor();
    ok((await changedError.innerText()).includes('已变化') && fs.existsSync(batchLogs[1]), 'changed fingerprint is reported per item without moving the record', engine);
    await cleanupDialog.getByRole('checkbox', { name: '全选过滤结果', exact: true }).check();
    const retryResponse = page.waitForResponse((r) => r.request().method() === 'POST' && r.url().includes('/cleanup-plans/') && r.url().includes('/execute') && r.ok());
    await confirmCleanup.click(); await retryResponse;
    await until(async () => {
      const bodies = sessionRequests.filter((r) => r.method === 'POST' && r.url.includes('/cleanup-plans/') && r.url.includes('/execute')).map((r) => JSON.parse(r.body));
      const last = bodies.at(-1);
      return bodies.length === 3 && last.items.length === 1 && last.items[0].id === batchIDs[1]
        && await cleanupDialog.locator('.session-cleanup-done').count() === 2 && !await confirmCleanup.isDisabled();
    }, 'select all retries only the failed item and preserves success badges');
    ok(true, 'select all retries only the failed item and preserves success badges', engine);
    await cleanupDialog.getByRole('button', { name: '在回收站查看/撤销', exact: true }).click();
    await trashDialog.waitFor();
    for (const id of [batchIDs[0], batchIDs[2]]) {
      await trashDialog.getByRole('button', { name: `恢复 ${id}`, exact: true }).click();
      await until(() => fs.existsSync(batchLogs[batchIDs.indexOf(id)]), `batch restore ${id}`);
    }
    await page.keyboard.press('Escape'); await trashDialog.waitFor({ state: 'detached' });
    await open(); await search(batchIDs[1]);
    await pane.getByRole('button', { name: '批量清理', exact: true }).click();
    await cleanupDialog.waitFor();
    await cleanupDialog.getByRole('button', { name: '确认批量清理', exact: true }).click();
    await until(() => !fs.existsSync(batchLogs[1]), 'fresh fingerprint review allows batch deletion');
    await cleanupDialog.getByRole('button', { name: '在回收站查看/撤销', exact: true }).click();
    await trashDialog.waitFor();
    await trashDialog.getByRole('button', { name: `恢复 ${batchIDs[1]}`, exact: true }).click();
    await until(() => fs.existsSync(batchLogs[1]), 'last batch fixture restored');
    await page.keyboard.press('Escape'); await trashDialog.waitFor({ state: 'detached' });
    for (const id of batchIDs) {
      const removed = await api('DELETE', `/api/sessions/${id}`, { engine: 'claude', source: (await api('GET', `/api/sessions/${id}/details?engine=claude`)).source, confirm: true });
      await until(() => !fs.existsSync(batchLogs[batchIDs.indexOf(id)]), `batch fixture cleanup ${id}`);
      fs.rmSync(`${env.XDG_STATE_HOME}/loom/session-trash/${removed.trash}`, { recursive: true, force: true });
    }
    const afterBatch = await api('GET', '/api/sessions/vault?limit=200');
    ok(batchIDs.every((id) => !afterBatch.sessions.some((v) => v.id === id)), 'batch fixtures leave the private index after cleanup', engine);
    // Hold the plan response while the owning pane goes away. A late response
    // must neither open a dialog nor show an empty-result toast or execute.
    const planRoute = (url) => url.pathname === '/api/sessions/cleanup-plans';
    const heldPlans = [];
    const holdPlan = (route) => { heldPlans.push(route); };
    await page.route(planRoute, holdPlan);
    const stalePlan = { plan: 'stale-plan', generation: 1, entries: [{ engine: 'claude', id: 'stale-late', path: '/private/stale-late', size: 1 }] };
    const executionsBeforeStale = sessionRequests.filter((r) => r.method === 'POST' && r.url.includes('/cleanup-plans/') && r.url.includes('/execute')).length;
    await page.evaluate((id) => __loom.switchWorkspace(id), wsA.id);
    await open();
    await pane.getByRole('button', { name: '批量清理', exact: true }).click();
    await until(() => heldPlans.length === 1, 'plan held for pane disposal');
    await historyTab().getByRole('button', { name: '关闭标签', exact: true }).click();
    await pane.waitFor({ state: 'detached' });
    await heldPlans[0].fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(stalePlan) }).catch(() => {});
    await page.waitForTimeout(200);
    ok(await page.getByRole('dialog', { name: '批量清理计划', exact: true }).count() === 0
      && await page.locator('.toast').filter({ hasText: '当前过滤条件没有可清理的会话' }).count() === 0
      && sessionRequests.filter((r) => r.method === 'POST' && r.url.includes('/cleanup-plans/') && r.url.includes('/execute')).length === executionsBeforeStale,
    'disposed history pane ignores a late cleanup plan without executing', engine);
    await open();
    await pane.getByRole('button', { name: '批量清理', exact: true }).click();
    await until(() => heldPlans.length === 2, 'plan held for workspace switch');
    await page.evaluate((id) => __loom.switchWorkspace(id), wsB.id);
    await heldPlans[1].fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(stalePlan) }).catch(() => {});
    await page.waitForTimeout(200);
    ok(await page.getByRole('dialog', { name: '批量清理计划', exact: true }).count() === 0
      && await page.locator('.toast').filter({ hasText: '当前过滤条件没有可清理的会话' }).count() === 0
      && sessionRequests.filter((r) => r.method === 'POST' && r.url.includes('/cleanup-plans/') && r.url.includes('/execute')).length === executionsBeforeStale,
    'workspace switch ignores a late cleanup plan without executing', engine);
    await page.unroute(planRoute, holdPlan);
    await page.evaluate((id) => __loom.switchWorkspace(id), wsA.id);
    await open();
    // Close with a pending debounced query: disposal must cancel its timer and
    // all requests, then the sidebar must be able to create a fresh normal tab.
    await pane.getByRole('searchbox', { name: '搜索历史会话', exact: true }).fill('close-before-debounce');
    await historyTab().getByRole('button', { name: '关闭标签', exact: true }).click();
    await page.locator('.session-vault-pane').waitFor({ state: 'detached' });
    const readsAfterClose = vaultReads;
    await page.waitForTimeout(800);
    ok(vaultReads === readsAfterClose && await historyTab().count() === 0, 'closing history disposes pending queries and its regular tab', engine);
    await open();
    ok(await historyTab().count() === 1, 'sidebar can reopen history after tab disposal', engine);
    await shot('06-reopened-tab');
    // main.js syncs checkpoint settings 1.5 s after ready. WebKit reports that
    // GET as a page error if the browser closes while it is still in flight.
    await page.waitForTimeout(2000);
    await page.waitForLoadState('networkidle');
    await browser.close(); browser = null;
  }
  ok(errors.length === 0, 'no browser runtime errors: ' + JSON.stringify(errors));
} catch (e) {
  errors.push({ message: e.stack }); console.error(e.stack); process.exitCode = 1;
  if (browser) { const page=browser.contexts()[0]?.pages()[0]; if (page) {
    await page.screenshot({ path: `${shots}/failure.png` });
    fs.writeFileSync(`${shots}/failure-dom.json`, JSON.stringify(await page.evaluate(() => ({ dragEvents:window.__vaultDragEvents, ws:__loom.app.wsId, dialogs:[...document.querySelectorAll('.dialog')].map((d)=>d.innerText), toasts:[...document.querySelectorAll('.toast')].map((t)=>t.innerText) })), null, 2));
  }}
} finally {
  fs.writeFileSync(`${shots}/e2e-result.json`, JSON.stringify({ checks, errors, bigLogBytes: fs.statSync(bigLog).size }, null, 2));
  const owned = recordOwned(env);
  let residual, cleaned = false;
  try {
    await disposeAll([
      async () => { if (browser) await browser.close(); },
      async () => {
        try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); }
        finally { await disposeAll([async () => { residual = await stopOwned(owned, env); }, async () => { await serveClosed; }]); }
      },
    ]);
    cleaned = true;
  } finally {
    fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, daemonPID: serve.pid, residualPIDs: residual }, null, 2));
    if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
    fs.closeSync(log);
    if (cleaned && !argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
  }
}
