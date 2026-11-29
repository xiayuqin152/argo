#!/usr/bin/env node
// Real loomd + private ptyd + Chromium/WebKit for agent recipes
// (feat/agent-recipes). Private HOME/XDG, a git checkout with a known
// branch, a fake Codex CLI and random loopback ports. A recipe's
// {workspace}/{branch} variables render from the live workspace before the
// existing POST /api/agents launch; a {file} recipe without an editor fails
// with the missing name and starts nothing. The save path rejects an unknown
// variable at the API. Screenshots cover the ＋ menu entry, the recipe
// palette, the rendered-prompt confirmation and the settings badge.
//
//   node web/dev/e2e-agent-recipes.mjs [--loomd <path>] [--shots <dir>] [--engine both|chromium|webkit]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, opt, runMarker, shotsDir, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
assert.ok(engines.every((e) => ['chromium', 'webkit'].includes(e)));
const binary = loomdBinary(argv);
const out = shotsDir(argv, '/tmp/argo-agent-recipes-e2e');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'ar-'));
const env = { ...runMarker(), PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/h`, SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color' };
for (const [key, suffix] of Object.entries({ XDG_CONFIG_HOME: 'c', XDG_STATE_HOME: 's', XDG_DATA_HOME: 'd', XDG_CACHE_HOME: 'k', XDG_RUNTIME_DIR: 'r' })) env[key] = `${runtime}/${suffix}`;
for (const d of [...new Set(Object.values(env).filter((p) => p.startsWith(runtime)))]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
fs.mkdirSync(`${runtime}/bin`, { recursive: true, mode: 0o700 });

const token = 'b'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const mark = 'AR' + Math.random().toString(16).slice(2, 10).toUpperCase();
const agentLog = `${runtime}/agent.log`;
env.RECIPE_AGENT_LOG = agentLog;

// Fake Codex CLI: prints the composer glyph so readiness fires, then records
// every pasted line on its real PTY.
fs.writeFileSync(`${runtime}/bin/recipe-agent`, `#!/bin/sh
printf 'cwd=%s\\n' "$PWD"
printf '\\xe2\\x80\\xba '
while IFS= read -r line; do
  printf 'GOT:%s\\n' "$line" >> "$RECIPE_AGENT_LOG"
  printf 'ECHO:%s\\n' "$line"
done
`, { mode: 0o700 });

const cfgDir = `${env.XDG_CONFIG_HOME}/loom`;
fs.mkdirSync(cfgDir, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${cfgDir}/config.json`, JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'Recipe Codex', engine: 'codex', command: `${runtime}/bin/recipe-agent` }],
}), { mode: 0o600 });

const root = `${env.HOME}/recipe-repo`;
fs.mkdirSync(root, { recursive: true, mode: 0o700 });
const git = (args) => {
  const r = spawnSync('git', args, { cwd: root, encoding: 'utf8' });
  if (r.status !== 0) throw new Error(`git ${args.join(' ')}: ${r.stderr}`);
};
git(['init', '-q', '-b', 'feature/recipe']);
fs.writeFileSync(`${root}/README.md`, '# recipe\n');
git(['add', '-A']);
git(['-c', 'user.email=t@example.com', '-c', 'user.name=t', 'commit', '-qm', 'init']);

const port = await freePort();
const base = `http://127.0.0.1:${port}`;
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
function start(a, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, a, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log);
  return child;
}
const checks = [];
const ok = (cond, label) => { assert.ok(cond, label); checks.push(label); console.log('✓ ' + label); };
const wait = async (fn, label, ms = 20000) => {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); }
  throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
};
const api = async (method, url, body, expected = 200) => {
  const r = await fetch(base + url, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) });
  const text = await r.text();
  assert.equal(r.status, expected, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
};
const readLog = () => { try { return fs.readFileSync(agentLog, 'utf8'); } catch { return ''; } };

