// Focused production-path integration: real loomd window socket (/api/events,
// feed "browser") + the real events.js and browser-client.js. The native host
// is a raw WS fake; no mock-browser.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { RawWebSocket } from '../raw-ws.mjs';
import { pageEvents } from './events-harness.mjs';

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const until = async (fn, label, ms = 15000) => {
  const end = Date.now() + ms; let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch {} await sleep(50); }
  throw new Error('timeout ' + label + ' last=' + JSON.stringify(last));
};
const freePort = () => new Promise((resolve, reject) => {
  const s = net.createServer(); s.on('error', reject); s.listen(0, '127.0.0.1', () => { const p = s.address().port; s.close(() => resolve(p)); });
});

const readCmdline = (pid) => {
  try { return fs.readFileSync(`/proc/${pid}/cmdline`).toString('utf8').split('\0').filter(Boolean); }
  catch { return null; }
};
const readEnv = (pid) => {
  try {
    const out = {};
    for (const e of fs.readFileSync(`/proc/${pid}/environ`).toString('utf8').split('\0')) {
      const i = e.indexOf('='); if (i < 0) continue;
      const k = e.slice(0, i);
      if (k === 'HOME' || k === 'XDG_STATE_HOME') out[k] = e.slice(i + 1);
    }
    return out;
  } catch { return null; }
};
const readUid = (pid) => {
  try {
    const line = fs.readFileSync(`/proc/${pid}/status`, 'utf8').split('\n').find((x) => x.startsWith('Uid:'));
    return line ? Number(line.split(/\s+/)[1]) : null;
  } catch { return null; }
};
const alive = (pid) => {
  try { return fs.readFileSync(`/proc/${pid}/stat`, 'utf8').split(' ')[2] !== 'Z'; }
  catch { return false; }
};
const identityFor = (pid, bin, env) => {
  if (readUid(pid) !== process.getuid()) return null;
  const cmd = readCmdline(pid), own = readEnv(pid);
  if (!cmd || !own) return null;
  if (own.HOME !== env.HOME || own.XDG_STATE_HOME !== env.XDG_STATE_HOME) return null;
  return { pid, argv: cmd, HOME: own.HOME, XDG_STATE_HOME: own.XDG_STATE_HOME };
};
const verifyPtyd = (pid, bin, env) => {
  const id = identityFor(pid, bin, env);
  if (!id || id.argv.length !== 2 || id.argv[0] !== bin || id.argv[1] !== 'ptyd') return null;
  return id;
};
const verifyServe = (pid, bin, env, port) => {
  const id = identityFor(pid, bin, env);
  if (!id || id.argv.length < 4 || id.argv[0] !== bin || id.argv[1] !== 'serve' || !id.argv.includes('--port') || !id.argv.includes(String(port))) return null;
  return id;
};
const scanPtyd = (bin, env) => {
  const out = [];
  for (const name of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(name)) continue;
    const id = verifyPtyd(Number(name), bin, env);
    if (id) out.push(id);
  }
  return out;
};
const waitGone = async (pid, ms = 5000) => {
  const end = Date.now() + ms;
  while (Date.now() < end) { if (!alive(pid)) return true; await sleep(50); }
  return !alive(pid);
};
const stopExact = async (id, verify, label) => {
  const before = verify(id.pid);
  if (!before) return { pid: id.pid, skipped: 'identity changed before stop' };
  try { process.kill(id.pid, 'SIGTERM'); } catch (e) { if (e.code !== 'ESRCH') throw e; }
  if (await waitGone(id.pid)) return { pid: id.pid, stopped: 'SIGTERM' };
  const again = verify(id.pid);
  if (!again) return { pid: id.pid, skipped: 'identity changed before escalation' };
  try { process.kill(id.pid, 'SIGKILL'); } catch (e) { if (e.code !== 'ESRCH') throw e; }
  return { pid: id.pid, stopped: (await waitGone(id.pid, 3000)) ? 'SIGKILL' : 'still-alive' };
};

