// Shared setup of the multi-host end-to-end scripts (U133/D41): a private HOME/XDG
// tree, ptyd and loomd processes started in it, and the native test channel
// (`/api/hosts/register`) that registers a daemon with the local serve's router
// the way the Mac shell does. Nothing here touches the user's own data.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { freePort, launchChrome, connectPage, connectNewPage } from './cdp.mjs';
import { RawWebSocket } from './raw-ws.mjs';
import { safePath } from './safe-path.mjs';
import { disposeAll, ownedTempDir, registerDisposer, registerProcess, signalIdentity, stopOwned, trackTestEnv } from './test-resources.mjs';

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
export const token = (seed) => (seed.repeat(64)).slice(0, 64);

export function createFixture({ binary, out, prefix = 'lmh-e2e-' }) {
  const runtime = ownedTempDir(prefix);
  const checks = [];
  const children = [];
  const childRecords = new Map();
  const environments = new Map();
  // Everything the script opened that owns an event-loop handle: the browser,
  // its CDP sockets and the register sockets. Cleanup runs after both a pass
  // and a failed check. Without it a failed run left them open and the process
  // sat on the runner's 900 s timeout instead of exiting (e2e hygiene).
  const closers = [];
  const track = (resource) => {
    if (resource && typeof resource.close === 'function') closers.push(resource);
    return resource;
  };
  // The test's browser and pages go through here so cleanup knows to close
  // them; a script must not create them directly (that was the leak).
  const launchBrowser = async (extraArgs = [], launchEnv = process.env) => track(await launchChrome(extraArgs, launchEnv));
  const openPage = async (chrome) => track(await connectPage(chrome.port));
  const openNewPage = async (chrome, url = 'about:blank') => track(await connectNewPage(chrome.port, url));
  const ok = (condition, label) => { assert.ok(condition, label); checks.push(label); console.log('✓ ' + label); };
  const wait = async (fn, label, ms = 20000) => {
    const end = Date.now() + ms;
    let last;
    while (Date.now() < end) {
      try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`timeout ${label}: ${JSON.stringify(last)}`);
  };

  function envFor(name) {
    const base = `${runtime}/${name}`;
    const env = {
      PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin`, HOME: `${base}/h`, SHELL: '/bin/bash',
      LANG: 'C.UTF-8', TERM: 'xterm-256color',
      XDG_CONFIG_HOME: `${base}/c`, XDG_STATE_HOME: `${base}/s`,
      XDG_DATA_HOME: `${base}/d`, XDG_CACHE_HOME: `${base}/k`, XDG_RUNTIME_DIR: `${base}/r`,
    };
    for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_DATA_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/work`]) {
      fs.mkdirSync(d, { recursive: true, mode: 0o700 });
    }
    const config = `${env.XDG_CONFIG_HOME}/loom`;
    fs.mkdirSync(config, { recursive: true, mode: 0o700 });
    // A normal serve must not race the sandbox's shared gateway port.
    fs.writeFileSync(`${config}/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }), { mode: 0o600 });
    for (const name2 of ['claude', 'codex', 'extcli', 'code', 'openvscode-server']) {
      fs.writeFileSync(`${base}/bin/${name2}`, '#!/bin/sh\nexit 0\n', { mode: 0o700 });
    }
    trackTestEnv(env);
    environments.set(env.XDG_STATE_HOME, env);
    return { name, base, env, config, work: `${base}/work` };
  }

  function start(env, argv, label) {
    trackTestEnv(env);
    environments.set(env.XDG_STATE_HOME, env);
    const log = fs.openSync(`${out}/${label}.log`, 'a', 0o600);
    const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
    fs.closeSync(log);
    children.push(child);
    const record = { env, identity: registerProcess(child, env), error: null,
      closed: new Promise(resolve => child.once('close', resolve)) };
    child.once('error', error => { record.error = error; });
    childRecords.set(child, record);
    return child;
  }
  async function stop(child) {
    if (!child) return;
    const record = childRecords.get(child);
    if (!record) throw new Error('cannot stop a child not owned by this fixture');
    const waitClosed = async () => {
      let timer;
      try { return await Promise.race([record.closed.then(() => true), new Promise(resolve => { timer = setTimeout(() => resolve(false), 3000); })]); }
      finally { clearTimeout(timer); }
    };
    if (child.exitCode === null && child.signalCode === null) {
      signalIdentity(record.identity, 'SIGTERM');
      if (!(await waitClosed())) {
        signalIdentity(record.identity, 'SIGKILL');
        if (!(await waitClosed())) throw new Error(`private child did not close: ${child.pid}`);
      }
    }
    await record.closed;
    if (record.error) throw record.error;
  }

  // One host: its ptyd and its loomd (`local` adds the desktop router).
  async function startHost(host, { local }) {
    start(host.env, ['ptyd'], `${host.name}-ptyd`);
    await wait(() => fs.existsSync(`${host.env.XDG_STATE_HOME}/loom/ptyd-v1.sock`), `${host.name} ptyd`);
    const port = await freePort();
    const tokenFile = `${host.base}/token`;
    fs.writeFileSync(tokenFile, host.token, { mode: 0o600 });
    const argv = ['serve', '--port', String(port), '--token-file', tokenFile, ...(local ? ['--local'] : [])];
    const proc = start(host.env, argv, `${host.name}-serve`);
    const base = `http://127.0.0.1:${port}`;
    await wait(async () => {
      if (proc.exitCode !== null) throw new Error(`${host.name} exited`);
      const r = await fetch(`${base}/api/health`, { headers: { Authorization: `Bearer ${host.token}` } });
      return r.ok;
    }, `${host.name} health`);
    host.base = base; host.port = port; host.serve = proc;
    return host;
  }

  async function command(sock, msg) {
    const id = `r-${Math.random().toString(36).slice(2)}`;
    const data = JSON.stringify({ ...msg, requestID: id });
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error(`register timeout ${msg.op}`)), 5000);
      const prior = sock.onmessage;
      sock.onmessage = (e) => {
        prior?.({ data: e.data });
        let m; try { m = JSON.parse(e.data); } catch { return; }
        if (m.type !== 'result' || m.requestID !== id) return;
        clearTimeout(timer);
        sock.onmessage = prior;
        if (!m.ok) reject(new Error(m.message || `${msg.op} failed`));
        else resolve(m);
      };
      sock.send(data);
    });
  }

  async function openRegister(host) {
    const ws = track(new RawWebSocket(`${host.base.replace('http', 'ws')}/api/hosts/register`, {
      headers: { Authorization: `Bearer ${host.token}`, Origin: host.base },
    }));
    await wait(() => ws.readyState === 1, 'register socket');
    return ws;
  }

  async function call(host, method, route, body) {
    const res = await fetch(`${host.base}${route}`, {
      method, headers: { Authorization: `Bearer ${host.token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${route} → ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  }

  // A project with one workspace, and optionally a terminal in it.
  async function project(host, name, dir, { terminal = false } = {}) {
    fs.mkdirSync(dir, { recursive: true });
    const created = await call(host, 'POST', '/api/projects', { name, path: dir });
    let term = null;
    if (terminal) {
      term = await call(host, 'POST', '/api/terminals', { ws: created.workspace.id, cwd: dir, context: 'root:' + dir, command: ['/bin/bash', '--noprofile', '--norc', '-i'], cols: 80, rows: 24 });
    }
    return { project: created.project, workspace: created.workspace, terminal: term };
  }

  const cleanup = registerDisposer(async () => {
    // Sockets and the browser first: they are what kept a failed run's event
    // loop alive. Each close is independent, so one failure cannot strand the
    // rest.
    let processesStopped = true;
    await disposeAll([
      ...closers.reverse().map(resource => () => resource.close()),
      ...children.reverse().map(child => () => stop(child)),
      ...[...environments.values()].map(env => async () => {
        const identities = [...childRecords.values()].filter(record => record.env.XDG_STATE_HOME === env.XDG_STATE_HOME).map(record => record.identity).filter(Boolean);
        try { await stopOwned(new Map(identities.map(identity => [identity.pid, identity])), env); }
        catch (error) { processesStopped = false; throw error; }
      }),
      () => { if (processesStopped) fs.rmSync(runtime, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 }); },
    ]);
  });

  return { runtime, checks, ok, wait, envFor, start, stop, startHost, command, openRegister, call, project, cleanup, token,
    track, launchBrowser, openPage, openNewPage };
}
