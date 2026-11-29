#!/usr/bin/env node
// Image diff end to end against a real loomd (not the web mock): a repository
// with PNG files gets a checkpoint, then the working tree edits one image,
// deletes another, adds a new one and edits a large one. The checkpoint
// restore confirmation's per-file diff must show the shared image viewer
// inline (no modal): side-by-side with synced scrolling, an overlay slider and
// the difference highlight canvas, each on demand; a deleted/added image shows
// one side; a non-image binary keeps the old text answer. Private HOME/XDG and
// a random loopback port per engine.
//
//   node web/dev/e2e-image-diff.mjs [--engine chromium|webkit|both] [--loomd <binary>] [--shots <dir>] [--keep]
//
// WebKit needs the private Playwright/WPE tree (see run-e2e.sh --webkit):
//   source /tmp/mac_perf-wk/wk-env.sh
//   LOOM_PLAYWRIGHT=/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import zlib from 'node:zlib';
import { pathToFileURL } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, shotsDir, disposeAll, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/feat-image-diff');
const KEEP = argv.includes('--keep');
const ENGINE_ARG = opt('--engine', 'chromium');
const ENGINES = ENGINE_ARG === 'both' ? ['chromium', 'webkit'] : [ENGINE_ARG];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${ENGINE_ARG}`);
const W = 1280, H = 900;

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (msg, cond, detail) => {
  if (!cond) throw new Error('断言失败：' + msg + (detail ? `（${detail}）` : ''));
  console.log('  ✓', msg + (detail ? ` — ${detail}` : ''));
};

// ---------- Playwright (only when WebKit is requested; not a repo dependency) ----------
async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  try {
    const { createRequire } = await import('node:module');
    return createRequire(import.meta.url)('playwright-core');
  } catch {
    throw new Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
  }
}
function chromePath() {
  const home = process.env.HOME || '';
  const found = [process.env.LOOM_CHROME, path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell'),
    path.join(home, '.cache/ms-playwright/chromium-1248/chrome-linux64/chrome')].filter(Boolean).find((c) => fs.existsSync(c));
  if (!found) throw new Error('LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}
void chromePath; // launchChrome resolves it; kept for the same error text as other suites

// ---- a deterministic tiny PNG encoder (no image dependency) ----
const CRC = (() => {
  const table = new Int32Array(256);
  for (let n = 0; n < 256; n++) {
    let c = n;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    table[n] = c;
  }
  return (buf) => {
    let c = 0xffffffff;
    for (const b of buf) c = table[(c ^ b) & 0xff] ^ (c >>> 8);
    return (c ^ 0xffffffff) >>> 0;
  };
})();
function chunk(type, data) {
  const t = Buffer.from(type, 'ascii');
  const len = Buffer.alloc(4); len.writeUInt32BE(data.length);
  const crc = Buffer.alloc(4); crc.writeUInt32BE(CRC(Buffer.concat([t, data])));
  return Buffer.concat([len, t, data, crc]);
}
// png paints pixel(x, y) → [r, g, b]; the same function at the same size is
// byte-identical, so a checkpoint and the edited file differ exactly where
// the painting differs.
function png(width, height, pixel) {
  const raw = Buffer.alloc((width * 3 + 1) * height);
  for (let y = 0; y < height; y++) {
    raw[y * (width * 3 + 1)] = 0; // filter: none
    for (let x = 0; x < width; x++) {
      const [r, g, b] = pixel(x, y);
      const at = y * (width * 3 + 1) + 1 + x * 3;
      raw[at] = r; raw[at + 1] = g; raw[at + 2] = b;
    }
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(width, 0); ihdr.writeUInt32BE(height, 4);
  ihdr[8] = 8; ihdr[9] = 2; // 8-bit RGB
  return Buffer.concat([Buffer.from('89504e470d0a1a0a', 'hex'), chunk('IHDR', ihdr), chunk('IDAT', zlib.deflateSync(raw)), chunk('IEND', Buffer.alloc(0))]);
}
const solid = (r, g, b) => () => [r, g, b];
const logoAfter = (x, y) => (x >= 10 && x < 30 && y >= 10 && y < 30 ? [0, 80, 255] : [220, 30, 30]);
const bigAfter = (x, y) => (x >= 100 && x < 200 && y >= 100 && y < 200 ? [250, 250, 250] : [40, 40, 40]);

// ---------- one engine ----------
async function runEngine(engine, pw) {
  const base = fs.realpathSync(fs.mkdtempSync(`/tmp/loom-image-diff-${engine}-`));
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
    HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
    XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
    XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN),
  });
  let loomd = loomdBinary(argv, BIN);
  loomd = fs.realpathSync(loomd);
  if (loomd !== path.join(BIN, 'loomd')) fs.symlinkSync(loomd, path.join(BIN, 'loomd'));
  trackTestEnv(env);
  const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
  fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [] }), { mode: 0o600 });

  const api = path.join(base, 'api');
  const git = (args) => spawnSync('git', args, { cwd: api, env, encoding: 'utf8' });
  const write = (rel, body) => { fs.mkdirSync(path.dirname(path.join(api, rel)), { recursive: true }); fs.writeFileSync(path.join(api, rel), body); };
  fs.mkdirSync(api, { recursive: true });
  git(['init', '-q', '-b', 'main']);
  git(['config', 'user.name', 'Test']);
  git(['config', 'user.email', 'test@example.com']);
  write('logo.png', png(120, 80, solid(220, 30, 30)));
  write('gone.png', png(50, 30, solid(20, 180, 80)));
  write('big.png', png(2600, 1800, solid(40, 40, 40)));
  write('blob.bin', Buffer.from([0, 1, 2, 0, 3, 4, 5, 0]));
  write('icon.svg', '<svg xmlns="http://www.w3.org/2000/svg" width="80" height="40"><rect width="80" height="40" fill="#c81e1e"/></svg>');
  write('note.txt', 'one\n');
  git(['add', '-A']);
  git(['commit', '-qm', 'init']);

  let browser = null, chrome = null, panel = null, close = null;
  try {
    const port = await freePort();
    const BASE = `http://127.0.0.1:${port}`;
    const r = run('serve', '--daemon', '--port', String(port));
    if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
    const token = run('token').stdout.trim();
    const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
    const req = async (method, p, body) => {
      const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
      const t = await res.text();
      if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
      return t ? JSON.parse(t) : null;
    };
    ok(engine + '：loomd 就绪', (await req('GET', '/api/health')).capabilities?.length > 0);

    const project = (await req('POST', '/api/projects', { name: `image-diff-${engine}`, path: api })).project;
    const ws = (await req('GET', '/api/workspaces')).find((w) => w.projectId === project.id);
    ok(engine + '：默认工作区', !!ws);
    const cp = (await req('POST', `/api/checkpoints?ws=${ws.id}`, {})).checkpoint;
    ok(engine + '：创建检查点', !!cp && cp.files === 0);

    // The working tree now differs from the checkpoint in exactly the ways the
    // viewer must explain: modified, deleted, added, large image and a binary.
    write('logo.png', png(120, 80, logoAfter));
    fs.rmSync(path.join(api, 'gone.png'));
    write('added.png', png(60, 40, solid(30, 60, 220)));
    write('big.png', png(2600, 1800, bigAfter));
    write('icon.svg', '<svg xmlns="http://www.w3.org/2000/svg" width="80" height="40"><rect width="80" height="40" fill="#1e40c8"/><rect x="10" y="10" width="20" height="20" fill="#ffffff"/></svg>');
    write('blob.bin', Buffer.from([0, 9, 8, 0, 7, 6, 5, 0]));

    // ---- driver: Chromium through CDP, WebKit through Playwright ----
    const requests = [], errors = [];
    let ev, nav, shot;
    let step = 0;
    const shotDir = path.join(SHOTS, engine);
    fs.mkdirSync(shotDir, { recursive: true });
    const takeShot = async (name) => {
      await sleep(200);
      const file = path.join(shotDir, `${String(++step).padStart(2, '0')}-${name}.png`);
      if (engine === 'chromium') {
        const s = await panel.send('Page.captureScreenshot', { format: 'png' });
        fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
      } else {
        await panel.screenshot({ path: file });
      }
      console.log('  📷', file);
      return file;
    };
    if (engine === 'chromium') {
      chrome = await launchChrome();
      close = chrome.close;
      panel = await connectPage(chrome.port);
      ev = (js) => panel.evaluate(js);
      panel.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
      panel.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push(p.args.map((a) => a.value ?? a.description).join(' ')); });
      panel.on('Log.entryAdded', (p) => { if (p.entry.level === 'error' && !String(p.entry.url || '').includes('/vscode/')) errors.push(p.entry.text); });
      panel.on('Network.requestWillBeSent', (p) => requests.push(p.request.url));
      await panel.send('Runtime.enable');
      await panel.send('Log.enable');
      await panel.send('Page.enable');
      await panel.send('Network.enable');
      await panel.send('Page.addScriptToEvaluateOnNewDocument', { source: 'if (window === window.top) { window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } }; }' });
      await panel.send('Emulation.setDeviceMetricsOverride', { width: W, height: H, deviceScaleFactor: 1, mobile: false });
      nav = async (url) => { await panel.send('Page.navigate', { url }); };
      shot = takeShot;
      close = async () => { await chrome?.close(); };
    } else {
      browser = await pw.webkit.launch({ headless: true, timeout: 60000 });
      close = () => browser.close();
      const context = await browser.newContext({ viewport: { width: W, height: H }, deviceScaleFactor: 1 });
      await context.addInitScript(() => {
        try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch { /* already fixed */ }
        window.webkit = { messageHandlers: { loom: { postMessage: () => {} } } };
      });
      panel = await context.newPage();
      panel.on('pageerror', (e) => errors.push(String(e)));
      panel.on('console', (m) => { if (m.type() === 'error') errors.push('console: ' + m.text()); });
      panel.on('request', (r) => requests.push(r.url()));
      ev = (js) => panel.evaluate(js);
      nav = async (url) => { await panel.goto(url); };
      shot = takeShot;
      close = async () => { await browser?.close(); };
    }

    const until = async (js, what, timeout = 20000) => {
      const t0 = Date.now();
      let last;
      while (Date.now() - t0 < timeout) {
        try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(80);
      }
      throw new Error(`等待超时：${what}（最后结果：${JSON.stringify(last)?.slice(0, 300)}）`);
    };
    const top = `[...document.querySelectorAll('#overlays .dialog')].at(-1)`;
    const click = async (expr, msg) => {
      const done = await ev(`(() => { const e = ${expr}; if (!e) return false; e.click(); return true; })()`);
      if (!done) throw new Error('找不到可点击元素：' + msg);
      await sleep(200);
    };
    const openFileDiff = async (rel) => {
      await click(`${top}.querySelector('.ck-file[data-rel=${JSON.stringify(rel)}] .ck-file-name')`, rel + ' 的文件名');
      try {
        await until(`!!${top}.querySelector('.ck-file[data-rel=${JSON.stringify(rel)}] ~ .ck-diff') && !${top}.querySelector('.ck-file[data-rel=${JSON.stringify(rel)}] ~ .ck-diff.hint')`, rel + ' 的内联差异');
      } catch (e) {
        const state = await ev(`(() => { const f = ${top}.querySelector('.ck-file[data-rel=${JSON.stringify(rel)}]');
          if (!f) return { missing: true, rels: [...${top}.querySelectorAll('.ck-file[data-rel]')].map((x) => x.dataset.rel) };
          const wrap = f.closest('.ck-file-wrap');
          return { html: wrap ? wrap.innerHTML.slice(0, 600) : 'no wrap', hint: !!wrap?.querySelector('.ck-diff.hint'), error: wrap?.querySelector('.ck-diff.error-text')?.textContent || '' }; })()`);
        throw new Error(`${e.message}；现场 ${JSON.stringify(state)}`);
      }
    };
    const closeOpenDiff = async (rel) => {
      await click(`${top}.querySelector('.ck-file[data-rel=${JSON.stringify(rel)}] .ck-file-name')`, rel + ' 收起');
      await until(`!${top}.querySelector('.ck-file[data-rel=${JSON.stringify(rel)}] ~ .ck-diff')`, rel + ' 已收起');
    };

    await nav(`${BASE}/?t=${token}`);
    await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
    await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '页面打开默认工作区');
    await until(`__loom.app.checkpointSynced === true`, '页面读到检查点设置');

    // ---- the restore confirmation's inline file diff ----
    await ev(`window.loom.command('checkpointList')`);
    await until(`!!document.querySelector('.ck-row[data-checkpoint=${JSON.stringify(cp.id)}]')`, '检查点列表');
    await click(`[...document.querySelector('.ck-row[data-checkpoint=${JSON.stringify(cp.id)}]').querySelectorAll('button')].find((b) => b.textContent.includes('恢复'))`, '恢复…');
    await until(`!!${top}?.querySelector('.ck-repo')`, '恢复确认页', 20000);
    ok(engine + '：确认页列出全部改动文件', await ev(`${top}.querySelectorAll('.ck-file[data-rel]').length >= 5`));

    // ---- modified image: side-by-side ----
    await openFileDiff('logo.png');
    await until(`!!${top}.querySelector('.imgdiff')`, 'logo.png 打开图片对比');
    await until(`[...${top}.querySelectorAll('.imgdiff-pane img')].length === 2 && [...${top}.querySelectorAll('.imgdiff-pane img')].every((i) => i.complete && i.naturalWidth > 0)`, '两张图都加载完成');
    const statusLine = await ev(`${top}.querySelector('.imgdiff-status').textContent`);
    ok(engine + '：状态栏写明检查点版本尺寸', statusLine.includes('检查点版本 120×80'), statusLine);
    ok(engine + '：状态栏写明当前文件尺寸', statusLine.includes('当前文件 120×80'), statusLine);
    ok(engine + '：差异画布尚未创建（按需计算）', await ev(`!${top}.querySelector('.imgdiff canvas')`));
    ok(engine + '：三种方式且默认并排', await ev(`[...${top}.querySelectorAll('.imgdiff-mode')].length === 3 && ${top}.querySelector('.imgdiff-mode[data-mode="side"]').getAttribute('aria-pressed') === 'true'`));
    ok(engine + '：检查点一侧走 /api/checkpoints/{id}/image', (await ev(`[...${top}.querySelectorAll('.imgdiff-pane img')].map((i) => i.src)`)).some((u) => u.includes(`/api/checkpoints/${cp.id}/image`) && u.includes('side=before')));
    ok(engine + '：工作区一侧复用 /api/image', (await ev(`[...${top}.querySelectorAll('.imgdiff-pane img')].map((i) => i.src)`)).some((u) => u.includes('/api/image?')));
    await shot('side-by-side');

    // ---- overlay slider ----
    await click(`${top}.querySelector('.imgdiff-mode[data-mode="overlay"]')`, '叠加滑块');
    await until(`!!${top}.querySelector('.imgdiff-overlay-stack')`, '叠加层');
    ok(engine + '：叠加层里有两张图', await ev(`${top}.querySelectorAll('.imgdiff-overlay-stack img').length === 2`));
    const clip50 = await ev(`${top}.querySelector('.imgdiff-layer-after').style.clipPath`);
    ok(engine + '：分隔线默认在中间', /^inset\(/.test(clip50) && clip50.includes('50%'), clip50);
    await ev(`(() => { const r = ${top}.querySelector('.imgdiff-range'); r.value = '25'; r.dispatchEvent(new Event('input', { bubbles: true })); return true; })()`);
    const clip25 = await ev(`${top}.querySelector('.imgdiff-layer-after').style.clipPath`);
    ok(engine + '：拖动滑块后裁切位置跟着变', /^inset\(/.test(clip25) && clip25.includes('25%'), clip25);
    ok(engine + '：分隔线跟着滑块移动', await ev(`${top}.querySelector('.imgdiff-divider').style.left === '25%'`));
    const rangeBox = await ev(`(() => { const b = ${top}.querySelector('.imgdiff-range').getBoundingClientRect(); return { w: Math.round(b.width), h: Math.round(b.height), bottom: Math.round(b.bottom), view: innerHeight }; })()`);
    ok(engine + '：滑块本身可见可用', rangeBox.h >= 12 && rangeBox.w > 100 && rangeBox.bottom <= rangeBox.view, JSON.stringify(rangeBox));
    await shot('overlay-slider');

    // ---- difference highlight: only now is pixel work done ----
    await click(`${top}.querySelector('.imgdiff-mode[data-mode="diff"]')`, '差异高亮');
    await until(`/\\d+ 个像素不同/.test(${top}.querySelector('.imgdiff-status').textContent)`, '差异计算完成', 30000);
    const summary = await ev(`${top}.querySelector('.imgdiff-status').textContent`);
    ok(engine + '：差异高亮数出 20×20 的改动像素', summary.includes('400 个像素不同'), summary);
    const pixels = await ev(`(() => { const c = ${top}.querySelector('.imgdiff canvas'); const d = c.getContext('2d').getImageData(0, 0, c.width, c.height).data; let red = 0, all = 0;
      for (let i = 0; i < d.length; i += 4) { all++; if (d[i] === 255 && d[i + 1] === 77 && d[i + 2] === 109) red++; } return { red, all, w: c.width, h: c.height }; })()`);
    ok(engine + '：画布上的红色像素就是改动的 400 个', pixels.red === 400 && pixels.all === 120 * 80 && pixels.w === 120 && pixels.h === 80, JSON.stringify(pixels));
    await shot('diff-highlight');

    // ---- zoom is on demand and reversible ----
    await click(`${top}.querySelector('.imgdiff-zoom-btn[aria-label="放大"]')`, '放大');
    ok(engine + '：放大到 125%', await ev(`${top}.querySelector('.imgdiff-zoom-label').textContent === '125%'`));
    await click(`[...${top}.querySelectorAll('.imgdiff-zoom-btn')].find((b) => b.textContent === '适合')`, '适合窗口');
    ok(engine + '：适合窗口回到 100%', await ev(`${top}.querySelector('.imgdiff-zoom-label').textContent === '100%'`));
    await closeOpenDiff('logo.png');

    // ---- large image: bounded canvas, synced scrolling, no page stall ----
    await openFileDiff('big.png');
    await until(`[...${top}.querySelectorAll('.imgdiff-pane img')].length === 2 && [...${top}.querySelectorAll('.imgdiff-pane img')].every((i) => i.complete && i.naturalWidth > 0)`, '大图加载');
    const fit = await ev(`${top}.querySelector('.imgdiff-zoom-label').textContent`);
    ok(engine + '：大图默认缩小到适合窗口', parseInt(fit, 10) < 50, fit);
    for (let i = 0; i < 3; i++) await click(`${top}.querySelector('.imgdiff-zoom-btn[aria-label="放大"]')`, '放大');
    ok(engine + '：放大后可滚动', await ev(`(() => { const a = ${top}.querySelector('.imgdiff-pane[data-side="before"] .imgdiff-scroll'); return a.scrollWidth > a.clientWidth; })()`));
    await ev(`(() => { const a = ${top}.querySelector('.imgdiff-pane[data-side="before"] .imgdiff-scroll'); a.scrollLeft = 120; a.dispatchEvent(new Event('scroll')); return true; })()`);
    ok(engine + '：并排滚动位置同步', await ev(`${top}.querySelector('.imgdiff-pane[data-side="after"] .imgdiff-scroll').scrollLeft === 120`));
    await click(`${top}.querySelector('.imgdiff-mode[data-mode="diff"]')`, '大图差异高亮');
    await until(`/\\d+ 个像素不同/.test(${top}.querySelector('.imgdiff-status').textContent)`, '大图差异完成', 60000);
    const big = await ev(`(() => { const c = ${top}.querySelector('.imgdiff canvas'); return { w: c.width, h: c.height, text: ${top}.querySelector('.imgdiff-status').textContent }; })()`);
    ok(engine + '：大图差异画布按 2048 上限渲染', big.w === 2048 && big.h === 1418, big.w + '×' + big.h);
    ok(engine + '：状态栏说明预览分辨率', big.text.includes('预览分辨率') && big.text.includes('原图 2600×1800'), big.text);
    await shot('large-diff-bounded');
    await closeOpenDiff('big.png');

    // ---- SVG goes through the same viewer (the endpoint sandboxes it) ----
    // Keep both SVG loads pending while checking the wait condition. An empty
    // image list used to pass every(), before the viewer had mounted either
    // side. Release the real loads only after the waiting task has yielded.
    await ev(`(() => {
      const proto = HTMLImageElement.prototype;
      const src = Object.getOwnPropertyDescriptor(proto, 'src');
      const pending = [];
      window.__releaseSVG = () => {
        Object.defineProperty(proto, 'src', src);
        for (const load of pending) load();
      };
      Object.defineProperty(proto, 'src', { ...src, set(value) {
        if (String(value).includes('icon.svg')) pending.push(() => src.set.call(this, value));
        else src.set.call(this, value);
      } });
    })()`);
    await openFileDiff('icon.svg');
    let svgReady = false;
    const svgLoading = until(`[...${top}.querySelectorAll('.imgdiff-pane img')].length === 2 && [...${top}.querySelectorAll('.imgdiff-pane img')].every((i) => i.complete && i.naturalWidth > 0)`, 'SVG 对比加载').then(() => { svgReady = true; });
    await ev(`new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))`);
    ok(engine + '：SVG 尚未加载时继续等待两侧图片', !svgReady);
    await ev(`window.__releaseSVG()`);
    await svgLoading;
    const svgLine = await ev(`${top}.querySelector('.imgdiff-status').textContent`);
    ok(engine + '：SVG 两侧都按图片加载', svgLine.includes('检查点版本 80×40'), svgLine);
    await click(`${top}.querySelector('.imgdiff-mode[data-mode="diff"]')`, 'SVG 差异高亮');
    try {
      await until(`/\\d+ 个像素不同/.test(${top}.querySelector('.imgdiff-status').textContent)`, 'SVG 差异完成', 30000);
    } catch (e) {
      const st = await ev(`({ status: ${top}.querySelector('.imgdiff-status')?.textContent, canvas: !!${top}.querySelector('.imgdiff canvas'), stage: ${top}.querySelector('.imgdiff-stage')?.textContent.slice(0, 160) })`);
      throw new Error(`${e.message}；现场 ${JSON.stringify(st)}`);
    }
    const svgPixels = await ev(`(() => { const c = ${top}.querySelector('.imgdiff canvas'); const d = c.getContext('2d').getImageData(0, 0, c.width, c.height).data; let red = 0;
      for (let i = 0; i < d.length; i += 4) if (d[i] === 255 && d[i + 1] === 77 && d[i + 2] === 109) red++; return { red, text: ${top}.querySelector('.imgdiff-status').textContent }; })()`);
    ok(engine + '：SVG 差异画布可读（未被 CSP 沙箱污染）', svgPixels.red > 100, JSON.stringify(svgPixels).slice(0, 200));
    await shot('svg-diff');
    await closeOpenDiff('icon.svg');

    // ---- added and deleted images keep one side ----
    await openFileDiff('added.png');
    await until(`!!${top}.querySelector('.imgdiff')`, '新增图片的对比');
    await until(`${top}.querySelector('.imgdiff-status').textContent.includes('检查点里没有这个文件')`, '新增图片说明缺少检查点版本');
    ok(engine + '：新增图片只显示一侧', await ev(`${top}.querySelectorAll('.imgdiff-pane img').length === 1`));
    ok(engine + '：只有一侧时叠加和差异不可用', await ev(`${top}.querySelector('.imgdiff-mode[data-mode="overlay"]').disabled && ${top}.querySelector('.imgdiff-mode[data-mode="diff"]').disabled`));
    await shot('added-image');
    await closeOpenDiff('added.png');

    await openFileDiff('gone.png');
    await until(`${top}.querySelector('.imgdiff-status').textContent.includes('当前工作区已删除这个文件')`, '删除图片说明当前文件不存在');
    ok(engine + '：删除图片只显示检查点一侧', await ev(`${top}.querySelectorAll('.imgdiff-pane img').length === 1`));
    await shot('deleted-image');
    await closeOpenDiff('gone.png');

    // ---- a binary that is not an image keeps the old answer ----
    await click(`${top}.querySelector('.ck-file[data-rel="blob.bin"] .ck-file-name')`, 'blob.bin 的文件名');
    await until(`${top}.querySelector('.ck-file[data-rel="blob.bin"] ~ .ck-diff')?.textContent === '二进制文件，不显示差异。'`, 'blob.bin 的差异读取完成');
    ok(engine + '：非图片二进制仍显示「二进制文件，不显示差异。」', await ev(`(${top}.querySelector('.ck-file[data-rel="blob.bin"] ~ .ck-diff').textContent === '二进制文件，不显示差异。')`));
    ok(engine + '：非图片二进制不出现图片对比', await ev(`!${top}.querySelector('.ck-file[data-rel="blob.bin"] ~ .ck-diff .imgdiff')`));
    await shot('binary-unchanged');

    ok(engine + '：页面没有异常', !errors.length, errors.slice(0, 2).join(' | '));
    ok(engine + '：网络记录里检查点图片走新接口', requests.some((u) => u.includes(`/api/checkpoints/${cp.id}/image`) && u.includes('side=before')));
    ok(engine + '：网络记录里工作区图片走 /api/image', requests.some((u) => /\/api\/image\?/.test(u)));
  } finally {
    await disposeAll([
      () => panel?.close?.(),
      () => close?.(),
      async () => {
        const result = run('stop');
        if (result.error) throw result.error;
        if (result.status !== 0) throw new Error('private daemon stop failed: ' + result.stderr);
      },
      () => stopOwned(recordOwned(env), env),
      () => {
        if (recordOwned(env).size) throw new Error('private daemon still owns its HOME');
        if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
      },
    ]);

  }
}

let failed = false;
let pw = null;
if (ENGINES.includes('webkit')) {
  try { pw = await loadPlaywright(); } catch (e) { console.error('WebKit 环境不可用：' + e.message); process.exit(3); }
}
for (const engine of ENGINES) {
  console.log(`== ${engine}`);
  try { await runEngine(engine, pw); } catch (e) { failed = true; console.error(`✗ [${engine}]`, e?.stack || e); }
}
if (failed) process.exitCode = 1;
else console.log('\n全部通过。截图：' + SHOTS);
