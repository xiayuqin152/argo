#!/usr/bin/env node
// Real loomd/ptyd + xterm: probe default colors, cursor and indexed colors
// before attach and while a TUI is running. Check that the last row fits.
// No model calls or real user state.
//
//   node web/dev/e2e-terminal-theme-fit.mjs --engine chromium|webkit|both
//        [--dpr 1|2] [--geometry-only] [--measure-only] [--loomd PATH] [--shots DIR] [--keep]
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL, fileURLToPath } from 'node:url';
import { freePort } from './cdp.mjs';
import { chromePath, loomdBinary, opt, recordOwned, runMarker, shotsDir, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { BUILTIN_THEMES } from '../js/terminal-theme-data.js';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const engineArg = argv.includes('--both') ? 'both' : opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => ['chromium', 'webkit'].includes(e))) throw Error('--engine 需要 chromium|webkit|both');
const DPR = Number(opt(argv, '--dpr', '1'));
const CODEX = opt(argv, '--codex');
const GEOMETRY_ONLY = argv.includes('--geometry-only');
const MEASURE_ONLY = argv.includes('--measure-only');
if (![1, 2].includes(DPR)) throw Error('--dpr 需要 1|2');
const SHOTS = shotsDir(argv, '/tmp/loom-terminal-theme-fit');
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
if (engines.length > 1) {
  const shared = argv.filter((a) => a !== '--both');
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  if (!argv.includes('--loomd')) shared.push('--loomd', loomdBinary(argv));
  let code = 0;
  for (const engine of engines) {
    const args = shared.includes('--engine') ? shared.map((a, i) => shared[i - 1] === '--engine' ? engine : a) : [...shared, '--engine', engine];
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}
const engine = engines[0];
const binary = loomdBinary(argv);
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `loom-terminal-theme-fit-${engine}-`)));
const env = { SHELL: '/bin/bash', LANG: 'C.UTF-8', TERM: 'xterm-256color', ...runMarker() };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime' })) {
  env[key] = path.join(base, dir);
  fs.mkdirSync(env[key], { mode: 0o700 });
}
env.PATH = safePath();
if (CODEX) {
  env.CODEX_HOME = path.join(base, 'codex-home');
  env.CODEX_DISABLE_UPDATE_CHECK = '1';
  env.E2E_API_KEY = 'fake-local-e2e';
  fs.mkdirSync(env.CODEX_HOME, { mode: 0o700 });
  fs.writeFileSync(path.join(env.CODEX_HOME, 'config.toml'), 'model_provider = "local-test"\nmodel = "fake-model"\n[model_providers.local-test]\nname = "local-test"\nbase_url = "http://127.0.0.1:9/v1"\nenv_key = "E2E_API_KEY"\nwire_api = "responses"\n');
}
const fixture = path.join(DIR, 'terminal-theme-fit-tui.py');
const profile = 'Theme Fit fake';
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'));
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' }, ext: false,
  profiles: [{ name: profile, engine: 'other', command: fixture, args: [path.join(base, 'agent')] }],
}));
trackTestEnv(env);

async function until(fn, what, ms = 30000) {
  const deadline = Date.now() + ms;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e; }
    await sleep(50);
  }
  throw Error(`等待超时：${what}（最后：${last?.stack || JSON.stringify(last)}）`);
}
async function loadPlaywright() {
  for (const candidate of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(candidate)) continue;
    const mod = await import(pathToFileURL(candidate).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}
function launch(pw) {
  if (engine === 'webkit') return pw.webkit.launch({ headless: true, timeout: 60000 });
  return pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}
const queries = (dir) => fs.existsSync(path.join(dir, 'queries.jsonl'))
  ? fs.readFileSync(path.join(dir, 'queries.jsonl'), 'utf8').trim().split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
const sizes = (dir) => fs.existsSync(path.join(dir, 'sizes.jsonl'))
  ? fs.readFileSync(path.join(dir, 'sizes.jsonl'), 'utf8').trim().split('\n').filter(Boolean).map((l) => JSON.parse(l)) : [];
const oscColor = (hex) => 'rgb:' + [1, 3, 5].map((i) => hex.slice(i, i + 2).toLowerCase().repeat(2)).join('/');
function expectedComposer(hex) {
  const bg = [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16));
  const light = 0.299 * bg[0] + 0.587 * bg[1] + 0.114 * bg[2] > 128;
  const [top, alpha] = light ? [[0, 0, 0], 0.04] : [[255, 255, 255], 0.12];
  return '#' + bg.map((c, i) => Math.floor(top[i] * alpha + c * (1 - alpha)).toString(16).padStart(2, '0')).join('');
}
const checks = [];
const edgeMetrics = [];
const check = (value, name) => { checks.push({ pass: !!value, assertion: name }); assert.ok(value, name); console.log('PASS', name); };
const edgeCheck = (value, name) => { if (!MEASURE_ONLY) check(value, name); };

