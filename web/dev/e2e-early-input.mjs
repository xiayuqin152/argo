#!/usr/bin/env node
// Typing into a terminal the moment it was created (PS-1, PS-2), on a real
// loomd + ptyd + bash behind a delay proxy, in Chromium and Playwright WebKit.
//
//   PS-1  the new terminal's WebSocket is still connecting: the first keys go
//         out over the HTTP fallback, and once the socket opens the shell
//         must still receive every key in typing order (no Enter overtaking).
//         Since N8 the page creates a terminal over its first socket, open
//         when the pane appears; the odd order rounds and the BG1-09/BG1-13
//         rounds create it the old way (POST, then the io upgrade) to keep
//         the fallback covered, the even rounds take the page's path.
//   PS-2  the editor iframe focuses itself while the user types into the
//         terminal (VS Code's workbench does that while it boots): no key may
//         land in the iframe and the terminal keeps the focus. Also when the
//         user's last key was a chord (⌘V, the new-terminal shortcut) and when
//         an Agent's `loomd ui open` arrives while the user types (BG1-10).
//   BG1-09 the first HTTP input request never answers: after its timeout the
//         rest still arrives in order over the socket and the page says so.
//   BG1-13 a linkage write (terminals.js writeTo) and a quick command's
//         submit (quickTo, loomd presses Enter) wait behind the input still
//         queued for HTTP instead of overtaking it.
//
// What bash executed is the oracle: two typed commands, each followed by
// Enter, append their line to a file; it must hold exactly both lines, in
// order. (The screen is not: keys that arrive before bash's readline starts
// are echoed by the tty and redrawn, which leaves stray characters.)
//
//   node web/dev/e2e-early-input.mjs [--loomd <path>] [--engines chromium,webkit]
//        [--nets 85,jitter] [--iters 4] [--steal-iters 3] [--only order,chord,…] [--keep]
//   node web/dev/e2e-early-input.mjs --real-vscode 30 [--engines webkit]
//        the real openvscode workbench reloads before every round, so its own
//        boot-time focus() races the typing (no fixture iframe); prints counts
//
// WebKit needs the Playwright/WPE environment of run-e2e.sh --webkit
// (LOOM_PLAYWRIGHT, wk-env.sh); without it the script exits 3 with
// 「WebKit 环境不可用」 instead of skipping that engine.
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, installVSCode, loomdBinary, recordOwned, runMarker, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINES = opt('--engines', 'chromium,webkit').split(',').filter(Boolean);
const NETS = opt('--nets', '85,jitter').split(',').filter(Boolean);
const ITERS = Number(opt('--iters', 4));
const STEAL_ITERS = Number(opt('--steal-iters', 3));
const REAL_VSCODE = Number(opt('--real-vscode', 0));
const ONLY = opt('--only') ? new Set(opt('--only').split(',')) : null;
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-early-input-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = { ...runMarker() };
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM|ARGO_E2E_RUN)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|no_proxy|NO_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME|PROMPT_COMMAND|PS1)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, { HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_DATA_HOME: path.join(base, 'data'), XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/bash', LANG: 'C.UTF-8' });
// Short, predictable prompt for the new terminals' bash (no user rc exists here).
fs.writeFileSync(path.join(HOME, '.bashrc'), "PS1='$ '\nunset PROMPT_COMMAND\n");
fs.writeFileSync(path.join(HOME, '.bash_profile'), '. ~/.bashrc\n');
const loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) fs.symlinkSync(loomd, path.join(BIN, 'argo'));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }), { mode: 0o600 });

async function loadPlaywright() {
  const p = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
  if (!fs.existsSync(p)) throw Object.assign(new Error(`WebKit 环境不可用：找不到 playwright-core（${p}）`), { unavailable: true });
  const mod = await import(pathToFileURL(p).href);
  return mod.default?.webkit ? mod.default : mod;
}
async function launch(pw, engine) {
  if (engine === 'chromium') return pw.chromium.launch({ executablePath: chromePath(), headless: true, args: ['--no-sandbox', '--disable-gpu'], env: { ...process.env, ...runMarker() } });
  try {
    return await pw.webkit.launch({ headless: true, timeout: 60000, env: { ...process.env, ...runMarker() } });
  } catch (e) {
    throw Object.assign(new Error('WebKit 环境不可用：' + e.message.split('\n')[0]), { unavailable: true });
  }
}

