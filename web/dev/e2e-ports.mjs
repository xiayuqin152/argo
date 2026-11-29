#!/usr/bin/env node
// Workspace port preview against a real private loomd + Chromium/WebKit:
// a terminal starts a real HTTP server, the status bar counts it, the popover
// lists the port, and each action emits the right request. Private HOME/XDG,
// random loopback ports; never touches the user's Loom/Orca/live daemon.
//
//   node web/dev/e2e-ports.mjs [--engine chromium|webkit] [--loomd <path>] [--shots <dir>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { flag, loomdBinary, opt, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const ENGINE = opt(argv, '--engine', 'chromium');
if (!['chromium', 'webkit'].includes(ENGINE)) throw new Error(`--engine 需要 chromium 或 webkit，收到 ${ENGINE}`);
const SHOTS = shotsDir(argv, '/tmp/argo-feedback-20261101/ports-evidence');
const KEEP = flag(argv, '--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-ports-e2e-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
});
let loomd = loomdBinary(argv);
// safePath intentionally omits these non-agent host tools. FT57-03 needs the
// real systemd scope implementation, not a simulated scanner or a fallback.
for (const name of ['systemd-run', 'loginctl']) {
  const source = `/usr/bin/${name}`;
  if (fs.existsSync(source)) fs.symlinkSync(source, path.join(BIN, name));
}
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });
// Never touch the live gateway on 6779: this private daemon picks a free port.
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
}), { mode: 0o600 });

