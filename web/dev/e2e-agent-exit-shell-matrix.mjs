#!/usr/bin/env node
// Model-free, real PTY/UI coverage of managed CLI exits. Public commands are
// discovered by name; private wrappers are discovered from their fixture body.
// --old-ptyd (or ARGO_E2E_OLD_PTYD) must name a pre-release-agent binary.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import path from 'node:path';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, disposeAll, finishResources, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { registerDisposer } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
assert.ok(['chromium', 'webkit'].includes(engine), '--engine must be chromium or webkit');
const oldBinary = opt(argv, '--old-ptyd', process.env.ARGO_E2E_OLD_PTYD);
assert.ok(oldBinary, '--old-ptyd or ARGO_E2E_OLD_PTYD is required');
fs.accessSync(oldBinary, fs.constants.X_OK);
const evidence = path.resolve(opt(argv, '--shots', '/tmp/argo-agent-exit-shell-matrix'));
fs.mkdirSync(evidence, { recursive: true });
const cases = [
  { command: 'claude', engine: 'claude', signals: true },
  { command: 'codex', engine: 'codex', signals: true },
  { command: 'gemini', engine: 'other', signals: true },
  { command: 'opencode', engine: 'other' },
  ...['altcc', 'kimicc', 'dscc', 'gemcc'].map(command => ({ command, engine: 'claude', wrapper: true })),
].filter(c => !opt(argv, '--commands') || opt(argv, '--commands').split(',').includes(c.command));
assert.ok(cases.length, '--commands selected no known fixture');
const modes = opt(argv, '--daemon', 'modern,legacy').split(',');
assert.ok(modes.every(m => ['modern', 'legacy'].includes(m)), '--daemon must select modern and/or legacy');
const exits = { '0': { code: 0, reason: 'exit' }, '7': { code: 7, reason: 'exit' }, sigint: { code: 130, reason: 'signal:2' }, sigterm: { code: 143, reason: 'signal:15' } };
const requestedExits = opt(argv, '--exits')?.split(',');
if (requestedExits) assert.ok(requestedExits.every(x => exits[x]), '--exits must select 0,7,sigint,sigterm');
const rows = [], environments = [], errors = [], requests = [];
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, ms = 30000) {
  const deadline = Date.now() + ms; let last;
  while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(60); }
  throw Error(`${label}: ${JSON.stringify(last)}`);
}

