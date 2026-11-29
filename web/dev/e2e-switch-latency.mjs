#!/usr/bin/env node
// Cross-workspace switch ordering against a real loomd + ptyd. The terminal
// list is the switch's critical path (focus follows it), so it must be the
// first HTTP request the page issues after the click. Global data that does
// not depend on the workspace (agent profiles, Mac channels) must not come
// along on every switch.
//
//   node web/dev/e2e-switch-latency.mjs [--loomd <prebuilt loomd>] [--shots <dir>] [--keep]
//
// This asserts order, never wall-clock time: durations differ under load.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { fakeCLI, loomdBinary, recordOwned, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = shotsDir(argv, '/tmp/loom-switch-latency');
const KEEP = argv.includes('--keep');

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-switch-latency-'));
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
let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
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
for (const p of [projA, projB]) { fs.mkdirSync(p, { recursive: true }); spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: p, env }); }

let chrome = null;
let failed = null;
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
  const request = (p, body, method) => api(method || (body === undefined ? 'GET' : 'POST'), p, body);
  const wsA = await createProjectFixture(request, 'switch-a', [projA]);
  const wsB = await createProjectFixture(request, 'switch-b', [projB]);
  const agentA = await api('POST', '/api/agents', { ws: wsA.id, cwd: projA, profile: 'FakeClaude', context: 'root:' + projA, cols: 120, rows: 30 });
  const agentB = await api('POST', '/api/agents', { ws: wsB.id, cwd: projB, profile: 'FakeClaude', context: 'root:' + projB, cols: 120, rows: 30 });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  // Record the page's own HTTP issue order. A network event would only say
  // when Chromium got a connection; the contract here is what the page sends
  // first, so a fetch wrapper is the precise instrument.
  await page.send('Page.addScriptToEvaluateOnNewDocument', {
    source: `localStorage.setItem('loom.lastWs.self', ${JSON.stringify(JSON.stringify(wsA.id))});
      window.__http = [];
      const origFetch = window.fetch;
      window.fetch = function (input, init) {
        try { window.__http.push({ url: String(typeof input === 'string' ? input : (input && input.url) || ''), at: performance.now() }); } catch {}
        return origFetch.apply(this, arguments);
      };`,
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
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪');
  // B5: this click/focus scenario explicitly exercises opt-in sidebar follow.
  await ev(`__loom.app.settings.sidebarFollowOnPress = true`);
  ok(await ev(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`), '从工作区 A 启动');
  await until(`!!document.querySelector('.agent-row[data-id="agent:${agentB.id}"]')`, '侧栏出现工作区 B 的 Agent 行');
  ok(true, '工作区 B 的 Agent 行在侧栏可见');
  // The boot switch fills the global profile cache; the next switch must reuse
  // it. Wait for the read so the test does not race the first load.
  await until(`Array.isArray(__loom.app.profiles) && __loom.app.profiles.length > 0`, '全局 Agent 配置已缓存一次');

  // The sidebar refreshes the global terminal list from a 350 ms debounce and
  // a 20 s interval. A refresh scheduled before the click could otherwise be
  // the first request recorded in the switch window. Wait for the page to be
  // quiet (no new fetch for 800 ms): every request seen afterwards is caused
  // by the switch itself.
  const quiet = await ev(`new Promise((resolve) => {
    let seen = -1, since = performance.now();
    const timer = setInterval(() => {
      if (window.__http.length !== seen) { seen = window.__http.length; since = performance.now(); }
      else if (performance.now() - since >= 800) { clearInterval(timer); resolve(true); }
    }, 50);
    setTimeout(() => { clearInterval(timer); resolve(false); }, 15000);
  })`);
  ok(quiet, '切换前页面已静默 800 ms（没有在途的后台列表刷新）');

  const row = await ev(`(() => { const r = document.querySelector('.agent-row[data-id="agent:${agentB.id}"]'); r.scrollIntoView({ block: 'nearest' }); const b = r.getBoundingClientRect(); return { x: b.x + Math.min(40, b.width / 2), y: b.y + b.height / 2 }; })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: row.x, y: row.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: row.x, y: row.y, button: 'left', clickCount: 1 });
  await ev('window.__http.length = 0');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: row.x, y: row.y, button: 'left', clickCount: 1 });
  const focused = await until(`(() => { const p = document.activeElement?.closest?.('[data-pane]'); return p?.dataset.pane === ${JSON.stringify('terminal:' + agentB.id)}; })()`, '焦点落在工作区 B 的 Agent 终端');
  ok(focused, '跨工作区点击后焦点落在目标终端');
  await sleep(400); // let the list-triggered reads (agents, index) arrive
  const reqs = await ev('window.__http.slice()');
  const pathOf = (u) => { try { const x = new URL(u, location.href); return x.pathname + x.search; } catch { return u; } };
  const paths = reqs.map((r) => pathOf(r.url));
  const first = paths[0] || '';
  ok(first.startsWith('/api/terminals?') && new URL('http://x' + first).searchParams.get('ws') === wsB.id,
    `切换后第一个 HTTP 请求是目标工作区的终端列表（实际：${first || '无请求'}）`);
  ok(!paths.some((p) => p.startsWith('/api/agents/profiles')), '切换期间不重新请求全局 Agent 配置');
  ok(!paths.some((p) => p.startsWith('/api/channels')), '切换期间不重新请求全局 Mac 通道状态');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
  if (SHOTS) fs.writeFileSync(path.join(SHOTS, 'switch-latency-http.json'), JSON.stringify(reqs, null, 1));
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
