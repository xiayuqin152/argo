#!/usr/bin/env node
// Soak / stress run: real loomd + ptyd (+ optional real Chromium page) with a
// private HOME, random loopback port, fake CLIs and no network or model.
//
//   node web/dev/soak.mjs --bin /path/to/loomd [--out DIR] [options]
//
// What it does, in order (D = --duration):
//   warm    (first ~8% of D)  steady load only: --terminals output terminals,
//                             --agents fake Agents that keep sending hook
//                             events and transcript records, a few attached
//                             viewers that acknowledge output like the page.
//   churn   (until ~60% of D) --churn rounds each of create/delete Agent,
//                             terminal and workspace, spread over the window.
//   flood   one --flood-mib output into one terminal while an input-echo probe
//                             and /api/health measure latency.
//   settle  (rest, >= 25% of D) steady load again. Whatever the churn and the
//                             flood allocated must be given back by now.
// Every --sample seconds it records loomd/ptyd RSS, goroutines (loomd's and
// ptyd's LOOM_DEBUG_PPROF socket), fds, Go heap, state-directory size, live
// processes of the run and, with --chrome, page JS heap / DOM nodes / event
// listeners. Output (in --out): samples.csv, flood.csv, perf.json, trend.json,
// summary.md, profiles/ (heap + goroutine at the end of warm and of the run),
// events.log. Exit status 1 when a metric grew, a request failed or processes
// were left behind.
//
// 3000 transcripts are written before loomd starts (--sessions) to time the
// history list, the full-text search and the startup warm-up.
//
// --session-mode opens a managed conversation and rolls a full page of
// synthetic history forward. It includes the Chromium checks from --chrome.
// --smoke is the 3-minute CI profile (8 terminals, 3 agents, 20 rounds, 64 MiB,
// 300 transcripts, 5 s samples). Any option still overrides it.
//
// Options (defaults for the full run): --duration 30m  --terminals 30
//   --agents 10  --churn 200 (or --churn-agents/--churn-terminals/
//   --churn-workspaces N)  --flood-mib 1024  --sessions 3000  --sample 30
//   --viewers 8  --chrome (needs LOOM_CHROME)  --keep (keep the private dir)
import { spawn, spawnSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { CHAT_WINDOW } from '../js/agent-chat-model.js';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { RawWebSocket } from './raw-ws.mjs';
import { fakeCLI } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { analyze, growing, measureState, table } from './soak-trend.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const has = (k) => argv.includes(k);
const opt = (k, d) => (has(k) ? argv[argv.indexOf(k) + 1] : d);
const SMOKE = has('--smoke');
const parseDuration = (s) => {
  const m = /^(\d+(?:\.\d+)?)(s|m|h)?$/.exec(String(s));
  if (!m) throw new Error(`--duration 无法解析：${s}`);
  return Number(m[1]) * { s: 1, m: 60, h: 3600, undefined: 1 }[m[2]];
};
const int = (k, d) => {
  const v = Number(opt(k, d));
  if (!Number.isSafeInteger(v) || v < 0) throw new Error(`${k} 需要非负整数`);
  return v;
};
const churnAll = int('--churn', SMOKE ? 20 : 200);
const cfg = {
  bin: opt('--bin'),
  out: path.resolve(opt('--out', `/tmp/argo-soak-${new Date().toISOString().replace(/[:.]/g, '-')}`)),
  duration: parseDuration(opt('--duration', SMOKE ? '3m' : '30m')),
  terminals: int('--terminals', SMOKE ? 8 : 30),
  agents: int('--agents', SMOKE ? 3 : 10),
  churnAgents: int('--churn-agents', churnAll),
  churnTerminals: int('--churn-terminals', churnAll),
  churnWorkspaces: int('--churn-workspaces', churnAll),
  floodMiB: int('--flood-mib', SMOKE ? 64 : 1024),
  sessions: int('--sessions', SMOKE ? 300 : 3000),
  sample: int('--sample', SMOKE ? 5 : 30),
  viewers: int('--viewers', SMOKE ? 3 : 8),
  chrome: has('--chrome') || has('--session-mode'),
  sessionMode: has('--session-mode'),
  keep: has('--keep'),
};
if (!cfg.bin) { console.error('需要 --bin <Argo 可执行文件>（先 go build -o /tmp/argo ./cmd/loomd；不要覆盖仓库根目录被跟踪的 Argo）'); process.exit(2); }
if (cfg.sessionMode && cfg.agents === 0) throw new Error('--session-mode 至少需要一个 Agent');
if (cfg.sample < 1 || cfg.duration < 1) throw new Error('sample 和 duration 必须大于 0');
cfg.bin = fs.realpathSync(cfg.bin);
if (cfg.chrome && !process.env.LOOM_CHROME) { console.error('--chrome 需要 LOOM_CHROME=<chrome-headless-shell>'); process.exit(2); }
fs.mkdirSync(path.join(cfg.out, 'profiles'), { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const now = () => Date.now();
const runId = crypto.randomBytes(4).toString('hex');
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `argo-soak-${runId}-`)));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const STATE = path.join(base, 'state');
const DATA = path.join(base, 'data');
for (const d of [HOME, BIN, STATE, DATA, path.join(base, 'config', 'loom'), path.join(base, 'cache'), path.join(base, 'run')]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
provideRipgrep(HOME); // the conversation search runs ripgrep; the daemon must not download one
const env = { PATH: safePath(BIN), HOME, LANG: 'C.UTF-8', TZ: process.env.TZ || 'UTC', TERM: 'xterm-256color', SHELL: '/bin/bash' };
Object.assign(env, {
  XDG_STATE_HOME: STATE, XDG_DATA_HOME: DATA, XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, LOOM_DEBUG_PPROF: '1', SOAK_MARK: runId,
});
const stateDir = path.join(STATE, 'loom');

const logFile = fs.openSync(path.join(cfg.out, 'events.log'), 'a');
const log = (msg) => {
  const line = `${new Date().toISOString()} ${msg}`;
  fs.writeSync(logFile, line + '\n');
  console.log(line);
};
const problems = [];
const problem = (msg) => { problems.push(msg); log('问题：' + msg); };

// ---------------------------------------------------------------- fixtures

fs.symlinkSync(cfg.bin, path.join(BIN, 'argo'));
// A Claude stand-in: hook events and transcript records like the real CLI
// writes, one turn every SOAK_PERIOD seconds. No model, no network.
const agentScript = (loop) => fakeCLI(path.resolve(cfg.bin), `#!/bin/sh
if [ "$1" = --version ]; then echo 'soak fixture (Claude Code)'; exit 0; fi
if [ "$1" = agents ]; then printf '[]\\n'; exit 0; fi
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
P="$HOME/.claude/projects/$(printf %s "$PWD" | sed 's/[^A-Za-z0-9]/-/g')"
mkdir -p "$P"
T="$P/$sid.jsonl"
seq=0
now() { date -u +%Y-%m-%dT%H:%M:%S.000Z; }
hook() { printf '{"hook_event_name":"%s","session_id":"%s","transcript_path":"%s","cwd":"%s"%s}' "$1" "$sid" "$T" "$PWD" "$2" | "$LOOMD" hook; }
rec() { seq=$((seq+1)); printf '{"type":"%s","sessionId":"%s","cwd":"%s","timestamp":"%s","uuid":"%s-%s","message":%s}\\n' "$1" "$sid" "$PWD" "$(now)" "$sid" "$seq" "$2" >> "$T"; }
hook SessionStart ',"source":"startup"'
echo "soak agent ready"
${loop}
exec sleep 100000
`);
// Start with a full window in chat mode, so the baseline already includes
// the live DOM. Nonpositive turns seed the same records without hooks.
const steadyLoop = `i=${cfg.sessionMode ? -Math.ceil(CHAT_WINDOW / 3) : 0}
while :; do
  i=$((i+1))
  rec user '{"role":"user","content":"turn '$i' please run the checks"}'
  if [ "$i" -gt 0 ]; then
    hook UserPromptSubmit ',"prompt":"turn '$i'"'
    printf '\\033[36msoak agent turn %s: working\\033[0m\\n' "$i"
    hook PreToolUse ',"tool_name":"Bash","tool_use_id":"tu'$i'","tool_input":{"command":"echo '$i'"}'
  fi
  rec assistant '{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"tu'$i'","name":"Bash","input":{"command":"echo '$i'"}}]}'
  if [ "$i" -gt 0 ]; then
    sleep 1
    hook PostToolUse ',"tool_name":"Bash","tool_use_id":"tu'$i'","tool_response":{"stdout":"'$i'"}'
  fi
  rec assistant '{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"turn '$i' done"}]}'
  [ "$i" -gt 0 ] || continue
  hook Stop ''
  sleep \${SOAK_PERIOD:-2}
done`;
fs.writeFileSync(path.join(BIN, 'soakagent'), agentScript(steadyLoop), { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'soakchurn'), agentScript(`rec user '{"role":"user","content":"churn"}'
hook UserPromptSubmit ',"prompt":"churn"'`), { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: 'SoakAgent', engine: 'claude', command: 'soakagent' }, { name: 'SoakChurn', engine: 'claude', command: 'soakchurn' }],
}), { mode: 0o600 });

