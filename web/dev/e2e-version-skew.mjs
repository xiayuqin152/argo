#!/usr/bin/env node
// Version skew between the Mac shell and loomd (UN-L:skew_next), with the
// released A2 (0cba2406) code itself on the old side, built from git history:
//
//   L  new page + A2 shell. This checkout's page (mock server, Chromium) gets
//      the bootstrap A2's HostLayoutBootstrap writes from the layout file the
//      A2 page and shell left (Fixtures/a2-state/shell-layout.json); a sidebar
//      toggle saves a seed and `merge: true` deltas, which go through A2's own
//      HostLayoutWriter. A2 rejects none of them and keeps the workspaces it
//      stored; one write A2 cannot make leaves its file as it was, and after
//      A2's `layoutError` the page sends the complete set again. A second
//      origin booted from A2's new bootstrap restores the page's layout.
//   A  new shell + A2 loomd. A2's /api/attention has no `agents`. This
//      checkout's LoomKit (AttentionClient + AgentNotificationCenter, the path
//      AttentionCenter runs) posts no Agent notification for it and still
//      lists the question for the menu bar; A2's page, booted with this
//      shell's bootstrap, posts its own `notify`: one notice in total. Against
//      this checkout's loomd the same probe posts the notice and the page
//      posts none, so the probe can see one.
//
//   node web/dev/e2e-version-skew.mjs [--loomd <this checkout's loomd>] [--keep]
//
// Needs a native swiftc (LOOM_SWIFTC, else swiftc on PATH, else the
// argo-build toolchain under ~/.local/share/argo-build) and Go with a warm
// module cache. Run real-loomd scripts inside sandbox.sh.
import { spawn, spawnSync, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import readline from 'node:readline';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { REPO, fakeCLI, loomdBinary, recordOwned, releasedLoomd, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const A2 = '0cba2406';
const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const KEEP = argv.includes('--keep');
const HOST = '6f1c2b3a-1d2e-4f50-8a9b-0c1d2e3f4a5b'; // the host of the A2 samples
const FIXTURES = path.join(REPO, 'mac/Tests/LoomKitTests/Fixtures/a2-state');
const SWIFTC = [process.env.LOOM_SWIFTC, ...(process.env.PATH || '').split(':').map((d) => path.join(d, 'swiftc')),
  path.join(os.homedir(), '.local/share/argo-build/swift-6.0.3-RELEASE-debian12/usr/bin/swiftc')].find((p) => p && fs.existsSync(p));
if (!SWIFTC) { console.error('需要 swiftc：设置 LOOM_SWIFTC，或把 swiftc 放进 PATH'); process.exit(2); }

const work = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-skew-')));
process.on('exit', () => { if (KEEP) console.log('保留：' + work); else fs.rmSync(work, { recursive: true, force: true }); });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const canonical = (v) => JSON.stringify(v, (_, x) => (x && typeof x === 'object' && !Array.isArray(x) ? Object.fromEntries(Object.entries(x).sort(([a], [b]) => (a < b ? -1 : 1))) : x));
async function until(fn, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}

// One executable from Swift sources: product files plus a small main.swift.
function swiftTool(name, sources, main) {
  const dir = path.join(work, name);
  fs.mkdirSync(dir, { recursive: true });
  fs.writeFileSync(path.join(dir, 'main.swift'), main);
  const out = path.join(dir, name);
  const r = spawnSync(SWIFTC, ['-j', String(Math.min(4, os.cpus().length)), '-module-cache-path', path.join(work, 'swift-mc'),
    '-o', out, ...sources, path.join(dir, 'main.swift')], { encoding: 'utf8', timeout: 600000 });
  if (r.status !== 0) throw new Error(`swiftc ${name} 失败：${(r.stderr || r.error?.message || '').slice(-3000)}`);
  return out;
}

// ---------- A2 shell: its layout writer, store and bootstrap ----------
const a2kit = path.join(work, 'a2-loomkit');
fs.mkdirSync(a2kit);
const a2files = ['HostLayoutStore.swift', 'HostLayoutWriter.swift', 'ShellCapabilities.swift'].map((f) => {
  fs.writeFileSync(path.join(a2kit, f), execFileSync('git', ['-C', REPO, 'show', `${A2}:mac/Sources/LoomKit/${f}`]));
  return path.join(a2kit, f);
});
// argv: <Layouts dir> <host>; stdin: the page's layoutSave messages in order,
// handled as A2's LoomWindow does (merge only when the message says so).
const a2shell = swiftTool('a2shell', a2files, `import Dispatch
import Foundation
let args = CommandLine.arguments
let host = UUID(uuidString: args[2])!
let store = HostLayoutStore(directory: URL(fileURLWithPath: args[1], isDirectory: true))
let saves = try JSONSerialization.jsonObject(with: FileHandle.standardInput.readDataToEndOfFile()) as! [[String: Any]]
let callbacks = DispatchQueue(label: "callbacks")
var failures = 0
let writer = HostLayoutWriter(store: store, queue: DispatchQueue(label: "writer"), callbackQueue: callbacks, onFailure: { failures += 1 })
for save in saves {
    writer.save(hostID: host, snapshot: save["snapshot"] as! [String: Any], merge: (save["merge"] as? Bool) == true)
}
let done = DispatchSemaphore(value: 0)
var barrier = false
writer.barrier { barrier = $0; done.signal() }
done.wait()
callbacks.sync {}
let bootstrap = HostLayoutBootstrap.script(hostID: host, snapshotJSON: store.bootstrapJSON(hostID: host), titlebarHeight: 0, titlebarLeftInset: 0, build: 1360)
let out: [String: Any] = ["failures": failures, "barrier": barrier, "bootstrap": bootstrap]
print(String(decoding: try JSONSerialization.data(withJSONObject: out), as: UTF8.self))
`);
const layouts = path.join(work, 'Layouts');
fs.mkdirSync(layouts);
const layoutFile = path.join(layouts, HOST + '.json');
fs.copyFileSync(path.join(FIXTURES, 'shell-layout.json'), layoutFile);
const a2Layout = JSON.parse(fs.readFileSync(layoutFile, 'utf8'));
const runA2Shell = (saves) => {
  const r = spawnSync(a2shell, [layouts, HOST], { input: JSON.stringify(saves), encoding: 'utf8', timeout: 30000 });
  if (r.status !== 0) throw new Error('a2shell: ' + r.stderr);
  return JSON.parse(r.stdout);
};

// ---------- this checkout's shell: LoomKit's attention path ----------
const kit = execFileSync('find', [path.join(REPO, 'mac/Sources/LoomKit'), '-name', '*.swift'], { encoding: 'utf8' }).trim().split('\n');
// argv: <port> <token>; each "snap" line on stdin: one /api/attention read,
// folded as AttentionCenter folds it; prints what the shell would do. "boot"
// prints this shell's page bootstrap (its capabilities, no stored layout).
const probe = swiftTool('attention-probe', kit, `import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
let args = CommandLine.arguments
let client = AttentionClient(port: Int(args[1])!, token: args[2])
let host = UUID()
var center = AgentNotificationCenter()
while let line = readLine() {
    if line == "boot" {
        let script = HostLayoutBootstrap.script(hostID: host, hostLayouts: [:], hostsJSON: "[]", linksJSON: "{}", titlebarHeight: 0, titlebarLeftInset: 0, build: 9999)
        print(String(decoding: try JSONSerialization.data(withJSONObject: ["bootstrap": script]), as: UTF8.self))
        fflush(stdout)
        continue
    }
    guard line == "snap" else { continue }
    var out: [String: Any] = [:]
    do {
        let snap = try await client.snapshot()
        let effects = center.update(host: host, snapshot: snap, visible: [], settings: AgentNotificationSettings(), now: Date())
        let agents: [AttentionAgent]? = snap.agents
        out["agents"] = agents.map { list in list.map { ["run": $0.run, "state": $0.state] } } ?? NSNull()
        out["menu"] = snap.waiting.map { q -> [String: Any] in
            let entry = AttentionEntry(host: host, hostName: "dev", question: q)
            return ["id": entry.id, "run": q.run, "question": q.question, "questionID": q.questionID ?? NSNull()]
        }
        out["effects"] = effects.map { effect -> [String: Any] in
            switch effect {
            case .post(let n): return ["post": n.kind.rawValue, "title": n.title]
            case .withdraw(let ids): return ["withdraw": ids]
            }
        }
    } catch { out["error"] = String(describing: error) }
    print(String(decoding: try JSONSerialization.data(withJSONObject: out), as: UTF8.self))
    fflush(stdout)
}
`);
function startProbe(port, token) {
  const child = spawn(probe, [String(port), token], { stdio: ['pipe', 'pipe', 'inherit'] });
  const lines = readline.createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  return {
    async ask(cmd) { child.stdin.write(cmd + '\n'); const { value } = await lines.next(); return JSON.parse(value); },
    snap() { return this.ask('snap'); },
    close() { child.kill(); },
  };
}

// ---------- a private loomd with one fake Claude that waits on "go" ----------
const daemons = [];
async function startLoomd(binary, name) {
  const base = path.join(work, name);
  const HOME = path.join(base, 'home'), BIN = path.join(base, 'bin');
  for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.resolve(base, d), { recursive: true, mode: 0o700 });
  const env = {};
  for (const [k, v] of Object.entries(process.env)) {
    if (/^(LOOM_|ORCA_|VSCODE_|TMUX|TERM_PROGRAM|CLAUDE_CONFIG_DIR|CODEX_HOME)/.test(k) || /_proxy$|_PROXY$/.test(k)) continue;
    env[k] = v;
  }
  Object.assign(env, { HOME, PATH: safePath(BIN), XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
    XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run') });
  trackTestEnv(env);
  daemons.push({ binary, env });
  fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(binary, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do [ "$1" = "--session-id" ] && sid="$2"; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read go
hook "{\\"hook_event_name\\":\\"PermissionRequest\\",\\"session_id\\":\\"$sid\\",\\"tool_name\\":\\"Bash\\",\\"tool_input\\":{\\"command\\":\\"make test\\"}}"
while :; do sleep 1; done
`), { mode: 0o755 });
  fs.writeFileSync(path.join(base, 'config/loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }] }), { mode: 0o600 });
  const proj = path.join(HOME, 'proj');
  fs.mkdirSync(proj);
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });
  const run = (...a) => spawnSync(binary, a, { env, encoding: 'utf8', timeout: 30000 });
  const port = await freePort();
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error(`${name} serve --daemon: ${r.stdout}${r.stderr}`);
  const token = run('token').stdout.trim();
  const api = async (method, p, body) => {
    const res = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${name} ${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'skew', [proj]);
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: 'root:' + proj, cols: 100, rows: 30 });
  const shell = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: ['/bin/sh'], cols: 100, rows: 30, title: 'shell', context: 'root:' + proj });
  return { port, token, api, agent, shell };
}
const mocks = [];
let chrome = null;
let failed = false;
try {
  console.log('L. 新页面 + A2 壳：merge:true 增量经 A2 的 HostLayoutWriter');
  const home = path.join(work, 'mock-home');
  fs.mkdirSync(home);
  const roots = seed(home);
  const startMock = () => new Promise((resolve, reject) => {
    const m = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
    mocks.push(m);
    m.stdout.on('data', (d) => { const x = d.toString().match(/LOOM_MOCK (.*)/); if (x) resolve(JSON.parse(x[1])); });
    m.on('exit', (c) => reject(new Error('mock exited ' + c)));
  });
  const originA = await startMock();
  const mockApi = async (p, body, method = 'POST') => {
    const r = await fetch(`http://127.0.0.1:${originA.port}${p}`, { method, headers: { Authorization: 'Bearer ' + originA.token, 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    if (!r.ok) throw new Error(`mock ${method} ${p}: ${r.status} ${await r.text()}`);
    return r.json();
  };
  const created = await createProjectFixture(mockApi, 'skew', [roots.api]);
  const originB = await startMock(); // reads the workspace file after the workspace exists
  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  const ev = (js) => page.evaluate(js);
  let script = null;
  // The A2 shell injects its bootstrap into the main frame before page scripts.
  // WKWebView has <html> at document start, Chromium does not yet: the
  // bootstrap's classList call is replayed once the element exists.
  const boot = async (info, bootstrap) => {
    if (script) await page.send('Page.removeScriptToEvaluateOnNewDocument', { identifier: script });
    ({ identifier: script } = await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) {
      window.__posts = [];
      window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(JSON.parse(JSON.stringify(m))) } } };
      ((document) => { ${bootstrap} })({ documentElement: { classList: { add: (c) => document.addEventListener('readystatechange', () => document.documentElement.classList.add(c), { once: true }) } } });
    }` }));
    await page.send('Page.navigate', { url: `http://127.0.0.1:${info.port}/?t=${encodeURIComponent(info.token)}` });
    await until(() => ev(`document.documentElement.dataset.ready === '1'`), '页面就绪', 30000);
  };
  const first = runA2Shell([]);
  ok(first.failures === 0 && first.bootstrap.includes('"ws-alpha"') && first.bootstrap.includes('layout.patch'), 'A2 壳从它的布局文件写出 bootstrap（带 layout.patch，含 ws-alpha/ws-beta）');
  await boot(originA, first.bootstrap);
  // The current contract scopes layout records by the shell's stable host id
  // (loom.ws.<hostID>.<wsId>); the A2 shell's singular hostLayout hydrates
  // into that host's records.
  const wsLayoutKey = (id) => `'loom.ws.' + window.loomNative.hostID + ${JSON.stringify('.' + id)}`;
  ok(await ev(`localStorage.getItem(${wsLayoutKey('ws-alpha')}) !== null && localStorage.getItem(${wsLayoutKey('ws-beta')}) !== null`), '新页面按 A2 壳的 host 域读进两个工作区布局');
  const currentWs = () => ev(`(async () => (await import('/js/state.js')).app.wsId)()`);
  const wsId = await until(currentWs, '页面打开一个工作区');
  ok(wsId === created.id, `页面打开 mock 的工作区 ${wsId}（不在 A2 的布局文件里）`);
  const sidebarHidden = () => ev(`document.querySelector('#sidebar').classList.contains('collapsed')`);
  const hidden0 = await sidebarHidden();
  const savesSoFar = () => ev(`window.__posts.filter((m) => m.type === 'layoutSave').map((m) => ({ merge: m.merge, snapshot: m.snapshot }))`);
  let sent = 0;
  // One ⌃⇧B; the saves it posts go to the A2 shell at once, and a rejected or
  // failed write reaches the page the way A2's LoomWindow reports it.
  async function toggle(i) {
    await ev(`document.activeElement?.blur?.(); 0`);
    for (const type of ['rawKeyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, key: 'B', code: 'KeyB', windowsVirtualKeyCode: 66, nativeVirtualKeyCode: 66, modifiers: 2 | 8 });
    await until(async () => (await sidebarHidden()) === (i % 2 === 1 ? !hidden0 : hidden0), `第 ${i} 次 ⌃⇧B 切换侧栏`);
    const all = await until(async () => { const a = await savesSoFar(); return a.length > sent && a; }, `第 ${i} 次切换后的 layoutSave`);
    const batch = all.slice(sent);
    sent = all.length;
    const r = runA2Shell(batch);
    if (r.failures) await ev(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'layoutError'}})); 0`);
    return { batch, ...r, names: batch.map((m) => Object.keys(m.snapshot.workspaces)) };
  }
  // What A2's file holds now: this page's latest layout, and the workspaces A2
  // stored before, untouched.
  async function checkStored(when) {
    const stored = JSON.parse(fs.readFileSync(layoutFile, 'utf8'));
    const hidden = await sidebarHidden();
    ok(stored.workspaces[wsId]?.ui?.sidebarHidden === hidden, `${when}：A2 文件里 ${wsId} 是最后一次的侧栏状态（${hidden ? '收起' : '显示'}）`);
    for (const ws of ['ws-alpha', 'ws-beta']) {
      const { contexts, ctx, sizes, collapsed, editorTabs } = stored.workspaces[ws]?.ui || {};
      const was = a2Layout.workspaces[ws].ui;
      ok(canonical({ contexts, ctx, sizes, collapsed, editorTabs }) === canonical({ contexts: was.contexts, ctx: was.ctx, sizes: was.sizes, collapsed: was.collapsed, editorTabs: was.editorTabs }),
        `${when}：A2 文件里 ${ws} 的标签、分屏、尺寸、编辑器标签都还在`);
    }
  }
  const isSeed = (names) => names.length >= 3 && names.includes(wsId) && names.includes('ws-alpha') && names.includes('ws-beta');
  const t1 = await toggle(1), t2 = await toggle(2);
  const saves = [...t1.batch, ...t2.batch], names = [...t1.names, ...t2.names];
  ok(t1.failures === 0 && t2.failures === 0 && t2.barrier === true, 'A2 的 HostLayoutWriter 接受种子和增量');
  ok(saves.every((m) => m.merge === true), `每次 layoutSave 都带 merge:true（${saves.length} 次）`);
  ok(isSeed(names[0]) && t2.names.length > 0 && names.slice(1).every((n) => canonical(n) === canonical([wsId])), `第一次是种子（${names[0].join('、')}），之后只带当前工作区`);
  await checkStored('增量之后');
  // A write the A2 shell cannot make (its Layouts directory is read-only).
  const before = fs.readFileSync(layoutFile, 'utf8');
  fs.chmodSync(layouts, 0o500);
  let t3;
  try { t3 = await toggle(3); } finally { fs.chmodSync(layouts, 0o700); }
  ok(t3.names.every((n) => canonical(n) === canonical([wsId])), '第 3 次只发增量');
  ok(t3.failures > 0 && t3.barrier === false, `A2 写盘失败并报告（${t3.failures} 次）`);
  ok(fs.readFileSync(layoutFile, 'utf8') === before && canonical(fs.readdirSync(layouts)) === canonical([HOST + '.json']), '失败的写入没有改动原文件，也没有留下临时文件');
  const t4 = await toggle(4);
  ok(t4.batch.every((m) => m.merge === true) && isSeed(t4.names[0]), `layoutError 之后下一次保存重新带全部工作区（${t4.names[0].join('、')}）`);
  ok(t4.failures === 0 && t4.barrier === true, 'A2 接受重发的种子');
  await checkStored('重发之后');
  const folded = runA2Shell([]);
  const finalHidden = await sidebarHidden();
  await boot(originB, folded.bootstrap);
  ok(await until(currentWs, '页面打开一个工作区') === wsId, '换端口后（新 origin，空 localStorage）回到同一个工作区');
  ok(await sidebarHidden() === finalHidden, '换端口后侧栏状态来自 A2 壳的副本');
  ok(await ev(`JSON.parse(localStorage.getItem(${wsLayoutKey('ws-alpha')}) || 'null')?.ctx`) === a2Layout.workspaces['ws-alpha'].ui.ctx, '换端口后其他工作区的布局也在（A2 壳的 host 域）');
  ok(errors.length === 0, '无页面异常' + (errors.length ? '：' + errors.join('; ') : ''));

  console.log('A. 新壳 + A2 Argo：/api/attention 没有 agents');
  const current = loomdBinary(argv, path.join(work, 'bin-current'));
  const old = releasedLoomd(A2, work);
  const results = {};
  for (const [name, binary] of [['a2', old], ['current', current]]) {
    const d = await startLoomd(binary, 'Argo-' + name);
    const p = startProbe(d.port, d.token);
    try {
      await until(async () => {
        const cards = await d.api('GET', '/api/agents');
        return cards.some((c) => c.run === d.agent.agent.run && c.state !== 'waiting');
      }, `${name}：Agent 已登记`, 20000);
      // That loomd's own page, in this shell (its bootstrap and capabilities).
      await boot(d, (await p.ask('boot')).bootstrap);
      await until(() => ev(`__loom.app.agents.has(${JSON.stringify(d.agent.agent.run)})`), `${name}：页面看到 Agent`);
      // The user looks at another terminal: the Agent's pane is off screen, so
      // neither the page nor the shell treats the question as seen.
      const tab = `document.querySelector('.tabs .tab[data-tab="tab-${d.shell.id}"]')`;
      await until(() => ev(`!!${tab}`), `${name}：shell 标签`);
      await ev(`${tab}.click()`);
      await until(() => ev(`${tab}.getAttribute('aria-selected') === 'true'`), `${name}：切到 shell 标签`);
      const before = await p.snap();
      await d.api('POST', `/api/terminals/${d.agent.id}/input`, { data: 'go\r' });
      await until(async () => (await d.api('GET', '/api/attention')).waiting.length === 1, `${name}：attention 里出现一个提问`, 20000);
      await sleep(1500); // the page's agents feed has delivered the question
      const pageNotify = await ev(`window.__posts.filter((m) => m.type === 'notify').map((m) => m.title)`);
      results[name] = { before, after: await p.snap(), pageNotify };
      console.log(`    ${name}：${JSON.stringify(results[name].after)}`);
    } finally { p.close(); }
  }
  const { a2, current: now } = results;
  ok(!a2.before.error && !a2.after.error, 'A2 的 /api/attention 能被新壳解码');
  ok(a2.before.agents === null && a2.after.agents === null, 'A2 的快照没有 agents 字段');
  ok(a2.before.effects.length === 0 && a2.after.effects.length === 0, '新壳对 A2 主机不发 Agent 通知');
  ok(a2.pageNotify.length === 1 && a2.pageNotify[0].includes('在等你回答'), `A2 页面自己发一条「在等你回答」（${JSON.stringify(a2.pageNotify)}）：用户收到且只收到一条`);
  ok(a2.after.menu.length === 1 && a2.after.menu[0].question.includes('make test') && a2.after.menu[0].questionID, '菜单栏照样列出 A2 主机的提问（带 questionID，可回复）');
  ok(Array.isArray(now.after.agents) && now.after.effects.some((e) => e.post === 'waiting'), `同一个探针对本版本 Argo 发出「等你回答」通知（${JSON.stringify(now.after.effects)}）`);
  ok(now.after.menu.length === 1, '本版本 Argo 的菜单栏同样一个提问');
  ok(now.pageNotify.length === 0, '本版本页面不再自己发 Agent 通知（壳是唯一来源）');
  ok(errors.length === 0, '无页面异常' + (errors.length ? '：' + errors.join('; ') : ''));
  console.log('通过');
} catch (e) {
  failed = true;
  console.error(e.message);
} finally {
  await chrome?.close?.();
  for (const m of mocks) m.kill();
  for (const { binary, env } of daemons) {
    spawnSync(binary, ['stop'], { env, timeout: 15000 });
    await stopOwned(recordOwned(env), env);
  }
}
if (failed) process.exit(1);
