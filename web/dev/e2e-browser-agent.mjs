#!/usr/bin/env node
// Browser Agent features against a real loomd + ptyd in real Chromium
// (api.md 2026-11-02): the toolbar 选取元素 flow — native pick events, the
// element details uploaded through loomd and the reference put into the
// visible Agent's draft (never sent) — and Settings › 浏览器 › 为 Agent 自动注册
// 浏览器工具, checked against what a managed Claude launch actually receives.
// v1.42: `loomd browser` commands into cross-origin frames, drag, and an
// Agent download streamed back to the dev machine (then accepted by upload),
// with a second Chromium standing in for the Mac's WKWebView: the fake host
// runs the pages the way BrowserAutomation does (web/dev/browser-frames.mjs).
// The Mac host is a fake WebSocket client and the native bridge a recorder;
// the page overlay itself is native Mac code (not run here). Private HOME,
// random ports, fake CLI only (no model). Exits 1 on any failed check.
//
//   node web/dev/e2e-browser-agent.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { HistoryMemory } from './browser-history-model.mjs';
import { DemoRecording, redactURL } from './browser-demo-model.mjs';
import { demoPages, userFill, userClick, untilDemo } from './browser-demo-scenarios.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { openPage } from './browser-agent-page.mjs';
import { serveTwo, testPages } from './browser-fixtures.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/browser_agent-evidence');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-browser-agent-')));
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
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// A Claude stand-in: records its argv per launch and every line it is sent.
// Scripts dropped at $HOME/cmd-<run>-<n>.sh run inside the Agent's own
// process tree (each in the background, so a waiting ask-user does not block
// the next), the way the real Agent's Bash tool runs \`loomd browser\`
// (BG9-01: loomd only accepts LOOM_RUN_ID from inside that tree).
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
n=$(ls "$HOME"/argv-*.txt 2>/dev/null | wc -l)
for a in "$@"; do printf '%s\\n' "$a"; done > "$HOME/argv-$n.txt"
echo "FAKE-READY"
me=$$
( while kill -0 $me 2>/dev/null; do
    for c in "$HOME"/cmd-"$LOOM_RUN_ID"-*.sh; do
      [ -f "$c" ] || continue
      mv "$c" "$c.run"
      ( sh "$c.run" > "$c.tmp" 2>&1; echo "rc=$?" >> "$c.tmp"; mv "$c.tmp" "\${c%.sh}.out" ) &
    done
    sleep 0.05
  done ) &
while IFS= read -r l; do printf '%s\\n' "$l" >> "$HOME/received.txt"; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

let chrome = null;
let host = null;
let mac = null;
let fixtures = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const argvOf = (n) => fs.readFileSync(path.join(HOME, `argv-${n}.txt`), 'utf8').split('\n');
// The fake CLI is also probed with `agents --json`; only launches with a
// native session id are Agent launches, and their numbering is not stable.
const agentArgvNums = () => fs.readdirSync(HOME).map((f) => /^argv-(\d+)\.txt$/.exec(f)).filter(Boolean)
  .map((m) => parseInt(m[1], 10)).sort((a, b) => a - b).filter((n) => argvOf(n).includes('--session-id'));
