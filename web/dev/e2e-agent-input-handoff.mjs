#!/usr/bin/env node
// Real private loomd/ptyd, fake CLI: pause only serve after the paste so the
// real wrapper finishes its Agent → shell handoff before the queue sends Enter.
// No real model, user configuration, browser, or running daemon is used.
//   node web/dev/e2e-agent-input-handoff.mjs [--loomd <prebuilt>] [--out <dir>] [--older-loomd <prebuilt>] [--partial-exit]
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { loomdBinary, opt } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { ownedTempDir, trackTestEnv, registerDisposer, registerProcess, recordOwned, stopOwned, finishResources } from './test-resources.mjs';

const out = opt(process.argv, '--out', opt(process.argv, '--shots', '/tmp/argo-agent-input-handoff'));
fs.mkdirSync(out, { recursive: true });
const olderBinary = opt(process.argv, '--older-loomd');
const partialExit = process.argv.includes('--partial-exit');
const base = ownedTempDir('queue-race-'), env = { ...process.env };
for (const key of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(key)) delete env[key];
Object.assign(env, {
  HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`,
  XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`,
  SHELL: '/bin/bash', LANG: 'C.UTF-8', GOMAXPROCS: '4', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin`,
});
for (const key of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
for (const dir of [`${base}/bin`, `${base}/project`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
trackTestEnv(env);
const shellProfile = String.raw`
if [ -t 0 ] && [ -f "$HOME/arm-shell-reader" ] && [ -z "$LOOM_RUN_ID" ]; then
  stty sane -echo
  printf '\033[2J\033[HPRIVATE SHELL READER READY\r\n'
  printf ready > "$HOME/shell-ready"
  IFS= read -r queued_line
  read_status=$?
  printf 'status=%s line=%q\n' "$read_status" "$queued_line" > "$HOME/shell-input"
fi
`;
fs.writeFileSync(`${env.HOME}/.bash_profile`, shellProfile);
const fake = olderBinary ? String.raw`#!/usr/bin/env python3
import os,sys,tty,pathlib
if not os.isatty(0) or '--version' in sys.argv or '--help' in sys.argv:
 print('Private Claude fixture 1.0');sys.exit(0)
home=pathlib.Path(os.environ['HOME'])
tty.setraw(0)
sys.stdout.write('\x1b[2J\x1b[HPrivate Claude fixture\r\n\r\n\u276f ');sys.stdout.flush()
(home/'agent-ready').write_text(str(os.getpid()))
data=b''
while b'\n' not in data:
 data+=os.read(0,65536)
(home/'agent-raw-input').write_bytes(data)
sys.exit(0)
` : partialExit ? String.raw`#!/usr/bin/env python3
import os,sys,tty,termios,pathlib
if not os.isatty(0) or '--version' in sys.argv or '--help' in sys.argv:
 print('Private Claude fixture 1.0');sys.exit(0)
home=pathlib.Path(os.environ['HOME'])
old=termios.tcgetattr(0);tty.setraw(0)
sys.stdout.write('\x1b[2J\x1b[HPrivate Claude fixture\r\n\r\n\u276f ');sys.stdout.flush()
(home/'agent-ready').write_text(str(os.getpid()))
data=os.read(0,64)
(home/'agent-paste').write_bytes(data)
(home/'arm-shell-reader').write_text('ready')
termios.tcsetattr(0,termios.TCSANOW,old)
sys.exit(0)
` : String.raw`#!/usr/bin/env python3
import os,sys,tty,termios,pathlib,signal,time
if not os.isatty(0) or '--version' in sys.argv or '--help' in sys.argv:
 print('Private Claude fixture 1.0');sys.exit(0)
home=pathlib.Path(os.environ['HOME'])
old=termios.tcgetattr(0);tty.setraw(0)
sys.stdout.write('\x1b[2J\x1b[HPrivate Claude fixture\r\n\r\n\u276f ');sys.stdout.flush()
(home/'agent-ready').write_text(str(os.getpid()))
data=b''
while b'\x1b[201~' not in data:
 data+=os.read(0,65536)
server=int((home/'serve-pid').read_text())
os.kill(server,signal.SIGSTOP)
(home/'agent-paste').write_bytes(data)
(home/'arm-shell-reader').write_text('ready')
termios.tcsetattr(0,termios.TCSANOW,old)
sys.exit(0)
`;
fs.writeFileSync(`${base}/bin/fake-claude`, fake, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({
  ext: false, gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'QueueRaceClaude', engine: 'claude', command: `${base}/bin/fake-claude` }],
}));
const daemonLog = fs.openSync(path.join(out, 'daemon.log'), 'w');
let server, bin, auth;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
const events = [];
const event = (name, data = {}) => { const item = { name, at: new Date().toISOString(), ...data }; events.push(item); console.log(JSON.stringify(item)); };
async function until(fn, label, ms = 30000) {
  const deadline = Date.now() + ms; let last;
  while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch (error) { last = String(error); } await sleep(20); }
  throw Error(`${label}: ${JSON.stringify(last)}`);
}
const port = await freePort();
async function request(method, url, body) {
  const response = await fetch(`http://127.0.0.1:${port}${url}`, {
    method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(60000),
  });
  const text = await response.text(); return { status: response.status, data: text ? JSON.parse(text) : null, text };
}
async function api(method, url, body) {
  const result = await request(method, url, body); assert.ok(result.status >= 200 && result.status < 300, `${url}: ${result.status} ${result.text}`); return result.data;
}
function ptyRequest(request) {
  const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
  return new Promise((resolve, reject) => {
    const connection = net.connect(socket); let buffer = Buffer.alloc(0), step = 0;
    const timer = setTimeout(() => finish(Error('private ptyd request timed out')), 5000);
    function finish(error, value) { clearTimeout(timer); connection.destroy(); if (error) reject(error); else resolve(value); }
    function send(value) { const data = Buffer.from(JSON.stringify(value)), header = Buffer.alloc(5); header[0] = 74; header.writeUInt32BE(data.length, 1); connection.write(Buffer.concat([header, data])); }
    connection.once('error', finish);
    connection.once('connect', () => send({ op: 'hello', version: 1 }));
    connection.on('data', chunk => {
      buffer = Buffer.concat([buffer, chunk]);
      while (buffer.length >= 5 && buffer.length >= 5 + buffer.readUInt32BE(1)) {
        const size = buffer.readUInt32BE(1), reply = JSON.parse(buffer.subarray(5, 5 + size)); buffer = buffer.subarray(5 + size);
        if (!reply.ok) { finish(Error(reply.error)); return; }
        if (step++ === 0) send(request); else { finish(null, reply); return; }
      }
    });
  });
}
registerDisposer(async () => {
  if (server?.pid) { try { process.kill(server.pid, 'SIGCONT'); } catch (error) { if (error.code !== 'ESRCH') throw error; } }
  await stopOwned(recordOwned(env), env);
});