trackTestEnv(env);
try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), 'private ptyd');
  start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { return await api('GET', '/api/health'); } catch { return false; } }, 'private daemon');

  const project = await api('POST', '/api/projects', { name: '配方工作区', path: root });
  const wsId = project.workspace.id;
  const projectId = project.project.id;
  const wsName = project.workspace.name;

  // A full recipe (renderable) and a {file} recipe (no editor in this run).
  const full = await api('POST', '/api/quick-commands', {
    scope: 'project', projectId, name: '修当前分支', kind: 'agent', cli: 'Recipe Codex',
    prompt: `标记 ${mark}：在工作区 {workspace} 修 {branch}`, cwd: { kind: 'project' }, target: 'new',
  });
  const needFile = await api('POST', '/api/quick-commands', {
    scope: 'project', projectId, name: '看当前文件', kind: 'agent', cli: 'Recipe Codex',
    prompt: '打开 {file}', cwd: { kind: 'project' }, target: 'new',
  });
  // A shell command must not be treated as a recipe (only agent prompts).
  await api('POST', '/api/quick-commands', {
    scope: 'global', name: '构建', kind: 'shell', command: 'make build', appendEnter: true,
    cwd: { kind: 'project' }, target: 'current',
  });
  // The save path rejects an unknown variable name (server-side validation).
  const bad = await fetch(base + '/api/quick-commands', {
    method: 'POST', headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ scope: 'project', projectId, name: '坏配方', kind: 'agent', cli: 'Recipe Codex', prompt: '看 {nope}', cwd: { kind: 'project' }, target: 'new' }),
  });
  ok(bad.status === 400 && (await bad.text()).includes('未知配方变量'), `unknown variable rejected at save (${bad.status})`);

  const pwFile = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
  const pwMod = await import(pathToFileURL(pwFile).href);
  const pw = pwMod.default?.webkit ? pwMod.default : pwMod;

  for (const engine of engines) {
    console.log(`--- engine: ${engine} ---`);
    const browser = engine === 'webkit'
      ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    const context = await browser.newContext({ viewport: { width: 1360, height: 920 } });
    const page = await context.newPage();
    const pageErrors = [];
    page.on('pageerror', (e) => pageErrors.push(e.message));
    page.on('console', (m) => { if (m.type() === 'error') pageErrors.push(m.text()); });
    await page.goto(`${base}/?t=${token}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.waitForFunction((id) => window.__loom?.app?.wsId === id, wsId);
    const shot = async (name) => {
      const file = path.join(out, `${engine}-${name}.png`);
      await page.screenshot({ path: file });
      console.log('📷 ' + file);
    };
    const q = (sel) => page.locator(sel);
    const byText = (sel, text) => page.locator(sel).filter({ hasText: text }).first();

    // ＋ menu exposes a recipe entry only while recipes exist.
    await q('.tab-new').click();
    await page.waitForSelector('.menu');
    await page.waitForFunction(() => [...document.querySelectorAll('.menu [role=menuitem]')].some((e) => e.textContent.includes('运行 Agent 配方')));
    ok(await byText('.menu [role=menuitem]', '运行 Agent 配方').count() === 1, `${engine}: ＋ menu has a recipe entry`);
    await shot('plus-menu');
    await byText('.menu [role=menuitem]', '运行 Agent 配方').click();

    // The recipe palette lists only agent recipes, not the shell command.
    await page.waitForSelector('.palette [role=listbox]');
    const optionCount = await page.locator('.palette [role=option]').count();
    ok(optionCount === 2, `${engine}: recipe palette lists the two recipes only (${optionCount})`);
    ok(await page.locator('.palette').innerText().then((t) => t.includes('修当前分支') && t.includes('看当前文件') && !t.includes('构建')), `${engine}: palette hides the shell command`);
    await shot('recipe-palette');
    await page.keyboard.press('Escape');
    await page.waitForSelector('.palette', { state: 'detached' });

    // Running the {file} recipe without an editor reports the missing variable
    // and starts no Agent. The item object is passed in directly; rendering
    // only needs the prompt, no extra request.
    const before = (await api('GET', `/api/terminals?ws=${wsId}`)).length;
    await page.evaluate(async (item) => {
      const m = await import('/js/quickcommands.js');
      await m.runQuickCommand(item);
    }, { id: needFile.id, kind: 'agent', cli: 'Recipe Codex', cwd: { kind: 'project' }, target: 'new', prompt: '打开 {file}', name: '看当前文件' });
    await page.waitForFunction(() => [...document.querySelectorAll('.toast')].some((e) => e.textContent.includes('配方缺少变量') && e.textContent.includes('{file}')));
    ok(await page.locator('.toast').filter({ hasText: '{file}' }).count() >= 1, `${engine}: missing {file} is reported, not silently blanked`);
    await shot('missing-toast');
    const after = (await api('GET', `/api/terminals?ws=${wsId}`)).length;
    ok(after === before, `${engine}: a missing-variable recipe starts no terminal (${before}→${after})`);

    // Running the full recipe shows the rendered prompt (real branch +
    // workspace name, no {var} token) and only launches after confirmation.
    await q('.tab-new').click();
    await byText('.menu [role=menuitem]', '运行 Agent 配方').click();
    await page.waitForSelector('.palette [role=listbox]');
    await byText('.palette [role=option]', '修当前分支').click();
    await page.waitForSelector('.qc-recipe-preview');
    const preview = await q('.qc-recipe-text').innerText();
    ok(preview.includes('feature/recipe') && preview.includes(wsName) && preview.includes(mark) && !preview.includes('{branch}') && !preview.includes('{workspace}'), `${engine}: confirmation shows the rendered prompt`);
    await shot('render-confirm');
    await byText('[role=dialog] footer button', '启动 Agent').click();
    await wait(() => readLog().includes(mark) && readLog().includes('feature/recipe') && !readLog().includes('{branch}'), `${engine}: rendered prompt reached the Agent PTY`);
    ok(true, `${engine}: Agent launched through the existing first-message path with rendered prompt`);

    // Settings badges the item as a 配方. Open the settings page directly on
    // the 常用命令 section (settings navigation has its own dedicated e2e).
    await page.evaluate(async () => {
      const s = await import('/js/settings.js');
      s.openSettings('quick');
    });
    // One polling evaluate, asserted on its own return value: separate
    // waitForFunction + locator re-query can land in WebKit's settings
    // re-render gap on a loaded machine. The poll keeps reading the live DOM
    // until the settings host is visible, the quick panel active, its rows
    // loaded and a 配方 badge present.
    const recipeBadges = await wait(async () => page.evaluate(() => {
      const host = document.getElementById('settings');
      const list = document.querySelector('.qc-list');
      if (!host || host.hidden || !list || list.closest('[hidden]')) return 0;
      if (list.textContent.includes('正在读取')) return 0;
      return [...list.querySelectorAll('.qc-badge')].filter((e) => e.textContent.includes('配方')).length;
    }), `${engine}: settings recipe badge`, 45000);
    ok(recipeBadges >= 1, `${engine}: settings badges the agent recipe as 配方`);
    await shot('settings-badge');
    await page.evaluate(async () => (await import('/js/settings.js')).closeSettings());

    assert.deepEqual(pageErrors, [], `${engine}: no page errors`);
    await browser.close();
  }

  fs.writeFileSync(path.join(out, 'assertions.json'), JSON.stringify({ checks, count: checks.length, mark }, null, 2));
  console.log(`PASS ${checks.length} recipe assertions across ${engines.join('+')}`);
} catch (e) {
  fs.writeFileSync(path.join(out, 'assertions.json'), JSON.stringify({ checks, failure: String(e), count: checks.length }, null, 2));
  console.error(e);
  process.exitCode = 1;
} finally {
  assert.deepEqual(await stopOwned(recordOwned(env), env), [], 'all private fixture processes exited');
  fs.rmSync(runtime, { recursive: true, force: true });
}
