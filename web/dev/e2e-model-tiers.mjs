#!/usr/bin/env node
// Private daemon/HOME, fake native CLIs, real storage and native browser input.
// node web/dev/e2e-model-tiers.mjs --engine chromium|webkit|both --loomd PATH --shots DIR
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt, loomdBinary, trackTestEnv, recordOwned, stopOwned, taskFixtureConfig } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { ownedTempDir, registerProcess, registerDisposer, disposeAll } from './test-resources.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), requested = opt(argv, '--engine', 'chromium');
const engines = requested === 'both' ? ['chromium', 'webkit'] : [requested];
const shots = opt(argv, '--shots', '/tmp/argo-model-tiers-shots');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
fs.mkdirSync(shots, { recursive: true });

for (const engine of engines) await scenario(engine);
async function scenario(engine) {
  const root = ownedTempDir('argo-model-tiers-');
  const env = { ...process.env };
  for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$|http_proxy$|https_proxy$|all_proxy$)/.test(k)) delete env[k];
  for (const dir of ['home', 'config/loom', 'state', 'cache', 'data', 'run', 'bin', 'repo']) fs.mkdirSync(path.join(root, dir), { recursive: true });
  Object.assign(env, { HOME: root + '/home', XDG_CONFIG_HOME: root + '/config', XDG_STATE_HOME: root + '/state', XDG_CACHE_HOME: root + '/cache', XDG_DATA_HOME: root + '/data', XDG_RUNTIME_DIR: root + '/run', LOOM_CLI_PATH: root + '/bin', PATH: safePath(root + '/bin'), SHELL: '/bin/bash' });
  trackTestEnv(env, { root });
  const binary = fs.realpathSync(loomdBinary(argv, root));
  const run = (...args) => {
    const r = spawnSync(binary, args, { env, encoding: 'utf8', timeout: 60000 });
    if (r.status !== 0) throw Error(`${args.join(' ')}: ${r.status} ${r.stdout} ${r.stderr}`);
    return r.stdout;
  };
  const report = { status: 'done', summary: 'fixture complete', changed: [], commits: [], verified: [{ cmd: 'test -s report.md', ok: true }], assumptions: [], blockers: [] };
  const frame = '```argo-task\n' + JSON.stringify({ v: 1, kind: 'result', report }) + '\n```';
  fs.writeFileSync(root + '/report.md', frame);
  for (const [name, codex] of [['fake-cc', false], ['fake-code', true]]) {
    const events = codex ? [{ type: 'thread.started', thread_id: 'fixture-tier-thread' }, { type: 'item.completed', item: { type: 'agent_message', text: frame } }, { type: 'turn.completed' }]
      : [{ type: 'assistant', message: { content: [{ type: 'text', text: frame }] } }, { type: 'result', is_error: false, result: frame }];
    fs.writeFileSync(root + '/' + name + '.jsonl', events.map((x) => JSON.stringify(x)).join('\n') + '\n');
    fs.writeFileSync(root + '/bin/' + name, `#!/bin/sh
printf '%s\\n' "$@" > '${root}/${name}.args'
cat >/dev/null
test -s '${root}/report.md' || exit 1
prev=''
for arg in "$@"; do
  if [ "$prev" = '-o' ]; then cp '${root}/report.md' "$arg"; fi
  prev="$arg"
done
cat '${root}/${name}.jsonl'
`, { mode: 0o755 });
  }
  fs.writeFileSync(root + '/config/loom/config.json', JSON.stringify(taskFixtureConfig({ gateway: { listen: '127.0.0.1:0' }, tasks: { maxCPU: 1, maxMem: 1 }, profiles: [
    { name: 'Fixture Claude', command: 'fake-cc', engine: 'claude', args: ['--model', 'claude-sonnet-5-5'], native_home: root + '/home/.claude' },
    { name: 'Fixture Codex', command: 'fake-code', engine: 'codex', args: ['-m', 'gpt-6.1-sol'], native_home: root + '/home/.codex' },
  ] })));
  const port = await freePort(), base = 'http://127.0.0.1:' + port;
  let browser, page, daemonClosed, daemonIdentity, residual = null;
  const cleanup = registerDisposer(() => disposeAll([
    () => page?.close(),
    () => browser?.close(),
    async () => {
      const owned = new Map([...recordOwned(env), ...(daemonIdentity ? [[daemonIdentity.pid, daemonIdentity]] : [])]);
      try { run('stop'); } catch { /* exact private owner cleanup follows */ }
      await disposeAll([
        async () => { residual = await stopOwned(owned, env); },
        async () => { await daemonClosed; },
      ]);
    },
  ]));
  const checks = [], errors = [];
  const ok = (cond, msg) => { if (!cond) throw Error(`[${engine}] ${msg}`); checks.push(msg); console.log(`✓ [${engine}] ${msg}`); };
  try {
    const log = fs.openSync(root + '/daemon.log', 'a');
    const daemon = spawn(binary, ['serve', '--local', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
    daemonClosed = new Promise((resolve, reject) => { daemon.once('close', resolve); daemon.once('error', reject); });
    daemonIdentity = registerProcess(daemon, env);
    fs.closeSync(log);
    if (await daemonClosed !== 0) throw Error('private daemon launcher failed');
    const token = run('token').trim();
    const api = async (p, body, method = 'GET') => {
      const r = await fetch(base + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
      if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${await r.text()}`);
      return r.json();
    };
    const ws = await createProjectFixture(api, 'model-tiers', [root + '/repo']);
    const defaults = await api('/api/model-tiers');
    ok(!defaults.custom && defaults.tiers.length === 2 && defaults.tiers.every((t) => t.quota === 'unknown'), 'defaults infer models from profiles and leave account quota unknown');
    browser = await launchEngine(engine, [], env);
    page = await browser.connect();
    page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
    await page.send('Runtime.enable'); await page.send('Page.enable');
    const ev = (s) => page.evaluate(s);
    const until = async (s, msg) => {
      const deadline = Date.now() + 20000;
      while (Date.now() < deadline) { try { if (await ev(s)) return; } catch { /* page loading */ } await sleep(80); }
      throw Error(`[${engine}] timeout: ${msg}`);
    };
    await page.send('Page.navigate', { url: base + '/?t=' + token });
    await until('window.__loom && __loom.app.workspaces.length', 'app');
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    const open = async () => {
      await ev(`(async () => { const s = await import('/js/settings.js'); s.openSettings('agent'); })()`);
      await until(`document.querySelectorAll('.model-tier').length === 2`, 'settings tiers');
    };
    await open();
    const section = `document.getElementById('model-tiers-h').parentElement`;
    const button = (text) => ev(`[...${section}.querySelectorAll('button')].find((b) => b.textContent === ${JSON.stringify(text)})?.click()`);
    const field = async (row, key, value) => ev(`(() => { const el = document.querySelectorAll('.model-tier')[${row}].querySelector('[data-field="${key}"]'); el.value = ${JSON.stringify(value)}; el.dispatchEvent(new Event(el.tagName === 'SELECT' ? 'change' : 'input', {bubbles:true})); })()`);
    // Native keyboard toggles the details; typed field updates use input events.
    await ev(`document.querySelector('.model-tier summary').focus()`);
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 });
    await until(`document.querySelector('.model-tier').open`, 'keyboard expands model');
    await field(0, 'strengths', 'verified engineering');
    await field(0, 'quota', 'unlimited');
    await field(0, 'speed', 'fast');
    await button('保存档位');
    await until(`${section}.querySelector('[role="status"]').textContent.includes('已保存')`, 'save');
    const saved = await api('/api/model-tiers');
    ok(saved.custom && saved.tiers[0].quota === 'unlimited' && saved.tiers[0].strengths === 'verified engineering', 'settings save reaches real storage');
    const configPath = root + '/config/loom/model-tiers.json';
    const before = fs.readFileSync(configPath, 'utf8');
    await button('先看看默认表'); await until(`!!document.querySelector('.dialog')`, 'preview');
    ok(fs.readFileSync(configPath, 'utf8') === before, 'default preview leaves saved bytes unchanged');
    await ev(`document.querySelector('.dialog header button')?.click()`);
    await field(1, 'id', saved.tiers[0].id); await button('保存档位');
    await until(`${section}.querySelector('[role="status"]').textContent.includes('重复')`, 'duplicate ID refusal');
    ok(fs.readFileSync(configPath, 'utf8') === before, 'invalid save preserves current table and reports the error');
    await field(1, 'id', saved.tiers[1].id);
    await button('恢复默认'); await until(`!!document.querySelector('.dialog')`, 'reset confirmation');
    await ev(`[...document.querySelectorAll('.dialog button')].find((b) => b.textContent === '恢复默认')?.click()`);
    await until(`${section}.querySelector('[role="status"]').textContent.includes('已恢复默认')`, 'reset');
    const backups = fs.readdirSync(root + '/config/loom').filter((s) => s.startsWith('model-tiers.json.bak-'));
    ok(backups.length === 1 && fs.readFileSync(root + '/config/loom/' + backups[0], 'utf8') === before, 'reset keeps an exact backup');
    await button('撤销'); await until(`${section}.querySelector('[role="status"]').textContent.includes('已撤销')`, 'undo');
    ok((await api('/api/model-tiers')).tiers[0].quota === 'unlimited', 'undo restores the previous table');
    await ev(`(async () => { const s = await import('/js/settings.js'); s.closeSettings(); })()`); await open();
    ok(await ev(`document.querySelector('.model-tier [data-field="strengths"]').value === 'verified engineering'`), 'reopening settings restores persisted edits');
    for (const width of [1280, 600]) {
      await page.send('Emulation.setDeviceMetricsOverride', { width, height: 950, deviceScaleFactor: 1, mobile: false });
      await ev(`document.querySelector('.model-tier').open = true; document.getElementById('model-tiers-h').scrollIntoView()`);
      const { data } = await page.send('Page.captureScreenshot', { format: 'png' });
      fs.writeFileSync(`${shots}/${engine}-${width}.png`, Buffer.from(data, 'base64'));
      ok(await ev(`(() => { const box=${section}; return box.scrollWidth <= box.clientWidth + 1; })()`), `${width}px settings do not overflow`);
    }
    await api('/api/roles', { roles: [{ name: 'reviewer', cli: 'Fixture Claude', autonomy: 'readonly', desc: 'cold review' }] }, 'PUT');
    const tier = saved.tiers.find((t) => t.engine === 'codex');
    const id = run('task', 'start', '--role', 'reviewer', '--tier', tier.id, '-w', root + '/repo', 'role: reviewer; level L1; parent fixture; review').trim().split('\n')[0];
    run('task', 'wait', id, '--timeout', '30');
    const meta = JSON.parse(fs.readFileSync(`${root}/state/loom/tasks/${id}/meta.json`));
    const codexArgs = fs.readFileSync(root + '/fake-code.args', 'utf8');
    ok(meta.model === 'gpt-6.1-sol' && meta.autonomy === 'readonly' && codexArgs.includes('-m\ngpt-6.1-sol\n') && codexArgs.includes('read-only'), 'task --tier selects model while retaining role autonomy');
    const cc = run('task', 'start', '--cli', 'Fixture Claude', '--model', 'claude-haiku-5-5', '--autonomy', 'readonly', '-w', root + '/repo', 'inspect fixture').trim().split('\n')[0];
    run('task', 'wait', cc, '--timeout', '30');
    const ccArgs = fs.readFileSync(root + '/fake-cc.args', 'utf8');
    ok(ccArgs.includes('--model\nclaude-haiku-5-5\n') && !ccArgs.includes('claude-sonnet-5-5'), 'Claude task --model replaces profile selection with native --model');
    const lead = await api('/api/agents/lead-prompt');
    ok(!lead.text.includes('{{') && lead.text.includes('不等用户说') && lead.text.includes('最多 L3') && lead.text.includes('verified engineering'), 'Lead gets the current tiers and automatic orchestration contract without placeholders');
    ok(errors.length === 0, 'no uncaught page errors: ' + errors.join(' | '));
  } catch (error) {
    errors.push(error.stack || String(error));
    throw error;
  } finally {
    let cleaned = false;
    try { await cleanup(); cleaned = true; }
    finally {
      fs.writeFileSync(`${shots}/${engine}-result.json`, JSON.stringify({ engine, checks, errors }, null, 2));
      fs.writeFileSync(`${shots}/${engine}-cleanup.json`, JSON.stringify({ privateHome: env.HOME, residualPIDs: residual, cleaned }, null, 2));
      if (!cleaned || errors.length) fs.copyFileSync(root + '/daemon.log', `${shots}/${engine}-daemon-failure.log`);
      if (cleaned && !argv.includes('--keep')) fs.rmSync(root, { recursive: true, force: true });
    }
  }
}
