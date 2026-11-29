#!/usr/bin/env node
// Real WebKit check of the exact scripts packaged for WKWebView. No Argo or
// user browser is touched: a private headless WPE loads local fixture pages.
//   source /tmp/mac_perf-wk/wk-env.sh
//   node mac/Tests/BrowserDarkWebKit/run.mjs --out /tmp/argo-browser-dark
// ARGO_DARK_SKIP_INJECT=1 is the mutation harness: the same assertions go red.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const RES = path.resolve(DIR, '../../Resources/browser');
const argv = process.argv.slice(2);
const out = path.resolve(argv.includes('--out') ? argv[argv.indexOf('--out') + 1] : '/tmp/argo-browser-dark');
fs.mkdirSync(out, { recursive: true });
const pwPath = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
const pwModule = await import(pathToFileURL(pwPath).href);
const pw = pwModule.default || pwModule;
const engine = argv.includes('--engine') ? argv[argv.indexOf('--engine') + 1] : 'webkit';
assert.ok(['chromium', 'webkit'].includes(engine), '--engine requires chromium or webkit');
const source = ['darkreader.js', 'darkreader-detector.js', 'loom-dark.js'].map((name) => fs.readFileSync(path.join(RES, name), 'utf8')).join('\n;\n');
const report = { out, checks: [], facts: {}, errors: [] };
const check = (name, fn) => { fn(); report.checks.push(name); };
const rgb = (value) => {
  const m = String(value).match(/rgba?\(\s*([\d.]+)[, ]+\s*([\d.]+)[, ]+\s*([\d.]+)/);
  return m ? m.slice(1, 4).map(Number) : null;
};
const lightness = (value) => {
  const c = rgb(value);
  assert.ok(c, `not an RGB color: ${value}`);
  return (Math.max(...c) + Math.min(...c)) / 510;
};

const imageSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="320" height="180" viewBox="0 0 320 180"><defs><linearGradient id="sky" x2="0" y2="1"><stop stop-color="#69b7ff"/><stop offset="1" stop-color="#e8f5ff"/></linearGradient></defs><rect width="320" height="180" fill="url(#sky)"/><circle cx="250" cy="42" r="22" fill="#ffd43b"/><path d="M0 180 85 65l55 65 45-48 75 98z" fill="#4263eb"/><path d="M55 180l85-92 80 92z" fill="#2f9e44"/><path d="m85 65 20 25-21-4-14 7z" fill="#fff"/></svg>`;
const imageURL = 'data:image/svg+xml,' + encodeURIComponent(imageSVG);
const fixtures = {
  '/table': `<!doctype html><html><head><meta charset="utf-8"><style>
    body{margin:0;padding:28px;background:#fff;color:#17202a;font:14px -apple-system,sans-serif}h1{margin-top:0}table{border-collapse:collapse;width:100%;background:white}th,td{border:1px solid #ccd1d8;padding:10px;text-align:left}th{background:#f1f3f5}tr:nth-child(even){background:#fafbfc}pre{background:#f6f8fa;color:#24292f;padding:14px;border-radius:6px}form{display:flex;gap:12px;margin-top:18px}input,select,textarea{background:#fff;color:#17202a;border:1px solid #9aa4af;padding:9px}button{background:#1971c2;color:white;border:0;padding:9px 18px}
    </style></head><body><h1>Coral 数据地图 · 数据表</h1><table><thead><tr><th>数据集</th><th>负责人</th><th>行数</th><th>状态</th></tr></thead><tbody><tr><td>ad_impression</td><td>数据平台</td><td>12,840,192</td><td>已就绪</td></tr><tr><td>ad_click</td><td>广告工程</td><td>839,110</td><td>更新中</td></tr><tr><td>conversion</td><td>增长分析</td><td>90,281</td><td>已就绪</td></tr></tbody></table><pre><code>SELECT dataset, COUNT(*) FROM coral_events GROUP BY dataset;</code></pre><form><label>名称 <input value="Coral 查询"></label><label>环境 <select><option>生产</option><option>测试</option></select></label><label>备注 <textarea>暗色下仍需可读</textarea></label><button type="button">查询</button></form></body></html>`,
  '/media': `<!doctype html><html><head><meta charset="utf-8"><style>body{margin:0;padding:24px;background:white;color:#222;font:14px sans-serif}.row{display:flex;gap:20px;align-items:flex-start}figure{margin:0}figcaption{margin:6px 0}canvas,svg,img{width:320px;height:180px;border:1px solid #999}</style></head><body><h1>媒体与图表</h1><div class="row"><figure><img id="photo" src="${imageURL}"><figcaption>原始图片</figcaption></figure><figure><canvas id="chart" width="320" height="180"></canvas><figcaption>Canvas 图表</figcaption></figure><figure><svg id="svgchart" width="320" height="180" viewBox="0 0 320 180"><rect width="320" height="180" fill="#ffffff"/><path d="M35 20V150H305" fill="none" stroke="#495057" stroke-width="2"/><rect class="bar" x="60" y="75" width="48" height="75" fill="#e03131"/><rect class="bar" x="135" y="40" width="48" height="110" fill="#1971c2"/><rect class="bar" x="210" y="95" width="48" height="55" fill="#2f9e44"/><text x="60" y="28" fill="#212529" font-size="16">SVG 图表</text></svg><figcaption>SVG 图表</figcaption></figure></div><script>
    const c=document.querySelector('#chart'),x=c.getContext('2d');x.fillStyle='#fff';x.fillRect(0,0,320,180);x.strokeStyle='#495057';x.lineWidth=2;x.beginPath();x.moveTo(35,20);x.lineTo(35,150);x.lineTo(305,150);x.stroke();for(const [a,b,col] of [[60,75,'#e03131'],[135,40,'#1971c2'],[210,95,'#2f9e44']]){x.fillStyle=col;x.fillRect(a,b,48,150-b)}x.fillStyle='#212529';x.font='16px sans-serif';x.fillText('Canvas 图表',55,28);
    </script></body></html>`,
  '/native-css': `<!doctype html><html><head><meta charset="utf-8"><style>html,body{margin:0;min-height:100%;background:#101418;color:#e6edf3;font:15px sans-serif}body{padding:30px}section{background:#171c22;border:1px solid #30363d;padding:20px}</style></head><body><h1>无 meta 的原生暗色</h1><section><p>由官方检测器采样背景与文字颜色。</p></section></body></html>`,
  '/native': `<!doctype html><html><head><meta charset="utf-8"><meta name="color-scheme" content="dark"><style>html{color-scheme:dark}body{margin:0;padding:30px;background:#101418;color:#e6edf3;font:15px sans-serif}section{background:#171c22;border:1px solid #30363d;padding:20px}input{background:#0d1117;color:#e6edf3;border:1px solid #57606a;padding:9px}</style></head><body><h1>网站自己的暗色主题</h1><section><p>Dark Reader 检测后不应再处理这个页面。</p><input value="原生暗色输入框"></section></body></html>`,
};

const server = http.createServer((req, res) => {
  const body = fixtures[new URL(req.url, 'http://localhost').pathname];
  if (!body) { res.writeHead(404); res.end('not found'); return; }
  res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' });
  res.end(body);
});
await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
const base = `http://127.0.0.1:${server.address().port}`;
let browser;
const contexts = [];
const config = { mode: 'force', exceptions: [] };

async function makePage(route, { inject = true, seed = config } = {}) {
  const context = await browser.newContext({ viewport: { width: 1120, height: 760 }, deviceScaleFactor: 1 });
  contexts.push(context);
  if (inject && !process.env.ARGO_DARK_SKIP_INJECT) await context.addInitScript(`globalThis.__argoDarkConfig=${JSON.stringify(seed)};\n${source}`);
  const page = await context.newPage();
  page.on('pageerror', (e) => report.errors.push(`${route}: ${e.message}`));
  await page.goto(base + route, { waitUntil: 'load' });
  await page.evaluate(() => document.fonts.ready);
  if (inject) {
    await page.evaluate(() => { if (!globalThis.__argoDarkMode) throw new Error('Dark Reader injection did not run'); });
    await page.waitForFunction(() => globalThis.__argoDarkMode.state().nativeDark !== null, null, { timeout: 15000 });
  }
  return page;
}
const shot = (page, name) => page.screenshot({ path: path.join(out, name), fullPage: true });
const elementShot = (page, selector, name) => page.locator(selector).screenshot({ path: path.join(out, name) });
const mediaFacts = (page) => page.evaluate(() => ({
  canvas: document.querySelector('#chart').toDataURL(),
  canvasFilter: getComputedStyle(document.querySelector('#chart')).filter,
  image: document.querySelector('#photo').src,
  imageFilter: getComputedStyle(document.querySelector('#photo')).filter,
  svgFilter: getComputedStyle(document.querySelector('#svgchart')).filter,
  svgBars: [...document.querySelectorAll('#svgchart .bar')].map((el) => ({ attribute: el.getAttribute('fill'), computed: getComputedStyle(el).fill, filter: getComputedStyle(el).filter })),
}));

try {
  browser = await pw[engine].launch({ headless: true, timeout: 60000,
    ...(engine === 'chromium' ? { executablePath: process.env.LOOM_CHROME, args: ['--no-sandbox', '--disable-gpu'] } : {}) });
  report.browser = browser.version();

  const tableBefore = await makePage('/table', { inject: false });
  await shot(tableBefore, 'table-before.png');
  const table = await makePage('/table');
  report.facts.table = await pageFacts(table);
  check('white table page becomes dark', () => assert.ok(lightness(report.facts.table.body) < 0.35, report.facts.table.body));
  check('body text, inputs and code stay readable', () => {
    assert.ok(lightness(report.facts.table.text) > 0.65, report.facts.table.text);
    assert.ok(lightness(report.facts.table.inputBackground) < 0.35, report.facts.table.inputBackground);
    assert.ok(lightness(report.facts.table.inputText) > 0.65, report.facts.table.inputText);
    assert.ok(lightness(report.facts.table.codeBackground) < 0.35, report.facts.table.codeBackground);
    assert.ok(lightness(report.facts.table.codeText) > 0.65, report.facts.table.codeText);
  });
  await shot(table, 'table-after.png');
  await table.evaluate(() => { window.__darkToggleSentinel = 'same-document'; });
  await table.evaluate(() => globalThis.__argoDarkMode.set({ mode: 'force', exceptions: [location.hostname] }));
  await table.waitForFunction(() => !globalThis.__argoDarkMode.state().enabled);
  const toggleSentinel = await table.evaluate(() => window.__darkToggleSentinel);
  check('site exception applies without navigation', () => assert.equal(toggleSentinel, 'same-document'));
  const exceptionBackground = await table.evaluate(() => getComputedStyle(document.body).backgroundColor);
  check('site exception restores the original white page', () => assert.ok(lightness(exceptionBackground) > 0.9));
  await shot(table, 'table-exception.png');
  await table.evaluate(() => globalThis.__argoDarkMode.set({ mode: 'force', exceptions: [] }));
  await table.waitForFunction(() => globalThis.__argoDarkMode.state().enabled && globalThis.__argoDarkMode.state().nativeDark === false);
  await table.evaluate(() => globalThis.__argoDarkMode.set({ mode: 'site', exceptions: [] }));
  await table.waitForFunction(() => !globalThis.__argoDarkMode.state().enabled);
  const followBackground = await table.evaluate(() => getComputedStyle(document.body).backgroundColor);
  check('global follow-site switch is also live', () => assert.ok(lightness(followBackground) > 0.9));

  const mediaBefore = await makePage('/media', { inject: false });
  const mediaBaseline = await mediaFacts(mediaBefore);
  await shot(mediaBefore, 'media-before.png');
  await elementShot(mediaBefore, '#photo', 'image-before.png');
  await elementShot(mediaBefore, '#chart', 'canvas-before.png');
  await elementShot(mediaBefore, '#svgchart', 'svg-before.png');
  const media = await makePage('/media');
  const mediaAfter = await mediaFacts(media);
  report.facts.media = { before: mediaBaseline, after: mediaAfter };
  check('canvas bitmap and all media filters are unchanged', () => {
    assert.equal(mediaAfter.canvas, mediaBaseline.canvas);
    for (const key of ['canvasFilter', 'imageFilter', 'svgFilter']) assert.equal(mediaAfter[key], mediaBaseline[key], key);
  });
  check('image source and SVG chart colors are unchanged', () => {
    assert.equal(mediaAfter.image, mediaBaseline.image);
    assert.deepEqual(mediaAfter.svgBars, mediaBaseline.svgBars);
  });
  await shot(media, 'media-after.png');
  await elementShot(media, '#photo', 'image-after.png');
  await elementShot(media, '#chart', 'canvas-after.png');
  await elementShot(media, '#svgchart', 'svg-after.png');

  const nativeBefore = await makePage('/native', { inject: false });
  await shot(nativeBefore, 'native-before.png');
  const nativePage = await makePage('/native');
  const nativeState = await nativePage.evaluate(() => ({ state: globalThis.__argoDarkMode.state(), body: getComputedStyle(document.body).backgroundColor, darkReaderNodes: document.querySelectorAll('.darkreader').length }));
  report.facts.native = nativeState;
  check('Dark Reader official detector preserves a native dark page', () => {
    assert.equal(nativeState.state.nativeDark, true);
    assert.equal(nativeState.state.enabled, false);
    assert.equal(nativeState.darkReaderNodes, 0);
    assert.equal(nativeState.body, 'rgb(16, 20, 24)');
  });
  await shot(nativePage, 'native-after.png');
  const nativeCSS = await makePage('/native-css');
  const nativeCSSState = await nativeCSS.evaluate(() => ({ state: globalThis.__argoDarkMode.state(), darkReaderNodes: document.querySelectorAll('.darkreader').length }));
  report.facts.nativeCSS = nativeCSSState;
  report.facts.nativeCSSDebug = await nativeCSS.evaluate(async (detectorText) => {
    DarkReader.disable();
    (0, eval)(detectorText);
    const detector = globalThis.DarkReaderDetector;
    const detected = await new Promise((resolve) => detector.runDarkThemeDetector(resolve, []));
    const style = (el) => ({ background: getComputedStyle(el).backgroundColor, color: getComputedStyle(el).color, scheme: getComputedStyle(el).colorScheme });
    const points = [];
    for (const [x, y] of [[140, 126], [420, 126], [140, 379], [420, 379]]) {
      const el = document.elementFromPoint(x, y);
      points.push({ x, y, tag: el?.tagName, ...(el ? style(el) : {}) });
    }
    return { detected, root: style(document.documentElement), body: style(document.body), points };
  }, fs.readFileSync(path.join(RES, 'darkreader-detector.js'), 'utf8'));
  check('official color sampling also preserves dark CSS without meta', () => {
    assert.equal(nativeCSSState.state.nativeDark, true);
    assert.equal(nativeCSSState.state.enabled, false);
    assert.equal(nativeCSSState.darkReaderNodes, 0);
    assert.equal(report.facts.nativeCSSDebug.detected, true);
  });
  check('no injected JavaScript errors', () => assert.deepEqual(report.errors, []));
  report.ok = true;
} catch (error) {
  report.ok = false;
  report.failure = error.stack || String(error);
  process.exitCode = 1;
} finally {
  fs.writeFileSync(path.join(out, 'report.json'), JSON.stringify(report, null, 2) + '\n');
  for (const context of contexts) await context.close().catch(() => {});
  if (browser) await browser.close().catch(() => {});
  server.closeAllConnections();
  await new Promise((resolve) => server.close(resolve));
}

async function pageFacts(page) {
  return page.evaluate(() => ({
    body: getComputedStyle(document.body).backgroundColor,
    text: getComputedStyle(document.body).color,
    inputBackground: getComputedStyle(document.querySelector('input')).backgroundColor,
    inputText: getComputedStyle(document.querySelector('input')).color,
    codeBackground: getComputedStyle(document.querySelector('pre')).backgroundColor,
    codeText: getComputedStyle(document.querySelector('pre')).color,
    state: globalThis.__argoDarkMode.state(),
  }));
}

console.log(`${report.ok ? 'PASS' : 'FAIL'} BrowserDarkWebKit: ${report.checks.length} checks, ${out}/report.json`);
if (report.failure) console.error(report.failure);
