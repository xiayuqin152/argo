#!/usr/bin/env node
// Real terminal input over fixed and jittered latency. Exercise the initial
// socket and HTTP fallback, delayed requests, shortcuts and concurrent Agent
// file opens. Verify the exact commands that Bash receives, in order.
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, recordOwned, runMarker, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINES = opt('--engines', opt('--engine', 'chromium,webkit')).split(',').filter(Boolean);
const NETS = opt('--nets', '85,jitter').split(',').filter(Boolean);
const ITERS = Number(opt('--iters', 4));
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
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });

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

const ROUND = {
  agent: '输入时 Agent 打开文件，终端保留焦点和所有按键',
  chord: '组合键 Alt+B 后 Agent 打开文件，后续输入仍发到终端',
  order: 'PS-1 新建终端立即输入：shell 收到的顺序与内容完全一致',
  held: 'BG1-09 第一个 HTTP 输入请求卡住：超时后其余输入经 WS 按序到达，并提示可能没有送达',
  link: 'BG1-13 联动写入排在仍在等 HTTP 的输入之后，不越过',
  submit: 'BG1-13 快捷命令的 submit（Argo 代按回车）排在仍在等 HTTP 的输入之后，不越过',
};
let failed = null;
// Every round runs; a failed check is reported at once and fails the script at the end.
const failures = [];
const ok = (cond, msg) => { if (!cond) { failures.push(msg); console.log('  ✗', msg); } else console.log('  ✓', msg); };
try {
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
      for (const net of NETS) {
        const proxy = await startProxy(port, net);
        try {
          const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
          const page = await context.newPage();
          const pageErrors = [];
          page.on('pageerror', (e) => pageErrors.push(e.message));
          await page.addInitScript((wsId) => {
            localStorage.clear();
            localStorage.setItem('loom.lastWs', JSON.stringify(wsId));
          }, ws.id);
          await page.goto(`${proxy.url}/?t=${encodeURIComponent(token)}`);
          await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 90000 });
          await page.waitForFunction((id) => __loom.app.wsId === id && __loom.term.workspaceStatus() === 'ready', ws.id, { timeout: 40000 });
          const label = `${engine}/${net}`;
          const rounds = [['order', ITERS], ...(net === NETS[0] ? [['chord', Number(opt('--chord-iters', 2))], ['agent', 2], ['held', 1], ['link', 2], ['submit', 1]] : [])];
          for (const [kind, n] of rounds.filter(([k]) => !ONLY || ONLY.has(k))) {
            const lost = [];
            let connectingAtFirstKey = 0, stolen = 0;
            const echo = [];
            for (let i = 0; i < n; i++) {
              const one = await typeIntoNewTerminal(page, { kind, i });
              if (one.connecting) connectingAtFirstKey++;
              if (one.steals) stolen++;
              if (one.firstEchoMs !== null) echo.push(one.firstEchoMs);
              if (!one.ok) lost.push(one);
            }
            echo.sort((a, b) => a - b);
            const row = { label, kind, n, lost: lost.length, connectingAtFirstKey, stolen, firstEcho: echo };
            console.log(`${label} ${kind}: ${n - lost.length}/${n} 完全一致；首键时 WS 未打开 ${connectingAtFirstKey}/${n}；输入期间焦点丢失 ${stolen}/${n}；首键回显 ms 中位 ${echo[Math.floor(echo.length / 2)] ?? '-'}（${echo.join(',')}）`);
            for (const l of lost.slice(0, 3)) console.log('    ✗', JSON.stringify(l));
            if (kind === 'order') ok(connectingAtFirstKey > 0, `${label}：至少一轮在 WS 还在连接时开始输入（${connectingAtFirstKey}/${n}），覆盖到连接期间的输入`);
            ok(lost.length === 0, `${label} ${ROUND[kind]}（${n - lost.length}/${n}）`);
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
} catch (e) {
  failed = e;
  console.error('✗', e.unavailable ? e.message : (e.stack || e.message));
} finally {
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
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
      if (route.request().postDataJSON()?.user && heldHits++ === 0) { if (kind === 'held') return; await sleep(1500); }
      await route.continue().catch(() => {});
    });
  }
  // The chord must count as recent terminal input on its own.
  if (kind === 'chord') await sleep(2200);
  await page.evaluate(() => {
    document.querySelector('.toasts')?.replaceChildren(); // a toast of the previous round is not this round's
  });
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
  // Once the geometry is settled, make the socket refuse exactly one
  // keystroke. Subsequent bytes use the live socket behind the held HTTP write.
  if (kind === 'held' || kind === 'link' || kind === 'submit') {
    await page.waitForFunction(id => {
      const pane = __loom.term.paneOf(id);
      return pane.sock?.open && pane.geometryInputReady();
    }, id);
    await page.evaluate(id => {
      const socket = __loom.term.paneOf(id).sock;
      const send = socket.sendInput;
      socket.sendInput = function (bytes, user) {
        if (!user) return send.call(this, bytes, user);
        queueMicrotask(() => { this.sendInput = send; });
        return false;
      };
    }, id);
  }
  if (kind === 'chord') {
    await page.keyboard.press('Alt+b'); // readline backward-word: no text
    agentCLI = await agentOpen(page);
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
    const opening = agentOpen(page);
    await page.keyboard.type(lines[0].slice(9), { delay: 40 });
    agentCLI = await opening;
    await page.keyboard.press('Enter');
  } else {
    await page.keyboard.type(lines[0]);
    await page.keyboard.press('Enter');
  }
  await page.keyboard.type(lines[1], kind === 'agent' ? { delay: 25 } : undefined);
  await page.keyboard.press('Enter');
  const target = path.join(HOME, file);
  const read = () => { try { return fs.readFileSync(target, 'utf8'); } catch { return ''; } };
  const until = Date.now() + 8000;
  while (Date.now() < until && read().split('\n').length < 3) await sleep(50);
  await sleep(150); // a scrambled third line would still be on its way
  const executed = read();
  const after = await page.evaluate((id) => {
    const p = __loom.term.paneOf(id);
    const rows = [];
    const buf = p?.term?.buffer?.active;
    if (buf) for (let y = 0; y < buf.length; y++) { const t = buf.getLine(y)?.translateToString(true).trimEnd(); if (t) rows.push(t); }
    return {
      focusInPane: !!p && p.el.contains(document.activeElement) && document.activeElement.classList.contains('xterm-helper-textarea'),
      tail: rows.slice(-6),
    };
  }, id);
  const exact = executed === expected;
  if (kind === 'held' || kind === 'link' || kind === 'submit') await page.unroute(INPUT_ROUTE);
  const toastText = await page.evaluate(() => document.querySelector('.toasts')?.textContent || '');
  const { connecting, steals, firstEchoMs } = await page.evaluate(() => ({ connecting: window.__early.connecting, steals: window.__early.steals, firstEchoMs: window.__early.firstEchoMs ?? null }));
  const ok = exact && after.focusInPane && !steals
    && (!['held', 'link', 'submit'].includes(kind) || heldHits === 1)
    && (kind !== 'held' || /可能没有送达/.test(toastText))
    && (kind !== 'agent' && kind !== 'chord' || agentCLI.ok);
  const out = { ok, i, connecting, steals, heldHits, firstEchoMs, exact, executed, toast: toastText.slice(0, 80), ...(agentCLI ? { agentCLI } : {}), ...after };
  await page.evaluate(async (id) => {
    const p = __loom.term.paneOf(id);
    if (p) await __loom.term.closePane(p.key, { ask: false });
  }, id);
  await page.waitForFunction((id) => !__loom.term.paneOf(id), id, { timeout: 8000 }).catch(() => {});
  await sleep(100);
  return out;
}

async function agentOpen(page) {
  const file = path.join(HOME, 'proj', 'opened-by-agent.txt');
  const cli = spawn(loomd, ['ui', 'open', file], { env, cwd: path.dirname(file), stdio: ['ignore', 'pipe', 'pipe'] });
  let output = '';
  for (const stream of [cli.stdout, cli.stderr]) stream.on('data', b => { output += b; });
  const exit = await new Promise((resolve, reject) => { cli.once('error', reject); cli.once('close', resolve); });
  const opened = await page.evaluate(path => __loom.term.allPanes().some(p => p.kind === 'file' && p.files.has(path)), file);
  return { ok: exit === 0 && opened, exit, opened, output };
}
