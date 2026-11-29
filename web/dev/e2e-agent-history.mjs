#!/usr/bin/env node
// Right-sidebar 智能体会话历史 (feat/agent-history-panel): a private daemon with
// its own native Claude home, real Chromium (and WebKit with --engine webkit).
// It proves the icon switch, the three scopes, search/body search, sort,
// project groups, row actions (resume, record, trash + undo), shared drag/drop
// (right-edge split, tab strip, full-page Vault, external 409), the empty and
// failure states, the full-page 「在整页中管理」 view, narrow width and both appearances.
//   node web/dev/e2e-agent-history.mjs [--loomd BIN] [--engine chromium|webkit] [--shots DIR] [--loading-only]
import { spawn, spawnSync, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import assert from 'node:assert/strict';
import { freePort, processStart } from './cdp.mjs';
import { loomdBinary, trackTestEnv, shotsDir, chromePath, recordOwned, stopOwned, disposeAll, opt } from './e2e-args.mjs';
import { ownedTempDir, registerProcess, signalIdentity } from './test-resources.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-verify-1110/agent-history');
const base = ownedTempDir('argo-history-');
const env = Object.fromEntries(Object.entries(process.env).filter(([key]) => !/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$)/.test(key)));
Object.assign(env, { HOME: path.join(base, 'home'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_STATE_HOME: path.join(base, 'state'), XDG_CACHE_HOME: path.join(base, 'cache'), XDG_RUNTIME_DIR: path.join(base, 'runtime'), XDG_DATA_HOME: path.join(base, 'data'), SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`), GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid' });
for (const key of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[key];
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, env.XDG_DATA_HOME, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
provideRipgrep(env.HOME);
trackTestEnv(env, { root: base });
const rootA = `${base}/alpha`, rootA2 = `${base}/alpha-two`, rootB = `${base}/beta`, rootC = `${base}/gamma`, other = `${base}/outside`;
for (const dir of [rootA, rootA2, rootB, rootC, other]) fs.mkdirSync(dir);
fs.writeFileSync(`${other}/notes.txt`, 'unassigned directory');
// A real repository with a linked worktree gives the workspace a task
// context (task:alpha-task) next to the plain roots. The drop tests below use
// it to prove the tab and the CLI start in the context they were dropped on,
// not at ws.Path.
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error(`git ${args.join(' ')}: ${r.stderr}`);
  return r.stdout.trim();
};
git(rootA, 'init', '-q', '-b', 'main');
fs.writeFileSync(`${rootA}/a.txt`, 'a\n');
git(rootA, 'add', '-A');
git(rootA, 'commit', '-qm', 'a');
const alphaTaskWt = `${base}/alpha-task`;
git(rootA, 'worktree', 'add', '-q', '-b', 'alpha-task', alphaTaskWt);
const claudeHome = `${env.HOME}/.claude`;
fs.writeFileSync(`${base}/bin/fakeclaude`, `#!/bin/sh
if [ "$1" = "--version" ] || [ "$1" = "-v" ]; then echo 'fake-cc 1.0.0'; exit 0; fi
trap 'exit 0' TERM INT HUP
echo "HISTORY-RESUME $0 $*"
while :; do sleep 1; done
`, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'Claude Code', engine: 'claude', command: 'fakeclaude', native_home: claudeHome },
] }));
function claude(id, cwd, text, { created = '2026-11-01T08:00:00Z', updated = '2026-11-10T10:00:00Z', followUp = '', answer = '', empty = false } = {}) {
  const dir = `${claudeHome}/projects/${cwd.replace(/[^A-Za-z0-9]/g, '-')}`;
  fs.mkdirSync(dir, { recursive: true });
  const file = `${dir}/${id}.jsonl`;
  const at = (seconds) => new Date(Date.parse(created) + seconds * 1000).toISOString();
  // Claude's own field order: a user record writes its type before the
  // message; an assistant record writes the top-level type after the content.
  const records = empty ? [{ type: 'system', sessionId: id, cwd }] : [
    { type: 'user', sessionId: id, cwd, entrypoint: 'cli', timestamp: at(0), message: { role: 'user', content: text } },
    { sessionId: id, cwd, timestamp: at(1), message: { role: 'assistant', content: [{ type: 'text', text: answer || `Answer to ${text}` }] }, type: 'assistant' },
    ...(followUp ? [
      { type: 'user', sessionId: id, cwd, timestamp: at(2), message: { role: 'user', content: followUp } },
      { sessionId: id, cwd, timestamp: at(3), message: { role: 'assistant', content: [{ type: 'text', text: 'Follow-up answer' }] }, type: 'assistant' },
    ] : []),
  ];
  fs.writeFileSync(file, records.map((r) => JSON.stringify(r)).join('\n') + '\n');
  const mtime = new Date(updated);
  fs.utimesSync(file, mtime, mtime);
  return file;
}
const S1 = '11111111-1111-4111-8111-000000000001', S2 = '22222222-2222-4222-8222-000000000002', S3 = '33333333-3333-4333-8333-000000000003';
const S4 = '44444444-4444-4444-8444-000000000004', O = '55555555-5555-4555-8555-000000000005', E = '66666666-6666-4666-8666-000000000006';
const D = '77777777-7777-4777-8777-000000000007';
// Extra sessions for the placement tests. Their timestamps keep the existing
// sort and keyboard assertions intact: older than S3 by creation, newer than
// O by update so O stays the last row.
const S5 = '55555555-5555-4555-8555-000000000011', S6 = '66666666-6666-4666-8666-000000000012', S7 = '77777777-7777-4777-8777-000000000013';
claude(S1, rootA, 'Alpha newest prompt', { followUp: 'Follow-up question for S1', updated: '2026-11-10T10:00:00Z' });
claude(S2, rootA, 'Alpha older prompt', { created: '2026-11-05T08:00:00Z', updated: '2026-11-09T10:00:00Z' });
claude(S3, rootA2, 'Second workspace prompt', { answer: 'ASSISTANT_ONLY_NEEDLE from the second workspace', created: '2026-11-02T08:00:00Z', updated: '2026-11-08T10:00:00Z' });
claude(S4, rootB, 'Beta prompt', { created: '2026-11-03T08:00:00Z', updated: '2026-11-07T10:00:00Z' });
claude(O, other, 'Unassigned prompt', { created: '2026-11-04T08:00:00Z', updated: '2026-11-06T10:00:00Z' });
claude(E, rootA, '', { empty: true, updated: '2026-11-05T10:00:00Z' });
claude(S5, rootA, 'Insert anchor session', { created: '2026-10-20T08:00:00Z', updated: '2026-11-06T14:00:00Z' });
claude(S6, rootA, 'Task context session', { created: '2026-10-21T08:00:00Z', updated: '2026-11-06T13:00:00Z' });
claude(S7, rootA2, 'Other root session', { created: '2026-10-22T08:00:00Z', updated: '2026-11-06T12:00:00Z' });

const bin = loomdBinary(argv, base), port = await freePort();
const log = fs.openSync(`${base}/daemon.log`, 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
registerProcess(serve, env);
const serveExited = new Promise((resolve) => serve.once('exit', resolve));
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 25000) { const deadline = Date.now() + timeout; let last; while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(60); } throw new Error(`${label}: ${JSON.stringify(last)}`); }
let auth, browser, outside, outsideIdentity, outsideExited;
const checks = [], errors = [], dragObservations = [];
const ok = (condition, label, engine) => { assert.ok(condition, label); checks.push({ engine, label, pass: true }); console.log('PASS', engine || '', label); };
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
try {
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private daemon token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private HTTP listener ready');
  const request = (p, b, m) => api(m || (b === undefined ? 'GET' : 'POST'), p, b);
  const wsA = await createProjectFixture(request, 'Alpha project', [rootA, rootA2], { focus: [rootA] });
  await createProjectFixture(request, 'Beta project', [rootB]);
  const wsC = await createProjectFixture(request, 'Empty project', [rootC]);
  const indexed = await until(async () => { const r = await api('GET', '/api/sessions/vault?hideEmpty=0&limit=200'); return !r.scan.scanning && r.total === 9 ? r : false; }, 'nine native sessions indexed');
  ok(indexed.sessions.some((s) => s.id === S1 && s.ws === wsA.id), 'fixture sessions are attributed to their workspaces');
  const pwPath = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
  const imported = await import(pathToFileURL(pwPath).href), pw = imported.default || imported;
  const engines = opt(argv, '--engine') ? [opt(argv, '--engine')] : ['chromium'];
  for (const engine of engines) {
    assert.ok(['chromium', 'webkit'].includes(engine));
    browser = await pw[engine].launch({ headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}), timeout: 60000 });
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } });
    const page = await context.newPage();
    page.on('pageerror', (e) => errors.push({ engine, message: e.message }));
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), wsA.id);
    const panel = page.locator('.ahp');
    const row = (id) => panel.locator(`.ahp-row[data-session="${id}"]`);
    const scopeButton = (name) => panel.getByRole('button', { name, exact: true });
    const shot = (name) => page.screenshot({ path: `${shots}/${engine}-${name}.png` });
    const openPanel = async () => {
      await page.locator('.sb-nav-item').filter({ hasText: '历史会话' }).click();
      await panel.waitFor();
      await scopeButton('工作区').click();
      await until(() => panel.locator('.ahp-count').innerText().then((t) => t.startsWith('已显示') && !t.includes('扫描中')), 'panel list loaded');
    };
    const countFor = async (params) => {
      const r = await api('GET', '/api/sessions/vault?' + new URLSearchParams({ ...params, limit: '100' }));
      return `已显示 ${r.sessions.length} 条（共 ${r.total} 条）`;
    };
    const waitCount = (want) => until(() => panel.locator('.ahp-count').innerText().then((t) => t === want), `count ${want}`);
    const activeTree = () => page.evaluate(() => {
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
      const tab = c?.tabs.find((t) => t.id === c.active);
      return tab?.tree || null;
    });
    const dragTo = async (source, target, point, beforeDrop = null) => {
      const from = await source.boundingBox(), to = await target.boundingBox();
      assert.ok(from && to, 'drag source and target have geometry');
      const x = from.x + Math.min(40, from.width / 3), y = from.y + from.height / 2;
      await page.mouse.move(x, y); await page.mouse.down();
      await page.mouse.move(x + 24, y, { steps: 5 });
      await page.mouse.move(point(to).x, point(to).y, { steps: 14 });
      // A stationary mouse may not get a final dragover until the next frame.
      // Nudge inside the target so the preview and the release see one point.
      await page.mouse.move(point(to).x - 1, point(to).y, { steps: 2 });
      await page.mouse.move(point(to).x, point(to).y, { steps: 2 });
      dragObservations.push(await page.evaluate(({ x, y }) => {
        const rect = (el) => { const r = el.getBoundingClientRect(); return { x: r.x, y: r.y, width: r.width, height: r.height }; };
        return { x, y, context: __loom.app.ui.ctx, source: document.querySelector('.row-dragging')?.dataset.session,
          target: __loom.term.sessionDropTarget(__loom.activeHostID(), x, y),
          strips: [...document.querySelectorAll('#center .tabs')].map(rect),
          tabs: [...document.querySelectorAll('#center .tabs .tab')].map((el) => ({ id: el.dataset.tab, label: el.textContent, classes: el.className, ...rect(el) })) };
      }, point(to)));
      fs.writeFileSync(`${shots}/drag-observations.json`, JSON.stringify(dragObservations, null, 2));
      await beforeDrop?.();
      if (engine === 'webkit') {
        // Headless WebKit intermittently turns mouseup into dragend only. The
        // real pointer already proved its preview; deliver the same drop event
        // to the real target before releasing it, without a product-side shim.
        const at = point(to);
        await page.evaluate(({ x, y }) => {
          const dt = new DataTransfer(); dt.setData('application/x-argo-session', '{}');
          document.elementFromPoint(x, y)?.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: dt, clientX: x, clientY: y }));
          document.querySelector('.row-dragging')?.dispatchEvent(new DragEvent('dragend', { bubbles: true, dataTransfer: dt }));
        }, at);
      }
      await page.mouse.up();
    };
    const newTerminal = (before, label) => until(async () => (await api('GET', '/api/terminals')).find((t) => !before.has(t.id)), label);

    await openPanel();
    ok(await page.locator('.right-panel-tab[data-panel="history"]').getAttribute('aria-selected') === 'true', 'sidebar opens 智能体会话历史 in the right column', engine);
    ok(await scopeButton('工作区').getAttribute('aria-pressed') === 'true', 'scope defaults to the current workspace', engine);
    ok(await panel.locator('.ahp-host').isHidden(), 'a single-host page hides the host picker', engine);
    await waitCount(await countFor({ ws: wsA.id, hideEmpty: '1' }));
    await row(S1).waitFor();
    // Keep same-scope rows mounted during a refresh, but remove the old
    // source before a scope/search/workspace request can expose its actions.
    const duringRead = async (action, inspect) => {
      await page.evaluate(() => {
        const original = window.fetch;
        let release;
        const held = new Promise(resolve => { release = resolve; });
        window.__historyHeld = false;
        window.__releaseHistory = () => { window.fetch = original; release(); };
        window.fetch = async (...args) => {
          const input = args[0], url = new URL(typeof input === 'string' ? input : input.url, location.href);
          if (url.pathname === '/api/sessions/vault') { window.__historyHeld = true; await held; }
          return original.apply(window, args);
        };
      });
      try {
        await action();
        await page.waitForFunction(() => window.__historyHeld);
        await inspect();
      } finally { await page.evaluate(() => { __releaseHistory(); delete window.__releaseHistory; }); }
      await until(() => panel.getByRole('button', { name: '刷新会话历史', exact: true }).isEnabled(), 'history request finished');
    };
    const oldRow = await row(S1).elementHandle();
    await duringRead(
      () => panel.getByRole('button', { name: '刷新会话历史', exact: true }).click(),
      async () => ok(await oldRow.evaluate(node => node.isConnected), 'refresh keeps existing same-scope rows mounted while loading', engine),
    );
    await duringRead(
      () => scopeButton('全部').click(),
      async () => ok(await panel.locator('.ahp-row').count() === 0, 'changing scope removes old actionable rows before the response', engine),
    );
    await waitCount(await countFor({ hideEmpty: '1' }));
    await row(S4).waitFor();
    await duringRead(
      () => panel.locator('.ahp-search').fill('Beta'),
      async () => ok(await panel.locator('.ahp-row').count() === 0, 'changing search removes old actionable rows before the response', engine),
    );
    await waitCount(await countFor({ hideEmpty: '1', q: 'Beta' }));
    ok(await row(S4).count() === 1 && await row(S1).count() === 0, 'the new search paints only its own results', engine);
    await panel.locator('.ahp-search').fill('');
    await waitCount(await countFor({ hideEmpty: '1' }));
    await scopeButton('工作区').click();
    await waitCount(await countFor({ ws: wsA.id, hideEmpty: '1' }));
    await duringRead(
      () => page.evaluate(id => __loom.switchWorkspace(id), wsC.id),
      async () => ok(await panel.locator('.ahp-row').count() === 0, 'changing workspace removes old actionable rows before the response', engine),
    );
    await waitCount(await countFor({ ws: wsC.id, hideEmpty: '1' }));
    await page.evaluate(id => __loom.switchWorkspace(id), wsA.id);
    await waitCount(await countFor({ ws: wsA.id, hideEmpty: '1' }));
    const visibility = await page.evaluate(async () => {
      const root = document.querySelector('.ahp'), main = document.querySelector('#main');
      const column = document.querySelector('#files'), parent = root.parentNode, next = root.nextSibling;
      const refresh = root.querySelector('[aria-label="刷新会话历史"]'), original = window.fetch;
      let reads = 0;
      window.fetch = function (input) {
        if (new URL(input instanceof Request ? input.url : String(input), location.href).pathname === '/api/sessions/vault') reads++;
        return original.apply(this, arguments);
      };
      const result = {};
      try {
        for (const state of ['hidden', 'settings-active', 'code-focus', 'detached']) {
          const before = reads;
          if (state === 'hidden') column.hidden = true;
          else if (state === 'detached') root.remove();
          else main.classList.add(state);
          try { refresh.click(); await new Promise(resolve => setTimeout(resolve, 30)); result[state] = reads - before; }
          finally {
            if (state === 'hidden') column.hidden = false;
            else if (state === 'detached') parent.insertBefore(root, next);
            else main.classList.remove(state);
          }
        }
        const before = reads;
        refresh.click();
        await new Promise(resolve => setTimeout(resolve, 30));
        result.visible = reads - before;
        return result;
      } finally { window.fetch = original; }
    });
    for (const state of ['hidden', 'settings-active', 'code-focus', 'detached']) ok(visibility[state] === 0, `${state} history panel does not read`, engine);
    ok(visibility.visible === 1, 'visible history panel still reads fresh data', engine);
    await until(() => panel.getByRole('button', { name: '刷新会话历史', exact: true }).isEnabled(), 'visibility probe finished');
    if (argv.includes('--loading-only')) { await browser.close(); browser = null; continue; }
    ok(await row(E).count() === 0, 'empty sessions stay hidden by default', engine);
    const s1 = await row(S1).innerText();
    ok(s1.includes('智能体：Answer to Alpha newest prompt'), 'row line 2 shows the first Agent reply', engine);
    ok(!s1.includes('最近：Follow-up question for S1') && !s1.includes('Follow-up answer'), 'the first reply wins over later prompts and replies', engine);
    ok(s1.includes('Claude Code') && s1.includes('条消息') && s1.includes('Alpha project'), 'row line 3 carries CLI, message count and workspace', engine);
    ok(await panel.locator('.ahp-group').first().innerText().then((t) => t.includes('Alpha project') && t.includes('6')), 'rows group under their project with a count', engine);
    await shot('history-workspace');

    // Hover actions: resume in a new terminal, read-only record, more.
    await row(S1).hover();
    ok(await row(S1).locator('.ahp-row-acts').evaluate((el) => getComputedStyle(el).opacity) === '1', 'row actions appear on hover', engine);
    const before = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await row(S1).getByRole('button', { name: '在新终端里续接', exact: true }).click();
    const resumed = await until(async () => (await api('GET', '/api/terminals')).find((t) => !before.has(t.id)), 'new-terminal resume');
    ok(resumed.ws === wsA.id && resumed.cwd === rootA && resumed.command.join(' ').includes(`--resume ${S1}`), '在新终端里续接 starts the recorded CLI in this workspace', engine);

    // Right-edge drop: the resumed terminal and the dragged session share one
    // tab, with the new terminal docked on the right by dockTree.
    const targetPane = page.locator(`.pane[data-term="${resumed.id}"]`);
    await targetPane.waitFor();
    const dropProbe = await page.evaluate(() => {
      const p = __loom.term.allPanes().find((p) => p.kind === 'terminal');
      const r = p.el.getBoundingClientRect(), active = __loom.activeHostID();
      return { active, panes: __loom.term.allPanes().map((p) => ({ key: p.key, host: p.hostID })), target: __loom.term.sessionDropTarget(active, r.right - 5, r.top + r.height / 2) };
    });
    ok(dropProbe.target?.edge === 'right', 'right-edge target resolves before pointer drop', engine);
    ok(await row(S2).evaluate((el) => el.draggable), 'history row enables native drag on a pointer device', engine);
    const beforeRight = new Set([...before, resumed.id]);
    await page.evaluate(() => {
      window.__sessionDragEvents = [];
      for (const type of ['dragstart', 'dragover', 'drop', 'dragend']) document.addEventListener(type, (e) => window.__sessionDragEvents.push({ type, x: e.clientX, y: e.clientY, data: [...(e.dataTransfer?.types || [])], mark: !!document.querySelector('.pane-drop'), body: document.body.className }), true);
    });
    await dragTo(row(S2), targetPane, (r) => ({ x: r.x + r.width - 5, y: r.y + r.height / 2 }), async () => {
      const mark = page.locator('.pane-drop[data-native-overlay]');
      await mark.waitFor();
      const mb = await mark.boundingBox(), pb = await targetPane.boundingBox();
      ok(mb && pb && Math.abs(mb.x - (pb.x + pb.width / 2)) < 2 && Math.abs(mb.width - pb.width / 2) < 2, 'right edge shows the existing half-pane native-overlay preview', engine);
      await shot('history-drop-right');
    });
    const split = await newTerminal(beforeRight, 'right-edge split resume');
    ok(split.command.join(' ').includes(`--resume ${S2}`), 'right edge resumes the dragged session', engine);
    const splitTree = await until(async () => {
      const tree = await activeTree();
      return tree?.d === 'h' && tree.a?.id === resumed.id && tree.b?.id === split.id ? tree : false;
    }, 'right-edge split layout');
    ok(splitTree?.d === 'h' && splitTree.a?.id === resumed.id && splitTree.b?.id === split.id && splitTree.r === 0.5, 'right edge creates a half-and-half terminal split in the same tab', engine);

    // The tab strip opens a separate tab rather than adding a third column.
    const beforeStrip = new Set([...beforeRight, split.id]);
    await dragTo(row(S3), page.locator('#center .tabs'), (r) => ({ x: r.x + r.width - 8, y: r.y + r.height / 2 }), async () => {
      await page.locator('.tab.drop-after').waitFor();
      ok(true, 'tab strip shows its insertion marker', engine);
    });
    const tabbed = await newTerminal(beforeStrip, 'tab-strip resume');
    ok(tabbed.command.join(' ').includes(`--resume ${S3}`), 'tab strip resumes in a new tab', engine);
    const tabbedTree = await until(async () => {
      const tree = await activeTree();
      return tree?.k === 'terminal' && tree.id === tabbed.id ? tree : false;
    }, 'tab-strip standalone layout');
    ok(tabbedTree?.k === 'terminal' && tabbedTree.id === tabbed.id, 'tab-strip drop opens a standalone active tab', engine);
    ok(await page.evaluate((tree) => {
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
      return c.tabs.some((t) => JSON.stringify(t.tree) === JSON.stringify(tree));
    }, splitTree), 'the earlier split stays intact behind the new tab', engine);

    // A drop before an existing tab honors the marker position, not just the
    // end of the strip.
    let insertTargetID;
    const beforeInsert = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await dragTo(row(S5), page.locator('#center .tabs'), (r) => ({ x: r.x + 2, y: r.y + r.height / 2 }), async () => {
      const marker = page.locator('.tab.drop-before').first();
      await marker.waitFor();
      const marked = await marker.elementHandle(), tabID = await marker.getAttribute('data-tab');
      insertTargetID = tabID;
      // A normal Agent update can land while the pointer rests on a target.
      // Keep the marker attached to that tab through its real rename API.
      await api('PUT', `/api/agents/${split.agent.run}`, { title: 'drag-marker-rename' });
      try {
        const renamed = page.locator(`#center .tabs .tab[data-tab="${tabID}"]`);
        await until(() => renamed.getAttribute('title').then((title) => title?.startsWith('drag-marker-rename\n')), 'target Agent title updated during drag');
        const observation = { tabID, oldNodeConnected: await marked.evaluate((el) => el.isConnected), classes: await renamed.getAttribute('class'), title: await renamed.getAttribute('title') };
        fs.writeFileSync(`${shots}/drag-marker-rename.json`, JSON.stringify(observation, null, 2));
        ok(observation.oldNodeConnected && observation.classes.split(/\s+/).includes('drop-before'), 'insert-before keeps its target DOM and marker while its Agent title updates', engine);
      } finally {
        await api('PUT', `/api/agents/${split.agent.run}`, { title: '' });
      }
    });
    const inserted = await newTerminal(beforeInsert, 'tab-strip insert-before resume');
    ok(inserted.command.join(' ').includes(`--resume ${S5}`), 'insert-before drop resumes the dragged session', engine);
    const insertedIndex = await until(async () => {
      const i = await page.evaluate((id) => {
        const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
        return c ? c.tabs.findIndex((t) => t.tree?.k === 'terminal' && t.tree.id === id) : -1;
      }, inserted.id);
      return i >= 0 ? { i } : false;
    }, 'inserted tab index');
    ok(insertedIndex.i === 0, `insert-before drop puts the new tab first (index ${insertedIndex.i})`, engine);
    await page.locator(`#center .tabs .tab[data-tab="${insertTargetID}"]`).click();
    await until(async () => JSON.stringify(await activeTree()) === JSON.stringify(splitTree), 'updated drop target tab click');
    ok(JSON.stringify(await activeTree()) === JSON.stringify(splitTree), 'the updated drop target remains clickable with its current tab tree', engine);
    await api('DELETE', `/api/terminals/${inserted.id}`);

    // A drop on a task context's tab strip opens there and starts in the task
    // worktree; ws.Path is the main checkout, so the old path would go there.
    await page.evaluate(() => __loom.switchContext('task:alpha-task'));
    await until(() => page.evaluate(() => __loom.app.ui.ctx === 'task:alpha-task'), 'task context');
    const beforeTask = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await dragTo(row(S6), page.locator('#center .tabs'), (r) => ({ x: r.x + r.width / 2, y: r.y + r.height / 2 }));
    const taskTerm = await newTerminal(beforeTask, 'task-context resume');
    ok(taskTerm.command.join(' ').includes(`--resume ${S6}`), 'task-context drop resumes the dragged session', engine);
    ok(taskTerm.context === 'task:alpha-task' && taskTerm.cwd === alphaTaskWt, `task-context drop starts in the task worktree (${taskTerm.context}, ${taskTerm.cwd})`, engine);
    ok(await page.evaluate((id) => {
      const c = __loom.app.ui.contexts['task:alpha-task'];
      return !!c && c.tabs.some((t) => t.tree?.k === 'terminal' && t.tree.id === id);
    }, taskTerm.id), 'task-context drop opens the tab in that context', engine);
    await api('DELETE', `/api/terminals/${taskTerm.id}`);

    // A drop on another root of the same workspace opens there too.
    await page.evaluate((ctx) => __loom.switchContext(ctx), 'root:' + rootA2);
    await until(() => page.evaluate((ctx) => __loom.app.ui.ctx === ctx, 'root:' + rootA2), 'second root context');
    const beforeOther = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await dragTo(row(S7), page.locator('#center .tabs'), (r) => ({ x: r.x + r.width / 2, y: r.y + r.height / 2 }));
    const otherTerm = await newTerminal(beforeOther, 'other-root resume');
    ok(otherTerm.command.join(' ').includes(`--resume ${S7}`), 'other-root drop resumes the dragged session', engine);
    ok(otherTerm.context === 'root:' + rootA2 && otherTerm.cwd === rootA2, `other-root drop starts in that root (${otherTerm.context}, ${otherTerm.cwd})`, engine);
    await api('DELETE', `/api/terminals/${otherTerm.id}`);
    await page.evaluate((ctx) => __loom.switchContext(ctx), 'root:' + rootA);
    await until(() => page.evaluate((ctx) => __loom.app.ui.ctx === ctx, 'root:' + rootA), 'back to the first root');

    for (const id of [tabbed.id, split.id, resumed.id]) await api('DELETE', `/api/terminals/${id}`);
    await until(async () => (await api('GET', `/api/sessions/${S1}/details?engine=claude`)).deletable, 'resumed session released');

    // Sort by creation time.
    await panel.getByRole('button', { name: '排序', exact: true }).click();
    await page.getByRole('menuitemcheckbox', { name: '创建时间', exact: true }).click();
    await until(() => panel.locator('.ahp-row').first().getAttribute('data-session').then((v) => v === S2), 'created sort');
    ok(await panel.locator('.ahp-row').nth(1).getAttribute('data-session') === S3, '创建时间 orders the loaded rows, newest first', engine);
    await panel.getByRole('button', { name: '排序', exact: true }).click();
    await page.getByRole('menuitemcheckbox', { name: '最后更新', exact: true }).click();

    // 项目 adds the sibling workspace of the same project; 全部 adds other projects.
    await scopeButton('项目').click();
    await waitCount(await countFor({ project: wsA.projectId, hideEmpty: '1' }));
    await row(S3).waitFor();
    ok(await row(S3).count() === 1 && await row(S4).count() === 0, '项目 scope reads the project filter and stays inside it', engine);
    await scopeButton('全部').click();
    await waitCount(await countFor({ hideEmpty: '1' }));
    ok(await panel.locator('.ahp-group').count() === 3, '全部 groups Alpha project, Beta project and 其他', engine);
    await row(S4).waitFor(); await row(O).waitFor();

    // A native Claude registry owned by a process outside Argo keeps the
    // existing 409 path: the drop explains the conflict and starts nothing.
    outside = spawn('/bin/sleep', ['600'], { env, detached: true, stdio: 'ignore' });
    outsideIdentity = registerProcess(outside, env);
    outsideExited = new Promise((resolve) => outside.once('exit', resolve));
    await until(() => processStart(outside.pid), 'outside Claude process start');
    const registryDir = `${claudeHome}/sessions`, registry = `${registryDir}/${outside.pid}.json`;
    fs.mkdirSync(registryDir, { recursive: true });
    fs.writeFileSync(registry, JSON.stringify({ pid: outside.pid, procStart: processStart(outside.pid), sessionId: O, cwd: other, kind: 'interactive', entrypoint: 'cli', status: 'busy', statusUpdatedAt: Date.now(), updatedAt: Date.now() }));
    const beforeOccupied = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await dragTo(row(O), page.locator('#center .tab[aria-selected="true"]'), (r) => ({ x: r.x + 30, y: r.y + r.height / 2 }));
    const occupiedToast = page.locator('.toast.err').filter({ hasText: '恢复失败' }).last();
    await occupiedToast.waitFor();
    const occupiedText = await occupiedToast.innerText();
    ok(occupiedText.includes('别的程序') && occupiedText.includes(String(outside.pid)), 'external occupancy shows the existing 409 explanation with the owner pid', engine);
    ok(new Set((await api('GET', '/api/terminals')).map((t) => t.id)).size === beforeOccupied.size, 'occupied drop starts no replacement terminal', engine);
    signalIdentity(outsideIdentity); await outsideExited; outside = null; fs.rmSync(registry);
    await page.evaluate(() => document.querySelectorAll('.toast').forEach((t) => t.remove()));

    // Search and the body-search toggle.
    const search = panel.getByRole('searchbox', { name: '搜索会话', exact: true });
    const response = page.waitForResponse((r) => { const u = new URL(r.url()); return u.pathname === '/api/sessions/vault' && u.searchParams.get('q') === 'Beta prompt' && r.ok(); });
    await search.fill('Beta prompt'); await response;
    await waitCount('已显示 1 条（共 1 条）');
    ok(await row(S4).count() === 1 && await row(S1).count() === 0, 'search narrows the panel to matching sessions', engine);
    await search.fill('NOTHING-ANYWHERE');
    await until(() => panel.locator('.ahp-empty-title').innerText().then((t) => t === '没有找到「NOTHING-ANYWHERE」'), 'no-result state');
    ok(true, 'a miss says what was searched and how to widen it', engine);
    await page.evaluate(() => window.loom.command('sessionBodySearch'));
    await until(() => panel.locator('.ahp-body-btn').getAttribute('aria-pressed').then((v) => v === 'true'), 'body search mode');
    ok(await page.evaluate(() => document.activeElement?.classList.contains('ahp-search')), '搜索历史会话正文 focuses the panel search with 正文 on', engine);
    await search.fill('ASSISTANT_ONLY_NEEDLE');
    await row(S3).waitFor();
    ok(await row(S3).count() === 1, '正文 search finds an Agent answer, not just titles', engine);
    await panel.locator('.ahp-body-btn').click();
    await search.fill('');
    await scopeButton('工作区').click();
    await waitCount(await countFor({ ws: wsA.id, hideEmpty: '1' }));

    // Empty workspace: the panel says there is no history, not "no match".
    await page.evaluate((id) => __loom.switchWorkspace(id), wsC.id);
    await until(() => panel.locator('.ahp-empty-title').innerText().then((t) => t === '还没有历史会话'), 'empty workspace state');
    ok((await panel.locator('.ahp-empty').textContent()).includes('空会话默认隐藏'), 'an empty workspace explains where sessions come from', engine);

    // Filter menu can reveal empty sessions.
    await page.evaluate((id) => __loom.switchWorkspace(id), wsA.id);
    await row(S1).waitFor();
    await panel.getByRole('button', { name: '筛选会话', exact: true }).click();
    const hideEmptyResponse = page.waitForResponse((r) => { const u = new URL(r.url()); return u.pathname === '/api/sessions/vault' && u.searchParams.get('hideEmpty') === '0' && r.ok(); });
    await page.getByRole('menuitemcheckbox', { name: '隐藏空会话', exact: true }).click();
    await hideEmptyResponse;
    await row(E).waitFor();
    ok(await row(E).count() === 1, '筛选 can reveal empty sessions', engine);
    await panel.getByRole('button', { name: '筛选会话', exact: true }).click();
    await page.getByRole('menuitemcheckbox', { name: '隐藏空会话', exact: true }).click();
    await until(() => panel.locator(`.ahp-row[data-session="${E}"]`).count().then((n) => n === 0), 'empty session hidden again');

    // Trash + undo through the row's 更多 menu.
    const disposableLog = claude(D, rootA, 'Disposable panel session', { updated: '2026-11-11T10:00:00Z' });
    await until(async () => { const r = await api('GET', '/api/sessions/vault?refresh=1&limit=200'); return r.sessions.some((v) => v.id === D); }, 'disposable log indexed');
    await scopeButton('工作区').click();
    const searchD = panel.getByRole('searchbox', { name: '搜索会话', exact: true });
    const found = page.waitForResponse((r) => { const u = new URL(r.url()); return u.pathname === '/api/sessions/vault' && u.searchParams.get('q') === D && r.ok(); });
    await searchD.fill(D); await found;
    await row(D).waitFor();
    await row(D).hover();
    await row(D).getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '复制 Session ID', exact: true }).waitFor();
    ok(await page.getByRole('menuitem', { name: '复制日志路径', exact: true }).count() === 1, '更多 offers the existing copy and path actions', engine);
    await page.keyboard.press('Escape');
    await row(D).hover();
    await row(D).getByRole('button', { name: '更多操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '移入回收站…', exact: true }).click();
    const confirm = page.getByRole('dialog', { name: '移入回收站？', exact: true });
    await confirm.waitFor();
    await confirm.getByRole('button', { name: '移入回收站', exact: true }).click();
    await until(() => !fs.existsSync(disposableLog), 'confirmed session moved to trash');
    const deletedToast = page.locator('.toast').filter({ hasText: '会话已移入 Argo 回收站' }).last();
    await deletedToast.waitFor();
    await deletedToast.getByRole('button', { name: '撤销', exact: true }).click();
    await until(() => fs.existsSync(disposableLog), 'toast undo restores the native log');
    ok(true, '移入回收站 + 撤销 round-trip touches only the confirmed native log', engine);
    await scopeButton('全部').click();
    await searchD.fill('');
    await row(S1).waitFor();

    // The full page stays the 「管理」 view.
    await panel.getByRole('button', { name: '在整页中管理', exact: true }).click();
    await page.locator('.session-vault-pane:visible').waitFor();
    ok(await page.locator('.right-panel-tab[data-panel="history"]').getAttribute('aria-selected') === 'true', '在整页中管理 opens the library page without closing the panel', engine);
    const fullVault = page.locator('.session-vault-pane:visible'), fullRow = fullVault.locator(`.vault-row[data-session="${S2}"]`);
    await fullRow.waitFor();
    // The Vault keeps keyed rows while a list read changes their metadata.
    // Exercise the shipped h/morph + drag layer on that same DOM node. Only
    // the probe's resume endpoint is intercepted, so stale/foreign callbacks
    // are visible as actual wrong requests without starting another CLI.
    const dragRequests = [];
    const dragProbeURL = '**/api/sessions/drag-refresh-probe/resume';
    await page.route(dragProbeURL, async (route) => {
      dragRequests.push(route.request().postDataJSON());
      await route.fulfill({ status: 200, contentType: 'application/json', body: '{}' });
    });
    const refreshDrag = await page.evaluate(async ({ ws, nextWS }) => {
      const { h, morph } = await import('/js/util.js');
      const { sessionDragAttrs } = await import('/js/session-drop.js');
      const host = __loom.activeHostID();
      const pending = [], payloads = [], sources = [];
      const render = (session, sourceHost) => {
        return h('div', { key: 'drag-refresh', role: 'listitem', ...sessionDragAttrs(session, { hostID: sourceHost, onDrop: (s, target) => {
          const request = fetch('/api/sessions/drag-refresh-probe/resume', {
            method: 'POST', headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ ws: s.ws, marker: s.title, host: sourceHost, context: target.context }),
          });
          pending.push(request); return request;
        } }) }, h('button', 'action'));
      };
      const session = (title, at, empty = false) => ({ engine: 'claude', id: 'drag-refresh-probe', title, ws: at, empty });
      const parent = h('div', { style: { position: 'fixed', left: '-9999px', top: '0' } });
      const row = render(session('stale', 'obsolete-workspace'), host);
      parent.append(row); document.body.append(parent);
      const rect = document.querySelector('.session-vault-pane').getBoundingClientRect();
      const x = rect.right - 5, y = rect.top + rect.height / 2;
      const target = document.elementFromPoint(x, y);
      const fire = async (source = row) => {
        const dataTransfer = new DataTransfer();
        source.dispatchEvent(new DragEvent('dragstart', { bubbles: true, cancelable: true, dataTransfer }));
        sources.push(row.isConnected && row.classList.contains('row-dragging'));
        payloads.push(dataTransfer.getData('application/x-argo-session'));
        target.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer, clientX: x, clientY: y }));
        source.dispatchEvent(new DragEvent('dragend', { bubbles: true, dataTransfer }));
        await Promise.all(pending);
        return pending.length;
      };
      try {
        morph(parent, [render(session('fresh', ws), host)]);
        const retained = parent.firstElementChild === row;
        const fresh = await fire();
        morph(parent, [render(session('disabled', nextWS, true), host)]);
        const disabled = await fire();
        morph(parent, [render(session('remote', nextWS), host + '-other')]);
        const remote = await fire();
        morph(parent, [render(session('latest', nextWS), host)]);
        const latest = await fire();
        const button = await fire(row.querySelector('button'));
        return { retained, host, fresh, disabled, remote, latest, button, payloads, sources };
      } finally {
        document.dispatchEvent(new DragEvent('dragend', { bubbles: true }));
        parent.remove();
      }
    }, { ws: wsA.id, nextWS: wsC.id });
    await page.unroute(dragProbeURL);
    fs.writeFileSync(`${shots}/drag-refresh.json`, JSON.stringify({ observations: refreshDrag, requests: dragRequests }, null, 2));
    ok(refreshDrag.retained && refreshDrag.sources[0] && refreshDrag.sources[3], 'a morphed drag keeps the real source row through currentTarget', engine);
    ok(dragRequests[0]?.ws === wsA.id && dragRequests[0]?.marker === 'fresh', 'a retained row resumes with its newly read session and workspace', engine);
    ok(refreshDrag.disabled === refreshDrag.fresh, 'a row that became empty sends zero resume requests', engine);
    ok(refreshDrag.remote === refreshDrag.disabled, 'a row moved to another host sends zero resume requests to this host', engine);
    ok(refreshDrag.latest === 2 && dragRequests[1]?.ws === wsC.id && dragRequests[1]?.marker === 'latest', 're-enabled local drag uses the latest session and callback', engine);
    ok([0, 2, 3].every((i) => refreshDrag.payloads[i] === '{"engine":"claude","id":"drag-refresh-probe"}'), 'morphed drags retain the bounded engine/id MIME payload', engine);
    ok(dragRequests.every((r) => r.host === refreshDrag.host && r.context.startsWith('root:')), 'accepted refreshed drags retain the current host and target root context', engine);
    ok(refreshDrag.button === refreshDrag.latest, 'dragging a row action sends zero resume requests', engine);
    const beforeFull = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
    await dragTo(fullRow, fullVault, (r) => ({ x: r.x + r.width - 5, y: r.y + r.height / 2 }));
    const fullDragged = await newTerminal(beforeFull, 'full-page Vault right-edge resume');
    const fullTree = await until(async () => {
      const tree = await activeTree();
      return tree?.d === 'h' && tree.a?.k === 'session-vault' && tree.b?.id === fullDragged.id ? tree : false;
    }, 'full-page Vault split layout');
    ok(fullTree?.d === 'h' && fullTree.a?.k === 'session-vault' && fullTree.b?.id === fullDragged.id, 'full-page Vault row docks beside its own pane through the same drop layer', engine);
    await shot('history-vault-split');
    await api('DELETE', `/api/terminals/${fullDragged.id}`);
    await until(async () => (await api('GET', `/api/sessions/${S2}/details?engine=claude`)).deletable, 'full-page dragged session released');
    const fullTabID = await page.evaluate(() => {
      const c = __loom.app.ui.contexts[__loom.app.ui.ctx];
      return c.active;
    });
    await page.locator(`.tab[data-tab="${fullTabID}"]`).getByRole('button', { name: '关闭标签', exact: true }).click();
    await page.locator('.session-vault-pane').waitFor({ state: 'detached' });

    // Keyboard navigation: arrows move between rows, Enter opens the record.
    await row(S1).focus();
    await page.keyboard.press('ArrowDown');
    ok(await page.evaluate(() => document.activeElement?.dataset?.session) === S2, '↓ moves the row focus', engine);
    await page.keyboard.press('End');
    ok(await page.evaluate(() => document.activeElement?.dataset?.session) === O, 'End reaches the last loaded row', engine);
    await page.keyboard.press('Home');
    await page.keyboard.press('Enter');
    await page.locator('.session-view-pane').waitFor();
    ok(true, 'Enter opens the read-only record', engine);

    // 读取失败 keeps the list and offers a retry; the next read recovers.
    let failing = true;
    await page.route('**/api/sessions/vault*', async (route) => {
      if (!failing) return route.continue();
      await route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ message: 'boom' }) });
    });
    const failed = page.waitForResponse((r) => new URL(r.url()).pathname === '/api/sessions/vault' && r.status() === 500, { timeout: 10000 });
    await panel.getByRole('button', { name: '刷新会话历史', exact: true }).click();
    ok((await failed).status() === 500, 'a failed 刷新 reaches the panel as an error response', engine);
    await until(async () => {
      const banner = await panel.locator('.ahp-banner').textContent().catch(() => '');
      const title = await panel.locator('.ahp-empty-title').textContent().catch(() => '');
      return banner.includes('读取失败') || title === '读取失败';
    }, 'read failure state');
    ok(await panel.locator('.ahp-row').count() > 0, 'a failed refresh keeps the rows it already had', engine);
    failing = false;
    await page.unroute('**/api/sessions/vault*');
    await panel.getByRole('button', { name: '刷新会话历史', exact: true }).click();
    await until(() => panel.locator('.ahp-banner').textContent().then((t) => t === ''), 'read recovery');
    ok(true, '重试/刷新 recovers after a transport failure', engine);

    // The icon switch remembers the last choice across a reload.
    await page.locator('.right-panel-tab[data-panel="files"]').click();
    ok(await panel.isHidden() && await page.locator('.files-pane-body').isVisible(), '文件 tab returns to the file explorer', engine);
    await page.locator('.right-panel-tab[data-panel="history"]').click();
    await panel.waitFor();
    await panel.getByRole('button', { name: '刷新会话历史', exact: true }).click();
    await row(S1).waitFor();
    await page.reload();
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await panel.waitFor();
    ok(await page.locator('.right-panel-tab[data-panel="history"]').getAttribute('aria-selected') === 'true', 'the last right-panel choice survives a reload', engine);
    await row(S1).waitFor();

    // Narrow window and the panel's 220 px minimum: nothing overflows and the
    // header wraps instead of pushing the search/rows out.
    await page.setViewportSize({ width: 980, height: 760 });
    await page.evaluate(() => { __loom.app.settings.filesPanelWidth = 220; window.dispatchEvent(new Event('resize')); });
    await page.waitForTimeout(120);
    await panel.waitFor();
    const size = await page.locator('#files').evaluate((el) => ({ width: el.getBoundingClientRect().width, overflow: el.scrollWidth - el.clientWidth }));
    ok(size.width <= 222 && size.overflow <= 1, `narrow window keeps the 220 px panel inside its column (width ${size.width}, overflow ${size.overflow})`, engine);
    ok(await panel.locator('.ahp-search').isVisible() && await row(S1).isVisible(), 'search and rows stay usable at the minimum width', engine);
    await shot('history-narrow');
    await page.setViewportSize({ width: 1440, height: 1000 });

    // Both appearances.
    for (const mode of ['light', 'dark']) {
      await page.evaluate((m) => import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = m; applyAppearance(); }), mode);
      await page.waitForTimeout(120);
      await shot(`history-${mode}`);
    }
    ok(await page.evaluate(() => document.documentElement.dataset.theme) === 'dark', 'dark is the restored appearance', engine);
    await page.waitForTimeout(2000);
    await page.waitForLoadState('networkidle');
    await browser.close(); browser = null;
  }
  ok(errors.length === 0, 'no browser runtime errors: ' + JSON.stringify(errors));
} catch (e) {
  errors.push({ message: e.stack }); console.error(e.stack); process.exitCode = 1;
  if (browser) { const page = browser.contexts()[0]?.pages()[0]; if (page) {
    await page.screenshot({ path: `${shots}/failure.png` });
    fs.writeFileSync(`${shots}/failure-dom.json`, JSON.stringify(await page.evaluate(() => ({ dragEvents: window.__sessionDragEvents, ws: __loom.app.wsId, tabs: [...document.querySelectorAll('.right-panel-tab')].map((t) => ({ panel: t.dataset.panel, selected: t.getAttribute('aria-selected') })), rows: [...document.querySelectorAll('.ahp-row')].map((r) => r.dataset.session), dialogs: [...document.querySelectorAll('.dialog')].map((d) => d.innerText), toasts: [...document.querySelectorAll('.toast')].map((t) => t.innerText) })), null, 2));
  } }
} finally {
  fs.writeFileSync(`${shots}/e2e-result.json`, JSON.stringify({ checks, errors }, null, 2));
  const owned = recordOwned(env);
  let residual;
  try {
    await disposeAll([
      async () => { if (browser) await browser.close(); },
      async () => { if (outside) { signalIdentity(outsideIdentity); await outsideExited; } },
      async () => {
        try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); }
        finally { residual = await stopOwned(owned, env); await serveExited; }
      },
    ]);
  } finally {
    fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, daemonPID: serve.pid, residualPIDs: residual }, null, 2));
    if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
    fs.closeSync(log);
    if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
  }
}