const WORK = path.join(HOME, 'work');
const repoA = path.join(WORK, 'repo-a');
const repoB = path.join(WORK, 'repo-b');
for (const r of [repoA, repoB]) {
  fs.mkdirSync(path.join(r, 'pkg'), { recursive: true });
  fs.writeFileSync(path.join(r, 'pkg', 'main.go'), 'package pkg\n\nfunc Soak() int { return 1 }\n');
  const git = (...a) => spawnSync('git', ['-c', 'user.name=soak', '-c', 'user.email=soak@example.com', ...a], { cwd: r, env, encoding: 'utf8' });
  git('init', '-q', '-b', 'main'); git('add', '.'); git('commit', '-qm', 'init');
}

// Native transcripts for the history list and full-text search. Claude records
// sit in ~/.claude/projects/<cwd>/<id>.jsonl, Codex rollouts in
// ~/.codex/sessions/YYYY/MM/DD. Each carries the common word "soakword" and one
// unique "needle-<n>" in a prompt; every 500th has a 2 MiB line (over the 1 MiB
// search limit).
function seedSessions(n) {
  const words = 'build deploy review latency retry cache config rollback timeout upstream parse index shard'.split(' ');
  const filler = (k) => Array.from({ length: k }, (_, i) => words[(i * 7 + k) % words.length]).join(' ');
  const claude = Math.round((n * 2) / 3);
  let bytes = 0;
  const day = 86400e3;
  for (let i = 0; i < n; i++) {
    const id = crypto.randomUUID();
    const cwd = path.join(repoA, `pkg${i % 30}`);
    fs.mkdirSync(cwd, { recursive: true });
    const stamp = (k) => new Date(Date.now() - (i % 60) * day + k * 1000).toISOString();
    const turns = 4 + (i % 25);
    const lines = [];
    const isClaude = i < claude;
    if (!isClaude) lines.push(JSON.stringify({ type: 'session_meta', timestamp: stamp(0), payload: { id, cwd, originator: 'soak' } }));
    for (let k = 0; k < turns; k++) {
      const prompt = `soakword question ${k} of session ${i} needle-${i}-${k} ${filler(20 + (k % 7))}`;
      if (isClaude) {
        lines.push(JSON.stringify({ type: 'user', sessionId: id, cwd, timestamp: stamp(k * 2), uuid: `u${i}-${k}`, message: { role: 'user', content: prompt } }));
        lines.push(JSON.stringify({ type: 'assistant', sessionId: id, timestamp: stamp(k * 2 + 1), uuid: `a${i}-${k}`, message: { role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: `answer soakword ${filler(60)}` }, { type: 'tool_use', id: `t${k}`, name: 'Bash', input: { command: filler(30) } }] } }));
        lines.push(JSON.stringify({ type: 'user', sessionId: id, timestamp: stamp(k * 2 + 1), uuid: `r${i}-${k}`, message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: `t${k}`, content: filler(400) }] } }));
      } else {
        lines.push(JSON.stringify({ type: 'response_item', timestamp: stamp(k * 2), payload: { type: 'message', role: 'user', content: [{ type: 'input_text', text: prompt }] } }));
        lines.push(JSON.stringify({ type: 'response_item', timestamp: stamp(k * 2 + 1), payload: { type: 'message', role: 'assistant', content: [{ type: 'output_text', text: `answer soakword ${filler(60)}` }] } }));
        lines.push(JSON.stringify({ type: 'response_item', timestamp: stamp(k * 2 + 1), payload: { type: 'function_call_output', output: filler(400) } }));
      }
    }
    if (i % 500 === 7) lines.push(JSON.stringify({ type: 'attachment', timestamp: stamp(0), blob: 'x'.repeat(2 << 20) }));
    const body = lines.join('\n') + '\n';
    bytes += body.length;
    let file;
    if (isClaude) {
      file = path.join(HOME, '.claude', 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'), `${id}.jsonl`);
    } else {
      const d = new Date(Date.now() - (i % 60) * day);
      const dir = path.join(HOME, '.codex', 'sessions', String(d.getUTCFullYear()), String(d.getUTCMonth() + 1).padStart(2, '0'), String(d.getUTCDate()).padStart(2, '0'));
      file = path.join(dir, `rollout-${d.toISOString().slice(0, 19).replace(/:/g, '-')}-${id}.jsonl`);
    }
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, body);
  }
  return bytes;
}

// ---------------------------------------------------------------- processes

