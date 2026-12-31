#!/usr/bin/env node
// Real-Chromium regression checks for the Web UI audit fixes (audit #1–#15)
// against a real loomd + ptyd with a private HOME/XDG, random ports and the
// fake Agent CLI below. Never touches a running Loom/Orca or the user's config.
//
//   node web/dev/e2e-webui-audit.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--only 1,3] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { fakeCLI, loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { trackPageErrors } from './page-errors.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-webui-audit-shots');
const ONLY = opt('--only') ? opt('--only').split(',') : null;
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-webui-audit-'));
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
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), NO_PROXY: '127.0.0.1' });
let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// A Claude stand-in: each line typed into it reports the next hook through `loomd hook`.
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
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });
const repoA = path.join(HOME, 'projA', 'svc-api');
const repoB = path.join(HOME, 'projA', 'svc-web');
for (const p of [repoA, repoB]) { fs.mkdirSync(p, { recursive: true }); spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: p, env }); fs.writeFileSync(path.join(p, 'README.md'), 'hi\n'); }

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
let chrome = null;
let failed = null;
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
  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const pageErrors = trackPageErrors(page, { console: false });
  const errors = pageErrors.errors;
  await pageErrors.enable();
  const ev = (js) => page.evaluate(js);
  const resize = (w, h) => page.send('Emulation.setDeviceMetricsOverride', { width: w, height: h, deviceScaleFactor: 1, mobile: false });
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
  const mouse = async (x, y, count = 1) => {
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', clickCount: count });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount: count });
    await sleep(150);
  };
  const click = async (sel, count = 1) => {
    const p = await ev(`(() => { const e = ${sel}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
    if (!p) throw new Error('找不到元素：' + sel);
    await mouse(p.x, p.y, count);
  };
  const KEYS = { Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, Backspace: 8 };
  const key = async (k, mods = {}) => {
    const m = (mods.alt ? 1 : 0) | (mods.ctrl ? 2 : 0) | (mods.shift ? 8 : 0);
    const vk = KEYS[k] || k.toUpperCase().charCodeAt(0);
    const code = KEYS[k] ? k : 'Key' + k.toUpperCase();
    const text = !(mods.ctrl || mods.alt) && k.length === 1 ? k : k === 'Enter' ? '\r' : undefined;
    await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: m, text });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: m });
    await sleep(120);
  };
  const type = async (s) => { await page.send('Input.insertText', { text: s }); await sleep(80); };
  const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
  const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.trim().includes(${JSON.stringify(text)}))`;
  const load = async () => {
    const previousDocument = await ev('performance.timeOrigin');
    await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
    await until(`performance.timeOrigin !== ${previousDocument} && document.documentElement?.dataset.ready === '1'`, '新文档页面就绪', 30000);
  };
  const ctx = { api, ev, until, shot, click, key, type, q, byText, resize, load, sleep, page, repoA, repoB, errors, mouse, run };
  let project = null;
  const ensureProject = async () => { project ||= await api('POST', '/api/projects', { name: 'Demo', path: repoA }); return project; };
  // Scenarios share one project; the ones that count tabs/panes start from no terminals.
  const resetTerminals = async () => {
    const p = await ensureProject();
    for (const t of (await api('GET', '/api/terminals?ws=' + p.workspace.id)) || []) await api('DELETE', '/api/terminals/' + t.id).catch(() => {});
  };
  Object.assign(ctx, { ensureProject, resetTerminals });
  const scenarios = [];
  const scenario = (id, title, fn) => scenarios.push({ id: String(id), title, fn });

  // ---------- #1 零项目首屏 ----------
  scenario(1, '#1 零项目首屏：只有「新建项目」一个出口，没有死按钮', async () => {
    const { ev, load, click, q, until, key, shot, resize } = ctx;
    await resize(1440, 900); await load();
    ok(await ev(`!!${q('.ctx-empty .no-project')} && ${q('#code')}.hidden`), '零项目时只有中间区一份空状态，右栏不渲染');
    ok(await ev(`document.body.innerText.includes('还没有项目') && !document.body.innerText.includes('这个工作区没有可用目录') && !document.body.innerText.includes('添加仓库')`), '不再出现「没有可用目录」「添加仓库」死入口');
    ok(await ev(`document.querySelectorAll('.btn.primary').length === 1`), '页面上只有一个「新建项目」主按钮');
    await shot('01-zero-project-1440');
    await click(q('.ctx-empty .no-project .btn')); await until(`!!${q('#np-name')}`, '中间区空状态打开新建项目对话框');
    await key('Escape'); await until(`!${q('#np-name')}`, '对话框关闭');
    await ev(`window.loom.command('newTerminal')`);
    await key('p', { ctrl: true, shift: true });
    await until(`!!document.querySelector('.palette li, [role=option]')`, '命令面板');
    const titles = await ev(`[...document.querySelectorAll('.palette li, [role=option]')].map((e) => e.innerText.split('\\n')[0])`);
    ok(!titles.some((t) => /新建终端|新 Agent|审阅|拆分|关闭终端|聚焦终端|打开端口|常用命令|编辑器/.test(t)), `命令面板不再列出依赖工作区的命令：${titles.join(' / ')}`);
    ok(titles.some((t) => t.includes('新建项目')), '命令面板保留「新建项目」');
    await key('Escape');
    await resize(900, 700); await sleep(200); await shot('01-zero-project-900');
    // 有项目后恢复显式选择的编辑器布局，且不改写用户保存的布局。
    await ev(`import('/js/file-explorer.js').then((m) => m.setRightPanel('editor'))`);
    await ctx.ensureProject();
    await resize(1440, 900); await load();
    await until(`!${q('#code')}.hidden`, '有项目后右栏恢复显示', 15000);
    ok(await ev(`!${q('#code')}.classList.contains('collapsed')`), '恢复保存的 1440 展开布局');
  });

  // ---------- #3 VS Code 未安装 ----------
  scenario(3, '#3 VS Code 后台安装：状态/失败重试，无手动命令', async () => {
    const { ev, load, click, q, byText, until, shot, resize, api, key } = ctx;
    const health = await api('GET', '/api/health');
    if (health.vscode) { console.log('  - 本机已安装 VS Code，跳过'); return; }
    ok(['idle', 'downloading', 'installing', 'failed'].includes(health.installations?.vscode?.state), `health 返回安装状态：${JSON.stringify(health.installations?.vscode)}`);
    ok(!('vscodeHint' in health), 'health 不再返回手动安装命令');
    await ctx.ensureProject();
    await resize(1440, 900); await load();
    await until(`!!${q('.vscode-missing .dependency-install')}`, '右栏安装状态');
    ok(await ev(`!document.querySelector('.code-frame iframe[src]')`), '依赖未就绪时不创建编辑器 iframe');
    ok(await ev(`document.querySelector('.vscode-missing').innerText.includes('VS Code') && !/argo.*install|复制安装命令|重新检测/.test(document.querySelector('.vscode-missing').innerText)`), '显示真实中文安装状态，没有手动命令');
    if (health.installations.vscode.state === 'failed') {
      await until(`document.querySelector('.vscode-missing').innerText.includes('VS Code 安装失败')`, '安装失败原因');
      ok(await ev(`!!${byText('.vscode-missing .btn', '重试')}`), '失败提供重试按钮');
    }
    await shot('03-editor-install-1440');
    await key('e', { ctrl: true, shift: true }); await sleep(400);
    ok(await ev(`!!${q('.vscode-missing .dependency-install')} && !document.querySelector('.code-frame iframe[src]')`), '专注模式显示同一安装状态，不创建 iframe');
    await shot('03-editor-install-focus');
    await key('e', { ctrl: true, shift: true });
    await resize(900, 700); await sleep(200); await shot('03-editor-install-900');
  });

  // ---------- #2 辅助 socket 失败不污染连接状态 ----------
  scenario(2, '#2 watch 订阅失败：状态栏仍是「已连接」，只在索引处标注', async () => {
    const { ev, load, until, shot, resize, page, sleep, ensureProject } = ctx;
    await ensureProject();
    // Stand-in for a host whose file watcher cannot start: the window socket is
    // the real one, but loomd's answer to the "watch" subscription is an error
    // frame (`unavailable`: the host cannot watch; `overflow`: it fell behind,
    // which the page retries on its own three-attempt cycle).
    const inject = (code) => page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
      const Orig = window.WebSocket;
      window.WebSocket = new Proxy(Orig, { construct(T, a) {
        const ws = new T(...a);
        if (!/\\/api\\/events/.test(String(a[0]))) return ws;
        const send = ws.send.bind(ws);
        ws.send = (data) => {
          let m = null; try { m = JSON.parse(data); } catch { /* not a frame */ }
          if (!m || m.type !== 'subscribe' || m.src !== 'watch') return send(data);
          setTimeout(() => ws.dispatchEvent(new MessageEvent('message', { data: JSON.stringify({ src: 'watch', ws: m.ws, sub: m.sub, type: 'error', code: ${JSON.stringify(code)}, error: '文件监听不可用' }) })), 20);
        };
        return ws;
      } });
    })()` });
    const status = () => ev(`document.querySelector('#statusbar').innerText.replace(/\\n/g, ' ')`);
    for (const [code, expect] of [['unavailable', '文件监听不可用'], ['overflow', '文件监听已断开']]) {
      const { identifier } = await inject(code);
      await resize(1440, 900); await load();
      await until(`document.querySelector('#statusbar').innerText.includes(${JSON.stringify(expect)})`, `状态栏出现「${expect}」`, 15000);
      await sleep(code === 'overflow' ? 4000 : 1000);
      const text = await status();
      ok(text.includes('已连接') && !/重新连接|已停止|已断开 /.test(text.replace(expect, '')), `code ${code}：连接状态仍是「已连接」（${text}）`);
      ok(await ev(`!document.querySelector('#statusbar button.stopped')`), `code ${code}：没有「自动重连已停止 · 重连」按钮`);
      await shot(`02-watch-${code}-1440`);
      await resize(900, 700); await sleep(200); await shot(`02-watch-${code}-900`);
      await page.send('Page.removeScriptToEvaluateOnNewDocument', { identifier });
    }
  });

  // ---------- #5 快捷键标签 ----------
  scenario(5, '#5 命令面板方向键标签', async () => {
    const { ev, load, until, shot, resize, key, type, ensureProject } = ctx;
    await ensureProject(); await resize(1440, 900); await load();
    await key('p', { ctrl: true, shift: true });
    await until(`!!document.querySelector('.palette li, [role=option]')`, '命令面板');
    await type('上一条命令');
    await until(`[...document.querySelectorAll('.palette li, [role=option]')].some((e) => e.innerText.includes('跳到上一条命令'))`, '过滤出命令');
    const label = await ev(`[...document.querySelectorAll('.palette li, [role=option]')].find((e) => e.querySelector('.base')?.textContent === '跳到上一条命令（Agent 里是上一条用户消息）').querySelector('kbd').textContent`);
    ok(label === 'Ctrl+Shift+↑', `快捷键标签为 ${label}`);
    await shot('05-keylabel-1440');
    await key('Escape');
  });

  // ---------- #6/#7 表单文案与重名工作区 ----------
  scenario(7, '#6/#7 新建项目/工作区的错误文案、重名工作区被拒绝', async () => {
    const { ev, load, until, shot, resize, click, type, q, byText, ensureProject, sleep } = ctx;
    await ensureProject(); await resize(1440, 900); await load();
    const errText = () => ev(`[...document.querySelectorAll('[role=dialog] .error-text')].map((e) => e.innerText).join('|')`);
    await click(q('#sidebar [aria-label=新建项目]')); await until(`!!${q('#np-name')}`, '新建项目对话框');
    await click(byText('footer .btn.primary', '创建'));
    await until(`document.querySelector('[role=dialog] .error-text')?.innerText`, '空名错误');
    ok((await errText()).includes('项目名称不能为空') && !(await errText()).includes('工作区'), `空项目名：${await errText()}`);
    await click(q('#np-name')); await type('坏路径'); await click(q('#np-path')); await type('/nonexistent/xyz');
    await click(byText('footer .btn.primary', '创建'));
    await until(`document.querySelector('[role=dialog] .error-text')?.innerText.includes('目录不存在')`, '目录不存在错误');
    ok(!/stat |no such file|根目录/.test(await errText()), `不露出英文系统错误：${await errText()}`);
    await shot('07-project-errors-1440');
    await click(byText('footer .btn', '取消'));
    await click(q('#sidebar .project-row .project-add')); await until(`!!${q('#nw-name')}`, '新建工作区对话框');
    await click(q('#nw-name')); await type('default'); await click(byText('footer .btn.primary', '创建'));
    await until(`document.querySelector('[role=dialog] .error-text')?.innerText.includes('已有同名工作区')`, '重名工作区被拒绝');
    await shot('07-duplicate-workspace-1440');
    await click(byText('footer .btn', '取消'));
    const list = await ctx.api('GET', '/api/workspaces');
    ok(list.filter((w) => w.name === 'default').length === 1, '没有产生第二个「default」工作区');
    await resize(900, 700); await sleep(200); await shot('07-duplicate-workspace-900');
  });

  // ---------- #9 无主题 Agent 标题带启动时间；退出后显示「已中断」 ----------
  scenario(9, '#9 无主题 Agent 标题附带启动时间，退出的 Agent 显示已中断', async () => {
    const { ev, load, until, shot, resize, api, sleep, ensureProject } = ctx;
    const p = await ensureProject();
    const cwd = repoA;
    const a = await api('POST', '/api/agents', { ws: p.workspace.id, cwd, profile: 'FakeClaude', context: 'root:' + cwd, cols: 100, rows: 30 });
    await resize(1440, 900); await load();
    const sel = `#sidebar .agent-row[data-id="agent:${a.id}"]`; // this scenario's own Agent, not one left by an earlier scenario
    const label = () => ev(`document.querySelector('${sel}')?.getAttribute('aria-label') || ''`);
    await until(`!!document.querySelector('${sel}')`, '侧栏出现 Agent 行');
    await until(`/^新会话 \\d\\d:\\d\\d，/.test(document.querySelector('${sel}')?.getAttribute('aria-label') || '')`, 'SessionStart 后的无主题标题已绘制');
    const first = await label();
    ok(/^新会话 \d\d:\d\d，/.test(first), `无类型主题带启动时间且没有日期：${first}`);
    await shot('09-agent-title-1440');
    // The fake Agent exits after it has read enough lines; keep feeding it until it does.
    const interrupted = async () => (await label()).includes('已中断');
    for (let i = 0; i < 12 && !(await interrupted()); i++) { await api('POST', `/api/terminals/${a.id}/input`, { data: 'x\r' }).catch(() => {}); await sleep(900); }
    await until(`(document.querySelector('${sel}')?.getAttribute('aria-label') || '').includes('已中断')`, '退出后显示已中断', 15000);
    await resize(900, 700); await sleep(200); await shot('09-agent-title-900');
  });

  // ---------- #8 侧栏计数不重复 ----------
  scenario(8, '#8 侧栏：数量只出现一次，折叠项目时保留等你回答提示', async () => {
    const { ev, load, until, shot, resize, api, click, q, sleep, ensureProject } = ctx;
    const p = await ensureProject();
    const cwd = repoA;
    const mk = () => api('POST', '/api/agents', { ws: p.workspace.id, cwd, profile: 'FakeClaude', context: 'root:' + cwd, cols: 100, rows: 30 });
    const a = await mk(); await mk();
    for (let i = 0; i < 2; i++) { await api('POST', `/api/terminals/${a.id}/input`, { data: 'x\r' }); await sleep(900); }
    await resize(1440, 900); await load();
    await until(`document.querySelectorAll('#sidebar .agent-row').length >= 2 && document.querySelector('.ws-row .needs-you')?.textContent === '1 等你回答'`, '两个 Agent 行，工作区行出现「等你回答」', 15000);
    ok(await ev(`!document.querySelector('#sidebar .agent-summary-row') && !document.querySelector('#sidebar [data-kind=agents]')`), '没有「N 个 Agent」分组头');
    ok(await ev(`!document.querySelector('.project-row .count-pill, .project-row .needs-you') && document.querySelector('.project-row').getAttribute('aria-label').includes('1 等你回答')`), '展开时项目行不重复显示徽标，无障碍标签保留待答数');
    const n = await ev(`document.querySelectorAll('#sidebar .agent-row').length`);
    ok(await ev(`document.querySelectorAll('.ws-card .ws-agents-toggle').length === 1 && document.querySelector('.ws-card .ws-agents-toggle span')?.textContent === '${n}'`), `数量只在工作区行出现一次（${n}）`);
    ok(await ev(`[...document.querySelectorAll('#sidebar .agent-row')].every((r) => r.getAttribute('aria-level') === '3')`), 'Agent 行直接挂在工作区下（aria-level 3）');
    await shot('08-sidebar-1440');
    await click(q('.ws-card .ws-agents-toggle')); await until(`document.querySelectorAll('#sidebar .agent-row').length === 0`, '点工作区 Agent 数量行箭头折叠 Agent');
    ok(await ev(`document.querySelector('.ws-row').getAttribute('aria-expanded') === 'false'`), '折叠状态写在工作区行上');
    await click(q('.ws-card .ws-agents-toggle')); await until(`document.querySelectorAll('#sidebar .agent-row').length === ${n}`, '再次展开');
    await click(q('.project-row'));
    await until(`!document.querySelector('#sidebar .ws-row') && document.querySelector('.project-row .needs-you')?.textContent === '1 等你回答'`, '折叠时待答数显示在项目行');
    ok(await ev(`!document.querySelector('.project-row .count-pill')`), '项目行只有「等你回答」徽标，没有总数');
    await click(q('.project-row'));
    await until(`document.querySelectorAll('#sidebar .agent-row').length === ${n}`, '展开项目后恢复全部会话');
    await resize(900, 700); await sleep(200); await shot('08-sidebar-900');
  });

  // ---------- #15 窗格边框 ----------
  scenario(15, '#15 单窗格无窗格头；拆分后无嵌套边框，只有 1px 分隔线和活动窗格高亮', async () => {
    const { ev, load, until, shot, resize, api, click, q, key, sleep, ensureProject } = ctx;
    await ctx.resetTerminals();
    const p = await ensureProject();
    await api('POST', '/api/terminals', { ws: p.workspace.id, cwd: repoA, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'bash', context: 'root:' + repoA });
    await resize(1440, 900); await load();
    await until(`document.querySelectorAll('.term-tabview:not([hidden]) .pane-term').length === 1`, '一个终端窗格');
    ok(await ev(`(() => { const h = document.querySelector('.term-tabview:not([hidden]).single .pane-term .pane-head'); return !!h && getComputedStyle(h).display === 'none'; })()`), '单个普通终端窗格不显示窗格头');
    await shot('15-single-1440');
    // 无窗格头时终端搜索条贴窗格顶部 6px（单窗格是无窗格头的情形）。
    await ev(`window.loom.command('terminalSearch')`);
    await until(`!!document.querySelector('.term-search')`, '搜索条打开');
    const lone = await ev(`(() => { const p = document.querySelector('.term-tabview:not([hidden]) .pane-term.focused'); const b = document.querySelector('.term-search').getBoundingClientRect(); const r = p.getBoundingClientRect(); return { top: Math.round(b.top - r.top), headless: p.classList.contains('headless') }; })()`);
    ok(lone.headless && lone.top === 6, `无窗格头时搜索条 top 为 6px（实际 ${lone.top}）`);
    await key('Escape'); await until(`!document.querySelector('.term-search')`, 'Esc 关闭搜索条');
    await click(q('[aria-label=窗格布局]')); await until(`!!document.querySelector('.menu [role=menuitem]')`, '窗格布局菜单');
    await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find(e=>e.textContent.startsWith('向右拆分'))`); await until(`document.querySelectorAll('.term-tabview:not([hidden]) .pane-term').length === 2`, '拆分出第二个窗格');
    await click(q('[aria-label=窗格布局]')); await until(`!!document.querySelector('.menu [role=menuitem]')`, '窗格布局菜单');
    await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find(e=>e.textContent.startsWith('向下拆分'))`); await until(`document.querySelectorAll('.term-tabview:not([hidden]) .pane-term').length === 3`, '再向下拆分');
    await sleep(500);
    const css = await ev(`(() => { const ps = [...document.querySelectorAll('.term-tabview:not([hidden]) .pane-term')]; const d = [...document.querySelectorAll('.term-tabview:not([hidden]) .pane-divider')];
      return { borders: ps.map((p) => getComputedStyle(p).borderTopWidth + '/' + getComputedStyle(p).borderRadius), heads: ps.map((p) => getComputedStyle(p.querySelector('.pane-head')).display),
        headless: ps.map((p) => p.classList.contains('headless')),
        names: ps.map((p) => p.querySelector('.nm').hidden), dirs: ps.map((p) => p.querySelector('.dir').hidden),
        dividers: d.map((x) => { const r = x.getBoundingClientRect(); return Math.min(r.width, r.height); }), pad: getComputedStyle(document.querySelector('.term-tabview:not([hidden])')).padding,
        focused: ps.map((p) => p.classList.contains('focused') ? getComputedStyle(p, '::after').height : null) }; })()`);
    ok(css.borders.every((b) => b === '0px/0px'), `窗格没有自己的边框和圆角：${css.borders}`);
    // Split panes always keep a head for their ✕ (feat/pane-close-button): the
    // pane that shows the directory hides the repeated program name; the
    // others have nothing else to show, so their compact head names the pane.
    ok(css.names.filter((hidden) => !hidden).length === 2 && css.names.filter(Boolean).length === 1, `只有显示目录的窗格隐藏重复的程序名，精简头写出窗格名：${css.names}`);
    ok(css.dirs.filter((x) => !x).length === 1, `相同的目录只在第一个窗格显示一次：${css.dirs}`);
    ok(css.headless.every((x) => !x) && css.heads.every((h) => h !== 'none'),
      `拆分后每个窗格都有窗格头（放小 ×），去重后没有信息的显示精简头：${css.headless} / ${css.heads}`);
    ok(css.dividers.length === 2 && css.dividers.every((w) => w === 1), `分隔线都是 1px：${css.dividers}`);
    ok(css.pad === '0px', '分屏容器没有外层 padding（无叠加外框）');
    ok(css.focused.filter(Boolean).length === 1 && css.focused.filter(Boolean)[0] === '1px', '只有活动窗格有 1px 高亮线');
    // 拆分后搜索条在窗格头下面，不盖住头上的小 ×。
    await ev(`window.loom.command('terminalSearch')`);
    await until(`!!document.querySelector('.term-search')`, '搜索条打开');
    const search = await ev(`(() => { const p = document.querySelector('.term-tabview:not([hidden]) .pane-term.focused'); const b = document.querySelector('.term-search').getBoundingClientRect(); const hd = p.querySelector('.pane-head').getBoundingClientRect(); return { below: b.top >= hd.bottom - 1, top: Math.round(b.top - hd.bottom) }; })()`);
    ok(search.below, `拆分后搜索条在窗格头下方（距头底 ${search.top}px）`);
    await key('Escape'); await until(`!document.querySelector('.term-search')`, 'Esc 关闭搜索条');
    // 右键仍可拆分和关闭这个窗格。
    const right = await ev(`(() => { const p = document.querySelector('.term-tabview:not([hidden]) .pane-term.focused'); const r = p.getBoundingClientRect(); p.querySelector('.xterm-host').dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: r.left + r.width / 2, clientY: r.top + 40 })); return true; })()`);
    ok(right, '已派发窗格右键');
    await until(`[...document.querySelectorAll('.menu [role^=menuitem]')].some((e) => e.textContent.includes('关闭终端'))`, '右键菜单', 5000);
    const items = await ev(`[...document.querySelectorAll('.menu [role^=menuitem]')].map((e) => e.textContent.trim())`);
    ok(items.some((t) => t.includes('向右拆分')) && items.some((t) => t.includes('向下拆分')) && items.some((t) => t.includes('关闭终端')), `右键保留拆分/关闭：${items.join(' / ')}`);
    await key('Escape'); await sleep(150);
    await shot('15-split-1440');
    await resize(900, 700); await sleep(400); await shot('15-split-900');
  });

  scenario(10, '#10 窄屏(<1000px)右栏默认收起，手动展开后保持；标签条溢出有「更多标签」', async () => {
    const { ev, load, until, shot, resize, api, click, q, key, sleep, ensureProject } = ctx;
    await ctx.resetTerminals();
    const p = await ensureProject();
    for (let i = 1; i <= 7; i++) await api('POST', '/api/terminals', { ws: p.workspace.id, cwd: repoA, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'shell-' + i, context: 'root:' + repoA });
    await resize(1440, 900); await load();
    await until(`document.querySelectorAll('.tabs .tab').length >= 7`, '至少 7 个标签');
    ok(await ev(`!document.querySelector('#code').classList.contains('collapsed')`), '1440 宽度右栏默认展开');
    await shot('10-wide-1440');
    await resize(900, 700); await load();
    await until(`document.querySelectorAll('.tabs .tab').length >= 7`, '窄屏下标签已渲染');
    ok(await ev(`document.querySelector('#code').classList.contains('collapsed')`), '900 宽度右栏默认收起');
    ok(await ev(`!!JSON.parse(localStorage.getItem('loom.ws.self.' + ${JSON.stringify(p.workspace.id)}) || '{}') && JSON.parse(localStorage.getItem('loom.ws.self.' + ${JSON.stringify(p.workspace.id)}) || '{}').codeHidden !== true`), '默认收起不写入已保存的布局');
    await sleep(300);
    ok(await ev(`!document.querySelector('.tab-more').hidden`), '标签条溢出时出现「更多标签」');
    await shot('10-narrow-900');
    await click(q('.tab-more'));
    await until(`document.querySelectorAll('.tbs [role="option"]').length >= 7`, '下拉列出全部标签');
    await shot('10-more-tabs-900');
    await ev(`document.querySelectorAll('.tbs [role="option"]')[0].click()`);
    await click(q('[aria-label="VS Code"].icon-btn'));
    await until(`!document.querySelector('#code').classList.contains('collapsed')`, '手动展开右栏');
    await shot('10-manual-expand-900');
    await ev(`document.activeElement?.blur?.()`); await key('b', { ctrl: true });
    await until(`document.querySelector('#code').classList.contains('collapsed')`, 'Ctrl+B 仍可收起');
  });

  scenario(12, '#12 没有关注仓库时，目录对话框不显示筛选框与已退役开关', async () => {
    const { ev, load, until, shot, resize, click, q, key, ensureProject } = ctx;
    await ensureProject(); await resize(1440, 900); await load();
    await click(q('#sidebar [aria-label=选择工作目录]')); await until(`!!document.querySelector('[role=dialog] .focus-empty')`, '目录对话框（尚未关注仓库）');
    ok(await ev(`!document.querySelector('[role=dialog] input[type=search]') && !document.querySelector('[role=dialog] .directory-retired')`), '没有关注仓库时不渲染筛选框与「显示已退役任务」');
    await shot('12-dirs-empty-1440');
    await key('Escape');
  });

  scenario(13, '#13 Web 浏览器窗格：「需要本地 Argo 客户端」只出现一次', async () => {
    const { ev, load, until, shot, resize, click, q, byText, ensureProject, sleep } = ctx;
    await ctx.resetTerminals();
    await ensureProject(); await resize(1440, 900); await load();
    await click(q('.tab-new')); await until(`!!${byText('.menu [role=menuitem]', '浏览器')}`, '新建菜单');
    await click(byText('.menu [role=menuitem]', '浏览器')); await until(`!!document.querySelector('.bw-start')`, '浏览器空态'); await sleep(500);
    const n = await ev(`(document.querySelector('.ctx-space:not([hidden])')?.innerText || document.body.innerText).split('需要本地 Argo 客户端').length - 1`);
    ok(n === 1, `「需要本地 Argo 客户端」在浏览器窗格内出现 ${n} 次`);
    await shot('13-browser-web-1440');
    await click(q('.tabs .tab[aria-selected="true"] .close')); await until(`document.querySelectorAll('.tabs .tab').length === 0`, '关闭浏览器标签，不影响后面的场景');
  });

  scenario(4, '#4 非 Mac：界面标注的快捷键在终端内真的可用（Ctrl+Alt+D 拆分）', async () => {
    const { ev, load, until, shot, resize, api, click, q, key, sleep, ensureProject } = ctx;
    await ctx.resetTerminals();
    const p = await ensureProject();
    await api('POST', '/api/terminals', { ws: p.workspace.id, cwd: repoA, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'bash', context: 'root:' + repoA });
    await resize(1440, 900); await load();
    await until(`document.querySelectorAll('.term-tabview:not([hidden]) .pane-term').length === 1`, '一个终端窗格');
    await click(q('[aria-label=窗格布局]'));
    await until(`!!document.querySelector('.menu [role=menuitem]')`, '窗格布局菜单');
    const title = await ev(`[...document.querySelectorAll('.menu [role=menuitem]')].find((e) => e.textContent.startsWith('向右拆分'))?.textContent || ''`);
    ok(title.includes('Ctrl+Alt+D') && !/\(Ctrl\+D\)/.test(title), `拆分按钮提示显示终端内可用的组合：${title}`);
    await key('Escape');
    await click(q('.term-tabview:not([hidden]) .xterm')); await sleep(300);
    ok(await ev(`!!document.activeElement.closest('.xterm')`), '焦点在终端内');
    await key('d', { ctrl: true, alt: true });
    await until(`document.querySelectorAll('.term-tabview:not([hidden]) .pane-term').length === 2`, '终端内 Ctrl+Alt+D 拆分出第二个窗格');
    await key('p', { ctrl: true, shift: true });
    await until(`!!document.querySelector('.palette li, [role=option]')`, '命令面板');
    const labels = await ev(`[...document.querySelectorAll('.palette li, [role=option]')].filter((e) => /向右拆分终端|关闭窗格/.test(e.innerText)).map((e) => e.querySelector('kbd')?.textContent)`);
    ok(labels.includes('Ctrl+Alt+D') && labels.includes('Ctrl+Alt+W'), `命令面板标签：${labels}`);
    await shot('04-palette-keys-1440');
    await key('Escape');
  });

  scenario(11, '#11 团队角色表：输入有最小宽度和 tooltip，窄屏两行布局，设置行距统一', async () => {
    const { ev, load, until, shot, resize, click, byText, ensureProject, sleep } = ctx;
    await ensureProject(); await resize(1440, 900); await load();
    await ev(`window.loom.command('settingsPanel')`);
    await until(`!!document.querySelector('.settings-tab[data-cat="agent"]')`, '设置导航');
    await click(`document.querySelector('.settings-tab[data-cat="agent"]')`);
    await until(`document.querySelectorAll('.role-table tbody tr').length > 0`, '角色表');
    await sleep(300);
    const m = () => ev(`(() => { const tr = document.querySelector('.role-table tbody tr'); const w = (s) => Math.round(tr.querySelector(s).getBoundingClientRect().width);
      const ds = tr.querySelector('td.ds input'), nm = tr.querySelector('td.nm input'), t = tr.getBoundingClientRect();
      return { nm: w('td.nm input'), cli: w('td.cli select'), au: w('td.au select'), title: nm.title, cliTitle: tr.querySelector('td.cli select').title, rowH: Math.round(t.height), dsTop: Math.round(ds.getBoundingClientRect().top - nm.getBoundingClientRect().top),
        rows: [...document.querySelectorAll('.set-row')].slice(0, 3).map((r) => Math.round(r.getBoundingClientRect().top)) }; })()`);
    const wide = await m();
    ok(wide.nm >= 90 && wide.cli >= 150 && wide.au >= 100, `1440 输入宽度 名称${wide.nm} CLI${wide.cli} 级别${wide.au}`);
    ok(wide.title.length > 0 && wide.cliTitle.length > 0, `输入带 tooltip：${wide.title} / ${wide.cliTitle}`);
    await shot('11-team-1440');
    await resize(900, 700); await sleep(400);
    const narrow = await m();
    ok(narrow.dsTop > 20, `900 宽度「用途」换到第二行（相对名称下移 ${narrow.dsTop}px）`);
    ok(narrow.nm >= 70 && narrow.cli >= 100, `900 输入宽度 名称${narrow.nm} CLI${narrow.cli}`);
    await shot('11-team-900');
  });

  // ---------- WOW-01/02 弹层首屏 ----------
  scenario(16, 'WOW-01/02 面板里没有字面量 null，弹层初始焦点不在 ×', async () => {
    const { ev, load, click, until, key, ensureProject, resize } = ctx;
    await resize(1440, 900); await ensureProject(); await load();
    // Visible text nodes that are only null/undefined/NaN (WOW-01: a native append of an empty child).
    const literals = () => ev(`(() => { const w = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT), bad = []; let n;
      while ((n = w.nextNode())) if (/^(null|undefined|NaN)$/.test(n.textContent.trim()) && n.parentElement?.offsetParent) bad.push(n.parentElement.className + '>' + n.textContent.trim());
      return bad; })()`);
    const active = () => ev(`(() => { const a = document.activeElement; return a ? (a.getAttribute('aria-label') || a.textContent.trim()).slice(0, 20) : ''; })()`);
    await ev(`window.loom.command('settingsPanel')`);
    await click(`document.querySelector('.settings-tab[data-cat="agent"]')`);
    await until(`document.querySelectorAll('.role-table tbody tr').length > 0 && document.querySelector('.lead-acts')?.children.length > 0`, '设置 › Agent：角色表和主 Agent 提示词');
    ok((await literals()).length === 0, `设置 › Agent 没有 null：${await literals()}`);
    await key('Escape');
    await ev(`window.loom.command('overview')`);
    await until(`!document.getElementById('overview').hidden && !!document.querySelector('.ov-summary .ov-count')`, '总览');
    ok((await literals()).length === 0, `总览头没有 null：${await literals()}`);
    await key('Escape');
    for (const [cmd, ready, start, what] of [
      // A fresh loomd has no transcript yet: WOW-08 renders the empty block,
      // which keeps the range switch; the panel still opens with focus on the
      // current range (WOW-02). Ready on the range button, which exists in both
      // the empty and populated states, not on .us-today (only with usage).
      ['usageStats', '.us-range-btn.on', '.us-range-btn.on', '用量统计：当前时间范围'],
      ['hostMonitor', '.monitor-panel .monitor-body *', '.monitor-tab[aria-selected="true"]', '监控：当前标签'],
      ['dailyDigest', '.dg-wrap', '.dg-range[data-range="today"]', '每日回顾：「今天」'],
    ]) {
      await ev(`window.loom.command(${JSON.stringify(cmd)})`);
      await until(`!!document.querySelector(${JSON.stringify(ready)})`, what);
      ok(await ev(`!!document.activeElement?.matches(${JSON.stringify(start)})`), `${what}是初始焦点（实际：${await active()}）`);
      await sleep(300);
      ok((await literals()).length === 0, `${what.split('：')[0]}没有 null：${await literals()}`);
      await key('Escape');
      await until(`!document.querySelector(${JSON.stringify(ready)})`, `${what} 关闭`);
    }
  });

  for (const s of [...scenarios].sort((a, b) => Number(a.id) - Number(b.id))) {
    if (ONLY && !ONLY.includes(s.id)) continue;
    console.log(s.title);
    await s.fn();
  }
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo）通过');
