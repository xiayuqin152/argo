// One throwaway Loom world: a supervisor-owned loomd (the `serve --daemon`
// path, like the user's app), a ptyd, a Project with two Workspaces and four
// contexts, streaming shells, and fake Agent CLIs. Everything lives under
// private XDG directories inside the sandbox; HOME stays real only so the
// read-only ~/.claude overlay gives session search a realistic corpus.

import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';

export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
export const now = () => Date.now();

export function freePort() {
  return new Promise((resolve, reject) => {
    const s = net.createServer();
    s.once('error', reject);
    s.listen(0, '127.0.0.1', () => {
      const port = s.address().port;
      s.close(() => resolve(port));
    });
  });
}

function waitPort(port, timeoutMs) {
  const end = now() + timeoutMs;
  return new Promise((resolve, reject) => {
    const attempt = () => {
      if (now() > end) { reject(new Error(`端口 ${port} 在 ${timeoutMs} ms 内没有监听`)); return; }
      const s = net.connect(port, '127.0.0.1');
      s.once('connect', () => { s.destroy(); resolve(); });
      s.once('error', () => { s.destroy(); setTimeout(attempt, 100); });
    };
    attempt();
  });
}

export class World {
  constructor({ bin, base, env, log }) {
    this.bin = bin;
    this.base = base;
    this.env = env;
    this.log = log;
    this.port = 0;
    this.baseUrl = '';
    this.token = '';
    this.pids = { loomd: 0, ptyd: 0, supervisor: 0 };
    this.stateDir = '';
    this.project = null;
    this.workspaces = [];
    this.agents = [];      // [{run, terminal, cwd, ctx, ws, session, profile}]
    this.shells = [];      // [{id, ws, ctx, cwd, kind}]
    this.cli = null;
  }

  auth() { return { Authorization: `Bearer ${this.token}`, 'Content-Type': 'application/json' }; }

  async api(method, p, body, ok = [200]) {
    const res = await fetch(this.baseUrl + p, {
      method, headers: this.auth(),
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: AbortSignal.timeout(20000),
    });
    const text = await res.text();
    if (!ok.includes(res.status)) throw new Error(`${method} ${p}: HTTP ${res.status} ${text.slice(0, 300)}`);
    return text ? JSON.parse(text) : null;
  }

