#!/usr/bin/env node
// Agent browser efficiency against a real loomd (feat/browser-agent-efficiency):
//   * tab reuse/activation, navigation results, network and batch hints through
//     the real `loomd browser` CLI and the broker;
//   * the popup-form task (open, fill 3 fields, pick from a custom dropdown and
//     a native select, submit -> validation error, correct, submit) replayed by
//     the same Agent policy against a BASELINE loomd + page scripts (default
//     9a8f44b6f) and the NEW ones, counting `loomd browser` commands and the
//     bytes they returned (what the Agent reads), with a re-rendering form too.
// The Mac's WKWebView is replaced by a protocol-faithful fake host: a real
// Chromium runs loom-agent.js the way BrowserAutomation does
// (web/dev/browser-frames.mjs); Swift-only plumbing (BrowserFeedback.effect's
// redaction, the failed-request counters) is covered by swift tests. Private
// HOME, random ports, fake CLI only (no model). Exits 1 on any failed check.
//
// feat/browser-token-r2 adds a data-platform console page
// (browser-console-fixture.mjs) and a task on it (open a drawer, fill a form
// with custom dropdowns and a date picker, save), run by two Agent habits
// against the loomd of the revision before that round (--prev) and the new one:
//   habit    what the measured real session did: --json on every command and a
//            full `snapshot -i --max 180` after each step that changes the page
//   guided   what the help, the Lead prompt and browser.md now say: text
//            replies and `--diff` on those steps
// It counts commands, returned bytes, estimated tokens (character-class
// weights fitted to a real provider's input_tokens growth) and a cost that
// weighs each output by the turns it stays in the context (HOLD) plus the
// cache read of every model call (CALL).
//
//   node web/dev/e2e-browser-agent-efficiency.mjs [--loomd <new loomd>] [--baseline <rev>]
//        [--baseline-loomd <bin> --baseline-resources <dir>] [--prev <rev>]
//        [--prev-loomd <bin> --prev-resources <dir>] [--report <json>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { loomdBinary, releasedLoomd, recordOwned, stopOwned, trackTestEnv, disposeAll } from './e2e-args.mjs';
import { ownedTempDir } from './test-resources.mjs';
import { openPage } from './browser-agent-page.mjs';
import { serveTwo } from './browser-fixtures.mjs';
import { formPages } from './browser-form-fixture.mjs';
import { consolePages } from './browser-console-fixture.mjs';
import { estTokens, HOLD, CALL, cost } from './browser-token-estimate.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const KEEP = argv.includes('--keep');
const REPORT = opt('--report');
const BASELINE_REV = opt('--baseline', '9a8f44b6f');
const PREV_REV = opt('--prev', 'f4e9bb05e');
// Only the console task (what the token round measures), for quick runs.
const ONLY_TOKEN = argv.includes('--only-token');
// Where screenshots of the console page go (light and dark), when asked for.
const SHOTS = opt('--screenshots');

const root = ownedTempDir('loom-browser-eff-');
const BIN = path.join(root, 'bin');
fs.mkdirSync(BIN, { recursive: true });
const newLoomd = loomdBinary(argv, path.join(BIN, 'new'));
let baseLoomd = opt('--baseline-loomd');
let baseResources = opt('--baseline-resources');
if (!baseLoomd && !ONLY_TOKEN) {
  baseLoomd = releasedLoomd(BASELINE_REV, path.join(root, 'base'));
  baseResources = path.join(root, 'base', 'src-' + BASELINE_REV, 'mac', 'Resources', 'browser');
}
if (!ONLY_TOKEN && (!baseResources || !fs.existsSync(path.join(baseResources, 'loom-agent.js')))) throw new Error('基线页面脚本目录不可用：' + baseResources);
let prevLoomd = opt('--prev-loomd');
let prevResources = opt('--prev-resources');
if (!prevLoomd) {
  prevLoomd = releasedLoomd(PREV_REV, path.join(root, 'prev'));
  prevResources = path.join(root, 'prev', 'src-' + PREV_REV, 'mac', 'Resources', 'browser');
}
if (!prevResources || !fs.existsSync(path.join(prevResources, 'loom-agent.js'))) throw new Error('上一版页面脚本目录不可用：' + prevResources);

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const q = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";

const servers = await serveTwo(() => ({ ...formPages(), ...consolePages() }));
const formURL = servers.A.origin + '/form';
const consoleURL = servers.A.origin + '/console';
const loginURL = servers.A.origin + '/login-page';

