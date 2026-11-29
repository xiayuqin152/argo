#!/usr/bin/env node
// Real loomd + ptyd + Chromium e2e for the machine monitor (U164/D71):
// GET /api/host/metrics and /api/host/resources from the go:embed build, the
// status bar item, the monitor on real /proc numbers, the first minute point
// arriving through the 5 s poll, and loomd's own CPU time with the monitor
// closed vs open (printed, not asserted: this machine is shared).
// Run it inside sandbox.sh (it starts a real loomd).
//
//   node web/dev/e2e-hostmon-real.mjs [--loomd <path>] [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-hostmon-real');
const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'hostmon-real-'));
const env = {
  ...runMarker(),
  ...(process.env.HOSTMON_PROFILE ? { LOOM_DEBUG_PPROF: '1' } : {}),
  PATH: safePath(`${runtime}/bin`), HOME: `${runtime}/home`, SHELL: '/bin/bash', LANG: 'C.UTF-8',
  XDG_CONFIG_HOME: `${runtime}/config`, XDG_STATE_HOME: `${runtime}/state`,
  XDG_DATA_HOME: `${runtime}/data`, XDG_CACHE_HOME: `${runtime}/cache`, XDG_RUNTIME_DIR: `${runtime}/run`,
};
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_DATA_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, `${runtime}/bin`]) {
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
}
const token = 'd'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { recursive: true, mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

const children = [];
trackTestEnv(env);
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log);
  children.push(child);
  return child;
}
async function stop(child) {
  if (!child || child.exitCode !== null) return;
  child.kill('SIGTERM');
  await new Promise((resolve) => { const t = setTimeout(resolve, 5000); child.once('exit', () => { clearTimeout(t); resolve(); }); });
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const port = await freePort();
const base = `http://127.0.0.1:${port}`;
const headers = { Authorization: `Bearer ${token}` };
const get = async (url) => {
  const r = await fetch(base + url, { headers });
  const text = await r.text();
  assert.equal(r.status, 200, `${url}: ${text}`);
  return JSON.parse(text);
};
async function wait(fn, label, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(100); }
  throw new Error(`等待超时：${label}（${JSON.stringify(last)}）`);
}
// utime + stime of a process in clock ticks (100/s).
const cpuTicks = (pid) => { const f = fs.readFileSync(`/proc/${pid}/stat`, 'utf8').split(') ')[1].split(' '); return Number(f[11]) + Number(f[12]); };