let browser = null;
let failed = null;
let page = null;
let api = null;
try {
  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
  spawn(binary, ['serve', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
  let token = '';
  await until(async () => {
    try { token = (await fs.promises.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); } catch { return false; }
    return token;
  }, '私有 loomd token');
  api = async (p, body, method) => {
    const r = await fetch(url + p, { method: method || (body !== undefined ? 'POST' : 'GET'), headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body !== undefined ? JSON.stringify(body) : undefined });
    const text = await r.text();
    assert.ok(r.ok, `${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  await until(async () => (await fetch(url + '/api/health', { headers: { Authorization: `Bearer ${token}` } })).ok, '真实 loomd 健康');
  const root = path.join(env.HOME, 'project');
  fs.mkdirSync(root);
  const ws = await createProjectFixture(api, 'terminal theme fit', [root]);
  const contextKey = 'root:' + root;

  // HC answers color probes inside the PTY and filters those queries out of
  // its viewer stream. A direct PTY needs an attached renderer to reply.
  const detachedDir = path.join(base, 'detached');
  const detached = await api('/api/terminals', { ws: ws.id, cwd: root, context: contextKey, command: [fixture, detachedDir], cols: 100, rows: 30 });
  await until(() => queries(detachedDir).length === 1, '无页面时假 CLI 的首次查询结束');
  const detachedQuery = queries(detachedDir)[0];
  const hc = (await api('/api/runtime/herdr-core')).running;
  const indexed = ['#1d1f21', '#cc6666'];
  if (hc) {
    check(!detachedQuery.timed_out, '无页面时内核会立即回应终端颜色查询');
    for (const [slot, hex] of [['10', '#ffffff'], ['11', '#282c34'], ['4;0', indexed[0]], ['4;1', indexed[1]]]) {
      check(detachedQuery.replies[slot]?.hex === hex, `无主题时内核使用默认颜色 ${slot} ${hex}`);
    }
    const firstDir = path.join(base, 'preset');
    const display = { fg: '#153760', bg: '#fff6eb', cursor: '#4b764a', cell: [9, 17] };
    const first = await api('/api/terminals', { ws: ws.id, cwd: root, context: contextKey, command: [fixture, firstDir], display });
    await until(() => queries(firstDir).length === 1, '启动前传入的配色');
    const q = queries(firstDir)[0];
    check(!q.timed_out && q.replies['10'].hex === display.fg && q.replies['11'].hex === display.bg && q.replies['12'].hex === display.cursor, '首个页面连接前已使用创建时指定的前景、背景和光标');
    await api('/api/terminals/' + first.id, undefined, 'DELETE');
  } else {
    check(detachedQuery.timed_out && Object.keys(detachedQuery.replies).length === 0, '没有渲染器和 HC 时不会代答 OSC 查询');
  }
  await api('/api/terminals/' + detached.id, undefined, 'DELETE');

  const pw = await loadPlaywright();
  browser = await launch(pw);
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: DPR, colorScheme: 'dark' });
  await context.addInitScript(() => {
    window.__oscWire = [];
    window.__resizeWire = [];
    window.__displayWire = [];
    const WS = window.WebSocket;
    const text = (data) => {
      try { return new TextDecoder().decode(data instanceof Uint8Array ? data : new Uint8Array(data)); } catch { return ''; }
    };
    window.WebSocket = class extends WS {
      constructor(...args) {
        super(...args);
        if (!String(args[0]).includes('/io')) return;
        this.addEventListener('message', (event) => {
          if (typeof event.data === 'string') return;
          const value = text(event.data);
          if (value.includes(']11;?')) window.__oscWire.push({ direction: 'in', at: performance.now() });
        });
      }
      send(data) {
        const value = typeof data === 'string' ? data : text(data);
        if (typeof data === 'string') {
          try {
            const frame = JSON.parse(data);
            if (frame.type === 'display') window.__displayWire.push(frame.display);
            if (frame.type === 'resize') window.__resizeWire.push({ cols: frame.cols, rows: frame.rows, at: performance.now() });
          } catch {}
        }
        if (value.includes(']11;rgb:')) window.__oscWire.push({ direction: 'out', at: performance.now(), value: value.match(/\]11;rgb:[^\x1b\x07]*/)?.[0] });
        return super.send(data);
      }
    };
    try { Object.defineProperty(navigator, 'platform', { get: () => 'MacIntel', configurable: true }); } catch {}
    window.__native = [];
    window.webkit = { messageHandlers: { loom: { postMessage(m) { window.__native.push(JSON.parse(JSON.stringify(m))); } } } };
    window.loom = { shell: { build: 1, caps: ['appearance'] } };
  });
  page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', (e) => pageErrors.push(String(e)));
  await page.goto(`${url}/?t=${encodeURIComponent(token)}`);
  await until(() => page.evaluate('!!window.__loom'), '页面模块');
  await until(() => page.evaluate(`__loom.term.workspaceStatus()==='ready'`), '终端列表');
  await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(() => page.evaluate(`__loom.app.wsId===${JSON.stringify(ws.id)}`), '工作区');
  await page.evaluate(`__loom.switchContext(${JSON.stringify(contextKey)})`);
  await page.evaluate(`window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'windowFocus',key:true}}))`);
  const shot = async (name) => {
    await page.locator('.toast-close').evaluateAll((els) => els.forEach((el) => el.click()));
    return page.screenshot({ path: path.join(SHOTS, `${engine}-dpr${DPR}-${name}.png`) });
  };
  const paneRef = (id) => `__loom.term.paneOf(${JSON.stringify(id)})`;
  const paneReady = (id) => until(() => page.evaluate(`!!${paneRef(id)}?.opened && !${paneRef(id)}?.syncing`), '终端窗格就绪');
  const pty = (id) => api('/api/terminals/' + id);

  const shell = await page.evaluate('__loom.term.newTerminal()');
  await paneReady(shell.id);
  if (hc) {
    await until(() => page.evaluate('window.__displayWire.some(d => d.cell?.every(px => px > 0))'), '首次连接同步实际单元格尺寸');
  }
  await until(() => page.evaluate(`(()=>{const b=${paneRef(shell.id)}.term.buffer.active,lines=[];for(let i=0;i<b.length;i++){const s=b.getLine(i)?.translateToString(true).trim();if(s)lines.push(s)}return /[$#]$/.test(lines.at(-1)||'')})()`), '真实 shell 提示符已绘制');
  await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const shellDir = path.join(base, 'shell');
  await api(`/api/terminals/${shell.id}/input`, { data: `python3 ${fixture} ${shellDir}\r` });
  await until(() => fs.existsSync(path.join(shellDir, 'ready')) && queries(shellDir).length === 1, '从真实 shell 启动的假 CLI 收到首轮应答', 8000);
  check(!queries(shellDir)[0].timed_out, '手动启动的 CLI 在 250ms 级探测窗口内收到 OSC 应答');

  async function selectScheme(theme) {
    const before = queries(shellDir).length;
    await page.evaluate(async ({ mode, id }) => {
      const { app, saveSettings } = await import('/js/state.js');
      app.settings.uiAppearance = mode;
      app.settings[mode === 'dark' ? 'termThemeDark' : 'termThemeLight'] = id;
      saveSettings();
    }, { mode: theme.mode, id: theme.id });
    await until(() => page.evaluate(`(()=>{const p=${paneRef(shell.id)};return p.term.options.theme.background===${JSON.stringify(theme.background)} && getComputedStyle(p.term.element).backgroundColor===${JSON.stringify('rgb(' + [1, 3, 5].map((i) => parseInt(theme.background.slice(i, i + 2), 16)).join(', ') + ')')}})()`), `${theme.id} 应用到 xterm`);
    await sleep(40);
    check(queries(shellDir).length === before, `${theme.id}：切换配色不向已运行 CLI 注入输入`);
    await api(`/api/terminals/${shell.id}/input`, { data: 'q' });
    await until(() => queries(shellDir).length === before + 1, `${theme.id} 的 OSC 应答`);
    const q = queries(shellDir).at(-1);
    check(!q.timed_out, `${theme.id}：OSC 4/10/11/12 五个应答齐全`);
    const palette = hc ? indexed : theme.ansi;
    for (const [key, color] of [['10', theme.foreground], ['11', theme.background], ['12', theme.cursor], ['4;0', palette[0]], ['4;1', palette[1]]]) {
      check(q.replies[key]?.value === oscColor(color), `${theme.id}：${key} 回答 ${color}`);
    }
    const ansi = await page.evaluate(`(() => { const t = ${paneRef(shell.id)}.term.options.theme; return [t.black, t.red]; })()`);
    check(ansi[0] === theme.ansi[0] && ansi[1] === theme.ansi[1], `${theme.id}：页面渲染使用所选 ANSI 调色板`);
    check(q.composer_bg === expectedComposer(theme.background), `${theme.id}：Codex 12%/4% 叠加值与真实终端算法一致`);
    if (['argo-dark', 'catppuccin-mocha', 'argo-light', 'solarized-light'].includes(theme.id)) await shot(theme.id);
  }
  async function settle(id, dir) {
    await page.evaluate('__loom.term.refitAll()');
    await until(async () => {
      // ResizeObserver can still hold the old rectangle just after a layout
      // change. Compare with a fresh DOM measurement, independent of that cache.
      const state = await page.evaluate(`(async () => {
        const { proposeOverlayDimensions } = await import('/js/term-fit.js');
        const p = ${paneRef(id)};
        return { cols: p.term.cols, rows: p.term.rows, proposed: proposeOverlayDimensions(p.term) };
      })()`);
      const remote = await pty(id);
      return state.proposed && state.cols === state.proposed.cols && state.rows === state.proposed.rows && remote.cols === state.cols && remote.rows === state.rows;
    }, 'xterm 与 PTY 尺寸一致');
    if (dir) await until(() => {
      const current = sizes(dir).at(-1);
      return page.evaluate(`(()=>{const t=${paneRef(id)}.term;return {cols:t.cols,rows:t.rows}})()`).then((s) => current?.cols === s.cols && current?.rows === s.rows);
    }, '假 CLI 收到 SIGWINCH 并重画');
    await sleep(100);
  }
  async function assertLastRow(id, label, capture = false) {
    const m = await page.evaluate(`(()=>{
      const p=${paneRef(id)},t=p.term,h=p.host,s=h.querySelector('.xterm-screen'),x=t.element;
      const hr=h.getBoundingClientRect(),sr=s.getBoundingClientRect(),fr=document.querySelector('#statusbar').getBoundingClientRect();
      const cell=t._core._renderService.dimensions.css.cell,cs=getComputedStyle(x),scs=getComputedStyle(s);
      const canvas = t._core._renderService._renderer.value._canvas;
      const top=sr.top+(t.rows-1)*cell.height,bottom=top+cell.height;
      const pad=parseFloat(cs.paddingBottom)||0;
      const hit=document.elementFromPoint(sr.left+Math.min(30,sr.width/2),bottom-0.5);
      const line=t.buffer.active.getLine(t.rows-1)?.translateToString(true)||'';
      const ruler=t.buffer.active.getLine(3)?.translateToString(true)||'';
      const sb=h.querySelector('.xterm-scrollable-element > .scrollbar.vertical, .xterm-scrollable-element > .xterm-scrollbar.vertical, .xterm-scrollbar');
      const br=sb?.getBoundingClientRect();
      const vp=h.querySelector('.xterm-viewport'),se=h.querySelector('.xterm-scrollable-element'),row=s.querySelectorAll('.xterm-rows > div')[4],lastGlyph=row?.lastElementChild;
      const measure=h.querySelector('.xterm-char-measure-element'),glyphStyle=lastGlyph?getComputedStyle(lastGlyph):null,measureStyle=measure?getComputedStyle(measure):null;
      const rect=(el)=>el?el.getBoundingClientRect().toJSON():null;
      return {frame:canvas && [canvas.width,canvas.height],rows:t.rows,cols:t.cols,cellW:cell.width,cellH:cell.height,webgl:!!p.webgl,renderer:p.webgl?'webgl':'dom',
        hostLeft:hr.left,hostRight:hr.right,hostTop:hr.top,hostBottom:hr.bottom,screenLeft:sr.left,screenRight:sr.right,screenTop:sr.top,screenBottom:sr.bottom,screenWidth:sr.width,
        leftGap:sr.left-hr.left,rightGap:hr.right-sr.right,screenMarginLeft:parseFloat(scs.marginLeft)||0,
        paddingLeft:parseFloat(cs.paddingLeft)||0,paddingRight:parseFloat(cs.paddingRight)||0,paddingBottom:pad,
        rulerTop:sr.top+4*cell.height,rulerCols:[...ruler].length,rulerFull:[...ruler].length===t.cols&&[...ruler].every((c)=>c==='─'),
        scrollbar:br?{left:br.left,right:br.right,width:br.width}:null,resizeCount:window.__resizeWire.length,
        domDiagnostics:{viewport:rect(vp),viewportClientWidth:vp?.clientWidth,scrollable:rect(se),scrollableBackground:se?getComputedStyle(se).backgroundColor:null,scrollbarClass:sb?.className,scrollbarOpacity:sb?getComputedStyle(sb).opacity:null,row:rect(row),rowText:row?.textContent,lastGlyph:rect(lastGlyph),lastGlyphText:lastGlyph?.textContent,glyphStyle:glyphStyle?{font:glyphStyle.font,fontFamily:glyphStyle.fontFamily,fontSize:glyphStyle.fontSize,fontWeight:glyphStyle.fontWeight,letterSpacing:glyphStyle.letterSpacing}:null,measureStyle:measureStyle?{font:measureStyle.font,fontFamily:measureStyle.fontFamily,fontSize:measureStyle.fontSize,fontWeight:measureStyle.fontWeight,letterSpacing:measureStyle.letterSpacing}:null},
        fontSize:t.options.fontSize,lineHeight:t.options.lineHeight,viewport:{width:innerWidth,height:innerHeight},
        rowTop:top,rowBottom:bottom,statusbarTop:fr.top,line,hitInside:h.contains(hit),dpr:devicePixelRatio};
    })()`);
    edgeMetrics.push({ label, ...m });
    fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-${label.replaceAll(/[^a-z0-9-]/gi, '_')}.json`), JSON.stringify(m, null, 2));
    check(m.line.includes('LAST ROW 完整可见'), `${label}：缓冲区最后一行是假 CLI 的标记行`);
    check(m.rowBottom <= m.hostBottom - m.paddingBottom + 0.01, `${label}：最后一行完整落在底部内边距之前（${m.rowBottom.toFixed(2)} <= ${(m.hostBottom - m.paddingBottom).toFixed(2)}）`);
    check(m.hostBottom <= m.statusbarTop + 0.01 && m.hitInside, `${label}：状态栏没有遮住最后一行`);
    edgeCheck(Math.abs(m.screenTop - m.hostTop - 6) <= 0.05, `${label}：首行距顶部 6px`);
    edgeCheck(Math.abs(m.leftGap - 4) <= 0.05 && m.screenMarginLeft === 0, `${label}：首列距左边框 4px（实测 ${m.leftGap.toFixed(2)}）`);
    edgeCheck(m.rightGap >= 3.95 && m.rightGap < 4 + m.cellW + 0.05, `${label}：右侧只有 4px 加不足一列的取整余量（实测 ${m.rightGap.toFixed(2)} / 列宽 ${m.cellW.toFixed(2)}）`);
    // xterm WebGL rounds the entire canvas to CSS pixels, while individual
    // cells can span a half CSS pixel on a high-DPI screen.
    const gridWidth = m.cols * m.cellW;
    edgeCheck(Math.abs(m.screenWidth - (m.webgl ? Math.round(gridWidth) : gridWidth)) <= 0.05, `${label}：满宽横线对应的 ${m.cols} 列都落在屏幕层内`);
    if (m.webgl) edgeCheck(m.frame[0] === gridWidth * m.dpr && m.frame[1] === m.rows * m.cellH * m.dpr, `${label}：WebGL 画布覆盖完整物理像素网格`);
    edgeCheck(m.rulerFull, `${label}：假 TUI 横线画到第 ${m.cols} 列（实测 ${m.rulerCols}）`);
    edgeCheck(m.scrollbar && m.scrollbar.left < m.screenRight - 1 && m.scrollbar.right <= m.hostRight + 0.01, `${label}：滚动条覆盖在内容上，不占终端列宽`);
    if (capture) {
      const isBlue = ({ rgba: [r, g, b, a] }) => a === 255 && r < 90 && g > 60 && g < 130 && b > 150;
      let pixels;
      // Resize can settle the buffer one frame before a DPR-2 WebGL canvas has
      // repainted every row. Capture only once the pixels under test exist;
      // retain and assert the last image if they never arrive.
      for (let attempt = 0; attempt < 20; attempt++) {
        const png = await shot(label);
        pixels = await page.evaluate(async ({ base64, m }) => {
        const img = new Image();
        img.src = 'data:image/png;base64,' + base64;
        await img.decode();
        const canvas = document.createElement('canvas');
        canvas.width = img.naturalWidth; canvas.height = img.naturalHeight;
        const ctx = canvas.getContext('2d', { willReadFrequently: true });
        ctx.drawImage(img, 0, 0);
        const sx = img.naturalWidth / innerWidth, sy = img.naturalHeight / innerHeight;
        const x = Math.floor((m.screenLeft + (m.cols - 2) * m.cellW) * sx);
        const samples = [];
        for (let y = m.rowTop + 0.5; y < m.rowBottom - 1; y += 1) {
          const d = ctx.getImageData(x, Math.floor(y * sy), 1, 1).data;
          samples.push({ y, rgba: [d[0], d[1], d[2], d[3]] });
        }
        const rulerHits = (left) => {
          let hits = 0;
          const x0 = Math.max(0, Math.floor(left * sx)), x1 = Math.min(canvas.width, Math.ceil((left + m.cellW) * sx));
          const y0 = Math.max(0, Math.floor(m.rulerTop * sy)), y1 = Math.min(canvas.height, Math.ceil((m.rulerTop + m.cellH) * sy));
          for (let py = y0; py < y1; py++) for (let px = x0; px < x1; px++) {
            const [r, g, b, a] = ctx.getImageData(px, py, 1, 1).data;
            if (a === 255 && r > 120 && g > 55 && r > g * 1.15 && g > b * 1.25) hits++;
          }
          return hits;
        };
        return { samples, rulerFirst: rulerHits(m.screenLeft), rulerLast: rulerHits(m.screenLeft + (m.cols - 1) * m.cellW) };
        }, { base64: png.toString('base64'), m });
        const blueNow = pixels.samples.filter(isBlue).length;
        const bottomReady = blueNow === pixels.samples.length && pixels.samples.length >= Math.max(1, Math.floor(m.cellH) - 1);
        const rulerReady = MEASURE_ONLY || (pixels.rulerFirst > 0 && pixels.rulerLast > 0);
        if (bottomReady && rulerReady) break;
        await sleep(50);
      }
      const blue = pixels.samples.filter(isBlue).length;
      check(blue === pixels.samples.length && pixels.samples.length >= Math.max(1, Math.floor(m.cellH) - 1), `${label}：实际截图中最后一行除 1px 取整余量外未被裁掉（${blue}/${pixels.samples.length}；差异 ${JSON.stringify(pixels.samples.filter((p) => !isBlue(p)))}）`);
      edgeCheck(pixels.rulerFirst > 0 && pixels.rulerLast > 0, `${label}：实际截图首列和末列都有满宽横线像素（${pixels.rulerFirst}/${pixels.rulerLast}）`);
    }
    return m;
  }

  async function assertImeGeometry(id, label) {
    const m = await page.evaluate(`(()=>{
      const p=${paneRef(id)},t=p.term,b=t.buffer.active,s=p.host.querySelector('.xterm-screen'),sr=s.getBoundingClientRect();
      const cell=t._core._renderService.dimensions.css.cell;
      t.textarea.dispatchEvent(new CompositionEvent('compositionstart',{bubbles:true,data:''}));
      const helper=t._core._compositionHelper;
      helper?.updateCompositionElements?.(true);
      const view=t.element.querySelector('.composition-view'),vr=view.getBoundingClientRect(),tr=t.textarea.getBoundingClientRect();
      const expectedLeft=sr.left+Math.min(b.cursorX,t.cols-1)*cell.width,expectedTop=sr.top+b.cursorY*cell.height;
      const out={supported:!!helper,cursorX:b.cursorX,cursorY:b.cursorY,expectedLeft,expectedTop,viewLeft:vr.left,viewTop:vr.top,textareaLeft:tr.left,textareaTop:tr.top,screenLeft:sr.left,screenTop:sr.top,cellW:cell.width,cellH:cell.height};
      t.textarea.dispatchEvent(new CompositionEvent('compositionend',{bubbles:true,data:''}));
      return out;
    })()`);
    edgeMetrics.push({ label, ime: m });
    fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-${label}.json`), JSON.stringify(m, null, 2));
    edgeCheck(m.supported && Math.abs(m.viewLeft - m.expectedLeft) <= 0.05 && Math.abs(m.textareaLeft - m.expectedLeft) <= 0.05, `${label}：IME 候选框横向锚在光标所在列`);
    edgeCheck(m.supported && Math.abs(m.viewTop - m.expectedTop) <= 0.05 && Math.abs(m.textareaTop - m.expectedTop) <= 0.05, `${label}：IME 候选框纵向锚在光标所在行`);
  }

  await page.evaluate(async () => {
    const { app, saveSettings } = await import('/js/state.js');
    app.settings.uiAppearance = 'dark'; app.settings.termThemeDark = 'catppuccin-mocha'; saveSettings();
  });
  for (const [width, height] of [[1440, 900], [1101, 737], [901, 643], [1441, 901]]) {
    await page.setViewportSize({ width, height });
    await settle(shell.id, shellDir);
    await assertLastRow(shell.id, `shell-${width}x${height}`, width === 1101);
  }
  await page.evaluate(`${paneRef(shell.id)}.dropWebgl()`);
  await settle(shell.id, shellDir);
  const dom = await assertLastRow(shell.id, 'shell-dom-renderer', true);
  edgeCheck(!dom.webgl, 'DOM 渲染器已实测');
  await assertImeGeometry(shell.id, 'shell-ime');
  const beforeSplit = await page.evaluate(`(() => {
    const pane = ${paneRef(shell.id)};
    window.__hostScrolls = [];
    pane.host.addEventListener('scroll', () => window.__hostScrolls.push([pane.host.scrollLeft, pane.host.scrollTop]));
    return pane.term.cols;
  })()`);
  const split = await page.evaluate(`(()=>{const p=${paneRef(shell.id)};return !!__loom.term.addPane({k:'browser',id:'theme-fit-browser'},{ctx:p.ctx,nextTo:p.key,dir:'h',focus:false})})()`);
  check(split, '浏览器分屏创建成功');
  await settle(shell.id, shellDir);
  check(await page.evaluate(`${paneRef(shell.id)}.term.cols`) < beforeSplit, '分屏后终端列数随可视宽度缩小');
  await assertLastRow(shell.id, 'shell-split', true);
  const hostScrolls = await page.evaluate('window.__hostScrolls');
  check(!hostScrolls.length, `分屏期间终端外层不跟随输入光标滚动（${JSON.stringify(hostScrolls)}）`);
  await page.evaluate(`__loom.term.closePane('browser:theme-fit-browser')`);
  await settle(shell.id, shellDir);
  await assertLastRow(shell.id, 'shell-split-closed');

  for (const [font, lineHeight] of [[12, 1], [13, 1], [14, 1], [16, 1], [13, 1.3], [15, 1], [14, 1.1]]) {
    await page.evaluate(async ({ font, lineHeight }) => {
      const { app, saveSettings } = await import('/js/state.js');
      app.settings.termFont = font; app.settings.termLineHeight = lineHeight; saveSettings();
    }, { font, lineHeight });
    await until(() => page.evaluate(`${paneRef(shell.id)}.term.options.fontSize===${font} && ${paneRef(shell.id)}.term.options.lineHeight===${lineHeight}`), '字号和行距应用');
    await settle(shell.id, shellDir);
    await assertLastRow(shell.id, `font-${font}-line-${lineHeight}`, font === 16 || lineHeight === 1.3);
  }
  await page.evaluate(`document.querySelector('#app').style.height='737.5px'`);
  await settle(shell.id, shellDir);
  await assertLastRow(shell.id, 'fractional-height', true);
  await page.evaluate(`document.querySelector('#app').style.height=''`);

  if (!GEOMETRY_ONLY) for (const theme of BUILTIN_THEMES) await selectScheme(theme);

  // The bottom input bar belongs to a managed Agent pane. It must take flex
  // space from xterm, not cover the TUI's own composer/status rows.
  const agent = await page.evaluate(`__loom.term.newAgent(${JSON.stringify(profile)})`);
  await paneReady(agent.id);
  const agentDir = path.join(base, 'agent');
  await until(() => fs.existsSync(path.join(agentDir, 'ready')), 'Agent 假 CLI 就绪');
  await settle(agent.id, agentDir);
  await page.evaluate(`${paneRef(agent.id)}.focus()`);
  check(await page.evaluate(`window.loom.command('agentComposer')`) === true, '打开终端下方的消息输入条');
  await until(() => page.evaluate(`!!${paneRef(agent.id)}.el.querySelector('.dq-composer')`), '消息输入条挂载');
  await settle(agent.id, agentDir);
  await assertLastRow(agent.id, 'agent-composer-open', true);
  await page.evaluate(`${paneRef(agent.id)}.el.querySelector('.dq-close').click()`);
  await settle(agent.id, agentDir);
  await assertLastRow(agent.id, 'agent-composer-closed', true);
  if (hc) {
    const theme = await page.evaluate(`${paneRef(agent.id)}.term.options.theme`);
    const first = queries(agentDir)[0];
    check(first.replies['10']?.value === oscColor(theme.foreground) && first.replies['11']?.value === oscColor(theme.background), '新 Agent 启动时已有页面配色');
    check(await page.evaluate('window.__oscWire.length === 0'), '内核已回答的颜色查询没有重发给页面，页面没有追加应答');
    const replies = fs.readFileSync(path.join(shellDir, 'replies.jsonl'), 'utf8').trim().split('\n');
    check(replies.length === 5 * queries(shellDir).length, '每条 OSC 查询只收到一个答复');
  }

  if (CODEX) {
    await page.evaluate(async () => {
      const { app, saveSettings } = await import('/js/state.js');
      app.settings.uiAppearance = 'dark'; app.settings.termThemeDark = 'argo-dark'; saveSettings();
    });
    const real = await page.evaluate('__loom.term.newTerminal()');
    await paneReady(real.id);
    await api(`/api/terminals/${real.id}/input`, { data: `${CODEX} --sandbox read-only\r` });
    const realLines = () => page.evaluate(`(()=>{const b=${paneRef(real.id)}.term.buffer.active;return Array.from({length:b.length},(_,i)=>b.getLine(i)?.translateToString(true)||'')})()`);
    await until(async () => (await realLines()).some((l) => /Ask Codex|Sign in|GPT-|Context|welcome/i.test(l)), '真实 Codex 首屏', 20000);
    await sleep(800);
    fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-codex-initial.json`), JSON.stringify({ lines: await realLines(), geometry: await page.evaluate(`(()=>{const p=${paneRef(real.id)},t=p.term;return {cols:t.cols,rows:t.rows,cell:t._core._renderService.dimensions.css.cell,webgl:p.webgl,host:p.host.getBoundingClientRect().toJSON(),statusbar:document.querySelector('#statusbar').getBoundingClientRect().toJSON()}})()`) }, null, 2));
    await shot('codex-dark');
    await page.setViewportSize({ width: 1101, height: 737 });
    await settle(real.id, null);
    await shot('codex-dark-1101x737-100ms');
    await sleep(500);
    await shot('codex-dark-1101x737-600ms');
    await sleep(1200);
    await shot('codex-dark-1101x737-1800ms');
    fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-codex-resized.json`), JSON.stringify({ lines: await realLines(), geometry: await page.evaluate(`(()=>{const p=${paneRef(real.id)},t=p.term;return {cols:t.cols,rows:t.rows,cell:t._core._renderService.dimensions.css.cell,webgl:p.webgl,host:p.host.getBoundingClientRect().toJSON(),statusbar:document.querySelector('#statusbar').getBoundingClientRect().toJSON()}})()`) }, null, 2));
  }
  check(pageErrors.length === 0, `页面无 JavaScript 异常（${pageErrors.length}）`);
} catch (e) {
  failed = e;
  console.error(e.stack || e);
  try { await page?.screenshot({ path: path.join(SHOTS, `${engine}-dpr${DPR}-failure.png`) }); } catch {}
  try { console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').split('\n').slice(-30).join('\n')); } catch {}
} finally {
  let wire = [];
  try { wire = await page?.evaluate('window.__oscWire || []') || []; } catch {}
  fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-osc-wire.json`), JSON.stringify(wire, null, 2));
  fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-edge-metrics.json`), JSON.stringify({ measureOnly: MEASURE_ONLY, metrics: edgeMetrics }, null, 2));
  try { await browser?.close(); } catch {}
  const leftover = await stopOwned(recordOwned(env), env);
  if (leftover.length) failed ||= Error(`测试进程未清理：${leftover.join(',')}`);
  fs.writeFileSync(path.join(SHOTS, `${engine}-dpr${DPR}-result.json`), JSON.stringify({ engine, dpr: DPR, checks, error: failed?.stack || null, leftover, artifacts: base }, null, 2));
  if (!KEEP && !failed) fs.rmSync(base, { recursive: true, force: true });
  else console.log('测试目录：' + base);
}
if (failed) process.exit(1);
console.log(`E2E（terminal-theme-fit，${engine}，DPR ${DPR}）通过`);