function readProc(pid, name) {
  try { return fs.readFileSync(`/proc/${pid}/${name}`); } catch { return null; }
}
// Every live process that carries this run's SOAK_MARK in its environment:
// loomd, ptyd, terminals, fake agents and everything they started.
function runProcesses() {
  const out = [];
  for (const e of fs.readdirSync('/proc')) {
    if (!/^\d+$/.test(e)) continue;
    const environ = readProc(e, 'environ');
    if (!environ || !environ.includes(`SOAK_MARK=${runId}\0`)) continue;
    if (readProc(e, 'stat')?.toString().split(') ')[1]?.startsWith('Z ')) continue;
    const cmd = (readProc(e, 'cmdline') || Buffer.alloc(0)).toString().split('\0').filter(Boolean);
    out.push({ pid: Number(e), args: cmd });
  }
  return out;
}
const rssKb = (pid) => {
  const s = readProc(pid, 'status')?.toString();
  const m = s && /VmRSS:\s+(\d+) kB/.exec(s);
  return m ? Number(m[1]) : NaN;
};
const fdCount = (pid) => { try { return fs.readdirSync(`/proc/${pid}/fd`).length; } catch { return NaN; } };
function* fileSizes(dir) {
  const stack = [dir];
  while (stack.length) {
    const d = stack.pop();
    let entries;
    try { entries = fs.readdirSync(d, { withFileTypes: true }); }
    catch (e) { if (e.code === 'ENOENT') continue; throw e; }
    for (const e of entries) {
      const p = path.join(d, e.name);
      try {
        if (e.isDirectory()) stack.push(p);
        else if (e.isFile()) yield [p.slice(dir.length + 1), fs.statSync(p).size];
      } catch (e) { if (e.code !== 'ENOENT') throw e; }
    }
  }
}
function debugGet(sock, p) {
  return new Promise((resolve, reject) => {
    const req = http.get({ socketPath: sock, path: p, timeout: 20000 }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => (res.statusCode === 200 ? resolve(Buffer.concat(chunks)) : reject(new Error(`${p}: HTTP ${res.statusCode}`))));
    });
    req.on('error', reject);
    req.on('timeout', () => req.destroy(new Error(`${p}: timeout`)));
  });
}
const SOCK = { loomd: path.join(stateDir, 'debug-serve.sock'), ptyd: path.join(stateDir, 'debug-ptyd.sock') };
const stats = async (who) => JSON.parse((await debugGet(SOCK[who], '/debug/stats?gc=1')).toString());

