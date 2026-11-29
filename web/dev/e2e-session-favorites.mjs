#!/usr/bin/env node
// Private native-server acceptance and mock race/fault/host UI acceptance.
// --mode real|mock --engine chromium|webkit|both --loomd BIN --shots DIR
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { spawn, execFileSync } from 'node:child_process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { opt, chromePath, loomdBinary, shotsDir } from './e2e-args.mjs';
import { ownedTempDir, trackTestEnv, registerProcess, registerDisposer, disposeAll, finishResources } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { seed } from './seed.mjs';
import { safePath, provideRipgrep } from './safe-path.mjs';
import { freePort } from './cdp.mjs';

const argv = process.argv.slice(2), mode = opt(argv, '--mode', 'mock'), engine = opt(argv, '--engine', 'both');
assert.ok(['mock', 'real'].includes(mode));
const engines = engine === 'both' ? ['chromium', 'webkit'] : [engine];
assert.ok(engines.every(e => ['chromium', 'webkit'].includes(e)));
const shots = shotsDir(argv, '/tmp/argo-session-favorites'), base = ownedTempDir('session-favorites-');
const env = { ...process.env, PATH: safePath() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_CACHE_HOME: 'cache', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'run' })) {
  env[key] = path.join(base, dir); fs.mkdirSync(env[key], { mode: 0o700 });
}
for (const key of Object.keys(env)) if (/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$)|^(https?|all)_proxy$/i.test(key)) delete env[key];
env.SHELL = '/bin/bash'; env.LANG = 'C.UTF-8';
trackTestEnv(env, { root: base });
const results = { mode: mode.toUpperCase(), engines: {}, serverChecks: [] };
let browser, child, info, bin, log;
registerDisposer(() => browser?.close());
async function stopServer() {
  if (!child || child.exitCode !== null || child.signalCode !== null) return;
  const closed = new Promise(resolve => child.once('exit', resolve));
  if (mode === 'real') execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' });
  else child.kill('SIGTERM');
  await closed;
}
registerDisposer(stopServer);
const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, timeout = 20000) {
  const deadline = Date.now() + timeout; let last;
  while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await delay(40); }
  throw new Error(`${label}: ${JSON.stringify(last)}`);
}
const request = async (route, body, method = body === undefined ? 'GET' : 'POST') => {
  const response = await fetch(`http://127.0.0.1:${info.port}${route}`, { method, headers: { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
  assert.equal(response.status, 200, `${method} ${route}: ${await (response.ok ? Promise.resolve('') : response.text())}`); return response.json();
};
const fixtures = Array.from({ length: 200 }, (_, i) => ({ id: `favorite-${String(i).padStart(3, '0')}`, engine: 'claude', title: `收藏验收会话 ${String(i).padStart(3, '0')}`, firstPrompt: `favorite prompt ${i}`, firstReply: `第一条回复 ${i}`, messages: 1, kind: 'interactive', updated: '2026-10-31T08:00:00Z' }));
fixtures.at(-1).updated = '2026-10-01T08:00:00Z';
fixtures.push({ ...fixtures.at(-1), engine: 'codex', title: '同 ID 的 Codex 会话', updated: '2026-11-01T08:00:00Z' });
const id = fixtures[199].id;
let ws;
async function startReal() {
  const port = info?.port || await freePort();
  child = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  registerProcess(child, env);
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  info = { port, token: execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim() };
  await until(() => request('/api/health'), 'private daemon ready');
}
try {
  let root;
  if (mode === 'mock') {
    root = seed(env.HOME).api;
    child = spawn(process.execPath, [fileURLToPath(new URL('./mock.mjs', import.meta.url)), '--home', env.HOME, '--fast'], { env, stdio: ['ignore', 'pipe', 'inherit'] });
    registerProcess(child, env);
    info = await new Promise((resolve, reject) => {
      let text = ''; child.stdout.on('data', data => { text += data; const m = text.match(/LOOM_MOCK (.+)/); if (m) resolve(JSON.parse(m[1])); });
      child.once('error', reject); child.once('exit', code => reject(new Error(`mock exit ${code}`)));
    });
    await request('/__mock/sessions', fixtures.map(s => ({ ...s, cwd: root })));
  } else {
    root = path.join(base, 'repo'); fs.mkdirSync(root);
    // Metadata search needs no rg, but Linux serve auto-installs missing dependencies.
    // The runner must pass installed rg via LOOM_TEST_RG before replacing HOME.
    provideRipgrep(env.HOME);
    const fake = path.join(base, 'favorite-agent');
    fs.writeFileSync(fake, '#!/bin/sh\necho "Favorite fixture 1.0"\n', { mode: 0o700 });
    fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { recursive: true });
    fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
      { name: 'Favorite Claude', engine: 'claude', command: fake, native_home: `${env.HOME}/.claude` },
      { name: 'Favorite Codex', engine: 'codex', command: fake, native_home: `${env.HOME}/.codex` },
    ] }));
    for (const s of fixtures) {
      const file = s.engine === 'claude' ? `${env.HOME}/.claude/projects/-fixture/${s.id}.jsonl` : `${env.HOME}/.codex/sessions/rollout-${s.id}.jsonl`;
      fs.mkdirSync(path.dirname(file), { recursive: true });
      const rows = s.engine === 'claude' ? [
        { type: 'user', sessionId: s.id, cwd: root, timestamp: s.updated, message: { role: 'user', content: s.firstPrompt } },
        { type: 'assistant', sessionId: s.id, cwd: root, timestamp: s.updated, message: { role: 'assistant', content: s.firstReply } },
        { type: 'ai-title', sessionId: s.id, aiTitle: s.title },
      ] : [
        { type: 'session_meta', timestamp: s.updated, payload: { id: s.id, cwd: root, source: 'cli' } },
        { type: 'response_item', timestamp: s.updated, payload: { type: 'message', role: 'user', content: [{ type: 'input_text', text: s.firstPrompt }] } },
      ];
      fs.writeFileSync(file, rows.map(r => JSON.stringify(r)).join('\n') + '\n'); fs.utimesSync(file, new Date(s.updated), new Date(s.updated));
    }
    bin = loomdBinary(argv, base); log = fs.openSync(`${base}/daemon.log`, 'a'); await startReal();
  }
  ws = await createProjectFixture(request, '会话收藏验收', [root]);
  await until(async () => { const r = await request('/api/sessions/vault?limit=100'); return r.total === 201 && !r.scan.scanning; }, '201 native records');
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
  for (const name of engines) {
    const target = (await request(`/api/sessions/vault?engine=claude&q=${id}`)).sessions[0];
    await request(`/api/sessions/${id}/favorite?engine=claude`, { source: target.source, favorite: false }, 'PUT');
    browser = await pw[name].launch({ headless: true, env, ...(name === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
    const page = await browser.newPage({ viewport: { width: 1540, height: 1000 } });
    const checks = [], errors = []; results.engines[name] = { checks, errors };
    const pass = message => { checks.push(message); console.log('PASS', mode.toUpperCase(), name, message); };
    page.on('pageerror', e => errors.push(e.message));
    await page.goto(`http://127.0.0.1:${info.port}/?t=${encodeURIComponent(info.token)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
    await page.locator('.sb-nav-item').filter({ hasText: '历史会话' }).click();
    const panel = page.locator('.ahp');
    await until(() => panel.locator('.ahp-row').count().then(n => n === 100), 'first sidebar page');
    assert.equal(await panel.locator(`.ahp-row[data-engine=claude][data-session="${id}"]`).count(), 0);
    pass('收藏目标在初始 100 条之外');
    await panel.getByRole('searchbox', { name: '搜索会话', exact: true }).fill(id);
    let sideRow = panel.locator(`.ahp-row[data-engine=claude][data-session="${id}"]`);
    await sideRow.waitFor(); await sideRow.hover();
    await sideRow.getByRole('button', { name: '收藏会话', exact: true }).click();
    await sideRow.getByRole('button', { name: '取消收藏', exact: true }).waitFor();
    await panel.getByRole('searchbox', { name: '搜索会话', exact: true }).fill('');
    await panel.getByRole('button', { name: '仅看收藏', exact: true }).click();
    await until(() => panel.locator('.ahp-row').count().then(n => n === 1), 'favorite filter before sidebar page');
    assert.equal(await sideRow.count(), 1); pass('侧栏收藏→清除搜索→仅看收藏跨页命中');
    await panel.locator('.ahp-head').hover();
    assert.equal(await sideRow.locator('.ahp-favorite-mark').isVisible(), true);
    assert.equal(await sideRow.locator('.ahp-row-acts').evaluate(el => getComputedStyle(el).opacity), '0');
    pass('静止侧栏显示已收藏标记，悬浮操作区保持隐藏');
    await page.screenshot({ path: `${shots}/${mode}-${name}-sidebar-favorites.png` });
    await panel.getByRole('button', { name: '刷新会话历史', exact: true }).click();
    await until(() => panel.locator('.ahp-count').innerText().then(t => t.includes('共 1 条') && !t.includes('扫描中')), 'favorite refresh');
    pass('刷新保留收藏及筛选总数');
    await panel.getByRole('button', { name: '在整页中管理', exact: true }).click();
    const vault = page.locator('.session-vault-pane:visible'); await vault.waitFor();
    await vault.getByRole('checkbox', { name: '仅看收藏', exact: true }).check();
    await until(() => vault.locator('.vault-row').count().then(n => n === 1), 'vault favorite rows');
    let vaultRow = vault.locator(`.vault-row[data-engine=claude][data-session="${id}"]`);
    await vaultRow.click(); await vault.locator('.vault-details .session-favorite').waitFor();
    await page.screenshot({ path: `${shots}/${mode}-${name}-vault-favorites.png` });
    pass('Vault 收藏筛选与详情共享收藏状态');
    // The same keyed row has already been morphed by list refresh and detail selection.
    await vaultRow.getByRole('button', { name: '取消收藏', exact: true }).click();
    await until(() => Promise.all([vault.locator('.vault-row').count(), panel.locator('.ahp-row').count()]).then(ns => ns.every(n => n === 0)), 'both unstarred filters');
    pass('重绘后取消收藏同步移除两处筛选结果');
    await vault.getByRole('checkbox', { name: '仅看收藏', exact: true }).uncheck();
    await vault.getByRole('searchbox', { name: '搜索历史会话', exact: true }).fill(id);
    await vaultRow.waitFor();
    if (mode === 'mock') {
      let releaseWrite, writes = 0;
      const hold = new Promise(resolve => { releaseWrite = resolve; });
      await page.route(`**/api/sessions/${id}/favorite?*`, async route => {
        if (route.request().method() !== 'PUT') return route.continue();
        writes++; await hold; await route.continue();
      });
      await vaultRow.getByRole('button', { name: '收藏会话', exact: true }).click();
      await until(() => writes === 1, 'pending write intercepted');
      await panel.getByRole('button', { name: '仅看收藏', exact: true }).click();
      await panel.getByRole('searchbox', { name: '搜索会话', exact: true }).fill(id);
      await sideRow.waitFor(); await sideRow.hover();
      assert.equal(await vaultRow.locator('.session-favorite').isDisabled(), true);
      assert.equal(await sideRow.locator('.session-favorite').isDisabled(), true);
      await page.evaluate(id => {
        for (const row of document.querySelectorAll(`.ahp-row[data-engine=claude][data-session="${id}"], .vault-row[data-engine=claude][data-session="${id}"], .vault-details`)) row.querySelector('.session-favorite')?.click();
      }, id);
      assert.equal(writes, 1); releaseWrite();
      await vaultRow.getByRole('button', { name: '取消收藏', exact: true }).waitFor();
      await page.unroute(`**/api/sessions/${id}/favorite?*`);
      pass('延迟写入时重绘和另一入口均保持禁用，仅发送一笔写入');
      // Old reads must not overwrite a newer successful preference mutation.
      let held = 0; const oldReads = [];
      const oldRoute = async route => {
        if (route.request().method() !== 'GET' || held >= 2) return route.continue();
        held++; const response = await route.fetch(); const body = await response.text();
        await new Promise(resolve => oldReads.push({ resolve, route, response, body }));
        try { await route.fulfill({ response, body }); } catch { /* request was correctly aborted */ }
      };
      await page.route('**/api/sessions/vault?*', oldRoute);
      await page.route(`**/api/sessions/${id}/details?*`, oldRoute);
      await vault.getByRole('button', { name: '刷新', exact: true }).click();
      await vaultRow.click(); await until(() => oldReads.length === 2, 'old list and details captured');
      await vaultRow.getByRole('button', { name: '取消收藏', exact: true }).click();
      await until(() => vaultRow.getByRole('button', { name: '收藏会话', exact: true }).count().then(Boolean), 'new favorite state');
      oldReads.forEach(r => r.resolve());
      await page.unroute('**/api/sessions/vault?*', oldRoute); await page.unroute(`**/api/sessions/${id}/details?*`, oldRoute);
      await until(() => vault.locator('.vault-details .session-favorite[aria-pressed="false"]').count().then(Boolean), 'new detail state');
      assert.equal(await vaultRow.locator('.session-favorite').getAttribute('aria-pressed'), 'false');
      pass('收藏成功后取消旧列表/详情读取，延迟旧响应不覆盖最终状态');
      await page.route(`**/api/sessions/${id}/favorite?*`, route => route.fulfill({ status: 409, contentType: 'application/json', body: JSON.stringify({ error: '会话来源已变化，请刷新后再收藏' }) }));
      await vaultRow.getByRole('button', { name: '收藏会话', exact: true }).click();
      await page.getByText('更新收藏失败：会话来源已变化，请刷新后再收藏', { exact: false }).waitFor();
      assert.equal(await vaultRow.locator('.session-favorite').getAttribute('aria-pressed'), 'false');
      await page.unroute(`**/api/sessions/${id}/favorite?*`); pass('409 来源变化保留未收藏状态并显示错误');
      // The panel can browse another host while this workspace and Vault stay local.
      const remote = { ...target, favorite: false, source: 'remote-source' }; let remoteWrites = 0;
      await page.route('**/api/hosts/favorite-remote/**', async route => {
        const url = new URL(route.request().url()); let value = [];
        if (url.pathname.endsWith('/sessions/vault')) value = { sessions: url.searchParams.get('favorites') === '1' && !remote.favorite ? [] : [remote], total: url.searchParams.get('favorites') === '1' && !remote.favorite ? 0 : 1, scan: {}, projects: [], workspaces: [] };
        if (url.pathname.endsWith('/favorite') && route.request().method() === 'PUT') { remoteWrites++; remote.favorite = route.request().postDataJSON().favorite; value = { source: remote.source, favorite: remote.favorite }; }
        await route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(value) });
      });
      await page.evaluate(async () => {
        const { setHostDirectory } = await import('/js/host-client.js'); const { bus } = await import('/js/util.js');
        setHostDirectory([{ id: 'self', kind: 'local', name: '本机' }, { id: 'favorite-remote', kind: 'remote', name: '私有远端夹具', state: 'online' }]); bus.emit('hosts');
      });
      await panel.getByRole('combobox', { name: '选择主机' }).selectOption('favorite-remote');
      await until(() => panel.locator('.ahp-row[data-host="favorite-remote"]').count().then(n => n === 1), 'remote row');
      const remoteRow = panel.locator('.ahp-row[data-host="favorite-remote"]'); await remoteRow.hover(); await remoteRow.getByRole('button', { name: '收藏会话', exact: true }).click();
      await until(() => remoteWrites === 1 && remote.favorite, 'bound remote favorite');
      assert.equal((await request(`/api/sessions/vault?engine=claude&q=${id}`)).sessions[0].favorite, false);
      assert.equal(await vaultRow.locator('.session-favorite').getAttribute('aria-pressed'), 'false');
      pass('同 ID 在远端面板收藏仅写入指定 host，本机 Vault 保持未收藏');
    }
    // Leave one durable favorite and reload the whole page.
    await request(`/api/sessions/${id}/favorite?engine=claude`, { source: target.source, favorite: true }, 'PUT');
    await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
    await page.locator('.sb-nav-item').filter({ hasText: '历史会话' }).click();
    const only = panel.getByRole('button', { name: '仅看收藏', exact: true });
    if (await only.getAttribute('aria-pressed') !== 'true') await only.click();
    await until(() => panel.locator('.ahp-row').count().then(n => n === 1), 'reload favorite');
    assert.equal(await panel.locator('.ahp-row').getAttribute('data-session'), id);
    pass('整页刷新后重新筛选仍命中跨页收藏');
    await delay(1700); assert.deepEqual(errors, []); await browser.close(); browser = null;
  }
  if (mode === 'real') {
    await stopServer(); await startReal();
    const result = await until(async () => { const r = await request('/api/sessions/vault?favorites=1'); return !r.scan.scanning && r.total === 1 ? r : false; }, 'daemon restart favorite');
    assert.equal(result.sessions[0].id, id); results.serverChecks.push('真实 daemon 重启后收藏仍在，筛选总数=1');
    const codex = await request(`/api/sessions/vault?engine=codex&q=${id}`); assert.equal(codex.sessions[0].favorite, false); results.serverChecks.push('同 ID 的另一 engine 保持未收藏');
  }
} catch (error) {
  results.error = error.stack; process.exitCode = 1; console.error(error.stack);
  if (browser) await browser.contexts()[0]?.pages()[0]?.screenshot({ path: `${shots}/failure-${mode}.png` });
} finally {
  fs.writeFileSync(`${shots}/result-${mode}.json`, JSON.stringify(results, null, 2));
  await disposeAll([async () => { await browser?.close(); browser = null; }, stopServer, async () => {
    if (mode === 'real' && log !== undefined) { fs.closeSync(log); if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`); }
    const receipt = await finishResources(); fs.writeFileSync(`${shots}/resources-${mode}.json`, JSON.stringify(receipt, null, 2));
  }]);
}
