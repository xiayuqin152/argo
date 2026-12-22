#!/usr/bin/env node
// FT68-02 + FT77-01 against a real loomd + ptyd. Browser tools on, phone
// tools off; the profile passes its own --permission-mode default. A fake
// Claude Code starts every server of its --mcp-config the way Claude Code
// does (the server's env over its own) and sends initialize, then writes an
// instructions record like Claude Code 2.1.289 (User + Project CLAUDE.md).
// Checked in the page: 会话信息 says 「浏览器 已连上 · 手机 未注册（设置里关闭）」
// with 「在设置中开启」 opening 设置 › 手机, 「权限 profile 自带（default）」, and
// the 规则文件 rows; after the project CLAUDE.md changes on disk, reopening
// marks it 「磁盘上已更新，Agent 用的是旧版」 and 「让它重读」 reaches the
// Agent through the message queue; once it Reads the file again the marks
// are gone (BG140-02). A rule file outside the workspace opens a read-only
// preview instead of the editor (BG140-01). 设置 › Agent › 主 Agent 提示词 shows,
// edits (409 when lead.md changed meanwhile) and resets lead.md after a
// backup; a Leader's 会话信息 says which prompt it carried (FT77-02).
// Private HOME, random ports.
//
//   node web/dev/e2e-agent-kit.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { HOOK_RELAY_SCRIPT, loomdBinary, recordOwned, sendAgentHookSync, shotsDir, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/loom-agent-kit');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-agent-kit-'));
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
const loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// kitcc: a launch (--session-id) logs its argv to $HOME/kitcc.log, starts each
// --mcp-config server and logs its initialize reply, writes the transcript,
// then appends every byte it reads to $HOME/kitcc-input.
fs.writeFileSync(path.join(BIN, 'kitcc'), `#!/usr/bin/env node
const fs = require('fs'), path = require('path'), { spawn } = require('child_process');
const args = process.argv.slice(2);
const val = (f) => { const i = args.indexOf(f); return i >= 0 ? args[i + 1] : ''; };
const log = (o) => fs.appendFileSync(path.join(process.env.HOME, 'kitcc.log'), JSON.stringify(o) + '\\n');
const resumed = !!val('--resume'); // 「重启并接原会话」 (FT52-02)
const sid = val('--session-id') || val('--resume');
if (sid) {
  spawn(${JSON.stringify(process.execPath)}, [${JSON.stringify(HOOK_RELAY_SCRIPT)}, ${JSON.stringify(loomd)}], { stdio: 'ignore' }).unref();
  log({ args });
  const servers = JSON.parse(val('--mcp-config') || '{"mcpServers":{}}').mcpServers;
  const children = {};
  for (const [name, s] of Object.entries(servers)) {
    const child = children[name] = spawn(s.command, s.args, { env: { ...process.env, ...(s.env || {}) }, stdio: ['pipe', 'pipe', 'ignore'] });
    let buf = '';
    child.stdout.on('data', (d) => {
      buf += d;
      for (let i; (i = buf.indexOf('\\n')) >= 0; buf = buf.slice(i + 1)) {
        const r = JSON.parse(buf.slice(0, i));
        if (r.id === 1) log({ initialized: name });
        else log({ reply: name, id: r.id, text: r.result?.content?.[0]?.text, isError: r.result?.isError });
      }
    });
    child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'kitcc', version: '1' } } }) + '\\n');
  }
  const cwd = process.cwd();
  const dir = path.join(process.env.HOME, '.claude', 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'));
  fs.mkdirSync(dir, { recursive: true });
  const files = [[path.join(process.env.HOME, '.claude', 'CLAUDE.md'), 'User'], [path.join(cwd, 'CLAUDE.md'), 'Project']]
    .map(([p, type]) => ({ path: p, type, content: fs.readFileSync(p, 'utf8') }));
  if (!resumed) fs.writeFileSync(path.join(dir, sid + '.jsonl'),
    JSON.stringify({ parentUuid: null, isSidechain: false, attachment: { type: 'instructions', files }, type: 'attachment', uuid: 'r1', timestamp: new Date().toISOString(), cwd, sessionId: sid }) + '\\n' +
    JSON.stringify({ parentUuid: 'r1', isSidechain: false, type: 'user', message: { role: 'user', content: '你好' }, uuid: 'u1', timestamp: new Date().toISOString(), cwd, sessionId: sid }) + '\\n' +
    JSON.stringify({ parentUuid: 'u1', isSidechain: false, type: 'assistant', message: { id: 'a1', role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '好的' }] }, uuid: 'a1', timestamp: new Date().toISOString(), cwd, sessionId: sid }) + '\\n');
  if (process.stdin.isTTY) process.stdin.setRawMode(true);
  // Asked to reread, it reads the whole project CLAUDE.md with Read, as
  // Claude Code records it (toolUseResult.file covering every line).
  let input = '', reread = false;
  process.stdin.on('data', (d) => {
    fs.appendFileSync(path.join(process.env.HOME, 'kitcc-input'), d);
    input += d;
    // Asked to show the project rules, it calls ui_open like Claude Code
    // calls an MCP tool (FT169-01): a relative path, from its directory.
    if (!children.opened && input.includes('打开项目规则') && children.argo_ui) {
      children.opened = true;
      children.argo_ui.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: 2, method: 'tools/call', params: { name: 'ui_open', arguments: { path: 'CLAUDE.md', line: 2 } } }) + '\\n');
      children.argo_ui.stdin.write(JSON.stringify({ jsonrpc: '2.0', id: 3, method: 'tools/call', params: { name: 'ui_preview', arguments: { path: 'report.html' } } }) + '\\n');
    }
    if (reread || !input.includes('请重新读取')) return;
    reread = true;
    const p = path.join(cwd, 'CLAUDE.md'), text = fs.readFileSync(p, 'utf8'), n = text.split('\\n').length;
    fs.appendFileSync(path.join(dir, sid + '.jsonl'),
      JSON.stringify({ type: 'assistant', message: { id: 'a2', role: 'assistant', content: [{ type: 'tool_use', id: 'read1', name: 'Read', input: { file_path: p } }] }, uuid: 'a2', timestamp: new Date().toISOString(), cwd, sessionId: sid }) + '\\n' +
      JSON.stringify({ type: 'user', message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'read1', content: text }] }, toolUseResult: { type: 'text', file: { filePath: p, content: text, numLines: n, startLine: 1, totalLines: n } }, uuid: 'u2', timestamp: new Date().toISOString(), cwd, sessionId: sid }) + '\\n' +
      JSON.stringify({ type: 'assistant', message: { id: 'a3', role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '已按新内容继续' }] }, uuid: 'a3', timestamp: new Date().toISOString(), cwd, sessionId: sid }) + '\\n');
    log({ reread: p });
  });
}
if (!sid) { // a Codex launch (no --session-id): only record what it is sent
  if (process.stdin.isTTY) process.stdin.setRawMode(true);
  process.stdin.on('data', (d) => fs.appendFileSync(path.join(process.env.HOME, 'kitcx-input'), d));
}
console.log('KITCC READY');
setInterval(() => {}, 1 << 30);
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
  gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'KitCC', engine: 'claude', command: 'kitcc', args: ['--permission-mode', 'default'] }, { name: 'KitCX', engine: 'codex', command: 'kitcc' }],
})), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(path.join(HOME, '.claude'), { recursive: true });
fs.mkdirSync(proj, { recursive: true });
fs.writeFileSync(path.join(HOME, '.claude', 'CLAUDE.md'), '# 全局规则\n');
fs.writeFileSync(path.join(proj, 'CLAUDE.md'), '# 项目规则\n不要动 proto\n');
fs.writeFileSync(path.join(proj, 'report.html'), '<!doctype html><title>火焰图分析</title><h1>火焰图分析</h1>');
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

let chrome = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function waitFor(fn, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    last = await fn();
    if (last) return last;
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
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
  await api('PUT', '/api/browser/settings', { agentTools: true });
  await api('PUT', '/api/phone/settings', { agentTools: false });
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'kit', [proj]);
  const first = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'KitCC', context: 'root:' + proj, cols: 100, rows: 30 });
  const RUN = first.agent.run;
  const logs = () => (fs.existsSync(path.join(HOME, 'kitcc.log')) ? fs.readFileSync(path.join(HOME, 'kitcc.log'), 'utf8').trim().split('\n').map((l) => JSON.parse(l)) : []);
  await waitFor(() => logs().some((l) => l.initialized === 'argo_browser'), '浏览器工具服务回复 initialize');
  ok(!logs().some((l) => l.initialized === 'argo_phone') && !logs()[0].args.join(' ').includes('argo_phone'), '手机工具没有注册');
  let lastKit = null;
  const kit = await waitFor(async () => { const k = lastKit = (await api('GET', `/api/agents/${RUN}?kit=1`)).kit; return k?.tools?.[0]?.state === 'connected' && k.rules?.length === 2 ? k : null; }, 'Argo 记下连上的工具和读入的规则文件')
    .catch((e) => { console.error(JSON.stringify(lastKit)); throw e; });
  ok(kit.permission.source === 'profile_low' && kit.permission.args === '--permission-mode default', '权限来源是 profile 自带的 --permission-mode default');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  const until = (js, msg, timeout = 15000) => waitFor(async () => { try { return await ev(js); } catch { return false; } }, msg, timeout);
  const shot = async (name) => { const s = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(SHOTS, `${name}.png`), Buffer.from(s.data, 'base64')); };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  const pane = `document.querySelector('.agent-session-pane')`;

  console.log('FT68-02：工具与权限');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(RUN)})`);
  await until(`${pane}?.querySelector('.kit-tools')?.textContent.includes('浏览器 已连上')`, '会话信息列出工具');
  await until(`${pane}.querySelector('.kit-tools').textContent === '浏览器 已连上 · 手机 未注册（设置里关闭）在设置中开启 · 界面 已连上'`, '三个工具的状态');
  ok(true, '「浏览器 已连上 · 手机 未注册（设置里关闭）」+「在设置中开启」·「界面 已连上」');
  ok(await ev(`${pane}.querySelector('.kit-perm').textContent`) === 'profile 自带（default）', '「权限 profile 自带（default）」');
  console.log('FT77-01：规则文件');
  const rows = await ev(`[...${pane}.querySelectorAll('.kit-rule')].map((r) => r.querySelector('.nm').textContent + ' | ' + r.querySelector('.sub').textContent.replace(/\\d\\d:\\d\\d/, 'hh:mm') + ' | ' + (r.querySelector('.kit-stale')?.textContent || ''))`);
  const size = (p) => fs.statSync(p).size;
  // Names are shortened like other paths: workspace-relative, else as is.
  ok(rows.length === 2 && rows[0].endsWith(`/.claude/CLAUDE.md | 用户 · ${size(path.join(HOME, '.claude', 'CLAUDE.md'))} B · 读入于 hh:mm | `) &&
    rows[1] === `proj/CLAUDE.md | 项目 · ${size(path.join(proj, 'CLAUDE.md'))} B · 读入于 hh:mm | `, `规则文件两行，类型 · 大小 · 读入时间：${JSON.stringify(rows)}`);
  await ev(`window.__opened = null; __loom.bus.on('open-path', (o) => { window.__opened = o; })`);
  // BG140-01: the user CLAUDE.md is outside the workspace: read-only preview, not the editor.
  await ev(`${pane}.querySelectorAll('.kit-rule')[0].click()`);
  await until(`document.querySelector('.dv-dialog')?.textContent.includes('# 全局规则')`, '工作区外的规则文件只读预览');
  ok(await ev(`document.querySelector('.dv-dialog .dv-sub').textContent.startsWith('只读 · 不在工作区内') && window.__opened === null`), '工作区外一行打开只读预览，不交给编辑器');
  await shot('01-preview');
  await ev(`document.querySelector('.dv-dialog').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`!document.querySelector('.dv-dialog')`, '关闭预览');
  await ev(`${pane}.querySelectorAll('.kit-rule')[1].click()`);
  ok(await ev(`window.__opened?.path`) === path.join(proj, 'CLAUDE.md'), '工作区内一行在编辑器里打开');
  await shot('01-kit');

  await ev(`${pane}.querySelector('.kit-enable').click()`);
  await until(`!document.getElementById('settings').hidden && document.querySelector('#settings [aria-selected="true"]')?.textContent.includes('手机')`, '打开 设置 › 手机');
  ok(true, '「在设置中开启」打开 设置 › 手机');
  await ev(`document.querySelector('.settings-page').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`document.getElementById('settings').hidden && !!${pane}?.offsetParent`, '关闭设置，会话信息还在');

  console.log('FT77-01：磁盘上改过');
  fs.writeFileSync(path.join(proj, 'CLAUDE.md'), '# 项目规则\n不要动 proto\n不要动 vendor\n');
  await ev(`__loom.term.closePane(${pane}.dataset.pane)`);
  await until(`!${pane}`, '关闭会话信息');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(RUN)})`);
  await until(`${pane}?.querySelectorAll('.kit-rule')[1]?.querySelector('.kit-stale')?.textContent === '磁盘上已更新，Agent 用的是旧版'`, '重新打开后标出磁盘上已更新');
  ok(!(await ev(`!!${pane}.querySelectorAll('.kit-rule')[0].querySelector('.kit-stale')`)), '没改过的文件不标');
  await shot('02-stale');
  await ev(`window.__q = []; { const f = window.fetch; window.fetch = (u, o) => { if (String(u).includes('/queue')) window.__q.push(o?.body); return f(u, o); }; }`);
  await ev(`${pane}.querySelector('.kit-reread').click()`);
  const sent = JSON.parse(await until(`window.__q[0]`, '「让它重读」发出排队请求'));
  ok(sent.when === 'auto' && sent.submit === true && sent.source === 'rules', '走普通队列（when auto：忙时排队，不插话）');
  const want = `${path.join(proj, 'CLAUDE.md')} 已更新，请重新读取并按新内容继续`;
  await waitFor(async () => {
    const input = fs.existsSync(path.join(HOME, 'kitcc-input')) ? fs.readFileSync(path.join(HOME, 'kitcc-input'), 'utf8') : '';
    if (input.includes(want)) return true;
    const q = await api('GET', `/api/agents/${RUN}/queue`);
    return (q.items || []).some((i) => i.text === want);
  }, '「让它重读」进了 Agent 的消息队列或已发给它');
  ok(true, '「让它重读」经消息队列发给 Agent');
  // BG140-02: once it has read the file again, the marks are gone.
  await waitFor(() => logs().some((l) => l.reread), 'Agent 用 Read 重读了文件');
  await ev(`__loom.term.closePane(${pane}.dataset.pane)`);
  await until(`!${pane}`, '关闭会话信息');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(RUN)})`);
  await until(`${pane}?.querySelectorAll('.kit-rule').length === 2 && !${pane}.querySelector('.kit-stale') && !${pane}.querySelector('.kit-reread')`, 'Agent 重读后不再标已更新');
  ok(true, 'Agent 重读后「磁盘上已更新」「让它重读」消失');

  console.log('FT77-03：仓库只有 CLAUDE.md 时启动 Codex');
  const item = (label) => `[...document.querySelectorAll('[role^=menuitem]')].find((b) => b.dataset.itemLabel?.includes(${JSON.stringify(label)}))`;
  await ev(`__loom.term.openAddMenu()`);
  await until(`!!(${item('启动 Codex 时附上 CLAUDE.md')}) && [...document.querySelectorAll('.menu *')].some((e) => e.textContent === '这个仓库的规则只写在 CLAUDE.md，Codex 不会读')`, '＋ 菜单提示这个仓库只有 CLAUDE.md');
  ok(await ev(`${item('启动 Codex 时附上 CLAUDE.md')}.getAttribute('aria-checked') === 'false'`), '＋ 菜单：「启动 Codex 时附上 CLAUDE.md」，默认不勾，说明「这个仓库的规则只写在 CLAUDE.md，Codex 不会读」');
  await ev(`${item('启动 Codex 时附上 CLAUDE.md')}.click()`);
  await until(`${item('启动 Codex 时附上 CLAUDE.md')}?.getAttribute('aria-checked') === 'true'`, '勾上「附上」，菜单不关');
  await shot('03-codex-attach');
  await ev(`${item('KitCX')}.click()`);
  const attachText = `这个仓库的规则写在 ${path.join(proj, 'CLAUDE.md')}（CLAUDE.md，Codex 不会自动读）。先读这些文件，在这个会话里照着做。`;
  await waitFor(() => fs.existsSync(path.join(HOME, 'kitcx-input')) && fs.readFileSync(path.join(HOME, 'kitcx-input'), 'utf8').includes(attachText), 'Codex 第一条消息请它先读 CLAUDE.md', 30000);
  ok(true, '勾选后启动的 Codex 第一条消息请它先读 CLAUDE.md');
  const rule = path.join(proj, 'CLAUDE.md'); // readonly: two tasks may share the checkout (no writer)
  const started = spawnSync(loomd, ['task', 'start', '--cli', 'KitCX', '--autonomy', 'readonly', '--name', '看规则', '-w', proj, '看一下这个仓库'], { env, encoding: 'utf8', timeout: 30000 });
  const lines = started.stdout.trim().split('\n');
  ok(started.status === 0 && /^t\S+$/.test(lines[0]) && lines[2] === `提示：这个仓库的规则只写在 CLAUDE.md，Codex 不会读；可以用 --with ${rule} 附上`, `task start 派给 Codex：第一行仍是 id，第三行提示 --with：${JSON.stringify(lines)}`);
  const withRule = spawnSync(loomd, ['task', 'start', '--cli', 'KitCX', '--autonomy', 'readonly', '--name', '带规则', '-w', proj, '--with', rule, '看一下这个仓库'], { env, encoding: 'utf8', timeout: 30000 });
  ok(withRule.status === 0 && withRule.stdout.trim().split('\n').length === 2, `已经 --with 附上 CLAUDE.md 时不再提示：${JSON.stringify(withRule.stdout + withRule.stderr)}`);

  console.log('FT169-01：普通 Agent 用 ui_open 打开文件');
  await api('POST', `/api/agents/${RUN}/queue`, { text: '打开项目规则', submit: true, source: 'e2e' });
  const opened = await waitFor(() => logs().find((l) => l.reply === 'argo_ui' && l.id === 2), 'ui_open 的结果');
  ok(!opened.isError, `ui_open 在 Argo 文件标签打开，无需 VS Code：${opened.text}`);
  await until(`(() => { const input = document.querySelector('.file-view-pane[data-file="${path.join(proj, 'CLAUDE.md')}"] .file-source-input'); return !!input && input.selectionStart === input.value.indexOf('\\n') + 1 && input.selectionEnd === input.selectionStart; })()`, '项目规则在可编辑源文中定位到第 2 行');
  const previewed = await waitFor(() => logs().find((l) => l.reply === 'argo_ui' && l.id === 3), 'ui_preview 的结果');
  ok(!previewed.isError && previewed.text === `已在 Argo 中执行 preview：${path.join(proj, 'report.html')}`, `ui_preview 相对路径按 Agent 目录解析并完成：${previewed.text}`);
  await until(`document.querySelector('.file-view-pane iframe.artifact-frame')?.title === 'report.html'`, 'report.html 在文件标签预览');
  ok(true, 'report.html 在文件标签预览');
  await shot('03-ui-preview');

  console.log('FT77-02：主 Agent 提示词');
  const leadFile = path.join(base, 'config', 'loom', 'lead.md');
  const builtin = await api('GET', '/api/agents/lead-prompt');
  const openTeam = async () => {
    await ev(`__loom.bus.emit('run', 'settingsPanel')`);
    await until(`!!document.querySelector('#settings .settings-tab[data-cat="agent"]')`, '设置页');
    await ev(`document.querySelector('#settings .settings-tab[data-cat="agent"]').click()`);
  };
  await openTeam();
  const status = `document.querySelector('#settings .lead-status')`;
  await until(`${status}?.textContent === ${JSON.stringify(`内置 · ${builtin.chars} 字`)}`, '设置里显示内置提示词和字数');
  ok(true, `设置 › Agent：「内置 · ${builtin.chars} 字」`);
  const leadBtn = (label) => `[...document.querySelectorAll('#settings .lead-acts button')].find((b) => b.textContent === ${JSON.stringify(label)})`;
  const dlgBtn = (label) => `[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent === ${JSON.stringify(label)})`;
  await ev(`${leadBtn('编辑…')}.click()`);
  await until(`document.querySelector('.lead-dialog textarea')?.value === ${JSON.stringify(builtin.raw)}`, '编辑框里是内置原文（占位符未展开）');
  const mine = '小任务自己做，大任务用 {{loom}} task start 派出。';
  await ev(`{ const t = document.querySelector('.lead-dialog textarea'); t.value = ${JSON.stringify(mine)}; t.dispatchEvent(new Event('input', { bubbles: true })); }`);
  await ev(`${dlgBtn('保存')}.click()`);
  await until(`!document.querySelector('.lead-dialog') && ${status}.textContent.startsWith('已用 lead.md 替换 · ')`, '保存后显示已替换');
  ok(fs.readFileSync(leadFile, 'utf8') === mine, '保存写进 lead.md');
  // Changed on disk while the dialog is open: 保存 is refused, the file kept.
  await ev(`${leadBtn('编辑…')}.click()`);
  await until(`!!document.querySelector('.lead-dialog textarea')`, '再次打开编辑');
  const theirs = '别处改过的提示词：{{loom}} task wait';
  fs.writeFileSync(leadFile, theirs);
  await ev(`{ const t = document.querySelector('.lead-dialog textarea'); t.value = '覆盖'; t.dispatchEvent(new Event('input', { bubbles: true })); }`);
  await ev(`${dlgBtn('保存')}.click()`);
  await until(`document.querySelector('.lead-dialog .error-text')?.textContent.startsWith('lead.md 在你打开之后被改过')`, '打开后被改过：拒绝保存');
  ok(fs.readFileSync(leadFile, 'utf8') === theirs, '被拒绝的保存没有写文件');
  await ev(`${dlgBtn('取消')}.click()`);
  await until(`!document.querySelector('.lead-dialog') || !!${dlgBtn('放弃')}`, '取消编辑');
  if (await ev(`!!document.querySelector('.lead-dialog')`)) await ev(`${dlgBtn('放弃')}.click()`);
  await until(`!document.querySelector('.lead-dialog')`, '关闭编辑框');
  const custom = await api('GET', '/api/agents/lead-prompt');
  await until(`${status}.textContent === ${JSON.stringify(`已用 lead.md 替换 · ${custom.chars} 字`)}`, '冲突后重新读取');
  await ev(`document.querySelector('.settings-page').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`document.getElementById('settings').hidden`, '关闭设置');

  const lead = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'KitCC', context: 'root:' + proj, cols: 100, rows: 30, leader: true });
  await waitFor(async () => (await api('GET', `/api/agents/${lead.agent.run}?kit=1`)).kit?.lead, '主 Agent 的启动记录');
  await until(`__loom.app.agents.has(${JSON.stringify(lead.agent.run)})`, '页面列出主 Agent');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(lead.agent.run)})`);
  const leadLine = `document.querySelector('.agent-session-pane[data-run=${JSON.stringify(lead.agent.run)}] .kit-lead')`;
  await until(`${leadLine}?.textContent === ${JSON.stringify(`带了 Argo 主 Agent 提示词（自定义，${custom.chars} 字）`)}`, '主 Agent 会话信息写明带了哪份提示词');
  ok(logs().some((l) => l.args?.includes('--append-system-prompt') && l.args[l.args.indexOf('--append-system-prompt') + 1].includes('别处改过的提示词：') && !l.args.join(' ').includes('{{loom}}')), '主 Agent 启动时拿到的就是 lead.md（占位符已展开）');
  await shot('03-lead');

  await openTeam();
  await until(`!!${leadBtn('恢复内置')}`, '设置里有「恢复内置」');
  await ev(`${leadBtn('恢复内置')}.click()`);
  await until(`!!${dlgBtn('恢复内置')}`, '恢复前先确认');
  ok(fs.existsSync(leadFile), '确认之前不删除');
  await ev(`${dlgBtn('恢复内置')}.click()`);
  await until(`${status}.textContent === ${JSON.stringify(`内置 · ${builtin.chars} 字`)}`, '恢复后显示内置');
  const backups = fs.readdirSync(path.join(base, 'state', 'loom', 'lead-backups'));
  ok(!fs.existsSync(leadFile) && backups.length === 1 && fs.readFileSync(path.join(base, 'state', 'loom', 'lead-backups', backups[0]), 'utf8') === theirs, '恢复内置：先备份 lead.md 再删除');
  console.log('FT52-02：按旧设置启动的 Agent');
  // RUN started with the phone tools off; switch them on in 设置 › 手机.
  const drift = `document.querySelector('#settings .drift-row[data-tool="argo_phone"]')`;
  const dItem = `${drift}?.querySelector('.drift-item[data-run=${JSON.stringify(RUN)}]')`;
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!document.getElementById('settings').hidden`, '设置打开');
  await ev(`document.querySelector('#settings .settings-tab[data-cat="browser"]').click()`);
  await until(`!!document.querySelector('#settings [data-key="phoneAgentTools"]')`, '设置 › 手机');
  ok(await ev(`!${drift} || ${drift}.hidden`), '开关没动过：没有「按旧设置启动」一行');
  await ev(`document.querySelector('#settings [data-key="phoneAgentTools"]').click()`);
  const listed = (await api('GET', '/api/agents/tool-drift')).agents;
  await until(`${drift}?.querySelector('.drift-toggle')?.textContent === ${JSON.stringify(`当前有 ${listed.length} 个 Agent 是按旧设置启动的`)}`, '切换后开关下方出现「当前有 N 个 Agent 是按旧设置启动的」');
  ok(listed.some((a) => a.run === RUN), `打开手机工具后，之前启动的 Agent 都算按旧设置（${listed.length} 个）`);
  // 会话信息 says so too, with the same restart.
  await ev(`document.querySelector('.settings-page').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`document.getElementById('settings').hidden`, '关闭设置');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(RUN)})`);
  const runPane = `document.querySelector('.agent-session-pane[data-run=${JSON.stringify(RUN)}]')`;
  await until(`${runPane}?.querySelector('.kit-tools')?.textContent.includes('手机 未注册（设置已开启，新启动的 Agent 才有）') && ${runPane}.querySelector('.kit-restart')?.textContent === '重启并接原会话'`, '会话信息：手机 未注册（设置已开启）+「重启并接原会话」');
  ok(true, '会话信息的工具行带「重启并接原会话」');
  await ev(`window.loom.command('settingsPanel')`);
  await until(`!document.getElementById('settings').hidden`, '再打开设置');
  await ev(`document.querySelector('#settings .settings-tab[data-cat="browser"]').click()`);
  await until(`!!${drift}?.querySelector('.drift-toggle')`, '设置 › 手机仍列出');
  await ev(`${drift}.querySelector('.drift-toggle').click()`);
  await until(`${dItem}?.querySelector('.drift-note')?.textContent === '启动时没有手机工具' && !!${dItem}.querySelector('.drift-restart')`, '点开列出名字，空闲的带「重启并接原会话」');
  await shot('05-drift');
  // The list is shown; before the click the Agent starts a turn.
  const launchesBefore = logs().filter((l) => l.args).length;
  const m = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', RUN, 'manifest.json'), 'utf8'));
  const sendHook = (name) => sendAgentHookSync(env.XDG_STATE_HOME, RUN, { hook_event_name: name, session_id: m.root_session_id }, 15000);
  ok(sendHook('UserPromptSubmit').status === 0, '这一轮开始（UserPromptSubmit）');
  await until(`!${dItem}.querySelector('.drift-restart') && ${dItem}.querySelector('.drift-why')?.textContent.startsWith('正在运行这一轮')`, '列表显示后 Agent 变 Working：按钮换成原因');
  ok(logs().filter((l) => l.args).length === launchesBefore, 'Working 中没有重启');
  await shot('06-drift-working');
  sendHook('Stop');
  await until(`!!${dItem}?.querySelector('.drift-restart')`, '这一轮结束，按钮回来');
  await ev(`${dItem}.querySelector('.drift-restart').click()`);
  const relaunch = await waitFor(() => logs().filter((l) => l.args).slice(launchesBefore).find((l) => l.args.includes('--resume')), '重启后的新进程');
  ok(relaunch.args[relaunch.args.indexOf('--resume') + 1] === m.root_session_id && relaunch.args.join(' ').includes('argo_phone'), '接着同一个会话，这次带上了手机工具');
  await until(`!${dItem}`, '重启过的 Agent 不再列出');
  ok(true, '重启过的 Agent 不再列出');
  await ev(`document.querySelector('.settings-page').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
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
console.log('E2E（FT68-02 工具与权限 + FT77-01 规则文件，真实 Argo）通过');