// ---------------------------------------------------------------- loomd

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
const tokenRun = spawnSync(cfg.bin, ['token'], { env, encoding: 'utf8' });
const token = tokenRun.stdout.trim();
if (!/^[0-9a-f]{64}$/.test(token)) { console.error('取不到 token：' + tokenRun.stderr); process.exit(2); }
const AUTH = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
async function api(method, p, body, ok = [200]) {
  const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(20000) });
  const text = await res.text();
  if (!ok.includes(res.status)) throw new Error(`${method} ${p}: HTTP ${res.status} ${text.slice(0, 200)}`);
  return text ? JSON.parse(text) : null;
}
const until = async (fn, msg, ms = 20000) => {
  const end = now() + ms;
  let last;
  while (now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（${JSON.stringify(last)}）`);
};

let serve = null;
let chrome = null;
let page = null;
const viewers = new Set();
let pids = { loomd: 0, ptyd: 0 };

// ---------------------------------------------------------------- viewers

// A WebSocket with the Origin and bearer header loomd's guard demands (the
// global WebSocket cannot set them). opened rejects when the upgrade fails.
function openSocket(p) {
  const ws = new RawWebSocket(`${BASE.replace('http', 'ws')}${p}`, { headers: { Origin: BASE, Authorization: `Bearer ${token}` } });
  ws.opened = new Promise((resolve, reject) => {
    const timer = setTimeout(() => { ws.close(); reject(new Error(`WebSocket ${p} 连接超时`)); }, 20000);
    ws.onopen = () => { clearTimeout(timer); resolve(); };
    ws.onclose = () => { clearTimeout(timer); reject(new Error(`WebSocket ${p} 没有升级成功或被关闭`)); };
  });
  ws.opened.catch(() => {}); // a socket that closes later is not an unhandled rejection
  return ws;
}

// One terminal attached the way the page attaches it: flow=1, ack every 32 KiB.
class Viewer {
  constructor(id, { marker = null } = {}) {
    this.id = id;
    this.bytes = 0;
    this.gaps = 0;
    this.exited = false;
    this.pendingAck = 0;
    this.waiters = [];
    this.marker = marker && Buffer.from(marker);
    this.tail = Buffer.alloc(0);
    this.markerSeen = false;
    this.ws = openSocket(`/api/terminals/${id}/io?flow=1`);
    this.opened = this.ws.opened;
    this.ws.onmessage = (e) => this.onMessage(e);
    this.ws.onbinary = (b) => this.onMessage({ data: b });
    viewers.add(this);
  }
  onMessage(e) {
    if (typeof e.data === 'string') {
      let m; try { m = JSON.parse(e.data); } catch { return; }
      if (m.type === 'gap') this.gaps++;
      if (m.type === 'exit') { this.exited = true; this.fire(); }
      return;
    }
    const chunk = e.data;
    this.bytes += chunk.length;
    this.pendingAck += chunk.length;
    if (this.pendingAck >= 32768) {
      this.ws.send(JSON.stringify({ type: 'ack', n: this.pendingAck }));
      this.pendingAck = 0;
    }
    if (this.marker && !this.markerSeen) {
      const window = Buffer.concat([this.tail, chunk]);
      this.markerSeen = window.includes(this.marker);
      this.tail = window.subarray(-this.marker.length);
    }
    if (this.waiters.length) {
      for (const w of [...this.waiters]) if (chunk.includes(w.needle)) { this.waiters.splice(this.waiters.indexOf(w), 1); w.resolve(); }
    }
    if (this.markerSeen) this.fire();
  }
  fire() { this.onDone?.(); }
  // Round trip of one typed byte through the terminal's echo, in ms.
  async echo(char, timeout = 20000) {
    const needle = Buffer.from(char);
    const t = performance.now();
    let waiter;
    const seen = new Promise((resolve) => { waiter = { needle, resolve }; this.waiters.push(waiter); });
    this.ws.sendBinary(Buffer.from(char));
    let timer;
    try {
      await Promise.race([seen, new Promise((_, rej) => { timer = setTimeout(() => rej(new Error('echo timeout')), timeout); })]);
    } finally {
      clearTimeout(timer);
      const index = this.waiters.indexOf(waiter);
      if (index >= 0) this.waiters.splice(index, 1);
    }
    return performance.now() - t;
  }
  close() { viewers.delete(this); try { this.ws.close(); } catch { /* already closed */ } }
}

// ---------------------------------------------------------------- sampling

const COLUMNS = ['t', 'phase', 'loomd_rss_kb', 'ptyd_rss_kb', 'loomd_goroutines', 'ptyd_goroutines', 'loomd_fds', 'ptyd_fds', 'loomd_heap_inuse', 'ptyd_heap_inuse', 'loomd_gc', 'ptyd_gc', 'state_bytes', 'run_count', 'run_bytes', 'event_bytes', 'index_bytes', 'state_other_bytes', 'data_bytes', 'procs', 'terminals', 'agents', 'workspaces', 'js_heap', 'dom_nodes', 'js_listeners', 'viewer_bytes', 'page_streams', 'page_buffer_lines'];
const rows = [];
let phase = 'warm';
let runStart = 0;
let wsId = null;
let csvStarted = false;
const csvPath = path.join(cfg.out, 'samples.csv');
const num = (v) => (v == null || Number.isNaN(v) ? '' : v);

const pageTerminals = () => page.evaluate(`(() => {
  const pool = __loom.term.termPool;
  let streams = 0, lines = 0;
  for (const id of pool.live()) {
    const p = pool.get(id);
    if (p.sock?.open && !p.syncing) streams++;
    if (p.term) lines += p.term.buffer.normal.length;
  }
  return { page_streams: streams, page_buffer_lines: lines };
})()`);

const chatWindow = id => page.evaluate(`(() => {
  const chat = __loom.term.paneOf(${JSON.stringify(id)}).chat;
  return chat?.active && { visible: chat.windowPage.visible.length, end: chat.windowPage.end };
})()`);

async function sample() {
  const row = { t: Math.round((now() - runStart) / 100) / 10, phase };
  row.loomd_fds = fdCount(pids.loomd);
  row.ptyd_fds = fdCount(pids.ptyd);
  for (const who of ['loomd', 'ptyd']) {
    try {
      const s = await stats(who);
      row[`${who}_goroutines`] = s.goroutines;
      row[`${who}_heap_inuse`] = s.heapInuse;
      row[`${who}_gc`] = s.numGC;
      row[`${who}_rss_kb`] = rssKb(pids[who]);
    } catch (e) { problem(`${who} 诊断 socket 读取失败：${e.message}`); }
  }
  Object.assign(row, measureState(fileSizes(stateDir), launchedRuns, row.t, cfg.sessions));
  row.data_bytes = 0;
  for (const [, bytes] of fileSizes(path.join(DATA, 'loom'))) row.data_bytes += bytes;
  row.procs = runProcesses().length;
  try {
    const terms = await api('GET', '/api/terminals');
    row.terminals = terms.length;
    row.agents = terms.filter((t) => t.agent).length;
    row.workspaces = (await api('GET', '/api/workspaces')).length;
  } catch (e) { problem(`计数请求失败：${e.message}`); }
  if (page) {
    try {
      Object.assign(row, await pageTerminals());
      await page.send('HeapProfiler.collectGarbage');
      const m = Object.fromEntries((await page.send('Performance.getMetrics')).metrics.map((x) => [x.name, x.value]));
      row.js_heap = m.JSHeapUsedSize; row.dom_nodes = m.Nodes; row.js_listeners = m.JSEventListeners;
    } catch (e) { problem(`页面指标读取失败：${e.message}`); }
  }
  row.viewer_bytes = [...viewers].reduce((a, v) => a + v.bytes, 0);
  rows.push(row);
  const line = COLUMNS.map((c) => num(row[c])).join(',') + '\n';
  if (!csvStarted) { fs.writeFileSync(csvPath, COLUMNS.join(',') + '\n'); csvStarted = true; }
  fs.appendFileSync(csvPath, line);
  return row;
}
let sampling = true;
async function sampleLoop() {
  while (sampling) {
    const t = now();
    try { await sample(); } catch (e) { problem(`采样失败：${e.message}`); }
    const wait = cfg.sample * 1000 - (now() - t);
    for (let slept = 0; sampling && slept < wait; slept += 200) await sleep(Math.min(200, wait - slept));
  }
}

async function saveProfiles(tag) {
  for (const who of ['loomd', 'ptyd']) {
    try {
      fs.writeFileSync(path.join(cfg.out, 'profiles', `${who}-heap-${tag}.pb.gz`), await debugGet(SOCK[who], '/debug/pprof/heap?gc=1'));
      fs.writeFileSync(path.join(cfg.out, 'profiles', `${who}-goroutine-${tag}.txt`), await debugGet(SOCK[who], '/debug/pprof/goroutine?debug=2'));
    } catch (e) { problem(`保存 ${who} ${tag} profile 失败：${e.message}`); }
  }
}

// ---------------------------------------------------------------- load

const proj = repoA;
const CTX = `root:${proj}`;
let projectId = null;
// Start the output terminals with a full default scrollback. Each live
// xterm line retains a typed array. Comparing an empty grid with a full one
// would count the configured scrollback as leaked panes after churn.
const primeOutput = cfg.chrome ? `awk 'BEGIN {for(i=1;i<=5000;i++) print "scrollback", i}'; ` : '';
const termScripts = [
  // chatty: ~10 colored lines/s, OSC title every 50 lines
  `i=0; while :; do i=$((i+1)); printf '\\033[3%dm soak chatty %d line of output for the scrollback buffer\\033[0m\\n' $((i%7)) $i; [ $((i%50)) = 0 ] && printf '\\033]0;soak chatty %d\\007' $i; sleep 0.1; done`,
  // slow: one line per second
  `i=0; while :; do i=$((i+1)); echo "soak slow $i $(date +%T)"; sleep 1; done`,
];

const launchedRuns = new Map();
async function startAgent(ws, profile) {
  const a = await api('POST', '/api/agents', { ws, cwd: proj, profile, context: CTX, cols: profile === 'SoakAgent' ? 120 : 100, rows: 30 });
  launchedRuns.set(a.agent.run, profile === 'SoakAgent');
  return a;
}

async function startBaseLoad() {
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'soak', [repoA, repoB]);
  wsId = ws.id;
  projectId = ws.projectId;
  const made = [];
  for (let i = 0; i < cfg.terminals; i++) {
    const kind = i % 3;
    const body = { ws: wsId, cwd: proj, cols: 120, rows: 30, context: CTX, title: `soak-${kind}-${i}` };
    if (kind < 2) body.command = ['sh', '-c', primeOutput + termScripts[kind]];
    made.push(await api('POST', '/api/terminals', body));
  }
  const agents = [];
  for (let i = 0; i < cfg.agents; i++) agents.push(await startAgent(wsId, 'SoakAgent'));
  const echo = await api('POST', '/api/terminals', { ws: wsId, cwd: proj, command: ['cat'], cols: 120, rows: 30, context: CTX, title: 'soak-echo' });
  log(`基础负载：${made.length} 个输出终端，${agents.length} 个 fake Agent，1 个回显终端`);
  // Viewers like the page: output terminals and the first agents, acknowledging.
  const targets = [...made.slice(0, Math.max(0, cfg.viewers - 1)), ...agents.slice(0, 1)].slice(0, cfg.viewers);
  for (const t of targets) { const v = new Viewer(t.id); await v.opened; }
  const events = openSocket(`/api/agents/events?ws=${wsId}`);
  events.onmessage = () => {};
  await events.opened;
  viewers.add({ bytes: 0, close: () => events.close() });
  return { made, agents, echo };
}

// Spreads n rounds of fn over [now, endAt]; a round that overruns its slot just
// starts the next one right away.
async function paced(label, n, endAt, fn) {
  const slot = n ? Math.max(0, (endAt - now()) / n) : 0;
  let failed = 0;
  for (let i = 0; i < n; i++) {
    const started = now();
    try { await fn(i); } catch (e) { failed++; problem(`${label} 第 ${i} 轮失败：${e.message}`); }
    await sleep(Math.max(0, started + slot - now()));
  }
  log(`${label}：${n} 轮完成，失败 ${failed}`);
  return failed;
}
const gone = (id) => async () => {
  const res = await fetch(`${BASE}/api/terminals/${id}`, { headers: AUTH });
  return res.status === 404;
};

async function churnTerminal(i) {
  const body = { ws: wsId, cwd: proj, cols: 100, rows: 30, context: CTX, title: `churn-${i}` };
  if (i % 2) body.command = ['sh', '-c', 'echo churn-terminal; exec sleep 600'];
  const t = await api('POST', '/api/terminals', body);
  if (i % 4 === 0) { const v = new Viewer(t.id); await v.opened; await sleep(150); v.close(); }
  await api('DELETE', `/api/terminals/${t.id}`);
  await until(gone(t.id), `终端 ${t.id} 消失`, 15000);
}
async function churnAgent(i) {
  const a = await startAgent(wsId, 'SoakChurn');
  await until(async () => (await api('GET', `/api/agents/${a.agent.run}`)).run === a.agent.run, `Agent ${a.agent.run} 团队视图`, 15000);
  await api('GET', `/api/terminals/${a.id}`);
  if (i % 5 === 0) { const v = new Viewer(a.id); await v.opened; await sleep(150); v.close(); }
  await api('DELETE', `/api/terminals/${a.id}`);
  await until(gone(a.id), `Agent 终端 ${a.id} 消失`, 15000);
}
async function churnWorkspace(i) {
  const w = await api('POST', '/api/workspaces', { projectId, name: `churn-${i}` });
  const t = await api('POST', '/api/terminals', { ws: w.id, cwd: proj, command: ['sh', '-c', 'echo churn-workspace; exec sleep 600'], cols: 100, rows: 30, context: CTX });
  const a = await startAgent(w.id, 'SoakChurn');
  await api('GET', `/api/agents?ws=${w.id}`);
  await api('GET', `/api/terminals?ws=${w.id}`);
  if (i % 4 === 0) {
    // The page's window socket with its watch feed; an inotify shortage is an `unavailable` error frame for the feed, not an error here.
    const watch = openSocket('/api/events');
    await watch.opened.catch(() => {});
    watch.send(JSON.stringify({ type: 'subscribe', src: 'watch', ws: w.id, sub: 1, roots: [proj] }));
    await sleep(100);
    watch.close();
  }
  for (const id of [t.id, a.id]) await api('DELETE', `/api/terminals/${id}`);
  for (const id of [t.id, a.id]) await until(gone(id), `终端 ${id} 消失`, 15000);
  await api('DELETE', `/api/workspaces/${w.id}`);
}

// The short real-page regression drives the same switch/close paths a user
// uses, including xterm disposal and workspace Agent socket/cache cleanup.
async function pageLifecycle() {
  if (!page) throw new Error('--lifecycle-only 需要 --chrome');
  const sync = async () => {
    const list = await api('GET', '/api/workspaces');
    await page.evaluate(`{__loom.app.workspaces=${JSON.stringify(list)};__loom.agents.syncWorkspaces();true}`);
  };
  const counts = () => page.evaluate(`({workspaces:__loom.app.agentsByWs.size,panes:__loom.term.termPool.panes.size,live:__loom.term.termPool.live().length})`);
  await page.evaluate(`__loom.agents.refreshWs(${JSON.stringify(wsId)})`);
  const before = await counts();
  for (let i = 0; i < cfg.churnWorkspaces; i++) {
    const w = await api('POST', '/api/workspaces', {projectId,name:`page-churn-${i}`});
    const terminal = await api('POST', '/api/terminals', {ws:w.id,cwd:proj,command:['cat'],context:CTX});
    const agent = await api('POST', '/api/agents', {ws:w.id,cwd:proj,profile:'SoakChurn',context:CTX});
    await sync();
    await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(w.id)})`);
    await page.evaluate(`__loom.agents.refreshWs(${JSON.stringify(w.id)})`);
    for (const t of [terminal,agent]) {
      await page.evaluate(`__loom.term.closePane(${JSON.stringify('terminal:'+t.id)}, {ask:false})`);
      await until(gone(t.id), '页面关闭终端已从 ptyd 移除');
    }
    await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
    await api('DELETE', `/api/workspaces/${w.id}`);
    await sync();
  }
  // An Agent list response that began before deletion must not reinsert its
  // workspace after socket synchronization. Hold only this request's result.
  const late = await api('POST', '/api/workspaces', {projectId,name:'late-response'});
  await sync();
  await page.evaluate(`(async()=>{
    // Drain the feed's initial read before installing the gate: GET requests
    // are deduplicated, so joining that earlier read never reaches our fetch.
    await __loom.agents.refreshWs(${JSON.stringify(late.id)});
    // refreshWs uses a host-bound API. Hold the actual HTTP response so
    // the fixture observes that caller too, rather than patching the unused
    // focused-host facade.
    const original=window.fetch;
    let finish, seen;
    const gate=new Promise(r=>{finish=r}), started=new Promise(r=>{seen=r});
    window.fetch=async function(input,...args){
      const response=await original.call(this,input,...args);
      const u=new URL(typeof input==='string'?input:input.url,location.href);
      if(u.pathname==='/api/agents'&&u.searchParams.get('ws')===${JSON.stringify(late.id)}){seen();await gate;}
      return response;
    };
    try {
      const pending=__loom.agents.refreshWs(${JSON.stringify(late.id)});
      await started;
      __loom.app.workspaces=__loom.app.workspaces.filter(w=>w.id!==${JSON.stringify(late.id)});
      __loom.agents.syncWorkspaces();
      finish();
      await pending;
    } finally { window.fetch=original; }
  })()`);
  await api('DELETE', `/api/workspaces/${late.id}`);
  await page.send('HeapProfiler.collectGarbage');
  const after = await counts();
  perf.pageLifecycle = {rounds:cfg.churnWorkspaces,before,after};
  log(`页面生命周期：${JSON.stringify(perf.pageLifecycle)}`);
  if (after.workspaces > before.workspaces || after.panes > before.panes || after.live > before.live) {
    problem('页面在工作区/终端/Agent 删除后保留了生命周期对象');
  }
}