const nextAgentArgv = async (before) => {
  for (let i = 0; i < 100; i++) {
    const nums = agentArgvNums();
    if (nums.length > before) return argvOf(nums[nums.length - 1]);
    await sleep(100);
  }
  throw new Error('Agent 启动参数没有出现');
};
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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'browser-agent', [proj]);
  const CTX = 'root:' + proj;

  // ---------- the fake Mac browser host: one user tab on a web page ----------
  console.log('本地浏览器（假宿主）：连接、ready、用户标签');
  host = new WebSocket(`ws://127.0.0.1:${port}/api/browser/host`, { headers: { Authorization: 'Bearer ' + token, Origin: BASE } });
  const inbox = [];
  let onCommand = null;
  let onHistoryRejected = null;
  // The server cancels a command whose caller gave up or whose wait ran out; an ask-user stops at once, like the Mac's gate.
  const cancelled = new Set();
  let lastAskId = null;
  host.onmessage = (e) => { const m = JSON.parse(e.data); if (m.type === 'command' && onCommand) onCommand(m); else if(m.type==='historyRejected'&&onHistoryRejected)onHistoryRejected(m);else { if (m.type === 'cancel') cancelled.add(m.id); inbox.push(m); } };
  await new Promise((resolve, reject) => { host.onopen = resolve; host.onerror = () => reject(new Error('host WS 连接失败')); });
  const next = async (type) => {
    for (let i = 0; i < 200; i++) { const at = inbox.findIndex((m) => m.type === type); if (at >= 0) return inbox.splice(at, 1)[0]; await sleep(25); }
    throw new Error('宿主没收到 ' + type);
  };
  const hello = await next('hello');
  const send = (m) => host.send(JSON.stringify({ ...m, epoch: hello.epoch }));
  send({ type: 'ready', protocol: 1, revision: hello.revision });
  send({ type: 'adopt', requestId: 'adopt-1', provisional: 'p-1', ws: ws.id, url: 'https://shop.example/checkout?coupon=1', user: true });
  const adopted = await next('adopted');
  const tab = adopted.tab.id;
  ok(/^t\d+$/.test(tab), `用户标签 ${tab} 已登记`);

  // ---------- Agent launch receives the session-scoped browser tools ----------
  console.log('受管 Claude 启动：会话级注册 argo_browser（设置默认开）');
  const agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: CTX, cols: 120, rows: 30 });
  for (let i = 0; i < 100 && !fs.existsSync(path.join(HOME, 'argv-0.txt')); i++) await sleep(100);
  const a0 = argvOf(0);
  const at = a0.indexOf('--mcp-config');
  ok(at >= 0 && a0[at + 2] === '--session-id', 'argv 带 --mcp-config，后面紧跟另一个选项');
  const cfg = JSON.parse(a0[at + 1]).mcpServers.argo_browser;
  ok(cfg.command === loomd && cfg.args.join(' ') === 'browser mcp' && cfg.env.LOOM_RUN_ID === agent.agent.run, `服务指向本 Argo 的 browser mcp，带 LOOM_RUN_ID=${agent.agent.run}`);
  const pcfg = JSON.parse(a0[at + 1]).mcpServers.argo_phone;
  ok(pcfg && pcfg.command === loomd && pcfg.args.join(' ') === 'phone mcp' && pcfg.env.LOOM_RUN_ID === agent.agent.run, `同一份会话级配置也注册了 phone mcp，带 LOOM_RUN_ID=${agent.agent.run}`);
  ok(!fs.existsSync(path.join(HOME, '.claude.json')) && !fs.existsSync(path.join(HOME, '.claude', 'settings.json')), '没有写用户的 Claude 配置');

  // Run a `loomd browser` command inside the Agent's own process tree (see
  // fakeclaude): the control gate only accepts LOOM_RUN_ID from there.
  const agentRun = agent.agent.run;
  let rcliSeq = 0;
  const shq = (s) => "'" + String(s).replace(/'/g, "'\\''") + "'";
  const rcli = async (...args) => {
    const stem = path.join(HOME, `cmd-${agentRun}-${++rcliSeq}`);
    fs.writeFileSync(stem + '.sh', [loomd, 'browser', '--workspace', ws.id, ...args].map(shq).join(' ') + '\n');
    for (;;) {
      if (fs.existsSync(stem + '.out')) {
        const text = fs.readFileSync(stem + '.out', 'utf8');
        const m = /\nrc=(\d+)\n$/.exec('\n' + text);
        return { code: Number(m?.[1] ?? -1), out: text.replace(/rc=\d+\n$/, '') };
      }
      await sleep(50);
    }
  };

  chrome = await launchChrome([], env);
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  // The native shell: records what the page posts (the Mac side is not run).
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `if (window === window.top) { window.__posts = []; window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } }; window.loom = { shell: Object.freeze({ build: 1, caps: ['browser.downloads', 'browser.reopen', 'browser.problems', 'browser.quote'] }) }; }` });
  // UN-L:browser_agent: no visible 「允许 Agent」/「停止 Agent」 is cut to 「允…」.
  const controlWhole = `[...document.querySelectorAll('.bw-pane .bw-control')].filter((b) => b.checkVisibility()).every((b) => b.scrollWidth <= b.clientWidth + 1)`;
  const controlTexts = `JSON.stringify([...document.querySelectorAll('.bw-pane .bw-control')].filter((b) => b.checkVisibility()).map((b) => [b.textContent, b.scrollWidth, b.clientWidth, Math.round(b.closest('.bw-bar').clientWidth)]))`;
  const size = (width) => page.send('Emulation.setDeviceMetricsOverride', { width, height: 820, deviceScaleFactor: 1, mobile: false });
  await size(1280);
  async function until(js, msg, timeout = 10000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(50);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const shot = async (name) => {
    await sleep(250);
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${name}.png`);
    fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
    console.log('  📷', file);
  };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && !!__loom.term.paneOf(${JSON.stringify(agent.id)})?.agent`, 'Agent 终端', 20000);
  // This fixture needs the wide browser toolbar; close the independent
  // right file/editor panel through its actual API before splitting.
  await ev(`import('/js/file-explorer.js').then(m => m.setRightPanel('none'))`);
  await until(`__loom.browser._debug.tabs.some((t) => t.id === ${JSON.stringify(tab)})`, '浏览器目录');

  // ---------- 选取元素 ----------
  console.log('选取元素：工具栏开关、原生事件、草稿引用');
  // 选取元素 lives in the wide toolbar: with the sidebar and the file panel
  // both open, the split beside the Agent is only 350 px, where toolbarPlan
  // folds it away. Fold the sidebar for this browser-focused run.
  if (!(await ev('__loom.app.ui.sidebarHidden'))) {
    await ev(`window.loom.command('toggleSidebar')`);
    await sleep(200);
  }
  // The browser split next to the Agent's terminal (as auto-open does for an Agent's tab).
  await ev(`(() => { const a = __loom.term.paneOf(${JSON.stringify(agent.id)}); __loom.app.ui.browser = __loom.app.ui.browser || {}; __loom.app.ui.browser.bxe2e = { tab: ${JSON.stringify(tab)}, run: null }; return !!__loom.term.addPane({ k: 'browser', id: 'bxe2e' }, { ctx: a.ctx, nextTo: a.key, dir: 'h', focus: false }); })()`);
  const pickBtn = `document.querySelector('.bw-bar [data-op="pick"]')`;
  await until(`${pickBtn} && !${pickBtn}.hidden && !${pickBtn}.disabled`, '选取元素按钮可用');
  await until(`(() => { const p = __loom.term.paneOf(${JSON.stringify(agent.id)}); return p && p.el.offsetParent !== null && document.querySelector('.bw-pane').offsetParent !== null; })()`, 'Agent 终端和浏览器并排可见');
  ok(await ev(`${pickBtn}.getAttribute('aria-label') === '选取元素发给 Agent' && ${pickBtn}.getAttribute('aria-pressed') === 'false'`), '按钮有名称和按下状态');
  await ev(`${pickBtn}.click()`);
  await until(`__posts.some((m) => m.type === 'browser' && m.op === 'pick' && m.tab === ${JSON.stringify(tab)} && m.on === true)`, '页面请求原生开始选取');
  await ev(`window.__lb = (e) => window.loom.browser({ hostID: 'self', ...e }); true`);
  await ev(`window.__lb({ type: 'pick', ws: ${JSON.stringify(ws.id)}, tab: ${JSON.stringify(tab)}, active: true })`);
  await until(`${pickBtn}.getAttribute('aria-pressed') === 'true'`, '按钮显示选取中');
  ok(await ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('Esc 退出'))`), '提示 Esc 退出');
  await shot('pick-active-1280');
  await size(900);
  // The first frame at the new width still has the wide bar's buttons; the
  // pane's ResizeObserver hides them on the next frame (browser.js
  // syncVisibility). Judge the settled bar, not that one frame.
  ok(await until(`(() => { const bar = document.querySelector('.bw-pane .bw-bar').getBoundingClientRect(); const addr = document.querySelector('.bw-pane .bw-addr').getBoundingClientRect();
    return addr.width >= 60 && [...document.querySelectorAll('.bw-pane .bw-bar > :not([hidden])')].every((el) => { const r = el.getBoundingClientRect(); return r.left >= bar.left && r.right <= bar.right + 0.5; }); })()`, '窄窗格工具栏', 3000).catch(() => false), '窄窗格工具栏放得下，地址栏不被挤没');
  ok(await ev(controlWhole), `窄窗格授权按钮不被截断：${await ev(controlTexts)}`);
  await shot('pick-active-900');
  await size(1280);
  if (!argv.includes('--toolbar-only')) {
  // Esc in Argo's own UI ends the pick too.
  await ev(`document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`__posts.some((m) => m.type === 'browser' && m.op === 'pick' && m.on === false)`, 'Esc 请求原生结束选取');

  // What BrowserDesignSelection.json() delivers for a picked button.
  const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a0x8AAAAASUVORK5CYII=';
  const selection = { tab, url: 'https://shop.example/checkout?coupon=1', title: '结算', pageRef: '@page:shop.example/checkout#[data-testid="pay"]',
    selector: '[data-testid="pay"]', ref: 'e400123', shadow: false, html: '<button class="btn primary" data-testid="pay">去支付</button>',
    styles: [['display', 'inline-flex'], ['position', 'static'], ['background-color', 'rgb(22, 119, 255)']], rect: [640, 410, 120, 36],
    tag: 'button', role: 'button', name: '去支付', password: false, png };
  // Round 2: this page is the user's (no Agent group), so the Agent's --tab is
  // refused until the pick below hands the page to it.
  const beforeGrant = await rcli('--tab', tab, 'snapshot');
  ok(beforeGrant.code === 1 && beforeGrant.out.includes('别的会话或用户'), `引用前 Agent 不能操作这个页面：${beforeGrant.out.trim().split('\n').pop()}`);
  await ev(`window.__lb(${JSON.stringify({ type: 'pick', ws: ws.id, tab, active: false, selection })})`);
  const ta = `__loom.term.paneOf(${JSON.stringify(agent.id)}).el.querySelector('.dq-composer textarea')`;
  const draft = await until(`${ta}?.value.startsWith('@page:shop.example/checkout#[data-testid="pay"] @') && ${ta}.value`, '引用进入 Agent 草稿', 15000);
  ok(await ev(`${pickBtn}.getAttribute('aria-pressed') === 'false'`), '选取结束，按钮复位');
  const paths = [...draft.matchAll(/@(\/\S+)/g)].map((m) => m[1]);
  ok(paths.length === 2 && paths[0].endsWith('.md') && paths[1].endsWith('.png'), `草稿带详情文件和截图：${draft.trim()}`);
  ok(paths.every((p) => p.startsWith(base) && !p.startsWith(proj)), '文件在 Argo 私有目录，不在用户仓库');
  const md = fs.readFileSync(paths[0], 'utf8');
  for (const want of ['- 引用：@page:shop.example/checkout#[data-testid="pay"]', `argo browser --tab ${tab} click @e400123`, `find --role button --name "去支付"`, '- background-color: rgb(22, 119, 255)', '<button class="btn primary" data-testid="pay">去支付</button>', `- 截图：${paths[1]}`]) {
    ok(md.includes(want), `详情含 ${want}`);
  }
  ok(fs.readFileSync(paths[1]).subarray(1, 4).toString() === 'PNG', '截图是 PNG');
  ok(await ev(`document.activeElement === ${ta}`), '光标在草稿里，接着写问题');
  await sleep(500);
  const received = fs.existsSync(path.join(HOME, 'received.txt')) ? fs.readFileSync(path.join(HOME, 'received.txt'), 'utf8') : '';
  ok(!received.includes('@page:'), '没有自动发送给 Agent');

  // ---------- FT42-02: 把选中文字引用给 Agent ----------
  // The 选取元素 menu, the palette command and ⇧⌘L (routed to the browser pane
  // that holds the keyboard) all ask the shell for op quote on this tab; the
  // shell's answer (BrowserQuote.commandEvent) becomes a U158 chip.
  {
    const chips = `[...__loom.term.paneOf(${JSON.stringify(agent.id)}).el.querySelectorAll('.dq-box-main .ac-quote')].map((c) => c.textContent)`;
    // Later checks read __posts from the page load on: mark, never clear.
    let from = 0;
    const mark = async () => { from = await ev('__posts.length'); };
    const quotePosts = () => ev(`__posts.slice(${from}).filter((m) => m.type === 'browser' && m.op === 'quote').map((m) => m.tab + '@' + m.ws)`);
    await mark(); await ev(`document.querySelector('.bw-bar [data-op="pickMenu"]').click()`);
    await until(`[...document.querySelectorAll('.menu [role=menuitem]')].some((b) => b.textContent.includes('把选中文字引用给 Agent') && b.textContent.includes('Shift'))`, '选取元素旁的菜单（带 ⇧⌘L）');
    await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].find((b) => b.textContent.includes('把选中文字引用给 Agent')).click()`);
    ok(JSON.stringify(await quotePosts()) === JSON.stringify([`${tab}@${ws.id}`]), '菜单项请求壳读这个标签的选区');
    await ev(`window.__lb(${JSON.stringify({ type: 'quote', ws: ws.id, tab, kind: 'selection', text: 'endcard 跳过时长按实验组配置，默认 5 s', title: 'PRD', url: 'https://shop.example/prd' })})`);
    await until(`${chips}.some((t) => t.includes('网页引用 · 1 行'))`, '选中文字成为引用块');
    await mark(); await ev(`window.loom.command('browserQuoteSelection')`);
    ok(JSON.stringify(await quotePosts()) === JSON.stringify([`${tab}@${ws.id}`]), '命令面板「把选中文字引用给 Agent」同一请求');
    await ev(`window.__lb(${JSON.stringify({ type: 'quote', ws: ws.id, tab, kind: 'page', title: '结算', url: 'https://shop.example/checkout?coupon=1' })})`);
    await until(`${chips}.some((t) => t.includes('此页 结算'))`, '没有选区时引用当前页面');
    // ⇧⌘L: the native view holds the keyboard → the browser; a terminal → the terminal's quote.
    const bpane = await ev(`__loom.term.allPanes().find((p) => p.kind === 'browser').key`);
    // The native view taking the keyboard blurs Argo's page (what the Mac does).
    await mark(); await ev(`document.activeElement?.blur(); window.__lb(${JSON.stringify({ type: 'focus', ws: ws.id, pane: bpane, tab })}); window.loom.command('quoteSelection')`);
    ok(JSON.stringify(await quotePosts()) === JSON.stringify([`${tab}@${ws.id}`]), '⇧⌘L 在浏览器窗格里请求壳读选区');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
    await until(`document.activeElement === __loom.term.paneOf(${JSON.stringify(agent.id)}).term.textarea`, 'Agent 终端已实际获得页面焦点');
    await mark(); await ev(`window.loom.command('quoteSelection')`);
    ok((await quotePosts()).length === 0, '⇧⌘L 在终端里仍归终端（没有选中输出就什么也不做）');
    await shot('ft42-quote-chips');
    await ev(`for (const b of __loom.term.paneOf(${JSON.stringify(agent.id)}).el.querySelectorAll('.dq-box-main .ac-quote .ac-clear')) b.click()`);
  }
  await ev(`${ta}.value += '这个按钮点了没反应，帮我查一下'; ${ta}.dispatchEvent(new Event('input'))`);
  await shot('pick-draft-1280');
  await size(900);
  await shot('pick-draft-900');
  await size(1280);

  // ---------- FT119-01 网页报错 ----------
  console.log('FT119-01：工具栏报错数、只读列表、脱敏后放进 Agent 输入框');
  ok(await ev(`__posts.some((m) => m.type === 'browser' && m.op === 'problems' && m.action === 'state')`), '页面一加载就向壳要每个标签的报错数');
  const probBtn = `document.querySelector('.bw-pane .bw-bar [data-op="problems"]')`;
  const pushProblems = (fields) => ev(`window.__lb(${JSON.stringify({ type: 'problems', ws: ws.id, tab, ...fields })})`);
  await pushProblems({ recording: false, errors: 0, failed: 0 });
  await until(`${probBtn} && !${probBtn}.hidden && ${probBtn}.textContent === '记录报错'`, '没在记录时显示「记录报错」');
  await ev(`__posts = []; ${probBtn}.click()`);
  ok(await ev(`__posts.some((m) => m.type === 'browser' && m.op === 'problems' && m.action === 'record' && m.tab === ${JSON.stringify(tab)})`), '「记录报错」只为这个标签开始记录');
  ok(await ev(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('刷新页面以重现'))`), '提示刷新页面以重现');
  await pushProblems({ recording: true, errors: 0, failed: 0 });
  await until(`${probBtn}.hidden`, '在记录但没有报错时不占位置');
  await pushProblems({ recording: true, errors: 2, failed: 1 });
  await until(`!${probBtn}.hidden && ${probBtn}.textContent === '⚠ 3'`, '有报错时显示 ⚠ 3');
  await size(400);
  await until(`!${probBtn}.hidden`, '窄窗格也显示计数', 3000);
  await size(1280);
  await ev(`__posts = []; ${probBtn}.click()`);
  ok(await ev(`__posts.some((m) => m.type === 'browser' && m.op === 'problems' && m.action === 'list' && m.tab === ${JSON.stringify(tab)})`), '点计数向壳要列表');
  // A list nobody asked for (another tab) does not open anything.
  await ev(`window.__lb(${JSON.stringify({ type: 'problemList', ws: ws.id, tab: 'other-tab', entries: [] })})`);
  ok(await ev(`!document.querySelector('.bw-problems-popover')`), '没要过的列表不弹出');
  const secret = 'abcdefghijklmnopqrstuvwxyz0123';
  const list = { type: 'problemList', ws: ws.id, tab, url: 'https://shop.example/checkout', title: '结算', total: 3, entries: [
    { kind: 'console', seq: 4, text: 'Uncaught TypeError: pay is not a function (app.js:10:5)', uncaught: true, stack: `pay@https://shop.example/app.js:10:5\nAuthorization: Bearer ${secret}`, at: '2026-11-06T10:00:01.000Z' },
    { kind: 'network', seq: 2, method: 'POST', url: 'https://shop.example/api/pay', status: 500, duration: 120, at: '2026-11-06T10:00:02.000Z', body: '{"error":"余额不足"}' },
  ] };
  await ev(`window.__lb(${JSON.stringify(list)})`);
  await until(`document.querySelectorAll('.bw-problems-popover .bw-problem').length === 2`, '列表显示两条报错');
  ok(await ev(`document.querySelector('.bw-problems-popover').textContent.includes('共 3 条，显示最近 2 条')`), '列表说明只显示最近的几条');
  ok(await ev(`document.querySelector('.bw-problems-popover .bw-problem-stack').textContent.includes('pay@https://shop.example/app.js:10:5')`), '列表带堆栈');
  await shot('problems-list-1280');
  await ev(`${ta}.value = ''; ${ta}.dispatchEvent(new Event('input')); [...document.querySelectorAll('.bw-problems-popover button')].find((b) => b.textContent === '发给 Agent').click()`);
  const sent = await until(`${ta}?.value.includes('网页报错（2 条') && ${ta}.value`, '报错放进 Agent 输入框', 10000);
  ok(sent.includes('    pay@https://shop.example/app.js:10:5') && sent.includes('请求失败 POST https://shop.example/api/pay → 500 · 120 ms'), `草稿带堆栈和失败请求：${sent}`);
  ok(sent.includes('    响应：{"error":"余额不足"}'), '失败请求带服务端回的报错正文（FT119-02）');
  ok(!sent.includes(secret) && sent.includes('Authorization: Bearer ***'), '经 Argo 的脱敏规则遮掉了凭据');
  ok(await ev(`!document.querySelector('.bw-problems-popover')`), '发出后列表关闭');
  await sleep(500);
  const received2 = fs.existsSync(path.join(HOME, 'received.txt')) ? fs.readFileSync(path.join(HOME, 'received.txt'), 'utf8') : '';
  ok(!received2.includes('网页报错'), '报错没有自动发送给 Agent');
  await ev(`${ta}.value = ''; ${ta}.dispatchEvent(new Event('input'))`);

  // ---------- 设置 › 浏览器 ----------
  console.log('设置 › 浏览器：为 Agent 自动注册浏览器工具');
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!document.querySelector('#settings').hidden`, '设置打开');
  await ev(`[...document.querySelectorAll('#settings [role=tab]')].find((t) => t.textContent.includes('浏览器'))?.click()`);
  const sw = `document.querySelector('#settings .switch[data-key="browserAgentTools"]')`;
  await until(`${sw} && ${sw}.offsetParent !== null && ${sw}.getAttribute('aria-checked') === 'true'`, '开关默认开');
  ok(await ev(`${sw}.closest('.set-row').textContent.includes('不改你的 Claude/Codex 配置')`), '说明只对会话生效');
  await shot('settings-browser-1280');
  await size(900);
  await shot('settings-browser-900');
  await size(1280);
  await ev(`${sw}.click()`);
  await until(`${sw}.getAttribute('aria-checked') === 'false'`, '开关关闭');
  for (let i = 0; i < 50; i++) { if ((await api('GET', '/api/browser/settings')).agentTools === false) break; await sleep(100); }
  ok((await api('GET', '/api/browser/settings')).agentTools === false, 'Argo 保存了关闭');
  const beforeOff = agentArgvNums().length;
  await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: CTX, cols: 120, rows: 30 });
  const offLines = await nextAgentArgv(beforeOff);
  const offAt = offLines.indexOf('--mcp-config');
  ok(offAt >= 0, '关闭浏览器工具后仍可能因手机工具带 --mcp-config');
  const offCfg = offAt >= 0 ? JSON.parse(offLines[offAt + 1]).mcpServers : {};
  ok(!offCfg.argo_browser && offCfg.argo_phone?.args.join(' ') === 'phone mcp', '关闭浏览器工具后不再注册 argo_browser，手机工具不受影响');
  await ev(`${sw}.click()`);
  await until(`${sw}.getAttribute('aria-checked') === 'true'`, '开关重新打开');

  // ---------- 设置 › 手机 ----------
  console.log('设置 › 手机：为 Agent 自动注册手机工具');
  await ev(`[...document.querySelectorAll('#settings [role=tab]')].find((t) => t.textContent.includes('手机'))?.click()`);
  const psw = `document.querySelector('#settings .switch[data-key="phoneAgentTools"]')`;
  await until(`${psw} && ${psw}.offsetParent !== null && ${psw}.getAttribute('aria-checked') === 'true'`, '手机工具开关默认开');
  ok(await ev(`${psw}.closest('.set-row').textContent.includes('不改你的 Claude/Codex 配置')`), '说明只对会话生效');
  await ev(`${psw}.click()`);
  await until(`${psw}.getAttribute('aria-checked') === 'false'`, '手机工具开关关闭');
  for (let i = 0; i < 50; i++) { if ((await api('GET', '/api/phone/settings')).agentTools === false) break; await sleep(100); }
  ok((await api('GET', '/api/phone/settings')).agentTools === false, 'Argo 保存了手机关闭');
  const beforePhone = agentArgvNums().length;
  await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: CTX, cols: 120, rows: 30 });
  const noPhoneLines = await nextAgentArgv(beforePhone);
  const noPhoneAt = noPhoneLines.indexOf('--mcp-config');
  ok(noPhoneAt >= 0, '关闭手机工具后仍因浏览器工具带 --mcp-config');
  const noPhone = noPhoneAt >= 0 ? JSON.parse(noPhoneLines[noPhoneAt + 1]).mcpServers : {};
  ok(!noPhone.argo_phone && noPhone.argo_browser?.args.join(' ') === 'browser mcp', '关闭手机工具后新启动的 Agent 不注册 argo_phone，浏览器工具不受影响');
  await ev(`${psw}.click()`);
  await until(`${psw}.getAttribute('aria-checked') === 'true'`, '手机工具开关重新打开');

  // ---------- v1.42：iframe、drag、Agent 下载 ----------
  console.log('v1.42：argo browser 进入跨源 iframe、拖放、Agent 下载回传开发机');
  const csv = 'name,qty\n苹果,3\n';
  let renameDemoButton = false;
  let demoRecording = null;
  let demoCount = 0;
  fixtures = await serveTwo((other) => ({
    ...testPages(other),
    ...Object.fromEntries(Object.entries(demoPages(other)).map(([k, v]) => [k, renameDemoButton && k === '/demo-login' ? v.replace('id="login-button">登录', 'id="login-button">继续进入') : v])),
    '/dl': `<!doctype html><meta charset="utf-8"><title>导出</title><a id="dl" href="/report.csv">导出报表</a>`,
    // ask-user --point: a control far below the first screen.
    '/point': `<!doctype html><meta charset="utf-8"><title>设置</title><style>body{margin:0;font:14px sans-serif;overflow-anchor:none}#top{height:1500px}</style><div id="top">上方内容</div><button id="owner" style="margin-left:40px">责任人</button><div style="height:1500px"></div>`,
    '/report.csv': { type: 'text/csv; charset=utf-8', headers: { 'content-disposition': "attachment; filename*=UTF-8''%E6%8A%A5%E8%A1%A8.csv" }, body: csv },
  }));
  const { A } = fixtures;
  mac = await openPage({ width: 1000, height: 700, launchEnv: env });
  mac.on('Page.frameNavigated', ({ frame }) => { if (demoRecording && !frame.parentId && frame.url !== demoRecording.demo.url) demoRecording.append({ step: { action: 'navigate', url: frame.url, observe: true } }); });
  const dlDir = path.join(base, 'mac-downloads');
  fs.mkdirSync(dlDir, { mode: 0o700 });
  await mac.send('Browser.setDownloadBehavior', { behavior: 'allowAndName', downloadPath: dlDir, eventsEnabled: true });
  const macShot = async (name) => {
    const s = await mac.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${name}.png`);
    fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
    console.log('  📷', file);
  };
  // Agent downloads as the Mac sends them: progress over the host socket,
  // the finished file through POST /api/browser/downloads.
  let macTab = null;
  let dseq = 0;
  const dls = new Map();
  const stored = [];
  mac.on('Browser.downloadWillBegin', (p) => {
    const d = { id: 'd' + (++dseq), name: p.suggestedFilename, tab: macTab };
    dls.set(p.guid, d);
    send({ type: 'download', agent: true, tab: d.tab, id: d.id, name: d.name, state: 'inProgress', receivedBytes: 0, totalBytes: 0 });
  });
  mac.on('Browser.downloadProgress', async (p) => {
    const d = dls.get(p.guid);
    if (!d || p.state !== 'completed') return;
    const file = path.join(dlDir, p.guid);
    const q = new URLSearchParams({ ws: ws.id, tab: d.tab, id: d.id, epoch: hello.epoch, name: d.name });
    const r = await fetch(`${BASE}/api/browser/downloads?${q}`, { method: 'POST', headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/octet-stream' }, body: fs.readFileSync(file) });
    stored.push({ status: r.status, body: await r.json() });
    fs.rmSync(file);
  });
  const pageOf = async (navigated) => ({ url: await mac.evaluate('location.href'), title: await mac.evaluate('document.title'), navigated });
  const history = new HistoryMemory();
  const historyJobs=new Set();let historyFailure=null;
  const announceHistory = tab => {
    const job=ev(`window.__lb(${JSON.stringify({type:'history',ws:ws.id,tab,entries:history.list(tab)})})`);
    historyJobs.add(job);job.then(()=>historyJobs.delete(job),e=>{historyFailure=e;historyJobs.delete(job)});return job;
  };
  const rawHistory = async(m) => {
    const a=m.args||{};
    if(['open','goto'].includes(m.op))return {action:'navigate',url:a.url};
    if(m.op==='ask-user')return {action:'command',op:'ask-user',args:{message:a.message}};
    const t=a.ref?mac.frames.route(a.ref):null;
    if(!t)return null;
    const raw=await mac.frames.call(t,'historyStep',[m.op,a,t.key]);
    if(m.op==='drag'&&a.to){const end=mac.frames.route(a.to);raw.to=(await mac.frames.call(end,'historyStep',['hover',{ref:a.to},end.key])).target;}
    return raw;
  };
  onHistoryRejected = async m => {
    let raw=null;try{if(m.ref)raw=await rawHistory({op:'hover',args:{ref:m.ref}})}catch{}
    history.append(m.tab,m.op,{ref:m.ref},raw,false,m.error,await mac.evaluate('location.href'),await mac.evaluate('location.href'));
    await announceHistory(m.tab);
  };
  let historyHighlightCount=0;
  let nativeHistoryBridgeBusy=false;
  const nativeHistoryBridge=setInterval(async()=>{
    if(nativeHistoryBridgeBusy)return;nativeHistoryBridgeBusy=true;
    try{
      const posts=await ev(`(() => {const selected=__posts.filter(x=>['historySave','historyHighlight'].includes(x.op));__posts=__posts.filter(x=>!selected.includes(x));return selected})()`);
      for(const post of posts){
        if(post.op==='historySave')await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:post.tab,active:false,demo:history.demo(post.tab)})})`);
        else {const e=history.list(post.tab).find(e=>e.seq===post.seq);if(e?.step?.target){const at=await mac.frames.locate(e.step.target);await mac.call(at.ref,'elementRect');historyHighlightCount++;}}
      }
    }finally{nativeHistoryBridgeBusy=false;}
  },20);
  // ask-user --point as the Mac does it beside its ask loop (BrowserTabs.startPointing/showPoint, LoomKit
  // BrowserPointCue): read the control's box with the real cueOf every 150 ms, move or remove the outline,
  // tell the page when what it shows changes. `outline` is what the pane draws, null when nothing.
  const outline = { rect: null, state: null };
  const pointErrors = [];
  const startPointing = (request, tab, ref) => {
    let shown = false, why = '没有取到控件的位置', stopped = false;
    const sample = async () => {
      let rect = null;
      try { rect = (await mac.call(ref, 'cueOf')).rect; if (!rect) why = '控件现在没有可见的框（可能被隐藏了）'; } catch (e) { why = e.message; }
      if (stopped) return;
      const inView = !!rect && rect.x < 1000 && rect.x + rect.width > 0 && rect.y < 700 && rect.y + rect.height > 0;
      const state = !rect ? 'gone' : inView ? 'shown' : 'offscreen';
      if (state === 'offscreen') why = '控件在当前可见区域之外（用户没有滚动到它）';
      if (inView) shown = true;
      outline.rect = inView ? rect : null;
      if (state !== outline.state) {
        outline.state = state;
        await ev(`window.__lb(${JSON.stringify({ type: 'assistance', ws: ws.id, tab, request: { ...request, point: state } })})`);
      }
    };
    const timer = setInterval(() => sample().catch((e) => pointErrors.push(e.message)), 150);
    return {
      first: sample,
      stop() { stopped = true; clearInterval(timer); outline.rect = null; outline.state = null; return shown ? { pointed: true } : { pointed: false, pointNote: why }; },
    };
  };
  onCommand = async (m) => {
    const a = m.args || {};
    const tracked=['open','goto','fill','click','drag','upload','ask-user'].includes(m.op);
    const startURL=m.op==='open'?a.url:await mac.evaluate('location.href');
    let raw=null;try{if(tracked)raw=await rawHistory(m)}catch{}
    const record=(ok,error='',result={})=>{
      if(tracked){history.append(m.tab,m.op,a,raw,ok,error,result.page?.url||a.url||startURL,startURL);void announceHistory(m.tab);}
    };
    const reply = (result) => {record(true,'',result);send({ type: 'reply', id: m.id, ok: true, result });};
    try {
      switch (m.op) {
        case 'open':
        case 'goto':
          macTab = m.tab;
          await mac.goto(a.url);
          if (a.url.endsWith('/')) await mac.frames.waitFrames(3);
          if (m.op === 'open') reply({ tabState: { url: a.url, title: await mac.evaluate('document.title'), loading: false, canGoBack: false, canGoForward: false, takeover: false, seq: 1 } });
          else reply({ page: await pageOf(true) });
          break;
        case 'ask-user': {
          lastAskId=m.id;
          send({type:'ui',requestId:`ask-start-${m.id}`,ws:ws.id,tab:m.tab,action:'takeover',active:true});
          await next('uiResult');
          const request={id:String(m.id),ws:ws.id,message:a.message.replace(/password=[^ ]+/g,'password=***')};
          await ev(`window.__lb(${JSON.stringify({type:'assistance',ws:ws.id,tab:m.tab,request})})`);
          const pointing=a.point?startPointing(request,m.tab,a.point):null;
          await pointing?.first();
          let answer;
          const deadline=Date.now()+m.deadlineMs;
          while(Date.now()<deadline&&!cancelled.has(m.id)) {
            answer=await ev(`(() => { const i=__posts.findIndex(x=>x.op==='assistAnswer'&&x.id===${JSON.stringify(String(m.id))});return i>=0?__posts.splice(i,1)[0]:null; })()`);
            if(answer)break;
            await sleep(15);
          }
          const pointed=pointing?.stop();
          await ev(`window.__lb(${JSON.stringify({type:'assistance',ws:ws.id,tab:m.tab,request:null})})`);
          if(!answer)throw Object.assign(new Error('浏览器当前不可用：用户协助超时'),{code:'client_unavailable'});
          send({type:'ui',requestId:`ask-end-${m.id}`,ws:ws.id,tab:m.tab,action:'takeover',active:false});
          await next('uiResult');
          if(!answer.completed)throw new Error('用户无法完成：'+answer.reason);
          reply({completed:true,...pointed,page:await pageOf(true)});
          break;
        }
        case 'close':
          // The server removes the catalog tab; the fake Mac has no page list.
          reply({});
          break;
        case 'history': reply({entries:history.list(m.tab,a.limit||200)});break;
        case 'snapshot':
          reply({ snapshot: (await mac.snapshot({ interactive: !!a.interactive, diff: !!a.diff })).text });
          break;
        case 'locate': reply(await mac.frames.locate(a.target, a.state, a.timeout)); break;
        case 'fill': {
          const at = await mac.frames.actionPoint(a.ref, 'fill');
          if (!at.ok) throw new Error('fill 不可操作：' + at.reason);
          // What BrowserTabs.announceAction pushes once the target is actionable (B-04).
          await ev(`window.__lb(${JSON.stringify({type:'action',ws:ws.id,tab:m.tab,op:'fill',target:at.name||''})})`);
          const state = await mac.call(a.ref, 'fillPrepare', a.text);
          await mac.insertText(a.text);
          reply(await mac.call(a.ref, 'fillVerify', a.text, state.before)); break;
        }
        case 'wait': {
          await untilDemo(async () => redactURL(await mac.evaluate('location.href')) === a.url);
          reply({ url: a.url }); break;
        }
        case 'click': {
          const p = await mac.frames.actionPoint(a.ref, 'click', a.timeout ?? 5000);
          if (!p.ok) throw Object.assign(new Error(`click @${a.ref} 无法执行：${p.reason}`), { code: 'timeout' });
          await mac.click(p);
          await sleep(300); // BrowserAutomation.settle
          reply({ page: await pageOf(false) });
          break;
        }
        case 'drag': {
          const r = await mac.frames.drag(a.ref, { to: a.to, offset: a.offset, by: a.by });
          await sleep(150);
          reply({ ...r, page: await pageOf(false) });
          break;
        }
        case 'upload': {
          // The Mac fetches each checked file through /api/download.
          const f = a.files[0];
          const q = new URLSearchParams({ ws: ws.id, path: f.path });
          const r = await fetch(`${BASE}/api/download?${q}`, { headers: { Authorization: 'Bearer ' + token } });
          const body = await r.text();
          if (!r.ok || body !== csv) throw Object.assign(new Error(`取文件失败：${r.status} ${body}`), { code: 'failed' });
          reply({ files: [f.name], via: 'input', page: await pageOf(false) });
          break;
        }
        default:
          send({ type: 'reply', id: m.id, ok: false, code: 'unsupported', error: `e2e 宿主不支持 ${m.op}` });
      }
    } catch (e) {
      record(false,e.message);
      send({ type: 'reply', id: m.id, ok: false, code: e.code || 'failed', error: e.message });
    }
  };
  send({ type: 'grant', token: 'g_e2e_v142', workspace: ws.id });
  ok((await next('grantState')).active === true, '宿主授权本 workspace');
  const beat = setInterval(() => send({ type: 'heartbeat', token: 'g_e2e_v142', workspace: ws.id }), 4000);
  const cli = (...args) => new Promise((resolve) => {
    const p = spawn(loomd, ['browser', '--workspace', ws.id, ...args], { env });
    let out = '';
    p.stdout.on('data', (d) => { out += d; });
    p.stderr.on('data', (d) => { out += d; });
    p.on('close', (code) => resolve({ code, out }));
  });
  try {
    const opened = await cli('open', A.origin + '/');
    ok(opened.code === 0 && /^t\d+\t/.test(opened.out), `open 新标签：${opened.out.trim()}`);
    const firstCliPage = macTab;
    await ev(`document.querySelector('#settings .settings-back')?.click()`);
    await until(`document.querySelector('#settings').hidden`, '布局操作前已离开设置页');
    await until(`__loom.browser.showTab(${JSON.stringify(macTab)}, {focus:true})`, 'CLI 页面已发布且目标上下文可显示');
    const macPaneKey = await until(`[...__loom.browser._debug.panes.values()].find(p=>p.cur()?.id===${JSON.stringify(macTab)})?.key`, 'CLI 页面的所属窗格已呈现');
    const macPane = () => `[...__loom.browser._debug.panes.values()].find(p=>p.key===${JSON.stringify(macPaneKey)})`;
    const cliPaneTab = await ev(`__loom.term.tabOfPane((${macPane()}).key).id`);
    // The CLI owns a separate top-level tab. Put it beside the Agent using
    // the same tab-layout actions as a user, preserving the session binding.
    await ev(`__loom.term.unsplitPane('browser:bxe2e'); __loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
    await until(`document.activeElement === __loom.term.paneOf(${JSON.stringify(agent.id)}).term.textarea && __loom.term.currentTerminalId() === ${JSON.stringify(agent.id)}`, '目标 Agent 标签已激活且终端拿到焦点');
    await ev(`document.querySelector('.tab[data-tab="${cliPaneTab}"]').dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:300,clientY:50}))`);
    await until(`[...document.querySelectorAll('.menu [role=menuitem]')].some(b=>b.textContent==='拆分到当前标签右侧')`, 'CLI 浏览器标签的拆分菜单');
    ok(await ev(`![...document.querySelectorAll('.menu [role=menuitem]')].find(b=>b.textContent==='拆分到当前标签右侧').disabled`), 'CLI 浏览器标签可以拆分进当前 Agent 标签');
    await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].find(b=>b.textContent==='拆分到当前标签右侧').click()`);
    await until(`(${macPane()})?.frame().visible && __loom.term.paneOf(${JSON.stringify(agent.id)}).el.offsetParent!==null`, 'CLI 浏览器与 Agent 终端并排');
    let snap = (await cli('snapshot')).out;
    const goRef = /button "跨源登录按钮" \[ref=(f\d+e\d+)\]/.exec(snap)?.[1];
    ok(goRef && snap.includes(`[frame `) && snap.includes(fixtures.B.origin + '/login]'), `快照内联跨源 iframe，ref ${goRef}`);
    const clicked = await cli('click', '@' + goRef);
    ok(clicked.code === 0 && (await mac.evaluate('window.events')).includes('click go true'), 'click @' + goRef + ' 是可信点击，落在跨源 iframe 里');
    await macShot('frames-click-1000');
    await mac.evaluate(`document.getElementById('same').contentDocument.getElementById('cross').src += '?again'`);
    await sleep(500);
    const stale = await cli('click', '@' + goRef);
    ok(stale.code === 1 && stale.out.includes(`@${goRef} 所在的 iframe 已重新加载，请重新 snapshot`), `重载后的旧 ref 显式失败：${stale.out.trim()}`);

    ok((await cli('goto', A.origin + '/dnd-kit')).code === 0, 'goto dnd-kit 页面');
    snap = (await cli('snapshot')).out;
    const card = /button "任务甲" \[ref=(e\d+)\]/.exec(snap)?.[1];
    const zone = /region "已完成" \[ref=(e\d+)\]/.exec(snap)?.[1];
    const dragged = await cli('drag', '@' + card, '@' + zone);
    ok(dragged.code === 0 && dragged.out.startsWith('已拖动（真实鼠标事件）'), `drag：${dragged.out.split('\n')[0]}`);
    ok((await mac.evaluate('window.events')).includes('drop a done true'), 'pointer 拖拽库收到放下');
    await macShot('drag-dnd-kit-1000');

    ok((await cli('goto', A.origin + '/dl')).code === 0, 'goto 下载页');
    snap = (await cli('snapshot')).out;
    const link = /link "导出报表" \[ref=(e\d+)\]/.exec(snap)?.[1];
    const click = await cli('click', '@' + link);
    ok(click.code === 0 && click.out.includes('页面开始下载 报表.csv（argo browser downloads --since 0 --wait 30）'), `写命令结果提示下载：${click.out.trim().split('\n').pop()}`);
    const listed = await cli('downloads', '--wait', '15');
    const want = path.join(base, 'state', 'loom', 'browser', 'downloads', ws.id, macTab, '报表.csv');
    ok(listed.code === 0 && listed.out.includes(`#1 ${macTab} 已完成 报表.csv`) && listed.out.includes(want), `downloads：${listed.out.trim()}`);
    ok(fs.readFileSync(want, 'utf8') === csv && (fs.statSync(want).mode & 0o777) === 0o600, '远程文件内容一致，权限 0600');
    ok(!want.startsWith(proj) && stored[0]?.status === 200, '存在 Argo 状态目录，不在用户仓库');
    const up = await cli('upload', '@' + link, want);
    ok(up.code === 0 && up.out.includes('已选择文件'), `upload 接受这个下载（经 /api/download 取回）：${up.out.trim().split('\n')[0]}`);
    // The Web pane on the Agent's tab shows where the file went.
    await ev(`document.querySelector('#settings .settings-back')?.click()`);
    await until(`document.querySelector('#settings').hidden && document.querySelector('.bw-pane').offsetParent !== null`, '回到工作区，浏览器窗格可见');
    await ev(`__loom.browser.showTab(${JSON.stringify(macTab)}, {focus:true})`);
    await until(`[...document.querySelectorAll('.bw-pane .bw-downloads span')].some((s) => s.textContent === 'Agent 下载 报表.csv：已存到远程')`, 'Web 下载条显示已存到远程');
    await shot('agent-download-bar-1280');
    // B-07/B-08/FT42-01: a user's own finished download has its actions; 发给 Agent
    // asks the shell to upload it and puts @<dev-machine path> into the Agent's draft.
    send({ type: 'download', tab: macTab, id: 'd901', name: '告警 [1].csv', state: 'completed', receivedBytes: 10, totalBytes: 10 });
    const userRow = `[...document.querySelectorAll('.bw-pane .bw-dl')].find((r) => r.textContent.includes('告警 [1].csv：已下载'))`;
    await until(`!!${userRow} && [...${userRow}.querySelectorAll('button')].map((b) => b.textContent).join('|') === '在 Finder 中显示|打开|发给 Agent|上传到远程|✕'`, '用户下载行带操作');
    await ev(`__posts = []; [...${userRow}.querySelectorAll('button')].find((b) => b.textContent === '发给 Agent').click()`);
    await until(`__posts.some((m) => m.type === 'browser' && m.op === 'download' && m.id === 'd901' && m.action === 'agent' && m.ws === ${JSON.stringify(ws.id)})`, '「发给 Agent」请求壳上传');
    await ev(`window.__lb(${JSON.stringify({ type: 'downloadSent', ws: ws.id, id: 'd901', mode: 'agent', path: '/up/2026/告警 [1].csv' })})`);
    await until(`${ta}?.value.includes('/up/2026/告警 [1].csv')`, '远程路径进入 Agent 草稿');
    await shot('user-download-row-1280');
    await ev(`[...${userRow}.querySelectorAll('button')].find((b) => b.textContent === '✕').click()`);
    await until(`!${userRow}`, '✕ 清除这一行');
    // FT46-02: ⌘⇧T in a browser pane reopens the newest closed web tab; in a terminal
    // it stays the terminals'. 最近关闭 lists the web tabs under 「网页」.
    await ev(`window.__lb(${JSON.stringify({ type: 'closedTabs', ws: ws.id, tabs: [{ key: 'c7', url: 'https://argos.example/alarm?psm=a.b&range=1h', title: 'Argos 告警', closedAt: new Date().toISOString() }] })})`);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
    await until(`document.activeElement === __loom.term.paneOf(${JSON.stringify(agent.id)}).term.textarea`, 'Agent 终端已实际获得页面焦点');
    await ev(`__posts = []; window.loom.command('reopenClosedTerminal')`);
    await sleep(200);
    ok(!(await ev(`__posts.some((m) => m.op === 'reopenClosed')`)), '焦点在终端时 ⌘⇧T 仍归终端');
    await ev(`(() => { const p = [...__loom.browser._debug.panes.values()].find((x) => x.frame().visible); __loom.term.revealPane(p.key, { focus: true }); })()`);
    await until(`__loom.term.focusedPane()?.kind === 'browser'`, '焦点移到浏览器窗格');
    await ev(`__posts = []; window.loom.command('reopenClosedTerminal')`);
    await until(`__posts.some((m) => m.type === 'browser' && m.op === 'reopenClosed' && m.ws === ${JSON.stringify(ws.id)} && !m.key)`, '浏览器窗格里 ⌘⇧T 请求重开最近关闭的网页');
    await ev(`__posts = []; window.loom.command('recentlyClosed')`);
    const webRow = `[...document.querySelectorAll('[aria-label="最近关闭的网页"] button')].find((b) => b.textContent.includes('Argos 告警'))`;
    await until(`!!${webRow}`, '最近关闭里有「网页」一节');
    await shot('recently-closed-web-1280');
    await ev(`${webRow}.click()`);
    await until(`__posts.some((m) => m.op === 'reopenClosed' && m.key === 'c7')`, '点一项重开那个网页');
    // B-12: the page chooser's 「从远程选择…」 lists this workspace's files through the
    // real loomd (browse files=1) and hands the shell the picked path and size.
    const pickFile = path.join(proj, '报告 [1].csv');
    fs.writeFileSync(pickFile, 'a,b\n');
    await ev(`window.__lb(${JSON.stringify({ type: 'remoteChooser', ws: ws.id, tab: macTab, id: 'rc1', multiple: false })})`);
    const fileRow = `[...document.querySelectorAll('.remote-pick button')].find((b) => b.textContent.includes('报告 [1].csv'))`;
    await until(`!!${fileRow}`, '「从远程选择文件」列出工作区里的文件');
    await ev(`${fileRow}.click()`);
    await until(`[...document.querySelectorAll('.remote-pick button')].some((b) => b.getAttribute('aria-selected') === 'true')`, '点一下选中');
    await shot('remote-chooser-1280');
    await ev(`__posts = []; [...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '选择').click()`);
    await until(`__posts.some((m) => m.op === 'remoteChooser' && m.id === 'rc1' && m.files?.length === 1 && m.files[0].path === ${JSON.stringify(pickFile)} && m.files[0].size === 4)`, '选择后把路径和大小交给壳');
    // BG62-01: a chooser for another workspace is answered with a cancel at once.
    await ev(`__posts = []; window.__lb(${JSON.stringify({ type: 'remoteChooser', ws: 'another-ws', tab: macTab, id: 'rc2', multiple: false })})`);
    await until(`__posts.some((m) => m.op === 'remoteChooser' && m.id === 'rc2' && m.cancel === true)`, '别的工作区的选择请求立即回 cancel');
    ok(!(await ev(`!!document.querySelector('.remote-pick')`)), '不为别的工作区弹选择框');

    // ---------- v1.49 A: actual CLI waits for the tab's nonmodal help bar ----------
    console.log('v1.49 A：协助完成 / 无法完成 / 超时 / 同标签互斥与接管');
    const activeAssist = `[...document.querySelectorAll('.bw-assist')].find(b=>!b.hidden&&b.offsetParent!==null)`;
    const ask=cli('ask-user','请在这个网页完成登录和验证码，再点「完成」；无需把密码发给 Agent。','--timeout','10');
    await until(`!!(${activeAssist})`,'协助条出现');
    ok((await cli('ask-user','重复请求','--timeout','1')).out.includes('已有等待中的用户协助请求'),'第二个请求立即失败');
    const during=await cli('goto',A.origin+'/demo-login');
    ok(during.code===1&&during.out.includes('用户已接管这个标签'),'等待期间 Agent 写命令被拒');
    await shot('ask-user-1280');await size(900);await shot('ask-user-900');await size(1280);
    await mac.goto(A.origin+'/demo-login');
    await ev(`[...((${activeAssist})?.querySelectorAll('button') || [])].find(x=>x.textContent==='完成').click()`);
    const completed=await ask;
    ok(completed.code===0&&completed.out.includes(A.origin+'/demo-login')&&completed.out.includes('登录'),'完成返回操作后 URL 和标题：'+completed.out.trim());
    const unable=cli('ask-user','请使用本人手机确认','--timeout','10');
    await until(`!!(${activeAssist})`,'再次协助');
    await ev(`[...((${activeAssist})?.querySelectorAll('button') || [])].find(x=>x.textContent==='无法完成').click();(${activeAssist}).querySelector('input').value='手机不在身边';(${activeAssist}).querySelector('form').requestSubmit()`);
    const declined=await unable;ok(declined.code===1&&declined.out.includes('手机不在身边'),'无法完成携带用户原因');
    const timed=await cli('ask-user','请确认','--timeout','1');ok(timed.code===3&&timed.out.includes('浏览器当前不可用'),'协助超时退出码 3');
    // Timeout retains user takeover until an explicit hand-back.
    send({type:'ui',requestId:'after-timeout',ws:ws.id,tab:macTab,action:'takeover',active:false});await next('uiResult');

    const assistanceHistory=await cli('history','--json','--limit','20');
    ok(assistanceHistory.code===0&&assistanceHistory.out.includes('ask-user')&&assistanceHistory.out.includes('手机不在身边'),'history 包含协助成功与失败原因');

    // ---------- ask-user --point: the control stays outlined while the request waits ----------
    console.log('ask-user --point：持续描边、跟着控件走，完成/导航/超时后消失，取不到框照常完成');
    const pointState = (state) => `!!(${activeAssist})?.querySelector('.bw-assist-point[data-point=${state}]')`;
    const waitFor = async (fn, msg, timeout = 10000) => {
      const t0 = Date.now();
      while (Date.now() - t0 < timeout) { if (fn()) return; await sleep(25); }
      throw new Error(`等待超时：${msg}（outline ${JSON.stringify(outline)}）`);
    };
    const clickAssist = (label) => ev(`[...((${activeAssist})?.querySelectorAll('button') || [])].find(x=>x.textContent===${JSON.stringify(label)}).click()`);
    const pointRef = async () => {
      ok((await cli('goto', A.origin + '/point')).code === 0, '打开带「责任人」的页面');
      const found = /button "责任人" \[ref=(e\d+)\]/.exec((await cli('snapshot', '-i')).out)?.[1];
      ok(found, `快照里有「责任人」，ref ${found}`);
      return found;
    };
    const unusable = await cli('ask-user', '说明', '--point', '#owner');
    ok(unusable.code === 2 && unusable.out.includes('元素 ref'), '--point 只收元素 ref：' + unusable.out.trim());
    const owner = await pointRef();
    // The control is below the first screen: the bar says so and nothing is drawn.
    let pointAsk = cli('ask-user', '请把「责任人」改成 USDS 同事', '--point', '@' + owner, '--timeout', '120');
    await until(pointState('offscreen'), '控件在可见区域之外：提示条说明');
    ok(outline.rect === null && await ev(`(${activeAssist}).textContent.includes('请把「责任人」改成 USDS 同事')`), '可见区域之外不描边，提示条仍显示请求文案');
    // The user types a reason, then scrolls to the control: the outline appears and the typed text stays.
    await clickAssist('无法完成');
    await ev(`(${activeAssist}).querySelector('input').value = '手机不在身边'`);
    await mac.evaluate('scrollTo(0, 1200)');
    await until(pointState('shown'), '滚动到控件后：提示条说已框出');
    await waitFor(() => outline.rect !== null, '描边出现');
    const at = { ...outline.rect };
    ok(at.y >= 0 && at.y + at.height <= 700 && at.x === 40, `描边在控件上：${JSON.stringify(at)}`);
    ok(await ev(`(${activeAssist}).querySelector('input').value`) === '手机不在身边', '提示条没有因状态变化重建：已输入的原因还在');
    // It follows the page: a scroll, then a layout change.
    await mac.evaluate('scrollTo(0, 1300)');
    await waitFor(() => outline.rect?.y === at.y - 100, '描边跟着滚动');
    await mac.evaluate(`document.getElementById('owner').style.marginLeft = '200px'`);
    await waitFor(() => outline.rect?.x === 200, '描边跟着布局变化');
    // The page navigates: the control is gone, the request is not.
    await mac.goto(A.origin + '/dl');
    await until(pointState('gone'), '页面跳转后：提示条说控件已不在页面上');
    ok(outline.rect === null, '页面跳转后描边消失');
    ok(await ev(`!!(${activeAssist})`), '请求仍在等用户');
    await clickAssist('完成');
    const pointDone = await pointAsk;
    ok(pointDone.code === 0 && !pointDone.out.includes('没能在页面上描出'), '曾经描边过：返回里没有「没能指出」：' + pointDone.out.trim());
    await until(`!(${activeAssist})`, '完成后提示条消失');
    ok(outline.rect === null && outline.state === null, '完成后描边消失');
    // A ref that cannot be boxed: the request works as always and says it did not point.
    pointAsk = cli('ask-user', '请点开「责任人」', '--point', '@e999', '--timeout', '120');
    await until(pointState('gone'), '取不到框：提示条说明');
    ok(outline.rect === null, '取不到框不描边');
    await clickAssist('完成');
    const notPointed = await pointAsk;
    ok(notPointed.code === 0 && notPointed.out.includes('没能在页面上描出') && /找不到 e999/.test(notPointed.out), '取不到框也完成，并说明没能指出：' + notPointed.out.trim());
    // The wait runs out: the outline goes with it, and the host is told.
    const again = await pointRef();
    await mac.evaluate('scrollTo(0, 1200)');
    pointAsk = cli('ask-user', '请把「责任人」改成 USDS 同事', '--point', '@' + again, '--timeout', '2');
    await waitFor(() => outline.rect !== null, '第二次请求也描边');
    const askId = lastAskId;
    const timedOut = await pointAsk;
    ok(timedOut.code === 3, '等待超时退出码 3');
    await waitFor(() => cancelled.has(askId), '服务端把超时的请求取消通知给了宿主');
    await waitFor(() => outline.rect === null && outline.state === null, '超时后描边消失');
    send({type:'ui',requestId:'after-point-timeout',ws:ws.id,tab:macTab,action:'takeover',active:false});await next('uiResult');
    ok(pointErrors.length === 0, '描边读取没有出错：' + pointErrors.join(';'));

    // ---------- v1.49 B: successful Agent actions -> private demo -> replay ----------
    console.log('v1.49 B：操作记录、popover、存为演示、变量与回放');
    // Default open navigates the current page. History needs a second page;
    // request it explicitly and stay within the per-Agent three-page limit.
    await cli('open',A.origin+'/demo-login','--new');
    await until(`__loom.browser._debug.tabs.some(t=>t.id===${JSON.stringify(macTab)})`, '新的历史记录页已进入当前会话的浏览器目录');
    await ev(`(${macPane()}).show(${JSON.stringify(macTab)})`);
    let hSnap=(await cli('snapshot')).out;
    const hUser=/textbox "账号" \[ref=(e\d+)\]/.exec(hSnap)?.[1],hPW=/textbox "密码" \[ref=(e\d+)\]/.exec(hSnap)?.[1],hLogin=/button "登录" \[ref=(e\d+)\]/.exec(hSnap)?.[1];
    ok(hUser&&hPW&&hLogin,'Agent 取得登录语义 refs');
    await cli('fill','@'+hUser,'history-user');await cli('fill','@'+hPW,'demo-secret-148');await cli('click','@'+hLogin);
    await cli('click','@'+hLogin,'--timeout','0'); // stale ref: retained as a failed history row
    const historyJSON=await cli('history','--json');const entries=JSON.parse(historyJSON.out).entries;fs.writeFileSync(path.join(SHOTS,'history-cli.json'),historyJSON.out);console.log('  history rows',entries.map(e=>[e.seq,e.op,e.ok,e.error]));
    ok(entries.length===5&&entries[0].ok===false&&entries.some(e=>e.target?.role==='textbox'),'history 最新在前，含失败与语义目标');
    ok(!historyJSON.out.includes('demo-secret-148')&&historyJSON.out.includes('{{password}}'),'history 没有明文密码');
    await until(`!(${macPane()}).el.querySelector('.bw-history').hidden`,'Agent N 步显示');
    await ev(`(${macPane()}).el.querySelector('.bw-history').click()`);
    await until(`document.querySelectorAll('.bw-history-entry').length===5`,'popover 五条记录');
    ok(await ev(`document.querySelector('.bw-history-entry').classList.contains('failed')`),'最新失败项标红');
    await shot('history-popover-1280');await size(900);
    await until(`document.querySelector('.bw-history-popover').getBoundingClientRect().right<=innerWidth`,'窄屏 popover 在视口内');
    ok(await ev(`(${macPane()}).bar.scrollWidth<=(${macPane()}).bar.clientWidth`),'900 宽工具栏不溢出地址栏');
    await shot('history-popover-900');await size(1280);
    await ev(`${ta}.value='';${ta}.dispatchEvent(new Event('input'));[...document.querySelectorAll('.bw-history-head button')].find(b=>b.textContent==='存为演示').click()`);
    // FT127-01: a demo saved from the history is reviewed like a recorded one.
    await until(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '交给 Agent')`,'历史演示先检查步骤');
    await ev(`[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === '交给 Agent').click()`);
    const hDraft=await until(`${ta}?.value.includes('按这个演示做：')&&${ta}.value`,'历史演示产物进入草稿');
    const hPaths=[...hDraft.matchAll(/@(\/\S+)/g)].map(m=>m[1]),hJSON=hPaths.find(p=>p.endsWith('demo.json')),hMD=hPaths.find(p=>p.endsWith('demo.md'));
    const savedHistory=fs.readFileSync(hJSON,'utf8');
    ok(JSON.parse(savedHistory).steps.length===4&&!savedHistory.includes('demo-secret-148'),'只保存成功四步，密码为变量');
    fs.copyFileSync(hJSON,path.join(SHOTS,'history-demo.json'));fs.copyFileSync(hMD,path.join(SHOTS,'history-demo.md'));
    const hReplay=await cli('replay',hJSON,'--var','password=demo-secret-148');
    ok(hReplay.code===0&&(await mac.evaluate('location.pathname'))==='/demo-search','存为演示后 replay 成功：'+hReplay.out);
    const searchRef=/searchbox "搜索" \[ref=(e\d+)\]/.exec((await cli('snapshot')).out)?.[1];
    await cli('fill','@'+searchRef,'高亮目标');await announceHistory(macTab);
    await ev(`(${macPane()}).el.querySelector('.bw-history').click();document.querySelector('.bw-history-entry').click()`);
    await untilDemo(()=>historyHighlightCount===1);ok(historyHighlightCount===1,'点击记录定位仍存在的元素');

    // ---------- v1.48: real user demonstration -> private uploads -> replay ----------
    console.log('v1.48：登录 → 搜索 → 打开详情 → 下载；录制、私有产物、回放与第 3 步失败');
    ok((await cli('goto', A.origin + '/demo-login')).code === 0, '演示起始登录页');
    await ev(`${ta}.value = ''; ${ta}.dispatchEvent(new Event('input'))`);
    await ev(`(() => { __loom.browser.showTab(${JSON.stringify(macTab)}, {focus:true}); })()`);
    const recordBtn = `(${macPane()}).bar.querySelector('[data-op="record"]')`;
    await until(`${recordBtn} && !${recordBtn}.disabled`, '录制入口');
    await ev(`${recordBtn}.click()`);
    await until(`__posts.some(m=>m.type==='browser' && m.op==='record' && m.on===true)`, '工具栏请求录制');
    demoRecording = new DemoRecording(A.origin + '/demo-login');
    const announceDemo = async active => ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active,count:demoCount})})`);
    await mac.frames.startDemo(m => { demoRecording.append(m); demoCount=demoRecording.demo.steps.length; });
    await announceDemo(true);
    await userFill(mac,{label:'账号'},'demo-user');
    await userFill(mac,{label:'密码'},'demo-secret-148');
    await announceDemo(true);
    await shot('demo-recording-1280');
    await size(900); await shot('demo-recording-900'); await size(1280);
    await userClick(mac,{role:'button',name:'登录'});
    await untilDemo(async()=> (await mac.evaluate('location.pathname'))==='/demo-search');
    await userFill(mac,{role:'searchbox',name:'搜索'},'演示');
    await userClick(mac,{role:'button',name:'搜索'});
    await userClick(mac,{role:'link',name:'演示详情'});
    await untilDemo(async()=> (await mac.evaluate('location.pathname'))==='/demo-detail');
    await userClick(mac,{role:'link',name:'下载报表'});
    await untilDemo(()=>demoRecording.demo.steps.some(s=>s.target?.name==='下载报表'));
    // FT127-01 ②: the shell pushes each stored step; the live list deletes a mis-click.
    for (const [i, step] of demoRecording.demo.steps.entries()) await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:true,count:demoCount,index:i,step})})`);
    const stepsBtn = `(${macPane()}).bar.querySelector('[data-op="demoSteps"]')`;
    await until(`${stepsBtn} && !${stepsBtn}.hidden && ${stepsBtn}.textContent === '录制中 ${demoCount} 步'`, '录制中显示步数');
    await ev(`${stepsBtn}.click()`);
    await until(`document.querySelectorAll('.bw-demo-live .bw-demo-step').length === ${demoCount}`, '录制中展开已录步骤');
    const lastIndex = demoCount - 1;
    ok(await ev(`document.querySelector('.bw-demo-live .bw-demo-step:last-child').textContent.includes('下载报表')`), '最近一步在列表末尾');
    await ev(`document.querySelector('.bw-demo-live .bw-demo-step:last-child button').click()`);
    ok(await ev(`document.querySelector('.bw-demo-live .bw-demo-step:last-child').classList.contains('off')`), '误点的一步当场删掉');
    await shot('demo-live-steps-1280');
    await ev(`${recordBtn}.click()`);
    await until(`__posts.some(m=>m.type==='browser' && m.op==='record' && m.on===false)`, '停止按钮请求结束');
    await mac.frames.stopDemo();
    const demonstration=demoRecording.demo; demoRecording=null;
    ok(demonstration.steps[2].action==='click' && demonstration.steps[2].target.name==='登录','第 3 步是登录按钮');
    const library = path.join(base, 'state', 'loom', 'browser', 'demos', ws.id);
    // A first save that fails midway (library not writable) keeps the demo for a retry.
    fs.mkdirSync(library, { recursive: true, mode: 0o500 }); fs.chmodSync(library, 0o500);
    const libraryBefore = fs.readdirSync(library).sort().join(',');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:false,demo:demonstration})})`);
    // FT127-01 ①: nothing is stored or handed over before the review.
    await until(`[...document.querySelectorAll('.dialog')].some((d) => d.textContent.includes('演示步骤'))`, '停止后先弹「演示步骤」', 10000);
    ok(await ev(`!${ta}.value.includes('按这个演示做：')`), '检查之前不放进 Agent 输入框');
    ok(await ev(`document.querySelectorAll('.bw-demo-review .bw-demo-step').length === ${demonstration.steps.length} && document.querySelectorAll('.bw-demo-review .bw-demo-step')[${lastIndex}].classList.contains('off')`), '录制中删掉的那步在检查列表里仍是删除状态');
    const searchRow = await ev(`[...document.querySelectorAll('.bw-demo-review .bw-demo-step')].findIndex((li) => li.textContent.includes('填写') && li.textContent.includes('"演示"'))`);
    ok(searchRow >= 0 && await ev(`!document.querySelectorAll('.bw-demo-review .bw-demo-step')[${demonstration.steps.findIndex(s=>s.secret==='password')}].textContent.includes('改成变量')`), '普通输入可改成变量，密码已经是变量');
    await ev(`[...document.querySelectorAll('.bw-demo-review .bw-demo-step')[${searchRow}].querySelectorAll('button')].find((b) => b.textContent === '改成变量').click()`);
    await until(`document.querySelectorAll('.bw-demo-review .bw-demo-step')[${searchRow}].querySelector('.bw-demo-var')`, '出现变量名输入框');
    await ev(`(() => { const v = document.querySelectorAll('.bw-demo-review .bw-demo-step')[${searchRow}].querySelector('.bw-demo-var'); v.value = '2bad'; v.dispatchEvent(new Event('input')); })()`);
    const demoButton = (label) => `[...document.querySelectorAll('.dialog footer button')].find((b) => b.textContent === ${JSON.stringify(label)})`;
    await ev(`${demoButton('交给 Agent')}.click()`);
    await until(`document.querySelector('.dialog .error-text')?.textContent.includes('变量名')`, '变量名不合法时拦下');
    await ev(`(() => { const v = document.querySelectorAll('.bw-demo-review .bw-demo-step')[${searchRow}].querySelector('.bw-demo-var'); v.value = 'query'; v.dispatchEvent(new Event('input'));
      const n = document.querySelector('.dialog input[aria-label="演示名称"]'); n.value = '登录 [演示]*'; })()`);
    ok(await ev(`document.querySelectorAll('.bw-demo-review .bw-demo-step')[${searchRow}].textContent.includes('{{query}}')`), '步骤描述跟着变量名变');
    await shot('demo-review-1280');
    await ev(`${demoButton('交给 Agent')}.click()`);
    await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('演示交付失败'))`, '演示库写不进时提示失败');
    ok(await ev(`${recordBtn}.textContent === '重试交给 Agent'`) && fs.readdirSync(library).sort().join(',') === libraryBefore, '失败时演示保留待重试，演示库里没有半截文件');
    fs.chmodSync(library, 0o700);
    await ev(`${recordBtn}.click()`);
    const demoDraft=await until(`${ta}?.value.includes('按这个演示做：') && ${ta}.value`,'演示引用进入输入框',15000);
    const demoPaths=[...demoDraft.matchAll(/@(\/\S+)/g)].map(m=>m[1]);
    const mdPath=demoPaths.find(p=>p.endsWith('demo.md')),jsonPath=demoPaths.find(p=>p.endsWith('demo.json'));
    ok(mdPath && jsonPath && demoPaths.every(p=>p.startsWith(library + '/')), `demo.md/demo.json 在演示库（不在上传目录）：${demoPaths}`);
    const demoID = path.basename(path.dirname(jsonPath));
    const demoMD=fs.readFileSync(mdPath,'utf8'),demoJSON=fs.readFileSync(jsonPath,'utf8');
    ok(!demoMD.includes('demo-secret-148')&&!demoJSON.includes('demo-secret-148')&&demoJSON.includes('{{password}}'),'密码只记录变量占位');
    ok(demoJSON.includes('{{query}}') && !demoJSON.includes('"演示"') && !demoJSON.includes('下载报表'), '检查时的改动生效：搜索词成了变量，删掉的步骤不在');
    ok(demoMD.includes(`argo browser replay 'demo:${demoID}'`)&&demoMD.includes('--from 3 --to 3')&&demoMD.includes("--var query=")&&demoJSON.includes('framePath'),'Markdown 用演示库的稳定引用，每步带等价命令');
    ok(await ev(`document.activeElement===${ta}`),'光标留在 Agent 输入框');
    await sleep(100);
    ok(!(fs.existsSync(path.join(HOME,'received.txt')) ? fs.readFileSync(path.join(HOME,'received.txt'),'utf8') : '').includes('按这个演示做：'),'没有自动发送演示');
    fs.copyFileSync(mdPath,path.join(SHOTS,'demo.md'));fs.copyFileSync(jsonPath,path.join(SHOTS,'demo.json'));
    await shot('demo-draft-1280'); await size(900);await shot('demo-draft-900');await size(1280);
    const missing=await cli('replay','demo:'+demoID);
    ok(missing.code===2 && missing.out.includes('缺少演示变量'),`缺变量退出 2，操作前失败：${missing.out}`);
    const replay=await cli('replay','demo:'+demoID,'--var','password=demo-secret-148','--var','query=演示');
    fs.writeFileSync(path.join(SHOTS,'replay-success.log'),replay.out);
    ok(replay.code===0 && replay.out.includes('第 3 步 点击 button 登录：完成'),`按演示库引用一条命令回放成功：${replay.out}`);
    ok(!replay.out.includes('demo-secret-148'),'回放输出没有明文密码');
    const byName=await cli('replay','demo:登录 [演示]*');
    ok(byName.code===2 && byName.out.includes('缺少演示变量'), `按名称引用（含 [ ] *）找到同一个演示：${byName.out}`);
    const otherWs=spawnSync(loomd,['browser','--workspace','no-such-ws','replay','demo:'+demoID,'--var','password=x','--var','query=y'],{env,encoding:'utf8'});
    ok(otherWs.status!==0, '别的工作区引用不到这个演示');
    renameDemoButton=true;
    const broken=await cli('replay',jsonPath,'--var','password=demo-secret-148','--var','query=演示');
    fs.writeFileSync(path.join(SHOTS,'replay-failure.log'),broken.out);
    ok(broken.code===1 && broken.out.includes('第 3 步 点击 button 登录 失败') && broken.out.includes('定位用了') && broken.out.includes('快照 diff') && !broken.out.includes('第 4 步'),`改名后准确停在第 3 步：${broken.out}`);
    renameDemoButton=false;
    // FT127-02 ②: the library from the ▾ beside ●.
    await ev(`${ta}.value = ''; ${ta}.dispatchEvent(new Event('input'))`);
    const libBtn = `(${macPane()}).bar.querySelector('[data-op="demoLibrary"]')`;
    const menuItem = (label) => `[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes(${JSON.stringify(label)}))`;
    await ev(`${libBtn}.click()`);
    await until(`${menuItem('登录 [演示]*')}`, '演示库列出这次的演示');
    await shot('demo-library-1280');
    await ev(`${menuItem('登录 [演示]*')}.click()`);
    await until(`${menuItem('交给当前 Agent')}`, '演示的操作');
    await ev(`${menuItem('交给当前 Agent')}.click()`);
    await until(`${ta}?.value.includes(${JSON.stringify(jsonPath)})`, '从演示库再交给 Agent');
    await ev(`${libBtn}.click()`);
    await until(`${menuItem('登录 [演示]*')}`, '再打开演示库');
    await ev(`${menuItem('登录 [演示]*')}.click()`);
    await until(`${menuItem('删除')}`, '删除入口');
    await ev(`${menuItem('删除')}.click()`);
    await until(`${demoButton('删除')}`, '删除前确认');
    await ev(`${demoButton('删除')}.click()`);
    await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已删除演示'))`, '删除完成');
    ok(!fs.existsSync(path.dirname(jsonPath)), '演示库里的文件已删除');
    const gone=await cli('replay','demo:'+demoID,'--var','password=x','--var','query=y');
    ok(gone.code!==0 && gone.out.includes('没有'), '删除后引用失效');
    await ev(`${ta}.value = ''; ${ta}.dispatchEvent(new Event('input'))`);
    // Command entry and automatic stop on tab changes.
    await ev(`(${macPane()}).focus(); __posts=[]; window.loom.command('browserDemo')`);
    await until(`__posts.some(m=>m.op==='record' && m.on===true && m.tab===${JSON.stringify(macTab)})`,'命令面板录制当前 CLI 页面');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:true,count:0})})`);
    await ev(`(${macPane()}).show(${JSON.stringify(firstCliPage)})`);
    await until(`__posts.some(m=>m.op==='record' && m.on===false)`,'切浏览器标签自动停止');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:false,demo:{version:1,url:demonstration.url,steps:[]}})})`);
    await ev(`(${macPane()}).show(${JSON.stringify(macTab)})`);

    // A separate browser tab has no visible Agent: copy references.
    await page.send('Browser.grantPermissions',{origin:BASE,permissions:['clipboardReadWrite','clipboardSanitizedWrite']});
    await ev(`(() => { const p=(${macPane()}); window.__demoAloneKey=p.key; __loom.term.unsplitPane(p.key); __loom.term.revealPane(p.key,{focus:true}); })()`);
    await until(`(${macPane()})?.frame().visible`,'独立浏览器标签可见');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:false,demo:demonstration})})`);
    // The review's 「复制」 stores it in the library and copies the reference.
    await until(`${demoButton('复制')}`, '检查演示');
    await ev(`${demoButton('复制')}.click()`);
    await until(`navigator.clipboard.readText().then(t=>t.includes('按这个演示做：'))`,'无可见 Agent 时复制引用');
    ok(await ev(`navigator.clipboard.readText().then(t=>t.includes('demo.md')&&t.includes('demo.json'))`),'剪贴板包含两份产物');
    await ev(`__posts=[];window.loom.command('browserDemo')`);
    await until(`__posts.some(m=>m.op==='record' && m.on===true)`,'独立窗格录制入口');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:true,count:0})})`);
    const alternate=await api('POST','/api/workspaces',{projectId:ws.projectId,name:'演示切换'});
    await ev(`__loom.switchWorkspace(${JSON.stringify(alternate.id)})`);
    await until(`__loom.app.wsId===${JSON.stringify(alternate.id)} && __posts.some(m=>m.op==='record' && m.on===false)`,'切工作区自动停止');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:false,demo:{version:1,url:demonstration.url,steps:[]}})})`);
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(`(${macPane()})?.frame().visible`,'恢复浏览器窗格');
    await ev(`__posts=[];window.loom.command('browserDemo')`);
    await until(`__posts.some(m=>m.op==='record' && m.on===true)`,'关闭前录制');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:true,count:0})})`);
    await ev(`__loom.term.closePane(__demoAloneKey)`);
    await until(`__posts.some(m=>m.op==='record' && m.on===false)`,'关闭窗格自动停止');
    await ev(`window.__lb(${JSON.stringify({type:'demo',ws:ws.id,tab:macTab,active:false,demo:{version:1,url:demonstration.url,steps:[]}})})`);

    // ---------- browser_ux: B-04 action text, B-01 ask-user as 「等你回答」 ----------
    console.log('browser_ux：顶部条写出动作；ask-user 进入「等你回答」、按标签判断正在看、通知定位到标签');
    const run = agent.agent.run;
    // Round 2: the pick and quote above handed the user's page to this Agent,
    // so --tab on it now works for exactly this run.
    let granted = null;
    for (let i = 0; i < 40; i++) {
      granted = await rcli('--tab', tab, 'snapshot');
      if (granted.code === 0) break;
      await sleep(100);
    }
    ok(granted.code === 0, `用户引用页面后该 Agent 可 --tab 操作：${granted.out.trim().split('\n')[0]}`);
    const own = await rcli('open', A.origin + '/demo-login');
    const runTab = /^(t\d+)\t/.exec(own.out)?.[1];
    ok(own.code === 0 && runTab, `Agent 打开自己的标签：${own.out.trim()}`);
    await until(`__loom.browser._debug.tabs.some((t) => t.id === ${JSON.stringify(runTab)})`, '页面收到 Agent 的标签');
    ok(await ev(`__loom.browser.showTab(${JSON.stringify(runTab)}, { run: ${JSON.stringify(run)}, focus: false })`), 'showTab 打开 Agent 的标签');
    // The Agent's activity may have opened its own pane (browserAutoOpen): use whichever shows the tab.
    const runPane = `[...__loom.browser._debug.panes.values()].find((p) => p.cur()?.id === ${JSON.stringify(runTab)} && p.frame().visible)`;
    await until(`${runPane}?.frame().visible && ${runPane}.cur()?.id === ${JSON.stringify(runTab)}`, '窗格显示 Agent 的标签');
    const userRef = /textbox "账号" \[ref=(e\d+)\]/.exec((await rcli('snapshot')).out)?.[1];
    ok((await rcli('fill', '@' + userRef, 'b04-user')).code === 0, `fill @${userRef}`);
    await until(`((${runPane})?.el.querySelector('.bw-agentbar .t')?.textContent || '').endsWith('正在填写：账号')`, 'B-04 顶部条写出「正在填写：账号」');
    await shot('b04-agentbar-fill-1280');
    const ask2 = rcli('ask-user', '请完成 SSO 登录', '--timeout', '600');
    await until(`!!(${activeAssist})`, 'B-01 协助条出现');
    let att = null;
    for (const end = Date.now() + 10000; Date.now() < end; await sleep(100)) {
      att = await api('GET', '/api/attention');
      if (att.waiting?.some((q) => q.run === run && q.kind === 'browser')) break;
    }
    const askQ = att?.waiting?.find((x) => x.run === run);
    ok(askQ?.kind === 'browser' && askQ.tab === runTab && askQ.question === '等你在浏览器里操作：请完成 SSO 登录' && askQ.terminal === agent.id,
      `B-01 /api/attention 把它列为等你回答，带标签：${JSON.stringify(askQ)}`);
    ok(att.agents.find((x) => x.run === run)?.state === 'waiting', 'B-01 Mac 壳的快照里 run 为 waiting');
    await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state === 'waiting' && __loom.app.agents.get(${JSON.stringify(run)})?.ask?.tab === ${JSON.stringify(runTab)}`, 'B-01 页面的 Agent 卡片为等你回答');
    await until(`![...document.querySelectorAll('.pane-head .bw-busy')].some((b) => b.textContent.includes('正在用浏览器'))`, 'B-01 不再显示「正在用浏览器」');
    const lastVisible = `(() => { const v = __posts.filter((m) => m.type === 'visibleAgents').at(-1); return v ? v.runs : null; })()`;
    await until(`(${lastVisible} || []).includes(${JSON.stringify(run)})`, 'B-01 标签在屏幕上：上报为正在看（壳不弹通知）');
    const shownPane = await ev(`${runPane}.key`);
    await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
    await until(`document.activeElement === __loom.term.paneOf(${JSON.stringify(agent.id)}).term.textarea`, '先显示 Agent 标签，浏览器是它同标签右侧的真实拆分窗格');
    ok(await ev(`__loom.term.unsplitPane(${JSON.stringify(shownPane)})`), '取消 Agent 旁的浏览器拆分');
    await ev(`__loom.term.focusTerminal(${JSON.stringify(agent.id)})`);
    await until(`__loom.term.paneOf(${JSON.stringify(agent.id)}).el.offsetParent !== null && !(${runPane}) && !(${lastVisible} || []).includes(${JSON.stringify(run)})`, 'B-01 切回终端标签后浏览器不再算正在看');
    await shot('b01-waiting-1280');
    ok(await ev(controlWhole), `三栏时授权按钮不被截断：${await ev(controlTexts)}`);
    await ev(`window.loom.attention({ ...${JSON.stringify({ ws: ws.id, run, terminal: agent.id, tab: runTab })}, hostID: __loom.activeHostID() })`);
    await until(`!!${runPane}`, 'B-01 点通知直接切到该标签');
    await ev(`[...((${activeAssist})?.querySelectorAll('button') || [])].find(x=>x.textContent==='完成').click()`);
    ok((await ask2).code === 0, 'B-01 完成后 ask-user 正常返回');
    await until(`__loom.app.agents.get(${JSON.stringify(run)})?.state !== 'waiting'`, 'B-01 完成后不再等你回答');
    att = await api('GET', '/api/attention');
    ok(!att.waiting.some((x) => x.run === run), 'B-01 完成后从「等你回答」移除');

    send({ type: 'revoke' , token: 'g_e2e_v142', reason: 'user' });
    await next('grantState');
    const q = new URLSearchParams({ ws: ws.id, tab: macTab, id: 'd99', epoch: hello.epoch, name: 'late.txt' });
    const late = await fetch(`${BASE}/api/browser/downloads?${q}`, { method: 'POST', headers: { Authorization: 'Bearer ' + token }, body: 'late' });
    const lateBody = await late.json();
    ok(late.status === 403 && lateBody.code === 'control_required', `撤销授权后不再接收 Agent 下载：${late.status} ${lateBody.error}`);
    ok(!fs.existsSync(path.join(path.dirname(want), 'late.txt')), '撤销后没有写入文件');
    const after = await cli('downloads');
    ok(after.code === 0 && after.out.includes('报表.csv'), '撤销后仍能列出已有下载（只读、本机）');
  } finally {
    clearInterval(beat);
    clearInterval(nativeHistoryBridge);
    while(nativeHistoryBridgeBusy)await sleep(10);
    await Promise.allSettled([...historyJobs]);
    if(historyFailure)throw historyFailure;
    onCommand = null;
  }

  }
  ok(errors.length === 0, '页面没有脚本异常' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  try { host?.close(); } catch { /* closed */ }
  if (chrome) await chrome.close?.();
  if (mac) await mac.close();
  if (fixtures) await fixtures.close();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  const remaining = [...recordOwned(env).keys()];
  if (remaining.length) { failed ||= new Error('测试进程清理未完成'); console.error('残留进程：', remaining); }
  else console.log('残留进程：无（按私有 XDG_STATE_HOME + PID/start token 核对）');
  if (!KEEP && !remaining.length) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo，浏览器 Agent）通过');
