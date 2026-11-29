// Fixture for the perf bench: a few workspaces under a private directory, four
// streaming fake Agent CLIs and ordinary shells, plus the fake CLI executables
// and the config profiles that register them.
//
// Nothing here restores the live terminals: the seeded state is only the shape
// of the user's workspace list. Restoring would resume real native sessions.
import fs from 'node:fs';
import path from 'node:path';
import { spawnSync } from 'node:child_process';
import { createProjectFixture } from '../project-fixture.mjs';

const write = (p, s, mode = 0o644) => { fs.mkdirSync(path.dirname(p), { recursive: true }); fs.writeFileSync(p, s); if (mode !== 0o644) fs.chmodSync(p, mode); };

// The four load agents: rate is lines per 20 ms tick (50 ticks/s), ansi is
// colour/CR noise like a streaming CLI, and the last one bursts every 15 s.
const AGENTS = [
  { name: 'PerfAgent1', lines: 1, ansi: true, burst: false },
  { name: 'PerfAgent2', lines: 2, ansi: true, burst: false },
  { name: 'PerfAgent3', lines: 3, ansi: true, burst: false },
  { name: 'PerfAgent4', lines: 1, ansi: true, burst: true },
];

function agentScript({ lines, burst, name }, loomd) {
  return `#!/usr/bin/env python3
# Perf bench fake Agent CLI: a managed Claude run that never stops streaming.
# Python, not a shell loop: one process, no fork per line, so the output rate
# is the rate this file asks for even on a loaded dev machine.
import json, os, subprocess, sys, time

# The argo under test, by absolute path: an argo found on PATH can be the
# user's live install (or the previous ABAB round's binary).
FAKE_LOOMD = ${JSON.stringify(loomd)}
if not os.access(FAKE_LOOMD, os.X_OK):
    sys.stderr.write('perf fake Agent：Argo 不可执行：%s\\n' % FAKE_LOOMD)
    sys.exit(97)

sid = None
args = sys.argv[1:]
i = 0
while i < len(args):
    a = args[i]
    if a == '--session-id' and i + 1 < len(args):
        sid = args[i + 1]; i += 2; continue
    if a.startswith('--session-id='):
        sid = a.split('=', 1)[1]
    i += 1
if sid:
    try:
        subprocess.run([FAKE_LOOMD, 'hook'], input=json.dumps({
            'hook_event_name': 'SessionStart', 'source': 'startup', 'session_id': sid,
        }).encode(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=1)
    except Exception:
        pass

lines = ${lines}
burst = ${burst ? 'True' : 'False'}
out = sys.stdout
i = 0
burst_until = 0
while True:
    if burst and i % 750 == 0:
        burst_until = i + 100            # 2 s of +40 lines/tick ≈ 2000 lines/s
    extra = 40 if i < burst_until else 0
    for _ in range(lines + extra):
        n = i % 7
        if n == 0:
            out.write('\\x1b[36m\u2022\\x1b[0m \\x1b[2mReading\\x1b[0m internal/server/roles.go:%d \\x1b[2m(stream) chunk-%d\\x1b[0m\\n' % (i % 900, i))
        elif n == 1:
            out.write('\\x1b[36m\u23fa\\x1b[0m Bash(git status --short) \\x1b[2m[%02d/3]\\x1b[0m\\r' % (i % 3))
        elif n == 2:
            out.write('\\x1b[33m  \u23bf  running checks: go test ./internal/server/... (%d)\\x1b[0m\\n' % i)
        elif n == 3:
            out.write('\\x1b[36m\u273b\\x1b[0m Thinking\u2026 \\x1b[2mtoken-stream-%d-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\\x1b[0m\\n' % i)
        elif n == 4:
            out.write('\\x1b[32m+ func getRoles(w http.ResponseWriter, r *http.Request) {\\x1b[0m\\n')
        elif n == 5:
            out.write('\\x1b[31m- roles, custom, err := providers.LoadRoles()\\x1b[0m\\n')
        else:
            out.write('\\x1b[36m\u23fa\\x1b[0m Update(internal/server/roles.go) %d\\n' % i)
        i += 1
    out.flush()
    time.sleep(0.02)
`;
}

// A plain shell that prints a little, so one ordinary terminal also has a
// moving viewport next to the Agent terminals.
function shellScript() {
  return `#!/usr/bin/env python3
# An ordinary terminal next to the Agents: a slow build-log tick.
import sys, time
i = 0
while True:
    sys.stdout.write('\\x1b[2m[tick %s]\\x1b[0m build log line %d\\n' % (time.strftime('%H:%M:%S'), i))
    sys.stdout.flush()
    i += 1
    time.sleep(0.2)
`;
}

