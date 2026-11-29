#!/usr/bin/env node
// 「切换默认 CLI」 (status-bar account switch) against a real loomd + ptyd and
// real browsers, private HOME/XDG and a private daemon on a random port.
//
// Six Agents run on fake Claude Code CLIs (they log each launch, answer Esc
// like Claude Code does by sending their Stop hook, and are driven into
// working / waiting by real `loomd hook` calls): two idle ones sharing one
// split on "Swap A", a working and a waiting one on "Swap A", one that has
// no native session yet, and one on "Swap Far" whose session lies in another
// home. Checked in the page: one short 「新建默认」 status-bar entry names
// the default per switchable engine in its tooltip (not the lone Codex); its
// menu lists the CLIs with
// the default checked and how many Agents run on each; choosing "Swap B"
// switches the default (the ＋ menu order, reload) and lists the Agents still
// on the old CLI — the idle one ticked, the busy ones not, the ones that
// cannot continue greyed with the reason; ticking a busy one asks again
// before anything restarts; restarting the ticked one starts the same
// session on Swap B (--resume), in the same split place, and touches no
// other Agent; the busy ones restart after the confirmation (Esc first for
// the working one); a target whose session home differs or is not declared
// restarts nothing. The palette command opens the same menu, Esc closes it
// and gives the keyboard back. No dialog is opened at any point.
//
//   node web/dev/e2e-profile-switch.mjs [--engine chromium|webkit|both] [--loomd <prebuilt loomd>] [--shots <dir>]
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, disposeAll, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';
import { startupDiagnosticsSource, startupSnapshot } from './startup-diagnostics.mjs';
import { registerProcess } from './test-resources.mjs';

const argv = process.argv.slice(2), engineArg = opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
assert.ok(engines.every((e) => ['chromium', 'webkit'].includes(e)), '--engine 需要 chromium、webkit 或 both');
const binary = loomdBinary(argv);
const shots = shotsDir(argv, '/tmp/argo-profile-switch-e2e');
const pwFile = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
const mod = await import(pathToFileURL(pwFile).href), pw = mod.default?.webkit ? mod.default : mod;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, ms = 30000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw Error(`timeout: ${label} (${JSON.stringify(last)})`);
}

// A Claude Code stand-in: logs each launch (CLI name, run, --resume or new),
// prints which CLI it is, and ends its turn (Stop hook from the observer
// plugin's hooks.json, as Claude Code would) when it reads Esc.
const FAKE_CLI = `#!/usr/bin/env node
const fs = require('fs'), path = require('path'), { spawnSync } = require('child_process');
const name = path.basename(process.argv[1]);
const args = process.argv.slice(2);
if (args[0] === 'agents') { console.log('[]'); process.exit(0); }
const val = (f) => { const i = args.indexOf(f); return i >= 0 ? args[i + 1] : ''; };
const sid = val('--resume') || val('--session-id');
const log = (o) => fs.appendFileSync(path.join(process.env.HOME, 'swcc.log'), JSON.stringify(o) + '\\n');
log({ cli: name, run: process.env.LOOM_RUN_ID, resumed: !!val('--resume'), sid });
console.log(name.toUpperCase() + ' READY ' + (val('--resume') ? 'resume ' : 'new ') + sid);
const hook = (event) => {
  try {
    const cfg = JSON.parse(fs.readFileSync(path.join(val('--plugin-dir'), 'hooks', 'hooks.json'), 'utf8'));
    spawnSync('sh', ['-c', cfg.hooks[event][0].hooks[0].command], { input: JSON.stringify({ hook_event_name: event, session_id: sid }), env: process.env });
  } catch (e) { log({ hookError: String(e) }); }
};
if (process.stdin.isTTY) process.stdin.setRawMode(true);
process.stdin.on('data', (d) => { if (d.includes(0x1b)) { log({ cli: name, run: process.env.LOOM_RUN_ID, esc: true }); hook('Stop'); } });
setInterval(() => {}, 1 << 30);
`;

const results = [];
for (const engine of engines) results.push(await scenario(engine));
await fs.writeFile(path.join(shots, 'results.json'), JSON.stringify(results, null, 2));
console.log('e2e-profile-switch: all checks passed');

