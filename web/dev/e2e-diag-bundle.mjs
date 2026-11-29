#!/usr/bin/env node
// 导出诊断包 (FT27-01) end-to-end: real private loomd + Chromium. It checks the
// command-palette entry in each place the page can run:
//   - a plain browser: the range dialog (default 30 分钟), 「导出」 downloads
//     this host's GET /api/diag/bundle?since=<picked> zip; the zip's README,
//     loomd.log window and masking are read back with unzip
//   - the Mac shell with diag.bundle: the entry posts {type:"diagBundle"} and
//     opens no dialog (the shell builds the bundle)
//   - an older Mac shell without it: an upgrade notice, nothing posted
//
//   LOOM_CHROME=/path/to/chrome-headless-shell \
//     node web/dev/e2e-diag-bundle.mjs [--shots DIR] [--loomd PATH] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', null);
const KEEP = argv.includes('--keep');
if (!process.env.LOOM_CHROME) {
  console.error('需要 LOOM_CHROME=<chrome-headless-shell>');
  process.exit(2);
}
if (SHOTS) fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-diagb-')));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of ['home', 'bin', 'state', 'config', 'cache', 'data', 'run']) fs.mkdirSync(path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/false',
});
let loomd = fs.realpathSync(loomdBinary(argv, BIN));
if (loomd !== path.join(BIN, 'argo')) { fs.symlinkSync(loomd, path.join(BIN, 'argo')); loomd = path.join(BIN, 'argo'); }
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'), { mode: 0o700 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom/config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false }), { mode: 0o600 });
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 60000 });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };

let chrome = null;
let failed = null;
try {
  const port = await freePort();
  const serve = run('serve', '--daemon', '--port', String(port));
  if (serve.status !== 0) throw new Error('serve --daemon: ' + serve.stdout + serve.stderr);
  const token = run('token').stdout.trim();
  const BASE = `http://127.0.0.1:${port}`;
  for (let i = 0; i < 200; i++) {
    try { if ((await fetch(BASE + '/api/health', { headers: { Authorization: 'Bearer ' + token } })).ok) break; } catch { /* starting */ }
    await sleep(50);
  }
  // A line that must be masked: a credential and the home path.
  fs.appendFileSync(path.join(env.XDG_STATE_HOME, 'loom', 'loomd.log'),
    `${new Date().toISOString().replace(/\.\d+Z$/, 'Z')} probe cookie: loom=${token}\n  opened ${HOME}/proj\n`);

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 860, deviceScaleFactor: 1, mobile: false });
  // sessionStorage.__shell = 'caps' | 'old' turns the page into one inside a Mac shell.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    const kind = sessionStorage.getItem('__shell');
    if (!kind) return;
    window.__posts = [];
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => { window.__posts.push(m); } } } };
    if (kind === 'caps') window.loom = { shell: { build: 1, caps: ['diag.bundle'] } };
  })()` });
  async function until(js, msg, timeout = 20000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  const shot = async (name) => {
    if (!SHOTS) return;
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
  };
  const open = async () => {
    await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
    await until(`!!window.loom?.command && !!document.querySelector('#sidebar')`, '页面加载');
  };
  const paletteRun = async () => {
    await ev(`import('/js/palette.js').then(m => m.openPalette('commands', '导出诊断包'))`);
    await until(`document.querySelector('.palette [role=option][aria-label="导出诊断包…"]')`, '命令面板里有「导出诊断包…」');
    await ev(`document.querySelector('.palette [role=option][aria-label="导出诊断包…"]').click()`);
  };

  // 1. Plain browser: dialog, picked range, download.
  await open();
  await ev(`window.__fetches = []; const f = window.fetch; window.fetch = function (u, o) { window.__fetches.push(String(u)); return f.call(this, u, o); };
    window.__download = null; window.__blob = null;
    const create = URL.createObjectURL; URL.createObjectURL = function (b) { b.arrayBuffer().then((a) => { window.__blob = btoa(String.fromCharCode(...new Uint8Array(a))); }); return create.call(URL, b); };
    const click = HTMLAnchorElement.prototype.click; HTMLAnchorElement.prototype.click = function () { if (this.download) { window.__download = this.download; return; } return click.call(this); };`);
  await paletteRun();
  await until(`document.querySelector('.dialog select[aria-label="时间范围"]')`, '时间范围对话框');
  ok(await ev(`document.querySelector('.dialog select').value`) === '30m', '默认最近 30 分钟');
  await shot('01-range-dialog');
  await ev(`(() => { const s = document.querySelector('.dialog select'); s.value = '1h'; s.dispatchEvent(new Event('change')); [...document.querySelectorAll('.dialog .btn.primary')].find((b) => b.textContent === '导出').click(); })()`);
  const name = await until(`window.__download`, '下载诊断包');
  ok(/^argo-diag-.+-\d{8}-\d{6}\.zip$/.test(name), `下载文件名来自 Argo：${name}`);
  ok((await ev(`window.__fetches`)).some((u) => u === '/api/diag/bundle?since=1h'), '按所选范围请求 ?since=1h');
  const zipFile = path.join(base, name);
  fs.writeFileSync(zipFile, Buffer.from(await until(`window.__blob`, '下载内容'), 'base64'));
  const unzip = (...a) => spawnSync('unzip', [...a, zipFile], { encoding: 'utf8' });
  ok(unzip('-t').status === 0, 'zip 完整');
  const names = unzip('-Z1').stdout.split('\n').filter(Boolean);
  ok(['README.txt', 'doctor.json', 'supervise.json', 'loomd.log', 'ptyd.log'].every((n) => names.includes(n)), `包内文件：${names.join(' ')}`);
  const all = unzip('-p').stdout;
  ok(all.includes('不会自动上传') && all.includes('已脱敏'), 'README 写明脱敏项与不上传');
  ok(all.includes('probe cookie: ***') && all.includes('~/proj') && !all.includes(token) && !all.includes(HOME), 'cookie、token 与 home 路径已脱敏');
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已下载'))`, '下载完成提示');
  await shot('02-downloaded');

  // 2. Mac shell with the capability: handed to the shell, no dialog.
  await ev(`sessionStorage.setItem('__shell', 'caps')`);
  await open();
  await paletteRun();
  await until(`window.__posts.some((m) => m.type === 'diagBundle')`, '交给 Mac 壳');
  await sleep(200);
  ok(!(await ev(`!!document.querySelector('.dialog select[aria-label="时间范围"]')`)), '壳里不弹网页的时间范围对话框');

  // 3. An older shell: upgrade notice, nothing posted.
  await ev(`sessionStorage.setItem('__shell', 'old')`);
  await open();
  await paletteRun();
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('升级'))`, '旧壳提示升级');
  ok(!(await ev(`window.__posts.some((m) => m.type === 'diagBundle')`)), '旧壳不收到 diagBundle');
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
console.log('E2E（真实 Argo + Chromium）通过');
