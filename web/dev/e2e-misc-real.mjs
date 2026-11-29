#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
// The v1.10 web "misc" features against a real loomd + ptyd (not the mock):
// the ptyd stream protocol (ack, since/resume
// after a dropped socket, no replay when switching workspaces and back), and
// the agent state model driven by real `loomd hook` traffic (working →
// waiting → done/unread → seen → reset). Private HOME, random ports
// (gateway on 127.0.0.1:0). Exits 1 on any failed check.
//
//   node web/dev/e2e-misc-real.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import net from 'node:net';
import tls from 'node:tls';
import http from 'node:http';
import { launchChrome, connectPage, connectNewPage, freePort } from './cdp.mjs';
import { fakeCLI, loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = shotsDir(argv, '/tmp/loom-misc-real');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-misc-real-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN) });
let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
// fakeclaude calls the selected binary by absolute path (fakeCLI); PATH's
// `loomd` also names it, so nothing here falls through to a user install.
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// A Claude stand-in: each line typed into it sends the next hook through `loomd hook`.
fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read l
hook "{\\"hook_event_name\\":\\"UserPromptSubmit\\",\\"session_id\\":\\"$sid\\",\\"prompt\\":\\"hi\\"}"
echo "FAKE-WORKING"; read l
hook "{\\"hook_event_name\\":\\"PermissionRequest\\",\\"session_id\\":\\"$sid\\",\\"tool_name\\":\\"Bash\\",\\"tool_input\\":{\\"command\\":\\"rm -rf build\\"}}"
echo "FAKE-ASKING"; read l
hook "{\\"hook_event_name\\":\\"Stop\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-DONE"; read l
`), { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, // never the real 6779
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
const proj2 = path.join(HOME, 'proj2');
const other = path.join(HOME, 'other-context');
for (const p of [proj, proj2, other]) { fs.mkdirSync(p, { recursive: true }); spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: p, env }); }

let chrome = null;
let failed = null;
let extension = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };

  const ws = await createProjectFixture((p,b,m)=>api(m,p,b), 'misc', [proj, other]);
  const ws2 = await createProjectFixture((p,b,m)=>api(m,p,b), 'other', [proj2]);
  // The sidebar tree shows repository/context rows only for explicitly focused
  // directories (contexts.js focusPaths), so focus both roots before asserting
  // on context-row change markers.
  await api('PUT', `/api/workspaces/${ws.id}`, { focus: [proj, other] });
  await api('PUT', `/api/workspaces/${ws2.id}`, { focus: [proj2] });
  const CTX = 'root:' + proj;
  const bash = ['/bin/bash', '--norc', '--noprofile'];
  const T = {
    out: await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: bash, cols: 120, rows: 30, title: 'out', context: CTX }),
    shell: await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: bash, cols: 120, rows: 30, title: 'shell', context: CTX }),
    other: await api('POST', '/api/terminals', { ws: ws.id, cwd: other, command: bash, cols: 120, rows: 30, title: 'other', context: 'root:' + other }),
  };
  T.blocks = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, cols: 120, rows: 30, title: 'blocks', context: CTX }); // login shell: shell integration on
  T.agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: CTX, cols: 120, rows: 30 });
  const runID = T.agent.agent.run;
  const input = (t, data) => api('POST', `/api/terminals/${t.id}/input`, { data });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.__posts = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } }; }` });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  async function until(js, msg, timeout = 10000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(50);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const shot = async (name) => { const s = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(SHOTS, `${name}.png`), Buffer.from(s.data, 'base64')); };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) { await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`); }
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && document.querySelectorAll('.tabs .tab').length === 4`, '4 个终端标签', 20000);
  await ev(`__loom.bus.emit('toggle-code', false)`);

  const pane = (t) => `__loom.term.paneOf(${JSON.stringify(t.id)})`;
  const tabSel = (t) => `document.querySelector('.tabs .tab[data-tab="tab-${t.id}"]')`;
  const activate = async (t) => { await ev(`${tabSel(t)}.click()`); await until(`__loom.app.ui.contexts[${JSON.stringify(CTX)}].active === 'tab-${t.id}' && ${pane(t)}.opened`, '切到标签 ' + (t.title || t.id)); };
  const bufferText = (t) => ev(`(() => { const b = ${pane(t)}.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`);
  const stats = (t) => ev(`({ ...${pane(t)}.flow.stats, offset: ${pane(t)}.flow.offset })`);

  // ---------- terminal flow ----------
  console.log('终端流：ack、断线 since 续传、切工作区不重放');
  await activate(T.out);
  ok(await ev(`${pane(T.out)}.sock.ws.url.includes('flow=1')`), 'attach 用 ?flow=1');
  await input(T.out, 'seq -f "row %06g" 1 20000; echo END-ONE\r');
  await until(`(() => { const b = ${pane(T.out)}.term.buffer.active; for (let i = b.length - 1; i >= Math.max(0, b.length - 40); i--) if (b.getLine(i).translateToString(true).startsWith('END-ONE')) return true; return false; })()`, '第一批输出写完', 20000);
  const s1 = await stats(T.out);
  ok(s1.acks > 0 && s1.ackedBytes >= 5000, `页面按处理进度发 ack（${s1.acks} 次，${s1.ackedBytes} 字节）`);
  ok(s1.offset > 200000, `流偏移随输出前进（${s1.offset}）`);
  // drop the socket like a network blip: the reattach carries since=offset and resumes
  await ev(`window.__oldWs = ${pane(T.out)}.sock.ws; ${pane(T.out)}.sock.ws.close()`);
  await until(`${pane(T.out)}.sock.ws !== window.__oldWs && ${pane(T.out)}.sock.open`, '断线后重连', 15000);
  ok(await ev(`${pane(T.out)}.sock.ws.url.includes('since=')`), '重连带 since=');
  await input(T.out, 'echo AFTER-$((40+2))\r');
  await until(`(() => { const b = ${pane(T.out)}.term.buffer.active; for (let i = b.length - 1; i >= Math.max(0, b.length - 20); i--) if (b.getLine(i).translateToString(true) === 'AFTER-42') return true; return false; })()`, '重连后的新输出', 15000);
  const s2 = await stats(T.out);
  ok(s2.resumes >= 1 && s2.resets === s1.resets && s2.replays === s1.replays, `服务端续传：不重置、不重放（resume ${s2.resumes}，reset ${s1.resets}→${s2.resets}，replay ${s1.replays}→${s2.replays}）`);
  const text = await bufferText(T.out);
  ok(text.split('\n').filter((l) => l === 'row 020000').length === 1 && text.split('\n').filter((l) => l === 'AFTER-42').length === 1, '没有重复的行');
  // workspace switch and back: the xterm and socket survive (LRU), nothing replays
  await ev(`window.__term = ${pane(T.out)}.term; window.__sock = ${pane(T.out)}.sock`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws2.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)}`, '切到另一个工作区');
  await input(T.out, 'echo HIDDEN-$((1+1))\r');
  await sleep(500);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && !!${pane(T.out)}`, '切回工作区');
  ok(await ev(`${pane(T.out)}.term === window.__term && ${pane(T.out)}.sock === window.__sock`), '切回后 xterm 和 socket 还是原来的（没有 dispose）');
  await activate(T.out);
  await until(`(() => { const b = ${pane(T.out)}.term.buffer.active; for (let i = b.length - 1; i >= Math.max(0, b.length - 20); i--) if (b.getLine(i).translateToString(true) === 'HIDDEN-2') return true; return false; })()`, '隐藏期间的输出已在 xterm 里');
  const s3 = await stats(T.out);
  ok(s3.resets === s2.resets && s3.replays === s2.replays && s3.snapshots === s2.snapshots, '切工作区来回不重放、不重新 snapshot');
  await shot('flow');

  // ---------- command blocks (v1.22) on the flow protocol ----------
  console.log('命令块：OSC 133 标记随 flow 写入 xterm，失败命令有退出码');
  const shBlk = T.blocks;
  await activate(shBlk);
  await sleep(800);
  await input(shBlk, 'true\r');
  await sleep(300);
  await input(shBlk, 'false\r');
  const blk = `__loom.term.paneOf(${JSON.stringify(shBlk.id)}).blocks`;
  const got = await until(`(() => { const r = [...${blk}.recs.values()]; const bad = r.find((x) => x.b.command === 'false'); return bad && bad.b.state === 'done' && bad.b.exit === 1 && r.some((x) => x.b.command === 'true' && x.b.exit === 0) && JSON.stringify(r.map((x) => [x.b.command, x.b.exit, Object.keys(x.marks).sort().join('+')])); })()`, '两条命令的块', 15000);
  ok(true, '命令块：' + got);
  ok(await ev(`[...${blk}.recs.values()].filter((x) => x.b.command === 'false' || x.b.command === 'true').every((x) => x.marks.start && x.marks.start.marker.line >= 0)`), '每个块在 xterm 里都有起点标记（随 flow 写入的位置）');
  // FT60-07 on real shell blocks: a failed-command jump lands on `false`; the
  // next press has nothing above and says so; the output end is a real mark.
  await input(shBlk, 'echo after\r');
  await until(`[...${blk}.recs.values()].some((x) => x.b.command === 'echo after' && x.b.state === 'done')`, '第三条命令的块', 15000);
  ok(await ev(`window.loom.command('prevFailedCommand') && ${blk}.recs.get(${blk}.sel).b.command === 'false'`), '「上一条失败的命令」跳过成功的命令，停在 false');
  await ev(`window.loom.command('prevFailedCommand')`);
  ok(await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('上面没有失败的命令')) && ${blk}.live.textContent === '上面没有失败的命令'`, '到头的提示', 5000), '到头再按：toast 与读屏都说「上面没有失败的命令」');
  ok(await ev(`window.loom.command('commandOutputEnd') && ${blk}.recs.get(${blk}.sel).marks.end.marker.line >= 0`), '「跳到命令输出的末尾」用的是 false 块真实的 end 标记');
  // a dropped socket resumes; the blocks stay placed, none duplicated
  await ev(`window.__oldWs2 = __loom.term.paneOf(${JSON.stringify(shBlk.id)}).sock.ws; window.__oldWs2.close()`);
  await until(`__loom.term.paneOf(${JSON.stringify(shBlk.id)}).sock.ws !== window.__oldWs2 && __loom.term.paneOf(${JSON.stringify(shBlk.id)}).sock.open`, '命令块终端重连', 15000);
  await sleep(500);
  ok(await ev(`[...${blk}.recs.values()].filter((x) => x.b.command === 'false').length === 1 && [...${blk}.recs.values()].find((x) => x.b.command === 'false').marks.start.marker.line >= 0`), '断线续传后块仍在原位，没有重复');

  // ---------- agent states ----------
  console.log('Agent 状态：working → waiting → done(未读) → seen → reset');
  const card = `__loom.app.agents.get(${JSON.stringify(runID)})`;
  // Sidebar Agent rows are keyed by terminal id (`agent:<terminalId>`), not run id.
  const row = `document.querySelector('.t-row[data-id="agent:${T.agent.id}"]')`;
  await until(`(() => { const b = ${pane(T.agent)}?.term?.buffer.active; if (!b) return false; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes('FAKE-READY')) return true; return false; })()`, 'Agent 就绪', 20000);
  await activate(T.shell); // not looking at the agent
  await input(T.agent, 'go\r');
  await until(`${card}?.state === 'working'`, '页面显示 working', 15000);
  await input(T.agent, 'next\r');
  await until(`${card}?.state === 'waiting'`, '页面显示 waiting', 15000);
  // The Agent row reports its state in aria-label; `.needs-you` counts live on
  // Project/Workspace rows (sidebar.js activityBadge/projectBadge vs agentRowEl).
  await until(`${row}?.getAttribute('aria-label').includes('等你回答')`, '侧栏 Agent 行显示「等你回答」');
  ok(await ev(`${card}.status === 'active' && ${card}.stateText === '等你回答' && ${card}.attention === 5`), '权限请求：原始 active，卡片 waiting / 等你回答 / attention=5');
  await until(`${tabSel(T.agent)}?.getAttribute('aria-label').includes('等你回答')`, '终端标签显示「等你回答」');
  await until(`window.__posts.filter(m => m.type === 'badge').at(-1)?.count === 1`, 'Dock 角标计入权限请求');
  ok(await ev(`__loom.agents.summary().waiting === 1 && __loom.agents.summary().running === 0 && __loom.agents.waitingByWs(${JSON.stringify(ws.id)}) === 1 && __loom.sidebar.currentTree(__loom.app.ws, { focus: false }).main.find(x => x.key === ${JSON.stringify(CTX)}).need && document.querySelector('[data-id="ws:${ws.id}"] .needs-you').textContent === '1 等你回答'`), '侧栏、标签、工作区计数、Dock 角标一致计为 1 个「等你回答」');
  await shot('waiting');
  await input(T.agent, 'next\r');
  await until(`${card}?.state === 'done'`, '页面显示 done', 15000);
  await until(`window.__posts.filter(m => m.type === 'badge').at(-1)?.count === 0`, '完成后清除 Dock 等待角标');
  await until(`${card}?.unread === true && ${row}?.classList.contains('unread')`, '完成且未看：侧栏行加粗');
  ok(true, 'Stop → done，未读加粗');
  await activate(T.agent);
  await ev(`${pane(T.agent)}.focus()`);
  const seen = async () => (await api('GET', `/api/agents?ws=${ws.id}`)).find((a) => a.run === runID);
  for (let i = 0; i < 100 && (await seen())?.unread; i++) await sleep(100);
  ok((await seen())?.unread === false, '聚焦 Agent 终端后 POST /seen，Argo 侧已读');
  await until(`${card}?.unread === false && !${row}?.classList.contains('unread')`, '页面清除未读');
  await api('POST', `/api/agents/${runID}/reset`);
  await until(`${card} && ${card}.state === 'done' && !${card}.interrupted`, 'reset 后为 done');
  ok(true, '「重置状态」后状态为 done');

  // OR-14: the event emitted by 「跟随」 must not switch contexts, open a
  // hidden code panel, create an iframe or move keyboard focus.
  console.log('OR-14：跨上下文跟随不抢焦点');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(T.other.id)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + other)} && document.activeElement?.closest('.pane')?.dataset.term === ${JSON.stringify(T.other.id)}`, '用户在另一个上下文的终端输入');
  // Editor visibility is per context now: close this context's editor
  // explicitly so the follow assertion below still means "a user-closed
  // editor must not be reopened".
  await ev(`(() => { const b = document.querySelector('.tabbar .tools [aria-label="VS Code"]'); if (b && b.getAttribute('aria-pressed') === 'true') b.click(); })()`);
  await until(`__loom.app.ui.codeHidden === true`, '跟随前当前上下文的编辑器已关闭');
  await ev(`window.__focusBeforeFollow = document.activeElement; window.__framesBeforeFollow = JSON.stringify(__loom.code.frameKeys())`);
  const followPath = path.join(proj, 'changed.go');
  fs.writeFileSync(followPath, 'package changed\n');
  const followEvent = () => ev(`import('/js/util.js').then(({bus}) => bus.emit('code-open', {ctx:${JSON.stringify(CTX)}, path:${JSON.stringify(followPath)}, preview:true}))`);
  const unchanged = () => ev(`__loom.app.ui.ctx === ${JSON.stringify('root:' + other)} && document.activeElement === window.__focusBeforeFollow && __loom.app.ui.codeHidden && JSON.stringify(__loom.code.frameKeys()) === window.__framesBeforeFollow`);
  await followEvent();
  ok(await unchanged(), 'VS Code 未打开时，跟随保留上下文、焦点、面板和 iframe');
  // v2 设计：左侧导航不再绘制文件改动计数/未读点/「有新改动」提醒
  // （web/js/review.js 只保留上下文菜单里的审阅入口）。

  // A bridge window for the Agent's context is online, but the user has the
  // editor closed. Since edb412c passive follow is routed only through the
  // visible matching editor source (web/js/main.js openInCode passive branch),
  // so the follow must not deliver to that hidden-context window and must not
  // open/focus anything. No openvscode-server or real CLI is launched.
  const frameToken = 'misc-e2e-frame';
  const vscodeWindow = await api('GET', `/api/vscode/url?ws=${ws.id}&context=${encodeURIComponent(CTX)}&roots=${encodeURIComponent(proj)}&frame=${frameToken}`);
  await ev(`import('/js/vsbridge.js').then(m => m.expectWindow(${JSON.stringify(CTX)}, ${JSON.stringify(frameToken)}, ${JSON.stringify(vscodeWindow.scope)}, [${JSON.stringify(proj)}]))`);
  extension = net.createConnection(path.join(env.XDG_STATE_HOME, 'loom', 'vscode', 'bridge.sock'));
  await new Promise((resolve, reject) => { extension.once('connect', resolve); extension.once('error', reject); });
  const opens = [];
  let buffered = '';
  extension.on('data', (b) => {
    buffered += b.toString();
    let i;
    while ((i = buffered.indexOf('\n')) >= 0) {
      const m = JSON.parse(buffered.slice(0, i)); buffered = buffered.slice(i + 1);
      if (m.type === 'open') opens.push(m);
      extension.write(JSON.stringify({ id: m.id, result: { ok: true } }) + '\n');
    }
  });
  extension.write(JSON.stringify({ type: 'hello', workspaceFile: vscodeWindow.scope, folders: [proj] }) + '\n');
  await until(`import('/js/vsbridge.js').then(m => m.windowOnline(${JSON.stringify(CTX)}))`, 'Agent 上下文的桥接窗口在线');
  await followEvent();
  await sleep(500);
  ok(opens.length === 0 && await unchanged(), '用户关闭编辑器时，跨上下文跟随不向隐藏上下文窗口投递，也不切换上下文、不抢焦点');
  await ev(`__loom.switchContext(${JSON.stringify(CTX)})`);
  // U132/D40: one dev-machine proxy setting for downloads and browser egress.
  console.log('U132：网络代理设置');
  const cfgPath = path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json');
  const beforeCfg = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
  const proxyServer = http.createServer((req, res) => {
    if (req.method === 'CONNECT') { res.writeHead(405); res.end(); return; }
    res.writeHead(200, { 'Content-Length': '0' });
    res.end();
  });
  await new Promise((resolve) => proxyServer.listen(0, '127.0.0.1', resolve));
  const proxyURL = `http://127.0.0.1:${proxyServer.address().port}`;
  const panel = "document.querySelector('.settings-panel:not([hidden])')";
  const openNetwork = async () => {
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-page')`, '设置页');
    await ev(`document.querySelector('.settings-tab[data-cat="network"]').click()`);
    await until(`${panel}?.querySelector('input[aria-label="代理地址"]')`, '网络设置已加载');
  };
  await openNetwork();
  const lblWidth = await ev(`${panel}.querySelector('input[aria-label="代理地址"]').closest('.set-row').querySelector('.lbl').getBoundingClientRect().width`);
  ok(lblWidth > 160, `代理地址的说明列有正常宽度（${Math.round(lblWidth)}px）`);
  const setValue = async (label, value) => until(`(() => { const el = ${panel}?.querySelector('input[aria-label="' + ${JSON.stringify(label)} + '"]'); if (!el) return false; el.value = ${JSON.stringify(value)}; return true; })()`, '填写 ' + label);
  await ev(`${panel}.querySelector('input[type=radio][value=custom]').click()`);
  await setValue('代理地址', proxyURL);
  // FT158-01: the switch is only live for the custom proxy.
  ok(await ev(`!${panel}.querySelector('input[aria-label="新开的终端和 Agent 也用这个代理"]').disabled`), '自定义代理下可以打开「新开的终端和 Agent 也用这个代理」');
  await ev(`${panel}.querySelector('input[aria-label="新开的终端和 Agent 也用这个代理"]').click()`);
  // BG236-01: ticked, the page lists what goes direct.
  ok((await ev(`${panel}.querySelector('.net-direct')?.hidden === false && ${panel}.querySelector('.net-direct').textContent`) || '').startsWith('直连（不走这个代理）：localhost、127.0.0.1、::1'), '勾选后列出直连的主机');
  await setValue('测试连接的目标地址', 'http://checks.test/');
  // A settings re-render (here a client-only switch in another category,
  // flipped and flipped back; the async syncs after open take the same
  // page.render path) must keep the unsaved draft.
  const flip = `document.querySelector('.settings-page .switch[data-key="browserLinkSwap"]').click()`;
  await ev(flip);
  await ev(flip);
  ok(await ev(`${panel}?.querySelector('input[aria-label="代理地址"]')?.value === ${JSON.stringify(proxyURL)} && ${panel}.querySelector('input[type=radio][value=custom]').checked`),
    '设置页重新渲染后网络草稿仍在');
  await ev(`[...${panel}.querySelectorAll('button')].find((b) => b.textContent.trim() === '测试连接').click()`);
  await until(`${panel}.querySelector('.net-result')?.textContent.includes('连接成功')`, '测试连接成功', 15000);
  ok((await ev(`${panel}.querySelector('.net-result').textContent`)).includes('经代理'), '测试按钮显示经代理成功');
  await ev(`[...${panel}.querySelectorAll('button')].find((b) => b.textContent.trim() === '保存').click()`);
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('网络设置已保存'))`, '保存网络设置', 10000);
  const saved = await api('GET', '/api/network/proxy');
  ok(saved.mode === 'custom' && saved.proxy === proxyURL && saved.terminals === true, '保存后 GET 返回自定义代理和终端开关');
  const savedCfg = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
  ok(savedCfg.gateway?.listen === beforeCfg.gateway?.listen && savedCfg.profiles?.length === beforeCfg.profiles?.length && savedCfg.network?.mode === 'custom', '原子保存保留 gateway/profiles 并写入 network');
  await ev(`document.querySelector('.settings-back').click()`);
  await openNetwork();
  await until(`${panel}?.querySelector('input[aria-label="代理地址"]')?.value === ${JSON.stringify(proxyURL)}`, '重新打开设置后代理地址仍然在');
  ok(true, '重新打开设置后代理地址仍然在');
  await setValue('代理地址', 'http://127.0.0.1:1');
  await setValue('测试连接的目标地址', 'http://checks.test/');
  await ev(`[...${panel}.querySelectorAll('button')].find((b) => b.textContent.trim() === '测试连接').click()`);
  await until(`${panel}.querySelector('.net-result')?.textContent.includes('连接失败')`, '测试连接失败', 15000);
  ok(true, '代理不可达时测试按钮显示失败原因');
  // FT150-03: 单条命令内存上限 in 自动化 → Agent 自动化; loomd refuses
  // a typo and the saved value stays.
  await ev(`document.querySelector('.settings-tab[data-cat="automation"]').click()`);
  const limitEl = `${panel}?.querySelector('input[aria-label="单条命令内存上限"]')`;
  const setLimit = async (value) => {
    await until(`!!${limitEl} && !${limitEl}.disabled`, '内存上限输入框可用');
    await ev(`(() => { const el = ${limitEl}; el.value = VALUE; el.dispatchEvent(new Event('change', { bubbles: true })); return true; })()`.replace('VALUE', JSON.stringify(value)));
  };
  await setLimit('8G');
  await until(`${limitEl}?.value === '8G' && !${limitEl}.disabled`, '内存上限已保存');
  ok((await api('GET', '/api/automation/settings')).toolMemoryLimit === '8G', '内存上限写入 Argo');
  await setLimit('8');
  await until(`[...${panel}.querySelectorAll('[role=alert]')].some((a) => a.textContent.includes('至少 256M'))`, '过小的内存上限被拒绝');
  ok(await ev(`${limitEl}.value === '8G'`) && (await api('GET', '/api/automation/settings')).toolMemoryLimit === '8G', '被拒绝后仍显示并保留 8G');
  await ev(`document.querySelector('.settings-back').click()`);
  // The Mac owns the native load-error banner; the web spinner hint links here.
  await ev(`__loom.browser.newBrowserPane()`);
  await until(`!!document.querySelector('.bw-net-hint')`, '浏览器网络提示存在');
  await ev(`document.querySelector('.bw-net-hint').hidden = false`);
  await ev(`document.querySelector('.bw-net-hint button').click()`);
  await until(`document.querySelector('.settings-tab[data-cat="network"]')?.getAttribute('aria-selected') === 'true'`, '浏览器入口跳到网络设置', 8000);
  ok(true, '浏览器加载提示的「检查网络设置」跳到设置 › 网络');
  await ev(`document.querySelector('.settings-back')?.click()`);
  proxyServer.close();

  // UD-11 / G1: a stranger sending garbage to the gateway is banned, then
  // closed at accept; 设置 › 网络 › 网关 lists it inline and can unban it.
  const gw = await api('GET', '/api/gateway/refusals');
  ok(gw.enabled === true && /:\d+$/.test(gw.listen), `网关记录接口可用（监听 ${gw.listen}）`);
  const anonGet = await fetch(BASE + '/api/gateway/refusals');
  const anonPost = await fetch(BASE + '/api/gateway/unban', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{"address":"127.0.0.2"}' });
  ok(anonGet.status === 401 && anonPost.status === 401, `没有凭据读取/解封都被拒绝（${anonGet.status}/${anonPost.status}）`);
  const gwPort = Number(gw.listen.split(':').pop());
  const garbage = () => new Promise((resolve) => {
    const s = tls.connect({ host: '127.0.0.1', port: gwPort, localAddress: '127.0.0.2', rejectUnauthorized: false }, () => s.write('GET / HTTP/1.1\r\n\r\n'));
    s.on('data', () => {});
    s.on('error', () => {});
    s.on('close', resolve);
    s.setTimeout(5000, () => s.destroy());
  });
  for (let i = 0; i <= gw.failLimit; i++) await garbage();
  const gwSource = async () => (await api('GET', '/api/gateway/refusals')).sources.find((x) => x.address === '127.0.0.2');
  for (const t0 = Date.now(); !(await gwSource())?.banned;) {
    if (Date.now() - t0 > 10000) throw new Error('断言失败：127.0.0.2 没有被封禁：' + JSON.stringify(await gwSource()));
    await sleep(50);
  }
  ok(true, `连续 ${gw.failLimit + 1} 次坏请求头后 127.0.0.2 被封禁`);
  const closedIn = await new Promise((resolve) => {
    const t0 = Date.now();
    const s = net.connect({ host: '127.0.0.1', port: gwPort, localAddress: '127.0.0.2' });
    s.on('error', () => {});
    s.on('close', () => resolve(Date.now() - t0));
    setTimeout(() => { s.destroy(); resolve(-1); }, 5000);
  });
  ok(closedIn >= 0 && closedIn < 3000, `封禁后的连接在 accept 后立即被关闭，不等 TLS（${closedIn} ms）`);
  const toastsBefore = await ev(`document.querySelectorAll('.toasts .toast').length`);
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!!document.querySelector('.settings-page')`, '设置页');
  await ev(`document.querySelector('.settings-tab[data-cat="network"]').click()`);
  const gwRow = `${panel}?.querySelector('.gw-ref[data-address="127.0.0.2"]')`;
  await until(gwRow, '网关列表里有 127.0.0.2');
  const rowText = await ev(`${gwRow}.textContent`);
  ok(rowText.includes('已封禁') && rowText.includes('请求头格式错误') && rowText.includes('最后'), `来源行显示封禁、原因次数和最后时间：${rowText}`);
  ok((await ev(`${panel}.querySelector('.gw-group').textContent`)).includes('网关对内网开放，没有凭据的连接都会被拒绝'), '网关说明在设置页里');
  await ev(`${panel}.querySelector('.gw-group').scrollIntoView()`);
  await shot('gateway-refusals');
  await ev(`${gwRow}.querySelector('button').click()`);
  await until(`${panel}.querySelector('.gw-status')?.textContent.includes('已解除 127.0.0.2 的封禁') && ${gwRow}?.querySelector('.gw-ref-state')?.textContent === '未封禁'`, '解除封禁后行内显示未封禁');
  ok(!(await gwSource()).banned, '解除封禁后接口显示未封禁');
  ok(await ev(`document.querySelectorAll('.toasts .toast').length`) === toastsBefore && !(await ev(`!!document.querySelector('dialog[open], .modal:not([hidden])')`)), '解封结果在行内显示，没有 toast 或弹窗');
  const reopened = await new Promise((resolve) => {
    const s = tls.connect({ host: '127.0.0.1', port: gwPort, localAddress: '127.0.0.2', rejectUnauthorized: false }, () => { resolve(true); s.destroy(); });
    s.on('error', () => resolve(false));
    s.setTimeout(5000, () => { s.destroy(); resolve(false); });
  });
  ok(reopened, '解除封禁后 127.0.0.2 又能完成 TLS 握手');
  await ev(`document.querySelector('.settings-back')?.click()`);

  // BG3-02: two pages on the same workspace (Mac window + browser tab). One
  // `loomd ui` call runs on one page only: the one the user just used (real
  // keydown → presence report), not both.
  console.log('argo ui：两个页面只有一个执行（最近使用的那个）');
  const page2 = await connectNewPage(chrome.port);
  const ev2 = (js) => page2.evaluate(js);
  await page2.send('Page.enable');
  await page2.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.__posts = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } }; }` });
  await page2.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  for (const t0 = Date.now(); !(await ev2(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`).catch(() => false));) {
    if (Date.now() - t0 > 30000) throw new Error('等待超时：第二个页面就绪');
    await sleep(100);
  }
  const uiStatus = () => JSON.parse(run('ui', 'status', '--json').stdout);
  for (const t0 = Date.now(); uiStatus().pages.filter((p) => p.ws === ws.id).length < 2;) {
    if (Date.now() - t0 > 10000) throw new Error('等待超时：两个页面都订阅了 ui');
    await sleep(100);
  }
  await page2.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  await page2.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Shift', code: 'ShiftLeft', windowsVirtualKeyCode: 16 });
  await page2.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Shift', code: 'ShiftLeft', windowsVirtualKeyCode: 16 });
  for (const t0 = Date.now(); !uiStatus().pages.some((p) => p.present);) {
    if (Date.now() - t0 > 10000) throw new Error('等待超时：页面的 presence 报告到达 Argo');
    await sleep(100);
  }
  ok(true, '真实按键后页面的 presence 报告到达 Argo（ui status 的 present）');
  ok(await ev(`Array.isArray(window.__posts)`) && await ev2(`Array.isArray(window.__posts)`), '两个页面都走原生桥（记录 notify）');
  await ev(`window.__posts.length = 0`);
  await ev2(`window.__posts.length = 0`);
  const made = run('ui', 'terminal', 'new', '--cwd', proj, '--title', 'fanout-once');
  ok(made.status === 0, 'argo ui terminal new 成功：' + (made.stdout + made.stderr).trim());
  const shownIn = (e) => e(`[...document.querySelectorAll('.tabs .tab')].some((t) => t.textContent.includes('fanout-once'))`);
  for (const t0 = Date.now(); !(await shownIn(ev2));) {
    if (Date.now() - t0 > 8000) throw new Error('等待超时：新终端出现在最近使用的页面');
    await sleep(100);
  }
  ok(true, '新终端由最近使用的页面建立并显示');
  await sleep(1000); // the CLI returns on the first receipt; a second page would POST after it
  const n = (await api('GET', `/api/terminals?ws=${ws.id}`)).filter((t) => t.title === 'fanout-once').length;
  ok(n === 1, `只建了一个终端（${n} 个）`);
  const noted = run('ui', 'notify', '只弹一次');
  ok(noted.status === 0, 'argo ui notify 成功');
  await sleep(500);
  const posts = [await ev(`window.__posts.filter((m) => m.type === 'notify' && m.title === '只弹一次').length`), await ev2(`window.__posts.filter((m) => m.type === 'notify' && m.title === '只弹一次').length`)];
  ok(posts[0] === 0 && posts[1] === 1, `通知只在最近使用的页面弹一次（${posts.join(' / ')}）`);
  await page2.send('Page.close').catch(() => {});

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  extension?.destroy();
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo）通过');
