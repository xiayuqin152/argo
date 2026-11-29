#!/usr/bin/env node
import { createProjectFixture } from './project-fixture.mjs';
import { disposeAll, fakeCLI, finishResources, killOwned, loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
// Orca / herdr regression scenarios (docs/api.md v1.15, TESTPLAN 第 12 节)
// in headless Chromium against a real loomd + ptyd (not the mock: real PTYs,
// real titles, real `less`), in a private HOME on a random port.
//
//   node web/dev/e2e-regress.mjs [--only OR-1,OR-8] [--hidden-seconds 20]
//        [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
//        [--exhaust-reconnect]  OR-11: reach the real 3/3 stopped state first
//
// OR-1  a hidden terminal keeps receiving output; switching back is scrollable
//       within 100 ms, with no replay and no gap in the lines
// OR-2  20 SubagentStart/Stop pairs: no new tab, no tab switch, no focus change;
//       the members show up in the agent's team
// OR-7  a spinner title at 10 Hz: the tab label changes at most twice a second
// OR-8  30 wheel notches in `less`: input frames ≤ animation frames, not 30
// OR-11 loomd stopped: every pane says its link is down (header marker, or the
//       tab's when the pane has no header), nothing is shown as exited;
//       ptyd stalled during a page load: tabs and splits come back afterwards,
//       no second ptyd
//
// Builds loomd from this checkout unless --loomd is given (Go: GOTOOLCHAIN=local
// GOFLAGS=-mod=mod GOPROXY=off). Exits 1 on any failed check.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ONLY = opt('--only') ? new Set(opt('--only').split(',')) : null;
const want = (id) => !ONLY || ONLY.has(id);
const HIDDEN_S = Number(opt('--hidden-seconds', '20'));
const EXHAUST_RECONNECT = argv.includes('--exhaust-reconnect');
const SHOTS = shotsDir(argv, '/tmp/loom-regress');
const KEEP = argv.includes('--keep');
if (!process.env.LOOM_CHROME) {
  const full = path.join(os.homedir(), '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome');
  if (fs.existsSync(full)) process.env.LOOM_CHROME = full;
}

// ---------- private loomd ----------
const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-regress-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, path.join(base, 'state'), path.join(base, 'config'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run')]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), PATH: safePath(BIN), LESS: '', LESSHISTFILE: '-' });
// OR-8 exercises the real pager. Keep it private instead of adding the host's
// directory (and its installed agent CLIs) back to the fixture PATH.
fs.accessSync('/usr/bin/less', fs.constants.X_OK);
fs.symlinkSync('/usr/bin/less', path.join(BIN, 'less'));
let loomd = loomdBinary(argv, BIN);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
const startServe = () => { const r = run('serve', '--daemon', '--port', String(port)); if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr); };
const ptydPids = (owned = recordOwned(env)) => [...owned.keys()].filter((pid) => {
  try {
    const a = fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8').split('\0');
    return a[1] === 'ptyd' && !/\) Z /.test(fs.readFileSync(`/proc/${pid}/stat`, 'utf8'));
  } catch { return false; }
});

// fake agent CLI: Claude Code's hook traffic through the loomd under test (fakeCLI)
fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read go
i=1; while [ $i -le 20 ]; do
  hook "{\\"hook_event_name\\":\\"SubagentStart\\",\\"session_id\\":\\"$sid\\",\\"agent_id\\":\\"sub$i\\",\\"agent_type\\":\\"worker\\"}"
  hook "{\\"hook_event_name\\":\\"SubagentStop\\",\\"session_id\\":\\"$sid\\",\\"agent_id\\":\\"sub$i\\",\\"agent_type\\":\\"worker\\"}"
  i=$((i+1)); sleep 0.05