try {
  bin = loomdBinary(process.argv, base);
  if (!process.argv.includes('--loomd')) fs.copyFileSync(bin, path.join(out, 'argo'));
  if (olderBinary) {
    const older = spawn(path.resolve(olderBinary), ['ptyd'], { env, stdio: ['ignore', daemonLog, daemonLog] });
    registerProcess(older, env);
    await until(() => ptyRequest({ op: 'list' }), 'private older ptyd');
    event('older-ptyd-ready', { pid: older.pid });
  }
  server = spawn(bin, ['serve', '--local', '--port', String(port)], { env, stdio: ['ignore', daemonLog, daemonLog] });
  registerProcess(server, env);
  fs.writeFileSync(`${env.HOME}/serve-pid`, String(server.pid));
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  auth = { Authorization: 'Bearer ' + fs.readFileSync(`${env.XDG_STATE_HOME}/loom/token`, 'utf8').trim(), 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private serve');
  const ws = await createProjectFixture((url, body, method) => api(method, url, body), 'Queue release race', [`${base}/project`]);
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: `${base}/project`, profile: 'QueueRaceClaude' });
  const run = agent.agent.run;
  await until(() => fs.existsSync(`${env.HOME}/agent-ready`), 'fake CLI ready');
  event('cli-ready', { terminal: agent.id, run, serverPID: server.pid });

  if (olderBinary) {
    const response = await request('POST', `/api/agents/${run}/queue`, { text: 'NO-RAW-DOWNGRADE', when: 'now', submit: true });
    assert.ok(response.status >= 400);
    assert.match(response.data.error, /终端服务版本旧，自动投递暂停/);
    assert.equal(fs.existsSync(`${env.HOME}/agent-raw-input`), false);
    event('older-ptyd-refused-semantic-input', { response });
    await api('POST', `/api/terminals/${agent.id}/input`, { data: 'FRESH-RAW-INPUT\n', user: true });
    await until(() => fs.existsSync(`${env.HOME}/agent-raw-input`), 'raw HTTP keyboard reached CLI on older daemon');
    const rawInput = fs.readFileSync(`${env.HOME}/agent-raw-input`, 'utf8');
    assert.equal(rawInput, 'FRESH-RAW-INPUT\n');
    const ended = await until(async () => {
      const info = (await ptyRequest({ op: 'get', id: agent.id })).terminal;
      return !info.alive ? info : null;
    }, 'new wrapper refused unsafe shell handoff');
    assert.equal(ended.agent.run, run);
    assert.equal(ended.endedAgent, undefined);
    const screen = (await ptyRequest({ op: 'screen', id: agent.id })).screen.lines.join('\n');
    assert.match(screen, /暂不能安全返回 shell/);
    assert.equal(fs.existsSync(`${env.HOME}/shell-ready`), false);
    event('older-ptyd-refused-unsafe-shell-handoff', { terminal: ended.id, rawInput, screen });
    // The user's explicit recovery is a fresh ordinary terminal in the same
    // directory. It uses the older daemon's existing raw keyboard operation.
    const recovery = await api('POST', '/api/terminals', { ws: ws.id, cwd: `${base}/project` });
    assert.equal(recovery.cwd, agent.cwd);
    await api('POST', `/api/terminals/${recovery.id}/input`, { data: 'echo EXPLICIT-RECOVERY-$((20+22))\n', user: true });
    await until(async () => (await ptyRequest({ op: 'screen', id: recovery.id })).screen.lines.join('\n').includes('EXPLICIT-RECOVERY-42'), 'explicit same-directory shell works');
    event('explicit-shell-recovery-works', { terminal: recovery.id, cwd: recovery.cwd });
    fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify({ passed: true, olderBinary: path.resolve(olderBinary), events, binary: bin }, null, 2));
  } else {
    if (partialExit) await ptyRequest({ op: 'resize', id: agent.id, cols: 100, rows: 30 });
    const text = partialExit ? 'stale-paste'.repeat(20000) : 'OLD-RUN-QUEUE-MESSAGE';
    const queuePromise = request('POST', `/api/agents/${run}/queue`, { text, when: 'now', submit: true });
    await until(() => fs.existsSync(`${env.HOME}/agent-paste`), 'fake CLI consumed paste and paused private serve');
    const pasted = fs.readFileSync(`${env.HOME}/agent-paste`);
    if (partialExit) {
      assert.ok(pasted.length > 0 && pasted.length <= 64);
      event('cli-exited-after-partial-paste', { consumedBytes: pasted.length, pasteBytes: Buffer.byteLength(text) + 12 });
    } else {
      assert.equal(pasted.toString(), '\x1b[200~OLD-RUN-QUEUE-MESSAGE\x1b[201~');
      assert.match(fs.readFileSync(`/proc/${server.pid}/status`, 'utf8'), /^State:\s+T/m);
      event('paste-consumed-no-enter', { inputHex: pasted.toString('hex'), privateServeStopped: true });
    }

    const released = await until(async () => {
      const info = (await ptyRequest({ op: 'get', id: agent.id })).terminal;
      return !info.agent && info.endedAgent ? info : null;
    }, 'real release-agent cleared managed identity', 5000);
    await until(() => fs.existsSync(`${env.HOME}/shell-ready`), 'real bash shell awaiting input');
    assert.equal(released.alive, true);
    assert.equal(fs.existsSync(`${env.HOME}/shell-input`), false);
    const runtimePath = `${env.XDG_STATE_HOME}/loom/sessions/${run}/runtime.json`;
    const runtime = JSON.parse(fs.readFileSync(runtimePath, 'utf8'));
    assert.ok(runtime.exited); assert.equal(runtime.end_reason, 'exit');
    event('handoff-completed-before-queue-enter', { terminal: released.id, alive: released.alive, endedAgent: released.endedAgent, endReason: runtime.end_reason, shellReadStillWaiting: true });

    if (!partialExit) process.kill(server.pid, 'SIGCONT');
    const response = await queuePromise;
    assert.equal(response.status, 409, `old run was accepted after handoff: ${response.text}`);
    if (!partialExit) {
      assert.notEqual(response.data.notSent, true, 'the old CLI already consumed the paste');
      const queue = await api('GET', `/api/agents/${run}/queue`);
      const held = queue.items.filter(item => item.text === text);
      assert.equal(held.length, 1, 'retain exactly one receipt after a partial send');
      assert.ok(held[0].deliveryUnknown, 'a handoff must prevent the queued paste from replaying');
    }
    assert.notEqual(response.data.delivered, true);
    assert.equal(fs.existsSync(`${env.HOME}/shell-input`), false, 'old Agent Enter reached the waiting shell');
    event(partialExit ? 'unconsumed-paste-refused' : 'old-run-enter-refused', { response, shellReadStillWaiting: true });
    // The HTTP keyboard fallback is deliberately raw. A fresh user action must
    // still reach the same shell after the old semantic send was refused.
    await api('POST', `/api/terminals/${agent.id}/input`, { data: 'FRESH-USER-INPUT\n', user: true });
    await until(() => fs.existsSync(`${env.HOME}/shell-input`), 'fresh user input reached real shell');
    const shellInput = fs.readFileSync(`${env.HOME}/shell-input`, 'utf8');
    assert.equal(shellInput, 'status=0 line=FRESH-USER-INPUT\n');
    event('fresh-user-input-received', { shellInput });
    const negative = await request('POST', `/api/agents/${run}/queue`, { text: 'AFTER-RELEASE-REFUSAL', when: 'now', submit: true });
    assert.ok(negative.status >= 400);
    event('subsequent-old-run-send-refused', { status: negative.status, text: negative.text });
    fs.writeFileSync(path.join(out, 'agent-paste.bin'), pasted);
    fs.writeFileSync(path.join(out, 'shell-input.txt'), shellInput);
    fs.writeFileSync(path.join(out, 'runtime.json'), JSON.stringify(runtime, null, 2));
    fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify({ passed: true, events, binary: bin }, null, 2));
  }
} catch (error) {
  console.error(error);
  fs.writeFileSync(path.join(out, 'failure.json'), JSON.stringify({ error: error.stack, events }, null, 2));
  process.exitCode = 1;
} finally {
  const receipt = await finishResources();
  fs.writeFileSync(path.join(out, 'resource-receipt.json'), JSON.stringify(receipt, null, 2));
  fs.closeSync(daemonLog);
  console.log('Private queue fixture cleaned:', base);
}
