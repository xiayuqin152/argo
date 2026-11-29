#!/usr/bin/env node
// N4 (D62): coming back to a workspace the page has already shown, against a
// real loomd + ptyd. The terminal list read of the revisited workspace is held
// by a fetch gate (the request is sent, its answer is held), so "before the
// list answers" is a fixed state, not a race:
//
//   1. first visit of B keeps the explicit loading text (the observer that
//      checks the revisit below sees it here, so it is not blind);
//   2. back to A while A's list is held: the saved split and tabs are on
//      screen, the focused terminal takes typed input (echo arrives), no
//      loading text was ever inserted, and the area reports 'loading' so a
//      second switch to A still waits for the list;
//   3. the list lands with changes made elsewhere meanwhile (one terminal
//      created, one closed): the new one gets a tab, the closed one leaves its
//      split, the panes that stay keep their elements (the untouched tab is
//      not redrawn) and the keyboard stays in the focused terminal;
//      terminals opened/closed on this page while the list was out keep what
//      the page did (the list was answered before them);
//   5. a revisit whose list read fails drops the drawn panes for the
//      failure notice (nothing stale stays as if confirmed), and the next
//      visit, with nothing confirmed to come back to, shows the loading text;
//   4. an Agent row of revisited B focuses its terminal before B's list
//      answers;
//   6–8. FT63-01, the current ready workspace re-reads its list: after the
//      event stream reconnects (with changes elsewhere before and on the page
//      during the read) and after 「重新连接」 the panes, tab strip and focus
//      stay and the list corrects them in place; after a failed read the
//      re-read shows the loading text.
//   9. N5 hover prefetch, with real pointer events: resting on an Agent row
//      of never-visited C reads C's list once and opens that terminal's io
//      stream; the click draws C from that list before the switch's own read
//      answers, the pane takes the open stream (no second dial) and shows the
//      shell's output; resting on D's workspace row for 10 s closes the
//      prefetched stream and reads nothing more; a switch elsewhere while D
//      is prefetched closes it.
//
//   node web/dev/e2e-switch-cached.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
//
// Asserts states and identities, never wall-clock time.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { fakeCLI, loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = shotsDir(argv, '/tmp/loom-switch-cached');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-switch-cached-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.isAbsolute(d) ? d : path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
});
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// A Claude stand-in that answers hooks and then waits for its input.
fs.writeFileSync(path.join(BIN, 'fakeclaude'), fakeCLI(loomd, `#!/bin/sh
sid=""
while [ $# -gt 0 ]; do case "$1" in --session-id) sid="$2"; shift;; esac; shift; done
hook() { printf '%s' "$1" | "$LOOMD" hook; }
hook "{\\"hook_event_name\\":\\"SessionStart\\",\\"source\\":\\"startup\\",\\"session_id\\":\\"$sid\\"}"
echo "FAKE-READY"; read l
`), { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });
const projA = path.join(HOME, 'proj-a');
const projB = path.join(HOME, 'proj-b');
const projC = path.join(HOME, 'proj-c');
const projD = path.join(HOME, 'proj-d');
for (const p of [projA, projB, projC, projD]) { fs.mkdirSync(p, { recursive: true }); spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: p, env }); }

