#!/usr/bin/env node
// Resource actions against a real private loomd + ptyd, on Chromium and WebKit.
// No user daemon or terminal is contacted. Orphans are created directly in the
// private ptyd with a deleted-workspace id; Agents and tasks use repository
// fake CLIs. Every destructive click has a real confirmation and identity check.
//   node web/dev/e2e-resource-kill.mjs --engine both [--loomd PATH] [--shots DIR] [--keep]
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = argv.includes('--both') ? 'both' : opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const KEEP = argv.includes('--keep');
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/feat-resource-kill-orphans/e2e');
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (engines.length > 1) {
  const shared = argv.filter((a) => a !== '--both');
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  if (!argv.includes('--loomd')) shared.push('--loomd', loomdBinary(argv));
  let code = 0;
  for (const engine of engines) {
    const args = shared.includes('--engine') ? shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a)) : [...shared, '--engine', engine];
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}
const engine = engines[0];
const binary = fs.realpathSync(loomdBinary(argv));
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `loom-resource-kill-${engine}-`)));
const BIN = path.join(base, 'bin');
for (const dir of ['home', 'bin', 'state', 'config/loom', 'cache', 'data', 'runtime']) fs.mkdirSync(path.join(base, dir), { recursive: true, mode: 0o700 });
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', TZ: 'Asia/Shanghai', ...runMarker() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) env[key] = path.join(base, dir);
env.PATH = safePath(BIN);
env.LOOM_CLI_PATH = BIN;
fs.writeFileSync(path.join(BIN, 'fakeagent'), '#!/bin/sh\necho RESOURCE-AGENT-READY\nexec sleep 600\n', { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'faketask'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
input=$(cat)
while [ ! -f "$HOME/release-resource-task" ]; do sleep 0.1; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: '资源 Agent', engine: 'other', command: 'fakeagent' }, { name: 'FakeTask', engine: 'claude', command: 'faketask' }],
})), { mode: 0o600 });
trackTestEnv(env);
const run = (...args) => spawnSync(binary, args, { env, encoding: 'utf8', timeout: 30000 });

