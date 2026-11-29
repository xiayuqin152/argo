#!/usr/bin/env node
// W1（第 2 轮）在真实 loomd + ptyd 上：终端 io 流何时连、连几次。
//
// 断言模式（默认，直连）：
//   - 切到有 8 个终端的工作区：可见终端先连并进入 live，隐藏终端随后逐个连上；
//   - 来回切换工作区 5 次：新建的终端 io WS 数为 0；
//   - 全部隐藏 tab 逐个显示：新建 WS 数仍为 0，且画面在显示之前就已经在 xterm 里；
//   - 隐藏 tab 里终端程序改了标题（真实 OSC）：tab 标题照常更新。
//
// 测量模式（--probe）：经一个按 RTT 延迟字节的 TCP 代理访问 loomd（Chromium 的
// DevTools 网络节流不作用于 WebSocket，所以用代理），量四项指标并输出 JSON：
//   switchToVisible   点击切换 → 可见终端画面出现
//   hiddenNext/Last   可见终端出画面后立刻切到第 2 个 / 最后一个 tab → 它出画面
//   hiddenSettled     后台连完（最多等 15 s）后切到一个隐藏 tab → 它出画面
//   echo              切换后 5 s 里每秒约 8 次按键，可见终端的回显延迟（中位数 / p95 / 最大）
//   title             隐藏 tab 里的程序改标题 → tab 标题更新（none = 6 s 内没更新）
//
//   node web/dev/e2e-term-connect.mjs [--loomd <path>] [--shots <dir>] [--keep]
//   node web/dev/e2e-term-connect.mjs --probe --rtt 85 [--loomd <path>] [--runs 3] [--out result.json]
//        [--only visible|bgdone]   just one scenario;  [--ws-order]  print the order WebSockets were opened in
//        [--prefetch MS]  N5: the pointer rests MS ms on B's sidebar row before the click (hover prefetch)
//   node web/dev/e2e-term-connect.mjs --baseline --loomd <A2 loomd>   the assertions that hold for a build that connects every terminal at creation
//        (switching back and forth opens nothing; hidden screens, blocks and titles are there), without the visible-first ones
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const PROBE = argv.includes('--probe');
const RTT = Number(opt('--rtt', 0));
const RUNS = Number(opt('--runs', 3));
const OUT = opt('--out');
const BASELINE = argv.includes('--baseline');
const ONLY = opt('--only'); // visible: only the switch → visible screen scenario
const PREFETCH = Number(opt('--prefetch', 0));
const KEEP = argv.includes('--keep');
const SHOTS = shotsDir(argv, '/tmp/loom-term-connect');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-term-connect-'));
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
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
const port = await freePort();
const DIRECT = `http://127.0.0.1:${port}`;

// A TCP proxy that behaves like a link with the given round-trip time: a new
// connection is usable after one RTT (the TCP handshake) and every chunk takes
// RTT/2 in each direction, in order.
function delayProxy(target, rttMs) {
  const sockets = new Set();
  const server = net.createServer((client) => {
    const up = net.connect(target, '127.0.0.1');
    sockets.add(client); sockets.add(up);
    const lane = (from, to, startAt) => {
      let due = startAt;
      from.on('data', (chunk) => {
        due = Math.max(due, Date.now() + rttMs / 2);
        setTimeout(() => { if (!to.destroyed) to.write(chunk); }, Math.max(0, due - Date.now()));
      });
      from.on('end', () => setTimeout(() => to.end(), Math.max(0, due - Date.now())));
    };
    const opened = Date.now() + rttMs;
    lane(client, up, opened);
    lane(up, client, opened);
    const drop = () => { client.destroy(); up.destroy(); sockets.delete(client); sockets.delete(up); };
    client.on('error', drop); up.on('error', drop); client.on('close', drop); up.on('close', drop);
  });
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve({
    port: server.address().port,
    close: () => { for (const s of sockets) s.destroy(); server.close(); },
  })));
}

