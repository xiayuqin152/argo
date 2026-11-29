#!/usr/bin/env node
// U12 end-to-end check: a CLI the user starts by hand in a terminal (codex
// typed into a shell, no run, no queue) is an Agent target in every menu that
// picks Agents, not only in the sidebar:
//   - the composer's 多发 menu lists it and a multi-send reaches its terminal
//   - 「转给其他 Agent」 / 「引用给 Agent」 lists it and types the quote into it
//   - the rebase/merge badge menu's 让 Agent 解决 lists it and sends the task
//   - the drop overlay names it by its CLI, not 终端「…」
// Real loomd + ptyd with a private HOME/XDG and fake CLIs (no model call), a
// managed fake Claude as the composer's own Agent and a hand-started fake
// Codex in a plain shell, in Playwright Chromium and WebKit (the Mac shell's
// engine). Each engine runs in its own process with its own loomd.
//
//   node web/dev/e2e-manual-targets.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots <dir>] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const engineArg = opt('--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['webkit', 'chromium'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt('--shots', fs.mkdtempSync(path.join(os.tmpdir(), 'loom-manual-targets-shots-'))));
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (ENGINES.length > 1) {
  const shared = [...argv];
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  if (!argv.includes('--loomd')) shared.push('--loomd', loomdBinary(argv)); // built once for both
  let code = 0;
  for (const engine of ENGINES) {
    const args = shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a));
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}

const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-manual-targets-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const repo = path.join(HOME, 'repo');
for (const d of [HOME, BIN, repo, path.join(base, 'state'), path.join(base, 'config', 'loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}

// A rebase stopped on a conflict: the badge menu's 让 Agent 解决 needs one.
const git = (...a) => execFileSync('git', ['-c', 'user.name=fixture', '-c', 'user.email=fixture@example.com', ...a], { cwd: repo, encoding: 'utf8', env: { ...process.env, GIT_EDITOR: 'true' }, stdio: ['ignore', 'pipe', 'pipe'] });
const put = (text) => fs.writeFileSync(path.join(repo, 'a.txt'), text);
git('init', '-q', '-b', 'main'); put('base\n'); git('add', '-A'); git('commit', '-q', '-m', 'base');
git('checkout', '-q', '-b', 'feat'); put('feat\n'); git('commit', '-q', '-am', 'feat');
git('checkout', '-q', 'main'); put('main\n'); git('commit', '-q', '-am', 'main');
git('checkout', '-q', 'feat');
try { git('rebase', 'main'); } catch { /* the conflict is the point */ }
if (!fs.existsSync(path.join(repo, '.git', 'rebase-merge')) && !fs.existsSync(path.join(repo, '.git', 'rebase-apply'))) throw new Error('夹具没有停在 rebase 冲突上');

// A fake CLI that draws the prompt row the CLI's guard looks for, keeps the
// cursor on it and appends every byte it receives to $HOME/<log>.
const fake = (mark, banner, log) => `#!/usr/bin/env python3
import os, sys, termios, tty
log = os.path.join(os.environ['HOME'], ${JSON.stringify(log)})
fd = sys.stdin.fileno()
old = termios.tcgetattr(fd)
tty.setraw(fd)
sys.stdout.write('\\x1b[2J\\x1b[H' + ${JSON.stringify(banner)} + '\\r\\n' + ${JSON.stringify(mark)} + ' ')
sys.stdout.flush()
try:
  while True:
    b = os.read(fd, 65536)
    if not b or b'\\x03' in b: break
    with open(log, 'ab') as f: f.write(b)
finally:
  termios.tcsetattr(fd, termios.TCSADRAIN, old)
`;
fs.writeFileSync(path.join(BIN, 'fakecc'), fake('❯', 'Fake Claude Code', 'managed.in'), { mode: 0o755 }); // the managed Agent
fs.writeFileSync(path.join(BIN, 'codex'), fake('›', 'Fake Codex', 'manual.in'), { mode: 0o755 }); // typed by hand
const received = (name) => { try { return fs.readFileSync(path.join(HOME, name), 'utf8'); } catch { return ''; } };

const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|CLAUDE_CONFIG_DIR|CODEX_HOME)/.test(k) || /proxy/i.test(k)) delete env[k];
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/bash',
});
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakecc' }],
}), { mode: 0o600 });
trackTestEnv(env);

