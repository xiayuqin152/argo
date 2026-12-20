#!/usr/bin/env node
// UD-02 against a real loomd + ptyd: an Agent that exits shows why on its
// sidebar row; killing ptyd ends a running Agent with end_reason
// ptyd_restart, and the session library's 「全部续接」 reopens it in its own
// run (and the restore bar stops offering it); while the same session is
// open by hand in an Argo terminal, 「全部续接」 says so and jumps there
// (BG44-01). UD-09: a fork made in the dialog that exits at once says
// 「没开始就结束」, and 「重试」 forks again with the same instruction in
// place of the failed one. FT47-04: an Agent killed by SIGKILL records the
// host's memory, is offered by 「全部续接」 with the memory now, and comes
// back in one terminal; every 「全部续接」 first confirms the re-cache cost
// (FT149-03). FT79-01: a turn ending with a question pins its
// row as 「在问你」 until its terminal is opened. FT99-02: a turn ending with
// ScheduleWakeup says when it continues instead of 「完成」. Private HOME,
// random ports.
//
//   node web/dev/e2e-end-reason.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv, disposeAll, finishResources } from './e2e-args.mjs';
import { processIdentity, signalIdentity } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/loom-end-reason');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-end-reason-'));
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
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

fs.writeFileSync(path.join(BIN, 'exitcc'), '#!/bin/sh\necho EXITING\nsleep 0.3\nexit 3\n', { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'sleepcc'), '#!/bin/sh\necho SLEEP-READY\nexec sleep 600\n', { mode: 0o755 });
// UD-09: exits 0 at once until $HOME/fork-ok exists; then stays up.
fs.writeFileSync(path.join(BIN, 'diecc'), '#!/bin/sh\necho DIE-START\n[ -e "$HOME/fork-ok" ] || exit 0\nexec cat > /dev/null\n', { mode: 0o755 });
// FT47-04: SIGKILLs itself on its first launch, sleeps on the next.
fs.writeFileSync(path.join(BIN, 'killcc'), '#!/bin/sh\necho KILL-START\nif [ ! -e "$HOME/killed-once" ]; then touch "$HOME/killed-once"; sleep 0.3; kill -9 $$; fi\nexec sleep 600\n', { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'ExitCC', engine: 'claude', command: 'exitcc' }, { name: 'SleepCC', engine: 'claude', command: 'sleepcc' },
    { name: 'DieCC', engine: 'other', command: 'diecc' }, { name: 'KillCC', engine: 'claude', command: 'killcc' }],
}), { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

let chrome = null;
let page = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const runtimeOf = (runID) => { try { return JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', runID, 'runtime.json'), 'utf8')); } catch { return null; } };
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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'ends', [proj]);
  const CTX = 'root:' + proj;
  const exiting = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'ExitCC', context: CTX, cols: 100, rows: 30 });
  const sleeping = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'SleepCC', context: CTX, cols: 100, rows: 30 });

  chrome = await launchChrome();
  page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  const terminalWrites = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  page.on('Network.requestWillBeSent', ({ request }) => {
    const url = new URL(request.url);
    if (url.origin === BASE && (request.method === 'DELETE' || (request.method === 'POST' && /^\/api\/agents\/[^/]+\/fork$/.test(url.pathname)))) terminalWrites.push({ method: request.method, path: url.pathname });
  });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Network.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  const until = (js, msg, timeout = 15000) => waitFor(async () => { try { return await ev(js); } catch (e) { return false; } }, msg, timeout);
  const shot = async (name) => { const s = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(SHOTS, `${name}.png`), Buffer.from(s.data, 'base64')); };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);

  console.log('侧栏：自己退出的 Agent 显示退出码');
  await waitFor(() => runtimeOf(exiting.agent.run)?.end_reason === 'exit', 'exitcc 记录 end_reason=exit');
  ok(runtimeOf(exiting.agent.run).exit_code === 3, 'runtime.json 记录 exit/3');
  await until(`document.querySelector('.t-row[data-id="agent:${exiting.id}"]')?.title?.includes('Agent 自己退出（退出码 3）')`, '侧栏行悬停显示「Agent 自己退出（退出码 3）」');
  ok(await ev(`document.querySelector('.t-row[data-id="agent:${exiting.id}"]').getAttribute('aria-label').includes('Agent 自己退出（退出码 3）')`), '侧栏行无障碍标签写明退出原因');
  ok(await ev(`!document.querySelector('.t-row[data-id="agent:${sleeping.id}"]').title.includes('退出码')`), '运行中的 Agent 没有结束原因');
  await shot('01-sidebar-exit');

  console.log('UD-09：分叉没开始就结束，「重试」用同样的上下文再分叉');
  const terms = () => api('GET', `/api/terminals?ws=${ws.id}`);
  const click = async (js) => {
    const r = await ev(`(() => { const e = ${js}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
    if (!r) throw new Error('找不到元素：' + js);
    for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: r.x, y: r.y, button: 'left', clickCount: 1 });
  };
  const hasMenuRetry = async (rowExpr) => {
    await ev(`(() => { const r = ${rowExpr}; r.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 80, clientY: 120 })); })()`);
    const found = await ev(`!![...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('用同样的上下文重试'))`);
    await ev(`import('/js/ui.js').then((m) => m.closeMenu())`);
    return found;
  };
  const triggerMenuRetry = async (rowExpr) => {
    await ev(`(() => { const r = ${rowExpr}; r.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: 80, clientY: 120 })); })()`);
    await until(`!![...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('用同样的上下文重试'))`, '右键菜单有「用同样的上下文重试」');
    await ev(`[...document.querySelectorAll('.menu button')].find((b) => b.textContent.includes('用同样的上下文重试')).click()`);
  };
  await ev(`__loom.switchContext(${JSON.stringify(CTX)})`);
  const srcPane = `document.querySelector('.pane[data-term="${sleeping.id}"]')`;
  await until(`${srcPane}?.querySelector('.fork-btn')`, '源 Agent 窗格有「分叉」按钮');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(sleeping.id)})`);
  await until(`${srcPane}.querySelector('.fork-btn').getBoundingClientRect().width > 0`, '源 Agent 窗格在屏幕上');
  await click(`${srcPane}.querySelector('.fork-btn')`);
  await until(`!!document.querySelector('.dialog #fork-prompt')`, '分叉对话框打开');
  await ev(`(() => { const p = document.getElementById('fork-prompt'); p.value = '查登录超时'; const c = document.getElementById('fork-cli'); c.value = 'DieCC'; c.dispatchEvent(new Event('change')); })()`);
  await click(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent === '分叉')`);
  const failedFork = await waitFor(async () => (await terms()).find((t) => t.agent?.profile === 'DieCC'), '分叉出的 DieCC 终端');
  await waitFor(() => runtimeOf(failedFork.agent.run)?.end_reason === 'exit', '分叉记录 end_reason=exit');
  const failedRow = `document.querySelector('.t-row[data-id="agent:${failedFork.id}"]')`;
  await until(`${failedRow}?.title?.includes('分叉没开始就结束了')`, '侧栏保留分叉的行并写明分叉没开始就结束了');
  const tip = await ev(`${failedRow}.title`);
  ok(/分叉没开始就结束了：运行(不到 1| \d+) 秒，还没有回复。原因：Agent 自己退出（退出码 0）/.test(tip), '悬停写明运行多久、还没有回复、原因：' + tip.split('\n').find((l) => l.startsWith('分叉')));
  ok(await hasMenuRetry(failedRow), '右键菜单有「用同样的上下文重试」');
  ok(!(await hasMenuRetry(`document.querySelector('.t-row[data-id="agent:${exiting.id}"]')`)), '不是分叉的结束行菜单没有「用同样的上下文重试」');
  await shot('04-fork-never-started');
  for (const mode of ['light', 'dark']) {
    await ev(`import('/js/settings.js').then((m) => m.openSettings('appearance'))`);
    await until(`!!document.querySelector('[data-key="uiAppearance:${mode}"]')`, '界面外观设置可操作');
    await click(`document.querySelector('[data-key="uiAppearance:${mode}"]')`);
    await ev(`import('/js/settings.js').then((m) => m.closeSettings({ focus: false }))`);
    await until(`document.documentElement.dataset.theme === '${mode}'`, '原生外观设置已应用');
    await shot(`04-fork-never-started-${mode}`);
  }
  const failedInfo = await api('GET', `/api/terminals/${failedFork.id}`);
  const failedCard = await api('GET', `/api/agents/${failedFork.agent.run}`);
  console.log('UD-09 server identity:', JSON.stringify({ terminal: { id: failedInfo.id, ws: failedInfo.ws, alive: failedInfo.alive, run: failedInfo.agent?.run || null, command: failedInfo.command }, card: { run: failedCard.run, terminal: failedCard.terminal, ws: failedCard.ws, state: failedCard.state, endReason: failedCard.endReason, earlyEnd: failedCard.earlyEnd } }));
  ok(failedInfo.alive && !failedInfo.agent, 'CLI 退出后同一终端已返回普通 shell');
  // CLI exit now releases a live shell. End that private shell through real
  // terminal input so this positive case has an actually dead PTY to remove.
  await api('POST', `/api/terminals/${failedFork.id}/input`, { data: 'exit\r' });
  await waitFor(async () => {
    const info = await api('GET', `/api/terminals/${failedFork.id}`);
    const card = await api('GET', `/api/agents/${failedFork.agent.run}`);
    return info.alive === false && card.terminal === failedFork.id && ['done', 'error'].includes(card.state);
  }, '真实 shell 退出，服务端确认旧 PTY 已结束');
  fs.writeFileSync(path.join(HOME, 'fork-ok'), '');
  // Hold only the page's cached alive flag at its pre-exit value. The server
  // above remains authoritative: retry must re-read its dead state before
  // bypassing a close question, and leave source/new terminals untouched.
  ok(await ev(`(() => {
    const p = __loom.term.allPanes().find((p) => p.id === ${JSON.stringify(failedFork.id)});
    if (!p) return false;
    Object.defineProperty(p.info, 'alive', { configurable: true, get: () => true, set: () => {} });
    return true;
  })()`), '已结束的失败分叉在页面上仍缓存 alive=true（可控时序）');
  await triggerMenuRetry(failedRow);
  const retried = await waitFor(async () => (await terms()).find((t) => t.alive && t.agent?.profile === 'DieCC' && t.id !== failedFork.id), '重试出的新分叉在运行');
  ok(retried.agent.run !== failedFork.agent.run, `重试是新的 run ${retried.agent.run}`);
  // The first message is the handoff text with the instruction last. DieCC
  // has no hooks and no input box loomd recognises, so loomd does not type
  // into it (D69 no-hook gate) and keeps the message in the run's queue.
  const queued = () => { try { return JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', retried.agent.run, 'queue.json'), 'utf8')).items.map((i) => i.text).join('\n'); } catch { return ''; } };
  await waitFor(() => queued().includes('查登录超时'), '新分叉收到同一条指令', 20000);
  ok(/用户的新指令：查登录超时$/.test(queued()), '新分叉收到同一条指令（交接文本 + 「查登录超时」，在队列里等输入框）');
  await waitFor(async () => !(await terms()).some((t) => t.id === failedFork.id), '失败的分叉终端已关闭');
  ok(true, '失败的分叉终端已关闭');
  ok(await ev(`![...document.querySelectorAll('.dialog')].some((d) => d.innerText.includes('关闭终端？'))`), '重试关闭旧终端不弹确认框');
  ok((await terms()).some((t) => t.id === sleeping.id && t.alive), '源 Agent 的终端仍在运行');
  await until(`!${failedRow} && !!document.querySelector('.t-row[data-id="agent:${retried.id}"]')`, '侧栏换成新分叉的行');
  ok(await ev(`!!document.querySelector('.pane[data-term="${retried.id}"]')`), '新分叉的窗格在页面上');
  ok(await ev(`__loom.app.agents.get(${JSON.stringify(retried.agent.run)})?.fork?.run === ${JSON.stringify(sleeping.agent.run)}`), '新分叉的源仍是原 Agent');

  console.log('UD-09：CLI 退出后 shell 中的新用户工作必须保留');
  fs.rmSync(path.join(HOME, 'fork-ok'));
  const activeFork = await api('POST', `/api/agents/${sleeping.agent.run}/fork`, { cli: 'DieCC' });
  const activeRow = `document.querySelector('.t-row[data-id="agent:${activeFork.id}"]')`;
  await until(`${activeRow}?.title?.includes('分叉没开始就结束了')`, '活 shell 的历史失败分叉仍可重试');
  await waitFor(async () => { const t = await api('GET', `/api/terminals/${activeFork.id}`); return t.alive && !t.agent; }, '失败分叉已返回活 shell');
  await api('POST', `/api/terminals/${activeFork.id}/input`, { data: 'echo $$ > "$HOME/retained-shell.pid"; exec sleep 600\r' });
  const workIdentity = await waitFor(() => {
    try {
      const pid = Number(fs.readFileSync(path.join(HOME, 'retained-shell.pid'), 'utf8'));
      const identity = processIdentity(pid);
      return identity && recordOwned(env).has(pid) && fs.readFileSync(`/proc/${pid}/comm`, 'utf8').trim() === 'sleep' ? identity : null;
    } catch { return null; }
  }, '同一个 shell 已启动本轮用户工作');
  const beforeLiveRetry = new Set((await terms()).map((t) => t.id));
  const writeStart = terminalWrites.length;
  fs.writeFileSync(path.join(HOME, 'fork-ok'), '');
  await triggerMenuRetry(activeRow);
  const activeRetry = await waitFor(async () => (await terms()).find((t) => !beforeLiveRetry.has(t.id) && t.alive && t.agent?.profile === 'DieCC'), '保留旧 shell 的同时只创建一个新分叉');
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已重新分叉') && t.textContent.includes('旧终端未自动关闭'))`, '说明新分叉已创建、旧终端未自动关闭');
  const liveWrites = terminalWrites.slice(writeStart);
  ok(liveWrites.filter((r) => r.method === 'POST').length === 1 && liveWrites.every((r) => r.method !== 'DELETE'), '真实重试请求只有一个新 fork，对活终端零 DELETE');
  const afterWork = processIdentity(workIdentity.pid);
  ok((await api('GET', `/api/terminals/${activeFork.id}`)).alive && afterWork?.start === workIdentity.start && afterWork?.boot === workIdentity.boot, '旧终端中的同一用户进程继续运行');
  ok((await terms()).filter((t) => !beforeLiveRetry.has(t.id)).length === 1 && activeRetry.agent.run !== activeFork.agent.run, '本次重试恰好生成一个新 run');
  await api('DELETE', `/api/terminals/${activeFork.id}`); // teardown after the live-work assertions
  await api('DELETE', `/api/terminals/${activeRetry.id}`);
  // The source goes away between showing the row and the click: the retry
  // fails with a message and the failed row stays, its button usable again.
  fs.rmSync(path.join(HOME, 'fork-ok'));
  const src2 = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'SleepCC', context: CTX, cols: 100, rows: 30 });
  const orphan = await api('POST', `/api/agents/${src2.agent.run}/fork`, { cli: 'DieCC' });
  const orphanRow = `document.querySelector('.t-row[data-id="agent:${orphan.id}"]')`;
  await until(`${orphanRow}?.title?.includes('分叉没开始就结束了')`, '第二个没开始的分叉有「重试」');
  await api('DELETE', `/api/terminals/${src2.id}`);
  await triggerMenuRetry(orphanRow);
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('重试分叉失败'))`, '源已关闭：提示重试失败');
  ok(await hasMenuRetry(orphanRow), '失败后行还在，菜单「用同样的上下文重试」可再点');
  ok(true, '源在点击前关闭：提示「' + await ev(`[...document.querySelectorAll('.toasts .toast')].map((t) => t.textContent).find((t) => t.includes('重试分叉失败'))`) + '」，行和按钮都还在');
  await api('DELETE', `/api/terminals/${orphan.id}`);

  // FT149-03: every 「全部续接」 first lists what each resume re-caches.
  const resumeDialog = `[...document.querySelectorAll('.dialog')].find((d) => d.querySelector('h2')?.textContent === '全部续接')`;
  const confirmResume = async (what) => {
    await until(`!!${resumeDialog}`, what + '：先出续接确认框');
    // The restore bar first restores its terminal list, then asks about ended
    // runs. Its first receipt may have the same text as the confirmed request;
    // wait for the new receipt before closing a holder or starting another one.
    await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove())`);
    await ev(`[...(${resumeDialog}).querySelectorAll('footer .btn')].find((b) => b.textContent === '续接所选').click()`);
  };

  console.log('FT47-04：被 SIGKILL 的 Agent 记录内存读数，「全部续接」先写当前内存');
  const killed = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'KillCC', context: CTX, cols: 100, rows: 30 });
  await waitFor(() => runtimeOf(killed.agent.run)?.end_reason, 'killcc 记录结束原因');
  const krt = runtimeOf(killed.agent.run);
  ok(krt.end_reason === 'signal:9' || krt.end_reason === 'oom', `runtime.json 记录 ${krt.end_reason}`);
  ok(typeof krt.end_memory?.available_percent === 'number', `runtime.json 记录当时可用内存 ${krt.end_memory?.available_percent?.toFixed(1)}%（full avg60 ${krt.end_memory?.full_avg60}）`);
  const killedRow = `document.querySelector('.t-row[data-id="agent:${killed.id}"]')`;
  await until(`${killedRow}?.title?.includes('可用内存')`, '被杀的 Agent 行有结束原因与内存读数');
  ok(await ev(`${killedRow}.title.includes('可用内存')`), '悬停写出当时的内存读数');
  const offer = await waitFor(async () => { const v = await api('GET', `/api/restore/ended?ws=${ws.id}`); return v.count === 1 ? v : null; }, '可续接列表里有被杀的 Agent');
  ok(offer.agents[0].run === killed.agent.run && typeof offer.memory?.availablePercent === 'number', `可续接列表带当前内存 ${offer.memory?.availablePercent?.toFixed(1)}%`);
  await ev(`__loom.bus.emit('run', 'sessionLibraryManage')`);
  const lib = `document.querySelector('.session-resume-all')`;
  await until(`${lib} && !${lib}.hidden && /1 个 Agent 被系统/.test(${lib}.textContent) && /当前可用内存/.test(${lib}.querySelector('.session-resume-mem').textContent)`, '会话库写明被系统结束和当前内存');
  ok(true, '会话库：' + await ev(`${lib}.textContent`));
  await shot('05-killed-resume-all');
  await ev(`[...${lib}.querySelectorAll('button')].find((b) => b.textContent === '全部续接').click()`);
  await until(`(${resumeDialog})?.querySelectorAll('.resume-cost-row input:checked').length === 1`, '确认框列出被杀的 Agent，默认勾选');
  ok(true, '确认框：' + await ev(`(${resumeDialog}).querySelector('.resume-cost-row').textContent`));
  await confirmResume('会话库「全部续接」');
  const back = await waitFor(async () => { const list = (await terms()).filter((t) => t.agent?.run === killed.agent.run); return list.length === 1 && list[0].alive && list[0].id !== killed.id ? list[0] : null; }, '被杀的 run 只剩一个新的运行中终端');
  ok(true, `原 run 在新终端 ${back.id} 运行，旧的已退出终端已关闭`);
  await until(`!${killedRow} && !!document.querySelector('.t-row[data-id="agent:${back.id}"]') && !document.querySelector('.t-row[data-id="agent:${back.id}"]').title.includes('可用内存')`, '侧栏行换成运行中的新终端');
  ok(true, '侧栏行换成运行中的新终端，没有旧的结束原因');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await api('DELETE', `/api/terminals/${back.id}`); // out of the ptyd scenario below
  await api('DELETE', `/api/terminals/${retried.id}`);
  // ptyd writes its terminal list 200 ms after a change; the kill below must
  // not find the closed ones in it (they would be offered for restore).
  const closedIds = [back.id, retried.id, activeFork.id, activeRetry.id, src2.id, orphan.id];
  const listFile = fs.readdirSync(base, { recursive: true }).find((f) => String(f).endsWith('-terminals.json'));

  console.log('FT79-01：回合以问句结尾 → 侧栏「在问你」，打开终端后清除');
  const askT = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'SleepCC', context: CTX, cols: 100, rows: 30 });
  const askRun = askT.agent.run;
  await waitFor(async () => (await api('GET', `/api/terminals/search?ws=${ws.id}&id=${askT.id}&q=SLEEP-READY`)).terminals.some((t) => t.id === askT.id), 'askcc 的 CLI 已输出就绪标记');
  const manifest = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', askRun, 'manifest.json'), 'utf8'));
  const transcript = path.join(HOME, '.claude', 'projects', 'p', manifest.root_session_id + '.jsonl');
  fs.mkdirSync(path.dirname(transcript), { recursive: true });
  fs.writeFileSync(transcript, JSON.stringify({ type: 'user', timestamp: new Date().toISOString(), uuid: 'u1', message: { role: 'user', content: '改一下登录' } }) + '\n');
  // A Claude hook of run m, through the real `loomd hook`.
  const hookOf = (m) => (event, extra = {}) => {
    const r = spawnSync(loomd, ['hook'], { env: { ...env, LOOM_RUN_ID: m.id, LOOM_LAUNCH_ID: m.launch_id },
      input: JSON.stringify({ hook_event_name: event, session_id: m.root_session_id, ...extra }), encoding: 'utf8', timeout: 10000 });
    if (r.status !== 0) throw new Error(`argo hook ${event}: ${r.stderr}`);
  };
  const hook = hookOf(manifest);
  hook('SessionStart', { source: 'startup', transcript_path: transcript });
  hook('UserPromptSubmit', { prompt: '改一下登录' });
  await waitFor(async () => (await api('GET', `/api/agents/${askRun}`)).state === 'working', 'askcc 运行中');
  const at = Date.now();
  fs.appendFileSync(transcript, [
    { type: 'assistant', timestamp: new Date(at + 1).toISOString(), uuid: 'a1', message: { role: 'assistant', content: [{ type: 'text', text: '改完了，测试通过。\n\n要我 push 到 !1651 跑 CI 吗？' }] } },
  ].map((l) => JSON.stringify(l)).join('\n') + '\n');
  hook('Stop');
  const askRow = `document.querySelector('.t-row[data-id="agent:${askT.id}"]')`;
  await until(`${askRow}?.title?.includes('要我 push 到 !1651 跑 CI 吗？')`, '侧栏行出现「在问你」');
  ok(await ev(`${askRow}.title.includes('已完成 · 在问你')`), '状态文字写「已完成 · 在问你」');
  // U172: rows keep creation order; a question does not move the row.
  ok(await ev(`(() => { const rows = [...document.querySelectorAll('.t-row[data-kind="agent"]')]; return rows[rows.length - 1] === ${askRow}; })()`), '这一行不挪位置（最新建的在最后，U172）');
  const att = await api('GET', '/api/attention');
  ok(att.agents.find((a) => a.run === askRun)?.asking === '要我 push 到 !1651 跑 CI 吗？', '/api/attention 带 asking（壳据此发「在问你」）');
  await shot('06-asking');
  // An Agent made through the API gets its pane on the next page load.
  await page.send('Page.reload', {});
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, '重载后页面就绪', 30000);
  await until(`!!${askRow}?.title?.includes('在问你')`, '重载后「在问你」仍在（未读）');
  await until(`__loom.term.focusTerminal(${JSON.stringify(askT.id)})`, '打开它的终端');
  await until(`!${askRow}?.title?.includes('在问你')`, '打开终端后「在问你」清除');
  await waitFor(async () => !(await api('GET', '/api/attention')).agents.find((a) => a.run === askRun)?.asking, 'attention 的 asking 清除');
  ok(true, '打开终端后侧栏和 /api/attention 都清除');
  await api('DELETE', `/api/terminals/${askT.id}`);
  closedIds.push(askT.id);

  console.log('FT99-02：回合以 ScheduleWakeup 结束 → 不是「完成」，写约好的时间，输入框提示会提前叫醒');
  const wakeT = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'SleepCC', context: CTX, cols: 100, rows: 30 });
  await waitFor(async () => (await api('GET', `/api/terminals/search?ws=${ws.id}&id=${wakeT.id}&q=SLEEP-READY`)).terminals.some((t) => t.id === wakeT.id), 'wakecc 的 CLI 已输出就绪标记');
  const wm = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', wakeT.agent.run, 'manifest.json'), 'utf8'));
  const wakeTranscript = path.join(HOME, '.claude', 'projects', 'p', wm.root_session_id + '.jsonl');
  fs.writeFileSync(wakeTranscript, JSON.stringify({ type: 'user', timestamp: new Date().toISOString(), uuid: 'u1', message: { role: 'user', content: '跑全量测试' } }) + '\n');
  const wakeHook = hookOf(wm);
  wakeHook('SessionStart', { source: 'startup', transcript_path: wakeTranscript });
  wakeHook('UserPromptSubmit', { prompt: '跑全量测试' });
  await waitFor(async () => (await api('GET', `/api/agents/${wakeT.agent.run}`)).state === 'working', 'wakecc 运行中');
  const w0 = Date.now();
  const iso = (d) => new Date(w0 + d).toISOString();
  fs.appendFileSync(wakeTranscript, [
    { type: 'assistant', timestamp: iso(1), uuid: 'a1', message: { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id: 'toolu_w', name: 'ScheduleWakeup', input: { delaySeconds: 1500, prompt: '检查测试结果。然后继续写报告', reason: 'fallback heartbeat', noop: false } }] } },
    { type: 'user', timestamp: iso(2), uuid: 'r1', message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 'toolu_w', content: 'Next wakeup scheduled for 20:02:00 (in 1500s). If you owe the user a status update this tick, write it now' }] } },
    { type: 'assistant', timestamp: iso(3), uuid: 'a2', message: { role: 'assistant', stop_reason: 'end_turn', content: [{ type: 'text', text: '测试在跑，25 分钟后回来看。' }] } },
  ].map((l) => JSON.stringify(l)).join('\n') + '\n');
  wakeHook('Stop');
  const wakeAt = new Date(w0 + 2 + 1500 * 1000);
  const hm = `${String(wakeAt.getHours()).padStart(2, '0')}:${String(wakeAt.getMinutes()).padStart(2, '0')}`;
  const wakeRow = `document.querySelector('.t-row[data-id="agent:${wakeT.id}"]')`;
  await until(`${wakeRow}?.title?.includes(${JSON.stringify('约好 ' + hm + ' 继续')})`, '侧栏行悬停写「约好 HH:MM 继续」');
  ok(await ev(`${wakeRow}.title.includes(${JSON.stringify('约好 ' + hm + ' 继续')}) && !${wakeRow}.classList.contains('unread')`), `侧栏状态文字「约好 ${hm} 继续」，不按未读完成加粗`);
  const watt = (await api('GET', '/api/attention')).agents.find((a) => a.run === wakeT.agent.run);
  ok(watt?.state === 'done' && Math.abs(Date.parse(watt.wakeAt) - wakeAt.getTime()) < 5, '/api/attention 是 done 且带 wakeAt（壳据此不发「完成了」）');
  await ev(`__loom.bus.emit('run', 'overview')`);
  await until(`[...document.querySelectorAll('#overview .ov-card')].some((c) => c.dataset.run === ${JSON.stringify(wakeT.agent.run)} && c.textContent.includes('（还有 25 分钟）· 检查测试结果'))`, '总览卡片写约好的时间、倒计时和 prompt 首句');
  ok(true, '总览卡片：约好 ' + hm + ' 继续（还有 25 分钟）· 检查测试结果');
  await shot('07-wakeup');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Page.reload', {});
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, '重载后页面就绪', 30000);
  await until(`__loom.term.focusTerminal(${JSON.stringify(wakeT.id)})`, '打开它的终端');
  await ev(`__loom.bus.emit('run', 'agentComposer')`);
  await until(`document.querySelector('.pane[data-term="${wakeT.id}"] .dq-input')?.placeholder === ${JSON.stringify('它约好 ' + hm + ' 自己继续，现在发会提前叫醒')}`, '输入框占位写会提前叫醒');
  ok(true, '输入框不拦，只在占位里写「现在发会提前叫醒」');
  wakeHook('UserPromptSubmit', { prompt: '继续呗' });
  fs.appendFileSync(wakeTranscript, JSON.stringify({ type: 'user', timestamp: new Date().toISOString(), uuid: 'u2', message: { role: 'user', content: '继续呗' } }) + '\n');
  await until(`!${wakeRow}?.title?.includes('约好 ') && document.querySelector('.pane[data-term="${wakeT.id}"] .dq-input')?.placeholder.startsWith('发给 ')`, '用户发了消息：约好的标记和占位都恢复');
  ok(true, '用户发了消息后标记清除、占位恢复');
  await api('DELETE', `/api/terminals/${wakeT.id}`);
  closedIds.push(wakeT.id);
  await waitFor(() => { const l = JSON.parse(fs.readFileSync(path.join(base, listFile), 'utf8')); return !l.terminals.some((t) => closedIds.includes(t.id)); }, 'ptyd 的终端清单不再有关掉的终端');

  console.log('ptyd 被杀：运行中的 Agent 记录 ptyd_restart');
  const status = run('status').stdout;
  const ptyd = Number(/ptyd:\s+运行中（pid (\d+)）/.exec(status)?.[1] || 0);
  ok(ptyd > 0, `找到 ptyd（pid ${ptyd}）`);
  const ptydIdentity = processIdentity(ptyd);
  ok(recordOwned(env).has(ptyd), 'ptyd 属于本轮私有 HOME');
  console.log('私有 ptyd identity:', JSON.stringify(ptydIdentity));
  const sleepWrapperPid = runtimeOf(sleeping.agent.run)?.pid;
  const sleepHolderPid = sleepWrapperPid ? processIdentity(sleepWrapperPid)?.ppid : 0;
  const sleepHolderId = sleepHolderPid > 1 ? processIdentity(sleepHolderPid) : null;
  const hcCorePid = sleepHolderId?.ppid > 1 ? sleepHolderId.ppid : 0;
  const hcCoreId = hcCorePid > 1 ? processIdentity(hcCorePid) : null;
  ok(signalIdentity(ptydIdentity, 'SIGKILL'), '精确终止本轮 ptyd');
  if (hcCoreId && hcCoreId.uid === ptydIdentity.uid) {
    try {
      const cmd = fs.readFileSync(`/proc/${hcCoreId.pid}/cmdline`, 'utf8').split('\0').filter(Boolean);
      if (cmd.some((a) => a.includes('herdr-core'))) signalIdentity(hcCoreId, 'SIGKILL');
    } catch {}
  }
  if (sleepHolderId && sleepHolderId.uid === ptydIdentity.uid && sleepHolderId.pid !== ptydIdentity.pid) {
    try {
      const cmd = fs.readFileSync(`/proc/${sleepHolderId.pid}/cmdline`, 'utf8').split('\0').filter(Boolean);
      if (cmd.some((a) => a.includes('herdr-core'))) signalIdentity(sleepHolderId, 'SIGKILL');
    } catch {}
  }
  await waitFor(() => runtimeOf(sleeping.agent.run)?.end_reason === 'ptyd_restart', 'sleepcc 记录 end_reason=ptyd_restart');
  ok(true, 'runtime.json 记录 end_reason=ptyd_restart');
  // A new ptyd comes up on the next call; the bar offers the old terminals.
  const ended = await waitFor(async () => { const v = await api('GET', `/api/restore/ended?ws=${ws.id}`); return v.count === 1 ? v : null; }, 'GET /api/restore/ended 列出 1 个');
  ok(ended.agents[0].run === sleeping.agent.run && ended.agents[0].reason === 'ptyd_restart', '可续接列表就是被 ptyd 带走的 Agent');
  await until(`!!document.querySelector('.restore-bar')`, '恢复横幅出现');
  // BG44-01: the same session opened by hand in an Argo terminal (and a
  // second terminal to move the focus to); checked after the library opens.
  const sid = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', sleeping.agent.run, 'manifest.json'), 'utf8')).root_session_id;
  ok(!!sid, `SleepCC 的原生会话 ${sid}`);
  // A transcript naming the session and cwd, and a CLI named claude with
  // --resume <sid> in an Argo terminal: the evidence loomd binds by.
  const projDir = path.join(HOME, '.claude', 'projects', proj.replace(/[^A-Za-z0-9]/g, '-'));
  fs.mkdirSync(projDir, { recursive: true });
  fs.writeFileSync(path.join(projDir, sid + '.jsonl'), JSON.stringify({ type: 'user', sessionId: sid, cwd: proj, timestamp: new Date().toISOString(), message: { role: 'user', content: '继续' } }) + '\n');
  fs.writeFileSync(path.join(BIN, 'claude'), '#!/bin/sh\necho $$ > "$HOME/bg44-holder.pid"\nsleep 600\n', { mode: 0o755 });
  const holder = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: [path.join(BIN, 'claude'), '--resume', sid], cols: 100, rows: 30, title: 'holder', context: CTX });
  const other = await api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: ['/bin/sh', '-c', 'exec sleep 600'], cols: 100, rows: 30, title: 'other', context: CTX });
  const holderIdentity = await waitFor(() => {
    try { const pid = Number(fs.readFileSync(path.join(HOME, 'bg44-holder.pid'), 'utf8')); return recordOwned(env).get(pid); }
    catch { return null; }
  }, '手动 holder 的精确进程身份');
  const holderArgv = fs.readFileSync(`/proc/${holderIdentity.pid}/cmdline`, 'utf8').split('\0').filter(Boolean);
  const holderCwd = fs.readlinkSync(`/proc/${holderIdentity.pid}/cwd`);
  const holderPtyd = processIdentity(holderIdentity.ppid);
  const ptydArgv = fs.readFileSync(`/proc/${holderPtyd.pid}/cmdline`, 'utf8').split('\0').filter(Boolean);
  const ptydName = fs.readFileSync(`/proc/${holderPtyd.pid}/comm`, 'utf8').trim();
  const ownedByPtyRuntime = (ptydName === 'argo' && ptydArgv.length === 2 && ptydArgv[1] === 'ptyd') || ptydArgv.some((a) => a.includes('herdr-core')) || recordOwned(env).has(holderPtyd.pid);
  ok(holderCwd === proj && holderArgv.includes('--resume') && holderArgv.includes(sid) && ownedByPtyRuntime, '真实 holder 的 cwd/原生会话与 Argo ptyd/herdr-core 父进程匹配');
  console.log('BG44 owner evidence:', JSON.stringify({ terminal: holder.id, session: sid, cwd: holderCwd, holder: holderIdentity, argv: holderArgv, ptyd: holderPtyd, ptydName, ptydArgv }));
  // Reload: the dead panes are dropped at load, so no terminal-ended event
  // refreshes the bar later; only the library's own refresh can.
  await page.send('Page.reload', {});
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, '重载后页面就绪', 30000);
  await until(`!!document.querySelector('.restore-bar')`, '重载后恢复横幅仍在');

  console.log('会话库：「全部续接」');
  await ev(`__loom.bus.emit('run', 'sessionLibraryManage')`);
  const row = `document.querySelector('.session-resume-all')`;
  await until(`${row} && !${row}.hidden && ${row}.textContent.includes('1 个 Agent 因 ptyd 重启结束')`, '会话库显示「1 个 Agent 因 ptyd 重启结束」');
  ok(await ev(`${row}.querySelector('span').title === 'SleepCC'`), '悬停提示列出将续接的 Agent');
  ok(true, '会话库顶部一行写明原因和数量');
  await shot('02-session-library-resume-all');

  console.log('同一个会话被手动在 Argo 终端里打开：两个入口都指向那个终端（BG44-01）');
  const held = `[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('失败 1 个：这个会话已在 Argo 的某个终端里打开'))`;
  const onHolder = `__loom.term.focusedPane()?.key === 'terminal:' + ${JSON.stringify(holder.id)}`;
  // Both entries: the restore bar's 「恢复」 and the library's 「全部续接」.
  await ev(`__loom.switchContext(${JSON.stringify(CTX)})`);
  await until(`[${JSON.stringify(holder.id)}, ${JSON.stringify(other.id)}].every((id) => __loom.term.allPanes().some((p) => p.key === 'terminal:' + id))`, '两个终端的窗格出现', 30000);
  for (const [name, click] of [
    ['恢复横幅「恢复」', `document.querySelector('.restore-bar button.primary').click()`],
    ['会话库「全部续接」', `[...${row}.querySelectorAll('button')].find((b) => b.textContent === '全部续接').click()`],
  ]) {
    await until(`__loom.term.focusTerminal(${JSON.stringify(other.id)}) && !(${onHolder})`, '焦点先放在别的终端');
    await ev(`document.querySelectorAll('.toasts .toast').forEach((t) => t.remove())`);
    await ev(click);
    await confirmResume(name); // the bar's 「恢复」 continues the ended Agents after the list
    await until(held, `${name}：提示「这个会话已在 Argo 的某个终端里打开」`);
    ok(true, `${name}：提示写的是 Argo 的终端，不是「Argo 之外」`);
    await until(onHolder, `${name}：切到打开这个会话的终端`);
    ok(true, `${name}：页面切到打开这个会话的终端`);
  }
  ok((await api('GET', `/api/restore/ended?ws=${ws.id}`)).count === 1, '被拒的 Agent 仍在可续接列表里');
  await shot('02b-held-in-argo-terminal');
  await api('DELETE', `/api/terminals/${holder.id}`);
  await api('DELETE', `/api/terminals/${other.id}`);
  await waitFor(async () => !(await api('GET', `/api/terminals?ws=${ws.id}`)).some((t) => t.id === holder.id && t.alive), '关掉那个终端');
  // The previous library remains open while its resume redirects focus to
  // holder. Close it before reopening; a document-wide query must not pick
  // its stale resume row while the new library's async read is completing.
  await ev(`__loom.term.closePane('session-vault:' + __loom.app.wsId, { ask: false })`);
  await until(`!document.querySelector('.session-resume-all')`, '上一份会话库已关闭');
  await ev(`__loom.bus.emit('run', 'sessionLibraryManage')`);
  await until(`${row} && !${row}.hidden && [...${row}.querySelectorAll('button')].some((b) => !b.disabled && b.textContent === '全部续接')`, '会话库的续接按钮已结束上一轮并可操作');

  const t0 = Date.now();
  await ev(`[...${row}.querySelectorAll('button')].find((b) => b.textContent === '全部续接').click()`);
  await confirmResume('会话库「全部续接」');
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已恢复 1 个'))`, '提示「已恢复 1 个」');
  const ms = Date.now() - t0;
  ok(true, `点「全部续接」到提示出现 ${ms} ms`);
  const live = await waitFor(async () => {
    const terms = await api('GET', `/api/terminals?ws=${ws.id}`);
    return terms.find((t) => t.alive && t.agent?.run === sleeping.agent.run);
  }, '原 run 在新终端里重新运行');
  ok(!!live, `原 run ${sleeping.agent.run} 在新终端 ${live.id} 运行`);
  await waitFor(() => { const rt = runtimeOf(sleeping.agent.run); return rt && !rt.exited && !rt.end_reason && rt.pid > 0; }, '新 launch 的 runtime.json 没有旧原因');
  ok(true, '新 launch 的 runtime.json 不带旧的结束原因');
  await until(`!document.querySelector('.restore-bar')`, '恢复横幅不再提供已续接的 Agent');
  ok(true, '恢复横幅随之消失');
  await until(`${row}.hidden`, '会话库的续接行隐藏');
  ok(true, '会话库的续接行隐藏');
  ok((await api('GET', `/api/restore/ended?ws=${ws.id}`)).count === 0, '可续接列表清空');
  await shot('03-after-resume-all');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  try {
    await disposeAll([
      () => page?.close?.(),
      () => chrome?.close?.(),
      () => { const r = run('stop'); if (r.error || r.status !== 0) throw r.error || new Error('private daemon stop failed: ' + r.stderr); },
      () => stopOwned(recordOwned(env), env),
      () => { if (recordOwned(env).size) throw new Error('private daemon still owns its HOME'); if (!KEEP) fs.rmSync(base, { recursive: true, force: true }); },
      async () => {
        const receipt = await finishResources();
        const remaining = (receipt?.processes || []).filter((identity) => {
          const current = processIdentity(identity.pid);
          return current?.uid === identity.uid && current?.start === identity.start && current?.boot === identity.boot;
        });
        const result = { ...receipt, remaining };
        if (process.env.ARGO_END_REASON_SCRIPT_RECEIPT) fs.writeFileSync(process.env.ARGO_END_REASON_SCRIPT_RECEIPT, JSON.stringify(result), { mode: 0o600 });
        console.log('本轮资源回收:', JSON.stringify({ errors: receipt?.errors || [], captured: receipt?.processes?.length || 0, remaining }));
        if (remaining.length) throw new Error('scenario processes remain: ' + JSON.stringify(remaining));
      },
    ]);
  } catch (e) { failed ||= e; console.error('资源回收失败：', e); }
}
if (failed) process.exitCode = 1;
else console.log('E2E（UD-02 结束原因，真实 Argo）通过');