let chrome, page, failed = null;
try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`), '私有 ptyd socket');
  let serve = start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { return (await fetch(base + '/api/health', { headers })).ok; } catch { return false; } }, 'Argo 健康检查');

  const first = await get('/api/host/metrics');
  assert.equal(first.cpus, os.cpus().length);
  assert.equal(first.intervalSec, 60);
  assert.equal(first.refreshSec, 5);
  assert.equal(first.keep, 1440, "FT25-01: 24 hours");
  assert.deepEqual(first.history, [], 'the first minute tick only records a baseline');
  assert.ok(first.current.memTotal > 0 && first.current.diskTotal > 0 && first.current.load.cpus === os.cpus().length);
  assert.equal(first.unsupported, undefined, 'Linux measures every field');
  await sleep(1200);
  const res = await get('/api/host/resources');
  assert.ok(res.cpu && Number.isFinite(res.cpu.percent) && Number.isFinite(res.cpu.iowait), 'resources carries cpu once two readings exist: ' + JSON.stringify(res.cpu));
  const again = await get('/api/host/metrics');
  for (const k of ['cpu', 'iowait', 'netIn', 'netOut', 'diskRead', 'diskWrite', 'diskReadOps', 'diskWriteOps']) {
    assert.ok(Number.isFinite(again.current[k]) && again.current[k] >= 0, `${k} = ${again.current[k]}`);
  }
  assert.equal((await fetch(base + '/api/host/metrics?since=x', { headers })).status, 400);
  assert.equal((await fetch(base + '/api/host/metrics')).status, 401, 'the route is behind the token guard');
  fs.writeFileSync(`${out}/metrics-api.json`, JSON.stringify(again, null, 2) + '\n', { mode: 0o600 });

  // FT25-02 against the real binary: the levels are the tasks config's
  // dispatch limits, re-read on every request; a broken value is reported.
  assert.deepEqual(again.levels, { cpu: { warn: 75, bad: 90 }, mem: { warn: 50, bad: 95 }, disk: { warn: 85, bad: 95 } });
  const cfgFile = `${env.XDG_CONFIG_HOME}/loom/config.json`;
  const cfg = JSON.parse(fs.readFileSync(cfgFile, 'utf8'));
  fs.writeFileSync(cfgFile, JSON.stringify({ ...cfg, tasks: { maxCPU: 0.6, maxMem: 0.4, maxLoad: 0.7 } }), { mode: 0o600 });
  const tuned = (await get('/api/host/resources')).levels;
  assert.deepEqual(tuned, { cpu: { warn: 60, bad: 90 }, mem: { warn: 40, bad: 95 }, disk: { warn: 85, bad: 95 }, maxLoad: 0.7 });
  fs.writeFileSync(cfgFile, JSON.stringify({ ...cfg, tasks: { maxMem: 1.5 } }), { mode: 0o600 });
  const broken = (await get('/api/host/metrics')).levels;
  assert.match(broken.error || '', /tasks\.maxMem 必须在 0 到 1 之间/);
  fs.writeFileSync(cfgFile, JSON.stringify(cfg), { mode: 0o600 });

  // U166 against the real binary: a terminal running `sleep` belongs to its
  // workspace by the ptyd process tree; ptyd and loomd are shared rows.
  const root = path.join(runtime, 'work', 'proj');
  fs.mkdirSync(root, { recursive: true });
  const call = async (p, b, m = 'GET') => {
    const r = await fetch(base + p, { method: m, headers: { ...headers, 'Content-Type': 'application/json' }, body: b === undefined ? undefined : JSON.stringify(b) });
    const text = await r.text();
    assert.ok(r.ok, `${m} ${p}: ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const ws = await createProjectFixture((p, b, m) => call(p, b, m), '资源 fixture', [root]);
  const term = await call('/api/terminals', { ws: ws.id, cwd: root, context: 'root:' + root, cols: 80, rows: 24, title: 'busy', command: ['/bin/sh', '-c', 'sleep 300 & sleep 300'] }, 'POST');
  const procs = await wait(async () => {
    const p = await get('/api/host/processes');
    const g = p.workspaces.find((w) => w.id === ws.id);
    return g?.items.some((it) => it.id === term.id && it.kind === 'terminal' && it.processes >= 3) ? p : null;
  }, '终端进程树归到它的工作区');
  const sharedKinds = procs.shared.items.map((i) => i.kind).sort().join();
  assert.equal(sharedKinds, 'loomd,ptyd', 'shared rows: ' + sharedKinds);
  assert.deepEqual(procs.unsupported, ['browser']);
  assert.ok(procs.total.processes >= 5 && procs.total.rss > 0);
  await sleep(1500);
  const next = await get('/api/host/processes');
  assert.ok(next.spanSec > 0 && Number.isFinite(next.total.cpu), 'the second read has CPU: ' + JSON.stringify(next.total));
  fs.writeFileSync(`${out}/processes-api.json`, JSON.stringify(next, null, 2) + '\n', { mode: 0o600 });

  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Network.enable');
  let reqs = [];
  page.on('Network.requestWillBeSent', (p) => { try { reqs.push(new URL(p.request.url).pathname); } catch { /* data: */ } });
  page.on('Network.webSocketCreated', (p) => { try { reqs.push('ws ' + new URL(p.url).pathname); } catch { /* bad url */ } });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${base}/?t=${token}` });
  const ev = (js) => page.evaluate(js);
  await wait(() => ev(`document.documentElement.dataset.ready === '1'`), '页面就绪');
  await wait(() => ev(`/^CPU \\d+%$/.test(document.querySelector('#statusbar .sb-item.hostmon')?.textContent || '')`), '底栏 CPU 读数');

  // loomd's CPU in four 20 s windows: closed, 机器 open, 资源 open, closed
  // again (the closed windows bracket the open ones, so a background job
  // such as the first index build shows up in both closed ones too).
  const span = 20_000;
  const windowTicks = async () => {
    reqs = [];
    const a = cpuTicks(serve.pid);
    await sleep(span);
    const counts = {};
    for (const r of reqs) counts[r] = (counts[r] || 0) + 1;
    console.log('    requests', JSON.stringify(counts));
    return cpuTicks(serve.pid) - a;
  };
  const closedA = await windowTicks();
  await ev(`document.querySelector('#statusbar .sb-item.hostmon').click()`);
  await wait(() => ev(`document.querySelector('.hm-status')?.textContent.startsWith('当前值每 5 秒更新')`), '监控数据');
  const kpi = await ev(`Object.fromEntries([...document.querySelectorAll('.hm-kpi')].map((k) => [k.dataset.key, k.querySelector('.hm-kpi-value').textContent]))`);
  assert.match(kpi.cpu, /^\d+(\.\d)?%$/);
  assert.match(kpi.netIn, /\/s$/);
  assert.match(kpi.diskio, /\/s$/);
  const machine = await windowTicks();
  await ev(`[...document.querySelectorAll('.monitor-tab')].find((t) => t.textContent === '资源').click()`);
  await wait(() => ev(`[...document.querySelectorAll('.rs-row .rs-name')].some((x) => x.textContent.includes('资源 fixture'))`), '资源标签里的工作区');
  const resources = await windowTicks();
  await ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  // HOSTMON_PROFILE=<file>: a 15 s CPU profile of loomd in the last window.
  const profile = process.env.HOSTMON_PROFILE
    ? new Promise((resolve) => spawn('curl', ['-s', '--unix-socket', `${env.XDG_STATE_HOME}/loom/debug-serve.sock`, '-o', process.env.HOSTMON_PROFILE, 'http://x/debug/pprof/profile?seconds=15'], { stdio: 'ignore' }).on('exit', resolve))
    : null;
  const closedB = await windowTicks();
  await profile;
  const cpuWindows = { spanSec: span / 1000, closedA, machine, resources, closedB };
  console.log(`  argo CPU ticks per ${span / 1000} s (100 = 1 CPU-second): ${JSON.stringify(cpuWindows)}`);
  fs.writeFileSync(`${out}/argo-cpu.json`, JSON.stringify(cpuWindows) + '\n');
  await ev(`document.querySelector('#statusbar .sb-item.hostmon').click()`);

  // The first minute point reaches the open page through the 5 s poll.
  // One point has no line yet: it is drawn as a dot.
  await wait(() => ev(`!!document.querySelector('.hm-chart[data-key="cpu"] .chart-marks .chart-dot') || !!document.querySelector('.hm-chart[data-key="cpu"] .chart-line')?.getAttribute('d')`), '第一个分钟点画出来', 75_000);
  const rss = fs.readFileSync(`/proc/${serve.pid}/status`, 'utf8').match(/VmRSS:\s+(\d+)/)[1];
  console.log(`  argo VmRSS ${rss} kB after the first point`);
  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/hostmon-real.png`, Buffer.from(shot.data, 'base64'));
  if (errors.length) throw new Error('页面错误：' + errors.join(' | '));

  // FT47-01 with the real binary: the disks list names the state dir, the
  // temp dir and the project root, each device once.
  const res2 = await get('/api/host/resources');
  const users = res2.disks.flatMap((d) => d.users);
  assert.ok(users.includes('状态目录') && users.includes('临时目录') && users.some((u) => /^\d+ 个仓库$/.test(u)), 'disk users: ' + JSON.stringify(res2.disks));
  assert.equal(new Set(res2.disks.map((d) => d.path)).size, res2.disks.length, 'one entry per device');
  assert.deepEqual(res2.disk, res2.disks[0], 'the single reading is the first of the list');

  // FT25-01 with the real binary: the minute points survive a restart.
  const before = (await get('/api/host/metrics')).history;
  assert.ok(before.length >= 1);
  await stop(serve);
  const files = fs.readdirSync(`${env.XDG_STATE_HOME}/loom/hostmetrics`);
  assert.ok(files.some((f) => /^\d{4}-\d{2}-\d{2}\.jsonl$/.test(f)), 'store files: ' + files);
  serve = start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => { try { return (await fetch(base + '/api/health', { headers })).ok; } catch { return false; } }, '重启后的 Argo');
  const after = (await get('/api/host/metrics')).history;
  assert.ok(after.some((p) => p.at === before[0].at), `point ${before[0].at} read back after the restart: ${after.map((p) => p.at)}`);
  console.log('✓ hostmon real e2e 通过 · ' + out);
} catch (e) {
  failed = e;
  console.error(e.stack || e.message);
} finally {
  try { page?.close(); } catch { /* closed */ }
  try { await chrome?.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  for (const child of children.reverse()) await stop(child);
  fs.rmSync(runtime, { recursive: true, force: true });
}
if (failed) process.exitCode = 1;