// web/dev/perf/delay-proxy.mjs in front of loomd: 85 = fixed RTT, jitter = 40–280 ms.
async function startProxy(port, net) {
  const args = net === 'jitter' ? ['--rtt-min', '40', '--rtt-max', '280'] : ['--rtt', String(Number(net))];
  const proc = spawn(process.execPath, [path.join(DIR, 'perf/delay-proxy.mjs'), '--target', `127.0.0.1:${port}`, ...args], { env: { ...process.env, ...runMarker() }, stdio: ['ignore', 'pipe', 'inherit'] });
  const addr = await new Promise((resolve, reject) => {
    let out = '';
    proc.stdout.on('data', (b) => { out += b; const m = /"proxy":"([^"]+)"/.exec(out); if (m) resolve(m[1]); });
    proc.once('exit', (c) => reject(new Error('delay-proxy 退出 ' + c)));
  });
  return { url: `http://${addr}`, close: () => proc.kill('SIGTERM') };
}

// A stand-in for the VS Code workbench behind loomd's /vscode/ proxy: the
// same structure (a same-origin document in the code panel's iframe) and the
// same call the workbench makes while it boots, element.focus() inside the
// frame. The test decides when it happens.
const WORKBENCH = `<!doctype html><meta charset="utf-8"><title>workbench fixture</title>
<meta id="vscode-workbench-web-configuration" data-settings="{}">
<textarea id="editor" aria-label="fixture editor"></textarea>
<script>
  const ed = document.getElementById('editor');
  window.received = '';
  document.addEventListener('keydown', (e) => { window.received += e.key.length === 1 ? e.key : '<' + e.key + '>'; });
  window.steal = () => ed.focus();
</script>`;