const bin = loomdBinary(argv, BIN);
const port = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
const owned = new Map();
let token = '', auth = null, ws = null;

async function until(fn, what, timeout = 30000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}）`);
}
const api = async (method, p, body) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

async function loadPlaywright() {
  for (const c of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}
async function launchEngine(pw, engine) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw new Error('WebKit 环境不可用：' + e.message.split('\n')[0]); }
  }
  const chrome = process.env.LOOM_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  return pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

let failed = null;
const results = [], errors = [];
let step = 0;
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push(msg);
  console.log('  ✓', msg);
}

async function runEngine(pw, engine) {
  console.log(`\n===== ${engine} =====`);
  const browser = await launchEngine(pw, engine);
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 1 });
  const page = await context.newPage();
  page.on('pageerror', (e) => errors.push(`${engine}: ${e.stack || e.message}`));
  // The fixture is no Codebase checkout and has no extcli: its badge and
  // path probes answer 4xx by design.
  const probe = (url) => /\/api\/stat\?|\/api\/ext\//.test(url || '');
  page.on('response', (r) => { if (r.status() >= 400 && !probe(r.url())) errors.push(`${engine} ${r.status()} ${r.url()}`); });
  page.on('console', (m) => { if (m.type() === 'error' && !/WebSocket/.test(m.text()) && !probe(m.location()?.url)) errors.push(`${engine} console: ${m.text()}`); });
  const ev = (js) => page.evaluate(js);
  const shot = async (name) => { const file = path.join(SHOTS, `${engine}-${String(++step).padStart(2, '0')}-${name}.png`); await page.screenshot({ path: file }); console.log('  📷', file); };
  const clickEl = async (js) => {
    const b = await ev(`(() => { const e = ${js}; if (!e) return null; e.scrollIntoView({ block: 'center' }); const r = e.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);
    if (!b) throw new Error('找不到元素：' + js);
    await page.mouse.click(b.x, b.y);
  };
  // The open menu's rows: label, sub line and checked state.
  const menuRows = () => ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].map((b) => ({ label: b.querySelector('.lbl')?.textContent || '', sub: b.querySelector('.sub')?.textContent || '', checked: b.getAttribute('aria-checked') }))`);
  const menuRow = (label, sub) => `[...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.querySelector('.lbl')?.textContent === ${JSON.stringify(label)}${sub === undefined ? '' : ` && b.querySelector('.sub')?.textContent === ${JSON.stringify(sub)}`})`;
  try {
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`, { waitUntil: 'load' });
    await until(() => ev(`document.documentElement?.dataset.ready === '1'`), '页面就绪', 40000);
    if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, null, { focus: true })`);
    await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws.id)}`), '测试工作区');

    // The composer's own Agent: a managed fake Claude. A plain shell next to
    // it runs codex by hand.
    const managed = await ev(`(async () => { const i = await __loom.term.newAgent('FakeClaude', ${JSON.stringify(repo)}); return { id: i.id, run: i.agent?.run }; })()`);
    ok(!!managed.run, '托管的 Agent 起来了');
    await until(() => ev(`__loom.app.agents.has(${JSON.stringify(managed.run)})`), '托管 Agent 的卡片到页面');
    const shell = await ev(`(async () => { const i = await __loom.term.newTerminal(${JSON.stringify(repo)}); return { id: i.id }; })()`);
    await sleep(800); // the shell's prompt
    // The terminal's login PATH is its own: the fake is run by its path, as a script the user keeps somewhere.
    await ev(`__loom.term.writeTo(${JSON.stringify(shell.id)}, ${JSON.stringify(path.join(BIN, 'codex') + '\r')})`);
    const screen = () => ev(`(() => { const b = __loom.term.paneOf(${JSON.stringify(shell.id)})?.term?.buffer?.active; if (!b) return ''; const out = []; for (let i = 0; i < b.length; i++) { const l = b.getLine(i); if (l) out.push(l.translateToString(true)); } return out.join('\\n').trim(); })()`);
    await until(() => ev(`__loom.term.paneOf(${JSON.stringify(shell.id)})?.isAgentPane === true`), '手动启动的 codex 被认成 Agent', 30000).catch(async (e) => { throw new Error(e.message + ' 终端画面：' + (await screen()) + ' unmanaged：' + (await ev(`JSON.stringify(__loom.app.terms.get(${JSON.stringify(shell.id)})?.unmanaged || null)`))); });
    ok(true, '手动启动的 codex 是 Agent 窗格（无 run）');
    ok(await ev(`!__loom.term.paneOf(${JSON.stringify(shell.id)}).agent`), '它没有托管的 agent（没有 run）');
    const manualName = await ev(`import('/js/agent-name.js').then((m) => m.displayName('terminal:' + ${JSON.stringify(shell.id)}))`);
    const manualCli = await ev(`import('/js/util.js').then((m) => { const u = __loom.app.terms.get(${JSON.stringify(shell.id)}).unmanaged; return m.cliLabel(u.name || u.engine); })`);
    ok(manualName.length > 0 && manualCli === 'Codex', `侧栏同名：${manualName}，CLI ${manualCli}`);
    await shot('agents');

    // 1. 多发: the composer of the managed Agent offers the hand-started CLI.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(managed.id)})`);
    await ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(managed.id)}, true, { focus: true }))`);
    const paneSel = `__loom.term.paneOf(${JSON.stringify(managed.id)}).el`;
    await until(() => ev(`!!${paneSel}.querySelector('.dq-input')`), '消息输入框');
    await until(() => ev(`(() => { const c = ${paneSel}.querySelector('.ms-to'); return !!c && !c.hidden; })()`), '多发按钮出现（有别的发送对象）');
    ok(true, '多发按钮在只有手动 CLI 可选时也出现');
    await clickEl(`${paneSel}.querySelector('.ms-to')`);
    await until(() => ev(`!!document.querySelector('.menu')`), '发送对象菜单');
    const rows = await menuRows();
    const manualRow = rows.find((r) => r.label === manualName);
    ok(!!manualRow && manualRow.sub.startsWith('Codex') && manualRow.checked === 'false', `发送对象里有手动 CLI：${JSON.stringify(manualRow)}`);
    ok(rows.some((r) => r.label.endsWith('（本 Agent）')), '本 Agent 仍在第一行');
    await clickEl(menuRow(manualName));
    await until(() => ev(`${paneSel}.querySelector('.ms-to').textContent.includes('发给 2 个')`), '已选 2 个发送对象');
    await page.keyboard.press('Escape');
    await page.locator(`.pane[data-pane="terminal:${managed.id}"] .dq-input`).fill('multi-send-marker-731');
    await page.keyboard.press('Enter');
    await until(() => ev(`/已发给 2 个/.test(${paneSel}.querySelector('.dq-last')?.textContent || '')`), '多发结果行', 30000);
    await until(() => received('manual.in').includes('multi-send-marker-731'), '手动 CLI 的终端收到多发的消息', 20000);
    ok(true, '多发的消息到了手动启动的 codex 的输入框');
    const detail = await ev(`[...${paneSel}.querySelectorAll('.ms-detail li')].map((l) => l.dataset.run + ':' + l.dataset.kind)`);
    ok(detail.includes(`terminal:${shell.id}:delivered`), `结果明细里手动 CLI 是「已送达」：${JSON.stringify(detail)}`);
    await shot('multi-send');

    // 2. 转给其他 Agent: from the managed Agent's terminal to the other ones.
    const QUOTE = 'quote-marker-5520';
    const offered = await ev(`import('/js/quote-to.js').then((m) => m.chooseQuoteTarget({ kind: 'terminal', label: '引用 · 1 行', title: ${JSON.stringify(QUOTE)}, text: ${JSON.stringify(QUOTE)} }, { ctx: __loom.app.ui.ctx, exclude: ${JSON.stringify(managed.id)}, x: 240, y: 240, title: '转给哪个 Agent' }).map((p) => p.id))`);
    ok(offered.includes(shell.id), `转给其他 Agent 的菜单列出手动 CLI：${JSON.stringify(offered)}`);
    const quoteRows = await menuRows();
    ok(quoteRows.some((r) => r.label === manualName), `菜单里用侧栏的名字：${manualName}`);
    await shot('quote-menu');
    await clickEl(menuRow(manualName));
    await until(() => received('manual.in').includes(QUOTE), '手动 CLI 的终端收到引用', 20000);
    ok(true, '引用的文字放进了手动启动的 codex 的输入框');
    await until(() => ev(`(document.querySelector('.toasts')?.textContent || '').includes(${JSON.stringify('已放进「' + manualName + '」的输入框')})`), '转发提示');
    ok(true, '提示里是它的名字');

    // 3. 让 Agent 解决: the rebase badge menu.
    await until(() => ev(`[...__loom.app.git.values()].some((g) => g.op)`), '页面读到 rebase 冲突', 30000);
    await until(() => ev(`!!document.querySelector('.git-op-badge')`), 'rebase 徽标');
    await clickEl(`[...document.querySelectorAll('.git-op-badge')].find((b) => b.offsetParent !== null)`);
    await until(() => ev(`!!document.querySelector('.menu')`), '冲突菜单');
    const gitRows = (await menuRows()).filter((r) => r.label === '让 Agent 解决');
    ok(gitRows.length === 2 && gitRows.some((r) => r.sub === manualName), `让 Agent 解决 列出托管 Agent 和手动 CLI：${JSON.stringify(gitRows)}`);
    await shot('git-op-menu');
    await clickEl(menuRow('让 Agent 解决', manualName));
    await until(() => /git rebase/.test(received('manual.in')) && received('manual.in').includes('a.txt'), '手动 CLI 的终端收到冲突任务', 20000);
    ok(true, '冲突任务（git rebase、a.txt）发到了手动启动的 codex');

    // 4. 拖文件: the overlay says which Agent takes the drop.
    const label = await ev(`(() => {
      const dt = new DataTransfer();
      dt.items.add(new File(['x'], 'a.txt', { type: 'text/plain' }));
      __loom.term.paneOf(${JSON.stringify(shell.id)}).el.dispatchEvent(new DragEvent('dragover', { dataTransfer: dt, bubbles: true, cancelable: true }));
      return document.querySelector('.drop-overlay .drop-label')?.textContent || '';
    })()`);
    ok(label.startsWith('松开发送给 Codex') && !label.includes('终端「'), `拖入的提示点名 CLI：${label}`);
    await shot('drop-overlay');
  } finally {
    await context.close().catch(() => {});
    await browser.close().catch(() => {});
  }
}

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')), 'argo token', 30000);
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8', timeout: 30000 }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 30000);
  for (const [pid, start] of recordOwned(env)) owned.set(pid, start);
  try { for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 1) owned.set(+m[1], ''); } catch { /* ptyd not listed yet */ }
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Manual targets', [repo], { focus: [repo] });
  const pw = await loadPlaywright();
  for (const engine of ENGINES) await runEngine(pw, engine);
  ok(errors.length === 0, '没有页面异常' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  const leftover = await stopOwned(owned, env);
  try { execFileSync(bin, ['stop'], { env, encoding: 'utf8', timeout: 30000 }); } catch { /* already gone */ }
  try { fs.closeSync(serverLog); } catch { /* ignore */ }
  if (failed) console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').slice(-3000));
  console.log(leftover.length ? '残留进程：' + leftover.join(',') : '残留进程：无');
  if (leftover.length) failed = failed || new Error('残留进程');
  if (!argv.includes('--keep') && !leftover.length) fs.rmSync(base, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（手动 Agent 目标）失败' : `E2E（手动 Agent 目标）通过（${ENGINES.join('、')}，${results.length} 项）`);
  process.exit(failed || errors.length ? 1 : 0);
}