  async until(fn, what, ms = 20000) {
    const end = now() + ms;
    let last;
    while (now() < end) {
      try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${what}（${JSON.stringify(last)?.slice(0, 300)}）`);
  }

  runCli(args, extraEnv = {}) {
    return spawnSync(this.bin, args, { env: { ...this.env, ...extraEnv }, encoding: 'utf8', timeout: 60000 });
  }

  status() {
    const r = this.runCli(['status', '--json']);
    if (r.status !== 0) return null;
    try { return JSON.parse(r.stdout); } catch { return null; }
  }

  async start() {
    this.port = await freePort();
    this.baseUrl = `http://127.0.0.1:${this.port}`;
    this.stateDir = path.join(this.env.XDG_STATE_HOME, 'loom');
    fs.mkdirSync(this.stateDir, { recursive: true, mode: 0o700 });
    const started = this.runCli(['serve', '--daemon', '--port', String(this.port)]);
    if (started.status !== 0) throw new Error(`argo serve --daemon 失败：${(started.stderr || started.stdout || '').slice(0, 500)}`);
    // The port accepts before loomd is ready to answer authenticated calls;
    // obtain the token as soon as it exists, then hold the real health check.
    await waitPort(this.port, 30000);
    this.token = await this.until(() => {
      const tok = this.runCli(['token']);
      const token = tok.stdout.trim();
      return /^[0-9a-f]{64}$/.test(token) ? token : null;
    }, 'argo token', 15000);
    await this.until(async () => {
      const res = await fetch(`${this.baseUrl}/api/health`, { headers: this.auth(), signal: AbortSignal.timeout(3000) });
      return res.ok;
    }, 'Argo 健康检查', 30000);
    await this.refreshPids();
    this.log(`Argo ${this.pids.loomd} supervisor ${this.pids.supervisor} ptyd ${this.pids.ptyd} on ${this.baseUrl}`);
    return this;
  }

  async refreshPids() {
    const st = this.status();
    if (!st) throw new Error('argo status --json 失败');
    this.pids = {
      loomd: st.serve?.pid || 0,
      supervisor: st.supervisor?.pid || 0,
      ptyd: st.ptyd?.pid || 0,
    };
    return this.pids;
  }

  // The supervisor path the user's upgrade goes through: `loomd stop` ends
  // serve and the supervisor, ptyd keeps every terminal and Agent alive, then
  // a fresh `serve --daemon` reuses the same ptyd.
  async restart() {
    const before = { ...this.pids };
    const stopped = this.runCli(['stop']);
    if (stopped.status !== 0) throw new Error(`argo stop 失败：${(stopped.stderr || stopped.stdout || '').slice(0, 400)}`);
    await this.until(async () => {
      try { await fetch(`${this.baseUrl}/api/health`, { signal: AbortSignal.timeout(1000) }); return false; } catch { return true; }
    }, 'Argo 已停止', 20000);
    await sleep(400);
    const started = this.runCli(['serve', '--daemon', '--port', String(this.port)]);
    if (started.status !== 0) throw new Error(`argo serve --daemon 重启失败：${(started.stderr || started.stdout || '').slice(0, 500)}`);
    await this.until(async () => {
      try {
        const res = await fetch(`${this.baseUrl}/api/health`, { headers: this.auth(), signal: AbortSignal.timeout(3000) });
        return res.ok;
      } catch { return false; }
    }, 'Argo 重启后健康检查', 30000);
    await this.refreshPids();
    const after = { ...this.pids };
    this.log(`Argo 重启：serve ${before.loomd}→${after.loomd}，supervisor ${before.supervisor}→${after.supervisor}，ptyd ${before.ptyd}→${after.ptyd}`);
    return { before, after, ptydSame: before.ptyd === after.ptyd && !!after.ptyd };
  }

  // Fixtures --------------------------------------------------------------

  prepareFixtures({ home, fakeScript }) {
    const root = path.join(this.base, 'world');
    const names = ['alpha', 'beta', 'gamma', 'delta'];
    const roots = names.map((n) => path.join(root, n));
    const gitEnv = { ...this.env, GIT_AUTHOR_NAME: 'soak', GIT_AUTHOR_EMAIL: 'soak@example.com', GIT_COMMITTER_NAME: 'soak', GIT_COMMITTER_EMAIL: 'soak@example.com' };
    for (const [i, r] of roots.entries()) {
      fs.mkdirSync(path.join(r, 'pkg'), { recursive: true });
      fs.writeFileSync(path.join(r, 'README.md'), `# ${names[i]}\n\nSoak fixture repository ${names[i]}.\n`);
      fs.writeFileSync(path.join(r, 'pkg', 'main.go'), `package pkg\n\nfunc Soak${i}() int { return ${i} }\n`);
      const git = (...a) => spawnSync('git', ['-c', 'user.name=soak', '-c', 'user.email=soak@example.com', ...a], { cwd: r, env: gitEnv, encoding: 'utf8' });
      git('init', '-q', '-b', 'main');
      git('add', '.');
      git('commit', '-qm', 'init');
    }
    // Fake CLI wrapper: same interfaces loomd observes, no model, no network.
    // It belongs to this run's private base, never the repository tree.
    const cliDir = path.join(this.base, 'bin');
    fs.mkdirSync(cliDir, { recursive: true, mode: 0o700 });
    const cli = path.join(cliDir, 'soakcc');
    fs.writeFileSync(cli, `#!/bin/sh\nFAKE_NAME=soakcc FAKE_LOOMD=${JSON.stringify(path.resolve(this.bin))} exec node ${JSON.stringify(fakeScript)} "$@"\n`, { mode: 0o755 });
    fs.mkdirSync(path.join(this.env.XDG_CONFIG_HOME, 'loom'), { recursive: true, mode: 0o700 });
    fs.writeFileSync(path.join(this.env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
      gateway: { listen: '127.0.0.1:0' },
      ext: false,
      profiles: [{ name: 'SoakAgent', engine: 'claude', command: cli }],
    }), { mode: 0o600 });
    this.cli = cli;
    return { root, names, roots };
  }

  async createProjectAndWorkspaces(roots) {
    const made = await this.api('POST', '/api/projects', { name: 'Soak Monkey', path: roots[0] });
    this.project = made.project;
    for (const r of roots.slice(1)) await this.api('POST', `/api/projects/${this.project.id}/roots`, { path: r });
    const ws1 = await this.api('PUT', `/api/workspaces/${made.workspace.id}`, { name: 'soak-one', focus: [roots[0], roots[1]] });
    const ws2 = await this.api('POST', '/api/workspaces', { projectId: this.project.id, name: 'soak-two' });
    const ws2v = await this.api('PUT', `/api/workspaces/${ws2.id}`, { focus: [roots[2], roots[3]] });
    this.workspaces = [
      { id: ws1.id, name: 'soak-one', roots: [roots[0], roots[1]], contexts: [`root:${roots[0]}`, `root:${roots[1]}`] },
      { id: ws2v.id, name: 'soak-two', roots: [roots[2], roots[3]], contexts: [`root:${roots[2]}`, `root:${roots[3]}`] },
    ];
    return this.workspaces;
  }

