#!/usr/bin/env node
// U154 bench for D65 (ws_add round 2): 25 repositories × 15 linked worktrees
// (375 checkouts) in a private HOME, real loomd + Chromium. Prints one JSON
// line with the costs the user feels at that size:
//   ws        GET /api/workspaces: ms and bytes
//   render    sidebar render (main tree), median of 20
//   dirs      「选择工作目录」 dialog: open → list painted, rows shown
//   cmdk      ⌘K: open, then each keystroke of "task-01" (update + one frame)
//   appear    `git worktree add` in a registered repo → the page sees it
// --mode saved   round-1 shape (run it with --loomd of a build before D65):
//                every checkout added as a Project directory (W-01 batch) and
//                focused, the only way to see them then; `appear` waits for
//                round 1's 「发现 N 个新 worktree」 notice.
// --mode repos   D65 shape: only the 25 main checkouts are added and focused;
//                their worktrees come with them.
//   node web/dev/bench-ws-scale.mjs --mode saved|repos [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const MODE = opt('--mode', 'repos');
const KEEP = argv.includes('--keep');
const REPOS = 25, PER = 15, ACTIVE_EVERY = 9; // every 9th worktree had a commit today

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-ws-scale-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of ['home', 'bin', 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.join(base, d), { recursive: true, mode: 0o700 });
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
  GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid', GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid',
});
const loomd = fs.realpathSync(loomdBinary(argv, BIN));
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
const git = (cwd, ...args) => {
  const r = spawnSync('git', ['-C', cwd, ...args], { env, encoding: 'utf8' });
  if (r.status !== 0) throw new Error('git ' + args.join(' ') + ': ' + r.stderr);
  return r.stdout.trim();
};