async function until(fn, what, ms = 30000) {
  const deadline = Date.now() + ms;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(60);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}）`);
}
async function loadPlaywright() {
  for (const candidate of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(candidate)) continue;
    const mod = await import(pathToFileURL(candidate).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}
async function launch(pw) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw new Error('WebKit 环境不可用：' + e.message.split('\n')[0]); }
  }
  return pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

// Minimal ptyd v1 control client. The fixture deliberately bypasses loomd's
// createTerminal workspace validation to model a shell left by a deleted WS.
async function createOrphan(socket, spec) {
  const conn = net.createConnection(socket);
  await new Promise((resolve, reject) => { conn.once('connect', resolve); conn.once('error', reject); });
  let buffered = Buffer.alloc(0);
  const readJSON = () => new Promise((resolve, reject) => {
    const fail = (e) => { cleanup(); reject(e); };
    const cleanup = () => { conn.off('data', onData); conn.off('error', fail); conn.off('end', onEnd); };
    const onEnd = () => fail(new Error('ptyd closed before a JSON response'));
    const onData = (chunk) => {
      buffered = Buffer.concat([buffered, chunk]);
      if (buffered.length < 5) return;
      const size = buffered.readUInt32BE(1);
      if (buffered.length < size + 5) return;
      assert.equal(buffered[0], 'J'.charCodeAt(0), 'ptyd control frame type');
      const frame = JSON.parse(buffered.subarray(5, size + 5).toString('utf8'));
      buffered = buffered.subarray(size + 5);
      cleanup(); resolve(frame);
    };
    conn.on('data', onData); conn.once('error', fail); conn.once('end', onEnd);
  });
  const write = (obj) => {
    const payload = Buffer.from(JSON.stringify(obj));
    const head = Buffer.alloc(5);
    head[0] = 'J'.charCodeAt(0); head.writeUInt32BE(payload.length, 1);
    conn.write(Buffer.concat([head, payload]));
  };
  try {
    write({ op: 'hello', version: 1 });
    assert.ok((await readJSON()).ok, 'private ptyd hello');
    write({ op: 'create', spec });
    const response = await readJSON();
    assert.ok(response.ok, `private ptyd create: ${response.error || ''}`);
    return response.terminal;
  } finally { conn.destroy(); }
}

let browser = null, failed = null;
try {
  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
  spawn(binary, ['serve', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
  fs.closeSync(serverLog);
  let token = '';
  for (let i = 0; i < 300 && !token; i++) {
    try { token = (await fs.promises.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); }
    catch { await sleep(100); }
  }
  assert.ok(token, '私有 loomd 未写 token');
  const api = async (p, body, method) => {
    const r = await fetch(url + p, { method: method || (body ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined });
    const text = await r.text();
    assert.ok(r.ok, `${method || 'GET'} ${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(async () => (await fetch(url + '/api/health', { headers: { Authorization: `Bearer ${token}` } })).ok, '私有 loomd 健康');
  const root = path.join(env.HOME, 'project');
  fs.mkdirSync(root);
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: root, env });
  fs.writeFileSync(path.join(root, 'README.md'), '# resource kill\n');
  spawnSync('git', ['add', '-A'], { cwd: root, env });
  spawnSync('git', ['-c', 'user.name=fake', '-c', 'user.email=fake@invalid', 'commit', '-qm', 'base'], { cwd: root, env });
  const ws = await createProjectFixture(api, '资源 fixture', [root]);
  const context = 'root:' + root;
  const plain = await api('/api/terminals', { ws: ws.id, cwd: root, context, title: '资源普通终端', command: ['/bin/sh', '-c', 'sleep 600'] }, 'POST');
  const agent = await api('/api/agents', { ws: ws.id, cwd: root, context, profile: '资源 Agent' }, 'POST');
  const started = run('task', 'start', '--cli', 'FakeTask', '--autonomy', 'readonly', '--name', '资源后台任务', '-w', root, '等待资源页停止');
  assert.equal(started.status, 0, `task start: ${started.stdout}${started.stderr}`);
  const taskID = started.stdout.split('\n')[0].trim();
  const socket = path.join(env.XDG_STATE_HOME, 'loom', 'ptyd-v1.sock');
  await until(() => fs.existsSync(socket), '私有 ptyd socket');
  const orphans = [];
  for (const name of ['孤儿甲', '孤儿乙', '孤儿丙']) {
    orphans.push(await createOrphan(socket, { ws: 'deleted-resource-ws', cwd: root, title: name, command: ['/bin/sh', '-c', 'sleep 600'], cols: 80, rows: 24 }));
  }
  const resourceItem = async (id) => {
    const p = await api('/api/host/processes');
    for (const g of [...(p.workspaces || []), p.shared, p.other].filter(Boolean)) {
      const found = (g.items || []).find((it) => it.id === id);
      if (found) return found;
    }
    return null;
  };
  const agentItem = await until(async () => {
    const it = await resourceItem(agent.id);
    return it?.kind === 'agent' && it.pid > 0 && it.start ? it : null;
  }, 'Agent 资源身份');
  assert.equal(agentItem.run, agent.agent.run, 'Agent 明细携带 run id');
  const taskItem = await until(async () => {
    const it = await resourceItem(taskID);
    return it?.kind === 'task' && it.pid > 0 && it.start ? it : null;
  }, '后台任务资源身份');

  const pw = await loadPlaywright();
  browser = await launch(pw);
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
  const errors = [];
  page.on('pageerror', (e) => errors.push(String(e.message)));
  await page.goto(`${url}/?t=${encodeURIComponent(token)}`, { waitUntil: 'commit' });
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 60000 });
  if (await page.evaluate((id) => window.__loom?.app.wsId !== id, ws.id)) await page.evaluate((id) => window.__loom.switchWorkspace(id), ws.id);
  console.log(`== ${engine}: 私有 loomd ${url}`);
  await page.locator('#statusbar .sb-item.hostmon').click();
  await page.locator('.hm-charts .chart-grid').first().waitFor({ state: 'attached' });
  await page.screenshot({ path: path.join(SHOTS, `${engine}-metrics.png`), fullPage: true });
  await page.locator('.monitor-tab', { hasText: '资源' }).click();
  await page.locator(`.rs-row[data-id="${ws.id}"] .rs-toggle`).click();
  await page.locator('.rs-row[data-id="shared"] .rs-toggle').click();
  const item = (id) => page.locator(`.rs-item[data-id="${id}"]`);
  await until(() => item(plain.id).count(), '普通终端明细');
  await until(() => item(agent.id).count(), 'Agent 明细');
  await until(() => item(taskID).count(), '后台任务明细');
  assert.equal(await page.locator('.rs-row[data-id="shared"] .rs-end').count(), 0, '共享 loomd/ptyd/VS Code 不提供结束动作');
  await until(async () => await page.locator('.rs-orphan-item').count() === 3, '三个孤儿单列');
  await page.screenshot({ path: path.join(SHOTS, `${engine}-resources.png`), fullPage: true });
  console.log('  ✓ kind/id/run/start 明细、共享进程保护、孤儿单列');

  // A cancelled confirmation does not touch the terminal; the second one ends
  // the exact terminal id through the existing DELETE API.
  await item(plain.id).locator('.rs-end').click();
  let dialog = page.getByRole('dialog', { name: '结束终端？' });
  await dialog.waitFor();
  assert.match(await dialog.textContent(), /资源普通终端/);
  assert.match(await dialog.textContent(), /资源 fixture/);
  await dialog.getByRole('button', { name: '取消' }).click();
  assert.ok((await api('/api/terminals')).some((t) => t.id === plain.id && t.alive), '取消后终端仍在');
  await item(plain.id).locator('.rs-end').click();
  dialog = page.getByRole('dialog', { name: '结束终端？' });
  await dialog.getByRole('button', { name: '结束', exact: true }).click();
  await until(async () => !(await api('/api/terminals')).some((t) => t.id === plain.id), '普通终端结束');
  console.log('  ✓ 普通终端取消/二次确认/结束');

  await item(agent.id).locator('.rs-end').click();
  dialog = page.getByRole('dialog', { name: '结束Agent？' });
  await dialog.waitFor();
  assert.match(await dialog.textContent(), /资源 Agent/);
  assert.match(await dialog.textContent(), /资源 fixture/);
  assert.match(await dialog.textContent(), /丢失当前回合上下文/);
  await dialog.getByRole('button', { name: '结束', exact: true }).click();
  await until(async () => !(await api('/api/terminals')).some((t) => t.id === agent.id), 'Agent 终端结束');
  console.log('  ✓ Agent 明示当前回合上下文影响并复用终端结束流程');

  await item(taskID).locator('.rs-end').click();
  dialog = page.getByRole('dialog', { name: '结束后台任务？' });
  await dialog.waitFor();
  assert.match(await dialog.textContent(), /资源后台任务/);
  assert.match(await dialog.textContent(), /资源 fixture/);
  await dialog.getByRole('button', { name: '结束', exact: true }).click();
  await until(async () => {
    const list = await api(`/api/tasks?ws=${encodeURIComponent(ws.id)}`);
    return list.tasks.find((t) => t.id === taskID)?.state === 'cancelled';
  }, '后台任务复用 StopTask 后取消');
  console.log('  ✓ 后台任务复用现有 stop');

  await item(orphans[0].id).locator('.rs-end').click();
  dialog = page.getByRole('dialog', { name: '结束终端？' });
  await dialog.waitFor();
  assert.match(await dialog.textContent(), /孤儿甲/);
  assert.match(await dialog.textContent(), /deleted-resource-ws/);
  await dialog.getByRole('button', { name: '结束', exact: true }).click();
  await until(async () => !(await api('/api/terminals')).some((t) => t.id === orphans[0].id), '单个孤儿结束');
  await until(async () => await page.locator('.rs-orphan-item').count() === 2, '孤儿区剩两个');
  assert.ok((await api('/api/terminals')).some((t) => t.id === orphans[1].id && t.alive), '逐个结束不影响另一个孤儿');

  await page.locator('.rs-orphan-head').getByRole('button', { name: '全部结束' }).click();
  dialog = page.getByRole('dialog', { name: '结束全部 2 个孤儿终端？' });
  await dialog.waitFor();
  const confirmation = await dialog.textContent();
  assert.match(confirmation, /孤儿乙/);
  assert.match(confirmation, /孤儿丙/);
  assert.doesNotMatch(confirmation, /孤儿甲/);
  await dialog.getByRole('button', { name: '全部结束', exact: true }).click();
  await until(async () => {
    const terms = await api('/api/terminals');
    return !terms.some((t) => t.id === orphans[1].id || t.id === orphans[2].id);
  }, '全部孤儿按各自身份结束');
  await until(async () => await page.locator('.rs-orphan-item').count() === 0, '孤儿区清空');
  console.log('  ✓ 孤儿逐个结束与列清单的全部结束');

  assert.deepEqual(errors, [], '页面无 JavaScript 异常');
} catch (e) {
  failed = e;
  console.error(`✗ ${engine}: ${e.stack || e}`);
  try { console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').split('\n').slice(-50).join('\n')); } catch {}
} finally {
  await browser?.close();
  const left = await stopOwned(recordOwned(env), env);
  if (left.length) {
    failed ||= new Error(`测试进程未清理：${left.join(',')}`);
    console.error(failed.message);
  }
  if (!KEEP && !failed) fs.rmSync(base, { recursive: true, force: true });
  else console.log(`测试目录：${base}`);
}
if (failed) process.exit(1);
console.log(`E2E（resource-kill，${engine}，真实 loomd）通过`);
