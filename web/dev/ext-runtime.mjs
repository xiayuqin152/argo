// Real loomd for isolated E2E tests: private HOME/XDG, random loopback ports, fake CLIs only.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import { seed } from './seed.mjs';
import { freePort } from './cdp.mjs';
import { safePath } from './safe-path.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned, disposeAll, HOOK_RELAY_SCRIPT, sendAgentHookSync } from './e2e-args.mjs';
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
  trackTestEnv(env, { root: home });
  const loomd = loomdBinary(argv, bin);
  fs.writeFileSync(path.join(bin, 'fakeagent'), `#!/usr/bin/python3
import os, subprocess, sys, tty
if '--version' in sys.argv:
    print('fakeagent 1.0'); sys.exit(0)
subprocess.Popen([${JSON.stringify(process.execPath)}, ${JSON.stringify(HOOK_RELAY_SCRIPT)}, ${JSON.stringify(loomd)}], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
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
  let proc, closed = false;
  const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 15000 });
  const close = async () => {
    if (closed) return;
    closed = true;
    const owned = recordOwned(env);
    const exited = !proc || proc.pid === undefined || proc.exitCode !== null || proc.signalCode !== null
      ? Promise.resolve() : new Promise((resolve) => proc.once('exit', resolve));
    await disposeAll([
      async () => { await stopOwned(owned, env); await exited; },
      () => fs.rmSync(home, { recursive: true, force: true }),
    ]);
  };
  try {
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
    return { home, roots, env, info: { port, token }, base, api, pageApi, run, close,
      agentHook: (agent, name, extra = {}) => {
        const id = agent.agent.run;
        const manifest = JSON.parse(fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/sessions', id, 'manifest.json'), 'utf8'));
        const result = sendAgentHookSync(env.XDG_STATE_HOME, id, { hook_event_name: name, session_id: manifest.root_session_id, ...extra }, 10000);
        if (result.status !== 0) throw new Error('假 Agent hook 失败：' + result.stderr);
      },
    };
  } catch (e) { await close(); throw e; }
}