  async createShells() {
    const specs = [
      { ws: 0, ctx: 0, kind: 'chatty' },
      { ws: 0, ctx: 1, kind: 'slow' },
      { ws: 0, ctx: 0, kind: 'quiet' },
      { ws: 1, ctx: 0, kind: 'chatty' },
      { ws: 1, ctx: 1, kind: 'slow' },
      { ws: 1, ctx: 1, kind: 'quiet' },
    ];
    for (const [i, s] of specs.entries()) {
      const ws = this.workspaces[s.ws];
      const cwd = ws.roots[s.ctx];
      const command = s.kind === 'chatty'
        ? ['sh', '-c', `i=0; while :; do i=$((i+1)); printf '\\033[3%dm soak chatty ${i} line of output for the scrollback buffer\\033[0m\\n' $((i%7)); sleep 0.2; done`]
        : s.kind === 'slow'
          ? ['sh', '-c', `i=0; while :; do i=$((i+1)); echo "soak slow ${i} $(date +%T)"; sleep 1; done`]
          : ['/bin/bash', '--norc', '--noprofile'];
      const t = await this.api('POST', '/api/terminals', {
        ws: ws.id, cwd, context: ws.contexts[s.ctx], command, cols: 120, rows: 32, title: `soak-shell-${i}`,
      });
      this.shells.push({ id: t.id, ws: ws.id, ctx: ws.contexts[s.ctx], cwd, kind: s.kind, index: i });
    }
    return this.shells;
  }

  async createAgents() {
    const plan = [
      { ws: 0, ctx: 0, count: 2 },
      { ws: 0, ctx: 1, count: 2 },
      { ws: 1, ctx: 0, count: 2 },
      { ws: 1, ctx: 1, count: 1 },
    ];
    let n = 0;
    for (const p of plan) {
      const ws = this.workspaces[p.ws];
      for (let k = 0; k < p.count; k++) {
        n++;
        const cwd = path.join(ws.roots[p.ctx], 'agents', `a${n}`);
        fs.mkdirSync(cwd, { recursive: true });
        const t = await this.api('POST', '/api/agents', {
          ws: ws.id, cwd, profile: 'SoakAgent', context: ws.contexts[p.ctx], cols: 110, rows: 32,
        });
        const run = t.agent.run;
        const detail = await this.until(async () => {
          const d = await this.api('GET', `/api/agents/${run}`);
          return d && d.terminal ? d : null;
        }, `Agent ${run} 团队视图`, 20000);
        const rec = { run, terminal: t.id, ws: ws.id, wsIndex: p.ws, ctx: ws.contexts[p.ctx], cwd, session: detail.session || '', profile: 'SoakAgent', generation: 0 };
        this.agents.push(rec);
      }
    }
    return this.agents;
  }

  async refreshAgentSession(rec) {
    try {
      const d = await this.api('GET', `/api/agents/${rec.run}`);
      if (d?.session) rec.session = d.session;
      if (d?.cwd) rec.cwd = d.cwd;
    } catch { /* a just-closed fork */ }
    return rec.session;
  }

  sendInput(terminal, text, user = true) {
    return this.api('POST', `/api/terminals/${terminal}/input`, { data: text, user });
  }

  async stop() {
    const st = this.status();
    const ptyd = st?.ptyd?.pid || this.pids.ptyd;
    try { this.runCli(['stop']); } catch { /* best effort */ }
    await sleep(300);
    if (ptyd) {
      try { process.kill(ptyd, 'SIGTERM'); } catch { /* already gone */ }
      for (let i = 0; i < 50; i++) {
        try { process.kill(ptyd, 0); } catch { break; }
        await sleep(100);
      }
      try { process.kill(ptyd, 'SIGKILL'); } catch { /* already gone */ }
    }
    // ptyd is expected to take its terminals and fake CLIs with it. Sweep by
    // this run's exact environment marker (never by process name) so a segment
    // leaves nothing behind for the next one in the same sandbox.
    await this.sweepMarked(3000);
    this.pids = { loomd: 0, ptyd: 0, supervisor: 0 };
  }

  async sweepMarked(graceMs) {
    const marker = `SOAK_MARK=${this.env.SOAK_MARK}`;
    const mine = new Set([process.pid, process.ppid]);
    const targets = () => {
      const out = [];
      let names;
      try { names = fs.readdirSync('/proc'); } catch { return out; }
      for (const e of names) {
        if (!/^\d+$/.test(e) || mine.has(Number(e))) continue;
        let env;
        try { env = fs.readFileSync(`/proc/${e}/environ`).toString(); } catch { continue; }
        if (!env.includes(marker)) continue;
        try {
          const stat = fs.readFileSync(`/proc/${e}/stat`).toString();
          if (stat.split(') ')[1]?.startsWith('Z ')) continue;
        } catch { /* raced with exit */ }
        out.push(Number(e));
      }
      return out;
    };
    for (const pid of targets()) { try { process.kill(pid, 'SIGTERM'); } catch { /* gone */ } }
    const end = Date.now() + graceMs;
    while (Date.now() < end && targets().length) await sleep(100);
    for (const pid of targets()) { try { process.kill(pid, 'SIGKILL'); } catch { /* gone */ } }
  }
}

