#!/usr/bin/env node
// Invoke through run-upgrade-rehearsal.sh: this driver requires its namespace.
// It pairs a new device with the old CLI; seed device credentials are unused.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import tls from 'node:tls';
import http from 'node:http';
import { createHash } from 'node:crypto';
import { spawn, spawnSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage } from './cdp.mjs';
import { safePath } from './safe-path.mjs';

const [scenario, sb, out] = process.argv.slice(2);
// rollback-exit and rollback-noport push a stand-in that never works; rollback-after-start pushes the real
// new binary and makes it crash after it answered.
const fakeBad = scenario === 'rollback-exit' || scenario === 'rollback-noport';
const dir = path.dirname(fileURLToPath(import.meta.url));
const hostNS = process.env.LOOM_REHEARSAL_HOST_PID_NS;
if (!hostNS || fs.readlinkSync('/proc/self/ns/pid') === hostNS || !fs.existsSync(path.join(sb, '.seeded'))) {
  throw new Error('Run through run-upgrade-rehearsal.sh inside a seeded namespace');
}
const home = os.homedir();
const state = path.join(home, '.local/state/loom');
const config = path.join(home, '.config/loom');
const versions = fs.realpathSync(path.join(home, '.local/share/loom/bin'));
// The machine is seeded from a live install: one made by Argo 1.0.9 has the
// loomd link, one made by this version the argo link. While the supervisor of
// 1.0.9 runs the daemon, the loomd link is the one it rolls back and the one
// an upload switches; argo and argo-cli are aliases of it. They become links of
// their own, and loomd goes, when a new supervisor takes over (handover).
const argoLink = path.join(home, '.local/bin/argo');
const links = [argoLink, path.join(home, '.local/bin/loomd')];
const currentLink = () => links.find((l) => fs.existsSync(l));
const startLink = currentLink();
const old = fs.realpathSync(startLink);
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|XDG_|.*[Pp][Rr][Oo][Xx][Yy]$)/.test(k)));
const bin = path.join(sb, 'fake-bin');
fs.mkdirSync(bin);
Object.assign(env, {
  PATH: safePath(`${bin}:/usr/local/go/bin:${home}/.local/bin`),
  LOOM_CLI_PATH: bin, SHELL: '/bin/bash',
  XDG_STATE_HOME: path.dirname(state), XDG_DATA_HOME: path.join(home, '.local/share'), XDG_CONFIG_HOME: path.dirname(config),
  XDG_CACHE_HOME: path.join(sb, 'cache'), XDG_RUNTIME_DIR: path.join(sb, 'runtime'),
  FAKE_CTL: path.join(sb, 'fake-control'), FAKE_LEDGER: path.join(sb, 'fake-ledger.jsonl'),
});
for (const d of [env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, env.FAKE_CTL]) fs.mkdirSync(d, { recursive: true });
// Absolute CLI paths also occur in saved terminals. Replace the overlay's
// directory entries, never follow a real CLI symlink while writing a wrapper.
for (const name of ['claude', 'codex', 'gemcc', 'dscc']) {
  const wrapper = `#!/bin/sh\nif [ "$1" = agents ] && [ "$2" = --json ]; then printf '[]\\n'; exit 0; fi\nL='${argoLink}'; [ -x "$L" ] || L='${links[1]}'\nFAKE_NAME=${name} FAKE_LOOMD="$L" exec node '${path.join(dir, 'fake-agent.mjs').replaceAll("'", "'\\''")}' "$@"\n`;
  for (const dest of [path.join(bin, name), path.join(home, '.local/bin', name)]) {
    fs.rmSync(dest, { force: true });
    fs.writeFileSync(dest, wrapper, { mode: 0o755 });
  }
}
const result = { scenario, namespace: fs.readlinkSync('/proc/self/ns/pid'), checks: [], reads: [], started: new Date().toISOString() };
function save() { fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify(result, null, 2)); }
function note(name, value) { result[name] = value; save(); console.log(name, JSON.stringify(value)); }
function check(name, condition, detail) {
  result.checks.push({ name, passed: !!condition, detail }); save();
  console.log(condition ? 'PASS' : 'FAIL', name, JSON.stringify(detail));
  return condition;
}
function requireCheck(name, condition, detail) { if (!check(name, condition, detail)) throw new Error(name); }
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, name, timeout = 45000) {
  const end = Date.now() + timeout; let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`${name}: timed out (${JSON.stringify(last)})`);
}
function cli(exe, args, timeout = 45000) {
  const r = spawnSync(exe, args, { env, encoding: 'utf8', timeout, maxBuffer: 16 << 20 });
  return { status: r.status, stdout: r.stdout || '', stderr: r.stderr || '', error: r.error?.message };
}
const sha = (bytes) => createHash('sha256').update(bytes).digest('hex');
const manifest = path.join(state, 'ptyd-v1-terminals.json');
const browserCatalog = path.join(state, 'browser/tabs.json');
fs.copyFileSync(browserCatalog, path.join(out, 'seed-browser-tabs.json'));
// Whether the new serve resets the seeded catalog depends on the seed: a
// catalog the running version already rewrote is valid and must be kept.
let browserReset = false;
note('seedTerminals', JSON.parse(fs.readFileSync(manifest)).terminals.map((t) => ({ id: t.id, ws: t.ws, title: t.title, cwd: t.cwd, agent: t.agent })));
note('seedManifestSHA256', sha(fs.readFileSync(manifest)));
note('seedInventory', { state: fs.readdirSync(state).sort(), config: fs.readdirSync(config).sort() });
const removed = [];
function removeLocks(root) {
  for (const e of fs.readdirSync(root, { withFileTypes: true })) {
    const p = path.join(root, e.name);
    if (e.isDirectory()) removeLocks(p);
    else if (e.name.endsWith('.lock')) { fs.rmSync(p); removed.push(p); }
  }
}
removeLocks(state); removeLocks(config);
for (const p of ['loomd.pid', 'supervise']) { fs.rmSync(path.join(state, p), { recursive: true, force: true }); removed.push(path.join(state, p)); }
for (const p of ['loomd.log', 'ptyd.log']) fs.writeFileSync(path.join(state, p), '');
note('runtimeCleanup', { removed, truncatedLogs: ['loomd.log', 'ptyd.log'], keptManifest: sha(fs.readFileSync(manifest)) === result.seedManifestSHA256 });
note('oldVersion', JSON.parse(cli(old, ['version', '--json']).stdout));
note('oldBinarySHA256', sha(fs.readFileSync(old)));
note('fakeCLI', ['claude', 'codex', 'gemcc', 'dscc'].map((name) => ({ name, path: path.join(bin, name), absoluteOverlay: path.join(home, '.local/bin', name) })));
const help = cli(old, ['_supervise', '--help']);
const args = ['_supervise', '--port', '3432', '--token-file', path.join(state, 'token')];
if (scenario.startsWith('rollback-') && `${help.stdout}${help.stderr}`.includes('upgrade-grace')) args.push('--upgrade-grace', '3s');
note('supervisorCommand', [old, ...args]);
const log = fs.openSync(path.join(out, 'supervisor-stdio.log'), 'w');
const supervisor = spawn(old, args, { env, stdio: ['ignore', log, log] }); fs.closeSync(log);
supervisor.unref(); // Namespace teardown owns this child after the driver ends.
note('supervisorPID', supervisor.pid);
let token, device, credential, fingerprint, gatewayPort;
async function api(route, body, method = body ? 'POST' : 'GET', timeout = 45000) {
  const r = await fetch(`http://127.0.0.1:3432${route}`, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined, signal: AbortSignal.timeout(timeout) });
  const text = await r.text(); let data;
  try { data = JSON.parse(text); } catch { data = text; }
  return { status: r.status, body: data };
}
async function gateway(header, bytes) {
  const s = tls.connect({ host: '127.0.0.1', port: gatewayPort, rejectUnauthorized: false, minVersion: 'TLSv1.3' });
  let buffer = Buffer.alloc(0), ended = false, fault, wake;
  s.on('data', (b) => { buffer = Buffer.concat([buffer, b]); wake?.(); });
  s.on('error', (e) => { fault = e; wake?.(); });
  s.on('close', () => { ended = true; wake?.(); });
  s.setTimeout(45000, () => s.destroy(new Error('gateway timeout')));
  await new Promise((resolve, reject) => { s.once('secureConnect', resolve); s.once('error', reject); });
  const got = createHash('sha256').update(s.getPeerCertificate().raw).digest('base64url');
  if (got !== fingerprint) { s.destroy(); throw new Error('gateway certificate fingerprint mismatch'); }
  const next = async () => {
    for (;;) {
      const index = buffer.indexOf(10);
      if (index >= 0) { const line = buffer.subarray(0, index); buffer = buffer.subarray(index + 1); return JSON.parse(line.toString()); }
      if (fault) throw fault;
      if (ended) throw new Error('gateway ended before reply');
      await new Promise((r) => { wake = r; }); wake = undefined;
    }
  };
  s.write(JSON.stringify({ v: 1, device, token: credential, ...header }) + '\n');
  if (bytes) s.write(bytes);
  const reply = await next();
  if (!reply.ok) { s.destroy(); throw new Error(`gateway ${header.op}: ${JSON.stringify(reply)}`); }
  return { s, reply, next };
}
function procSnapshot() {
  const rows = [];
  for (const p of fs.readdirSync('/proc').filter((n) => /^\d+$/.test(n))) {
    try {
      const cmd = fs.readFileSync(`/proc/${p}/cmdline`, 'utf8').split('\0').filter(Boolean);
      if (cmd[1] === 'ptyd' || cmd[1] === 'serve' || cmd[1] === '_supervise' || cmd[0] === '/bin/sh' && cmd.includes('-c')) {
        rows.push({ pid: +p, exe: fs.readlinkSync(`/proc/${p}/exe`), command: cmd, start: fs.readFileSync(`/proc/${p}/stat`, 'utf8').split(') ')[1].split(' ')[19] });
      }
    } catch (e) { if (!['ENOENT', 'ESRCH'].includes(e.code)) throw e; }
  }
  return rows;
}
const servePID = () => Number(fs.readFileSync(path.join(state, 'loomd.pid'), 'utf8').split(' ')[0]);
const versionDirs = () => fs.readdirSync(versions).filter((n) => fs.statSync(path.join(versions, n)).isDirectory()).sort();
const synthetic = [];
let restored = [];
async function gatewayHealth() {
  const g = await gateway({ op: 'http' });
  const agent = new http.Agent();
  agent.createConnection = (_options, callback) => { callback(null, g.s); };
  try {
    return await new Promise((resolve, reject) => {
      const req = http.get({ host: '127.0.0.1', port: gatewayPort, path: '/api/health', agent, headers: { Authorization: `Bearer ${token}` } }, (res) => {
        let text = '';
        res.on('data', (b) => { text += b; });
        res.on('end', () => { try { resolve({ status: res.statusCode, body: JSON.parse(text) }); } catch (e) { reject(e); } });
        res.on('error', reject);
      });
      req.on('error', reject);
    });
  } finally { agent.destroy(); g.s.destroy(); }
}
async function collectOutput(id) {
  // A short raw WebSocket read through a browser page gives us the existing
  // stream buffer as well as fresh bytes, without relying on new-only search.
  // An old loomd takes ?t=; a current one only the page's cookie and page key (SEC-L5).
  return page.evaluate(`new Promise((resolve,reject)=>{const w=new WebSocket('ws://127.0.0.1:3432/api/terminals/${id}/io?t=${token}&pk='+(localStorage.getItem('loom.pageKey')||''));w.binaryType='arraybuffer';let text='';const timer=setTimeout(()=>{w.close();resolve(text)},700);w.onmessage=e=>{if(e.data instanceof ArrayBuffer)text+=new TextDecoder().decode(e.data)};w.onerror=()=>{clearTimeout(timer);w.close();reject(new Error('terminal websocket failed'))}})`);
}
let chrome, page;
async function browser() {
  if (page) return;
  chrome = await launchChrome([], { ...env, LOOM_CHROME: process.env.LOOM_CHROME });
  page = await connectPage(chrome.port);
  note('chromiumPID', chrome.proc.pid);
  await page.send('Page.enable');
  await page.send('Page.navigate', { url: `http://127.0.0.1:3432/?t=${token}` });
  await until(() => page.evaluate("document.documentElement.dataset.ready === '1'"), 'page ready');
}
async function outputProof(label) {
  await browser();
  const list = (await api('/api/terminals')).body;
  requireCheck(`${label}: restored user terminals alive`, restored.every((t) => list.some((x) => x.id === t.id && x.alive)), restored.map((t) => ({ id: t.id, alive: list.find((x) => x.id === t.id)?.alive })));
  for (const t of synthetic) {
    const output = await collectOutput(t.id);
    fs.writeFileSync(path.join(out, `${label}-${t.id}.txt`), output);
    const matches = [...output.matchAll(/REHEARSAL\s+(\d+)\s+(\d+)/g)].map((m) => ({ pid: +m[1], seq: +m[2] }));
    const last = matches.at(-1);
    const continuous = matches.every((m, i) => !i || m.seq === matches[i - 1].seq + 1);
    requireCheck(`${label}: ${t.id} alive and output continuous`, list.some((x) => x.id === t.id && x.alive) && last && continuous && (!t.last || last.pid === t.last.pid && last.seq > t.last.seq), { first: matches[0], last, lines: matches.length, previous: t.last });
    t.last = last;
  }
  return list;
}
// Under the supervisor of 1.0.9 the loomd link names the pushed binary and argo and argo-cli follow it.
function followsLoomd(label, installed) {
  const readlink = (p) => { try { return fs.readlinkSync(p); } catch { return null; } };
  const bin = path.dirname(argoLink);
  const seen = { loomd: readlink(links[1]), argo: readlink(argoLink), argoCLI: readlink(path.join(bin, 'argo-cli')) };
  requireCheck(`${label}: argo and argo-cli follow the loomd link`, seen.argo === 'loomd' && seen.argoCLI === 'loomd' && fs.realpathSync(links[1]) === fs.realpathSync(installed) && fs.realpathSync(argoLink) === fs.realpathSync(installed), seen);
}
async function upload(file, expected) {
  const bytes = fs.readFileSync(file), before = servePID(), started = Date.now();
  const previous = fs.realpathSync(currentLink());
  const g = await gateway({ op: 'upgrade', sha256: sha(bytes), size: bytes.length }, bytes);
  g.s.destroy(); note(`upload-${expected}`, { ...g.reply, bytes: bytes.length });
  const installed = g.reply.path;
  let rolledBack = false;
  await until(async () => {
    const pid = servePID();
    const exe = fs.readlinkSync(`/proc/${pid}/exe`);
    const r = await api('/api/health');
    if (pid === before || r.status !== 200) return false;
    if (exe === fs.realpathSync(old)) {
      rolledBack = fs.existsSync(path.join(state, 'supervise/events.jsonl')) && fs.readFileSync(path.join(state, 'supervise/events.jsonl'), 'utf8').includes('"kind":"rollback"');
      return rolledBack;
    }
    return exe === fs.realpathSync(installed);
  }, `serve after ${expected}`, 50000);
  const health = await gatewayHealth();
  const status = cli(rolledBack ? old : installed, ['status', '--json']);
  note(`after-${expected}`, { elapsedMS: Date.now() - started, servePID: servePID(), exe: fs.readlinkSync(`/proc/${servePID()}/exe`), link: fs.readlinkSync(currentLink()), versions: versionDirs(), health, status, statusText: cli(rolledBack ? old : installed, ['status']) });
  const intendedRollback = fakeBad;
  requireCheck(`${expected}: gateway health reports expected version`, health.status === 200 && health.body.version === (rolledBack ? result.oldVersion.version : g.reply.version), health);
  if (!rolledBack) check(`${expected}: CLI reports the running serve`, status.status === 0 && JSON.parse(status.stdout).serve.running && JSON.parse(status.stdout).serve.pid === servePID(), status);
  requireCheck(`${expected}: link and previous binary retained`, (rolledBack ? fs.realpathSync(startLink) === fs.realpathSync(old) : path.dirname(fs.realpathSync(argoLink)) === path.dirname(fs.realpathSync(installed))) && fs.existsSync(previous), { link: fs.readlinkSync(currentLink()), previous, previousExists: fs.existsSync(previous) });
  if (!rolledBack && path.basename(startLink) === 'loomd') followsLoomd(expected, installed);
  await outputProof(expected);
  requireCheck(`${expected}: same ptyd process`, procSnapshot().some((p) => p.pid === result.oldPTYD.pid && p.start === result.oldPTYD.start), procSnapshot());
  requireCheck(`${expected}: expected upgrade outcome`, rolledBack === intendedRollback, { rolledBack, intendedRollback });
  return installed;
}
try {
  // The old HTTP token is read only after starting our private supervisor;
  // gateway authentication always uses the newly paired sandbox device.
  token = fs.readFileSync(path.join(state, 'token'), 'utf8').trim();
  await until(async () => (await api('/api/health')).status === 200, 'old serve health');
  note('oldHealth', await api('/api/health'));
  const pairing = cli(old, ['pair', '--host', '127.0.0.1', '--no-qr']);
  const code = pairing.stdout.split('\n').find((l) => /^(?:argo1|loom1):/.test(l));
  if (!code) throw new Error(`old CLI pairing failed: ${pairing.stderr}`);
  const fields = code.split(':'); gatewayPort = Number(fields.at(-3)); fingerprint = fields.at(-2);
  let g = await gateway({ op: 'pair', secret: fields.at(-1), name: 'Upgrade rehearsal (sandbox)' });
  device = g.reply.device; credential = g.reply.token; g.s.destroy();
  note('newPairing', { device, gatewayPort, fingerprint, reusedSeedCredential: false });
  g = await gateway({ op: 'token' }); token = g.reply.token; g.s.destroy();
  g = await gateway({ op: 'control' }); note('oldHello', await g.next()); g.s.destroy();
  note('oldProcesses', procSnapshot());
  note('oldPTYD', procSnapshot().find((p) => p.command[1] === 'ptyd'));
  note('oldTerminalsBeforeRestore', await api('/api/terminals'));
  note('oldRestoreOffers', await api('/api/restore'));
  const workspaces = (await api('/api/workspaces')).body;
  note('workspaces', workspaces);
  // Restoration is an explicit user action, not an automatic ptyd restart.
  for (const ws of workspaces) note(`restore-${ws.id}`, await api('/api/restore', { ws: ws.id }));
  const afterRestore = await api('/api/terminals');
  note('oldTerminalsAfterRestore', afterRestore);
  restored = afterRestore.body;
  requireCheck('all four seed terminals restored', restored.length === result.seedTerminals.length && restored.every((t) => t.alive), restored.map((t) => ({ id: t.id, alive: t.alive })));
  const ws = workspaces.find((w) => w.roots?.length);
  if (!ws) throw new Error('seed has no workspace root');
  for (let i = 0; i < 2; i++) {
    const t = await api('/api/terminals', { ws: ws.id, cwd: ws.roots[0].path, title: `Upgrade rehearsal ${i + 1}`, command: ['/bin/sh', '-c', 'n=0; while :; do printf "REHEARSAL %s %s\\n" "$$" "$n"; n=$((n+1)); sleep 0.2; done'] });
    requireCheck('create synthetic terminal', t.status === 200, t);
    synthetic.push(t.body);
  }
  await outputProof('before');
  note('syntheticProcesses', procSnapshot());
  if (fakeBad) {
    const noport = scenario === 'rollback-noport';
    const bad = path.join(sb, 'bad-argo');
    // The gateway refuses a build older than the running one, so the stand-in is one build newer.
    const build = result.oldVersion.build + 1;
    fs.writeFileSync(bad, `#!/bin/sh\nif [ "$1" = version ]; then echo '{"version":"0.1.0-bad-${noport ? 'noport' : 'exit'}","commit":"rehearsal","ptyd":1,"build":${build}}'; exit 0; fi\n${noport ? 'exec sleep 120' : 'echo "REHEARSAL: intentional startup exit" >&2; exit 42'}\n`, { mode: 0o755 });
    await upload(bad, scenario);
    await until(() => fs.readFileSync(path.join(state, 'supervise/events.jsonl'), 'utf8').includes('"kind":"rollback"'), 'rollback event');
    note('supervise', await api('/api/supervise'));
  } else {
    // A managed but unused version makes missing gateway pruning observable.
    const canary = `0.0.0-rehearsal-unused-${sha(fs.readFileSync(path.join(sb, 'new/argo'))).slice(0, 8)}`;
    fs.mkdirSync(path.join(versions, canary));
    fs.copyFileSync(path.join(sb, 'new/argo'), path.join(versions, canary, 'loomd'));
    fs.chmodSync(path.join(versions, canary, 'loomd'), 0o755);
    note('pruneCanary', canary);
    const installed = await upload(path.join(sb, 'new/argo'), 'new-1');
    const warning = (await gatewayHealth()).body.warnings?.find((w) => w.component === 'browser');
    browserReset = !!warning;
    if (browserReset) {
      requireCheck('invalid browser catalog backed up with a readable warning', warning.message?.includes('浏览器标签记录无效') && warning.backup && fs.readFileSync(warning.backup).equals(fs.readFileSync(path.join(out, 'seed-browser-tabs.json'))) && (fs.statSync(warning.backup).mode & 0o777) === 0o600, warning);
      fs.copyFileSync(warning.backup, path.join(out, 'invalid-browser-tabs.json'));
      fs.chmodSync(path.join(out, 'invalid-browser-tabs.json'), 0o600);
      note('browserRecovery', warning);
    } else {
      const ids = (file) => { try { return JSON.parse(fs.readFileSync(file)).tabs.map((t) => t.id).sort(); } catch { return null; } };
      const seed = ids(path.join(out, 'seed-browser-tabs.json'));
      const kept = ids(browserCatalog);
      requireCheck('valid browser catalog kept across the upgrade', seed && JSON.stringify(seed) === JSON.stringify(kept), { seed, kept });
    }
    if (scenario === 'rollback-after-start') {
      await crashAfterStart(installed);
    } else {
      await readOldData(installed, workspaces);
      await screenshots(ws.id);
      if (scenario === 'supervisor-handover') {
        await handover(installed);
      } else {
        const second = await upload(path.join(sb, 'second/argo'), 'new-2');
        const running = procSnapshot().map((p) => path.dirname(p.exe)).filter((p) => path.dirname(p) === versions).map((p) => path.basename(p));
        const expected = [...new Set([path.basename(path.dirname(installed)), path.basename(path.dirname(second)), ...running])].sort();
        requireCheck('Prune retains current, previous and executing versions', JSON.stringify(versionDirs()) === JSON.stringify(expected), { actual: versionDirs(), expected, running });
        requireCheck('Prune removes unused managed version', !versionDirs().includes(canary), { canary, versions: versionDirs() });
      }
    }
    note('supervise', await api('/api/supervise'));
  }
  note('finished', new Date().toISOString());
} catch (e) { note('fatal', e.stack); process.exitCode = 1; }
finally {
  if (page) page.close();
  if (chrome) await chrome.close();
  note('namespaceProcessesAtExit', procSnapshot());
  save();
  if (result.checks.some((c) => !c.passed)) process.exitCode = 1;
}