// `loomd` is the binary under test (absolute); the fake Agents call its hook directly.
export function writeFakeCLIs(binDir, loomd) {
  if (!loomd || !path.isAbsolute(loomd)) throw new Error('perf fake Agent 需要 Argo 的绝对路径，收到：' + loomd);
  fs.mkdirSync(binDir, { recursive: true });
  for (const a of AGENTS) write(path.join(binDir, a.name.toLowerCase()), agentScript(a, loomd), 0o755);
  write(path.join(binDir, 'perfshell'), shellScript(), 0o755);
  return AGENTS.map((a) => a.name.toLowerCase());
}

// bin/loomd for anything that still looks loomd up on PATH inside the run.
// A --out reused by the next ABAB round has the previous round's link: it is
// replaced, and a failure stops the run instead of leaving PATH to the live
// install.
export function linkLoomd(binDir, loomd) {
  const link = path.join(binDir, 'argo');
  fs.rmSync(link, { force: true });
  fs.symlinkSync(loomd, link);
}

// Add the perf profiles to ~/.config/loom/config.json without dropping the
// caller's keys (the seeded live config has a gateway listen address).
export function installProfiles(configPath) {
  let cfg = {};
  try { cfg = JSON.parse(fs.readFileSync(configPath, 'utf8')); } catch { cfg = {}; }
  const profiles = Array.isArray(cfg.profiles) ? cfg.profiles : [];
  const ours = AGENTS.map((a) => ({ name: a.name, engine: 'claude', command: a.name.toLowerCase() }));
  cfg.profiles = [...profiles.filter((p) => !ours.some((o) => o.name === p.name || o.command === p.command)), ...ours];
  write(configPath, JSON.stringify(cfg, null, 2), 0o600);
}

// Opt-in (run-perf --only webgl): a fourth workspace with more terminals than
// a page has WebGL contexts (16 in Chromium and WebKit). The first two stream
// like an Agent, the rest are idle shells; the bench shows each one once.
export async function setupManyTerminals({ api, outDir, n = 20, log = () => {} }) {
  const dir = path.join(outDir, 'fixture', 'd');
  fs.mkdirSync(dir, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: dir });
  write(path.join(dir, 'README.md'), '# perf d\n');
  const request = (p, body, method) => api(method || (body === undefined ? 'GET' : 'POST'), p, body);
  const ws = await createProjectFixture(request, 'perf-d', [dir], { focus: [dir] });
  const context = 'root:' + dir;
  const ids = [];
  for (let i = 0; i < n; i++) {
    const t = i < 2
      ? await api('POST', '/api/agents', { ws: ws.id, cwd: dir, profile: AGENTS[1].name, context, cols: 120, rows: 30 })
      : await api('POST', '/api/terminals', { ws: ws.id, cwd: dir, command: ['/bin/bash', '--norc', '--noprofile'], context, cols: 120, rows: 30, title: 'shell ' + i });
    if (!t?.id) throw new Error('terminal create failed: ' + JSON.stringify(t));
    ids.push(t.id);
  }
  const end = Date.now() + 30000;
  for (;;) {
    const list = await api('GET', `/api/terminals?ws=${encodeURIComponent(ws.id)}`);
    if ((list || []).filter((t) => t.alive).length >= n) break;
    if (Date.now() > end) throw new Error('many-terminal fixture did not come alive');
    await new Promise((r) => setTimeout(r, 200));
  }
  log(`fixture: workspace D with ${n} terminals (2 streaming)`);
  return { ws: ws.id, ctx: context, ids, streaming: ids.slice(0, 2), idle: ids.slice(2) };
}

