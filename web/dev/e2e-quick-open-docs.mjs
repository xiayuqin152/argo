#!/usr/bin/env node
// quick_open_docs: ⌘P Quick Open + documents in Argo's own preview tab.
// Real private loomd + ptyd + Playwright Chromium and/or WebKit:
//   - ⌘P (Ctrl+P on Linux) opens the picker; fuzzy name/path match, recent
//     files first, path:line opens the source at that line;
//   - a terminal path click opens Markdown in an Argo file tab (the menu's
//     first action), never requests /api/vscode/url; VS Code stays a menu item;
//   - the Markdown preview renders frontmatter, headings, tables, highlighted
//     fenced code and relative images; relative links open another document in
//     Argo; a script in the document does not run;
//   - an HTML preview in a file tab is a sandboxed frame: its scripts do not
//     run and it cannot reach the page or the API;
//   - a file rewritten on disk refreshes the open preview by itself.
//
//   node web/dev/e2e-quick-open-docs.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots DIR] [--keep]
// WebKit: source /tmp/mac_perf-wk/wk-env.sh and set LOOM_PLAYWRIGHT (see e2e-sidebar-tabs.mjs).
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import zlib from 'node:zlib';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { opt, flag, runMarker, trackTestEnv, recordOwned, stopOwned, loomdBinary, shotsDir, chromePath } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const SHOTS = shotsDir(argv, '/tmp/argo-verify-1110/quick-open-docs');
const KEEP = flag(argv, '--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}
const launch = (pw, engine) => (engine === 'webkit'
  ? pw.webkit.launch({ headless: true, timeout: 60000 })
  : pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] }));

const IMG_W = 160, IMG_H = 80;
// A small solid-colour PNG for the relative-image check (no image library in
// the suite): 8-bit RGBA, one filter byte per row, zlib IDAT and real CRCs.
function png(w, h, [r, g, b]) {
  const crcTable = Array.from({ length: 256 }, (_, n) => {
    let c = n;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    return c >>> 0;
  });
  const crc = (buf) => {
    let c = 0xffffffff;
    for (const byte of buf) c = crcTable[(c ^ byte) & 0xff] ^ (c >>> 8);
    return (c ^ 0xffffffff) >>> 0;
  };
  const chunk = (type, data) => {
    const len = Buffer.alloc(4); len.writeUInt32BE(data.length);
    const td = Buffer.concat([Buffer.from(type, 'latin1'), data]);
    const sum = Buffer.alloc(4); sum.writeUInt32BE(crc(td));
    return Buffer.concat([len, td, sum]);
  };
  const stride = w * 4 + 1;
  const raw = Buffer.alloc(stride * h);
  for (let y = 0; y < h; y++) {
    const at = y * stride;
    raw[at] = 0;
    for (let x = 0; x < w; x++) raw.set([r, g, b, 255], at + 1 + x * 4);
  }
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(w, 0); ihdr.writeUInt32BE(h, 4); ihdr[8] = 8; ihdr[9] = 6;
  return Buffer.concat([Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]), chunk('IHDR', ihdr), chunk('IDAT', zlib.deflateSync(raw)), chunk('IEND', Buffer.alloc(0))]);
}
const GUIDE = `---
title: 快速打开与文档预览
tags:
  - argo
  - docs
---
# 指南

段落里有 [接口文档](api.md)、[锚点](#指南) 和 [外部链接](https://example.com/x)。

![logo](images/logo.png)

| 项 | 值 |
| --- | --- |
| 语言 | Go |
| 状态 | 好 |

\`\`\`go
package main

func main() {
\tprintln("hi") // 注释
}
\`\`\`

<script>window.__pwned = (window.__pwned || 0) + 1</script>

<svg onload="window.__pwned = 1"></svg>
`;