let chrome = null;
let failed = null;
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const SHELL = ['/bin/sh'];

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
  const request = (p, body, method) => api(method || (body === undefined ? 'GET' : 'POST'), p, body);
  const wsA = await createProjectFixture(request, 'cached-a', [projA]);
  const wsB = await createProjectFixture(request, 'cached-b', [projB]);
  const wsC = await createProjectFixture(request, 'cached-c', [projC]);
  const wsD = await createProjectFixture(request, 'cached-d', [projD]);
  const ctxA = 'root:' + projA;
  const ctxB = 'root:' + projB;
  const shell = (ws, cwd, context, title) => api('POST', '/api/terminals', { ws, cwd, command: SHELL, cols: 100, rows: 30, title, context });
  const z = await shell(wsA.id, projA, ctxA, 'zeta');
  const w = await shell(wsA.id, projA, ctxA, 'west');
  const v = await shell(wsA.id, projA, ctxA, 'violet');
  await shell(wsB.id, projB, ctxB, 'bee');
  const agentB = await api('POST', '/api/agents', { ws: wsB.id, cwd: projB, profile: 'FakeClaude', context: ctxB, cols: 120, rows: 30 });
  const agentC = await api('POST', '/api/agents', { ws: wsC.id, cwd: projC, profile: 'FakeClaude', context: 'root:' + projC, cols: 120, rows: 30 });
  const termD = await shell(wsD.id, projD, 'root:' + projD, 'dee');

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  // __gateWs holds GET /api/terminals?ws=<id> until __release(). __notices
  // records every insertion of the terminal area's loading/confirming text;
  // __removedPanes every terminal pane element taken out of the document.
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsA.id))});
      window.__held = []; window.__gateWs = null; window.__failWs = null; window.__http = [];
      const origFetch = window.fetch;
      window.fetch = function (input, init) {
        const url = String(typeof input === 'string' ? input : (input && input.url) || '');
        window.__http.push(url.replace(location.origin, ''));
        if (window.__failWs && url.includes('/api/terminals?ws=' + window.__failWs)) {
          return Promise.resolve(new Response('injected', { status: 503 }));
        }
        if (window.__gateWs && url.includes('/api/terminals?ws=' + window.__gateWs) && ((init && init.method) || 'GET') === 'GET') {
          const answer = origFetch.apply(this, arguments);
          return new Promise((res, rej) => window.__held.push(() => answer.then(res, rej)));
        }
        return origFetch.apply(this, arguments);
      };
      window.__release = () => { for (const go of window.__held.splice(0)) go(); };
      // Every WebSocket the page creates (__sockets), and its path and
      // whether it is open (__ws).
      window.__sockets = []; window.__ws = [];
      const OrigWS = window.WebSocket;
      window.WebSocket = class extends OrigWS {
        constructor(...a) {
          super(...a);
          window.__sockets.push(this);
          const rec = { path: new URL(String(a[0])).pathname, state: 'connecting' };
          window.__ws.push(rec);
          this.addEventListener('open', () => { rec.state = 'open'; });
          this.addEventListener('close', () => { rec.state = 'closed'; });
        }
      };
      window.__notices = []; window.__removedPanes = []; window.__tabsEmptied = 0;
      const LOADING = /正在读取终端|确认终端列表|等待开发机连接恢复/;
      new MutationObserver((list) => {
        for (const m of list) {
          for (const n of m.addedNodes) {
            const text = n.nodeType === 3 ? n.data : n.nodeType === 1 ? n.textContent : '';
            if ((n.nodeType === 1 && (n.matches('.ws-notice') || n.querySelector('.ws-notice'))) || LOADING.test(text || '')) {
              window.__notices.push({ ws: window.__loom?.app?.wsId || null, text: (text || '').slice(0, 80) });
            }
          }
          for (const n of m.removedNodes) {
            if (n.nodeType !== 1) continue;
            for (const p of [n, ...n.querySelectorAll('.pane[data-term]')]) if (p.matches?.('.pane[data-term]')) window.__removedPanes.push(p.dataset.term);
          }
          if (m.type === 'characterData' && LOADING.test(m.target.data || '')) window.__notices.push({ ws: window.__loom?.app?.wsId || null, text: m.target.data.slice(0, 80) });
        }
        if (document.querySelector('[aria-label="终端标签"]')?.childElementCount === 0) window.__tabsEmptied++;
      }).observe(document, { childList: true, subtree: true, characterData: true });`,
  });
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  const until = async (js, msg, timeout = 20000) => {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(60);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  };
  const bufferHas = (id, text) => `(() => { const t = __loom.term.paneOf(${JSON.stringify(id)})?.term; if (!t) return false; const b = t.buffer.active; for (let i = 0; i < b.length; i++) if ((b.getLine(i)?.translateToString(true) || '').includes(${JSON.stringify(text)})) return true; return false; })()`;
  const focusedTerm = `document.activeElement?.closest?.('.pane[data-term]')?.dataset.term || null`;
  const shot = async (name) => {
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, `switch-cached-${name}.png`), Buffer.from(s.data, 'base64'));
  };

  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  // B5: this scenario exercises opt-in navigation from a single press.
  await ev(`__loom.app.settings.sidebarFollowOnPress = true; true`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.workspaceStatus() === 'ready'`, '工作区 A 读完终端列表');
  // Layout of A: tab 1 = zeta | (split) yank, tab 2 = west.
  await until(`!!__loom.term.paneOf(${JSON.stringify(z.id)}) && !!__loom.term.paneOf(${JSON.stringify(w.id)})`, 'A 的两个终端都有窗格');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(z.id)})`);
  await until(`${focusedTerm} === ${JSON.stringify(z.id)}`, '焦点在 zeta');
  const beforeSplit = await ev(`__loom.term.allPanes().map((p) => p.id)`);
  await ev(`window.loom.command('splitTerminal')`);
  const y = await until(`(() => { const ids = new Set(${JSON.stringify(beforeSplit)}); const p = __loom.term.allPanes().find((p) => p.kind === 'terminal' && !ids.has(p.id)); return p && p.id; })()`, '拆分出新终端 yank');
  await until(`document.querySelectorAll('.term-tabview:not([hidden]) .pane[data-term]').length === 2`, '当前标签是左右两栏');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(z.id)})`);
  await until(`${focusedTerm} === ${JSON.stringify(z.id)}`, '焦点回到 zeta');
  await until(bufferHas(z.id, '$'), 'zeta 出现提示符');
  await sleep(300);
  const tabsA = `JSON.stringify(Object.values(__loom.app.ui.contexts).map((c) => ({ active: c.active, tabs: c.tabs.map((t) => ({ id: t.id, tree: t.tree })) })))`;
  const savedA = await ev(tabsA);
  ok(savedA.includes(y) && savedA.includes(z.id) && savedA.includes(w.id), 'A 的布局含拆分（zeta | yank）与 west 标签');

  console.log('1. 第一次进入 B：维持「正在读取终端」');
  await ev(`window.__notices.length = 0; __loom.switchWorkspace(${JSON.stringify(wsB.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsB.id)} && __loom.term.workspaceStatus() === 'ready'`, 'B 读完');
  ok(await ev(`window.__notices.some((n) => n.ws === ${JSON.stringify(wsB.id)})`), `首次进入 B 出现过加载文字（观察器有效：${await ev('JSON.stringify(window.__notices.slice(0, 2))')}）`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(agentB.id)})`, 'B 的 Agent 终端有窗格');

  // Changes made elsewhere while the page is in B.
  const x = await shell(wsA.id, projA, ctxA, 'xenon');
  await api('DELETE', `/api/terminals/${encodeURIComponent(y)}`);
  await sleep(300); // yank's io stream reports it gone

  console.log('2. 切回 A，列表被扣住：直接出画、可输入、无加载文字');
  await ev(`window.__notices.length = 0; window.__removedPanes.length = 0; window.__http.length = 0; window.__gateWs = ${JSON.stringify(wsA.id)}`);
  await ev(`window.__nav = __loom.switchWorkspace(${JSON.stringify(wsA.id)}, null, { focus: true }).then(() => { window.__navDone = true; }); window.__navDone = false; 0`);
  ok(await ev(`__loom.app.wsId === ${JSON.stringify(wsA.id)} && window.__held.length === 1`), '切换同步返回到 A，A 的终端列表请求被扣住');
  // The default file panel reads its tree in parallel; the first non-file
  // request still has to start the authoritative terminal-list read.
  const firstReq = await ev(`window.__http.find((p) => !p.startsWith('/api/files/')) || ''`);
  ok(firstReq.startsWith('/api/terminals?') && new URL('http://x' + firstReq).searchParams.get('ws') === wsA.id, `切回时第一个非文件面板 HTTP 请求是 A 的终端列表（实际：${firstReq || '无'}）`);
  ok(await ev(`[...document.querySelectorAll('.term-tabview:not([hidden]) .pane[data-term]')].map((p) => p.dataset.term).sort().join() === ${JSON.stringify([z.id, y].sort().join())}`), '列表返回前就显示保存的左右拆分（zeta | yank）');
  ok(await ev(`!!document.querySelector('.pane[data-term=${JSON.stringify(z.id)}] .xterm-helper-textarea')?.offsetParent`), 'zeta 的终端在屏幕上');
  ok(await ev(`${tabsA}`) === savedA, '列表返回前布局与离开时保存的一致');
  ok(await ev(`!document.querySelector('.ws-notice')`), '终端区没有加载提示');
  ok(await ev(`__loom.term.workspaceStatus() === 'loading'`), '列表确认前状态仍是 loading（等待列表的调用会继续等）');
  await until(`${focusedTerm} === ${JSON.stringify(z.id)}`, '列表返回前焦点已在 zeta', 5000);
  await page.send('Input.insertText', { text: 'echo n4-$((40+2))' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, nativeVirtualKeyCode: 13 });
  await until(bufferHas(z.id, 'n4-42'), '列表返回前键入已到达 PTY 并回显', 10000);
  ok(true, '列表返回前键入的命令已执行（输出 n4-42）');
  ok(await ev(`window.__held.length === 1 && window.__navDone === false`), '此时列表请求仍被扣住，切换的 Promise 未完成');
  await ev(`window.__again = false; __loom.switchWorkspace(${JSON.stringify(wsA.id)}).then(() => { window.__again = true; }); 0`);
  await sleep(200);
  ok(await ev(`window.__again === false`), '对 A 的再次切换等待列表确认');
  // The user acts on the drawn panes before the list answers: a new terminal
  // here, violet closed here. The held list was answered before both.
  const beforeNew = await ev(`__loom.term.allPanes().map((p) => p.id)`);
  await ev(`window.loom.command('newTerminal')`);
  const n = await until(`(() => { const ids = new Set(${JSON.stringify(beforeNew)}); const p = __loom.term.allPanes().find((p) => p.kind === 'terminal' && !ids.has(p.id)); return p && p.id; })()`, '列表返回前新建了终端 nova');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(v.id)}, { ask: false })`);
  await until(`!__loom.term.paneOf(${JSON.stringify(v.id)})`, '列表返回前关闭了 violet');
  ok(true, '列表返回前在页面上新建 nova、关闭 violet');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(z.id)})`);
  await until(`${focusedTerm} === ${JSON.stringify(z.id)}`, '焦点回到 zeta');
  await shot('before-list');
  // Identity of what must survive the correction.
  await ev(`(() => {
    const tab = (id) => document.querySelector('.pane[data-term=' + JSON.stringify(id) + ']');
    window.__keep = { z: tab(${JSON.stringify(z.id)}), zText: document.querySelector('.pane[data-term=${JSON.stringify(z.id)}] .xterm-helper-textarea'),
      w: tab(${JSON.stringify(w.id)}), wView: tab(${JSON.stringify(w.id)})?.closest('.term-tabview') };
  })()`);
  ok(await ev(`!!window.__keep.w && !!window.__keep.wView`), 'west 的标签已建好（隐藏）');

  console.log('3. 列表返回：原位校正');
  await ev(`window.__removedPanes.length = 0; window.__gateWs = null; window.__release(); 0`);
  await until(`window.__navDone === true && window.__again === true`, '切换在列表确认后完成');
  await until(`__loom.term.workspaceStatus() === 'ready'`, '状态 ready');
  await until(`!!__loom.term.paneOf(${JSON.stringify(x.id)})`, '别处新建的 xenon 补上');
  ok(await ev(`Object.values(__loom.app.ui.contexts).some((c) => c.tabs.some((t) => JSON.stringify(t.tree).includes(${JSON.stringify(x.id)})))`), 'xenon 有自己的标签');
  ok(await ev(`!__loom.term.paneOf(${JSON.stringify(y)}) && !JSON.stringify(__loom.app.ui.contexts).includes(${JSON.stringify(y)})`), '已关闭的 yank 从拆分中移走');
  ok(await ev(`!!__loom.term.paneOf(${JSON.stringify(n)}) && __loom.app.terms.has(${JSON.stringify(n)})`), '列表里还没有的 nova（页面刚建的）保留');
  ok(await ev(`!__loom.term.paneOf(${JSON.stringify(v.id)}) && !__loom.app.terms.has(${JSON.stringify(v.id)})`), '列表里还有的 violet（页面刚关的）没有被加回来');
  ok(await ev(`[...document.querySelectorAll('.term-tabview:not([hidden]) .pane[data-term]')].map((p) => p.dataset.term).join() === ${JSON.stringify(z.id)}`), '当前标签只剩 zeta');
  ok(await ev(`window.__keep.z === document.querySelector('.pane[data-term=${JSON.stringify(z.id)}]') && window.__keep.z.isConnected`), 'zeta 还是同一个窗格元素');
  ok(await ev(`window.__keep.w === document.querySelector('.pane[data-term=${JSON.stringify(w.id)}]') && window.__keep.wView.isConnected && window.__keep.w.closest('.term-tabview') === window.__keep.wView`), 'west 的标签没有重建');
  const removed = await ev(`window.__removedPanes.slice()`);
  // Only the changed tab is redrawn: yank leaves, zeta is re-parented out of
  // the split. west (another tab) is never taken out of the document.
  ok(removed.every((id) => id === y || id === z.id) && removed.includes(y), `校正只动了变化的标签：移出过 ${JSON.stringify(removed)}（yank=${y}，zeta=${z.id}）`);
  ok(await ev(`document.activeElement === window.__keep.zText`), '键盘焦点仍在 zeta（没被抢走、没丢到 body）');
  ok(await ev(`window.__notices.length === 0`), `切回到校正结束，加载文字从未出现（${await ev('JSON.stringify(window.__notices)')}）`);
  const savedAfter = await ev(`JSON.stringify(Object.values(__loom.app.ui.contexts).map((c) => c.tabs.map((t) => t.tree)))`);
  ok(savedAfter.includes(w.id) && savedAfter.includes(x.id) && savedAfter.includes(z.id) && savedAfter.includes(n) && !savedAfter.includes(y) && !savedAfter.includes(v.id), '保存的布局：zeta、west、xenon、nova，没有 yank、violet');
  await shot('after-list');

  console.log('4. 已访问的 B：点 Agent 行，列表返回前就聚焦');
  await ev(`window.__notices.length = 0; window.__gateWs = ${JSON.stringify(wsB.id)}`);
  const row = await ev(`(() => { const r = document.querySelector('.agent-row[data-id="agent:${agentB.id}"]'); r.scrollIntoView({ block: 'nearest' }); const b = r.getBoundingClientRect(); return { x: b.x + Math.min(40, b.width / 2), y: b.y + b.height / 2 }; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: row.x, y: row.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: row.x, y: row.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: row.x, y: row.y, button: 'left', clickCount: 1 });
  await until(`__loom.app.wsId === ${JSON.stringify(wsB.id)} && window.__held.length === 1`, '切到 B，B 的列表被扣住');
  await until(`${focusedTerm} === ${JSON.stringify(agentB.id)}`, '列表返回前焦点已在 B 的 Agent 终端', 5000);
  ok(true, 'Agent 行点击后，列表返回前焦点已在 Agent 终端');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready'`, 'B 列表确认');
  await sleep(300);
  ok(await ev(`${focusedTerm} === ${JSON.stringify(agentB.id)}`), '列表确认后焦点仍在 Agent 终端');
  ok(await ev(`![...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已经不在了'))`), '没有「终端已经不在了」');
  ok(await ev(`window.__notices.length === 0`), '切回 B 没有出现加载文字');

  console.log('5. 切回时列表读取失败：不留未确认的画面，下次进入回到加载状态');
  await ev(`window.__notices.length = 0; window.__failWs = ${JSON.stringify(wsA.id)}; __loom.switchWorkspace(${JSON.stringify(wsA.id)}); 0`);
  await until(`(document.querySelector('.ws-notice')?.textContent || '').includes('读取终端列表失败')`, '失败提示出现');
  ok(await ev(`!document.querySelector('.term-tabview:not([hidden]) .pane[data-term]') && __loom.term.workspaceStatus() !== 'ready'`), '失败后终端区只有失败提示，状态不是 ready');
  // Leave while A's reads keep failing, then let them succeed again.
  await ev(`window.__notices.length = 0; __loom.switchWorkspace(${JSON.stringify(wsB.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsB.id)} && __loom.term.workspaceStatus() === 'ready'`, '切到 B');
  await ev(`window.__failWs = null; window.__notices.length = 0; __loom.switchWorkspace(${JSON.stringify(wsA.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.workspaceStatus() === 'ready'`, '再回 A 读完列表');
  ok(await ev(`window.__notices.some((n) => n.ws === ${JSON.stringify(wsA.id)})`), '上次读取失败的工作区再进入时显示加载文字（不用失败前的列表直接出画）');
  ok(await ev(`!!__loom.term.paneOf(${JSON.stringify(z.id)}) && JSON.stringify(__loom.app.ui.contexts).includes(${JSON.stringify(w.id)})`), '恢复后 zeta、west 都在，布局保留');

  // FT63-01: the current, ready workspace reads its list again. Both page
  // entries (the event stream reconnecting, 「重新连接」) keep what is drawn
  // and correct it in place; restore-done is covered in e2e-restore-bar.mjs.
  const aPanes = `[...document.querySelectorAll('.pane[data-term]')].filter((p) => __loom.app.terms.has(p.dataset.term))`;
  const keepNow = () => ev(`(() => { window.__kept = ${aPanes}; window.__keptText = document.activeElement; return window.__kept.length; })()`);
  const stillKept = `window.__kept.every((p) => p.isConnected && p === document.querySelector('.pane[data-term=' + JSON.stringify(p.dataset.term) + ']'))`;
  const calm = () => ev(`window.__notices.length = 0; window.__removedPanes.length = 0; window.__tabsEmptied = 0; 0`);
  const manualReconnect = `import('/js/reconnect.js').then((m) => { m.manualReconnect(); return true; })`;
  await ev(`__loom.term.focusTerminal(${JSON.stringify(z.id)})`);
  await until(`${focusedTerm} === ${JSON.stringify(z.id)}`, '焦点在 zeta');

  console.log('6. 事件流重连：不清空终端区，对账期间的变化按页面所做的保留');
  // Agent events are a feed of the window socket since OR-014: its reconnect
  // is the page's one transport-reconnect.
  // Changed by another client while the page was cut off.
  const q = await shell(wsA.id, projA, ctxA, 'quartz');
  await api('DELETE', `/api/terminals/${encodeURIComponent(x.id)}`);
  ok(await keepNow() >= 2, 'A 有活窗格');
  await calm();
  await ev(`window.__gateWs = ${JSON.stringify(wsA.id)}; for (const s of window.__sockets) if (new URL(s.url).pathname === '/api/events' && s.readyState === 1) s.close(); 0`);
  await until(`window.__held.length === 1`, '事件流重连后重读 A 的终端列表（被扣住）');
  ok(await ev(`__loom.term.workspaceStatus() === 'loading' && !document.querySelector('.ws-notice')`), '重读期间状态是 loading，终端区没有加载提示');
  ok(await ev(stillKept), '重读期间窗格元素都还在');
  ok(await ev(`document.activeElement === window.__keptText`), '重读期间焦点没动');
  // The user keeps working while the list is out: a new terminal, west closed.
  const before6 = await ev(`__loom.term.allPanes().map((p) => p.id)`);
  await ev(`window.loom.command('newTerminal')`);
  const n2 = await until(`(() => { const ids = new Set(${JSON.stringify(before6)}); const p = __loom.term.allPanes().find((p) => p.kind === 'terminal' && !ids.has(p.id)); return p && p.id; })()`, '重读期间新建了终端 nova2');
  await ev(`__loom.term.closePane('terminal:' + ${JSON.stringify(w.id)}, { ask: false })`);
  await until(`!__loom.term.paneOf(${JSON.stringify(w.id)})`, '重读期间关闭了 west');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(z.id)})`);
  await until(`${focusedTerm} === ${JSON.stringify(z.id)}`, '焦点回到 zeta');
  await ev(`window.__keptText = document.activeElement; window.__kept = window.__kept.filter((p) => p.dataset.term !== ${JSON.stringify(w.id)} && p.dataset.term !== ${JSON.stringify(x.id)}); 0`);
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready' && !!__loom.term.paneOf(${JSON.stringify(q.id)})`, '列表返回：别处新建的 quartz 补上');
  ok(await ev(`!__loom.term.paneOf(${JSON.stringify(x.id)}) && !JSON.stringify(__loom.app.ui.contexts).includes(${JSON.stringify(x.id)})`), '别处关掉的 xenon 移走');
  ok(await ev(`__loom.app.terms.has(${JSON.stringify(n2)}) && !__loom.app.terms.has(${JSON.stringify(w.id)})`), '页面刚建的 nova2 保留，页面刚关的 west 没有加回来');
  ok(await ev(stillKept), '留下的窗格还是原来的元素');
  ok(await ev(`document.activeElement === window.__keptText`), '键盘焦点仍在 zeta');
  ok(await ev(`window.__notices.length === 0 && window.__tabsEmptied === 0`), `终端区和标签栏从未清空（提示 ${await ev('JSON.stringify(window.__notices)')}，标签栏清空 ${await ev('window.__tabsEmptied')} 次）`);

  console.log('7. 「重新连接」：同样原位对账');
  await keepNow();
  await calm();
  await ev(`window.__gateWs = ${JSON.stringify(wsA.id)}; 0`);
  await ev(manualReconnect);
  await until(`window.__held.length === 1`, '「重新连接」重读 A 的终端列表（被扣住）');
  ok(await ev(`__loom.term.workspaceStatus() === 'loading' && !document.querySelector('.ws-notice') && ${stillKept}`), '重读期间画面不变');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready'`, '列表确认');
  ok(await ev(`${stillKept} && document.activeElement === window.__keptText`), '窗格元素和焦点都没变');
  ok(await ev(`window.__notices.length === 0 && window.__tabsEmptied === 0 && window.__removedPanes.length === 0`), '没有加载提示、标签栏没清空、没有窗格被移出');

  console.log('8. 上次读取失败时「重新连接」显示加载状态');
  await ev(`window.__failWs = ${JSON.stringify(wsA.id)}; 0`);
  await ev(manualReconnect);
  await until(`__loom.term.workspaceStatus() === 'unknown' && !!document.querySelector('.ws-notice')`, '自动重试用完，终端状态未知');
  await calm();
  await ev(`window.__failWs = null; 0`);
  await ev(manualReconnect);
  await until(`__loom.term.workspaceStatus() === 'ready' && !!__loom.term.paneOf(${JSON.stringify(z.id)})`, '再次「重新连接」读完列表');
  ok(await ev(`window.__notices.some((n) => n.ws === ${JSON.stringify(wsA.id)})`), '失败之后的重读显示加载文字（没有确认过的画面可留）');

  console.log('9. N5 悬停预取：Agent 行 / 工作区行');
  const io = (id) => `/api/terminals/${encodeURIComponent(id)}/io`;
  const wsOf = (id) => `window.__ws.filter((w) => w.path === ${JSON.stringify(io(id))})`;
  const reads = (id) => `window.__http.filter((u) => u.startsWith('/api/terminals?') && new URL('http://x' + u).searchParams.get('ws') === ${JSON.stringify(id)}).length`;
  const rowAt = (sel) => ev(`(() => { const r = document.querySelector(${JSON.stringify(sel)}); r.scrollIntoView({ block: 'nearest' }); const b = r.getBoundingClientRect(); return { x: b.x + Math.min(40, b.width / 2), y: b.y + b.height / 2 }; })()`);
  const move = (p) => page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: p.x, y: p.y });
  await move({ x: 900, y: 500 });
  await ev(`window.__http.length = 0; window.__notices.length = 0; 0`);
  const rowC = await rowAt(`.agent-row[data-id="agent:${agentC.id}"]`);
  await move(rowC);
  await until(`__loom.prefetch.state.sockets === 1 && ${wsOf(agentC.id)}.length === 1`, '悬停 C 的 Agent 行：预读列表并预开它的 io');
  ok(await ev(`${reads(wsC.id)} === 1`), '悬停只读了一次 C 的终端列表');
  await until(`${wsOf(agentC.id)}[0].state === 'open'`, 'C 的预开 io 已连上');
  const socketsBefore = await ev('window.__ws.length');
  await sleep(500);
  ok(await ev(`${reads(wsC.id)} === 1 && window.__ws.length === ${socketsBefore}`), '指针静止期间没有新的请求或连接');
  await ev(`window.__gateWs = ${JSON.stringify(wsC.id)}; 0`);
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: rowC.x, y: rowC.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: rowC.x, y: rowC.y, button: 'left', clickCount: 1 });
  await until(`__loom.app.wsId === ${JSON.stringify(wsC.id)} && window.__held.length === 1`, '切到 C，C 的列表复读被扣住');
  ok(await ev(`!!document.querySelector('.term-tabview:not([hidden]) .pane[data-term=${JSON.stringify(agentC.id)}]') && !document.querySelector('.ws-notice')`), '复读返回前就用预取列表画出 C 的 Agent 终端，没有加载提示');
  await until(`${focusedTerm} === ${JSON.stringify(agentC.id)}`, '复读返回前焦点已在 C 的 Agent 终端', 5000);
  await until(bufferHas(agentC.id, 'FAKE-READY'), '窗格从预开的 io 收到输出', 10000);
  ok(await ev(`${wsOf(agentC.id)}.length === 1 && ${wsOf(agentC.id)}[0].state === 'open'`), '窗格接管预开的连接，没有再拨一条');
  await ev(`window.__gateWs = null; window.__release(); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready'`, 'C 列表确认');
  ok(await ev(`!!__loom.term.paneOf(${JSON.stringify(agentC.id)}) && __loom.prefetch.state.active === null`), '确认后窗格保留，预取已结束');

  const rowD = await rowAt(`.ws-row[data-ws="${wsD.id}"]`);
  await ev(`window.__http.length = 0; 0`);
  await move(rowD);
  await until(`__loom.prefetch.state.sockets === 1 && ${wsOf(termD.id)}.length === 1`, '悬停 D 的工作区行：预开当前标签的终端 io');
  const t0 = Date.now();
  await until(`${wsOf(termD.id)}[0].state === 'closed' && __loom.prefetch.state.active === null`, '10 秒未点击：预开连接关闭', 15000);
  ok(Date.now() - t0 >= 8000, `关闭发生在 10 秒期限附近而不是立刻（${Date.now() - t0} ms）`);
  await sleep(600);
  ok(await ev(`${reads(wsD.id)} === 1 && ${wsOf(termD.id)}.length === 1`), '指针一直停在 D 上：期满后没有再读、再连');
  await move({ x: 900, y: 500 });
  await move(rowD);
  await until(`${wsOf(termD.id)}.length === 2 && __loom.prefetch.state.sockets === 1`, '移开再回到 D：重新预取');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)}); 0`);
  await until(`${wsOf(termD.id)}.every((w) => w.state === 'closed')`, '预取期间切到别处：D 的预开连接关闭');
  ok(await ev(`__loom.prefetch.state.active === null`), '切走后没有在途预取');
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
console.log(`E2E（switch-cached，真实 Argo）通过（${results.length} 项断言）`);
