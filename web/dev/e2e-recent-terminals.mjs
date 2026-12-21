#!/usr/bin/env node
// MOCK: isolated Node mock and browser per engine; no daemon or agent CLI.
// node web/dev/e2e-recent-terminals.mjs --engine chromium|webkit [--shots DIR]
// Without --engine, runs the same focused scenario on both engines.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { chromePath, opt } from './e2e-args.mjs';
import { ownedTempDir, trackTestEnv, registerProcess, registerDisposer, finishResources } from './test-resources.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2), engineArg = opt(argv, '--engine');
const engines = engineArg ? [engineArg] : ['chromium', 'webkit'];
if (engines.some((e) => !['chromium', 'webkit'].includes(e))) throw new Error('--engine must be chromium or webkit');
const shots = path.resolve(opt(argv, '--shots', '/tmp/argo-recent-terminals-e2e'));
fs.mkdirSync(shots, { recursive: true });
const pwFile = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
const mod = await import(pathToFileURL(pwFile).href), pw = mod.default || mod;
const J = JSON.stringify, reports = [];

async function mockFor(engine) {
  const home = ownedTempDir(`loom-recent-${engine}-`), roots = seed(home);
  const env = { ...process.env, HOME: home, XDG_STATE_HOME: path.join(home, 'state'),
    XDG_CONFIG_HOME: path.join(home, 'config'), XDG_CACHE_HOME: path.join(home, 'cache'), XDG_DATA_HOME: path.join(home, 'data') };
  trackTestEnv(env, { root: home });
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  registerProcess(proc, env);
  const stop = registerDisposer(async () => {
    if (proc.exitCode !== null || proc.signalCode !== null) return;
    const ended = new Promise((resolve) => proc.once('exit', resolve));
    proc.kill('SIGTERM'); await ended;
  });
  let output = '', errors = '';
  const info = await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('private mock did not start')), 15000);
    proc.stdout.on('data', (d) => { output += d; const m = output.match(/LOOM_MOCK (.*)/); if (m) { clearTimeout(timer); resolve(JSON.parse(m[1])); } });
    proc.stderr.on('data', (d) => { errors += d; });
    proc.once('exit', (code) => { clearTimeout(timer); reject(new Error(`private mock exited ${code}: ${errors}`)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const api = async (method, route, body) => {
    const res = await fetch(base + route, { method, headers: { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : J(body), signal: AbortSignal.timeout(10000) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${route}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  return { roots, info, base, api, stop };
}

async function run(engine) {
  const report = { engine, kind: 'MOCK', checks: [], errors: [], screenshot: path.join(shots, `${engine}-empty-picker.png`) };
  reports.push(report);
  let mock, browser;
  try {
    mock = await mockFor(engine);
    const { roots, api, info, base } = mock;
    const { project, workspace: first } = await api('POST', '/api/projects', { name: 'Recent picker', path: roots.container });
    for (const root of [roots.api, roots.web, roots.tools]) await api('POST', `/api/projects/${project.id}/roots`, { path: root });
    const ws1 = await api('PUT', `/api/workspaces/${first.id}`, { focus: [roots.api, roots.web, roots.tools] });
    const ws2 = await api('POST', '/api/workspaces', { name: 'Other workspace', projectId: project.id });
    await api('PUT', `/api/workspaces/${ws2.id}`, { focus: [roots.tools] });
    const apiCtx = 'root:' + roots.api, webCtx = 'root:' + roots.web, toolsCtx = 'root:' + roots.tools;
    const shell = (title, ws = ws1.id, cwd = roots.api, context = apiCtx) => api('POST', '/api/terminals', { ws, cwd, context, title, cols: 100, rows: 30 });
    const ordinary = [];
    for (let n = 1; n <= 4; n++) ordinary.push(await shell('Recent shell ' + n));
    const current = await shell('Current terminal');
    const cross = await shell('Cross workspace terminal', ws2.id, roots.tools, toolsCtx);
    const manual = await shell('Manual Codex');
    await api('POST', `/__mock/terminals/${manual.id}/foreground`, { process: 'codex', title: 'Manual Codex', state: 'waiting', stateText: '等你回答' });
    const managed = await api('POST', '/api/agents', { ws: ws1.id, cwd: roots.web, context: webCtx, profile: 'claude' });
    await api('POST', `/__mock/agents/${managed.agent.run}/state`, { state: 'waiting' });

    browser = await pw[engine].launch(engine === 'chromium'
      ? { executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'] }
      : { headless: true });
    const closeBrowser = registerDisposer(() => browser.close());
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, deviceScaleFactor: 1 });
    await context.addInitScript(() => { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel' }); });
    const page = await context.newPage();
    page.on('pageerror', (e) => report.errors.push(e.message));
    page.on('console', (m) => {
      if (omitCross && m.location().url === base + '/api/terminals/' + cross.id && /\b404\b/.test(m.text())) return;
      if (m.type() === 'error' || m.type() === 'assert') report.errors.push(m.text());
    });
    let creates = 0, omitCross = false;
    page.on('request', (r) => { if (r.method() === 'POST' && ['/api/terminals', '/api/agents'].includes(new URL(r.url()).pathname)) creates++; });
    // A terminal created after the list can still be opened by ID. Model a
    // real close by also retiring that ID on the target host.
    await page.route('**/api/terminals/' + cross.id, route =>
      omitCross && route.request().method() === 'GET'
        ? route.fulfill({ status: 404, json: { error: '终端已关闭' } })
        : route.continue());
    await page.route('**/api/terminals?*', async (route) => {
      const url = new URL(route.request().url());
      if (!omitCross || url.pathname !== '/api/terminals' || route.request().method() !== 'GET' || url.searchParams.get('ws') !== ws2.id) return route.continue();
      const list = await api('GET', url.pathname + url.search);
      await route.fulfill({ status: 200, json: list.filter((t) => t.id !== cross.id) });
    });
    const ev = (source) => page.evaluate(source);
    const until = async (source, label, timeout = 12000) => {
      let last;
      const end = Date.now() + timeout;
      while (Date.now() < end) {
        last = await ev(source);
        if (last) return last;
        await page.waitForTimeout(40);
      }
      throw new Error(`timed out: ${label}; ${J(last)}`);
    };
    const check = async (name, fn) => { await fn(); report.checks.push(name); console.log(`${engine}: PASS ${name}`); };
    const open = async () => {
      await ev(`window.loom.command('switchContext')`);
      await until(`!!document.querySelector('.palette input')`, 'picker opens');
    };
    const close = async () => { await page.keyboard.press('Escape'); await until(`!document.querySelector('.palette')`, 'picker closes'); };
    const recentRows = () => ev(`(() => {
      let group = ''; const out = [];
      for (const li of document.querySelectorAll('.palette li')) {
        if (li.classList.contains('p-group')) group = li.textContent;
        else if (group === '最近终端与 Agent' && li.getAttribute('role') === 'option') out.push({ id: li.id, title: li.querySelector('.base')?.textContent, label: li.getAttribute('aria-label'), text: li.textContent });
      }
      return out;
    })()`);
    const focus = async (term) => {
      assert.equal(await ev(`__loom.term.focusTerminal(${J(term.id)})`), true);
      await until(`document.activeElement?.closest('.pane')?.dataset.term === ${J(term.id)}`, 'terminal focuses ' + term.id);
    };
    const go = async (ws, ctx) => {
      await ev(`__loom.switchWorkspace(${J(ws)}, ${J(ctx)})`);
      await until(`__loom.app.wsId === ${J(ws)} && __loom.app.ui.ctx === ${J(ctx)} && __loom.term.workspaceStatus() === 'ready'`, 'workspace list ready');
    };
    const selectWithKeys = async (row) => {
      const target = Number(row.id.replace('pal-', ''));
      const selected = await ev(`Number(document.querySelector('.palette li[aria-selected="true"]').id.replace('pal-', ''))`);
      const key = selected < target ? 'ArrowDown' : 'ArrowUp';
      for (let n = 0; n < Math.abs(target - selected); n++) await page.keyboard.press(key);
      assert.equal(await ev(`document.querySelector('.palette li[aria-selected="true"] .base')?.textContent`), row.title, 'keyboard selects the intended row');
    };
    const choose = async (title, term, keyboard = false) => {
      const row = (await recentRows()).find((r) => r.title === title);
      assert.ok(row, 'recent row exists: ' + title);
      if (keyboard) {
        await selectWithKeys(row);
        await page.keyboard.press('Enter');
      } else await page.locator('#' + row.id).click();
      await until(`!document.querySelector('.palette') && document.activeElement?.closest('.pane')?.dataset.term === ${J(term.id)}`, 'picked terminal receives keyboard');
    };

    await page.goto(info.url);
    await until(`document.documentElement.dataset.ready === '1' && !!window.__loom`, 'page ready');
    await go(ws1.id, apiCtx);
    await ev(`__loom.sidebar.refreshAgentTerminals()`);
    for (const term of [...ordinary, managed, manual]) await focus(term);
    await go(ws2.id, toolsCtx); await focus(cross);
    await go(ws1.id, apiCtx); await focus(current);

    let initial;
    await check('empty query shows six distinct recent destinations below the default contexts', async () => {
      await open(); initial = await recentRows();
      assert.equal(initial.length, 6);
      assert.equal(new Set(initial.map((r) => r.title)).size, 6);
      assert.ok(initial.some((r) => r.title === 'Manual Codex' && r.label.includes('Agent')));
      assert.equal(initial.filter((r) => r.label.includes('Agent')).length, 2, 'managed and manual appear once each');
      const groups = await ev(`[...document.querySelectorAll('.palette .p-group')].map((n) => n.textContent)`);
      assert.deepEqual(groups.slice(0, 3), ['仓库、任务与分支', '最近终端与 Agent', '仓库、任务与分支']);
      assert.ok(await ev(`document.querySelector('.palette li[aria-selected="true"]')?.querySelector('.base') && !document.querySelector('.palette li[aria-selected="true"]')?.getAttribute('aria-label').includes('，终端')`));
      await page.screenshot({ path: report.screenshot });
    });

    await check('third and fourth recent destinations reopen the existing managed Agent and shell', async () => {
      assert.equal(initial[2].title, (await api('GET', `/api/agents/${managed.agent.run}`)).title || 'Claude Code');
      await choose(initial[2].title, managed);
      assert.equal(await ev(`__loom.app.ui.ctx`), webCtx);
      await open(); await choose(initial[3].title, ordinary[3], true);
      assert.equal(await ev(`__loom.app.ui.ctx`), apiCtx);
    });

    await check('recent destination crosses workspace and returns the requested terminal/context', async () => {
      await open(); await choose('Cross workspace terminal', cross);
      assert.equal(await ev(`__loom.app.wsId`), ws2.id);
      assert.equal(await ev(`__loom.app.ui.ctx`), toolsCtx);
      await go(ws1.id, apiCtx); await focus(current);
    });

    await check('bare picker Enter still returns to the previous context', async () => {
      await ev(`__loom.switchContext(${J(webCtx)}); __loom.switchContext(${J(apiCtx)})`);
      await open(); await page.keyboard.press('Enter');
      await until(`__loom.app.ui.ctx === ${J(webCtx)} && !document.querySelector('.palette')`, 'default previous context');
      await go(ws1.id, apiCtx); await focus(current);
    });

    await check('IME candidate Enter and its WebKit redispatch leave the picker open', async () => {
      await open();
      const before = await ev(`({ ws: __loom.app.wsId, ctx: __loom.app.ui.ctx, terminal: __loom.term.currentTerminalId() })`);
      await ev(`(() => {
        const i = document.querySelector('.palette input');
        i.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
        i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true }));
        i.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
        i.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }));
      })()`);
      assert.equal(await ev(`!!document.querySelector('.palette')`), true);
      assert.deepEqual(await ev(`({ ws: __loom.app.wsId, ctx: __loom.app.ui.ctx, terminal: __loom.term.currentTerminalId() })`), before);
      await close();
    });

    await check('open recent rows update renamed titles and Agent state without losing selection', async () => {
      await ev(`(() => {
        window.__recentSelectionTrace = [];
        window.__recentSelectionWatch = (e) => {
          const sample = { at: performance.now(), event: e.type, key: e.key, x: e.clientX, y: e.clientY, dx: e.movementX, dy: e.movementY, trusted: e.isTrusted,
            target: e.target.closest?.('li[role=option]')?.querySelector('.base')?.textContent };
          sample.selectedBefore = document.querySelector('.palette li[aria-selected="true"] .base')?.textContent;
          window.__recentSelectionTrace.push(sample);
        };
        for (const type of ['mousemove', 'pointermove', 'keydown']) document.addEventListener(type, window.__recentSelectionWatch, true);
      })()`);
      const snapshot = async (stage) => {
        const row = await ev(`({ stage: ${J(stage)}, at: performance.now(), selected: document.querySelector('.palette li[aria-selected="true"] .base')?.textContent,
          index: document.querySelector('.palette li[aria-selected="true"]')?.id })`);
        (report.selectionSnapshots ||= []).push(row);
        console.log(engine + ': SELECTION ' + J(row));
        return row;
      };
      try {
        await open();
        const rows = await recentRows(), manualRow = rows.find((r) => r.title === 'Manual Codex');
        assert.ok(manualRow);
        // Leave the real mouse on another row, after the keyboard target.
        // Selection must work in both directions and survive its row repaint.
        const resting = rows.at(-1);
        await page.locator('#' + resting.id).hover();
        const box = await page.locator('#' + resting.id).boundingBox();
        const point = { x: box.x + box.width / 2, y: box.y + box.height / 2 };
        assert.equal((await snapshot('before-keyboard')).selected, resting.title);
        await selectWithKeys(manualRow);
        assert.equal((await snapshot('before-updates')).selected, 'Manual Codex', 'fixture must select the intended row before rename');
        await api('PUT', `/api/terminals/${manual.id}`, { title: 'Renamed manual Codex' });
        await api('POST', `/__mock/agents/${managed.agent.run}/state`, { state: 'error' });
        await ev(`__loom.sidebar.refreshAgentTerminals()`);
        await until(`[...document.querySelectorAll('.palette li[role=option]')].some((li) => li.querySelector('.base')?.textContent === 'Renamed manual Codex') && [...document.querySelectorAll('.palette li[role=option]')].some((li) => li.getAttribute('aria-label')?.includes('出错'))`, 'updated title and state');
        assert.equal((await snapshot('after-updates')).selected, 'Renamed manual Codex');
        // Replay the observed WebKit pair: after replacing rows it emits
        // pointermove/mousemove at the resting coordinates, with zero motion.
        await page.evaluate(({ x, y }) => {
          const target = document.elementFromPoint(x, y);
          target.dispatchEvent(new PointerEvent('pointermove', { bubbles: true, clientX: x, clientY: y, pointerType: 'mouse' }));
          target.dispatchEvent(new MouseEvent('mousemove', { bubbles: true, clientX: x, clientY: y }));
        }, point);
        assert.equal((await snapshot('after-stationary-replay')).selected, 'Renamed manual Codex');
        await page.locator('#' + rows[0].id).hover();
        assert.equal((await snapshot('after-real-mouse-move')).selected, rows[0].title, 'real mouse movement resumes hover selection');
        await selectWithKeys({ ...manualRow, title: 'Renamed manual Codex' });
        assert.equal((await recentRows()).filter((r) => r.title === 'Renamed manual Codex').length, 1);
        await choose('Renamed manual Codex', manual);
      } finally {
        report.selectionTrace = await ev(`(() => {
          for (const type of ['mousemove', 'pointermove', 'keydown']) document.removeEventListener(type, window.__recentSelectionWatch, true);
          return window.__recentSelectionTrace;
        })()`);
        console.log(engine + ': SELECTION_EVENTS ' + J(report.selectionTrace));
      }
    });

    await check('typed query retains workspace-grouped search without the recent section', async () => {
      await open(); await page.locator('.palette input').fill('Renamed manual Codex');
      await until(`[...document.querySelectorAll('.palette li[role=option]')].some((li) => li.querySelector('.base')?.textContent === 'Renamed manual Codex')`, 'typed terminal match');
      assert.equal((await recentRows()).length, 0);
      assert.ok(await ev(`[...document.querySelectorAll('.palette .p-group')].some((n) => n.textContent.endsWith(' · Agent 与终端'))`));
      await close();
    });

    await check('closed terminal disappears from the open picker', async () => {
      await open();
      assert.ok((await recentRows()).some((r) => r.title === 'Recent shell 4'));
      await api('DELETE', `/api/terminals/${ordinary[3].id}`);
      await ev(`__loom.sidebar.refreshAgentTerminals()`);
      await until(`![...document.querySelectorAll('.palette li[role=option]')].some((li) => li.querySelector('.base')?.textContent === 'Recent shell 4')`, 'closed recent removed');
      await close();
    });

    await check('stale cached destination is removed after the individual lookup confirms closure', async () => {
      await open();
      const row = (await recentRows()).find((r) => r.title === 'Cross workspace terminal');
      assert.ok(row);
      omitCross = true; await page.locator('#' + row.id).click();
      await until(`[...document.querySelectorAll('.toast')].some((n) => n.textContent.includes('这个终端已经关闭'))`, 'stale destination notice');
      assert.notEqual(await ev(`document.activeElement?.closest('.pane')?.dataset.term`), cross.id);
      assert.equal(await ev(`__loom.term.recentTerminals().some((t) => t.id === ${J(cross.id)})`), false);
      omitCross = false; await go(ws1.id, apiCtx); await focus(current);
    });

    await check('the shared MRU and previous-terminal target are isolated for same-id hosts', async () => {
      const identity = await ev(`(async () => {
        const hc = await import('/js/host-client.js');
        const host = hc.activeHostID(), directory = hc.hostDirectory().list();
        hc.setHostDirectory([...directory, { id: 'other-fixture', name: 'Other fixture', kind: 'remote', state: 'offline' }]);
        try {
          hc.setActiveHost('other-fixture');
          const before = __loom.term.recentTerminals().length;
          __loom.term.landedOn(null, { hostID: 'other-fixture', id: ${J(current.id)}, ws: ${J(ws1.id)}, ctx: ${J(apiCtx)} });
          const other = __loom.term.recentTerminals()[0];
          hc.setActiveHost(host);
          __loom.term.forgetTerminal(${J(current.id)}, 'other-fixture');
          return { before, otherHost: other.hostID, localHasSameId: __loom.term.recentTerminals().some((t) => t.id === ${J(current.id)}), previousHost: __loom.term.previousTerminal()?.hostID, host };
        } finally { hc.setActiveHost(host); hc.setHostDirectory(directory); }
      })()`);
      assert.equal(identity.before, 0); assert.equal(identity.otherHost, 'other-fixture');
      assert.equal(identity.localHasSameId, true); assert.equal(identity.previousHost, identity.host);
    });

    await check('switching reuses terminals and reports no page errors', async () => {
      assert.equal(creates, 0, 'no terminal or Agent was created by switching');
      assert.deepEqual(report.errors, []);
    });
    await closeBrowser();
  } catch (e) {
    report.failure = e.stack || String(e);
    console.error(`${engine}: FAIL ${report.failure}`);
    try { const pages = browser?.contexts()[0]?.pages(); if (pages?.[0]) await pages[0].screenshot({ path: path.join(shots, `${engine}-failure.png`) }); } catch {}
  } finally {
    await browser?.close(); await mock?.stop();
    fs.writeFileSync(path.join(shots, `${engine}-report.json`), J(report) + '\n');
  }
}

try { for (const engine of engines) await run(engine); }
finally { await finishResources(); }
fs.writeFileSync(path.join(shots, 'report.json'), J(reports) + '\n');
if (reports.some((r) => r.failure || r.errors.length)) process.exitCode = 1;