const ROUND = {
  order: 'PS-1 新建终端立即输入：shell 收到的顺序与内容完全一致',
  steal: 'PS-2 编辑器 iframe 在输入中途抢焦点：没有按键丢失，焦点仍在终端',
  chord: 'BG1-10 新终端里只按过组合键（Alt+B）后编辑器抢焦点：焦点回到终端，之后的输入完整',
  agent: 'BG1-10 输入中途 Agent 执行 argo ui open、编辑器随即抢焦点：焦点回到终端，输入完整',
  held: 'BG1-09 第一个 HTTP 输入请求卡住：超时后其余输入经 WS 按序到达，并提示可能没有送达',
  link: 'BG1-13 联动写入排在仍在等 HTTP 的输入之后，不越过',
  submit: 'BG1-13 快捷命令的 submit（Argo 代按回车）排在仍在等 HTTP 的输入之后，不越过',
};
let failed = null;
let fakeVS = null;
const results = [];
// Every round runs; a failed check is reported at once and fails the script at the end.
const failures = [];
const ok = (cond, msg) => { if (!cond) { failures.push(msg); console.log('  ✗', msg); } else console.log('  ✓', msg); };
try {
  installVSCode(loomd, env);
  const state = path.join(env.XDG_STATE_HOME, 'loom');
  if (!REAL_VSCODE) {
    fs.mkdirSync(path.join(state, 'vscode'), { recursive: true, mode: 0o700 });
    fakeVS = http.createServer((_req, res) => { res.setHeader('Content-Type', 'text/html; charset=utf-8'); res.end(WORKBENCH); });
    await new Promise((r) => fakeVS.listen(path.join(state, 'vscode/server.sock'), r));
  }
  const port = await freePort();
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const DIRECT = `http://127.0.0.1:${port}`;
  const api = async (method, p, body) => {
    const res = await fetch(DIRECT + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const dir = path.join(HOME, 'proj');
  fs.mkdirSync(dir, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: dir, env });
  fs.writeFileSync(path.join(dir, 'opened-by-agent.txt'), 'opened by an Agent\n');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'early-input', [dir], { focus: [dir] });

  const pw = await loadPlaywright();
  for (const engine of ENGINES) {
    const browser = await launch(pw, engine);
    try {
      for (const net of REAL_VSCODE ? [NETS[0]] : NETS) {
        const proxy = await startProxy(port, net);
        try {
          const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
          const page = await context.newPage();
          const pageErrors = [];
          // The real workbench asks open-vsx.org for extensions; the sandbox has no network.
          page.on('pageerror', (e) => { if (!(REAL_VSCODE && /open-vsx\.org/.test(e.message))) pageErrors.push(e.message); });
          await page.addInitScript((wsId) => {
            localStorage.clear();
            localStorage.setItem('loom.lastWs', JSON.stringify(wsId));
            // BG1-10: the editor focuses itself as soon as the page has handled an
            // Agent's ui open (as VS Code does when it shows the file), before the
            // user's next key. This listener runs before the page's own handler.
            const Native = window.WebSocket;
            window.WebSocket = class extends Native {
              constructor(...args) {
                super(...args);
                this.addEventListener('message', (e) => {
                  if (!window.__agentSteal || typeof e.data !== 'string' || !e.data.includes('"op":"open"')) return;
                  window.__agentSteal = false;
                  setTimeout(() => document.querySelector('.code-frame:not([hidden]) iframe').contentWindow.steal(), 0);
                });
              }
            };
          }, ws.id);
          await page.goto(`${proxy.url}/?t=${encodeURIComponent(token)}`);
          await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 90000 });
          await page.waitForFunction((id) => __loom.app.wsId === id && __loom.term.workspaceStatus() === 'ready', ws.id, { timeout: 40000 });
          // Files are now the default right panel; this focus-steal scenario
          // explicitly opens VS Code.
          await page.evaluate(() => window.loom.command('toggleCode'));
          // The editor panel shows this workspace's folder: its iframe is the one
          // that will take the focus.
          await page.waitForFunction(() => !!document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument?.body, null, { timeout: REAL_VSCODE ? 120000 : 30000 });
          if (REAL_VSCODE) await page.waitForFunction(() => !!document.querySelector('.code-frame:not([hidden]) iframe').contentDocument.querySelector('.monaco-workbench'), null, { timeout: 120000 });
          const label = `${engine}/${net}`;
          const rounds = REAL_VSCODE ? [['vscode', REAL_VSCODE]] : [['order', ITERS], ...(net === NETS[0] ? [['steal', STEAL_ITERS], ['chord', Number(opt('--chord-iters', 2))], ['agent', 2], ['held', 1], ['link', 2], ['submit', 1]] : [])];
          for (const [kind, n] of rounds.filter(([k]) => !ONLY || ONLY.has(k))) {
            const lost = [];
            let connectingAtFirstKey = 0, stolen = 0;
            const echo = [];
            for (let i = 0, retries = 0; i < n; i++) {
              const one = await typeIntoNewTerminal(page, { kind, i });
              // The socket opened before the first key: no HTTP request to hold, run it again.
              if ((kind === 'held' || kind === 'link' || kind === 'submit') && one.heldHits === 0 && retries++ < 3) { i--; continue; }
              if (one.connecting) connectingAtFirstKey++;
              if (one.steals) stolen++;
              if (one.firstEchoMs !== null) echo.push(one.firstEchoMs);
              if (!one.ok) lost.push(one);
            }
            echo.sort((a, b) => a - b);
            const row = { label, kind, n, lost: lost.length, connectingAtFirstKey, stolen, firstEcho: echo };
            results.push(row);
            console.log(`${label} ${kind}: ${n - lost.length}/${n} 完全一致；首键时 WS 未打开 ${connectingAtFirstKey}/${n}；输入期间编辑器抢焦点 ${stolen}/${n}；首键回显 ms 中位 ${echo[Math.floor(echo.length / 2)] ?? '-'}（${echo.join(',')}）`);
            for (const l of lost.slice(0, 3)) console.log('    ✗', JSON.stringify(l));
            if (REAL_VSCODE) continue;
            if (kind === 'order') ok(connectingAtFirstKey > 0, `${label}：至少一轮在 WS 还在连接时开始输入（${connectingAtFirstKey}/${n}），覆盖到 HTTP 回退`);
            ok(lost.length === 0, `${label} ${ROUND[kind]}（${n - lost.length}/${n}）`);
          }
          if (!REAL_VSCODE && !ONLY && net === NETS[0]) {
            // The editor the user asks for still gets the keyboard right after typing.
            const asked = await askedEditorFocus(page);
            ok(asked.frameHasFocus && asked.received === 'zz', `${label} 刚在终端输入后执行「聚焦编辑器」，编辑器拿到焦点并收到后续按键（${JSON.stringify(asked)}）`);
          }
          ok(pageErrors.length === 0, `${label} 页面没有异常${pageErrors.length ? '：' + pageErrors.slice(0, 3).join(' | ') : ''}`);
          await context.close();
        } finally {
          proxy.close();
        }
      }
    } finally {
      await browser.close();
    }
  }
  if (failures.length) throw new Error(`断言失败 ${failures.length} 项：` + failures.join('；'));
  if (REAL_VSCODE) {
    const lost = results.reduce((s, r) => s + r.lost, 0);
    console.log(JSON.stringify({ realVSCode: results }));
    ok(lost === 0, `真实 VS Code 工作台启动时输入：${results.map((r) => `${r.label} ${r.n - r.lost}/${r.n}`).join('，')} 完全一致`);
  }
} catch (e) {
  failed = e;
  console.error('✗', e.unavailable ? e.message : (e.stack || e.message));
} finally {
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  fakeVS?.close();
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  if (failed) console.log('E2E（early-input）失败');
  process.exit(failed ? (failed.unavailable ? 3 : 1) : 0);
}