async function matrix(mode) {
  const base = fs.mkdtempSync('/tmp/argo-exit-matrix-'), env = { ...process.env };
  for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
  Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', GOMAXPROCS: '4', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
  for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/project`, `${base}/invocations`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
  trackTestEnv(env);
  const python = ['/usr/bin/python3', '/usr/local/bin/python3'].find(p => fs.existsSync(p));
  assert.ok(python, 'Python 3 is required for the model-free CLI fixture');
  const fixture = `#!${python}
import json, os, signal, sys
if not sys.stdin.isatty() or '--version' in sys.argv:
    print('fixture 1.0.0')
    sys.exit(0)
run = os.environ['LOOM_RUN_ID']
with open(${JSON.stringify(`${base}/invocations/`)} + run + '.json', 'w') as out:
    json.dump({'argv':sys.argv, 'wrapper':os.environ.get('ARGO_MATRIX_WRAPPER'), 'run':run, 'launch':os.environ.get('LOOM_LAUNCH_ID')}, out)
print('MATRIX-CLI-READY ' + run, flush=True)
line = sys.stdin.readline().strip()
if line in ('sigint', 'sigterm'):
    sig = signal.SIGINT if line == 'sigint' else signal.SIGTERM
    signal.signal(sig, signal.SIG_DFL)
    os.kill(os.getpid(), sig)
sys.exit(int(line))
`;
  for (const command of ['claude', 'codex', 'gemini', 'opencode']) fs.writeFileSync(`${base}/bin/${command}`, fixture, { mode: 0o700 });
  // Pin every wrapper hop to its private CLI; shell integration may add host
  // tool directories to PATH after launch, so a bare command is not isolated.
  for (const command of ['altcc', 'kimicc', 'dscc', 'gemcc']) fs.writeFileSync(`${base}/bin/${command}`, `#!/bin/sh\nexport ARGO_MATRIX_WRAPPER=${command}\nexec '${base}/bin/claude' "$@"\n`, { mode: 0o700 });
  fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
  const bin = loomdBinary(argv, base), port = await freePort();
  fs.symlinkSync(bin, `${base}/bin/argo`);
  const log = fs.openSync(`${base}/daemon.log`, 'a');
  let browser, page, auth, daemon, sentinel, sentinelPID;
  const modeEnv = { mode, base, binary: bin, ptyd: mode === 'legacy' ? oldBinary : bin };
  environments.push(modeEnv);
  const dispose = registerDisposer(async () => {
    await disposeAll([
      () => browser?.close(),
      async () => {
        const owned = recordOwned(env);
        try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 10000 }); } catch { /* ownership cleanup verifies the private processes */ }
        assert.deepEqual(await stopOwned(owned, env), [], 'all private processes cleaned');
      },
      () => { fs.closeSync(log); fs.copyFileSync(`${base}/daemon.log`, path.join(evidence, `${engine}-${mode}-daemon.log`)); },
    ]);
  });
  async function request(method, url, body) {
    const r = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text(); return { status: r.status, text, data: text ? JSON.parse(text) : null };
  }
  async function api(method, url, body) { const r = await request(method, url, body); assert.ok(r.status >= 200 && r.status < 300, `${url}: ${r.status} ${r.text}`); return r.data; }
  const screen = id => page.evaluate(id => { const b = __loom.term.paneOf(id)?.term?.buffer.active; return b ? Array.from({ length: b.length }, (_, i) => b.getLine(i)?.translateToString(true) || '').join('\n') : ''; }, id);
  const card = run => api('GET', `/api/agents/${run}`);
  try {
    daemon = spawn(modeEnv.ptyd, ['ptyd'], { env, stdio: ['ignore', log, log] });
    await until(() => { assert.equal(daemon.exitCode, null); return fs.existsSync(`${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`); }, 'private ptyd socket');
    spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
    await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
    const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
    auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
    await until(() => api('GET', '/api/health'), 'private serve');
    const profiles = await api('GET', '/api/agents/profiles?rescan=1');
    fs.writeFileSync(path.join(evidence, `${engine}-${mode}-profiles.json`), JSON.stringify(profiles, null, 2));
    const workspaces = new Map();
    for (const c of cases) {
      const root = `${base}/project/${c.command}`; fs.mkdirSync(root, { recursive: true });
      workspaces.set(c.command, await createProjectFixture((p, b, m) => api(m, p, b), `${mode} ${c.command} exits`, [root]));
    }
    const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
    browser = engine === 'webkit' ? await pw.webkit.launch({ env, headless: true }) : await pw.chromium.launch({ executablePath: chromePath(), env, headless: true, args: ['--no-sandbox', '--disable-gpu'] });
    page = await browser.newPage({ viewport: { width: 1440, height: 960 } });
    await page.exposeFunction('__exitMatrixError', text => errors.push({ mode, text }));
    await page.addInitScript(() => { window.addEventListener('error', e => { if (e.error || e.message) void window.__exitMatrixError(e.error?.stack || e.message); }); window.addEventListener('unhandledrejection', e => void window.__exitMatrixError(e.reason?.stack || String(e.reason))); });
    page.on('request', req => { if (req.method() === 'DELETE') requests.push({ mode, method: req.method(), url: new URL(req.url()).pathname }); });
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 40000 });
    for (const c of cases) {
      const p = profiles.find(p => p.command === c.command);
      assert.ok(p?.available, `${c.command} must be discovered and available`);
      assert.equal(p.engine, c.engine, `${c.command} engine comes from the actual catalog`);
      assert.equal(p.source, c.wrapper ? 'wrapper' : 'path', `${c.command} discovery source`);
      const root = `${base}/project/${c.command}`, ws = workspaces.get(c.command);
      await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
      if (!sentinel) { sentinel = await page.evaluate(root => __loom.term.newTerminal(root), root); sentinelPID = (await api('GET', `/api/terminals/${sentinel.id}`)).pid; }
      for (const exit of requestedExits || (c.signals ? ['0', '7', 'sigint', 'sigterm'] : ['0', '7'])) {
        const expected = exits[exit], row = { mode, command: c.command, engine: p.engine, source: p.source, exit, expected, status: 'running' };
        rows.push(row);
        const agent = await page.evaluate(({ name, root }) => __loom.term.newAgent(name, root), { name: p.name, root });
        row.terminal = agent.id; row.run = agent.agent.run;
        const pane = page.locator(`.pane[data-term="${agent.id}"]`);
        await until(() => screen(agent.id).then(t => t.includes(`MATRIX-CLI-READY ${row.run}`)), `${c.command} ready`);
        assert.equal(await pane.locator('.pane-agent-shell').count(), 0, 'no recovery while CLI is alive');
        row.invocation = JSON.parse(fs.readFileSync(`${base}/invocations/${row.run}.json`, 'utf8'));
        assert.equal(path.basename(row.invocation.argv[0]), c.wrapper ? 'claude' : c.command);
        assert.equal(row.invocation.wrapper, c.wrapper ? c.command : null);
        assert.equal(row.invocation.run, row.run); assert.ok(row.invocation.launch);
        if (c.engine === 'claude') assert.ok(row.invocation.argv.includes('--session-id'), 'Claude receives the native session argument');
        if (c.engine === 'codex') assert.ok(row.invocation.argv.includes('-c'), 'Codex receives native configuration arguments');
        const beforeIDs = new Set((await api('GET', `/api/terminals?ws=${ws.id}`)).map(t => t.id));
        await api('POST', `/api/terminals/${agent.id}/input`, { data: `${exit}\n` });
        await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/sessions/${row.run}/runtime.json`) && JSON.parse(fs.readFileSync(`${env.XDG_STATE_HOME}/loom/sessions/${row.run}/runtime.json`, 'utf8')).exited, 'recorded CLI exit');
        row.runtime = JSON.parse(fs.readFileSync(`${env.XDG_STATE_HOME}/loom/sessions/${row.run}/runtime.json`, 'utf8'));
        assert.equal(row.runtime.exit_code, expected.code); assert.equal(row.runtime.end_reason, expected.reason);
        let shell;
        if (mode === 'modern') {
          shell = await until(async () => { const t = await api('GET', `/api/terminals/${agent.id}`); return t.alive && !t.agent && t; }, 'same terminal returned to shell');
          await until(() => page.evaluate(id => { const p = __loom.term.paneOf(id); return p?.info.alive && !p.agent; }, shell.id), 'same pane became ordinary shell');
          assert.equal((await api('GET', `/api/terminals?ws=${ws.id}`)).filter(t => !beforeIDs.has(t.id)).length, 0, 'modern handoff creates no tab');
        } else {
          await until(async () => !(await api('GET', `/api/terminals/${agent.id}`)).alive, 'legacy Agent PTY died');
          row.beforeRecovery = await card(row.run);
          row.recoveryVisible = await pane.getByRole('button', { name: '打开同目录终端', exact: true }).isVisible();
          await until(() => pane.getByRole('button', { name: '打开同目录终端', exact: true }).isVisible(), 'explicit legacy recovery action', 5000);
          const note = pane.locator('.pane-note').getByRole('button', { name: '知道了', exact: true }); if (await note.isVisible()) await note.click();
          await pane.getByRole('button', { name: '打开同目录终端', exact: true }).click();
          shell = await until(async () => (await api('GET', `/api/terminals?ws=${ws.id}`)).find(t => !beforeIDs.has(t.id)), 'one new same-directory shell');
          assert.equal((await api('GET', `/api/terminals?ws=${ws.id}`)).filter(t => !beforeIDs.has(t.id)).length, 1);
          const original = await api('GET', `/api/terminals/${agent.id}`); assert.equal(original.alive, false); assert.equal(original.agent.run, row.run);
        }
        row.shell = shell.id;
        assert.ok(shell.alive); assert.equal(shell.agent, undefined); assert.equal(shell.cwd, root);
        await page.evaluate(id => __loom.term.focusTerminal(id), shell.id);
        await until(() => page.evaluate(id => document.activeElement?.closest('.pane')?.dataset.term === id, shell.id), 'shell keyboard focus');
        const marker = `SHELL-${c.command}-${exit}-42`;
        await api('POST', `/api/terminals/${shell.id}/input`, { data: `printf 'SHELL-${c.command}-${exit}-%s cwd=%s run=%s dir=%s launch=%s\\n' "$((6*7))" "$PWD" "\${LOOM_RUN_ID-unset}" "\${LOOM_RUN_DIR-unset}" "\${LOOM_LAUNCH_ID-unset}"\n` });
        await until(() => screen(shell.id).then(t => t.includes(`${marker} cwd=${root} run=unset dir=unset launch=unset`)), 'shell executes without Agent environment');
        row.shellEnvironmentClean = true;
        row.cardAfterOutput = await card(row.run);
        assert.ok(!['working', 'waiting'].includes(row.cardAfterOutput.state), `ended ${c.command} state after shell output: ${row.cardAfterOutput.state}`);
        await api('POST', `/api/terminals/${shell.id}/input`, { data: "printf '\\033]7501;state=blocked:app=fixture\\033\\\\'; printf 'SHELL-OSC-%s\\n' 42\n" });
        await until(() => screen(shell.id).then(t => t.includes('SHELL-OSC-42')), 'shell OSC output consumed');
        row.cardAfterSignal = await card(row.run);
        assert.equal(row.cardAfterSignal.state, row.cardAfterOutput.state, 'shell blocked signal leaves old run state unchanged');
        assert.equal(row.cardAfterSignal.endReason, expected.reason); assert.equal(row.cardAfterSignal.exitCode, expected.code);
        const refused = await request('POST', `/api/agents/${row.run}/queue`, { text: 'OLD-RUN-MUST-NOT-REACH-SHELL', when: 'now', submit: true });
        row.queueRefusal = { status: refused.status, body: refused.text }; assert.ok(refused.status >= 400, refused.text);
        assert.ok(!(await screen(shell.id)).includes('OLD-RUN-MUST-NOT-REACH-SHELL'));
        await page.evaluate(id => __loom.term.focusTerminal(id), agent.id);
        assert.match(await screen(agent.id), /MATRIX-CLI-READY/, 'original history remains');
        assert.equal(row.cardAfterSignal.terminal, agent.id, 'exited card stays attached to its original terminal');
        const liveSentinel = await api('GET', `/api/terminals/${sentinel.id}`); assert.ok(liveSentinel.alive); assert.equal(liveSentinel.pid, sentinelPID); assert.equal(daemon.exitCode, null);
        row.status = 'passed'; console.log(`PASS ${engine} ${mode} ${c.command} (${c.engine}/${p.source}) ${exit} -> ${expected.reason}/${expected.code}`);
      }
      await page.screenshot({ path: path.join(evidence, `${engine}-${mode}-${c.command}.png`) });
      await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
      const last = rows.at(-1);
      await page.evaluate(id => __loom.term.focusTerminal(id), last.terminal);
      await until(() => screen(last.terminal).then(t => t.includes('MATRIX-CLI-READY')), 'history survives reload');
      assert.ok((await api('GET', `/api/terminals/${last.shell}`)).alive, 'shell survives reload');
      last.reloadPreserved = true;
    }
    assert.ok(!requests.some(r => r.mode === mode && r.url.startsWith('/api/terminals/')), 'no terminal DELETE requests');
    assert.deepEqual(errors.filter(e => e.mode === mode), [], 'no uncaught browser errors');
  } catch (error) {
    const row = rows.at(-1); if (row?.status === 'running') {
      row.status = 'failed'; row.error = error.stack || String(error);
      if (page && row.terminal) try { row.failureScreen = await screen(row.terminal); } catch { /* retain original error */ }
    }
    if (page) try { await page.screenshot({ path: path.join(evidence, `${engine}-${mode}-failure.png`) }); } catch { /* retain original error */ }
    throw error;
  } finally { await dispose(); }
}

let failure;
try { for (const mode of modes) await matrix(mode); } catch (e) { failure = e; console.error(e.stack || e); }
finally {
  const resources = await finishResources();
  fs.writeFileSync(path.join(evidence, `${engine}-result.json`), JSON.stringify({ passed: !failure, rows, environments, errors, requests, resources }, null, 2));
}
if (failure) process.exitCode = 1;