// ---------------------------------------------------------------- flood

const pct = (xs, p) => (xs.length ? [...xs].sort((a, b) => a - b)[Math.min(xs.length - 1, Math.floor((p / 100) * xs.length))] : NaN);
const summarize = (xs) => ({ n: xs.length, p50: pct(xs, 50), p95: pct(xs, 95), max: xs.length ? Math.max(...xs) : NaN });
const perf = { sessions: {}, flood: null, inputLatencyMs: {} };

async function probeEcho(viewer, count, gapMs, tag) {
  const out = [];
  for (let i = 0; i < count; i++) {
    try { out.push(await viewer.echo(String.fromCharCode(0x41 + ((tag + i) % 26)))); } catch (e) { problem(`回显探针失败：${e.message}`); }
    await sleep(gapMs);
  }
  return out;
}

async function flood(echoTerm) {
  const bytes = cfg.floodMiB * 1048576;
  const marker = `FLOOD-DONE-${runId}`;
  const paneCounts = () => page.evaluate(`({panes:__loom.term.termPool.panes.size,live:__loom.term.termPool.live().length,opened:[...__loom.term.termPool.panes.values()].filter(p=>p.opened&&!p.released).length})`);
  const panesBefore = page ? await paneCounts() : null;
  const paneBefore = page ? await page.evaluate('__loom.term.focusedPane()?.key') : null;
  const echo = new Viewer(echoTerm.id);
  await echo.opened;
  await sleep(300);
  perf.inputLatencyMs.before = summarize(await probeEcho(echo, 20, 100, 0));
  const line = 'the quick brown fox jumps over the lazy dog 0123456789 abcdefghijklmnopqrstuvwxyz ABCDEFG';
  const t = await api('POST', '/api/terminals', { ws: wsId, cwd: proj, cols: 160, rows: 40, context: CTX, title: 'soak-flood', command: ['sh', '-c', `read start; yes '${line}' | head -c ${bytes}; printf '\\n${marker}\\n'`] });
  const viewer = new Viewer(t.id, { marker });
  const done = new Promise((res) => { viewer.onDone = res; });
  await viewer.opened;
  if (page) {
    await page.evaluate(`{__loom.term.adoptTerminal(${JSON.stringify(t)}, {placement:'tab',focus:true});true}`);
    await until(() => page.evaluate(`!!__loom.term.paneOf(${JSON.stringify(t.id)})?.opened`), '灌入终端 xterm 已连接');
  }
  const started = performance.now();
  log(`灌入 ${cfg.floodMiB} MiB 输出到终端 ${t.id}`);
  viewer.ws.sendBinary(Buffer.from('start\n'));
  const lat = [], health = [], pageLatency = [], fine = [];
  let stop = false;
  const probes = (async () => {
    let k = 0;
    while (!stop) {
      try { lat.push(await echo.echo(String.fromCharCode(0x61 + (k++ % 26)), 60000)); } catch (e) { problem(`灌入期间回显探针失败：${e.message}`); }
      await sleep(100);
    }
  })();
  const healthProbe = (async () => {
    while (!stop) {
      const h = performance.now();
      try { await api('GET', '/api/health'); health.push(performance.now() - h); } catch (e) { problem(`灌入期间 /api/health 失败：${e.message}`); }
      if (page) {
        const p = performance.now();
        try { await page.evaluate('new Promise(r => requestAnimationFrame(() => r(true)))'); pageLatency.push(performance.now() - p); }
        catch (e) { problem(`灌入期间页面无响应：${e.message}`); }
      }
      await sleep(200);
    }
  })();
  const finer = (async () => {
    fs.writeFileSync(path.join(cfg.out, 'flood.csv'), 'sec,viewer_mib,loomd_rss_kb,ptyd_rss_kb\n');
    while (!stop) {
      const row = [((performance.now() - started) / 1000).toFixed(1), (viewer.bytes / 1048576).toFixed(1), rssKb(pids.loomd), rssKb(pids.ptyd)];
      fine.push(row);
      fs.appendFileSync(path.join(cfg.out, 'flood.csv'), row.join(',') + '\n');
      await sleep(1000);
    }
  })();
  const limit = Math.max(180000, (bytes / (1 << 20)) * 1500);
  let timedOut = false;
  let deadline;
  await Promise.race([done, new Promise((r) => { deadline = setTimeout(() => { timedOut = true; r(); }, limit); })]);
  clearTimeout(deadline);
  if (!viewer.markerSeen) problem(`未收到大输出结束标记：bytes=${viewer.bytes} gaps=${viewer.gaps}`);
  if (page && !timedOut) {
    await until(() => page.evaluate(`(()=>{const p=__loom.term.paneOf(${JSON.stringify(t.id)});const b=p?.term?.buffer.active;if(!b)return false;for(let i=Math.max(0,b.length-20);i<b.length;i++)if(b.getLine(i)?.translateToString(true).includes(${JSON.stringify(marker)}))return true;return false})()`), '页面已解析大输出结束标记', 120000);
  }
  const secs = (performance.now() - started) / 1000;
  stop = true;
  await Promise.all([probes, healthProbe, finer]);
  if (timedOut) problem(`灌入 ${cfg.floodMiB} MiB 在 ${Math.round(limit / 1000)} 秒内没有结束（页面收到 ${(viewer.bytes / 1048576).toFixed(0)} MiB）`);
  perf.flood = {
    mib: cfg.floodMiB, seconds: Number(secs.toFixed(1)), viewerMiB: Number((viewer.bytes / 1048576).toFixed(1)), mibPerSec: Number((viewer.bytes / 1048576 / secs).toFixed(1)),
    gaps: viewer.gaps, completed: !timedOut && viewer.markerSeen, echoLatencyMs: summarize(lat), healthMs: summarize(health), pageFrameMs: summarize(pageLatency),
    peakRssKb: { loomd: Math.max(...fine.map((r) => Number(r[2])).filter(Number.isFinite)), ptyd: Math.max(...fine.map((r) => Number(r[3])).filter(Number.isFinite)) },
  };
  log(`灌入结束：${JSON.stringify(perf.flood)}`);
  viewer.close();
  if (page) {
    // A server-side DELETE intentionally leaves an exited tab in the UI.
    // Close our temporary pane through the UI too, so settle has the same
    // live xterms as warm (and still catches a failed dispose).
    // Restore the prior tab first. Closing the active last tab otherwise
    // selects its neighbour and lazily opens another xterm for the first
    // time, changing the warm/settle listener baseline without a leak.
    if (paneBefore) {
      if (!await page.evaluate(`__loom.term.revealPane(${JSON.stringify(paneBefore)}, {focus:true})`)) throw new Error('灌入前的页面标签已丢失');
      await until(() => page.evaluate(`__loom.term.focusedPane()?.key === ${JSON.stringify(paneBefore)}`), '恢复灌入前的标签');
    }
    await page.evaluate(`__loom.term.closePane(${JSON.stringify('terminal:' + t.id)}, {ask:false})`);
    await until(gone(t.id), '灌入终端已删除');
    const panesAfter = await paneCounts();
    perf.flood.pagePanes = { before: panesBefore, after: panesAfter };
    log(`灌入页面对象：${JSON.stringify(perf.flood.pagePanes)}`);
    if (Object.keys(panesBefore).some((k) => panesAfter[k] > panesBefore[k])) problem(`灌入页面对象未回收：${JSON.stringify(perf.flood.pagePanes)}`);
  } else {
    await api('DELETE', `/api/terminals/${t.id}`);
  }
  echo.close();
}