// One round: new terminal (the shortcut's command), type two commands with
// Enter as soon as the terminal has the focus, read what bash did with them.
async function typeIntoNewTerminal(page, { kind, i }) {
  const nonce = Math.random().toString(36).slice(2, 10);
  const file = `e-${kind}-${i}-${nonce}`;
  const lines = [`printf 'A_%s\\n' '${i}_${nonce}' >>~/${file}`, `printf 'B_%s\\n' '${i}_${nonce}' >>~/${file}`];
  const expected = `A_${i}_${nonce}\nB_${i}_${nonce}\n`;
  const before = await page.evaluate(() => __loom.term.allPanes().map((p) => p.key));
  // BG1-09 / BG1-13: hold the round's first HTTP input request, forever or 1.5 s.
  // One held round per page: the page shows that toast at most once per 5 s.
  let heldHits = 0, agentCLI = '';
  const INPUT_ROUTE = '**/api/terminals/*/input';
  if (kind === 'held' || kind === 'link' || kind === 'submit') {
    await page.route(INPUT_ROUTE, async (route) => {
      if (heldHits++ === 0) { if (kind === 'held') return; await sleep(1500); }
      await route.continue().catch(() => {});
    });
  }
  // Nothing typed for longer than the editor's quiet window: the chord is the
  // user's only input before the steal.
  if (kind === 'chord') await sleep(2200);
  await page.evaluate(() => {
    const w = document.querySelector('.code-frame:not([hidden]) iframe')?.contentWindow;
    if (w) w.received = '';
    document.querySelector('.toasts')?.replaceChildren(); // a toast of the previous round is not this round's
  });
  if (kind === 'vscode') {
    // Reload the real workbench: its boot focuses the frame while we type.
    await page.evaluate(() => { const f = document.querySelector('.code-frame:not([hidden]) iframe'); f.src = f.src; });
  }
  // N8: a new terminal's first socket is its create socket, open when the
  // pane takes the keyboard, so the keys typed before go to the placeholder
  // and then that socket. The HTTP fallback (PS-1, BG1-09, BG1-13) is what a
  // pane whose socket is still connecting uses (reconnect, revive); those
  // rounds create the terminal the old way, POST and then its own io upgrade.
  const legacy = kind === 'held' || kind === 'link' || kind === 'submit' || (kind === 'order' && i % 2 === 1);
  await page.evaluate(async (legacy) => {
    const { apiFor } = await import('/js/api.js');
    const api = apiFor(__loom.activeHostID());
    window.__createIO ||= api.createTerminalIO;
    api.createTerminalIO = legacy ? async (b) => ({ info: await api.createTerminal(b), socket: { take: () => null, close() {} } }) : window.__createIO;
  }, legacy);
  await page.evaluate((before) => {
    const old = new Set(before);
    // A blur of the page while the new terminal has the focus: the editor's
    // frame took it (the real workbench does at boot).
    window.__early = { connecting: null, steals: 0 };
    if (!window.__earlyBlur) { window.__earlyBlur = true; window.addEventListener('blur', () => { if (window.__early) window.__early.steals++; }); }
    const visible = (el) => !!el && !!el.getClientRects().length && !el.closest('[hidden]');
    window.__early.pane = () => __loom.term.allPanes().find((x) => !old.has(x.key) && visible(x.el));
    window.loom.command('newTerminal');
  }, before);
  await page.waitForFunction(() => {
    const x = window.__early.pane();
    return !!x && x.el.contains(document.activeElement) && document.activeElement.classList.contains('xterm-helper-textarea');
  }, null, { timeout: 20000, polling: 'raf' }).catch(async (e) => {
    throw new Error(e.message + ' ' + JSON.stringify(await page.evaluate(() => ({ panes: __loom.term.allPanes().map((x) => [x.key, !!x.el.getClientRects().length, !!x.el.closest('[hidden]')]), active: document.activeElement?.className, dialog: document.querySelector('dialog[open], .modal')?.textContent?.slice(0, 200) }))));
  });
  const id = await page.evaluate(() => {
    const x = window.__early.pane();
    window.__early.connecting = !x.sock?.open;
    // First-key latency (U154): the first keydown → the shell's echo of it on screen.
    const e = window.__early;
    const onFirst = () => {
      document.removeEventListener('keydown', onFirst, true);
      const t0 = performance.now();
      const tick = () => {
        const b = x.term?.buffer?.active;
        for (let y = 0; b && y < b.length; y++) if (b.getLine(y)?.translateToString(true).includes('$ p')) { e.firstEchoMs = Math.round(performance.now() - t0); return; }
        if (performance.now() - t0 < 10000) requestAnimationFrame(tick);
      };
      tick();
    };
    document.addEventListener('keydown', onFirst, true);
    return x.id;
  });
  if (kind === 'steal') {
    // After the 9th key the frame focuses itself, between two key events.
    await page.evaluate(() => {
      let n = 0;
      const f = document.querySelector('.code-frame:not([hidden]) iframe');
      if (typeof f.contentWindow.steal !== 'function') throw new Error('fixture frame not loaded: ' + f.contentWindow.location.href + ' ' + f.contentDocument.documentElement.outerHTML.slice(0, 300));
      f.contentWindow.received = '';
      const onKey = () => { if (++n === 9) { document.removeEventListener('keydown', onKey, true); setTimeout(() => f.contentWindow.steal(), 0); } };
      document.addEventListener('keydown', onKey, true);
    });
  }
  if (kind === 'chord') {
    await page.keyboard.press('Alt+b'); // readline backward-word: no text
    await steal(page);
    // The user's next key, not one in the same instant: WebKit (WPE) can still
    // deliver a key sent <1 ms after the focus came back to the frame
    // (2/30 at 0 ms, 0/30 at 50 ms; report early_input round 2).
    await sleep(50);
  }
  if (kind === 'held') await page.keyboard.type(' '); // the held key; bash ignores a leading blank
  if (kind === 'link' || kind === 'submit') {
    // Typed while the first key's request is held, then the linkage adds the
    // rest of the command once the socket is open.
    await page.keyboard.type(lines[0].replace(` >>~/${file}`, ''));
    await page.waitForFunction((id) => !!__loom.term.paneOf(id)?.sock?.open, id, { timeout: 15000 });
    if (kind === 'link') await page.evaluate(async ([id, s]) => (await import('/js/terminals.js')).writeTo(id, s), [id, ` >>~/${file}\r`]);
    else await page.evaluate(async ([id, s]) => (await import('/js/terminals.js')).quickTo(id, s, true), [id, ` >>~/${file}`]);
  } else if (kind === 'agent') {
    await page.keyboard.type(lines[0].slice(0, 9));
    await page.evaluate(() => { window.__agentSteal = true; });
    // An Agent's `loomd ui open`, again while the page's ui channel is still connecting.
    (async () => {
      for (let t = 0; t < 30; t++) {
        const cli = spawn(loomd, ['ui', 'open', path.join(HOME, 'proj', 'opened-by-agent.txt')], { env, stdio: ['ignore', 'pipe', 'pipe'] });
        let out = '';
        cli.stdout.on('data', (b) => { out += b; }); cli.stderr.on('data', (b) => { out += b; });
        await new Promise((r) => cli.once('close', r));
        agentCLI = out;
        if (!/未连接/.test(out)) return;
        await sleep(300);
      }
    })();
    await page.keyboard.type(lines[0].slice(9), { delay: 40 });
    // The user keeps working (End: no text) until the Agent's open has arrived.
    for (const end = Date.now() + 15000; Date.now() < end && await page.evaluate(() => window.__agentSteal);) await page.keyboard.press('End', { delay: 100 });
    await page.keyboard.press('Enter');
  } else {
    await page.keyboard.type(lines[0], kind === 'vscode' ? { delay: 25 } : undefined);
    await page.keyboard.press('Enter');
  }
  await page.keyboard.type(lines[1], kind === 'vscode' || kind === 'agent' ? { delay: 25 } : undefined);
  await page.keyboard.press('Enter');
  const target = path.join(HOME, file);
  const read = () => { try { return fs.readFileSync(target, 'utf8'); } catch { return ''; } };
  const until = Date.now() + 8000;
  while (Date.now() < until && read().split('\n').length < 3) await sleep(50);
  await sleep(150); // a scrambled third line would still be on its way
  const executed = read();
  const after = await page.evaluate((id) => {
    const p = __loom.term.paneOf(id);
    const f = document.querySelector('.code-frame:not([hidden]) iframe');
    const rows = [];
    const buf = p?.term?.buffer?.active;
    if (buf) for (let y = 0; y < buf.length; y++) { const t = buf.getLine(y)?.translateToString(true).trimEnd(); if (t) rows.push(t); }
    return {
      focusInPane: !!p && p.el.contains(document.activeElement) && document.activeElement.classList.contains('xterm-helper-textarea'),
      frameHasFocus: (() => { try { return !!f?.contentDocument?.hasFocus(); } catch { return null; } })(),
      frameReceived: (() => { try { return f?.contentWindow?.received ?? ''; } catch { return ''; } })(),
      tail: rows.slice(-6),
    };
  }, id);
  const exact = executed === expected;
  if (kind === 'held' || kind === 'link' || kind === 'submit') await page.unroute(INPUT_ROUTE);
  const toastText = await page.evaluate(() => document.querySelector('.toasts')?.textContent || '');
  const { connecting, steals, firstEchoMs } = await page.evaluate(() => ({ connecting: window.__early.connecting, steals: window.__early.steals, firstEchoMs: window.__early.firstEchoMs ?? null }));
  const ok = exact && after.focusInPane && !after.frameHasFocus && !after.frameReceived
    && (kind !== 'held' || (heldHits > 0 && /可能没有送达/.test(toastText)))
    && (kind !== 'agent' && kind !== 'chord' || steals > 0);
  const out = { ok, i, connecting, steals, heldHits, firstEchoMs, exact, executed, toast: toastText.slice(0, 80), ...(kind === 'agent' ? { agentCLI } : {}), ...after };
  await page.evaluate(async (id) => {
    const p = __loom.term.paneOf(id);
    if (p) await __loom.term.closePane(p.key, { ask: false });
  }, id);
  await page.waitForFunction((n) => __loom.term.allPanes().length === n, before.length, { timeout: 8000 }).catch(() => {});
  await sleep(100);
  return out;
}

