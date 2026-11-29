#!/usr/bin/env node
// Linux-only API/serve CPU measurement; no browser or user daemon access.
// node web/dev/perf/manual-terminals.mjs --bin /absolute/loomd --out /tmp/result
//   [--samples 30] [--history-lines 1000]
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import { spawn, execFileSync } from 'node:child_process';
import { recordOwned, stopOwned, trackTestEnv } from '../e2e-args.mjs';

const args = process.argv.slice(2);
const opt = (name, fallback) => args.includes(name) ? args[args.indexOf(name) + 1] : fallback;
const binary = opt('--bin', '');
assert.ok(path.isAbsolute(binary), '--bin must be an absolute path');
assert.equal(process.platform, 'linux', 'CPU measurement uses /proc');
const out = path.resolve(opt('--out', path.join(os.tmpdir(), 'argo-manual-perf-' + Date.now())));
const samples = Number(opt('--samples', '30'));
const historyLines = Number(opt('--history-lines', '1000'));
assert.ok(Number.isInteger(samples) && samples >= 5);
assert.ok(Number.isInteger(historyLines) && historyLines >= 0);
fs.mkdirSync(out, { recursive: true });
const root = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-manual-'));
const env = { PATH: '/usr/local/bin:/usr/bin:/bin', LANG: 'C.UTF-8', TERM: 'xterm-256color', SHELL: '/bin/bash' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_CACHE_HOME: 'cache', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'run' })) {
  env[key] = path.join(root, dir);
  fs.mkdirSync(env[key], { recursive: true });
}
trackTestEnv(env);
const bin = path.join(root, 'bin');
fs.mkdirSync(bin);
env.PATH = bin + ':' + env.PATH;
// Optional editor installation is outside this measurement. Supply the three
// private readiness files so serve has no download running during samples.
const editor = path.join(env.XDG_DATA_HOME, 'loom', 'vscode', 'openvscode-server-v1.109.5-linux-' + (process.arch === 'arm64' ? 'arm64' : 'x64'));
for (const file of ['bin/openvscode-server', 'node', 'out/server-main.js']) {
  fs.mkdirSync(path.dirname(path.join(editor, file)), { recursive: true });
  fs.writeFileSync(path.join(editor, file), '#!/bin/sh\nexit 0\n', { mode: 0o700 });
}
fs.writeFileSync(path.join(bin, 'rg'), '#!/bin/sh\nexit 0\n', { mode: 0o700 });
for (const cli of ['codex', 'claude']) {
  fs.writeFileSync(path.join(bin, cli), `#!/usr/bin/python3
import os,sys,tty
if '--version' in sys.argv:
 print('1.0.0'); sys.exit(0)
tty.setraw(0)
mark = '›' if os.path.basename(sys.argv[0]) == 'codex' else '❯'
for i in range(${historyLines}): sys.stdout.write('history %d ' % i + '.' * 80 + '\\r\\n')
def draw(text, status):
 sys.stdout.write('\\r\\n' + text + '\\r\\n' + mark + ' ' + '\\x1b]7501;state=' + status + ':app=fake\\x1b\\\\'); sys.stdout.flush()
draw('Continue?', 'blocked')
data = b''
while True:
 b = os.read(0,4096)
 if not b: break
 data += b
 if b'\\r' in data or b'\\n' in data:
  draw('• Working (esc to interrupt)', 'working'); data = b''
`, { mode: 0o700 });
}
const listener = net.createServer();
await new Promise((resolve) => listener.listen(0, '127.0.0.1', resolve));
const port = listener.address().port;
await new Promise((resolve) => listener.close(resolve));
assert.notEqual(port, 3432);
const log = fs.openSync(path.join(out, 'serve.log'), 'w');
const serve = spawn(binary, ['serve', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
let token = '';
async function api(method, url, body) {
  const res = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(15000) });
  const text = await res.text();
  assert.equal(res.status, 200, `${method} ${url}: ${res.status} ${text.slice(0, 200)}`);
  return JSON.parse(text);
}
function cpuTicks(pid) {
  const text = fs.readFileSync(`/proc/${pid}/stat`, 'utf8');
  const fields = text.slice(text.lastIndexOf(')') + 2).split(' ');
  return Number(fields[11]) + Number(fields[12]);
}
const hz = Number(execFileSync('getconf', ['CLK_TCK'], { encoding: 'utf8' }).trim());
let ptydPID;
async function measure(name, poll) {
  const ms = [], cpu = [], ptyCPU = [], start = performance.now(), startTicks = cpuTicks(serve.pid), startPTY = cpuTicks(ptydPID);
  for (let i = 0; i < samples; i++) {
    const tick = cpuTicks(serve.pid), ptyTick = cpuTicks(ptydPID), at = performance.now();
    if (poll) { const rows = await api('GET', '/api/terminals'); assert.equal(rows.length, 30); ms.push(performance.now() - at); }
    await sleep(Math.max(0, 1000 - (performance.now() - at)));
    cpu.push((cpuTicks(serve.pid) - tick) / hz / ((performance.now() - at) / 1000) * 100);
    ptyCPU.push((cpuTicks(ptydPID) - ptyTick) / hz / ((performance.now() - at) / 1000) * 100);
  }
  const sorted = [...ms].sort((a, b) => a - b);
  const result = { name, samples, requestP50Ms: sorted[Math.floor(sorted.length * .5)] ?? null, requestP95Ms: sorted[Math.min(sorted.length - 1, Math.floor(sorted.length * .95))] ?? null, serveCPUPercent: (cpuTicks(serve.pid) - startTicks) / hz / ((performance.now() - start) / 1000) * 100, ptydCPUPercent: (cpuTicks(ptydPID) - startPTY) / hz / ((performance.now() - start) / 1000) * 100, perSecondCPUPercent: cpu, perSecondPTYCPUPercent: ptyCPU };
  console.log(JSON.stringify(result));
  return result;
}
try {
  for (let i = 0; i < 100; i++) {
    try { token = fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8').trim(); await api('GET', '/api/health'); break; } catch (e) { if (serve.exitCode !== null || i === 99) throw e; await sleep(100); }
  }
  const work = path.join(root, 'project'); fs.mkdirSync(work);
  const project = await api('POST', '/api/projects', { name: 'manual CLI perf', path: work });
  const terms = [];
  for (let i = 0; i < 30; i++) {
    const term = await api('POST', '/api/terminals', { ws: project.workspace.id, cwd: work, command: ['/bin/bash', '--noprofile', '--norc'], cols: 100, rows: 30 });
    terms.push(term.id);
    if (i < 10) await api('POST', `/api/terminals/${term.id}/input`, { data: path.join(bin, i % 2 ? 'claude' : 'codex') + '\r' });
  }
  for (let i = 0; i < 100; i++) {
    const rows = await api('GET', '/api/terminals');
    if (rows.filter((r) => r.unmanaged?.engine).length === 10 && rows.filter((r) => r.unmanaged?.state === 'waiting').length === 10) break;
    assert.ok(i < 99, '10 fake manual CLIs did not reach waiting'); await sleep(50);
  }
  for (let i = 0; i < 3; i++) await api('GET', '/api/terminals');
  ptydPID = [...recordOwned(env).keys()].find((pid) => fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8').split('\0')[1] === 'ptyd');
  assert.ok(ptydPID, 'private ptyd PID not found');
  const before = await measure('one GET per second, 30 terminals / 10 manual CLIs', true);
  const idle = await measure('no terminal GETs (hidden page)', false);
  const result = { binary: fs.realpathSync(binary), servePID: serve.pid, ptydPID, terminalCount: 30, manualCount: 10, historyLinesPerCLI: historyLines, clockTicksPerSecond: hz, visible: before, hidden: idle };
  fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify(result, null, 2) + '\n');
} finally {
  const remaining = await stopOwned(recordOwned(env), env);
  fs.closeSync(log);
  assert.deepEqual(remaining, [], 'private processes must all be reaped');
  fs.rmSync(root, { recursive: true, force: true });
}