test('real argo events keep BrowserConnection scoped/connected and reject missing ws', { skip: !process.env.LOOM_TEST_BIN }, async (t) => {
  const bin = process.env.LOOM_TEST_BIN;
  const root = fs.mkdtempSync(path.join(process.env.TMPDIR || '/tmp', 'loom-real-events-'));
  const home = path.join(root, 'home'), state = path.join(root, 'state'), config = path.join(root, 'config'), cache = path.join(root, 'cache'), data = path.join(root, 'data'), runtime = path.join(root, 'runtime'), tmp = path.join(root, 'tmp');
  for (const d of [home, state, config, cache, data, runtime, tmp]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
  fs.mkdirSync(path.join(config, 'loom'), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(config, 'loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }), { mode: 0o600 });
  const env = { PATH: '/usr/bin:/bin', HOME: home, XDG_STATE_HOME: state, XDG_CONFIG_HOME: config, XDG_CACHE_HOME: cache, XDG_DATA_HOME: data, XDG_RUNTIME_DIR: runtime, TMPDIR: tmp, LANG: 'C.UTF-8' };
  const port = await freePort();
  const daemon = spawn(bin, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  const logs = []; daemon.stdout.on('data', (d) => logs.push(d.toString())); daemon.stderr.on('data', (d) => logs.push(d.toString()));
  const base = `http://127.0.0.1:${port}`;
  t.after(async () => {
    const stopped = [];
    const serveID = verifyServe(daemon.pid, bin, env, port);
    if (serveID) {
      const r = await stopExact(serveID, (pid) => verifyServe(pid, bin, env, port), 'serve');
      stopped.push({ kind: 'serve', ...r, root });
    } else {
      stopped.push({ kind: 'serve', pid: daemon.pid, skipped: 'identity changed or already gone', root });
    }
    const ptyds = scanPtyd(bin, env);
    for (const id of ptyds) {
      const r = await stopExact(id, (pid) => verifyPtyd(pid, bin, env), 'ptyd');
      stopped.push({ kind: 'ptyd', ...r, root });
    }
    const left = scanPtyd(bin, env);
    console.log('CLEANUP_RECEIPT ' + JSON.stringify({ root, bin, stopped, left: left.map((x) => x.pid) }));
    if (left.length) {
      throw new Error(`owned ptyd still alive after cleanup: ${left.map((x) => x.pid).join(',')} root=${root}`);
    }
    fs.rmSync(root, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  });
  console.log('FIXTURE_ROOT ' + root);
  const token = await until(() => { try { return fs.readFileSync(path.join(state, 'loom/token'), 'utf8').trim(); } catch { return null; } }, 'token');
  const authHeaders = { Authorization: `Bearer ${token}` };
  const api = async (route, method = 'GET', body) => {
    const r = await fetch(base + route, { method, headers: { ...authHeaders, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }) }, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw new Error(`${route} ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(async () => { try { return (await api('/api/health')).commit !== undefined; } catch { return false; } }, 'health');
  const projectPath = path.join(root, 'project'); fs.mkdirSync(projectPath, { recursive: true, mode: 0o700 });
  const created = await api('/api/projects', 'POST', { name: 'real-events', path: projectPath });
  assert.ok(created?.workspace?.id, 'real project/workspace created: ' + JSON.stringify(created));
  const wsId = created.workspace.id;
  // Fake native host over the real authenticated host WS.
  const host = new RawWebSocket(`ws://127.0.0.1:${port}/api/browser/host`, { headers: { Authorization: `Bearer ${token}`, Origin: base } });
  const hostMessages = [];
  host.onmessage = (m) => { try { hostMessages.push(JSON.parse(m.data)); } catch {} };
  await until(() => host.readyState === 1, 'host open');
  const hello = await until(() => hostMessages.find((m) => m.type === 'hello'), 'hello');
  host.send(JSON.stringify({ type: 'ready', protocol: 1, epoch: hello.epoch, revision: hello.revision }));
  await sleep(150);
  if (process.env.LOOM_TEST_FORCE_FAIL === '1') throw new Error('forced assertion/startup cleanup check');
  // Real BrowserConnection over the real window socket. LiveSocket needs a
  // DOM, so a small stand-in carries the same handlers over RawWebSocket with
  // Authorization injected only for this private test; events.js and
  // browser-client.js themselves are untouched.
  const events = [];
  const states = [];
  const urls = [], lives = [];
  const stripWs = (text) => {
    const m = JSON.parse(text);
    if (m.src === 'browser' && m.data && ['tabs', 'host', 'takeover'].includes(m.data.type)) delete m.data.ws;
    return JSON.stringify(m);
  };
  const live = (transform) => class RealLive {
    constructor(p, h) {
      urls.push(p); lives.push(this);
      this.h = h; this.state = 'connecting'; this.closed = false; this.cycle = { exhausted: false, reset() {} };
      this.ws = new RawWebSocket(`ws://127.0.0.1:${port}${p}`, { headers: { ...authHeaders, Origin: base }, transform });
      this.ws.onopen = () => { this.state = 'open'; h.onState?.('open', {}); h.onOpen?.(); };
      this.ws.onmessage = (e) => h.onText?.(JSON.parse(e.data));
      this.ws.onclose = () => { this.state = 'retry'; h.onState?.('retry', {}); };
    }
    get open() { return this.ws.readyState === 1; }
    send(m) { if (!this.open) return false; this.ws.send(typeof m === 'string' ? m : JSON.stringify(m)); return true; }
    retry() { return false; }
    close() { this.closed = true; this.ws.close(); }
  };
  const page = (transform) => pageEvents([{ file: 'browser-client.js', names: ['BrowserConnection'] }], { LiveSocket: live(transform) });
  const first = page();
  const connection = new first.BrowserConnection({ client: { hostID: 'self' }, ws: wsId, onMessage: (m) => events.push(m), onState: (s) => states.push(s) });
  try {
    connection.start();
    await until(() => states.some((s) => s.state === 'open'), 'real events open: ' + JSON.stringify(states));
    const initial = await until(() => events.find((m) => m.type === 'tabs'), 'initial real tabs event');
    assert.equal(initial.ws, wsId, 'initial event exact workspace');
    assert.deepEqual(urls, ['/api/events'], 'the browser feed rides the window socket');
    // Native tab mutation and host grant must arrive on the same connection.
    host.send(JSON.stringify({ type: 'adopt', epoch: hello.epoch, requestId: 'real-a1', provisional: 'real-p1', ws: wsId, url: 'https://real.example/', user: true }));
    let adopted;
    try { adopted = await until(() => hostMessages.find((m) => m.type === 'adopted'), 'real adopted'); }
    catch (e) { throw new Error(e.message + ' host=' + JSON.stringify(hostMessages) + ' logs=' + JSON.stringify(logs)); }
    assert.equal(adopted.ws, undefined); // adopted reply has no ws by contract
    const tabEvent = await until(() => events.find((m) => m.type === 'tabs' && m.tabs.some((x) => x.id === adopted.tab.id)), 'real tab mutation');
    assert.equal(tabEvent.ws, wsId);
    host.send(JSON.stringify({ type: 'grant', epoch: hello.epoch, token: 'real-grant', workspace: wsId }));
    const hostEvent = await until(() => events.find((m) => m.type === 'host' && m.host.available === true), 'real host mutation');
    assert.equal(hostEvent.ws, wsId);
    assert.ok(states.some((s) => s.state === 'open') && !connection.blocked, 'same connection remains open after mutations');
    // Negative: strip emitted ws from the first scoped event; the production
    // client must stop instead of accepting an unscoped event.
    const second = page(stripWs);
    const broken = new second.BrowserConnection({ client: { hostID: 'self' }, ws: wsId, onState: (s) => states.push(s) });
    broken.start();
    await until(() => broken.blocked, 'missing-ws event rejected: ' + JSON.stringify({ state: broken.state }));
    broken.close();

  } finally {
    connection.close();
    for (const l of lives) l.close();
    host.close();
  }
});