// Fixture: old commits and old reflogs, a few active worktrees.
const old = new Date(Date.now() - 30 * 86400e3);
const oldEnv = { ...env, GIT_AUTHOR_DATE: old.toISOString(), GIT_COMMITTER_DATE: old.toISOString() };
const mains = [], linked = [];
for (let k = 0; k < REPOS; k++) {
  const main = path.join(HOME, 'repos', `r${String(k).padStart(2, '0')}`, 'main');
  fs.mkdirSync(main, { recursive: true });
  spawnSync('git', ['-C', main, 'init', '-q', '-b', 'main'], { env });
  fs.writeFileSync(path.join(main, 'a.txt'), 'a\n');
  spawnSync('git', ['-C', main, 'add', '-A'], { env });
  spawnSync('git', ['-C', main, 'commit', '-qm', 'a'], { env: oldEnv });
  mains.push(main);
  for (let j = 0; j < PER; j++) {
    const name = `task-${String((k * 7 + j) % 200).padStart(3, '0')}`;
    const wt = path.join(path.dirname(main), 'worktrees', name);
    git(main, 'worktree', 'add', '-q', '-b', name, wt);
    const n = k * PER + j;
    if (n % ACTIVE_EVERY === 0) {
      fs.writeFileSync(path.join(wt, 'w.txt'), 'w\n');
      git(wt, 'add', '-A'); git(wt, 'commit', '-qm', 'today');
    } else {
      fs.writeFileSync(path.join(wt, 'w.txt'), 'w\n');
      spawnSync('git', ['-C', wt, 'add', '-A'], { env });
      spawnSync('git', ['-C', wt, 'commit', '-qm', 'old'], { env: oldEnv });
      const admin = git(wt, 'rev-parse', '--git-dir');
      for (const f of ['logs/HEAD', 'HEAD', 'index']) { try { fs.utimesSync(path.join(admin, f), old, old); } catch { /* absent */ } }
    }
    linked.push(wt);
  }
  for (const f of ['logs/HEAD', 'HEAD', 'index']) { try { fs.utimesSync(path.join(main, '.git', f), old, old); } catch { /* absent */ } }
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let chrome = null, served = false;
const out = { mode: MODE, checkouts: mains.length + linked.length };
try {
  const port = await freePort();
  const BASE = `http://127.0.0.1:${port}`;
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  served = true;
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const created = await api('POST', '/api/projects', { name: 'scale', path: mains[0] });
  const pid = created.project.id;
  const paths = MODE === 'saved' ? [...mains, ...linked] : mains;
  await api('POST', `/api/projects/${pid}/roots`, { paths });
  await api('PUT', `/api/workspaces/${created.workspace.id}`, { focus: paths });
  const second = await api('POST', '/api/workspaces', { projectId: pid, name: '第二个' });
  await api('PUT', `/api/workspaces/${second.id}`, { focus: paths });
  // The repos shape is complete once loomd has listed every repository.
  for (let i = 0; i < 200; i++) {
    const w = (await api('GET', '/api/workspaces')).find((x) => x.id === created.workspace.id);
    if (w.roots.length >= mains.length + linked.length) break;
    await sleep(100);
  }

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 860, deviceScaleFactor: 1, mobile: false });
  const ev = (js) => page.evaluate(js);
  const until = async (js, msg, timeout = 30000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) { try { if (await ev(js)) return; } catch { /* page loading */ } await sleep(50); }
    throw new Error('等待超时：' + msg);
  };
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until('__loom && __loom.app.workspaces.length > 1', '页面载入');
  await ev(`__loom.switchWorkspace(${JSON.stringify(created.workspace.id)}, ${JSON.stringify('root:' + mains[0])})`);
  await sleep(1500);
  const med = (a) => { const s = [...a].sort((x, y) => x - y); return +s[Math.floor(s.length / 2)].toFixed(2); };

  // ws
  const ws = await ev(`(async () => { const t = []; let bytes = 0; for (let i = 0; i < 7; i++) { const t0 = performance.now(); const r = await fetch('/api/workspaces', { headers: { Authorization: 'Bearer ${token}' } }); const b = await r.text(); t.push(performance.now() - t0); bytes = b.length; } return { t, bytes }; })()`);
  out.ws = { ms: med(ws.t), bytes: ws.bytes };
  out.roots = await ev(`__loom.app.ws.roots.length`);
  // render
  const rt = await ev(`(() => { const t = []; for (let i = 0; i < 20; i++) { const t0 = performance.now(); __loom.sidebar.render(); t.push(performance.now() - t0); } return t; })()`);
  out.render = med(rt);
  // dirs
  const dirs = [];
  let rows = 0;
  for (let i = 0; i < 5; i++) {
    const d = await ev(`new Promise((res) => { const t0 = performance.now(); __loom.sidebar.openDirectories(__loom.app.ws); requestAnimationFrame(() => requestAnimationFrame(() => { const n = document.querySelectorAll('.dialog .directory-option').length; res({ t: performance.now() - t0, n }); })); })`);
    dirs.push(d.t); rows = d.n;
    await ev(`document.querySelector('.dialog footer .btn')?.click()`);
    await until(`!document.querySelector('.dialog')`, '关闭目录对话框');
  }
  out.dirs = { ms: med(dirs), rows };
  // cmdk
  const k = await ev(`(async () => {
    const p = await import('/js/palette.js');
    const frame = () => new Promise((r) => requestAnimationFrame(() => r()));
    const t0 = performance.now(); p.openPalette('contexts', ''); await frame(); const open = performance.now() - t0;
    const input = document.querySelector('.palette input'); const keys = [];
    let q = '';
    for (const ch of 'task-01') { q += ch; const s = performance.now(); input.value = q; input.dispatchEvent(new Event('input')); await frame(); keys.push(performance.now() - s); }
    const n = document.querySelectorAll('.palette li[role=option]').length;
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    return { open, keys, n };
  })()`);
  out.cmdk = { open: +k.open.toFixed(2), keyMedian: med(k.keys), keyMax: +Math.max(...k.keys).toFixed(2), rows: k.n };
  // appear
  const fresh = path.join(path.dirname(mains[3]), 'worktrees', 'fresh-one');
  const t0 = Date.now();
  git(mains[3], 'worktree', 'add', '-q', '-b', 'fresh-one', fresh);
  const tGit = Date.now();
  const probe = MODE === 'saved'
    ? `!!document.querySelector('.ws-discovered')`
    : `__loom.app.ws.roots.some((r) => r.path === ${JSON.stringify(fresh)})`;
  await until(probe, '新 worktree 出现', 15000);
  out.appear = { what: MODE === 'saved' ? '「发现 N 个新 worktree」提示' : '出现在工作区目录', msAfterGit: Date.now() - tGit, gitMs: tGit - t0 };
  console.log('BENCH ' + JSON.stringify(out));
} finally {
  if (chrome) await chrome.close();
  const owned = recordOwned(env);
  if (served) run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