async function readOldData(exe, workspaces) {
  // The history list reads every transcript of the overlaid ~/.claude and ~/.codex: 502 sessions took
  // 47 s on the 1.0.8 binary and 53-65 s on the candidate (2026-11-10), so a read gets 5 minutes and
  // its duration is recorded next to the result.
  async function read(route, category) {
    let r; const t0 = Date.now();
    try { r = await api(route, undefined, 'GET', 300000); } catch (e) { r = { status: 'error', body: { error: e.message } }; }
    const body = JSON.stringify(r.body);
    const record = { category, route, status: r.status, count: Array.isArray(r.body) ? r.body.length : undefined, bytes: Buffer.byteLength(body), ms: Date.now() - t0, error: r.status !== 200 ? r.body : undefined };
    result.reads.push(record); save(); console.log('READ', JSON.stringify(record));
    check(`read ${category}: ${route}`, r.status === 200, record);
    return r.body;
  }
  for (const [route, category] of [['/api/workspaces', '工作区'], ['/api/projects', '项目'], ['/api/agents/profiles', 'Agent profiles'], ['/api/roles', '团队角色'], ['/api/agents', 'Agent 列表'], ['/api/notify/targets', '通知目标'], ['/api/notify/status', '通知状态'], ['/api/digest', '日报'], ['/api/digest/settings', '日报配置'], ['/api/channels', '通道'], ['/api/quick-commands', '快捷命令'], ['/api/scheduled/tasks', '定时任务'], ['/api/usage/summary?days=7', '用量统计'], ['/api/sessions/search?q=loom&limit=10', '历史全文搜索']]) await read(route, category);
  const runs = new Set();
  for (const ws of workspaces) {
    const q = `?ws=${encodeURIComponent(ws.id)}`;
    for (const [route, category] of [['/api/agents', 'Agent 列表'], ['/api/sessions', '历史会话'], ['/api/agents/background', '后台会话'], ['/api/checkpoints', '检查点'], ['/api/checkpoints/settings', '检查点设置'], ['/api/browser/tabs', '浏览器标签'], ['/api/browser/settings', '浏览器配置']]) {
      const b = await read(route + q, category); if (route === '/api/agents' && Array.isArray(b)) for (const a of b) if (a.run) runs.add(a.run);
    }
    for (const root of ws.roots || []) {
      const params = `?ws=${encodeURIComponent(ws.id)}&path=${encodeURIComponent(root.path)}`;
      await read('/api/browse' + params, '目录授权/浏览');
      await read('/api/worktree-setup?repo=' + encodeURIComponent(root.path), '工作树初始化配置');
      await read('/api/worktree-setup/status' + params, '工作树初始化状态');
    }
    const r = cli(exe, ['browser', '--json', '--workspace', ws.id, 'downloads']);
    result.reads.push({ category: '浏览器下载记录 CLI', args: ['browser', '--json', '--workspace', ws.id, 'downloads'], status: r.status, stdout: r.stdout.slice(0, 3000), stderr: r.stderr }); save();
    check(`read browser downloads: ${ws.id}`, r.status === 0, r);
  }
  for (const t of result.seedTerminals) if (t.agent?.run) runs.add(t.agent.run);
  for (const run of runs) {
    await read(`/api/agents/${run}`, 'Agent 团队/任务/race');
    await read(`/api/agents/${run}/queue`, 'Agent 队列');
    await read(`/api/agents/${run}/ledger`, 'Agent 计划');
  }
  const tasks = cli(exe, ['task', 'list', '--json']);
  result.reads.push({ category: '任务 CLI', args: ['task', 'list', '--json'], status: tasks.status, stdout: tasks.stdout.slice(0, 6000), stderr: tasks.stderr }); save();
  check('read task list CLI', tasks.status === 0, tasks);
  // Race records are only queried when present in the seed; do not invent data.
  const taskDirs = path.join(state, 'races');
  note('raceData', { directory: taskDirs, exists: fs.existsSync(taskDirs) });
  if (fs.existsSync(taskDirs)) for (const f of fs.readdirSync(taskDirs).filter((n) => n.endsWith('.json'))) await read(`/api/tasks/race/${encodeURIComponent(f.slice(0, -5))}`, 'race 记录');
  // The seeded roots are folders; also read a real repository's default setup.
  await read('/api/worktree-setup?repo=' + encodeURIComponent(path.resolve(dir, '../..')), 'Git 工作树初始化配置');
}