let chrome = null;
let failed = null;
let terminal = null;
let found = null;
let term2 = null;
const extra = []; // FT57-02: the second terminal and servers started below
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
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'ports', [proj]);
  const CTX = 'root:' + proj;

  console.log('后端：工作区终端里的真实 HTTP 服务被归属到该终端');
  const httpPort = await freePort();
  terminal = await api('POST', '/api/terminals', {
    ws: ws.id, cwd: proj, command: ['/bin/bash', '--norc', '--noprofile'],
    cols: 120, rows: 30, title: '端口测试', context: CTX,
  });
  await api('POST', `/api/terminals/${terminal.id}/input`, { data: `python3 -m http.server ${httpPort} --bind 127.0.0.1 &\r` });
  const portsFor = () => api('GET', `/api/workspaces/${ws.id}/ports`);
  for (let i = 0; i < 200; i++) {
    found = (await portsFor()).ports.find((p) => p.port === httpPort);
    if (found) break;
    await sleep(100);
  }
  ok(found, `端口 ${httpPort} 被扫描到`);
  ok(found.terminal === terminal.id && found.title === '端口测试', '归属到启动它的终端与标题');
  ok(found.loopback === true && found.address === '127.0.0.1', '只监听 127.0.0.1 时 loopback=true');
  ok(found.process === 'python3' && found.pid > 0, `进程名是 comm（${found.process}，PID ${found.pid}）`);

  // FT57-02: a second terminal for the 「正在看」 case below.
  term2 = await api('POST', '/api/terminals', {
    ws: ws.id, cwd: proj, command: ['/bin/bash', '--norc', '--noprofile'], cols: 120, rows: 30, title: '端口测试2', context: CTX,
  });
  extra.push(term2.pid);
  chrome = await launchEngine(ENGINE, [], env);
  const page = await chrome.connect();
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    if (window === window.top) {
      window.__posts = [];
      window.__opened = [];
      window.__copied = null;
      // The native layout mirror (and host-scoped shell posts) require the
      // shell identity alongside the message handler; without it the page
      // raises a persistent layout-save error toast that covers the popover.
      window.loomNative = { hostID: 'fixture-host' };
      window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } };
      window.open = (u) => { window.__opened.push(String(u)); return null; };
      Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: (u) => { window.__copied = String(u); return Promise.resolve(); } } });
    }
  ` });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  // FT57-02 skips terminals the user looks at; that needs a focused window.
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  async function until(js, msg, timeout = 12000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(80);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  async function shot(name, width, height = 800) {
    if (width) await page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${name}.png`);
    fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
    console.log('  📷', file);
  }
  async function click(expr) {
    const r = await ev(`(() => { const e = ${expr}; if (!e) throw new Error('missing click target'); e.scrollIntoView({block:'nearest'}); const b = e.getBoundingClientRect(); return {x:b.left + b.width/2, y:b.top + b.height/2}; })()`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await sleep(120);
  }

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到端口工作区');
  await until(`(() => { const e = document.querySelector('.sb-item.ports'); return e && !e.hidden && e.textContent.trim() === '1'; })()`, '状态栏显示紧凑端口计数 1', 15000);
  ok(true, '状态栏只在有端口时显示图标加数字（无「端口」文字）');

  const item = `document.querySelector('.sb-item.ports')`;
  await click(item);
  await until(`!!document.querySelector('.ports-pop .ports-row')`, '弹层列出端口');
  const rowText = await ev(`document.querySelector('.ports-pop .ports-row').textContent`);
  ok(rowText.includes(`:${httpPort}`) && rowText.includes('python3') && rowText.includes('端口测试'), `弹层行：${rowText}`);

  console.log('一次点击：端口转发与设备通道两个分组同时显示，不用再点一次');
  ok(await ev(`!!document.querySelector('.ports-pop .ports-group') && !!document.querySelector('.ports-pop .channels-group')`), '弹层同时包含端口分组和通道分组');
  ok(await ev(`document.querySelector('.ports-pop .channels-group').textContent.includes('Mac 端口与设备通道')`), '通道分组标题清楚');
  ok(await ev(`!!document.querySelector('.ports-pop .channels-group .channel-status')`), '设备通道列表直接渲染，没有二级展开入口');
  ok(await ev(`!document.querySelector('.ports-pop .ports-mac') && !document.querySelector('.ports-pop .ports-back')`), '旧的「再点一次」入口和返回按钮已移除');
  ok(await ev(`${item}.title.includes('监听端口') && ${item}.getAttribute('aria-label').includes('设备通道')`), '完整说明在悬停提示和无障碍标签里');
  ok(await ev(`${item}.querySelectorAll('.sb-count').length === 1 && ${item}.textContent.trim() === '1'`), '数量为 0 的通道不显示计数段');
  const geometry = await ev(`(() => { const p=document.querySelector('.ports-pop').getBoundingClientRect(), i=${item}.getBoundingClientRect(); return { bottom:p.bottom, itemTop:i.top, height:p.height, viewport:innerHeight }; })()`);
  ok(geometry.bottom <= geometry.itemTop && geometry.itemTop - geometry.bottom <= 12, '端口弹层底边贴着底栏入口');
  ok(geometry.height <= geometry.viewport / 2 + 1, '端口弹层高度不超过视口一半');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await until(`!document.querySelector('.ports-pop')`, 'Esc 关闭端口弹层');
  ok(await ev(`document.activeElement === ${item}`), 'Esc 后焦点回到底栏端口入口');
  await click(item);
  await until(`!!document.querySelector('.ports-pop .ports-row')`, '焦点回归后重新打开端口弹层');

  console.log('动作：Argo 浏览器 / 系统浏览器 / 复制');
  await click(`document.querySelector('.ports-pop .ports-row button[title="在 Argo 浏览器打开"]')`);
  const wantURL = `http://localhost:${httpPort}/`;
  await until(`window.__posts.some(m => m.type === 'browser' && m.op === 'open' && m.url === ${JSON.stringify(wantURL)} && m.ws === ${JSON.stringify(ws.id)})`, 'Argo 浏览器打开请求');
  ok(true, `Argo 浏览器请求 ${wantURL}`);

  await click(item);
  await until(`!!document.querySelector('.ports-pop .ports-row')`, '重新打开弹层');
  await click(`document.querySelector('.ports-pop .ports-row button[title="在系统浏览器打开"]')`);
  await until(`window.__posts.some(m => m.type === 'openPort' && m.port === ${httpPort})`, '系统浏览器端口请求');
  ok(true, '系统浏览器请求交给 Mac 侧决定本地/转发');

  await click(item);
  await until(`!!document.querySelector('.ports-pop .ports-row')`, '再次打开弹层');
  await click(`document.querySelector('.ports-pop .ports-row button[title="复制地址"]')`);
  await until(`window.__copied === ${JSON.stringify(wantURL)}`, '复制地址');
  ok(true, `复制 ${wantURL}`);

  console.log('FT57-02：新起的服务弹一次带按钮的 toast；加载时已有的、正在看的终端不弹');
  const portToasts = `[...document.querySelectorAll('.toasts .toast')].filter((t) => t.textContent.includes('起了服务'))`;
  ok(await ev(`${portToasts}.length === 0`), '页面加载时已在跑的端口不提示');
  const terms = `import('/js/terminals.js')`;
  await until(`${terms}.then((m) => !!m.paneOf(${JSON.stringify(term2.id)}))`, '页面有第二个终端');
  await ev(`${terms}.then((m) => m.focusTerminal(${JSON.stringify(term2.id)}))`);
  await until(`${terms}.then((m) => m.visiblePane('terminal:${term2.id}') && !m.visiblePane('terminal:${terminal.id}'))`, '只有第二个终端在屏幕上');
  let count = 1;
  // BG228-01: a toast needs two scans in a row and a port outside the kernel
  // ephemeral range. Outside run-e2e.sh freePort() is a :0 port (inside it), so
  // pick a bindable one below the range the server reports.
  const eph = (await portsFor()).ephemeral;
  ok(Number.isInteger(eph?.low) && eph.low <= eph.high, `端口接口带内核随机端口范围 ${eph?.low}-${eph?.high}`);
  const bindable = (n) => new Promise((resolve) => {
    const s = net.createServer();
    s.once('error', () => resolve(false));
    s.listen(n, '127.0.0.1', () => s.close(() => resolve(true)));
  });
  const quietPort = async () => {
    const n = await freePort();
    if (n < eph.low || n > eph.high) return n;
    for (let p = eph.low - 1 - Math.floor(Math.random() * 2000); p > 1024; p--) if (await bindable(p)) return p;
    throw new Error('随机端口范围以下没有空闲端口');
  };
  const randomPort = () => new Promise((resolve) => {
    const s = net.createServer();
    s.listen(0, '127.0.0.1', () => { const n = s.address().port; s.close(() => resolve(n)); });
  });
  const startServer = async (t, n) => {
    await api('POST', `/api/terminals/${t.id}/input`, { data: `python3 -m http.server ${n} --bind 127.0.0.1 &\r` });
    for (let i = 0; i < 200; i++) {
      const hit = (await portsFor()).ports.find((p) => p.port === n);
      if (hit) { extra.push(hit.pid); count++; break; }
      await sleep(100);
    }
    await until(`document.querySelector('.sb-item.ports').textContent.trim() === '${count}'`, `状态栏紧凑计数 ${count}`, 15000);
    return n;
  };
  const watched = await startServer(term2, await quietPort());
  const rnd = await randomPort();
  ok(rnd >= eph.low && rnd <= eph.high, `:0 端口 ${rnd} 落在随机范围内`);
  await startServer(terminal, rnd);
  const bPort = await startServer(terminal, await quietPort());
  const bToast = `${portToasts}.find((t) => t.textContent.includes(':${bPort}'))`;
  // two idle scans (10 s each) after the server shows up
  await until(`!!${bToast}`, `屏幕外终端起的 :${bPort} 弹 toast`, 30000);
  ok(true, `屏幕外终端起的 :${bPort} 连续两次扫描后弹 toast`);
  ok(await ev(`!${portToasts}.some((t) => t.textContent.includes(':${watched}'))`), `正在看的终端起的 :${watched} 不提示`);
  ok(await ev(`!${portToasts}.some((t) => t.textContent.includes(':${rnd}'))`), `随机范围内的 :${rnd} 不提示`);
  const tText = await ev(`${bToast}.querySelector('.toast-text').textContent`);
  ok(tText === `终端「端口测试」在 :${bPort} 起了服务（python3）`, `toast 写明终端、端口和进程：${tText}`);
  const btns = await ev(`[...${bToast}.querySelectorAll('button.toast-action')].map((b) => b.textContent).join('|')`);
  ok(btns === 'Argo 打开|系统浏览器', `两个按钮：${btns}`);
  await shot('port-notice-1280', 1280, 800);
  await click(`${bToast}.querySelectorAll('button.toast-action')[1]`);
  await until(`window.__posts.some(m => m.type === 'openPort' && m.port === ${bPort})`, 'toast「系统浏览器」请求');
  ok(await ev(`${portToasts}.length === 0`), '点按钮后 toast 关闭，此前的端口没有再提示');
  ok(await ev(`import('/js/commands.js').then((m) => m.all().some((c) => c.id === 'openPorts' && c.title === '打开端口…'))`), '命令面板提供「打开端口…」');

  console.log('FT57-03：后台化（setsid、子 shell 已退出）的服务按 scope 归属；没有 scope 时列在弹层底部');
  const bgPort = await quietPort();
  const pidFile = path.join(base, 'bg.pid');
  await api('POST', `/api/terminals/${terminal.id}/input`, { data: `(setsid sh -c 'echo $$ > ${pidFile}; exec python3 -m http.server ${bgPort} --bind 127.0.0.1' >/dev/null 2>&1 &)\r` });
  let bg = null;
  for (let i = 0; i < 200 && !bg; i++) {
    const v = await api('GET', `/api/workspaces/${ws.id}/ports?unowned=1`);
    const own = v.ports.find((p) => p.port === bgPort);
    const loose = (v.unowned || []).find((u) => u.port === bgPort);
    if (own || loose) bg = { v, own, loose };
    else await sleep(100);
  }
  if (fs.existsSync(pidFile)) extra.push(Number(fs.readFileSync(pidFile, 'utf8').trim()));
  ok(bg, `后台化的 :${bgPort} 出现在接口里`);
  if (bg.own) {
    ok(bg.own.terminal === terminal.id && !bg.v.unowned, `有 systemd user scope：归属到原终端，不带 unowned`);
  } else {
    ok(bg.loose.process === 'python3' && !('pid' in bg.loose) && !bg.v.ports.some((p) => p.port === bgPort), '没有 scope：只在 unowned 里，只有端口和进程名');
    ok(!('unowned' in (await portsFor())), '不带 ?unowned=1（弹层关着的轮询）不扫全部进程');
    ok(!bg.v.unowned.some((u) => u.port === port), 'Argo 自己的监听端口不算「不属于任何终端」');
    if (!(await ev(`!!document.querySelector('.ports-pop')`))) await click(item);
    const fold = `document.querySelector('.ports-pop details.ports-unowned')`;
    await until(`${fold}?.querySelector('summary').textContent === '另有 ${bg.v.unownedTotal} 个监听端口不属于任何终端（可能是后台化的进程）'`, '弹层底部一行「另有 N 个」');
    ok(await ev(`!${fold}.open && ![...document.querySelectorAll('.ports-pop .ports-row')].some((r) => r.textContent.includes(':${bgPort}'))`), '默认折叠，不进端口行（没有停止或打开按钮）');
    await click(`${fold}.querySelector('summary')`);
    ok(await ev(`${fold}.open && ${fold}.textContent.includes(':${bgPort} python3') && !${fold}.querySelector('button')`), `展开后列出 :${bgPort} python3，没有按钮`);
    await startServer(term2, await quietPort()); // a repaint of the popover
    ok(await ev(`!!document.querySelector('.ports-pop details.ports-unowned')?.open`), '弹层重画后仍保持展开');
    await shot('ports-unowned-1280', 1280, 800);
  }

  await sleep(3800); // let the copy toast clear before the UI screenshots
  if (!(await ev(`!!document.querySelector('.ports-pop')`))) await click(item);
  await until(`!!document.querySelector('.ports-pop')`, '截图前打开弹层');
  await shot('ports-1280', 1280, 800);
  await shot('ports-900', 900, 800);
  // Light-appearance shot of the same merged popover (dark is the page default).
  await ev(`document.documentElement.setAttribute('data-theme', 'light')`);
  await sleep(150);
  await shot('ports-1280-light', 1280, 800);
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  // Kill exactly the processes this run started (the scanned HTTP server and
  // the terminal shell), then let the private daemon stop the rest.
  for (const pid of [found?.pid, terminal?.pid, ...extra]) {
    if (Number.isInteger(pid) && pid > 0) { try { process.kill(pid, 'SIGKILL'); } catch { /* already gone */ } }
  }
  if (terminal) { try { await fetch(`${BASE}/api/terminals/${terminal.id}`, { method: 'DELETE', headers: { Authorization: 'Bearer ' + run('token').stdout.trim() } }); } catch { /* already gone */ } }
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log(`E2E（真实 Argo + ${ENGINE}）通过`);