async function scenario(engine) {
  const base = await fs.mkdtemp(path.join(os.tmpdir(), 'argo-profile-switch-'));
  const bin = path.join(base, 'bin');
  await fs.mkdir(bin);
  const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', GOMAXPROCS: '4', PATH: safePath(bin), ...runMarker() };
  for (const [key, name] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
    env[key] = path.join(base, name);
    await fs.mkdir(env[key], { mode: 0o700 });
  }
  trackTestEnv(env);
  const HOME = env.HOME, proj = path.join(HOME, 'proj');
  await fs.mkdir(proj);
  for (const cli of ['swa', 'swb', 'swfar', 'swblind']) await fs.writeFile(path.join(bin, cli), FAKE_CLI, { mode: 0o755 });
  await fs.writeFile(path.join(bin, 'swx'), '#!/bin/sh\nexec sleep 600\n', { mode: 0o755 });
  const home = path.join(HOME, '.claude'), farHome = path.join(HOME, '.claude-far');
  await fs.mkdir(path.join(env.XDG_CONFIG_HOME, 'loom'));
  await fs.writeFile(path.join(env.XDG_CONFIG_HOME, 'loom/config.json'), JSON.stringify({
    gateway: { listen: '127.0.0.1:0' }, ext: false,
    profiles: [
      { name: 'Swap A', engine: 'claude', command: 'swa', native_home: home },
      { name: 'Swap B', engine: 'claude', command: 'swb', native_home: home },
      { name: 'Swap Far', engine: 'claude', command: 'swfar', native_home: farHome },
      { name: 'Swap Blind', engine: 'claude', command: 'swblind' },
      { name: 'Solo X', engine: 'codex', command: 'swx' },
    ],
  }));
  const serverLog = [];
  const errors = [];
  let daemon, daemonClosed, browser, page;
  let releaseStartupRead = () => {}, startupRead;
  const prefix = engine + '-';
  try {
    const port = await freePort(), url = `http://127.0.0.1:${port}`;
    daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
    daemonClosed = new Promise((resolve) => daemon.once('close', resolve));
    const daemonIdentity = registerProcess(daemon, env);
    const fixture = {
      daemon: daemonIdentity,
      gomaxprocs: env.GOMAXPROCS,
      paths: Object.fromEntries(['HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_STATE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR'].map((key) => [key, env[key]])),
      socket: path.join(env.XDG_STATE_HOME, 'loom/ptyd-v1.sock'),
    };
    await fs.writeFile(path.join(shots, prefix + 'fixture.json'), JSON.stringify(fixture, null, 2));
    for (const stream of [daemon.stdout, daemon.stderr]) stream.on('data', (b) => serverLog.push(b.toString()));
    const token = await until(async () => (await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(), 'private daemon token');
    const api = async (p, body, method = body ? 'POST' : 'GET', allow = []) => {
      const r = await fetch(url + p, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
      const text = await r.text();
      if (allow.includes(r.status)) return { status: r.status, body: text ? JSON.parse(text) : null };
      assert.ok(r.ok, `${method} ${p}: ${r.status} ${text}`);
      return text ? JSON.parse(text) : null;
    };
    await until(() => api('/api/health'), 'private daemon health');
    const ws = await createProjectFixture(api, 'Switch ' + engine, [proj]);
    const ctx = 'root:' + proj;

    // ---- five Agents -------------------------------------------------
    const launchLog = async () => (await fs.readFile(path.join(HOME, 'swcc.log'), 'utf8').catch(() => '')).split('\n').filter(Boolean).map((l) => JSON.parse(l));
    const agents = {};
    const start = async (key, profile) => {
      const t = await api('/api/agents', { ws: ws.id, cwd: proj, profile, context: ctx, cols: 100, rows: 30 });
      const manifest = JSON.parse(await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/sessions', t.agent.run, 'manifest.json'), 'utf8'));
      agents[key] = { run: t.agent.run, term: t.id, sid: manifest.root_session_id, manifest };
      return agents[key];
    };
    const hookOf = (a) => (event, extra = {}) => {
      const r = spawnSync(binary, ['hook'], { env: { ...env, LOOM_RUN_ID: a.run, LOOM_LAUNCH_ID: a.manifest.launch_id },
        input: JSON.stringify({ hook_event_name: event, session_id: a.sid, ...extra }), encoding: 'utf8', timeout: 15000 });
      assert.equal(r.status, 0, `loomd hook ${event}: ${r.stderr}`);
    };
    const transcript = async (a, dir) => {
      const file = path.join(dir, 'projects', 'p', a.sid + '.jsonl');
      await fs.mkdir(path.dirname(file), { recursive: true });
      const at = new Date().toISOString();
      await fs.writeFile(file, [
        { type: 'user', timestamp: at, uuid: 'u1', cwd: proj, sessionId: a.sid, message: { role: 'user', content: '你好' } },
        { type: 'assistant', timestamp: at, uuid: 'a1', cwd: proj, sessionId: a.sid, message: { role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '好的' }] } },
      ].map((l) => JSON.stringify(l)).join('\n') + '\n');
      hookOf(a)('SessionStart', { source: 'startup', transcript_path: file });
      return file;
    };
    const idle = await start('idle', 'Swap A');
    const split = await start('split', 'Swap A');
    const working = await start('working', 'Swap A');
    const waiting = await start('waiting', 'Swap A');
    const fresh = await start('fresh', 'Swap A');
    const far = await start('far', 'Swap Far');
    for (const a of [idle, split, working, waiting]) await transcript(a, home);
    await transcript(far, farHome);
    hookOf(working)('UserPromptSubmit', { prompt: '跑迁移' });
    hookOf(waiting)('UserPromptSubmit', { prompt: '清理构建目录' });
    hookOf(waiting)('PermissionRequest', { tool_name: 'Bash', tool_input: { command: 'rm -rf build' } });
    const stateOf = async (a) => (await api('/api/agents/' + a.run)).state;
    await until(async () => (await stateOf(working)) === 'working' && (await stateOf(waiting)) === 'waiting', 'working and waiting Agents');
    await until(async () => (await launchLog()).filter((l) => l.cli === 'swa' && !l.esc).length === 5, 'five fake launches on Swap A');
    await fs.writeFile(path.join(shots, prefix + 'fixture.json'), JSON.stringify({ ...fixture, processes: [...recordOwned(env).values()] }, null, 2));

    // ---- the page ----------------------------------------------------
    browser = engine === 'webkit' ? await pw.webkit.launch({ headless: true, timeout: 60000 })
      : await pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    page = await context.newPage();
    const waitForWorkspace = () => until(() => page.evaluate((id) => document.documentElement.dataset.ready === '1' && __loom.app.wsId === id && __loom.term.workspaceStatus() === 'ready' && !!__loom.app.ui.contexts[__loom.app.ui.ctx], ws.id), 'workspace ready and its layout context');
    page.on('pageerror', (e) => errors.push(e.message));
    await page.addInitScript(startupDiagnosticsSource);
    // Make the startup ordering explicit: the module can be available while
    // the real workspace catalog is still in flight. No response is replaced.
    const catalogGate = new Promise((resolve) => { releaseStartupRead = resolve; });
    let catalogHeld = false;
    await page.route(url + '/api/workspaces', (route) => {
      catalogHeld = true;
      return startupRead = catalogGate.then(() => route.continue());
    });
    // Use the same deep link as a user opening this workspace. __loom is a
    // module export, available before boot has installed the workspace list.
    await page.goto(url + '/?t=' + encodeURIComponent(token) + '&ws=' + encodeURIComponent(ws.id));
    await until(() => page.evaluate(() => !!window.__loom), engine + ' app');
    await until(() => catalogHeld, 'initial workspace catalog request');
    const held = await startupSnapshot(page, { pageErrors: errors });
    await fs.writeFile(path.join(shots, prefix + 'startup-held.json'), JSON.stringify(held, null, 2));
    assert.equal(held.app.wsId, null, 'module exposure precedes the first workspace selection');
    assert.deepEqual(held.app.workspaces, [], 'the real workspace catalog is still held');
    releaseStartupRead();
    await waitForWorkspace();
    await fs.writeFile(path.join(shots, prefix + 'startup.json'), JSON.stringify(await startupSnapshot(page, { pageErrors: errors }), null, 2));
    // idle + split share one tab (a split), the others get a tab each.
    await page.evaluate(({ a, b, rest }) => {
      const L = __loom, c = L.app.ui.contexts[L.app.ui.ctx];
      const leaf = (id) => ({ k: 'terminal', id });
      c.tabs = [{ id: 'tab-split', tree: { d: 'h', r: 0.5, a: leaf(a), b: leaf(b) }, focus: 'terminal:' + a },
        ...rest.map((id, i) => ({ id: 'tab-' + i, tree: leaf(id), focus: 'terminal:' + id }))];
      c.active = 'tab-split';
      L.term.showContext(L.app.ui.ctx);
    }, { a: idle.term, b: split.term, rest: [working.term, waiting.term, fresh.term, far.term] });
    await until(() => page.evaluate((id) => !!__loom.term.paneOf(id)?.opened, idle.term), 'split pane opened');
    await until(() => page.evaluate((runs) => runs.every((r) => __loom.app.agents.has(r)), Object.values(agents).map((a) => a.run)), 'cards of all five Agents');
    const bar = page.locator('.sb-item.profile-switch');
    const menu = page.locator('.menu[aria-label="默认 CLI"]');
    const row = (key) => menu.locator(`[data-item-key="${key}"]`);
    const shot = (name) => page.screenshot({ path: path.join(shots, `${prefix}${name}.png`) });
    const recent = () => page.evaluate(() => JSON.parse(localStorage.getItem(Object.keys(localStorage).find((k) => k.startsWith('loom.agent.recent'))) || '[]'));
    const tabsJSON = () => page.evaluate(() => JSON.stringify(__loom.app.ui.contexts[__loom.app.ui.ctx].tabs));
    const terms = async () => (await api('/api/terminals')).filter((t) => t.agent);
    const termOf = async (a) => (await terms()).find((t) => t.agent.run === a.run);
    const sameBefore = {};
    const noDialog = async () => assert.equal(await page.locator('.dialog, .modal, [role="dialog"]:not(.ports-pop)').count(), 0, 'no dialog opens');

    // 1 · the status bar item
    await bar.waitFor({ state: 'visible' });
    const barText = (await bar.textContent()).trim();
    assert.equal(barText, '新建默认', 'one short entry instead of the current profile names');
    assert.match(await bar.getAttribute('title'), /新建 Agent 默认用的 CLI（点击切换）\nClaude 系：Swap A/);
    assert.equal(await bar.getAttribute('aria-label'), '新建 Agent 的默认 CLI，点击管理');
    assert.equal(await bar.getAttribute('aria-haspopup'), 'menu');
    assert.equal(await bar.locator('svg').count() > 0, true, 'the existing Agent icon');
    await shot('01-status-bar');

    // 2 · the menu: default checked, running counts
    await bar.click();
    await menu.waitFor({ state: 'visible' });
    assert.equal(await menu.getAttribute('role'), 'menu');
    // (a Claude Code the machine itself has on PATH may be listed after them)
    assert.deepEqual((await menu.locator('[role="menuitemradio"]').evaluateAll((els) => els.map((e) => [e.dataset.itemKey, e.getAttribute('aria-checked'), e.querySelector('.sub')?.textContent || '']))).filter(([k]) => k.startsWith('cli:Swap')), [
      ['cli:Swap A', 'true', '5 个在跑'], ['cli:Swap B', 'false', ''], ['cli:Swap Far', 'false', '1 个在跑'], ['cli:Swap Blind', 'false', ''],
    ]);
    // The menu grows upwards from the item: its bottom edge sits a few px above it (a menu that lost its
    // anchor jumps to the top-left corner, which is also "above" the bar, so the gap is what is checked).
    const gapAboveBar = async () => (await bar.boundingBox()).y - ((b) => b.y + b.height)(await menu.boundingBox());
    const inGap = (g) => g >= 0 && g <= 16;
    // ...and keeps a few px from the window's right edge whatever its width (the confirm view is the widest).
    const clearOfEdge = async () => { const b = await menu.boundingBox(); return (await page.evaluate(() => innerWidth)) - (b.x + b.width) >= 4; };
    assert.ok(inGap(await gapAboveBar()), `the menu opens right above the status bar item (gap ${await gapAboveBar()}px)`);
    assert.equal(await page.evaluate(() => document.activeElement?.dataset?.itemKey), 'cli:Swap A', 'focus lands on the checked row');
    await noDialog();
    await shot('02-menu');

    // 3 · choose Swap B: default switched, the Agents still on the old CLI listed
    await row('cli:Swap B').click();
    await until(async () => (await menu.locator('[data-item-key="run:' + idle.run + '"]').count()) === 1, 'the affected list');
    assert.deepEqual((await recent()).slice(0, 1), ['Swap B'], 'the ＋ menu\'s recent list leads with the new default');
    assert.equal((await bar.textContent()).trim(), '新建默认', 'the short status-bar label stays unchanged');
    assert.match(await bar.getAttribute('title'), /Claude 系：Swap B/, 'the tooltip follows the new default');
    assert.equal(await menu.locator('.mh').first().textContent(), '默认已切到 Swap B；6 个 Agent 还在用别的 CLI');
    // Switching the default rebuilds the status bar's button (the one clicked is gone): the menu stays on the new one.
    assert.ok(inGap(await gapAboveBar()), `the menu still sits right above the status bar item after the switch (gap ${await gapAboveBar()}px)`);
    const rows = await menu.locator('[role="menuitemcheckbox"]').evaluateAll((els) => els.map((e) => ({ key: e.dataset.itemKey, checked: e.getAttribute('aria-checked'), disabled: e.getAttribute('aria-disabled'), sub: e.querySelector('.sub')?.textContent, title: e.title })));
    const by = (a) => rows.find((r) => r.key === 'run:' + a.run);
    assert.equal(rows.length, 6, 'the six Agents on the old CLIs');
    assert.deepEqual([by(idle), by(split)].map((r) => [r.checked, r.disabled, r.sub]), [['true', null, '空闲 · Swap A'], ['true', null, '空闲 · Swap A']], 'idle ones start ticked');
    assert.deepEqual([by(working), by(waiting)].map((r) => [r.checked, r.disabled, r.sub]), [['false', null, '正在运行 · Swap A'], ['false', null, '在等你回答 · Swap A']], 'busy ones start unticked, still choosable');
    assert.deepEqual([by(fresh), by(far)].map((r) => [r.checked, r.disabled, r.sub]), [['false', 'true', '不能换 · Swap A'], ['false', 'true', '不能换 · Swap Far']], 'the ones that cannot continue are greyed');
    assert.match(by(fresh).title, /还没有可以续接的原生会话/);
    assert.match(by(far).title, /Swap B 的会话目录（.*）和这个 Agent 的（.*\.claude-far）不同，换过去找不到原会话/);
    assert.match(by(working).title, /正在运行这一轮：重启前要确认/);
    assert.equal(await row('restart').textContent().then((t) => t.replace(/\s+/g, '')), '重启所选（2）');
    await noDialog();
    await shot('03-affected');

    // 4 · ticking a busy one asks again before anything restarts
    await menu.locator(`[data-item-key="run:${working.run}"]`).click();
    await menu.locator(`[data-item-key="run:${waiting.run}"]`).click();
    assert.equal((await row('restart').textContent()).replace(/\s+/g, ''), '重启所选（4）');
    await row('restart').click();
    await until(async () => (await menu.locator('.mh').first().textContent()).includes('还在忙'), 'the second question');
    assert.equal(await menu.locator('.mh').first().textContent(), '2 个 Agent 还在忙，确认重启吗');
    assert.deepEqual((await menu.locator('[data-item-key^="busy:"]').evaluateAll((els) => els.map((e) => [e.dataset.itemKey, e.querySelector('.sub')?.textContent]))).sort(),
      [['busy:' + working.run, '正在运行 · Swap A'], ['busy:' + waiting.run, '在等你回答 · Swap A']].sort());
    assert.equal((await row('confirm').textContent()).replace(/\s+/g, ''), '仍然重启4个');
    assert.equal(await row('confirm').evaluate((e) => e.classList.contains('danger')), true, 'the confirm is the danger row');
    assert.ok(await clearOfEdge(), 'the confirm view keeps clear of the window\'s right edge');
    assert.ok(inGap(await gapAboveBar()), 'the confirm view still sits right above the status bar item');
    await shot('04-confirm');
    assert.equal((await terms()).length, 6, 'nothing restarted yet');
    assert.equal((await launchLog()).filter((l) => !l.esc).length, 6, 'no CLI was started by asking: ' + JSON.stringify(await launchLog()));
    // back: the ticks are kept; untick the busy ones, restart just the idle pair.
    await row('back').click();
    await until(async () => (await row('restart').count()) === 1, 'back to the ticks');
    assert.equal(await menu.locator(`[data-item-key="run:${working.run}"]`).getAttribute('aria-checked'), 'true', 'the ticks survive going back');
    await menu.locator(`[data-item-key="run:${working.run}"]`).click();
    await menu.locator(`[data-item-key="run:${waiting.run}"]`).click();
    await menu.locator(`[data-item-key="run:${split.run}"]`).click(); // leave the split one alone too
    assert.equal((await row('restart').textContent()).replace(/\s+/g, ''), '重启所选（1）');

    // 5 · restart the one ticked: same session, Swap B, same place; nobody else moves
    const before = { tabs: await tabsJSON(), idleTerm: idle.term, terms: await terms() };
    for (const a of [split, working, waiting, fresh, far]) sameBefore[a.run] = (await termOf(a)).id;
    await row('restart').click();
    await menu.waitFor({ state: 'hidden' });
    const idleNow = await until(async () => { const t = await termOf(idle); return t && t.id !== idle.term && t.alive ? t : null; }, 'the idle Agent in a new terminal');
    assert.equal(idleNow.agent.profile, 'Swap B', 'the run is on Swap B now');
    const idleLaunch = await until(async () => (await launchLog()).find((l) => l.run === idle.run && l.cli === 'swb'), 'Swap B launched for the run');
    assert.deepEqual([idleLaunch.resumed, idleLaunch.sid], [true, idle.sid], 'it resumed the same native session');
    assert.equal((await api('/api/agents/' + idle.run)).profile, 'Swap B');
    assert.equal(JSON.parse(await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/sessions', idle.run, 'manifest.json'), 'utf8')).profile.name, 'Swap B', 'the manifest keeps it');
    await until(async () => (await tabsJSON()) === before.tabs.replaceAll(idle.term, idleNow.id), 'the new terminal sits where the old one did');
    assert.equal(await page.locator('.tabs .tab').count(), 5, 'the same five tabs');
    for (const a of [split, working, waiting, fresh, far]) assert.equal((await termOf(a)).id, sameBefore[a.run], 'an unticked Agent keeps its terminal');
    assert.equal((await launchLog()).filter((l) => !l.esc).length, 7, 'exactly one CLI was started');
    const toastText = await until(() => page.evaluate(() => [...document.querySelectorAll('.toast')].map((t) => (t.querySelector('.toast-text') || t).textContent).find((t) => t.includes('Swap B 上重启'))), 'the result toast');
    assert.equal(toastText, '已在 Swap B 上重启 1 个 Agent，接着原会话');
    await noDialog();
    // The sidebar settles on one row per Agent (the old terminal's row goes away).
    await until(async () => (await page.locator('.t-row[data-kind="agent"]').count()) === 6, 'six Agent rows after the restart');
    await shot('05-restarted');

    // 6 · the busy ones, after the confirmation: Esc first for the running turn, forced for the waiting one
    await bar.click();
    await menu.waitFor({ state: 'visible' });
    assert.equal(await row('cli:Swap B').getAttribute('aria-checked'), 'true');
    assert.equal(await row('cli:Swap B').locator('.sub').textContent(), '1 个在跑');
    await row('cli:Swap B').click(); // already the default: only the list is read again
    await until(async () => (await menu.locator('[data-item-key="run:' + split.run + '"]').count()) === 1, 'the list again');
    assert.equal(await menu.locator(`[data-item-key="run:${idle.run}"]`).count(), 0, 'the restarted one is not listed any more');
    assert.equal((await menu.locator('.mh').first().textContent()), '默认已切到 Swap B；5 个 Agent 还在用别的 CLI');
    await menu.locator(`[data-item-key="run:${working.run}"]`).click();
    await menu.locator(`[data-item-key="run:${waiting.run}"]`).click();
    await menu.locator(`[data-item-key="run:${split.run}"]`).click(); // unticked: stays on Swap A
    await row('restart').click();
    await until(async () => (await row('confirm').count()) === 1, 'confirm view');
    assert.equal((await row('confirm').textContent()).replace(/\s+/g, ''), '仍然重启2个');
    await row('confirm').click();
    await menu.waitFor({ state: 'hidden' });
    await until(async () => { const a = await termOf(working), b = await termOf(waiting); return a && b && a.id !== sameBefore[working.run] && b.id !== sameBefore[waiting.run] && a.alive && b.alive; }, 'both busy Agents in new terminals', 45000);
    for (const a of [working, waiting]) await until(async () => (await launchLog()).find((x) => x.run === a.run && x.cli === 'swb'), 'Swap B started for ' + a.run);
    const log = await launchLog();
    assert.ok(log.some((l) => l.run === working.run && l.esc), 'the running turn got Esc (interrupted) first');
    assert.ok(!log.some((l) => l.run === waiting.run && l.esc), 'the waiting one was restarted outright');
    for (const a of [working, waiting]) {
      const l = log.find((x) => x.run === a.run && x.cli === 'swb');
      assert.deepEqual([l.resumed, l.sid], [true, a.sid], 'resumed its own session on Swap B');
      assert.equal((await termOf(a)).agent.profile, 'Swap B');
    }
    assert.equal((await termOf(split)).id, sameBefore[split.run], 'the unticked one was not touched');
    assert.equal((await termOf(split)).agent.profile, 'Swap A');
    assert.equal((await termOf(far)).id, sameBefore[far.run]);
    await until(() => page.evaluate(() => [...document.querySelectorAll('.toast')].some((t) => /已在 Swap B 上重启 2 个 Agent，接着原会话/.test(t.textContent))), 'the batch toast');
    await shot('06-busy-restarted');

    // 7 · targets that cannot continue the session restart nothing
    await bar.click();
    await menu.waitFor({ state: 'visible' });
    await row('cli:Swap Far').click();
    await until(async () => (await menu.locator('[role="menuitemcheckbox"]').count()) > 0, 'list for Swap Far');
    assert.equal((await bar.textContent()).trim(), '新建默认');
    assert.match(await bar.getAttribute('title'), /Claude 系：Swap Far/);
    assert.equal(await menu.locator('[role="menuitemcheckbox"]:not([aria-disabled="true"])').count(), 0, 'nobody can move to another session home');
    assert.equal(await row('restart').getAttribute('aria-disabled'), 'true');
    assert.equal((await row('restart').textContent()).trim(), '重启所选');
    const farTitles = (await menu.locator('[role="menuitemcheckbox"]').evaluateAll((els) => els.map((e) => e.title))).join('\n');
    assert.match(farTitles, /Swap Far 的会话目录（.*\.claude-far）和这个 Agent 的（.*\.claude）不同，换过去找不到原会话/);
    await shot('07-far-refused');
    await row('later').click();
    await menu.waitFor({ state: 'hidden' });
    await bar.click();
    await menu.waitFor({ state: 'visible' });
    // An undeclared wrapper uses the engine default and remains switchable.
    await row('cli:Swap Blind').click();
    await until(async () => (await menu.locator('[role="menuitemcheckbox"]').count()) > 0, 'list for Swap Blind');
    assert.ok(await menu.locator('[role="menuitemcheckbox"]:not([aria-disabled="true"])').count() > 0, 'a default-home wrapper can continue the session');
    assert.doesNotMatch((await menu.locator('[role="menuitemcheckbox"]').evaluateAll((els) => els.map((e) => e.title))).join('\n'), /没有声明会话目录|无法确定默认会话目录/);
    // the server refuses the same switch by itself, before ending anything
    const refused = await api(`/api/agents/${split.run}/restart`, { profile: 'Swap Far' }, 'POST', [400]);
    assert.equal(refused.status, 400);
    assert.match(JSON.stringify(refused.body), /不同/);
    assert.equal((await termOf(split)).id, sameBefore[split.run], 'a refused restart ended nothing');
    await row('later').click();

    // 8 · back to Swap B: nothing left to move that can move; the default is remembered across a reload
    await bar.click();
    await menu.waitFor({ state: 'visible' });
    await row('cli:Swap B').click();
    await until(async () => (await menu.locator('[data-item-key="run:' + split.run + '"]').count()) === 1, 'list for Swap B');
    await menu.locator('[data-item-key="later"]').click();
    await page.reload();
    await waitForWorkspace();
    await until(() => page.evaluate(() => !!window.__loom && !!document.querySelector('.sb-item.profile-switch')), 'status item after reload');
    assert.equal((await bar.textContent()).trim(), '新建默认', 'the short label survives a reload');
    assert.match(await bar.getAttribute('title'), /Claude 系：Swap B/, 'the remembered default stays in the tooltip');

    // 9 · keyboard: palette command opens the same menu; Esc closes it and returns focus
    await page.keyboard.press('Control+Shift+P');
    await page.locator('.palette input').fill('>切换默认 CLI');
    await page.getByRole('option', { name: '切换默认 CLI（账号）…', exact: true }).click();
    await menu.waitFor({ state: 'visible' });
    assert.equal(await menu.locator('[aria-checked="true"]').first().getAttribute('data-item-key'), 'cli:Swap B');
    await page.keyboard.press('Escape');
    await menu.waitFor({ state: 'hidden' });
    await bar.focus();
    await page.keyboard.press('Enter');
    await menu.waitFor({ state: 'visible' });
    await page.keyboard.press('ArrowDown');
    await page.keyboard.press('Escape');
    await menu.waitFor({ state: 'hidden' });
    assert.equal(await page.evaluate(() => document.querySelector('.sb-item.profile-switch') === document.activeElement), true, 'Esc gives the keyboard back to the status bar item');
    // narrow window: the item stays inside the bar
    await page.setViewportSize({ width: 900, height: 700 });
    await bar.waitFor({ state: 'visible' });
    const narrow = await until(async () => {
      const box = await bar.boundingBox();
      return box && box.x >= 0 && box.x + box.width <= 900 ? box : null;
    }, 'the visible profile item fits a 900 px window');
    assert.ok(narrow.x >= 0 && narrow.x + narrow.width <= 900, 'the item fits a 900 px window');
    await bar.click();
    await menu.waitFor({ state: 'visible' });
    await shot('08-narrow-menu');
    await page.keyboard.press('Escape');
    assert.deepEqual(errors, [], 'no page errors');
    console.log('PASS', engine);
    return { engine, pass: true };
  } catch (e) {
    if (page) await fs.writeFile(path.join(shots, prefix + 'startup-failure.json'), JSON.stringify(await startupSnapshot(page, { error: e, pageErrors: errors }), null, 2));
    if (page) { try { await page.screenshot({ path: path.join(shots, prefix + 'failure.png') }); } catch { /* page gone */ } }
    await fs.writeFile(path.join(shots, prefix + 'server.log'), serverLog.join(''));
    throw e;
  } finally {
    await disposeAll([
      async () => { releaseStartupRead(); await startupRead; },
      () => browser?.close(),
      async () => {
        const left = await stopOwned(recordOwned(env), env);
        assert.deepEqual(left, [], 'all private processes cleaned up');
        await daemonClosed;
      },
      () => fs.rm(base, { recursive: true, force: true }),
    ]);
  }
}
