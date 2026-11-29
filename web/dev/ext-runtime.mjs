// Real loomd for isolated E2E tests: private HOME/XDG, random loopback ports, fake CLIs only.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import http from 'node:http';
import { spawn, spawnSync } from 'node:child_process';
import { seed } from './seed.mjs';
import { freePort } from './cdp.mjs';
import { safePath } from './safe-path.mjs';
import { installVSCode, loomdBinary, trackTestEnv, recordOwned, stopOwned, disposeAll } from './e2e-args.mjs';
import { registerProcess } from './test-resources.mjs';

export async function startExtRuntime(argv) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-ext-real-'));
  const bin = path.join(home, 'bin');
  fs.mkdirSync(bin, { recursive: true, mode: 0o755 });
  const env = {};
  for (const [k, v] of Object.entries(process.env)) if (!/^(LOOM_|ARGO_|ORCA_|AGENTDESK_|VSCODE_|ELECTRON_|CLAUDE_|CODEX_|XDG_|.*[Pp][Rr][Oo][Xx][Yy]$)/.test(k)) env[k] = v;
  Object.assign(env, {
    PATH: safePath(bin),
    HOME: home,
    XDG_CONFIG_HOME: path.join(home, '.config'),
    XDG_STATE_HOME: path.join(home, '.local/state'),
    XDG_CACHE_HOME: path.join(home, '.cache'),
    XDG_DATA_HOME: path.join(home, '.local/share'),
    XDG_RUNTIME_DIR: path.join(home, 'run'),
    LOOM_CLI_PATH: path.join(home, 'detector-empty'),
    SHELL: '/bin/bash',
  });
  for (const dir of [env.XDG_RUNTIME_DIR, env.LOOM_CLI_PATH, path.join(env.XDG_CONFIG_HOME, 'loom')]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  // The detector and any terminal may only find our stand-ins.
  for (const name of ['claude', 'codex', 'gemini', 'agy', 'traex']) fs.writeFileSync(path.join(bin, name), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  fs.writeFileSync(path.join(bin, 'fakeagent'), `#!/usr/bin/python3
import os, sys, tty
if '--version' in sys.argv:
    print('fakeagent 1.0'); sys.exit(0)
tty.setraw(0)
file = os.path.join(os.environ['HOME'], 'agent-input-' + os.environ['LOOM_RUN_ID'])
with open(file, 'wb', buffering=0) as out:
    print('FAKE-AGENT-READY', flush=True)
    while True:
        data = os.read(0, 4096)
        if not data: break
        out.write(data)
`, { mode: 0o755 });
  fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'FakeAgent', command: 'fakeagent', engine: 'claude' }] }), { mode: 0o600 });
  trackTestEnv(env, { root: home });
  const loomd = loomdBinary(argv, bin);
  let proc, bridge, fakeHost = null, bridgeScope = '', bridgeRoot = '', closed = false;
  const log = [];
  const pending = new Map();
  let nextID = 0;
  const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 15000 });
  const rejectPending = (message) => {
    for (const p of pending.values()) { clearTimeout(p.timer); p.reject(new Error(message)); }
    pending.clear();
  };
  const close = async () => {
    if (closed) return;
    closed = true;
    bridge?.destroy(); bridge = null; bridgeScope = ''; bridgeRoot = '';
    rejectPending('测试 bridge 已关闭');
    const owned = recordOwned(env);
    const exited = !proc || proc.pid === undefined || proc.exitCode !== null || proc.signalCode !== null
      ? Promise.resolve() : new Promise((resolve) => proc.once('exit', resolve));
    await disposeAll([
      async () => {
        if (!fakeHost) return;
        const srv = fakeHost; fakeHost = null;
        if (!srv.listening) return;
        srv.closeAllConnections?.();
        await new Promise((resolve) => srv.close(resolve));
      },
      async () => { await stopOwned(owned, env); await exited; },
      () => fs.rmSync(home, { recursive: true, force: true }),
    ]);
  };
  try {
    const tarball = process.env.LOOM_VSCODE_TARBALL || '/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz';
    if (!fs.existsSync(tarball)) {
      throw new Error('缺少 openvscode-server tarball：' + tarball + '（设置 LOOM_VSCODE_TARBALL）');
    }
    installVSCode(loomd, env, tarball);
    const vscodeState = path.join(env.XDG_STATE_HOME, 'loom/vscode');
    fs.mkdirSync(vscodeState, { recursive: true, mode: 0o700 });
    fakeHost = http.createServer((_req, res) => {
      res.setHeader('Content-Type', 'text/html; charset=utf-8');
      res.end('<!doctype html><meta charset="utf-8"><title>Argo isolated VS Code fixture</title><p>Isolated VS Code protocol fixture</p>');
    });
    fakeHost.keepAliveTimeout = 0;
    await new Promise((resolve, reject) => {
      const onError = (e) => { fakeHost.off('listening', onListen); reject(e); };
      const onListen = () => { fakeHost.off('error', onError); resolve(); };
      fakeHost.once('error', onError);
      fakeHost.once('listening', onListen);
      fakeHost.listen(path.join(vscodeState, 'server.sock'));
    });
    const roots = seed(home);
    const port = await freePort(), base = `http://127.0.0.1:${port}`;
    proc = spawn(loomd, ['serve', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
    registerProcess(proc, env);
    let output = '';
    proc.stdout.on('data', (d) => { output += d; }); proc.stderr.on('data', (d) => { output += d; });
    proc.on('error', (e) => { output += e.message; });
    const token = run('token').stdout.trim();
    const headers = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json', Origin: base };
    const api = async (method, p, body) => {
      const r = await fetch(base + p, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
      const text = await r.text();
      if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
      return text ? JSON.parse(text) : null;
    };
    let pageAuth = null;
    const page = async () => {
      if (pageAuth) return pageAuth;
      const r = await fetch(`${base}/?t=${token}`, { redirect: 'manual', headers: { 'Sec-Fetch-Site': 'none' } });
      const loc = r.headers.get('location') || '';
      const key = new URLSearchParams(new URL(loc, base).hash.slice(1)).get('loom-key');
      const setCookie = r.headers.getSetCookie?.() || [r.headers.get('set-cookie') || ''];
      const cookie = (setCookie[0] || '').split(';')[0];
      if (!key || !cookie.includes('=')) throw new Error(`页面会话建立失败：${r.status} ${loc}`);
      pageAuth = { cookie, key };
      return pageAuth;
    };
    const pageApi = async (method, p, body) => {
      const s = await page();
      const r = await fetch(base + p, {
        method,
        headers: { Cookie: s.cookie, Origin: base, 'Sec-Fetch-Site': 'same-origin', 'X-Loom-Session': s.key, 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      const text = await r.text();
      if (!r.ok) throw new Error(`page ${method} ${p}: ${r.status} ${text}`);
      return text ? JSON.parse(text) : null;
    };
    let ready = false;
    for (let i = 0; i < 200; i++) {
      if (proc.exitCode !== null) throw new Error('argo exited: ' + output);
      try { await api('GET', '/api/health'); ready = true; break; } catch { await new Promise((r) => setTimeout(r, 50)); }
    }
    if (!ready) throw new Error('argo not ready: ' + output);
    const connectBridge = async (_ws, root, workspaceFile) => {
      if (!workspaceFile || !path.isAbsolute(workspaceFile)) throw new Error('connectBridge 需要页面实际 iframe 的 workspaceFile');
      if (bridge && !bridge.destroyed && bridgeScope === workspaceFile && bridgeRoot === root) return bridge;
      if (bridge) { bridge.destroy(); bridge = null; }
      rejectPending('测试 bridge 已按新 scope 重连');
      bridge = net.createConnection(path.join(env.XDG_STATE_HOME, 'loom/vscode/bridge.sock'));
      await new Promise((resolve, reject) => { bridge.once('connect', resolve); bridge.once('error', reject); });
      let buf = '';
      bridge.on('data', (d) => { buf += d; let i; while ((i = buf.indexOf('\n')) >= 0) {
        const m = JSON.parse(buf.slice(0, i)); buf = buf.slice(i + 1);
        log.push({ ...m, context: 'root:' + root, delivered: true });
        const p = pending.get(m.id);
        if (p) { pending.delete(m.id); clearTimeout(p.timer); m.error ? p.reject(new Error(m.error)) : p.resolve(m.result); }
      } });
      bridgeScope = workspaceFile; bridgeRoot = root;
      bridge.write(JSON.stringify({ type: 'hello', workspaceFile, folders: [root] }) + '\n');
      return bridge;
    };
    return { home, roots, env, info: { port, token }, base, api, pageApi, run, close, connectBridge, bridgeLog: log,
      requestBridge: (message) => new Promise((resolve, reject) => {
        if (!bridge || bridge.destroyed) { reject(new Error('测试 bridge 未连接')); return; }
        const id = ++nextID;
        const timer = setTimeout(() => { pending.delete(id); reject(new Error('测试 bridge 超时')); }, 10000);
        pending.set(id, { resolve, reject, timer });
        bridge.write(JSON.stringify({ ...message, id }) + '\n');
      }),
      agentHook: (agent, name, extra = {}) => {
        const id = agent.agent.run;
        const manifest = JSON.parse(fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/sessions', id, 'manifest.json'), 'utf8'));
        const result = spawnSync(loomd, ['hook'], { env: { ...env, LOOM_RUN_ID: id, LOOM_LAUNCH_ID: manifest.launch_id }, input: JSON.stringify({ hook_event_name: name, session_id: manifest.root_session_id, ...extra }), encoding: 'utf8', timeout: 10000 });
        if (result.status !== 0) throw new Error('假 Agent hook 失败：' + result.stderr);
      },
      sendBridge: (message) => {
        if (!bridge || bridge.destroyed) throw new Error('测试 bridge 未连接');
        return bridge.write(JSON.stringify(message) + '\n');
      } };
  } catch (e) { await close(); throw e; }
}