export async function setupFixture({ api, outDir, log = () => {} }) {
  const root = path.join(outDir, 'fixture');
  const dirs = ['a', 'b', 'c', 'd'].map((n) => path.join(root, n));
  for (const d of dirs) {
    fs.mkdirSync(d, { recursive: true });
    spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: d });
    write(path.join(d, 'README.md'), `# perf ${path.basename(d)}\n`);
  }
  // createProjectFixture's callback is (path, body, method); `api` is
  // (method, path, body).
  const request = (p, body, method) => api(method || (body === undefined ? 'GET' : 'POST'), p, body);
  const wsA = await createProjectFixture(request, 'perf-a', [dirs[0]], { focus: [dirs[0]] });
  const wsB = await createProjectFixture(request, 'perf-b', [dirs[1]], { focus: [dirs[1]] });
  const wsC = await createProjectFixture(request, 'perf-c', [dirs[2]], { focus: [dirs[2]] });
  // D59 (tabWindow): 8 shells, one tab each, every one with a scrollback and a
  // closing marker, so "its screen is there" is one buffer check.
  const wsD = await createProjectFixture(request, 'perf-d', [dirs[3]], { focus: [dirs[3]] });
  const ctx = (i) => 'root:' + dirs[i];

  const agents = [];
  for (let i = 0; i < AGENTS.length; i++) {
    const t = await api('POST', '/api/agents', { ws: wsA.id, cwd: dirs[0], profile: AGENTS[i].name, context: ctx(0), cols: 120, rows: 30 });
    if (!t?.id) throw new Error('agent create failed: ' + JSON.stringify(t));
    agents.push(t.id);
  }
  // Ordinary terminals in the same workspace: one streaming shell and one
  // idle shell, so the sidebar and tab strip carry mixed rows.
  const shell = await api('POST', '/api/terminals', { ws: wsA.id, cwd: dirs[0], command: [path.join(outDir, 'bin', 'perfshell')], context: ctx(0), cols: 120, rows: 30, title: '构建日志' });
  const idle = await api('POST', '/api/terminals', { ws: wsA.id, cwd: dirs[0], command: ['/bin/bash', '--norc', '--noprofile'], context: ctx(0), cols: 120, rows: 30, title: 'shell' });
  // One agent and one shell in each switch target.
  const bAgent = await api('POST', '/api/agents', { ws: wsB.id, cwd: dirs[1], profile: AGENTS[0].name, context: ctx(1), cols: 120, rows: 30 });
  await api('POST', '/api/terminals', { ws: wsB.id, cwd: dirs[1], command: ['/bin/bash', '--norc', '--noprofile'], context: ctx(1), cols: 120, rows: 30, title: 'shell' });
  const cAgent = await api('POST', '/api/agents', { ws: wsC.id, cwd: dirs[2], profile: AGENTS[1].name, context: ctx(2), cols: 120, rows: 30 });
  await api('POST', '/api/terminals', { ws: wsC.id, cwd: dirs[2], command: ['/bin/bash', '--norc', '--noprofile'], context: ctx(2), cols: 120, rows: 30, title: 'shell' });

  const dTerms = [];
  for (let i = 0; i < 8; i++) {
    const t = await api('POST', '/api/terminals', { ws: wsD.id, cwd: dirs[3], command: ['/bin/bash', '--norc', '--noprofile'], context: ctx(3), cols: 120, rows: 30, title: 'd' + i });
    dTerms.push(t.id);
  }
  const dMark = (id) => `MARK-${id.slice(0, 8)}-END`;
  for (const id of dTerms) await api('POST', `/api/terminals/${id}/input`, { data: `PS1='$ '; seq -f "row %05g" 1 3000; echo ${dMark(id)}\r` });

  // Wait for every terminal to be alive before measuring anything.
  const want = { [wsA.id]: 6, [wsB.id]: 2, [wsC.id]: 2, [wsD.id]: 8 };
  const end = Date.now() + 30000;
  for (;;) {
    let ok = true;
    for (const [ws, n] of Object.entries(want)) {
      const list = await api('GET', `/api/terminals?ws=${encodeURIComponent(ws)}`);
      const alive = (list || []).filter((t) => t.alive);
      if (alive.length < n) ok = false;
    }
    if (ok) break;
    if (Date.now() > end) throw new Error('fixture terminals did not all come alive');
    await new Promise((r) => setTimeout(r, 200));
  }
  log(`fixture: 4 workspaces, ${agents.length} agent terminals + ${shell.id ? 2 : 0} shells in A, 2 terminals in B and C, 8 shells in D`);
  return {
    dirs, wsA: wsA.id, wsB: wsB.id, wsC: wsC.id, wsD: wsD.id,
    ctx: [ctx(0), ctx(1), ctx(2), ctx(3)],
    dTerms, dMarks: dTerms.map(dMark),
    agents,
    bAgent: bAgent.id, cAgent: cAgent.id,
    shell: shell.id, idle: idle.id,
    all: { [wsA.id]: [agents, shell.id, idle.id], [wsB.id]: [bAgent.id], [wsC.id]: [cAgent.id] },
  };
}