// ---------------------------------------------------------------- sessions perf

async function timed(label, fn) {
  const t = performance.now();
  const v = await fn();
  return { label, ms: Math.round(performance.now() - t), v };
}
async function measureSessions(tag) {
  const r = { tag };
  const list = [];
  for (let i = 0; i < 3; i++) {
    const x = await timed('list', () => api('GET', `/api/sessions?ws=${wsId}`));
    list.push(x.ms);
    r.listCount = x.v.length;
  }
  r.listMs = list;
  const search = async (q, extra = '') => {
    const x = await timed('search', () => api('GET', `/api/sessions/search?q=${encodeURIComponent(q)}${extra}`));
    return { ms: x.ms, serverMs: x.v?.ms, truncated: x.v?.truncated, skipped: x.v?.skipped, sessions: x.v?.sessions?.length };
  };
  r.searchCommon = [await search('soakword'), await search('soakword'), await search('soakword', '&regex=1')];
  r.searchRare = [await search(`needle-${Math.max(0, cfg.sessions - 1)}-0`), await search('needle-17-3')];
  perf.sessions[tag] = r;
  log(`历史会话（${tag}）：${JSON.stringify(r)}`);
  for (const s of [...r.searchCommon, ...r.searchRare]) {
    if (s.ms > 3500) problem(`全文搜索 ${s.ms} ms，超过 docs/api.md 承诺的 3 秒上限（${tag}）`);
  }
  if (r.listMs.at(-1) > 3000) problem(`历史列表 ${r.listMs.at(-1)} ms（${tag}）`);
}

// ---------------------------------------------------------------- run