done
echo "FAKE-SUBAGENTS-DONE"; read line
`), { mode: 0o755 });
fs.mkdirSync(path.join(base, 'config', 'loom'), { recursive: true });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }] }) /* never the real 6779 */, { mode: 0o600 });
const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
fs.writeFileSync(path.join(proj, 'lines.txt'), Array.from({ length: 3000 }, (_, i) => `line ${i + 1}`).join('\n') + '\n');
// a git checkout: the sidebar lists repositories (a plain folder root gets no context)
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

let chrome = null;
let failed = null;
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push('✓ ' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
try {
  startServe();
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await r.text();
    if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p,b,m)=>api(m,p,b), 'regress', [proj]);
  const CTX = 'root:' + proj;
  const bash = ['/bin/bash', '--norc', '--noprofile'];
  const mk = (title) => api('POST', '/api/terminals', { ws: ws.id, cwd: proj, command: bash, cols: 120, rows: 30, title, context: CTX });
  // the title terminal gets no fixed title: a given title pins it and OSC titles no longer apply
  const T = { flood: await mk('flood'), shell: await mk('shell'), less: await mk('less'), title: { ...(await mk(undefined)), title: 'spin' } };
  T.agent = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'FakeClaude', context: CTX, cols: 120, rows: 30 });
  const input = (t, data) => api('POST', `/api/terminals/${t.id}/input`, { data });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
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
  const shot = async (name) => { const r = await page.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(SHOTS, `${name}.png`), Buffer.from(r.data, 'base64')); };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  // no VS Code in these scenarios (not installed here): collapse the right side
  await until(`document.querySelector('.tabbar .tools [aria-label="VS Code"]')`, '标签栏');
  await ev(`(() => { const b = document.querySelector('.tabbar .tools [aria-label="VS Code"]'); if (b.getAttribute('aria-pressed') === 'true') b.click(); })()`);
  await until(`document.querySelectorAll('.tabs .tab').length === 5`, '5 个终端标签').catch(async (e) => { console.log(await ev(`JSON.stringify({ n: document.querySelectorAll('.tabs .tab').length, ctx: __loom.app.ui.ctx, terms: [...__loom.app.terms.keys()], ws: __loom.app.wsId, body: document.body.innerText.slice(0, 400) })`)); await shot('fail-start'); throw e; });
  const tabSel = (t) => `document.querySelector('.tabs .tab[data-tab="tab-${t.id}"]')`;
  const pane = (t) => `__loom.term.paneOf(${JSON.stringify(t.id)})`;
  const activate = async (t) => { await ev(`${tabSel(t)}.click()`); await until(`__loom.app.ui.contexts[${JSON.stringify(CTX)}].active === 'tab-${t.id}' && ${pane(t)}.opened`, '切到标签 ' + t.title); };
  const bufferText = (t) => ev(`(() => { const b = ${pane(t)}.term.buffer.active; let s = ''; for (let i = 0; i < b.length; i++) s += b.getLine(i).translateToString(true) + '\\n'; return s; })()`);
  const center = (t) => ev(`(() => { const r = ${pane(t)}.host.getBoundingClientRect(); return { x: r.left + r.width / 2, y: r.top + r.height / 2 }; })()`);

  if (want('OR-1')) {
    console.log(`OR-1 隐藏终端持续输出 ${HIDDEN_S} 秒（每秒 50 行）后切回`);
    await activate(T.flood);
    // mark resets/replays and the socket from now on
    const armed = await ev(`(() => { const p = ${pane(T.flood)}; window.__or1 = { resets: 0, ws: p.sock.ws, opens: 0,
      initial: { state: p.sock.state, socket: p.sock.ws?.readyState, syncing: p.syncing }, events: [] };
      const r = p.term.reset.bind(p.term); p.term.reset = () => { __or1.resets++; r(); };
      const o = p.sock.h.onOpen; p.sock.h.onOpen = () => { __or1.opens++; __or1.events.push({ state: p.sock.state, same: __or1.ws === p.sock.ws }); o(); };
      return __or1.initial; })()`);
    console.log('    OR-1 计数起点：', JSON.stringify(armed));
    await input(T.flood, 'i=0; while [ $i -lt 1000000 ]; do j=0; while [ $j -lt 50 ]; do i=$((i+1)); j=$((j+1)); echo "L$i"; done; sleep 1; done\r');
    await until(`${pane(T.flood)}.term.buffer.active.length > 60`, '开始输出');
    await activate(T.shell);
    await sleep(HIDDEN_S * 1000);
    // Page clock from the tab click to the first frame the pane is shown, with
    // the scrollback it had while hidden already in place (no replay to wait
    // for). Then real (trusted) wheel notches: the first one must scroll. The
    // CDP round trip of each notch (70–125 ms on this shared machine) is test
    // latency, so it is not part of the 100 ms.
    const shown = await ev(`new Promise((done) => { const p = ${pane(T.flood)}; const t = performance.now();
      ${tabSel(T.flood)}.click();
      const look = () => { const now = performance.now() - t;
        if (p.host.offsetWidth) { const b = p.term.buffer.active; return done({ ms: now, baseY: b.baseY }); }
        if (now > 5000) return done(null);
        requestAnimationFrame(look); };
      look(); })`);
    ok(shown !== null, '切回后窗格显示');
    const flood = await center(T.flood);
    let notches = 0, scrolled = false;
    for (; notches < 200 && !scrolled; notches++) {
      await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', x: flood.x, y: flood.y, deltaX: 0, deltaY: -120 });
      scrolled = await ev(`(() => { const b = ${pane(T.flood)}.term.buffer.active; return b.viewportY < b.baseY; })()`);
    }
    ok(scrolled, '切回后能向上滚动');
    console.log(`    切回到显示：${shown.ms.toFixed(1)} ms（页面时钟，此时已有 ${shown.baseY} 行回滚），第 ${notches} 格真实滚轮生效`);
    ok(shown.ms < 100 && shown.baseY > 0 && notches === 1, `切回后 100 ms 内显示且可滚动：${shown.ms.toFixed(1)} ms，回滚 ${shown.baseY} 行，第 ${notches} 格滚轮生效`);
    await shot('or1-back');
    await input(T.flood, '\x03');
    await sleep(500);
    const state = await ev(`({ resets: __or1.resets, opens: __or1.opens, same: __or1.ws === ${pane(T.flood)}.sock.ws, initial: __or1.initial, events: __or1.events })`);
    ok(state.resets === 0 && state.opens === 0 && state.same, `切回不重放、不重连（${JSON.stringify(state)}）`);
    const nums = (await bufferText(T.flood)).split('\n').map((l) => /^L(\d+)$/.exec(l.trim())).filter(Boolean).map((m) => Number(m[1]));
    let gaps = 0;
    for (let i = 1; i < nums.length; i++) if (nums[i] !== nums[i - 1] + 1) gaps++;
    console.log(`    xterm 里 L${nums[0]}…L${nums.at(-1)}，${nums.length} 行`);
    // scrollback is 5000 lines: past that xterm keeps the latest ones
    ok(nums.length >= Math.min(HIDDEN_S * 40, 4900) && gaps === 0 && nums.at(-1) >= HIDDEN_S * 45, `隐藏期间的输出完整写入 xterm，行号连续无缺口（${nums.length} 行，最后 L${nums.at(-1)}，缺口 ${gaps}）`);
    ok(nums.length >= 4900 || nums[0] === 1, '从第一行起都在（没超过 scrollback 时）');
  }

  if (want('OR-2')) {
    console.log('OR-2 子 Agent 启停 20 次：标签、当前标签、焦点都不变');
    await until(`${JSON.stringify(T.agent.id)} && (() => { const b = ${pane(T.agent)}.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes('FAKE-READY')) return true; return false; })()`, 'Agent 就绪', 15000);
    await activate(T.shell);
    await ev(`${pane(T.shell)}.focus()`);
    await until(`document.activeElement === ${pane(T.shell)}.term.textarea`, '焦点在 shell 终端');
    await ev(`(() => { const c = () => ({ n: document.querySelectorAll('.tabs .tab').length, active: __loom.app.ui.contexts[${JSON.stringify(CTX)}].active, sel: document.querySelector('.tabs .tab[aria-selected=true]')?.dataset.tab, focus: document.activeElement === ${pane(T.shell)}.term.textarea, drawer: !!document.querySelector('.drawer:not([hidden])') }); window.__or2 = { first: c(), changes: [] }; const tick = () => { if (!__or2) return; const s = c(); if (JSON.stringify(s) !== JSON.stringify(__or2.first)) __or2.changes.push(s); __or2.raf = requestAnimationFrame(tick); }; tick(); })()`);
    const run = T.agent.agent.run;
    await input(T.agent, 'go\r');
    await until(`(__loom.app.agents.get(${JSON.stringify(run)})?.members || []).filter((m) => /^sub/.test(m.id)).length === 20`, '团队里出现 20 个子成员', 20000);
    await sleep(1500);
    const r2 = await ev(`(() => { cancelAnimationFrame(__or2.raf); const r = __or2; window.__or2 = null; return r; })()`);
    console.log('    初始', JSON.stringify(r2.first));
    ok(r2.first.n === 5 && r2.first.focus && !r2.first.drawer, '初始：5 个标签，焦点在 shell');
    ok(r2.changes.length === 0, `Agent 事件期间标签数、当前标签、焦点都没变（变化 ${r2.changes.length} 次${r2.changes.length ? '：' + JSON.stringify(r2.changes[0]) : ''}）`);
    const list = await api('GET', `/api/terminals?ws=${ws.id}`);
    ok(list.length === 5, `开发机上没有新建终端（${list.length} 个）`);
  }

  if (want('OR-7')) {
    console.log('OR-7 每 100 ms 写一次带 spinner 的标题（OSC 0/2，3 秒）');
    await ev(`(() => { const sel = 'tab-${T.title.id}'; const label = () => document.querySelector('.tabs .tab[data-tab="' + sel + '"] .label')?.textContent; window.__or7 = { last: label(), changes: [] }; const tick = () => { if (!__or7) return; const l = label(); if (l !== __or7.last) { __or7.changes.push(l); __or7.last = l; } __or7.raf = requestAnimationFrame(tick); }; tick(); })()`);
    const t0 = Date.now();
    await input(T.title, `for i in $(seq 1 30); do case $((i % 4)) in 0) s=⠋;; 1) s=⠙;; 2) s=⠹;; 3) s=⠸;; esac; if [ $((i % 2)) = 0 ]; then printf '\\033]0;%s Pi: build\\007' "$s"; else printf '\\033]2;%s Pi: build\\033\\\\' "$s"; fi; sleep 0.1; done; echo SPIN-END\r`);
    await until(`(() => { const b = ${pane(T.title)}.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).trim() === 'SPIN-END') return true; return false; })()`, '标题动画结束', 15000);
    await sleep(300);
    const secs = (Date.now() - t0) / 1000;
    const r7 = await ev(`(() => { cancelAnimationFrame(__or7.raf); const r = __or7; window.__or7 = null; return r; })()`);
    console.log(`    ${secs.toFixed(1)} 秒内标签文字变化：${JSON.stringify(r7.changes)}`);
    ok(r7.changes.length >= 1, '标题生效（标签显示新标题）');
    ok(r7.changes.length <= 2 * secs && r7.changes.length <= 2, `标签标题不闪烁：变化 ${r7.changes.length} 次`);
  }

  if (want('OR-8')) {
    console.log('OR-8 less（备用屏）里一次滚轮 30 格');
    await activate(T.less);
    await input(T.less, 'command -v less; less lines.txt\r');
    await until(`${pane(T.less)}.term.buffer.active.type === 'alternate' && ${pane(T.less)}.term.buffer.active.getLine(0).translateToString(true).trim() === 'line 1'`, 'less 打开（备用屏，第一行 line 1）', 10000).catch(async (e) => {
      console.error('    less 失败状态：', JSON.stringify({
        path: env.PATH,
        terminal: await ev(`(() => { const p = ${pane(T.less)}, b = p.term.buffer.active; return { type: b.type, length: b.length, baseY: b.baseY, viewportY: b.viewportY }; })()`),
        output: await bufferText(T.less),
      }));
      throw e;
    });
    // counts input frames, the arrows inside them, wheel events and animation frames
    const arm = `(() => { const p = ${pane(T.less)}; window.__or8 = { frames: 0, ticks: 0, wheels: 0, arrows: 0 }; if (!p.__or8hooked) { p.__or8hooked = true; const ws = p.sock.ws; const send = ws.send.bind(ws); ws.send = (d) => { if (window.__or8 && typeof d !== 'string') { __or8.frames++; __or8.arrows += (new TextDecoder().decode(d).match(/\x1b[\[O]B/g) || []).length; } return send(d); }; p.host.addEventListener('wheel', () => { if (window.__or8) __or8.wheels++; }, true); } const tick = () => { if (!window.__or8) return; __or8.ticks++; __or8.raf = requestAnimationFrame(tick); }; __or8.raf = requestAnimationFrame(tick); })()`;
    const disarm = `(() => { cancelAnimationFrame(__or8.raf); const r = { ...__or8 }; window.__or8 = null; return r; })()`;
    const topLine = `${pane(T.less)}.term.buffer.active.getLine(0).translateToString(true).trim()`;
    // 1. a trackpad flick delivers several notches per frame (WKWebView passes
    //    them on): 30 wheel events within one task
    await ev(arm);
    await ev(`(() => { const el = ${pane(T.less)}.term.element; const r = el.getBoundingClientRect(); for (let i = 0; i < 30; i++) el.dispatchEvent(new WheelEvent('wheel', { deltaY: 100, deltaMode: 0, clientX: r.left + r.width / 2, clientY: r.top + r.height / 2, bubbles: true, cancelable: true })); })()`);
    await sleep(100); // the next animation frame
    const r8 = await ev(disarm);
    console.log(`    同一帧 30 格 → ${r8.wheels} 个 wheel 事件、${r8.arrows} 个方向键，${r8.frames} 个输入帧（期间 ${r8.ticks} 个动画帧）`);
    ok(r8.wheels === 30 && r8.arrows === 30, '30 格滚轮全部变成方向键，一个不丢');
    ok(r8.frames >= 1 && r8.frames <= 2, `同一帧的 30 格合成 ${r8.frames} 个输入帧，不是 30 个`);
    await until(`${topLine} === 'line 31'`, 'less 下移 30 行', 5000);
    ok(true, 'less 收到全部 30 次滚动（首行 line 31）');
    // 2. real (trusted) wheel events through CDP, queued at once: Chromium
    //    already merges them per frame; still never more frames than frames drawn
    await ev(arm);
    const c = await center(T.less);
    await Promise.all(Array.from({ length: 30 }, () => page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', x: c.x, y: c.y, deltaX: 0, deltaY: 100 })));
    // The CDP replies do not mean the page has seen the events: Chromium still
    // delivers queued notches one per frame afterwards. Keep counting until the
    // page is settled (every wheel sent as an arrow, less moved by all of them),
    // so no notch lands after the count and moves less unseen.
    await until(`__or8.wheels > 0 && __or8.arrows === __or8.wheels && ${topLine} === 'line ' + (31 + __or8.arrows)`, 'less 跟上全部真实滚轮', 10000);
    const t8 = await ev(disarm);
    console.log(`    CDP 30 格 → ${t8.wheels} 个 wheel 事件、${t8.arrows} 个方向键，${t8.frames} 个输入帧，期间 ${t8.ticks} 个动画帧`);
    ok(t8.frames <= t8.ticks && t8.arrows === t8.wheels, `真实滚轮：输入帧 ${t8.frames} ≤ 动画帧 ${t8.ticks}，方向键 ${t8.arrows} = wheel 事件 ${t8.wheels}`);
    ok(await ev(topLine) === `line ${31 + t8.arrows}`, `less 再下移 ${t8.arrows} 行`);
    await input(T.less, 'q');
  }

  if (want('OR-11')) {
    console.log('OR-11a argo serve 停掉：每个窗格提示连接中断，不当成已退出');
    await activate(T.shell);
    const before = await ev(`document.querySelectorAll('.tabs .tab').length`);
    const stopAt = Date.now();
    const stop = run('stop');
    ok(stop.status === 0, 'argo stop');
    // What the user sees for the shown shell: its header chip, or its tab's copy when the pane has no header (OR-021).
    const shownMark = `(() => { const p = ${pane(T.shell)}; const t = document.querySelector('#center .tab[data-tab="tab-${T.shell.id}"] .tab-link-state');
      return [p.linkChip, t].find((e) => e?.checkVisibility()) || null; })()`;
    // Capture the original down-state assertions in one page turn. Serial CDP
    // reads plus a WPE screenshot can consume the three-attempt retry budget;
    // restore the daemon as soon as the real delayed link marker is visible.
    const down = await until(`(() => { const m = ${shownMark}; if (!m) return false;
      const notices = __loom.term.allPanes().map((p) => ({ id: p.id, sock: p.sock?.state || 'none', opened: !!p.sock?.everOpened,
        kind: p.linkCurrent?.kind || '', banner: p.banner.hidden ? '' : p.banner.textContent, exited: p.banner.classList.contains('exit'), alive: p.info.alive }));
      if (notices.some((n) => n.opened && !n.kind)) return false;
      return { mark: { text: m.textContent, title: m.title }, tabs: document.querySelectorAll('.tabs .tab').length, notices }; })()`, '看得见的连接中断标记出现', 10000);
    const { mark, notices } = down;
    if (EXHAUST_RECONNECT) {
      const exhausted = await until(`(() => {
        const panes = __loom.term.allPanes().filter((p) => p.sock?.state === 'exhausted');
        const button = document.querySelector('button.sb-item.stopped[data-key="reconnect"]');
        return panes.length && button?.checkVisibility() ? panes.map((p) => ({ failures: p.sock.cycle.failureCount, max: p.sock.cycle.maxFailures })) : false;
      })()`, '真实三次自动重连耗尽', 10000);
      ok(exhausted.every((p) => p.failures === 3 && p.max === 3), '显式耗尽场景：实际 3/3 停止且现有重连按钮可见');
    }
    const shotAt = Date.now();
    const downShot = Promise.allSettled([shot('or11-down')]);
    try {
      startServe();
      console.log(`    停服到断线快照 ${shotAt - stopAt} ms，停服到重新启动 ${Date.now() - stopAt} ms`);
      // A pane whose socket never opened (a background tab not connected yet) has no link to lose.
      console.log('    标记：', JSON.stringify(mark), '窗格：', JSON.stringify(notices));
      ok(/重连/.test(mark.text) && mark.title.includes('终端仍在远程上运行'), `显示的 Shell 看得见连接中断标记（${mark.text}）`);
      ok(notices.some((n) => n.opened) && notices.every((n) => (n.kind || !n.opened) && !n.banner && !n.exited && n.alive), '每个连过的窗格都有连接中断标记，没有浮层，没有一个被当成已退出');
      ok(down.tabs === before, '标签一个不少');
      const recovery = await until(`(() => {
        const r = window.__or11Recovery ||= { manualClicks: 0, exhausted: [] };
        const panes = __loom.term.allPanes();
        if (panes.every((p) => p.banner.hidden && !p.linkCurrent) && !document.querySelector('#center .tab-link-state')) return { ...r };
        // U049: only an exhausted cycle needs a user action. Click the actual
        // stopped status-bar button once; a second exhaustion must fail below.
        const exhausted = panes.filter((p) => p.sock?.state === 'exhausted');
        const button = document.querySelector('button.sb-item.stopped[data-key="reconnect"]');
        if (!r.manualClicks && exhausted.length && button) {
          r.manualClicks++; r.exhausted = exhausted.map((p) => p.id); button.click();
        }
        return false;
      })()`, '恢复后标记消失', 15000).catch(async (e) => {
        const state = await Promise.allSettled([
          ev(`({ hidden: document.hidden, ready: document.documentElement.dataset.ready,
            panes: __loom.term.allPanes().map((p) => ({ id: p.id, sock: p.sock?.state, socket: p.sock?.ws?.readyState,
              opened: p.sock?.everOpened, link: p.linkCurrent, banner: p.banner.hidden ? '' : p.banner.textContent, alive: p.info.alive })),
            marks: [...document.querySelectorAll('#center .tab-link-state')].map((e) => ({ text: e.textContent, title: e.title })) })`),
          api('GET', '/api/health').then(() => 'ok'),
          api('GET', `/api/terminals?ws=${ws.id}`).then((list) => list.map((t) => ({ id: t.id, alive: t.alive }))),
        ]);
        console.error('    OR-11 恢复失败状态：', JSON.stringify(state));
        throw e;
      });
      if (recovery.manualClicks) ok(recovery.manualClicks === 1 && recovery.exhausted.length > 0, '自动预算耗尽 → 用户点一次重连 → 原 15s 内全部窗格恢复且标记消失');
      else ok(recovery.manualClicks === 0, '未耗尽自动预算：原 15s 内全部窗格自动恢复且标记消失');
    } finally {
      const [result] = await downShot;
      if (result.status === 'rejected') throw result.reason;
    }
    await input(T.shell, 'echo back-$((6*7))\r');
    await until(`(() => { const b = ${pane(T.shell)}.term.buffer.active; for (let i = 0; i < b.length; i++) if (b.getLine(i).translateToString(true).includes('back-42')) return true; return false; })()`, '恢复后终端照常可用');
    ok(true, '恢复后所有终端仍在、可输入');

    console.log('OR-11b ptyd 停顿 10 秒期间重新打开页面：标签和拆分保留，恢复后回来');
    await ev(`__loom.term.splitFocused('h')`);
    await until(`(() => { const c = __loom.app.ui.contexts[${JSON.stringify(CTX)}]; const t = c.tabs.find((x) => x.id === 'tab-${T.shell.id}'); return t && !t.tree.k; })()`, '拆分出第二个窗格');
    const layout = `JSON.stringify(__loom.app.ui.contexts[${JSON.stringify(CTX)}].tabs.map((t) => t.tree))`;
    await sleep(400); // saveUi debounce
    const want11 = await ev(layout);
    const owned = recordOwned(env);
    const pid = ptydPids(owned);
    const stoppedPTY = new Map(pid.map((id) => [id, owned.get(id)]));
    ok(pid.length === 1, `一个 ptyd（${pid}）`);
    ok(killOwned(stoppedPTY, env, 'SIGSTOP').length === 1, '按 UID/start identity 停顿本场景 ptyd');
    let resumed = false;
    try {
      await page.send('Page.navigate', { url: BASE + '/' });
      let maxPtyd = 1;
      const t0 = Date.now();
      while (Date.now() - t0 < 10000) { maxPtyd = Math.max(maxPtyd, ptydPids().length); await sleep(100); }
      killOwned(stoppedPTY, env, 'SIGCONT');
      resumed = true;
      ok(maxPtyd === 1, `停顿期间没有第二个 ptyd（最多 ${maxPtyd} 个）`);
    } finally { if (!resumed) killOwned(stoppedPTY, env, 'SIGCONT'); }
    await until(`document.documentElement.dataset.ready === '1' && document.querySelectorAll('.tabs .tab').length === 5`, 'ptyd 恢复后标签回来', 30000);
    const got = await ev(layout);
    ok(got === want11, '标签与拆分布局和停顿前完全一样');
    ok(ptydPids().length === 1 && ptydPids()[0] === pid[0], '仍是原来的 ptyd');
    const list = await api('GET', `/api/terminals?ws=${ws.id}`);
    ok(list.every((t) => t.alive || t.id === T.agent.id), '开发机上的终端都还活着');
    await shot('or11-back');
  }
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  const owned = recordOwned(env);
  try {
    await disposeAll([
      () => chrome?.close(),
      () => { run('stop'); },
      () => killOwned(recordOwned(env), env, 'SIGCONT'),
      () => stopOwned(owned, env),
      () => finishResources(),
      () => { if (!KEEP) fs.rmSync(base, { recursive: true, force: true }); else console.log('保留', base); },
    ]);
  } catch (e) {
    failed ||= e;
    console.error('清理失败：', e.stack || e.message);
  }
}
console.log(failed ? `失败（${results.length} 项通过后）` : `全部通过（${results.length} 项）`);
process.exitCode = failed ? 1 : 0;