// ---------------------------------------------------------------- one stack
// A private loomd with a Claude stand-in, a granted fake Mac host and a real
// Chromium as its page. `effects` is whether the page scripts and the host's
// write feedback are the new ones (the baseline ones know no `effect`).
async function startStack({ label, loomd, resources, effects }) {
  const base = fs.realpathSync(fs.mkdtempSync(path.join(root, label + '-')));
  const HOME = path.join(base, 'home');
  const bin = path.join(base, 'bin');
  for (const d of [HOME, bin, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
  const env = {};
  for (const [k, v] of Object.entries(process.env)) {
    if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
    if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
    env[k] = v;
  }
  Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
    XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: bin, PATH: safePath(bin) });
  fs.symlinkSync(fs.realpathSync(loomd), path.join(bin, 'loomd'));
  trackTestEnv(env);
  const run = (...args) => spawnSync(path.join(bin, 'loomd'), args, { env, encoding: 'utf8', timeout: 30000 });
  const port = await freePort();
  const BASE = `http://127.0.0.1:${port}`;
  // Scripts dropped at $HOME/cmd-<run> run inside the Agent's own process tree,
  // the way the real Agent's Bash tool runs `loomd browser` (BG9-01).
  fs.writeFileSync(path.join(bin, 'fakeclaude'), `#!/bin/sh
echo "FAKE-READY"
me=$$
cmd="$HOME/cmd-$LOOM_RUN_ID"
( while kill -0 $me 2>/dev/null; do
    if [ -f "$cmd" ]; then sh "$cmd" > "$cmd.tmp" 2>&1; echo "rc=$?" >> "$cmd.tmp"; rm -f "$cmd"; mv "$cmd.tmp" "$cmd.out"; fi
    sleep 0.05
  done ) &
while IFS= read -r l; do :; done
`, { mode: 0o755 });
  fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
    gateway: { listen: '127.0.0.1:0' },
    profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
  }), { mode: 0o600 });
  const proj = path.join(HOME, 'proj');
  fs.mkdirSync(proj, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

  const stack = { label, hostOps: [], effects, closers: [] };
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error(label + ' serve --daemon: ' + r.stdout + r.stderr);
  stack.closers.push(async () => { const owned = recordOwned(env); run('stop'); await stopOwned(owned, env); });
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'browser-eff', [proj]);
  stack.ws = ws; stack.api = api;

  // ---- the page the fake Mac renders ----
  const frameOptions = resources ? {
    agentSource: ['playwright-injected.js', 'loom-agent.js', 'loom-demo.js'].map((f) => fs.readFileSync(path.join(resources, f), 'utf8')).join('\n;') + '\n;__loomAgent.configure({browserName: "chromium"});0',
    beaconSource: fs.readFileSync(path.join(resources, 'loom-frame.js'), 'utf8'),
  } : {};
  const mac = await openPage({ width: 1000, height: 700, launchEnv: env, frameOptions });
  stack.mac = mac;
  stack.closers.unshift(() => mac.close());

  const host = new WebSocket(`ws://127.0.0.1:${port}/api/browser/host`, { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
  stack.closers.unshift(() => { try { host.close(); } catch { /* closed */ } });
  const inbox = [];
  host.onmessage = (e) => inbox.push(JSON.parse(e.data));
  await new Promise((resolve, reject) => { host.onopen = resolve; host.onerror = () => reject(new Error('host WS 连接失败')); });
  const next = async (type, pred = () => true) => {
    for (let i = 0; i < 400; i++) {
      const at = inbox.findIndex((m) => m.type === type && pred(m));
      if (at >= 0) return inbox.splice(at, 1)[0];
      await sleep(25);
    }
    throw new Error('宿主没收到 ' + type);
  };
  const hello = await next('hello');
  const send = (m) => host.send(JSON.stringify({ ...m, epoch: hello.epoch }));
  send({ type: 'ready', protocol: 1, revision: hello.revision, claims: true });
  send({ type: 'grant', token: 'g_eff_' + label, workspace: ws.id });
  await next('grantState', (m) => m.active === true);
  const beat = setInterval(() => send({ type: 'heartbeat', token: 'g_eff_' + label, workspace: ws.id }), 4000);
  stack.closers.unshift(() => clearInterval(beat));

  const stateSeq = new Map();
  const mark = async () => ({ url: await mac.evaluate('location.href'), title: await mac.evaluate('document.title') });
  const syntheticNetwork = [
    { seq: 1, type: 'fetch', method: 'GET', url: 'https://api.corp/list', status: 200, ok: true, duration: 40, at: '2026-11-10T08:00:00.000Z' },
    { seq: 2, type: 'xhr', method: 'POST', url: 'https://api.corp/save', status: 503, ok: false, duration: 90, at: '2026-11-10T08:00:01.000Z' },
    { seq: 3, type: 'fetch', method: 'GET', url: 'https://api.corp/me', status: 401, ok: false, duration: 30, at: '2026-11-10T08:00:02.000Z' },
    { seq: 4, type: 'fetch', method: 'GET', url: 'https://cdn.corp/a.js', status: 0, ok: false, error: 'TypeError', duration: 11, at: '2026-11-10T08:00:03.000Z' },
  ];
  // BrowserAutomation.execute for a write: observers on, act, effect, notices, page.
  const write = async (m, act) => {
    const a = m.args || {};
    const before = await mark();
    const marks = await mac.frames.feedbackStart();
    let result = await act();
    await sleep(120); // BrowserAutomation.settle
    if (effects) {
      const effect = await mac.frames.effectsFinish(marks, m.op === 'fill' ? a.ref : '');
      if (Object.keys(effect).length) result.effect = effect;
    }
    const notices = await mac.frames.feedbackFinish(marks);
    if (notices.length) result.notices = notices;
    const after = await mark();
    result.page = { ...after, navigated: after.url !== before.url };
    if (a.diff) result.snapshot = (await mac.snapshot({ diff: true })).text;
    else if (a.snapshot) result.snapshot = (await mac.snapshot({ interactive: true })).text;
    return result;
  };
  host.onmessage = async (e) => {
    const m = JSON.parse(e.data);
    if (m.type !== 'command') { inbox.push(m); return; }
    stack.hostOps.push(m.op);
    const a = m.args || {};
    const reply = (result) => send({ type: 'reply', id: m.id, ok: true, result });
    try {
      switch (m.op) {
        case 'open':
        case 'goto': {
          const url = String(a.url || '');
          if (url.includes('/never')) { reply({ page: { url, title: '旧页面', navigated: true, loading: true } }); break; }
          const target = url.includes('/dashboard') ? loginURL : url;
          await mac.goto(target);
          const page = { ...(await mark()), navigated: true, committed: true, status: 200 };
          // The Mac pushes the tab's state after every navigation: the catalog's URL follows.
          if (m.tab) send({ type: 'state', tab: m.tab, seq: (stateSeq.set(m.tab, (stateSeq.get(m.tab) || 1) + 1), stateSeq.get(m.tab)), fields: { url: page.url, title: page.title, loading: false } });
          reply(m.op === 'open' ? { tabState: { url: page.url, title: page.title, loading: false, canGoBack: false, canGoForward: false, takeover: false, seq: 1 } } : { page });
          break;
        }
        case 'snapshot': reply({ snapshot: (await mac.snapshot({ interactive: !!a.interactive, diff: !!a.diff, viewport: !!a.viewport, max: a.max, root: a.root })).text }); break;
        case 'find': reply(await mac.frames.find({ role: a.role, name: a.name, text: a.text, label: a.label, exact: a.exact, limit: a.limit, root: a.root })); break;
        case 'network': reply({ entries: syntheticNetwork.filter((x) => !a.failed || !x.ok), total: 4, last: 4, dropped: 0 }); break;
        case 'click': reply(await write(m, async () => {
          const p = await mac.frames.actionPoint(a.ref, 'click', a.timeout ?? 2000);
          if (!p.ok) throw Object.assign(new Error(`click @${a.ref} 无法执行：${p.reason}`), { code: 'timeout' });
          await mac.click(p);
          return p.relocated ? { relocated: p.relocated } : {};
        })); break;
        case 'fill': reply(await write(m, async () => {
          const at = await mac.frames.actionPoint(a.ref, 'fill');
          if (!at.ok) throw new Error('fill 不可操作：' + at.reason);
          const state = await mac.call(a.ref, 'fillPrepare', a.text);
          await mac.insertText(a.text);
          return mac.call(a.ref, 'fillVerify', a.text, state.before);
        })); break;
        case 'select': reply(await write(m, async () => ({ selected: await mac.call(a.ref, 'select', a.values || [a.value]) }))); break;
        default: reply({});
      }
    } catch (err) {
      send({ type: 'reply', id: m.id, ok: false, code: err.code || 'not_found', error: String(err.message || err) });
    }
  };

  // ---- the Agent ----
  // Each Agent is a fake Claude whose process tree runs the scripts dropped at
  // $HOME/cmd-<run>; `loomd` is any loomd command run as that Agent.
  const startAgent = async () => {
    const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: 'root:' + proj, cols: 120, rows: 30 });
    const runID = agent.agent.run;
    const cmdFile = path.join(HOME, 'cmd-' + runID);
    const loomd = async (...args) => {
      fs.rmSync(cmdFile + '.out', { force: true });
      fs.writeFileSync(cmdFile + '.new', [path.join(bin, 'loomd'), ...args].map(q).join(' ') + '\n');
      fs.renameSync(cmdFile + '.new', cmdFile);
      for (const t0 = Date.now(); Date.now() - t0 < 60000; await sleep(30)) {
        if (!fs.existsSync(cmdFile + '.out')) continue;
        const text = fs.readFileSync(cmdFile + '.out', 'utf8');
        const m = text.match(/\nrc=(\d+)\n$|^rc=(\d+)\n$/);
        return { code: Number(m?.[1] ?? m?.[2]), out: text.replace(/\n?rc=\d+\n$/, '') };
      }
      throw new Error('Agent 里的 loomd 没有返回：' + args.join(' '));
    };
    return { runID, loomd, cli: (...args) => loomd('browser', '--workspace', ws.id, ...args) };
  };
  const first = await startAgent();
  Object.assign(stack, { runID: first.runID, cli: first.cli, loomd: first.loomd, startAgent });
  // Argo's page: it reads the `ui` feed of the window socket, answers a link
  // event with {opened:"argo"} and the Mac then adopts the new native tab with
  // the link's one-time claim token; the page makes no group of its own, the
  // Hub puts the tab in its caller's group (round 5).
  stack.startPage = async () => {
    const sock = new WebSocket(`ws://127.0.0.1:${port}/api/events`, { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
    stack.closers.unshift(() => { try { sock.close(); } catch { /* closed */ } });
    await new Promise((resolve, reject) => { sock.onopen = resolve; sock.onerror = () => reject(new Error('events WS 连接失败')); });
    sock.onmessage = async (e) => {
      const f = JSON.parse(e.data);
      const ev = f.src === 'ui' && f.data ? (typeof f.data === 'string' ? JSON.parse(f.data) : f.data) : null;
      if (ev?.type !== 'ui' || ev.op !== 'url') return;
      // A caller with a page of its own (reuse): Argo opens nothing, loomd moves that page.
      const reused = !!(ev.reuse && ev.claim);
      await api('POST', '/api/ui/ack', { id: ev.id, ok: true, result: { opened: 'argo', ...(reused ? { reused: true } : {}) } });
      if (!reused) send({ type: 'adopt', requestId: 'adopt-' + ev.id, provisional: 'p-' + ev.id, ws: ws.id, url: ev.url, user: true, claim: ev.claim });
    };
    sock.send(JSON.stringify({ type: 'subscribe', src: 'ui', ws: ws.id, sub: 1 }));
    await sleep(300);
  };
  stack.tabs = async () => (await api('GET', `/api/browser/tabs?ws=${encodeURIComponent(ws.id)}`)).tabs.filter((t) => t.ws === ws.id);
  stack.close = () => disposeAll([...stack.closers, () => { if (!KEEP) fs.rmSync(base, { recursive: true, force: true }); }]);
  return stack;
}

// ------------------------------------------------------ the popup-form task
// One Agent policy for every stack; it reads only when a ref or a fact it needs
// is not in what it has seen since (the replies of this run, latest wins):
//   separate   plain commands; `snapshot -i` when a needed ref is missing
//   snapshot   the steps that open UI or submit carry `--snapshot`
//   diff       the same steps carry `--diff`
//   effect     plain commands, the new loomd's replies carry the facts
const NAME_OK = '每日汇总任务';
async function popupTask(stack, mode, { rerender, bulk }) {
  const steps = [];
  let known = '';
  const dead = new Set(); // refs the page answered "gone" for: never tried again
  const run = async (...args) => {
    const r = await stack.cli(...args);
    steps.push({ cmd: args.join(' '), code: r.code, bytes: Buffer.byteLength(r.out), ...(r.code !== 0 ? { error: r.out.trim().slice(0, 160) } : {}) });
    known += '\n' + r.out;
    return r;
  };
  const refIn = (role, name) => {
    const re = new RegExp(`${role} "${name}"[^\\n]*?\\[ref=([^\\]]+)\\]`, 'g');
    return [...known.matchAll(re)].map((m) => m[1]).filter((ref) => !dead.has(ref)).at(-1) ?? null;
  };
  const need = async (role, name) => {
    let ref = refIn(role, name);
    if (!ref) { await run('snapshot', '-i'); ref = refIn(role, name); }
    if (!ref) throw new Error(`Agent 找不到 ${role} ${name}`);
    return ref;
  };
  const flag = mode === 'snapshot' ? ['--snapshot'] : mode === 'diff' ? ['--diff'] : [];
  // A write whose ref may be stale after a re-render: on that error, look at
  // the refs the error itself lists, else read the page, then retry once.
  const act = async (role, name, build, withFlag = false) => {
    const first = await need(role, name);
    let r = await run(...build(first), ...(withFlag ? flag : []));
    if (r.code !== 0 && /找不到|已提交过写操作|页面已变化/.test(r.out)) {
      dead.add(first);
      r = await run(...build(await need(role, name)), ...(withFlag ? flag : []));
    }
    return r;
  };
  const url = `${formURL}?${rerender ? 'rerender=1&' : ''}bulk=${bulk}&run=${mode}-${stack.label}-${Date.now()}`;
  await run('open', url);
  await act('button', '新建任务', (r) => ['click', '@' + r], true);
  await act('textbox', '任务名称', (r) => ['fill', '@' + r, '汇总']);
  await act('textbox', '负责人', (r) => ['fill', '@' + r, '李四']);
  await act('textbox', '备注', (r) => ['fill', '@' + r, '自动创建']);
  await act('combobox', '任务类型', (r) => ['click', '@' + r], true);
  await act('option', '流式', (r) => ['click', '@' + r]);
  await act('combobox', '区域', (r) => ['select', '@' + r, '华东']);
  const submit1 = await act('button', '提交', (r) => ['click', '@' + r], true);
  const sawError = /名称至少 4 个字符/.test(submit1.out);
  await act('textbox', '任务名称', (r) => ['fill', '@' + r, NAME_OK]);
  const submit2 = await act('button', '提交', (r) => ['click', '@' + r], true);
  const created = /任务已创建：每日汇总任务/.test(submit2.out);
  const submits = await stack.mac.evaluate('JSON.stringify(submits)');
  const totalBytes = steps.reduce((n, s) => n + s.bytes, 0);
  return { mode, rerender, bulk, commands: steps.length, failedCommands: steps.filter((s) => s.code !== 0).length, bytes: totalBytes, sawError, created, submits: JSON.parse(submits), steps };
}

// ------------------------------------------------------------ the console task
const strings = (v) => (typeof v === 'string' ? [v] : v && typeof v === 'object' ? Object.values(v).flatMap(strings) : []);
// What a --json reply says, as the Agent reads it (refs live inside strings).
const readable = (out) => { try { return strings(JSON.parse(out)).join('\n'); } catch { return out; } };

const SAVED = { name: '每日汇总任务', type: '批处理', source: 'bmq_ad_union_sg', topic: 'acme_ad_event', date: '2026-11-12', owner: '李四' };

// One model call per command (the measured Agent bundled ~2 dependent commands
// per call; the same bundling applies to both habits, so it cancels out).
async function consoleTask(stack, habit) {
  const json = habit === 'habit';
  const steps = [];
  let known = '';
  const dead = new Set();
  const run = async (...args) => {
    const r = await stack.cli(...args, ...(json ? ['--json'] : []));
    steps.push({ cmd: args.join(' '), code: r.code, bytes: Buffer.byteLength(r.out), tokens: estTokens(r.out), out: r.out });
    known += '\n' + (json ? readable(r.out) : r.out);
    return r;
  };
  const refIn = (role, name) => {
    const re = new RegExp(`${role} "${name}"[^\\n]*?\\[ref=([^\\]]+)\\]`, 'g');
    return [...known.matchAll(re)].map((m) => m[1]).filter((ref) => !dead.has(ref)).at(-1) ?? null;
  };
  // A ref the Agent has not seen: the page list, then what the list's own
  // truncation note and the help point to (find).
  const need = async (role, name) => {
    let ref = refIn(role, name);
    if (!ref) { await run('snapshot', '-i', '--max', '180'); ref = refIn(role, name); }
    if (!ref) { await run('find', '--role', role, '--name', name); ref = refIn(role, name); }
    if (!ref) throw new Error(`Agent 找不到 ${role} ${name}`);
    return ref;
  };
  // A write that changes what is on the page: the habit reads the whole list
  // again, the guided Agent asks for the change.
  const ui = async (role, name, build) => {
    const attempt = async (ref) => {
      if (json) { const r = await run(...build(ref)); if (r.code === 0) await run('snapshot', '-i', '--max', '180'); return r; }
      return run(...build(ref), '--diff');
    };
    const first = await need(role, name);
    let r = await attempt(first);
    if (r.code !== 0 && /找不到|已提交过写操作|页面已变化/.test(r.out)) { dead.add(first); r = await attempt(await need(role, name)); }
    return r;
  };
  const plain = async (role, name, build) => {
    const first = await need(role, name);
    let r = await run(...build(first));
    if (r.code !== 0 && /找不到|已提交过写操作|页面已变化/.test(r.out)) { dead.add(first); r = await run(...build(await need(role, name))); }
    return r;
  };
  await run('open', `${consoleURL}?route=instances&run=${habit}-${stack.label}-${Date.now()}`);
  await run('snapshot', '-i', '--max', '180');
  await ui('menuitem', '任务开发', (r) => ['click', '@' + r]);
  await ui('button', '新建任务', (r) => ['click', '@' + r]);
  await plain('textbox', '任务名称', (r) => ['fill', '@' + r, SAVED.name]);
  await ui('combobox', '任务类型', (r) => ['click', '@' + r]);
  await plain('option', SAVED.type, (r) => ['click', '@' + r]);
  await ui('combobox', '数据来源', (r) => ['click', '@' + r]);
  await plain('option', SAVED.source, (r) => ['click', '@' + r]);
  await plain('textbox', 'Topic', (r) => ['fill', '@' + r, SAVED.topic]);
  await plain('textbox', '起始日期', (r) => ['fill', '@' + r, SAVED.date]);
  await plain('textbox', '负责人', (r) => ['fill', '@' + r, SAVED.owner]);
  const save = await ui('button', '保存', (r) => ['click', '@' + r]);
  const saved = JSON.parse(await stack.mac.evaluate('JSON.stringify(saved)'));
  const tokens = steps.reduce((n, s) => n + s.tokens, 0);
  const bytes = steps.reduce((n, s) => n + s.bytes, 0);
  return {
    habit, stack: stack.label, commands: steps.length, failedCommands: steps.filter((s) => s.code !== 0).length, bytes,
    tokens: Math.round(tokens), cost: cost(tokens, steps.length), saved, ok: JSON.stringify(saved) === JSON.stringify([SAVED]),
    sawSavedToast: /保存成功/.test(save.out), dateFill: steps.find((s) => s.cmd.startsWith('fill') && s.cmd.endsWith(SAVED.date)), steps,
  };
}

const results = [];
const tokenRuns = [];
let failed = null;
let base = null, fresh = null, prev = null;
const STOP = Symbol('only-token done');
try {
  fresh = await startStack({ label: 'new', loomd: newLoomd, resources: null, effects: true });
  prev = await startStack({ label: 'prev', loomd: prevLoomd, resources: prevResources, effects: true });

  console.log(`— 控制台任务：习惯用法 / 新用法，上一版（${PREV_REV}）/ 新 loomd`);
  for (const [stack, habit] of [[prev, 'habit'], [prev, 'guided'], [fresh, 'habit'], [fresh, 'guided']]) {
    const r = await consoleTask(stack, habit);
    tokenRuns.push(r);
    ok(r.ok && r.failedCommands === 0, `${stack.label}/${habit}：任务按期望保存，没有失败命令`);
    ok(r.sawSavedToast, `${stack.label}/${habit}：保存的回复里能读到“保存成功”` + (r.sawSavedToast ? '' : '\n' + r.steps.slice(-2).map((x) => `[${x.cmd}] ${x.out.slice(0, 1500)}`).join('\n')));
    console.log(`    命令 ${r.commands}，返回 ${r.bytes} 字节，估算 ${r.tokens} token，累计成本 ${(r.cost / 1e6).toFixed(1)}M`);
  }
  const run = (stack, habit) => tokenRuns.find((r) => r.stack === stack && r.habit === habit);
  const count = (re, r) => r.steps.filter((x) => re.test(x.out)).length;
  const [pH, pG, nH, nG] = [run('prev', 'habit'), run('prev', 'guided'), run('new', 'habit'), run('new', 'guided')];
  // What the new loomd and page scripts change, run by the same guided Agent.
  ok(count(/页面同上/, nG) >= 4 && count(/页面同上/, pG) === 0, `写操作回复里没变的页面行只写“页面同上”：新 ${count(/页面同上/, nG)} 次，上一版 ${count(/页面同上/, pG)} 次`);
  const notices = (r) => (r.dateFill.out.match(/^页面新增文本/gm) || []).length;
  ok(notices(nG) === 1 && notices(pG) > 10, `日历弹出的文字合成一行：${notices(pG)} 行 → ${notices(nG)} 行`);
  ok(nG.dateFill.out.length < pG.dateFill.out.length / 2, `填日期那一步的回复 ${pG.dateFill.out.length} → ${nG.dateFill.out.length} 字符`);
  ok(count(/与上次快照相同的行占 \d+%/, nH) >= 3 && count(/与上次快照相同的行占/, pH) === 0, `重复的 -i 快照末尾提示 --diff：新 ${count(/与上次快照相同的行占/, nH)} 条，上一版 ${count(/与上次快照相同的行占/, pH)} 条`);
  ok(/变化太多，返回完整快照；上次是 -i/.test(nG.steps[2].out) && /与上次快照相比：\+\d+ -\d+ 行/.test(pG.steps[2].out), '换了整个页面后的 --diff：新的按 -i 重读，上一版返回比整页更大的 diff');
  ok(nG.steps[2].tokens < pG.steps[2].tokens / 1.5, `换页那一步 ${Math.round(pG.steps[2].tokens)} → ${Math.round(nG.steps[2].tokens)} token`);
  // The whole task: the measured habit on the previous loomd against the new guidance on the new one.
  ok(nG.commands < pH.commands, `命令数 ${pH.commands} → ${nG.commands}`);
  ok(nG.tokens < pH.tokens * 0.5, `估算 token ${pH.tokens} → ${nG.tokens}（少于一半）`);
  ok(nG.cost < pH.cost * 0.75, `累计成本 ${(pH.cost / 1e6).toFixed(2)}M → ${(nG.cost / 1e6).toFixed(2)}M（少 25% 以上）`);
  ok(nG.tokens < pG.tokens * 0.8, `同样的新用法，loomd 本身：${pG.tokens} → ${nG.tokens} token`);
  // A caller that keeps the old habit (--json, a whole snapshot after every step) pays at most the hint lines more.
  ok(nH.tokens <= pH.tokens * 1.05, `老习惯不会更差：${pH.tokens} → ${nH.tokens} token`);
  if (SHOTS) {
    // The console page the runs drove (with the drawer open and a calendar
    // out), light and dark, as the fake Mac's Chromium draws it.
    fs.mkdirSync(SHOTS, { recursive: true });
    const mac = fresh.mac;
    await mac.goto(consoleURL + '?route=development');
    await mac.evaluate(`document.getElementById('new').click(); document.getElementById('date').focus(); 0`);
    await sleep(200);
    for (const scheme of ['light', 'dark']) {
      await mac.send('Emulation.setEmulatedMedia', { features: [{ name: 'prefers-color-scheme', value: scheme }] });
      await sleep(150);
      const shot = await mac.send('Page.captureScreenshot', { format: 'png' });
      fs.writeFileSync(path.join(SHOTS, `console-${scheme}.png`), Buffer.from(shot.data, 'base64'));
      console.log('  截图', path.join(SHOTS, `console-${scheme}.png`));
    }
    await mac.send('Emulation.setEmulatedMedia', { features: [] });
  }
  if (ONLY_TOKEN) throw STOP;
  // At most two browsers at a time (the e2e harness's limit): the previous
  // stack goes before the baseline one comes.
  await prev.close();
  prev = null;
  base = await startStack({ label: 'base', loomd: baseLoomd, resources: baseResources, effects: false });

  console.log('— 弹窗表单任务：同一个 Agent 策略，基线 vs 新');
  // bulk: how many rows of links/buttons the page has around the form (0: the
  // bare fixture; 40: a list page with ~120 more controls, like the platform).
  for (const bulk of [0, 40]) {
    for (const rerender of [false, true]) {
      for (const [stack, mode] of [[base, 'separate'], [base, 'snapshot'], [base, 'diff'], [fresh, 'effect']]) {
        const r = await popupTask(stack, mode, { rerender, bulk });
        r.stack = stack.label;
        results.push(r);
        const tag = `${stack.label}/${mode}${rerender ? '/重渲染' : ''}/页面规模${bulk}`;
        const expected = [{ name: NAME_OK, owner: '李四', note: '自动创建', type: '流式', region: 'east' }];
        ok(JSON.stringify(r.submits) === JSON.stringify(expected), `${tag}：任务按期望提交`);
        ok(r.created, `${tag}：回复里能看到“任务已创建”`);
        console.log(`    命令 ${r.commands}（失败 ${r.failedCommands}），返回 ${r.bytes} 字节`);
      }
    }
  }
  const pick = (stack, mode, rerender, bulk) => results.find((r) => r.stack === stack && r.mode === mode && r.rerender === rerender && r.bulk === bulk);
  for (const bulk of [0, 40]) for (const rerender of [false, true]) {
    const a = pick('base', 'separate', rerender, bulk), n = pick('new', 'effect', rerender, bulk);
    const tag = `${rerender ? '重渲染' : '普通'}表单/页面规模${bulk}`;
    ok(n.commands < a.commands, `${tag}：命令数 ${a.commands} → ${n.commands}`);
    ok(n.failedCommands <= a.failedCommands, `${tag}：失败命令不增加（${a.failedCommands} → ${n.failedCommands}）`);
    if (bulk > 0) ok(n.bytes < a.bytes / 2, `${tag}：返回字节 ${a.bytes} → ${n.bytes}（少于一半）`);
  }

  console.log('— 新 loomd：标签复用、导航结果、网络汇总、batch');
  const stack = fresh;
  const first = await stack.cli('open', formURL + '?page=reuse');
  ok(first.code === 0, '首次 open 成功：' + first.out.trim().split('\n').join(' | '));
  const opsBefore = stack.hostOps.length;
  const again = await stack.cli('open', formURL + '?page=reuse#section');
  ok(again.code === 0 && again.out.includes('已有同一页面'), 'open 同一地址（忽略 #）复用并切到前台：' + again.out.trim().split('\n').join(' | '));
  ok(stack.hostOps.length === opsBefore, '复用没有向 Mac 发任何命令');
  const second = await stack.cli('open', formURL + '?page=other', '--new');
  ok(second.code === 0, '--new 仍然新开页面');
  const tabs = await stack.tabs();
  ok(tabs.length >= 2 && tabs.every((t) => t.owner === `agent:${stack.runID}`), '标签都属于该 run');
  const firstTab = first.out.split('\n')[0].split('\t')[0];
  const used = await stack.cli('use', firstTab);
  ok(used.code === 0, `use ${firstTab} 成功`);

  const stuck = await stack.cli('goto', servers.A.origin + '/never');
  ok(/导航超时（no_response）/.test(stuck.out) && stuck.out.includes('标签仍是导航前的页面'), '没有响应的 goto 报告 timeout 而不是“已导航”：' + stuck.out.trim().split('\n')[0]);
  const login = await stack.cli('goto', servers.A.origin + '/dashboard');
  ok(/重定向到登录页/.test(login.out), '被重定向到登录页的 goto 报告 login：' + login.out.trim().split('\n').slice(0, 2).join(' | '));
  const good = await stack.cli('goto', formURL + '?page=ok');
  ok(good.code === 0 && !/导航超时|导航失败/.test(good.out), '正常 goto 没有误报');

  const net = await stack.cli('network', '--failed');
  for (const want of ['失败汇总：HTTP 5xx ×1', '失败汇总：HTTP 401/403 ×1', '失败汇总：网络错误 ×1', '（推测）']) ok(net.out.includes(want), `network 汇总含“${want}”`);

  const bailed = await stack.cli('batch', '--bail', 'click @e99999', 'snapshot', 'snapshot');
  ok(bailed.code !== 0 && /第 1 条失败，后面 2 条未执行/.test(bailed.out), 'batch --bail 报告未执行的条数：' + bailed.out.trim().split('\n').pop());
  const unbailed = await stack.cli('batch', 'click @e99999', 'snapshot -i', 'snapshot');
  ok(unbailed.code !== 0 && /第 1 条失败后又执行了 2 条；后面的步骤依赖它时加 --bail/.test(unbailed.out), 'batch 不加 --bail 时提示：' + unbailed.out.trim().split('\n').pop());

  console.log('— 新 loomd：ui url 打开的页面归调用方自己的 tab，复用只在自己的页面里找');
  await stack.startPage();
  const linkURL = servers.A.origin + '/form?page=ui-url';
  const known = await stack.tabs();
  const mine = known.find((t) => t.owner === `agent:${stack.runID}`);
  ok(mine, 'Agent 已有自己的浏览器 tab（group ' + mine?.group + '）');
  // The Agent has a page of its own: the link goes there, no tab is added.
  const u0 = await stack.loomd('ui', 'url', '--json', linkURL);
  const j0 = JSON.parse(u0.out);
  const moved = (await stack.tabs()).find((t) => t.id === mine.id);
  ok(u0.code === 0 && j0.reused === true && j0.reason === 'current_page' && j0.tab === mine.id && moved.url === linkURL && (await stack.tabs()).length === known.length, 'ui url 在 Agent 自己的当前页打开，不新开标签：' + u0.out.trim());
  // Only --new adds a tab (claimed by token, into the Agent's own group).
  const linkURL2 = servers.A.origin + '/form?page=ui-url-2';
  const u1 = await stack.loomd('ui', 'url', '--new', linkURL2);
  const claimed = (await stack.tabs()).find((t) => !known.some((k) => k.id === t.id));
  ok(u1.code === 0 && claimed && u1.out.includes(claimed.id), 'ui url --new 报告新标签：' + u1.out.trim());
  ok(claimed.owner === `agent:${stack.runID}` && claimed.group === mine.group, `新标签属于该 Agent，并且在它自己的 group（${claimed.group}）里`);
  ok((await stack.cli('use', claimed.id)).code === 0, 'use 新标签成功');
  const snap = await stack.cli('--tab', claimed.id, 'snapshot', '-i');
  ok(snap.code === 0, 'snapshot --tab 新标签成功：' + snap.out.trim().split('\n')[0]);
  const u2 = await stack.loomd('ui', 'url', linkURL2);
  ok(u2.code === 0 && u2.out.includes('已切换到已打开的标签 ' + claimed.id), '同一链接再 ui url：复用自己的标签：' + u2.out.trim());
  ok((await stack.tabs()).length === known.length + 1, '复用没有多开标签（只有 --new 的那一个新标签）');

  const other = await stack.startAgent();
  const denied = await other.cli('use', claimed.id);
  ok(denied.code !== 0 && denied.out.includes('别的会话或用户'), '别的 Agent 不能 use 这个标签：' + denied.out.trim());
  const deniedRead = await other.cli('--tab', claimed.id, 'snapshot');
  ok(deniedRead.code !== 0 && !deniedRead.out.includes('[ref='), '别的 Agent 读不到它的内容');
  const u3 = await other.loomd('ui', 'url', linkURL2);
  const all = await stack.tabs();
  const theirs = all.find((t) => t.owner === `agent:${other.runID}` && t.id !== claimed.id);
  ok(u3.code === 0 && theirs && !u3.out.includes('已切换到') && theirs.group !== claimed.group, '别的 Agent 的同一链接不会复用别人的页面，而是新开自己的：' + u3.out.trim());
  const still = all.find((t) => t.id === claimed.id);
  ok(still.owner === claimed.owner && still.group === claimed.group, '原来的标签没有被动过');
  ok((await other.cli('use', theirs.id)).code === 0, '别的 Agent 能用自己的新标签');
} catch (e) {
  if (e !== STOP) {
    failed = e;
    console.error('✗', e.message);
  }
} finally {
  await disposeAll([
    ...[prev, fresh, base].map((s) => () => s?.close()),
    () => servers.close(),
    () => { if (!KEEP) fs.rmSync(root, { recursive: true, force: true }); },
  ]);
}
const table = results.map((r) => ({ 页面规模: r.bulk, 表单: r.rerender ? '重渲染' : '普通', 栈: r.stack, 策略: r.mode, 命令数: r.commands, 失败命令: r.failedCommands, 返回字节: r.bytes }));
if (results.length) console.table(table);
if (tokenRuns.length) {
  console.table(tokenRuns.map((r) => ({ 栈: r.stack, 用法: r.habit, 命令数: r.commands, 返回字节: r.bytes, 估算token: r.tokens, 累计成本M: +(r.cost / 1e6).toFixed(2) })));
}
if (REPORT) {
  const slim = tokenRuns.map(({ steps, dateFill, ...r }) => ({ ...r, steps: steps.map(({ out, ...s }) => s) }));
  fs.writeFileSync(REPORT, JSON.stringify({ baseline: BASELINE_REV, prev: PREV_REV, hold: HOLD, call: CALL, results, tokenRuns: slim }, null, 2));
}
if (failed) process.exit(1);