let exitCode = 0;
let tearingDown = null;
const teardown = () => (tearingDown ||= doTeardown());
async function doTeardown() {
  sampling = false;
  for (const v of [...viewers]) v.close();
  page?.close();
  // Only exact PIDs with this run's inherited marker are signalled, including
  // Chromium children. Never use a process-name match or a process-group kill.
  if (chrome) {
    for (const p of runProcesses().filter((p) => !['loomd', 'ptyd'].some((who) => p.pid === pids[who]) && p.args[0]?.includes('chrome'))) {
      try { process.kill(p.pid, 'SIGTERM'); } catch { /* already gone */ }
    }
    await Promise.race([new Promise((r) => chrome.proc.once('exit', r)), sleep(2000)]);
  }
  if (serve && serve.exitCode === null && serve.signalCode === null) {
    serve.kill('SIGTERM');
    await Promise.race([new Promise((r) => serve.once('exit', r)), sleep(15000)]);
    if (serve.exitCode === null && serve.signalCode === null) { serve.kill('SIGKILL'); problem('Argo 15 秒内没有响应 SIGTERM，已 SIGKILL'); }
  }
  // ptyd outlives loomd by design; it is ours (recorded pid, our marker).
  if (pids.ptyd && readProc(pids.ptyd, 'environ')?.includes(`SOAK_MARK=${runId}\0`)) {
    try { process.kill(pids.ptyd, 'SIGTERM'); } catch { /* gone */ }
    for (let i = 0; i < 100 && fs.existsSync(`/proc/${pids.ptyd}`); i++) await sleep(100);
  }
  // The shared core and its holder survive ptyd restarts. Only stop
  // processes belonging to this isolated run, and give them time to exit.
  const tagged = ({ pid }) => readProc(pid, 'environ')?.includes(`SOAK_MARK=${runId}\0`);
  const stop = (processes, signal) => {
    for (const p of processes) {
      if (!tagged(p)) continue;
      try { process.kill(p.pid, signal); }
      catch (err) { if (err.code !== 'ESRCH') problem(`${signal} ${p.pid} 失败，${err.message}`); }
    }
  };
  const detached = runProcesses();
  stop(detached, 'SIGTERM');
  const deadline = now() + 3000;
  while (detached.some(tagged) && now() < deadline) await sleep(100);
  const forced = runProcesses();
  if (forced.length) {
    stop(forced, 'SIGKILL');
    await sleep(500);
  }
  if (chrome) fs.rmSync(chrome.profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  const remaining = runProcesses();
  fs.writeFileSync(path.join(cfg.out, 'cleanup.json'), JSON.stringify({ runId, base, pids, chromePid: chrome?.proc.pid, detached, forced, remaining }, null, 2));
  return { detached, forced, remaining };
}

const onSignal = async (sig) => {
  log(`收到 ${sig}，清理后退出`);
  await teardown();
  process.exit(130);
};
process.on('SIGINT', () => onSignal('SIGINT'));
process.on('SIGTERM', () => onSignal('SIGTERM'));

let detached = [], forced = [], leftover = [];
try {
  log(`配置：${JSON.stringify({ ...cfg, bin: undefined })}`);
  log(`私有目录 ${base}，端口 ${port}，标记 SOAK_MARK=${runId}`);
  const seeded = seedSessions(cfg.sessions);
  log(`已写入 ${cfg.sessions} 个会话 transcript（${(seeded / 1048576).toFixed(0)} MiB）`);

  const spawned = now();
  const logFd = fs.openSync(path.join(cfg.out, 'loomd.log'), 'a');
  serve = spawn(cfg.bin, ['serve', '--local', '--port', String(port)], { env, stdio: ['ignore', logFd, logFd], detached: true });
  pids.loomd = serve.pid;
  await until(async () => (await fetch(`${BASE}/api/health`, { headers: AUTH })).ok, 'Argo 健康检查', 30000);
  perf.sessions.startup = { healthMs: now() - spawned };
  pids.ptyd = (await until(() => runProcesses().find((p) => p.args[1] === 'ptyd'), 'ptyd 进程', 15000)).pid;
  log(`argo pid ${pids.loomd}，ptyd pid ${pids.ptyd}`);

  runStart = now();
  const load = await startBaseLoad();
  // First history request right after start: what a user opening the library sees while the warm-up scan runs.
  const first = await timed('first list', () => api('GET', `/api/sessions?ws=${wsId}`));
  perf.sessions.startup.firstListMs = first.ms;
  perf.sessions.startup.firstListCount = first.v.length;
  log(`启动后第一次历史列表 ${first.ms} ms（${first.v.length} 个会话）`);
  const idleRss = { loomd: rssKb(pids.loomd), ptyd: rssKb(pids.ptyd) };
  perf.sessions.startup.rssKbAfterFirstList = idleRss;

  if (cfg.chrome) {
    const chromeEnv = { ...env };
    delete chromeEnv.LOOM_DEBUG_PPROF;
    chrome = await launchChrome(['--window-size=1280,900'], chromeEnv);
    page = await connectPage(chrome.port);
    await page.send('Runtime.enable'); await page.send('Page.enable'); await page.send('Performance.enable');
    await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
    await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__soakLong=[];try{new PerformanceObserver(l=>{for(const e of l.getEntries())window.__soakLong.push(Math.round(e.duration))}).observe({entryTypes:['longtask']})}catch(e){}` });
    page.on('Runtime.exceptionThrown', (p) => problem(`页面异常：${p.exceptionDetails.exception?.description || p.exceptionDetails.text}`));
    await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
    await until(() => page.evaluate(`document.documentElement.dataset.ready === '1'`), '页面就绪', 30000);
    await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
    await until(() => page.evaluate(`__loom.app.wsId === ${JSON.stringify(wsId)}`), '切到压测工作区');
    if (cfg.sessionMode) {
      const key = JSON.stringify('terminal:' + load.agents[0].id);
      await page.evaluate(`__loom.bus.emit('run', 'toggleWorkspaceMode')`);
      await until(() => page.evaluate(`__loom.term.revealPane(${key}, {focus:true})`), '打开 Agent 会话');
      perf.sessions.startup.chat = await until(async () => {
        const window = await chatWindow(load.agents[0].id);
        return window.visible === CHAT_WINDOW && window;
      }, '会话模式载入整页记录', 30000);
    }
    log('Chromium 页面已就绪');
  }

  if (has('--lifecycle-only')) {
    await pageLifecycle();
  } else {
  const D = cfg.duration * 1000;
  // Visible output intentionally delays background connections. Compare two
  // fully attached pools and keep the cost of filling the pool observable.
  if (page) {
    phase = 'startup';
    await sample();
    const limit = await page.evaluate('__loom.term.termPool.max');
    const target = Math.min(limit, load.made.length + load.agents.length + 1);
    await until(async () => (await pageTerminals()).page_streams === target, `等待 ${target} 路输出就绪`, 30000 + 2500 * target);
    perf.sessions.startup.pageStreams = target;
    perf.sessions.startup.streamsReadyMs = now() - runStart;
    log(`页面 ${target} 路输出就绪，启动耗时 ${perf.sessions.startup.streamsReadyMs} ms`);
    phase = 'warm';
  }
  const baselineAt = now();
  const warmEnd = baselineAt + Math.max(cfg.sample * 4000, 0.08 * D);
  const churnEnd = baselineAt + 0.6 * D;
  const sampler = sampleLoop();

  await measureSessions('warm');
  await sleep(Math.max(0, warmEnd - now()));
  await saveProfiles('warm');

  phase = 'churn';
  log(`进入 churn：Agent ${cfg.churnAgents} 轮，终端 ${cfg.churnTerminals} 轮，工作区 ${cfg.churnWorkspaces} 轮`);
  await Promise.all([
    paced('Agent 创建/删除', cfg.churnAgents, churnEnd, churnAgent),
    paced('终端创建/删除', cfg.churnTerminals, churnEnd, churnTerminal),
    paced('工作区创建/删除', cfg.churnWorkspaces, churnEnd, churnWorkspace),
  ]);
  await sleep(Math.max(0, churnEnd - now()));

  phase = 'flood';
  if (cfg.floodMiB > 0) await flood(load.echo);

  phase = 'settle';
  const settleEnd = Math.max(baselineAt + D, now() + 0.25 * D);
  log(`进入 settle，持续到 +${Math.round((settleEnd - now()) / 1000)} 秒`);
  // The history timing (rg children, a burst of allocations) runs at the middle
  // of the window so it cannot fall into the last third that is averaged.
  await sleep(Math.max(0, (settleEnd - now()) / 2));
  await measureSessions('end');
  await sleep(Math.max(0, settleEnd - now()));
  if (page) {
    const long = await page.evaluate('window.__soakLong || []');
    perf.page = { longTasks: summarize(long), count: long.length };
    if (cfg.sessionMode) {
      const current = await chatWindow(load.agents[0].id);
      perf.page.chat = current;
      if (current.visible !== CHAT_WINDOW || current.end <= perf.sessions.startup.chat.end) {
        problem(`会话未保持整页滚动更新：${JSON.stringify(current)}`);
      }
    }
    log(`页面长任务：${JSON.stringify(perf.page)}`);
    for (const width of [1280, 900]) {
      await page.send('Emulation.setDeviceMetricsOverride', { width, height: 900, deviceScaleFactor: 1, mobile: false });
      fs.writeFileSync(path.join(cfg.out, `page-${width}.png`), Buffer.from((await page.send('Page.captureScreenshot', {format:'png'})).data, 'base64'));
    }
  }
  perf.sessions.endRssKb = { loomd: rssKb(pids.loomd), ptyd: rssKb(pids.ptyd) };
  sampling = false;
  await sampler;
  await sample();
  if (page && rows.at(-1).page_streams !== perf.sessions.startup.pageStreams) {
    problem(`稳态页面输出连接数变化：${perf.sessions.startup.pageStreams} → ${rows.at(-1).page_streams}`);
  }
  await saveProfiles('end');
  }
} catch (e) {
  exitCode = 1;
  problem(`压测中断：${e.stack || e.message}`);
} finally {
  ({ detached, forced, remaining: leftover } = await teardown());
}

// ---------------------------------------------------------------- report

const results = analyze(rows);
fs.writeFileSync(path.join(cfg.out, 'trend.json'), JSON.stringify(results, null, 2));
fs.writeFileSync(path.join(cfg.out, 'perf.json'), JSON.stringify(perf, null, 2));
const grew = growing(results);
if (leftover.length) {
  problem(`结束后仍有 ${leftover.length} 个属于本次压测的进程：${leftover.map((p) => `${p.pid}(${p.args.slice(0, 2).join(' ')})`).join(', ')}`);
}
// Where the goroutines are: the largest stack groups of the final loomd and ptyd dump.
function goroutineGroups(file) {
  let text;
  try { text = fs.readFileSync(file, 'utf8'); } catch { return ''; }
  const groups = new Map();
  for (const block of text.split('\n\n')) {
    const lines = block.split('\n');
    if (!lines[0]?.startsWith('goroutine ')) continue;
    const frames = lines.slice(1).filter((l) => !l.startsWith('\t')).slice(0, 4).join(' <- ').replace(/\(0x[0-9a-f, .]*\)/g, '()');
    groups.set(frames, (groups.get(frames) || 0) + 1);
  }
  return [...groups].sort((a, b) => b[1] - a[1]).slice(0, 12).map(([k, n]) => `${String(n).padStart(5)}  ${k}`).join('\n');
}
const groupsText = ['loomd', 'ptyd'].map((who) => `## ${who} 最终 goroutine 分组（前 12）\n${goroutineGroups(path.join(cfg.out, 'profiles', `${who}-goroutine-end.txt`))}`).join('\n\n');
fs.writeFileSync(path.join(cfg.out, 'goroutine-groups.txt'), groupsText + '\n');
// Heap growth between the end of warm and the end of the run, when go is available.
for (const who of ['loomd', 'ptyd']) {
  const baseP = path.join(cfg.out, 'profiles', `${who}-heap-warm.pb.gz`);
  const endP = path.join(cfg.out, 'profiles', `${who}-heap-end.pb.gz`);
  if (fs.existsSync(baseP) && fs.existsSync(endP)) {
    const r = spawnSync('go', ['tool', 'pprof', '-top', '-nodecount=25', '-inuse_space', '-base', baseP, cfg.bin, endP], { encoding: 'utf8', env: { ...process.env, GOFLAGS: '-buildvcs=false' }, timeout: 120000 });
    fs.writeFileSync(path.join(cfg.out, 'profiles', `${who}-heap-diff.txt`), r.status === 0 ? r.stdout : `go tool pprof 失败：${r.stderr || r.error}\n`);
  }
}
const summary = [
  `# 压测结果（${new Date().toISOString()}）`,
  '',
  `配置：${JSON.stringify({ ...cfg, bin: path.basename(cfg.bin) })}`,
  `实际运行 ${rows.at(-1)?.t ?? 0} 秒，${rows.length} 个样本，样本文件 ${path.join(cfg.out, 'samples.csv')}。`,
  '',
  '## 趋势判断（warm 基线 vs 稳态窗口）',
  '',
  table(results),
  '',
  '磁盘计入每个已启动会话的有限元数据、模拟 CLI 的事件以及用量索引。其余文件与超额部分接受增长检查。',
  ...['warm', 'settle'].map(p => rows.findLast(r => r.phase === p)).filter(Boolean).map(r =>
    `- ${r.phase} 末次采样共 ${r.state_bytes} B，${r.run_count} 个会话元数据 ${r.run_bytes} B，事件 ${r.event_bytes} B，索引 ${r.index_bytes} B，其他 ${r.state_other_bytes} B。`),
  '',
  grew.length ? `**增长的指标：${grew.map((r) => r.label).join('、')}**` : '没有指标在稳态窗口内增长。',
  '',
  '## 性能',
  '',
  '```json',
  JSON.stringify(perf, null, 2),
  '```',
  '',
  '## 问题',
  '',
  problems.length ? problems.map((p) => `- ${p}`).join('\n') : '无。',
  '',
  groupsText,
  '',
  `独立进程 ${detached.length} 个，强制结束 ${forced.length} 个，最终残留 ${leftover.length} 个。按本次压测的 SOAK_MARK 核对。`,
  '',
].join('\n');
fs.writeFileSync(path.join(cfg.out, 'summary.md'), summary);
console.log('\n' + summary);
if (!cfg.keep) fs.rmSync(base, { recursive: true, force: true });
else log(`保留私有目录 ${base}`);
if (grew.length || problems.length || leftover.length) exitCode = 1;
process.exit(exitCode);