async function screenshots(workspace) {
  await browser();
  const errors = [];
  page.on('Runtime.exceptionThrown', (e) => errors.push(e.exceptionDetails.text));
  await page.send('Runtime.enable');
  // Reload the new serve's web assets; the pre-upgrade page is only our
  // WebSocket observer and must not stand in for the upgraded UI.
  let loaded = false;
  page.on('Page.loadEventFired', () => { loaded = true; });
  await page.send('Page.reload', { ignoreCache: true });
  await until(async () => loaded && await page.evaluate("document.documentElement.dataset.ready === '1'"), 'upgraded page ready');
  await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(workspace)})`);
  await until(() => page.evaluate(`__loom.app.wsId === ${JSON.stringify(workspace)}`), 'workspace UI');
  await page.evaluate("import('/js/browser.js').then(m=>m.newBrowserPane({focus:false}))");
  if (browserReset) await until(() => page.evaluate("[...document.querySelectorAll('.toast')].some(x=>x.textContent.includes('浏览器标签记录无效'))"), 'browser recovery notice');
  for (const width of [1280, 900]) {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height: 900, deviceScaleFactor: 1, mobile: false });
    await sleep(200);
    const png = await page.send('Page.captureScreenshot', { format: 'png', captureBeyondViewport: false });
    fs.writeFileSync(path.join(out, `upgraded-${width}.png`), Buffer.from(png.data, 'base64'));
    note(`ui-${width}`, await page.evaluate(`({workspace:__loom.app.wsId,roots:(__loom.app.ws?.roots||[]).map(x=>x.path),tabs:[...document.querySelectorAll('[role=tab]')].map(x=>x.textContent),toasts:[...document.querySelectorAll('.toast')].map(x=>x.textContent),body:document.body.innerText.slice(0,3500)})`));
  }
  requireCheck(`new UI has ${browserReset ? 'one browser reset notice' : 'no browser reset notice'} and no error toast`, await page.evaluate(`document.querySelectorAll('.toast.err').length === 0 && [...document.querySelectorAll('.toast')].filter(x=>x.textContent.includes('浏览器标签记录无效')).length === ${browserReset ? 1 : 0}`), await page.evaluate("[...document.querySelectorAll('.toast')].map(x=>x.textContent)"));
  requireCheck('new UI has no runtime exceptions', errors.length === 0, errors);
  note('pageExceptions', errors);
}

// The real new binary, pushed to the real old supervisor, runs and answers; then serve crashes twice (SIGQUIT:
// a Go program dumps its goroutines and exits 2, which counts against the upgrade) and the supervisor rolls
// back to the previous binary. Every name the user types has to end up there, whichever version the
// rollback goes to, a 1.0.x binary that has never heard of argo included.
async function crashAfterStart(installed) {
  followsLoomd('before the crashes', installed);
  const events = path.join(state, 'supervise/events.jsonl');
  const rolledBackEvent = () => fs.existsSync(events) && fs.readFileSync(events, 'utf8').includes('"kind":"rollback"');
  let pid = servePID();
  for (let n = 1; n <= 2; n++) {
    requireCheck(`crash ${n}: the pushed binary is serving`, fs.realpathSync(`/proc/${pid}/exe`) === fs.realpathSync(installed), { pid, exe: fs.realpathSync(`/proc/${pid}/exe`) });
    process.kill(pid, 'SIGQUIT');
    await until(() => !fs.existsSync(`/proc/${pid}`), `serve ${pid} exits`);
    if (n === 1) {
      await until(async () => { const next = servePID(); return next !== pid && (await api('/api/health')).status === 200 && next; }, 'the pushed binary restarts and answers', 60000).then((next) => { pid = next; });
    }
  }
  await until(() => rolledBackEvent(), 'rollback event', 60000);
  await until(async () => { try { return fs.realpathSync(`/proc/${servePID()}/exe`) === fs.realpathSync(old) && (await api('/api/health')).status === 200; } catch { return false; } }, 'the previous binary serves again', 60000);
  const bin = path.dirname(argoLink);
  const where = Object.fromEntries(['loomd', 'argo', 'argo-cli'].map((name) => [name, fs.realpathSync(path.join(bin, name))]));
  requireCheck('after the rollback loomd, argo and argo-cli all run the previous binary', Object.values(where).every((p) => p === fs.realpathSync(old)), { previous: fs.realpathSync(old), where });
  const health = await gatewayHealth();
  requireCheck('after the rollback the previous version answers', health.status === 200 && health.body.version === result.oldVersion.version, health);
  await outputProof('rolled-back');
  requireCheck('rolled-back: same ptyd process', procSnapshot().some((p) => p.pid === result.oldPTYD.pid && p.start === result.oldPTYD.start), procSnapshot());
  note('supervise', await api('/api/supervise'));
}

async function handover(installed) {
  const before = procSnapshot();
  const identity = before.find((p) => p.pid === supervisor.pid);
  requireCheck('handover targets the exact old supervisor', identity?.exe === old && identity.command[1] === '_supervise', identity);
  const oldServe = servePID();
  note('handoverBefore', { supervisor: identity, serve: oldServe, ptyd: result.oldPTYD });
  process.kill(identity.pid, 'SIGTERM');
  await until(() => !fs.existsSync(`/proc/${identity.pid}`) && !fs.existsSync(`/proc/${oldServe}`), 'old supervisor and serve exit');
  requireCheck('handover SIGTERM leaves ptyd running', procSnapshot().some((p) => p.pid === result.oldPTYD.pid && p.start === result.oldPTYD.start), procSnapshot());
  const started = cli(installed, ['serve', '--daemon', '--port', '3432', '--token-file', path.join(state, 'token')]);
  requireCheck('new public CLI starts supervisor', started.status === 0, started);
  let status;
  await until(() => {
    const r = cli(installed, ['status', '--json']);
    if (r.status !== 0) return false;
    status = JSON.parse(r.stdout);
    return status.serve?.verified && status.supervisor?.verified && status.supervisor.pid !== identity.pid;
  }, 'new supervisor verified');
  const g = await gateway({ op: 'control' });
  const hello = await g.next(); g.s.destroy();
  const health = await gatewayHealth();
  requireCheck('existing paired device reconnects after handover', health.status === 200 && hello.version === health.body.version, { device, hello, health, rePaired: false });
  // The new supervisor rolls back nothing to the old name: argo is a link of its own and loomd goes.
  const own = await until(() => {
    const target = fs.readlinkSync(argoLink);
    return target !== 'loomd' && !fs.existsSync(links[1]) && target;
  }, 'argo link of its own and loomd gone', 60000);
  requireCheck('after the handover argo is a link of its own, argo-cli follows it and loomd is gone', path.basename(own) === 'argo' && path.dirname(fs.realpathSync(argoLink)) === path.dirname(fs.realpathSync(installed)) && fs.readlinkSync(path.join(path.dirname(argoLink), 'argo-cli')) === 'argo', { argo: own, argoCLI: fs.readlinkSync(path.join(path.dirname(argoLink), 'argo-cli')), loomdExists: fs.existsSync(links[1]) });
  await outputProof('handover');
  requireCheck('handover preserves ptyd identity', procSnapshot().some((p) => p.pid === result.oldPTYD.pid && p.start === result.oldPTYD.start), procSnapshot());
  note('handoverAfter', { status, hello, health, processes: procSnapshot(), pairing: 'existing sandbox device; no re-pair' });
}