let chrome = null;
let proxy = null;
let failed = null;
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const median = (xs) => (xs.length ? [...xs].sort((a, b) => a - b)[Math.floor(xs.length / 2)] : null);
const pct = (xs, p) => (xs.length ? [...xs].sort((a, b) => a - b)[Math.min(xs.length - 1, Math.ceil(xs.length * p) - 1)] : null);
try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(DIRECT + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const REMOTE = RTT > 0 ? `http://127.0.0.1:${(proxy = await delayProxy(port, RTT)).port}` : DIRECT;

  // Workspace A: 3 shells. Workspace B: 8 shells, each with a scrollback and a
  // closing marker; the first is the visible tab.
  const dirA = path.join(HOME, 'proj-a');
  const dirB = path.join(HOME, 'proj-b');
  for (const p of [dirA, dirB]) { fs.mkdirSync(p, { recursive: true }); spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: p, env }); }
  const wsA = await createProjectFixture((p, b, m) => api(m, p, b), 'tc-a', [dirA], { focus: [dirA] });
  const wsB = await createProjectFixture((p, b, m) => api(m, p, b), 'tc-b', [dirB], { focus: [dirB] });
  const bash = ['/bin/bash', '--norc', '--noprofile'];
  const shell = (ws, dir, i, tag) => api('POST', '/api/terminals', { ws: ws.id, cwd: dir, command: bash, cols: 120, rows: 30, context: 'root:' + dir });
  const termsA = [], termsB = [];
  for (let i = 0; i < 3; i++) termsA.push(await shell(wsA, dirA, i, 'a'));
  // Assertion mode: tab 6 is a login shell (shell integration on) that runs two
  // commands before the page exists, so its command blocks can be checked.
  const BLOCKS = 5;
  for (let i = 0; i < 8; i++) termsB.push(!PROBE && i === BLOCKS ? await api('POST', '/api/terminals', { ws: wsB.id, cwd: dirB, cols: 120, rows: 30, context: 'root:' + dirB }) : await shell(wsB, dirB, i, 'b'));
  const mark = (t) => `MARK-${t.id.slice(0, 8)}-END`;
  for (const t of [...termsA, ...termsB]) {
    if (!PROBE && t === termsB[BLOCKS]) continue;
    await api('POST', `/api/terminals/${t.id}/input`, { data: `PS1='$ '; seq -f "row %05g" 1 3000; echo ${mark(t)}\r` });
  }
  if (!PROBE) {
    await sleep(1200); // the login shell starts and injects its integration
    await api('POST', `/api/terminals/${termsB[BLOCKS].id}/input`, { data: `true\rfalse\recho ${mark(termsB[BLOCKS])}\r` });
  }
  await sleep(2500);

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  const wsLog = [];
  const loadMs = []; // probe: navigate → page ready, every load
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Network.webSocketCreated', (p) => wsLog.push({ rid: p.requestId, url: p.url, created: Date.now(), opened: null }));
  page.on('Network.webSocketHandshakeResponseReceived', (p) => { const w = wsLog.find((x) => x.rid === p.requestId); if (w) w.opened = Date.now(); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Network.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.clear(); localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsA.id))});
    window.__watch = (id, marker, label) => { const t0 = performance.now(); window.__marks = window.__marks || {};
      const tick = () => { const p = __loom.term.paneOf(id) || __loom.term.termPool.get(id); const b = p?.term?.buffer?.active;
        if (b) for (let i = b.length - 1; i >= Math.max(0, b.length - 60); i--) if (b.getLine(i)?.translateToString(true).includes(marker)) { window.__marks[label] = performance.now() - t0; return; }
        requestAnimationFrame(tick); };
      tick(); };` });
  async function until(js, msg, timeout = 10000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(40);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const ioUrl = (u) => { try { return /^\/api\/terminals\/([^/]+)\/io$/.exec(new URL(u).pathname); } catch { return null; } };
  const ioLog = () => wsLog.filter((w) => ioUrl(w.url)).map((w) => ({ id: decodeURIComponent(ioUrl(w.url)[1]), created: w.created, opened: w.opened }));
  const allConnected = `(() => { const c = __loom.term.backgroundConnections?.(); const ps = [...__loom.term.termPool.panes.values()]; return (!c || (c.queued === 0 && c.inflight === 0)) && ps.length > 0 && ps.every((p) => p.sock && p.sock.open && !p.syncing); })()`;
  const switchTo = async (ws) => {
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && __loom.term.workspaceStatus() === 'ready'`, '切到工作区 ' + ws.name, 40000);
  };
  const load = async () => {
    wsLog.length = 0;
    const t0 = Date.now();
    await page.send('Page.navigate', { url: `${REMOTE}/?t=${encodeURIComponent(token)}` });
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 90000);
    loadMs.push(Date.now() - t0);
    await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)} && __loom.term.workspaceStatus() === 'ready'`, '从工作区 A 启动', 40000);
    await until(`__loom.term.allPanes().filter((p) => p.sock && p.sock.open && !p.syncing).length >= 1`, 'A 的可见终端 live', 40000);
    await ev(`(() => { const b = document.querySelector('.tabbar .tools [aria-label="VS Code"]'); if (b && b.getAttribute('aria-pressed') === 'true') b.click(); })()`);
  };
  const settle = async (max = 15000) => { await until(allConnected, '全部终端已连上', max).catch(() => null); };
  const hasMark = (t) => `(() => { const p = __loom.term.paneOf(${JSON.stringify(t.id)}) || __loom.term.termPool.get(${JSON.stringify(t.id)}); const b = p?.term?.buffer?.active; if (!b) return false; for (let i = b.length - 1; i >= Math.max(0, b.length - 60); i--) if (b.getLine(i)?.translateToString(true).includes(${JSON.stringify(mark(t))})) return true; return false; })()`;

  if (!PROBE) {
    console.log('W1 真实 Argo：先可见再后台；来回切换不新建 WS');
    await load();
    await until(allConnected, 'A 的 3 个终端都连上', 30000);
    wsLog.length = 0;
    await switchTo(wsB);
    await until(hasMark(termsB[0]), '可见终端出画面', 20000);
    await until(allConnected, 'B 的 8 个终端都连上', 40000);
    let log = ioLog();
    ok(log.length === 8 && new Set(log.map((w) => w.id)).size === 8, `B 的 8 个终端各连一次（${log.length} 条 io WS）`);
    if (!BASELINE) {
      ok(log[0].id === termsB[0].id, '第一条 io WS 是可见 tab 的终端');
      ok(log[1].id === termsB[1].id && log[1].created - log[0].created < 50, `第二条是紧跟其后那个 tab 的终端，和可见终端在同一个 task 里创建（相隔 ${log[1].created - log[0].created} ms）`);
      ok(log.slice(2).every((w) => w.created >= log[0].opened), '可见终端握手完成之后，后台才开始连其余的隐藏终端');
    }
    for (const t of termsB) ok(await ev(hasMark(t)), `终端 ${t.id.slice(0, 6)} 的画面（含结尾标记）已在 xterm 里`);
    // A terminal nobody has looked at still has its command blocks: they come
    // from the snapshot the background connection receives.
    const blocks = await ev(`[...__loom.term.paneOf(${JSON.stringify(termsB[BLOCKS].id)}).blocks.recs.values()].map((x) => [x.b.command, x.b.exit])`);
    ok(blocks.some((b) => b[0] === 'false' && b[1] === 1) && blocks.some((b) => b[0] === 'true' && b[1] === 0), `从没显示过的终端，命令块在后台连接后已重建（${JSON.stringify(blocks)}）`);
    await ev(`window.__socks = new Map([...__loom.term.termPool.panes].map(([id, p]) => [id, p.sock])); 0`);
    wsLog.length = 0;
    for (let i = 0; i < 5; i++) { await switchTo(wsA); await switchTo(wsB); }
    await sleep(1500);
    ok(ioLog().length === 0, `A↔B 来回切换 10 次，新建的终端 io WS 数为 0（实际 ${ioLog().length}）`);
    ok(await ev(`[...__loom.term.termPool.panes].every(([id, p]) => p.sock === window.__socks.get(id))`), '11 个 pane 的 socket 对象都没有被替换');
    for (const t of termsB) { await ev(`__loom.term.focusTerminal(${JSON.stringify(t.id)})`); await sleep(60); }
    await sleep(500);
    ok(ioLog().length === 0, `逐个显示 B 的 8 个 tab 之后，新建 WS 仍为 0（实际 ${ioLog().length}）`);
    // The terminal program retitles itself (a real OSC 0 through ptyd) while
    // its tab is hidden.
    await ev(`__loom.term.focusTerminal(${JSON.stringify(termsB[0].id)})`);
    await sleep(300);
    const title = 'TT-' + Date.now().toString(36);
    await api('POST', `/api/terminals/${termsB[5].id}/input`, { data: `printf '\\033]0;${title}\\007'\r` });
    await until(`[...document.querySelectorAll('.tabbar .tab')].some((el) => el.textContent.includes(${JSON.stringify(title)}))`, '隐藏 tab 的标题更新', 8000);
    ok(true, `隐藏 tab 的标题更新为 ${title}`);
    ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
    console.log(`E2E（term-connect）通过`);
  } else {
    console.log(`测量：RTT ${RTT} ms，${path.basename(loomd)}，每项 ${RUNS} 次`);
    const result = { loomd: loomd, rtt: RTT, runs: RUNS, switchToVisible: [], hiddenNext: [], hiddenLast: [], hiddenSettled: [], bgDone: [], echo: [], title: [] };
    // The scenarios run inside the page, so the numbers do not include the
    // harness's own polling round trips.
    await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
      window.__paneOf = (id) => __loom.term.paneOf(id) || __loom.term.termPool.get(id);
      window.__hasMark = (id, marker) => { const b = __paneOf(id)?.term?.buffer?.active; if (!b) return false; for (let i = b.length - 1; i >= Math.max(0, b.length - 60); i--) if (b.getLine(i)?.translateToString(true).includes(marker)) return true; return false; };
      window.__waitMark = (id, marker, limit = 20000) => new Promise((res) => { const t = performance.now(); const tick = () => { if (__hasMark(id, marker)) res(performance.now()); else if (performance.now() - t > limit) res(null); else requestAnimationFrame(tick); }; tick(); });
      window.__type = async (id, n, every) => { const p = __paneOf(id); const out = []; let typed = '';
        for (let k = 0; k < n; k++) { const c = String.fromCharCode(97 + (k % 26)); typed += c; const t = performance.now(); p.sendInput(new TextEncoder().encode(c));
          const lat = await new Promise((res) => { const tick = () => { const b = p.term.buffer.active; const line = b.getLine(b.baseY + b.cursorY)?.translateToString(true) || ''; if (line.endsWith(typed)) res(performance.now() - t); else if (performance.now() - t > 3000) res(null); else requestAnimationFrame(tick); }; tick(); });
          out.push(lat); await new Promise((r) => setTimeout(r, every)); }
        p.sendInput(new TextEncoder().encode('\\x15')); return out; };
      // click → visible screen; then (optionally) a hidden tab right away, or typing for a while
      window.__switchScenario = async ({ ws, vis, vmark, tgt, tmark, keys, every, pre }) => {
        if (pre) { __loom.prefetch.hover({ key: 'ws:' + ws, ws }); await new Promise((r) => setTimeout(r, pre)); }
        const t0 = performance.now(); __loom.switchWorkspace(ws);
        const tv = await __waitMark(vis, vmark); if (tv === null) return { visible: null };
        const r = { visible: tv - t0 };
        if (tgt) { const sock = __paneOf(tgt)?.sock?.state || 'none'; const t1 = performance.now(); __loom.term.focusTerminal(tgt); const th = await __waitMark(tgt, tmark); r.hidden = th === null ? null : th - t1; r.hiddenAt = t1 - t0; r.sock = sock; }
        if (keys) r.echo = await __type(vis, keys, every);
        return r; };
      window.__bgDone = (ws) => { const t0 = performance.now(); __loom.switchWorkspace(ws);
        return new Promise((res) => { const tick = () => { const ps = [...__loom.term.termPool.panes.values()]; const c = __loom.term.backgroundConnections?.();
          if (ps.length >= 11 && ps.every((p) => p.sock && p.sock.open && !p.syncing) && (!c || (c.queued === 0 && c.inflight === 0))) res(performance.now() - t0);
          else if (performance.now() - t0 > 40000) res(null); else setTimeout(tick, 25); }; tick(); }); };
      window.__hiddenNow = async (tgt, tmark) => { const t1 = performance.now(); __loom.term.focusTerminal(tgt); const th = await __waitMark(tgt, tmark); return th === null ? null : th - t1; };
    ` });
    for (let run = 0; run < RUNS; run++) {
      if (ONLY === 'bgdone') {
        await load(); await settle(20000);
        const ms = await ev(`__bgDone(${JSON.stringify(wsB.id)})`);
        result.bgDone.push(ms === null ? 'timeout' : Math.round(ms));
        console.log(`  run ${run + 1}: all 11 terminals connected ${result.bgDone.at(-1)} ms after the click`);
        continue;
      }
      if (/^(next|last|tab[1-7])$/.test(ONLY || '')) {
        const idx = ONLY === 'next' ? 1 : ONLY === 'last' ? 7 : Number(ONLY.slice(3));
        await load(); await settle(20000);
        wsLog.length = 0;
        const t0 = Date.now();
        const r = await ev(`__switchScenario(${JSON.stringify({ ws: wsB.id, vis: termsB[0].id, vmark: mark(termsB[0]), tgt: termsB[idx].id, tmark: mark(termsB[idx]) })})`);
        const hid = r.hidden === null || r.hidden === undefined ? 'timeout' : Math.round(r.hidden);
        (result.tabs ||= {})[idx] ||= []; result.tabs[idx].push(hid); result[idx === 1 ? 'hiddenNext' : 'hiddenLast'].push(hid);
        const names = new Map(termsB.map((t, i) => [t.id, 'T' + i]));
        console.log(`  run ${run + 1}: visible ${Math.round(r.visible)} ms, tab ${idx} ${hid} ms (click at +${Math.round(r.hiddenAt)} ms, sock ${r.sock})`);
        if (argv.includes('--ws-order')) console.log('     WS: ' + wsLog.slice(0, 20).map((w) => `${ioUrl(w.url) ? names.get(decodeURIComponent(ioUrl(w.url)[1])) : new URL(w.url).pathname.replace('/api/', '')}@${w.created - t0}${w.opened ? '→' + (w.opened - t0) : ''}`).join(' '));
        continue;
      }
      const spec = (over) => `__switchScenario(${JSON.stringify({ ws: wsB.id, vis: termsB[0].id, vmark: mark(termsB[0]), pre: PREFETCH, ...over })})`;
      // visible screen, with 5 s of typing starting the moment it appears (the rest of the workspace is still connecting)
      await load(); await settle(20000);
      wsLog.length = 0;
      const tSwitch = Date.now();
      const typing = await ev(spec({ keys: 40, every: 125 }));
      if (argv.includes('--ws-order') && (run === 0 || ONLY === 'visible')) console.log('  · 切换后 WebSocket 创建顺序（相对点击，ms）：' + wsLog.slice(0, 16).map((w) => `${ioUrl(w.url) ? 'io:' + decodeURIComponent(ioUrl(w.url)[1]).slice(0, 4) : new URL(w.url).pathname.replace('/api/', '')}@${w.created - tSwitch}${w.opened ? '→' + (w.opened - tSwitch) : ''}`).join(' '));
      result.switchToVisible.push(typing.visible === null ? 'timeout' : Math.round(typing.visible));
      result.echo.push(...(typing.echo || []).filter((x) => x !== null));
      result.echoLost = (result.echoLost || 0) + (typing.echo || []).filter((x) => x === null).length;
      if (ONLY === 'visible') { console.log(`  run ${run + 1}: visible ${result.switchToVisible.at(-1)} ms`); continue; }
      await settle(20000);
      // a hidden tab after the background connections finished
      const settled = await ev(`__hiddenNow(${JSON.stringify(termsB[3].id)}, ${JSON.stringify(mark(termsB[3]))})`);
      result.hiddenSettled.push(settled === null ? 'timeout' : Math.round(settled));
      // the title of a hidden tab
      const title = 'TT-' + Date.now().toString(36);
      await ev(`__loom.term.focusTerminal(${JSON.stringify(termsB[0].id)})`);
      await sleep(300);
      const sent = Date.now();
      await api('POST', `/api/terminals/${termsB[6].id}/input`, { data: `printf '\\033]0;${title}\\007'\r` });
      result.title.push(await until(`[...document.querySelectorAll('.tabbar .tab')].some((el) => el.textContent.includes(${JSON.stringify(title)}))`, '标题', 6000).then(() => Date.now() - sent, () => 'none'));
      // a hidden tab the moment the visible screen appeared: the next one, then the last one
      for (const [label, idx] of [['hiddenNext', 1], ['hiddenLast', 7]]) {
        await load(); await settle(20000);
        const r = await ev(spec({ tgt: termsB[idx].id, tmark: mark(termsB[idx]) }));
        result[label].push(r.hidden === null || r.hidden === undefined ? 'timeout' : Math.round(r.hidden));
        (result[label + 'At'] ||= []).push(r.hiddenAt === undefined ? 'no visible screen' : `+${Math.round(r.hiddenAt)}ms ${r.sock}`);
      }
      console.log(`  run ${run + 1}: visible ${result.switchToVisible.at(-1)} ms, next ${result.hiddenNext.at(-1)} ms (${result.hiddenNextAt.at(-1)}), last ${result.hiddenLast.at(-1)} ms (${result.hiddenLastAt.at(-1)}), settled ${result.hiddenSettled.at(-1)} ms, title ${result.title.at(-1)}`);
    }
    const nums = (xs) => xs.filter((x) => typeof x === 'number');
    result.loadMs = loadMs;
    result.summary = {
      switchToVisible: median(nums(result.switchToVisible)), hiddenNext: median(nums(result.hiddenNext)), hiddenLast: median(nums(result.hiddenLast)), hiddenSettled: median(nums(result.hiddenSettled)),
      loadReadyMedian: median(loadMs),
      bgDone: median(nums(result.bgDone)),
      switchToVisibleAll: result.switchToVisible,
      timeouts: ['switchToVisible', 'hiddenNext', 'hiddenLast', 'hiddenSettled'].reduce((n, k) => n + result[k].filter((x) => x === 'timeout').length, 0),
      echoMedian: Math.round(median(result.echo)), echoP95: Math.round(pct(result.echo, 0.95)), echoMax: Math.round(Math.max(...result.echo)), echoLost: result.echoLost, echoN: result.echo.length,
      titleUpdated: result.title.filter((x) => x !== 'none').length + '/' + result.title.length, titleMs: median(result.title.filter((x) => x !== 'none')),
    };
    console.log(JSON.stringify(result.summary));
    if (OUT) fs.writeFileSync(OUT, JSON.stringify(result, null, 1));
  }
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  try { await chrome?.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  proxy?.close();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  if (failed) console.log('E2E（term-connect）失败');
  process.exit(failed ? 1 : 0);
}