async function runEngine(pw, engine) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), `loom-quick-open-${engine}-`));
  const env = { ...process.env, PATH: safePath(), ...runMarker(), HOME: root + '/home', XDG_CONFIG_HOME: root + '/config', XDG_STATE_HOME: root + '/state',
    XDG_CACHE_HOME: root + '/cache', XDG_RUNTIME_DIR: root + '/runtime', XDG_DATA_HOME: root + '/data', SHELL: '/bin/bash', LANG: 'C.UTF-8' };
  for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$|http_proxy$|https_proxy$|all_proxy$)/.test(k)) delete env[k];
  for (const p of ['home', 'config', 'state', 'cache', 'runtime', 'data', 'project/docs/images', 'project/src/agent']) fs.mkdirSync(path.join(root, p), { recursive: true });
  trackTestEnv(env);
  const project = path.join(root, 'project');
  fs.writeFileSync(path.join(project, 'docs/guide.md'), GUIDE);
  fs.writeFileSync(path.join(project, 'docs/api.md'), '# 接口文档\n\n接口文档内容。\n');
  fs.writeFileSync(path.join(project, 'docs/images/logo.png'), png(IMG_W, IMG_H, [0x39, 0x87, 0xe5]));
  fs.writeFileSync(path.join(project, 'src/agent/answer.js'), '// answer\nexport const answer = 42;\n');
  fs.writeFileSync(path.join(project, 'src/app.js'), Array.from({ length: 20 }, (_, i) => `// line ${i + 1}`).join('\n') + '\n');
  fs.writeFileSync(path.join(project, 'evil.html'), '<!doctype html><p id="x">evil</p><script>parent.__pwned = (parent.__pwned || 0) + 1; try { parent.fetch("/api/svg-probe") } catch {}</script>\n');

  // A generated report may put its entire body, including images, on one line.
  fs.writeFileSync(path.join(project, 'docs/report.css'), 'footer {color: #13579b}');
  const logo = fs.readFileSync(path.join(project, 'docs/images/logo.png')).toString('base64');
  fs.writeFileSync(path.join(project, 'report.html'),
    '<!doctype html>\n<style>body { margin: 0 }</STYLE><link rel="stylesheet" href="docs/report.css">' +
    '<main><h1>Run history</h1><!--' + 'x'.repeat(1 << 20) + '-->' +
    `<img src="data:image/png;base64,${logo}"><img src="docs/images/logo.png"><footer>All done</footer></main>`);
  const port = await freePort();
  const bin = loomdBinary(argv, root);
  const log = fs.openSync(path.join(root, 'server.log'), 'w');
  const serve = spawn(bin, ['serve', '--local', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  let browser, page;
  const errors = [], requests = [];
  const ok = (cond, msg) => { if (!cond) throw Error(`[${engine}] ${msg}`); console.log(`  ✓ [${engine}] ${msg}`); };
  const until = async (fn, msg, timeout = 20000) => {
    const end = Date.now() + timeout;
    while (Date.now() < end) { try { const v = await fn(); if (v) return v; } catch { /* retry */ } await sleep(60); }
    throw Error(`[${engine}] Timed out: ${msg}`);
  };
  try {
    const token = await until(async () => { try { return fs.readFileSync(path.join(root, 'state/loom/token'), 'utf8').trim(); } catch { return false; } }, 'private token');
    const base = `http://127.0.0.1:${port}`;
    const api = async (p, body, method = 'POST') => {
      const r = await fetch(base + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
      if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${await r.text()}`);
      return r.json();
    };
    await until(async () => { try { return (await fetch(base + '/api/health', { headers: { Authorization: 'Bearer ' + token } })).ok; } catch { return false; } }, 'argo ready');
    const ws = await createProjectFixture(api, 'quick-open-docs', [project]);
    const ctx = 'root:' + project;
    const term = await api('/api/terminals', { ws: ws.id, cwd: path.join(project, 'docs'), context: ctx, command: ['/bin/bash', '--norc', '--noprofile'], cols: 100, rows: 30, title: 'docs' });

    browser = await launch(pw, engine);
    page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.on('pageerror', (e) => errors.push(e.message));
    page.on('request', (r) => requests.push(r.url()));
    await page.goto(base + '/?t=' + token);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 30000 });
    await page.evaluate(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
    await until(() => page.evaluate(`!!document.querySelector('#files .files-row')`), 'workspace files');
    await until(() => page.evaluate(`!!__loom.term.paneOf(${JSON.stringify(term.id)})`), 'terminal pane');
    await page.evaluate(`__loom.term.focusTerminal(${JSON.stringify(term.id)})`);
    await page.screenshot({ path: path.join(SHOTS, `${engine}-00-workspace.png`) });

    // ---- Quick Open: fuzzy match, recent files, path:line ----
    await page.evaluate(() => document.activeElement?.blur());
    await page.keyboard.press('Control+p');
    await until(() => page.evaluate(`!!document.querySelector('.quick-open-dialog .qo-search input')`), 'quick open dialog');
    await page.keyboard.type('answer');
    await until(() => page.evaluate(`document.querySelector('.qo-row[aria-selected="true"] .qo-name')?.textContent === 'answer.js'`), 'fuzzy filename match');
    await page.screenshot({ path: path.join(SHOTS, `${engine}-01-quick-open.png`) });
    await page.keyboard.press('Enter');
    await until(() => page.evaluate(`!!document.querySelector('.file-view-pane .file-line')`), 'Quick Open opens a file tab');
    ok(await page.evaluate(`document.querySelectorAll('.file-view-pane').length === 1 && !document.querySelector('#code iframe')`), 'the file opened as an Argo tab, not in VS Code');

    // Recent files first on the next open.
    await page.evaluate(() => document.activeElement?.blur());
    await page.keyboard.press('Control+p');
    await until(() => page.evaluate(`document.querySelector('.qo-row .qo-badge')?.textContent === '最近'`), 'recent file badge');
    ok(await page.evaluate(`document.querySelector('.qo-row .qo-name').textContent === 'answer.js'`), 'recently opened file ranks first with an empty query');
    await page.keyboard.press('Escape');
    await until(() => page.evaluate(`!document.querySelector('.quick-open-dialog')`), 'quick open closes on Escape');

    // path:line jumps to the line in the source view.
    await page.evaluate(() => document.activeElement?.blur());
    await page.keyboard.press('Control+p');
    await until(() => page.evaluate(`!!document.querySelector('.quick-open-dialog')`), 'quick open again');
    await page.keyboard.type('app.js:12');
    await until(() => page.evaluate(`document.querySelector('.qo-foot .qo-count')?.textContent.includes('第 12 行')`), 'path:line footer');
    await page.keyboard.press('Enter');
    await until(() => page.evaluate(`!!document.querySelector('.file-view-pane .file-line.selected[data-line="12"]')`), 'path:line selects line 12');
    ok(true, 'path:line opens the source at that line');

    // ---- Terminal path click: Markdown opens in Argo, VS Code only in the menu ----
    const guidePath = path.join(project, 'docs/guide.md');
    await page.evaluate(`window.pane = __loom.term.paneOf(${JSON.stringify(term.id)}); pane.focus()`);
    await page.evaluate((p) => new Promise((r) => pane.term.write('\r\n' + p + '\r\n', r)), guidePath);
    const link = await until(() => page.evaluate(`(async () => {
      for (let y = 1; y <= pane.term.buffer.active.length; y++) {
        const hit = (await pane.linksOf(y)).find((l) => l.text === ${JSON.stringify(guidePath)});
        if (hit) { window.__guideLink = hit; return true; }
      }
      return false;
    })()`), 'terminal path link');
    void link;
    const menu = await page.evaluate(`(() => { const l = window.__guideLink; l.activate(new MouseEvent('click', { clientX: 200, clientY: 200, bubbles: true })); return [...document.querySelectorAll('[role=menu] [role=menuitem]')].map((x) => x.textContent.trim()); })()`);
    ok(menu[0] === '在 Argo 标签页打开', 'the file menu\'s first action is the Argo tab: ' + menu.join('|'));
    ok(menu.findIndex((x) => x.includes('VS Code')) !== 0, 'VS Code, when available, is never the menu default');
    await page.keyboard.press('Escape');
    await until(() => page.evaluate(`!document.querySelector('[role=menu]')`), 'file menu closed');
    await page.evaluate(`window.__guideLink.activate(new MouseEvent('click', { clientX: 200, clientY: 200, ctrlKey: true, metaKey: true, bubbles: true }))`);
    await until(() => page.evaluate(`[...document.querySelectorAll('.file-view-pane')].some((p) => p.querySelector('.file-source-input') && p.querySelector('.file-location').textContent.endsWith('docs/guide.md'))`), 'Markdown opens in an Argo source tab');
    await page.evaluate(`(() => { const p = [...document.querySelectorAll('.file-view-pane')].find((p) => p.querySelector('.file-location').textContent.endsWith('docs/guide.md')); [...p.querySelectorAll('.file-actions button')].find((b) => b.textContent === '预览 Markdown').click(); })()`);
    ok(!requests.some((u) => u.includes('/api/vscode/url')), 'no /api/vscode/url request when opening a document');
    ok(await page.evaluate(`!document.querySelector('#code iframe')`), 'VS Code was not booted for the document');

    // ---- Markdown preview: frontmatter, table, code, images, links, security ----
    const preview = await until(() => page.evaluate(`(() => {
      const pane = [...document.querySelectorAll('.file-view-pane')].find((p) => p.querySelector('.file-markdown'));
      if (!pane) return false;
      const md = pane.querySelector('.file-markdown');
      const img = md.querySelector('img.fmd-img');
      if (!img || !img.naturalWidth) return false; // wait for /api/image
      return {
        frontmatter: md.querySelector('.fmd-frontmatter summary')?.textContent || '',
        headings: [...md.querySelectorAll('.fmd-h')].map((x) => x.id),
        table: [...md.querySelectorAll('.fmd-table td')].map((x) => x.textContent),
        codeKw: md.querySelector('.fmd-code .hl-kw')?.textContent || '',
        images: [...md.querySelectorAll('img.fmd-img')].map((x) => ({ src: x.getAttribute('src'), w: x.naturalWidth })),
        links: [...md.querySelectorAll('a')].map((x) => x.textContent),
        color: getComputedStyle(md).color,
        scripts: md.querySelectorAll('script, iframe').length,
        svgAsText: md.textContent.includes('<svg onload'),
      };
    })()`), 'markdown preview rendered');
    ok(preview.frontmatter.startsWith('frontmatter'), 'frontmatter is kept as a metadata block: ' + preview.frontmatter);
    ok(preview.headings.includes('指南'), 'heading anchor id exists: ' + preview.headings.join(','));
    ok(preview.table.join('|') === '语言|Go|状态|好', 'table rendered: ' + preview.table.join('|'));
    ok(preview.codeKw === 'package' || preview.codeKw === 'func', 'fenced Go code is highlighted: ' + preview.codeKw);
    ok(preview.images.length === 1 && preview.images[0].w === IMG_W && preview.images[0].src.includes('/api/image'), 'relative image loaded through /api/image');
    ok(preview.links.includes('接口文档'), 'relative document link rendered');
    ok(preview.color === 'rgb(250, 250, 250)', 'preview follows the dark theme text token: ' + preview.color);
    ok(preview.scripts === 0 && preview.svgAsText, 'Markdown HTML/SVG stayed text, no script/iframe node');
    ok(await page.evaluate('window.__pwned === undefined'), 'a script/SVG inside Markdown did not run');
    await page.screenshot({ path: path.join(SHOTS, `${engine}-02-markdown-preview.png`) });

    // 查看源文 / 预览 Markdown: the source/render switch of the document tab.
    const guidePane = `[...document.querySelectorAll('.file-view-pane')].find((p) => p.querySelector('.file-location').textContent.endsWith('docs/guide.md'))`;
    await page.evaluate(`(() => { const p = ${guidePane}; [...p.querySelectorAll('.file-actions button')].find((b) => b.textContent === '查看源文').click(); })()`);
    await until(() => page.evaluate(`(() => { const p = ${guidePane}; return !!p.querySelector('.file-source-input') && !p.querySelector('.file-markdown'); })()`), '查看源文 shows the Markdown source');
    ok(true, 'source/preview toggle shows the Markdown source');
    await page.evaluate(`(() => { const p = ${guidePane}; [...p.querySelectorAll('.file-actions button')].find((b) => b.textContent === '预览 Markdown').click(); })()`);
    await until(() => page.evaluate(`!!${guidePane}?.querySelector('.file-markdown')`), '预览 Markdown restores the render');
    ok(true, 'source/preview toggle returns to the rendered document');

    // #anchor stays in the same document; a relative link opens another one.
    const panesBefore = await page.evaluate(`document.querySelectorAll('.file-view-pane').length`);
    await page.evaluate(`(() => { const a = [...document.querySelectorAll('.file-markdown a')].find((x) => x.textContent === '锚点'); a.click(); })()`);
    await sleep(200);
    ok(await page.evaluate(`document.querySelectorAll('.file-view-pane').length`) === panesBefore, '#anchor link scrolls the same document, no new tab');
    await page.evaluate(`(() => { const a = [...document.querySelectorAll('.file-markdown a')].find((x) => x.textContent === '接口文档'); a.click(); })()`);
    await until(() => page.evaluate(`[...document.querySelectorAll('.file-view-pane .file-source-input')].some((input) => input.value.includes('接口文档内容'))`), 'relative link opens the linked document');
    ok(true, 'relative link opens api.md in an Argo tab');

    // ---- HTML preview: sandboxed, no scripts ----
    await page.evaluate(() => document.activeElement?.blur());
    await page.keyboard.press('Control+p');
    await until(() => page.evaluate(`!!document.querySelector('.quick-open-dialog')`), 'quick open for html');
    await page.keyboard.type('evil.html');
    await page.keyboard.press('Enter');
    const previewFrame = page.locator('.file-view-pane:visible iframe.file-html');
    const htmlFrame = page.frameLocator('.file-view-pane:visible iframe.file-html');
    await htmlFrame.locator('#x').waitFor({ state: 'visible' });
    ok(await previewFrame.getAttribute('sandbox') === '', 'HTML preview keeps sandbox=""');
    ok(await htmlFrame.locator('#x').evaluate(() => window.origin) === 'null', 'HTML preview runs in an opaque sandbox');
    ok(await htmlFrame.locator('#x').innerText() === 'evil', 'sandboxed HTML actually paints in the file tab');
    await sleep(400);
    ok(await page.evaluate('window.__pwned === undefined'), 'HTML preview did not run its script');
    ok(!requests.some((u) => u.includes('/api/svg-probe')), 'HTML preview made no API request');

    await page.evaluate(() => document.activeElement?.blur());
    await page.keyboard.press('Control+p');
    await until(() => page.evaluate(`!!document.querySelector('.quick-open-dialog')`), 'quick open a long HTML report');
    await page.keyboard.type('report.html');
    await page.keyboard.press('Enter');
    await htmlFrame.locator('footer').waitFor({ state: 'visible' });
    ok(await htmlFrame.locator('footer').innerText() === 'All done', 'long final line renders to its end');
    await until(() => htmlFrame.locator('img').evaluateAll(list =>
      list.length === 2 && list.every(img => img.complete && img.naturalWidth === 160)), 'decoded embedded and relative report images');
    ok(await htmlFrame.locator('footer').evaluate(el => getComputedStyle(el).color) === 'rgb(19, 87, 155)', 'relative stylesheet applies');
    const report = page.locator('.file-view-pane:visible');
    await report.getByText('查看源文', { exact: true }).click();
    await report.locator('.file-code').waitFor({ state: 'visible' });
    ok((await report.locator('.file-status').innerText()).includes('开头部分'), 'large source stays bounded');
    await report.getByText('预览 HTML', { exact: true }).click();
    await htmlFrame.locator('footer').waitFor({ state: 'visible' });
    ok(!(await report.locator('.file-status').innerText()).includes('开头部分'), 'toggling back restores the complete report');

    // ---- A file changed on disk refreshes the open preview ----
    await page.evaluate(() => document.activeElement?.blur());
    await page.keyboard.press('Control+p');
    await until(() => page.evaluate(`!!document.querySelector('.quick-open-dialog')`), 'quick open for refresh');
    await page.keyboard.type('guide.md');
    await page.keyboard.press('Enter');
    await until(() => page.evaluate(`[...document.querySelectorAll('.file-view-pane')].some((p) => p.querySelector('.file-markdown') && p.querySelector('.file-location').textContent.endsWith('docs/guide.md'))`), 'guide.md tab active');
    fs.appendFileSync(guidePath, '\n\n更新于 E2E 的段落。\n');
    const visibleMarkdown = `[...document.querySelectorAll('.file-view-pane')].filter((p) => p.offsetParent !== null && p.querySelector('.file-location').textContent.endsWith('docs/guide.md'))[0]`;
    await until(() => page.evaluate(`${visibleMarkdown}?.querySelector('.file-markdown')?.textContent.includes('更新于 E2E 的段落')`), 'preview refreshes after the file changed', 12000);
    ok(await page.evaluate(`${visibleMarkdown}?.querySelector('.file-status')?.textContent.includes('文件已更新')`), 'the refreshed tab says the file changed');
    await page.screenshot({ path: path.join(SHOTS, `${engine}-03-markdown-refreshed.png`) });

    ok(errors.length === 0, 'no page errors: ' + JSON.stringify(errors));
    console.log(`== [${engine}] ALL QUICK OPEN / DOCUMENT CHECKS PASSED`);
  } finally {
    try { await page?.close(); } catch { /* closed */ }
    try { await browser?.close(); } catch { /* closed */ }
    await stopOwned(recordOwned(env), env);
    try { serve.kill(); } catch { /* already gone */ }
    if (!KEEP) fs.rmSync(root, { recursive: true, force: true });
  }
}

const pw = await loadPlaywright();
let failed = false;
for (const engine of ENGINES) {
  console.log(`== ${engine}`);
  try { await runEngine(pw, engine); } catch (e) { failed = true; console.error(`✗ [${engine}]`, e.message); }
}
if (failed) process.exit(1);