async function askedEditorFocus(page) {
  const before = await page.evaluate(() => __loom.term.allPanes().map((p) => p.key));
  await page.evaluate(() => window.loom.command('newTerminal'));
  await page.waitForFunction((before) => { const x = __loom.term.allPanes().find((p) => !before.includes(p.key)); return !!x && x.el.contains(document.activeElement); }, before, { timeout: 20000 });
  await page.keyboard.type('echo asked');
  await page.evaluate(() => { const f = document.querySelector('.code-frame:not([hidden]) iframe'); f.contentWindow.received = ''; window.loom.command('focusCode'); });
  await page.waitForFunction(() => document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument?.hasFocus(), null, { timeout: 5000 }).catch(() => {});
  await sleep(200);
  await page.keyboard.type('zz');
  const r = await page.evaluate(() => { const f = document.querySelector('.code-frame:not([hidden]) iframe'); return { frameHasFocus: !!f.contentDocument.hasFocus(), active: document.activeElement?.tagName, received: f.contentWindow.received }; });
  await page.evaluate(async (before) => { const x = __loom.term.allPanes().find((p) => !before.includes(p.key)); if (x) await __loom.term.closePane(x.key, { ask: false }); }, before);
  return r;
}

// The fixture workbench focuses its own element (what VS Code does at boot).
function steal(page) {
  return page.evaluate(() => document.querySelector('.code-frame:not([hidden]) iframe').contentWindow.steal());
}
