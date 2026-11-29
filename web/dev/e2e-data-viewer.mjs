#!/usr/bin/env node
// data_viewer (FT41-02/03) against web/dev/mock.mjs, Playwright Chromium
// and/or WebKit, real pointer and keys:
//   - real TUI output: the JSON blocks Claude Code 2.1.289 and Codex 0.163
//     printed at 60x50 (web/dev/fixtures/tui-json, captured from the real
//     binaries) go through xterm; the selection parses back to the exact
//     document, strings and 19-digit numbers included;
//   - 终端右键「作为 JSON 查看」: dialog, key search reveals a node past the
//     first 500 children, a jq path query, 复制值 / 复制路径 (row menu and
//     right click), arrow keys, Esc returns focus to the terminal; a non-JSON
//     selection only toasts;
//   - 命令块菜单「在查看器里打开输出」 and the palette command: no wrap,
//     horizontal scroll, line numbers, level colours, filter + ERROR switch;
//     a block whose output scrolls away between menu and click only toasts.
//
//   node web/dev/e2e-data-viewer.mjs [--engine chromium|webkit|both] [--shots DIR]
// WebKit: source /tmp/mac_perf-wk/wk-env.sh and set LOOM_PLAYWRIGHT (see e2e-sidebar-tabs.mjs).
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { parseJSON, toJSONText } from '../js/data-viewer-model.js';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots');
const engineArg = opt('--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'webkit' || e === 'chromium')) throw Error(`--engine 需要 webkit|chromium|both，收到 ${engineArg}`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// The document both CLIs were asked to print (tui_json_probe*.py).
const AD = '{"style_id":7301234567890123456,"title":"春季 sale 广告","creative":{"w":320,"h":50,"url":"https://example.com/c/abcdef0123456789?x=1&y=2"}}';
const API = `{"code":0,"message":"success","data":{"ads":[${Array(8).fill(AD).join(',')}],"req_id":"20261106120000ABCDEF"}}`;
// Each capture: <name>.raw (PTY bytes) + <name>.json: {document} the CLI was
// asked to print, or {records} it printed as tool output (null: cut on
// screen), and the terminal width {cols} (default 60).
const FIX = path.join(DIR, 'fixtures/tui-json');
const pretty = (text) => toJSONText(parseJSON(text).root);
const FIXTURES = fs.readdirSync(FIX).filter((f) => f.endsWith('.raw')).sort().map((f) => {
  const spec = JSON.parse(fs.readFileSync(path.join(FIX, f.replace(/\.raw$/, '.json')), 'utf8'));
  return { name: f, b64: fs.readFileSync(path.join(FIX, f)).toString('base64'), cols: spec.cols || 60,
    want: spec.document ? pretty(spec.document) : null, records: spec.records?.map((r) => (r === null ? null : pretty(r))) };
});

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw Error(`找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}
function chromePath() {
  const home = process.env.REAL_HOME || process.env.HOME || os.homedir();
  const found = [process.env.LOOM_CHROME, path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell')].filter(Boolean).find((c) => fs.existsSync(c));
  if (!found) throw Error('LOOM_CHROME 没有指向 Chromium 可执行文件');
  return found;
}
const launch = (pw, engine) => (engine === 'webkit' ? pw.webkit.launch({ headless: true, timeout: 60000 })
  : pw.chromium.launch({ executablePath: chromePath(), headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] }));

async function startMock(home) {
  // --ext on: the LogID pane (FT143-01) needs the ext capability.
  const proc = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast', '--ext', 'on'], { stdio: ['ignore', 'pipe', 'inherit'] });
  const info = await new Promise((resolve, reject) => {
    let out = '';
    proc.stdout.on('data', (d) => { out += d; const m = out.match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    proc.once('exit', (c) => reject(new Error('mock exited ' + c)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
  const req = async (p, body, method = 'POST') => {
    const r = await fetch(base + p, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  return { proc, info, base, req };
}

async function runEngine(pw, engine) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), `loom-dataviewer-${engine}-`));
  const roots = seed(home);
  const mock = await startMock(home);
  const { req, base, info } = mock;
  const errors = [];
  let browser = null, step = 0;
  const ok = (cond, msg, detail) => {
    if (!cond) throw new Error(`断言失败：${msg}${detail === undefined ? '' : '（' + JSON.stringify(detail) + '）'}`);
    console.log(`  ✓ [${engine}] ${msg}`);
  };
  try {
    const ws = await createProjectFixture(req, 'Viewer', [roots.api], { focus: [roots.api] });
    const CTX = 'root:' + roots.api;
    const shell = await req('/api/terminals', { ws: ws.id, cwd: roots.api, context: CTX, cols: 120, rows: 30, title: 'sh' });
    // FT145-02's target: an Agent in the same context (created before the page loads).
    const agent = await req('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: CTX });

    browser = await launch(pw, engine);
    // A +8 zone so …Z times get a hint (FT145-03).
    const context = await browser.newContext({ viewport: { width: 1280, height: 860 }, deviceScaleFactor: 1, timezoneId: 'Asia/Shanghai' });
    await context.addInitScript(({ ws }) => {
      if (!localStorage.getItem('loom.lastWs')) localStorage.setItem('loom.lastWs', JSON.stringify(ws));
      // Clipboard fake: records each write; a non-string argument is an error.
      window.__copied = [];
      Object.defineProperty(navigator, 'clipboard', { configurable: true, value: {
        writeText: (s) => {
          if (window.__failNext) { window.__failNext = false; return Promise.reject(new DOMException('denied', 'NotAllowedError')); }
          if (typeof s !== 'string') return Promise.reject(new TypeError('writeText needs a string')); window.__copied.push(s); return Promise.resolve(); },
        readText: () => Promise.resolve(''),
      } });
    }, { ws: ws.id });
    const page = await context.newPage();
    page.on('pageerror', (e) => errors.push('exception: ' + (e.stack || e.message)));
    page.on('console', (m) => { if (m.type() === 'error' && !/WebSocket connection to .* failed|Failed to load resource/.test(m.text())) errors.push('console.error: ' + m.text()); });
    const ev = (fn, arg) => page.evaluate(fn, arg);
    const until = async (fn, msg, arg, timeout = 15000) => {
      const t0 = Date.now(); let last;
      while (Date.now() - t0 < timeout) {
        try { last = await ev(fn, arg); if (last) return last; } catch (e) { last = e.message; }
        await sleep(50);
      }
      throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
    };
    const shot = async (name) => {
      if (!SHOTS) return;
      fs.mkdirSync(SHOTS, { recursive: true });
      await page.screenshot({ path: path.join(SHOTS, `${engine}-${String(++step).padStart(2, '0')}-${name}.png`) });
    };
    const id = shell.id;
    const pane = (fn) => ev(fn, id);
    const output = async (data) => {
      const before = await pane((id) => __loom.term.paneOf(id).flow.offset);
      await req(`/__mock/terminals/${id}/output`, { data });
      await until(({ id, at }) => __loom.term.paneOf(id).flow.offset >= at, '输出写入 xterm', { id, at: before + Buffer.byteLength(data) });
      await sleep(80);
    };
    const menuItem = async (label) => {
      await until((l) => [...document.querySelectorAll('.menu [role="menuitem"]')].some((b) => b.dataset.itemLabel === l), `菜单项 ${label}`, label);
      return page.locator(`.menu [role="menuitem"][data-item-label="${label}"]`);
    };
    const focusShell = () => ev((id) => __loom.term.focusTerminal(id), id);
    const rightClickTerminal = async () => {
      const box = await page.locator(`.pane[data-term="${id}"] .xterm-screen`).boundingBox();
      await page.mouse.click(box.x + 40, box.y + 20, { button: 'right' });
    };
    const copied = () => ev(() => window.__copied.slice());

    await page.goto(`${base}/?t=${encodeURIComponent(info.token)}`);
    await until(() => document.documentElement.dataset.ready === '1', '页面就绪', undefined, 30000);
    await ev((ctx) => __loom.switchContext(ctx), CTX);
    await until(({ id, agent }) => !!__loom.term.paneOf(agent)?.el?.isConnected && !!__loom.term.paneOf(id)?.flow, 'Agent 窗格挂载', { id, agent: agent.id });
    await ev((id) => __loom.term.focusTerminal(id), id);
    await until((id) => !!__loom.term.paneOf(id)?.el?.isConnected && __loom.term.paneOf(id).flow && __loom.term.paneOf(id).el.checkVisibility(), '终端窗格挂载', id);
    // openDataPreview is normally entered through previewArtifact, which stamps
    // hostID (images.js onHost). Calling it directly must supply the page host.
    const HOST = await ev(() => import('/js/host-client.js').then((m) => m.activeHostID()));

    // ---------- real TUI renderings through xterm ----------
    ok(FIXTURES.length === 6, 'Claude / Codex 各三份真实录屏（数字与 URL、按词折行的长字符串、工具输出的逐行 JSON）', FIXTURES.map((f) => f.name));
    for (const { name, b64, cols, want: WANT, records } of FIXTURES) {
      const got = await ev(async ({ b64, cols }) => {
        const { Terminal } = await import('/vendor/xterm/xterm.mjs');
        const m = await import('/js/data-viewer-model.js');
        const host = document.createElement('div');
        host.style.cssText = 'position:fixed;left:-9999px;top:0;width:600px;height:900px';
        document.body.append(host);
        const t = new Terminal({ cols, rows: 50, allowProposedApi: true });
        t.open(host);
        const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
        await new Promise((r) => t.write(bytes, r));
        t.selectAll();
        const sel = t.getSelection();
        t.dispose(); host.remove();
        const r = m.extractJSON(sel);
        return { ok: r.ok, trimmed: r.trimmed, json: r.ok ? m.toJSONText(r.root) : '', joined: r.ok ? r.joined : -1, sel,
          records: r.root?.records ? r.root.items.map((n) => (n.incomplete ? null : m.toJSONText(n))) : null };
      }, { b64, cols });
      ok(got.ok && got.trimmed, `${name}：真实 TUI 选区解析成 JSON（略过首尾文字）`, got);
      if (records) {
        // BG166-01: every record keeps its place; a cut one stays as incomplete.
        ok(JSON.stringify(got.records) === JSON.stringify(records), `${name}：工具输出的逐行 JSON 按原序号成记录（截断的标不完整）`, { got: got.records, sel: got.sel });
        continue;
      }
      // Both CLIs break lines inside strings at 60 columns (at a kept space and mid-URL).
      ok(got.joined > 0, `${name}：字符串里的折行被拼接并计数`, got.joined);
      const at = [...WANT].findIndex((c, i) => got.json[i] !== c);
      ok(got.json === WANT, `${name}：解析结果与原文档一致（字符串里的空格、19 位数字都在）`, { want: WANT.slice(at - 60, at + 40), got: got.json.slice(at - 60, at + 40), sel: got.sel });
    }

    // ---------- 作为 JSON 查看 ----------
    const list = Array.from({ length: 1200 }, (_, i) => (i === 1100 ? { k: i, needle: 'found-me' } : { k: i }));
    const doc = API.slice(0, -1) + `,"list":${JSON.stringify(list)}}`;
    await output(`$ curl -s localhost:8080/ads\r\n${doc}\r\n$ `);
    await pane((id) => __loom.term.paneOf(id).term.selectAll());
    await rightClickTerminal();
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => !!document.querySelector('.dialog.dv-dialog .dv-tree'), 'JSON 查看器打开');
    ok(await ev(() => document.querySelector('.dv-dialog .dv-sub').textContent.includes('已略过首尾的非 JSON 文字')), '标题下说明略过了首尾文字');
    ok(await ev(() => document.activeElement?.classList.contains('dv-find')), '打开后焦点在搜索框');
    ok(await ev(() => document.querySelector('.dv-row').getAttribute('aria-expanded') === 'true' && document.querySelectorAll('.dv-row').length < 400), '根节点展开，其余按需渲染');
    await shot('json-open');

    await page.keyboard.type('needle');
    await until(() => document.querySelector('.dv-count').textContent === '1/1', '搜索 needle 命中 1 处');
    const hit = await ev(() => {
      const row = document.querySelector('.dv-row.dv-cur'), tree = document.querySelector('.dv-tree');
      const a = row.getBoundingClientRect(), b = tree.getBoundingClientRect();
      return { key: row.querySelector('.dv-k')?.textContent, hit: !!row.querySelector('.dv-k.dv-hit'), inView: a.top >= b.top && a.bottom <= b.bottom, rest: document.querySelectorAll('.dv-rest').length };
    });
    ok(hit.key === 'needle' && hit.hit && hit.inView, '第 1101 项里的字段被展开、高亮并滚到可见处（越过前 500 项）', hit);

    await page.fill('.dv-find', '.data.ads[1].style_id');
    await until(() => document.querySelector('.dv-count').textContent === '1/1' && document.querySelector('.dv-row.dv-cur .dv-v')?.textContent === '7301234567890123456', 'jq 路径定位到 19 位数字');
    // Row menu (⋯) → 复制路径; right click → 复制值.
    await page.hover('.dv-row.dv-cur');
    await page.click('.dv-row.dv-cur .dv-more');
    await (await menuItem('复制路径')).click();
    await page.click('.dv-row.dv-cur', { button: 'right' });
    await (await menuItem('复制值')).click();
    // A refused clipboard write says so and leaves nothing behind; the retry works.
    await ev(() => { window.__failNext = true; });
    await page.click('.dv-row.dv-cur', { button: 'right' });
    await (await menuItem('复制值')).click();
    await until(() => [...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent.startsWith('复制失败')), '剪贴板拒绝时提示复制失败');
    await page.click('.dv-row.dv-cur', { button: 'right' });
    await (await menuItem('复制值')).click();
    await page.click('.dv-row.dv-cur', { button: 'right' });
    await page.keyboard.press('Escape'); // closes only the menu
    ok(await ev(() => !document.querySelector('.menu') && !!document.querySelector('.dv-dialog')), 'Esc 先关节点菜单，查看器还在');
    ok(JSON.stringify(await copied()) === JSON.stringify(['.data.ads[1].style_id', '7301234567890123456', '7301234567890123456']), '复制路径是 jq 写法，复制值保留全部数字', await copied());
    await shot('json-path');

    // Keys: ← to the parent object, ← collapses it, → opens it again.
    await page.focus('.dv-row.dv-cur');
    await page.keyboard.press('ArrowLeft');
    ok(await ev(() => document.activeElement.querySelector('.dv-i')?.textContent === '1'), '← 到父节点 ads[1]');
    await page.keyboard.press('ArrowLeft');
    ok(await ev(() => document.activeElement.getAttribute('aria-expanded') === 'false'), '← 折叠');
    await page.keyboard.press('ArrowRight');
    await page.keyboard.press('ArrowDown');
    ok(await ev(() => document.activeElement.querySelector('.dv-k')?.textContent === 'style_id'), '→ 展开，↓ 到第一个字段');
    await page.keyboard.press('Escape');
    await until((id) => !document.querySelector('.dv-dialog') && !!document.activeElement?.closest(`.pane[data-term="${id}"]`), 'Esc 关闭后焦点回到终端', id);

    await pane((id) => { const t = __loom.term.paneOf(id).term; t.clearSelection(); t.select(0, t.buffer.active.baseY + t.buffer.active.cursorY, 2); });
    ok(await pane((id) => __loom.term.paneOf(id).term.getSelection() === '$ '), '选中一段非 JSON 文字');
    await rightClickTerminal();
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => [...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '选中的不是完整的 JSON'), '非 JSON 选区提示');
    ok(await ev(() => !document.querySelector('.dv-dialog')), '非 JSON 选区不打开查看器');

    // BG59-01: a TUI-wrapped string whose break space the TUI dropped.
    await output('\x1b[2J\x1b[3J\x1b[H⏺ 结果：\r\n  {"title":"spring\r\n  sale","pad":"0123456789012345"}\r\n');
    await pane((id) => __loom.term.paneOf(id).term.selectAll());
    await rightClickTerminal();
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => !!document.querySelector('.dialog.dv-dialog .dv-tree'), 'JSON 查看器打开（折行）');
    const joined = await ev(() => {
      const row = [...document.querySelectorAll('.dv-row')].find((r) => r.querySelector('.dv-k')?.textContent === 'title');
      return { sub: document.querySelector('.dv-dialog .dv-sub').textContent, value: row?.querySelector('.dv-v')?.textContent, tag: row?.querySelector('.dv-tag')?.textContent,
        others: document.querySelectorAll('.dv-tag').length };
    });
    ok(joined.value === '"spring sale"' && joined.tag === '由折行拼接' && joined.others === 1 && joined.sub.includes('1 个字符串由折行拼接'), '折行处被吞掉的空格按行宽补回，并标「由折行拼接」', joined);
    await shot('json-joined');
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '查看器关闭（折行）');

    // FT114-01: a TCC value that is itself JSON opens on demand.
    const row = (key) => `[...document.querySelectorAll('.dv-row')].find((r) => r.querySelector('.dv-k')?.textContent === ${JSON.stringify(key)})`;
    const tcc = JSON.stringify({ key: 'ad_style', value: JSON.stringify({ style: { skip_time: 5 } }), bad: '{x}' });
    await output(`\x1b[2J\x1b[3J\x1b[H$ extcli tcc get ad_style\r\n${tcc}\r\n$ `);
    await pane((id) => __loom.term.paneOf(id).term.selectAll());
    await rightClickTerminal();
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => !!document.querySelector('.dialog.dv-dialog .dv-tree'), 'JSON 查看器打开（字符串内 JSON）');
    ok(await ev(`(() => { const r = ${row('value')}; return r.getAttribute('aria-expanded') === 'false' && r.querySelector('.dv-json-tag').textContent === 'JSON'; })()`), '字符串值是 JSON 时带「JSON」标记、可展开');
    await page.fill('.dv-find', 'skip_time');
    await until(() => document.querySelector('.dv-count').textContent === '无匹配', '没展开的字符串不参与字段搜索');
    await page.click('.dv-row:has(.dv-json-tag) .dv-v >> nth=0');
    await until(`${row('value')}.getAttribute('aria-expanded') === 'true' && !!${row('skip_time')}`, '点开后显示字符串内的字段（小的子树一并展开）');
    ok(await ev(`${row('value')}.querySelector('.dv-json-tag').textContent === '字符串内的 JSON'`), '展开后标「字符串内的 JSON」');
    await page.fill('.dv-find', '');
    await page.fill('.dv-find', 'skip_time');
    await until(() => document.querySelector('.dv-count').textContent === '1/1', '展开后字段搜索能找到');
    await page.click('.dv-row.dv-cur', { button: 'right' });
    await (await menuItem('复制路径')).click();
    await until(() => window.__copied.at(-1) === '.value | fromjson | .style.skip_time', '复制路径写成 fromjson');
    await page.click(`.dv-row:has(.dv-json-tag) >> nth=1`);
    await until(`!${row('bad')}.hasAttribute('aria-expanded') && ${row('bad')}.querySelector('.dv-json-tag').textContent === '不是完整的 JSON'`, '像 JSON 但解析失败的字符串改标「不是完整的 JSON」');
    await shot('json-in-string');
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '查看器关闭（字符串内 JSON）');

    // FT114-02: a --json command's lines are records.
    const recs = ['{"id":1,"state":"done"}', '{"id":2,"state":"running","run":{"pid":42}}', '{"id":3,"state":"queued"}'];
    await output(`\x1b[2J\x1b[3J\x1b[H$ argo task status --json\r\n${recs.join('\r\n')}\r\n$ `);
    await pane((id) => __loom.term.paneOf(id).term.selectAll());
    await rightClickTerminal();
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => !!document.querySelector('.dialog.dv-dialog .dv-tree'), 'JSON 查看器打开（逐行）');
    const rs = await ev(() => ({ sub: document.querySelector('.dv-dialog .dv-sub').textContent, keys: [...document.querySelectorAll('.dv-row .dv-i')].map((k) => k.textContent) }));
    ok(rs.sub.startsWith('3 条 JSON 记录') && rs.keys.slice(0, 3).join() === '第 1 条,第 2 条,第 3 条', '逐行 JSON 显示为 3 条记录', rs);
    await page.fill('.dv-find', 'pid');
    await until(() => document.querySelector('.dv-count').textContent === '1/1', '记录里的字段可搜索');
    await page.click('.dv-row.dv-cur', { button: 'right' });
    await (await menuItem('复制路径')).click();
    await until(() => window.__copied.at(-1) === "jq -s '.[1].run.pid'", '记录的路径复制为 jq -s');
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '查看器关闭（逐行）');

    // BG166-01: Codex-style tool output, the first record cut on screen.
    await output(`\x1b[2J\x1b[3J\x1b[H• Ran cat out.jsonl\r\n  └ {"id":1,"msg":"long record cut by the TUI wi…\r\n    ${recs[1]}\r\n    ${recs[2]}\r\n    + 1 line (^t to expand)\r\n`);
    await pane((id) => __loom.term.paneOf(id).term.selectAll());
    await rightClickTerminal();
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => !!document.querySelector('.dialog.dv-dialog .dv-tree'), 'JSON 查看器打开（截断的首条）');
    const cut = await ev(() => ({ sub: document.querySelector('.dv-dialog .dv-sub').textContent,
      rows: [...document.querySelectorAll('.dv-row[aria-level="2"]')].map((r) => [r.querySelector('.dv-i')?.textContent, r.querySelector('.dv-tag')?.textContent || '']) }));
    ok(cut.sub.includes('第 1 条不完整') && JSON.stringify(cut.rows) === JSON.stringify([['第 1 条', '不完整'], ['第 2 条', ''], ['第 3 条', '']]), '被截断的首条标「不完整」，其余记录序号不变', cut);
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '查看器关闭（截断的首条）');

    // FT114-02: a .jsonl file preview: the tail's records, a bad line kept and red.
    const jsonl = path.join(roots.api, 'results.jsonl');
    fs.writeFileSync(jsonl, [...recs, '{"id": oops', '{"id":4}'].join('\n') + '\n');
    // Resolves when the dialog closes; kept so a failure cannot become an
    // unhandled rejection that ends the run before the mock is stopped.
    const preview = ev(({ ws, p, h }) => import('/js/data-preview.js').then((m) => m.openDataPreview({ ws, path: p, hostID: h })), { ws: ws.id, p: jsonl, h: HOST }).catch((e) => e);
    await until(() => document.querySelectorAll('.dv-dialog .dv-row').length >= 6, '.jsonl 预览打开');
    const fp = await ev(() => ({ sub: document.querySelector('.dv-dialog .dv-sub').textContent, bad: [...document.querySelectorAll('.dv-bad-row .dv-v')].map((v) => v.textContent),
      title: document.querySelector('.dv-dialog h2').textContent }));
    ok(fp.title === 'results.jsonl' && fp.sub === '5 条记录 · 1 行无法解析' && fp.bad.join() === '{"id": oops', '.jsonl 按行成记录，坏行原样标红', fp);
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '.jsonl 预览关闭');
    ok((await preview) === undefined, '.jsonl 预览正常结束', String(await preview));
    fs.rmSync(jsonl);

    // ---------- 命令块：在查看器里打开输出 ----------
    const LOG = Array.from({ length: 300 }, (_, i) => `${i + 1}:${i % 50 === 7 ? 'Error' : i % 50 === 9 ? 'Warn' : 'Info'} 2026-11-06 12:00:${String(i % 60).padStart(2, '0')} ads.go:${i} style_id=${7301234567890123000 + i} ` + 'x'.repeat(380));
    const block = async (seq, lines) => {
      await pane((id) => __loom.term.paneOf(id).blocks.reset());
      await output('\r\n');
      // The mock sends no snapshot offset (pos null): a mark lands where the stream is now.
      const start = await pane((id) => __loom.term.paneOf(id).blocks.pos ?? 1);
      await ev(({ id, seq, start }) => __loom.term.paneOf(id).blocks.onBlock({ seq, state: 'running', command: 'grep -n style_id app.log | tail -300', start, cwd: '/srv' }), { id, seq, start });
      await output(lines.join('\r\n') + '\r\n');
      const end = await pane((id) => __loom.term.paneOf(id).blocks.pos ?? 2);
      await ev(({ id, seq, start, end }) => __loom.term.paneOf(id).blocks.onBlock({ seq, state: 'done', exit: 0, durationMs: 40, command: 'grep -n style_id app.log | tail -300', start, end, cwd: '/srv' }), { id, seq, start, end });
      // The mark can sit above the visible rows (300 lines): jump to it.
      await pane((id) => { const p = __loom.term.paneOf(id); p.term.scrollToBottom(); p.blocks.jump(-1); });
      await until((id) => !!document.querySelector(`.pane[data-term="${id}"] .cmd-mark`), '命令块标记', id);
    };
    await block(41, LOG);
    await page.click(`.pane[data-term="${id}"] .cmd-mark`);
    await (await menuItem('在查看器里打开输出')).click();
    await until(() => !!document.querySelector('.dv-dialog .dv-text'), '输出查看器打开');
    const lay = await ev(() => {
      const sc = document.querySelector('.dv-scroll'), lines = [...document.querySelectorAll('.dv-line')];
      return {
        title: document.querySelector('.dv-dialog h2').textContent, n: lines.length,
        oneRow: lines.slice(0, 20).every((l) => l.getBoundingClientRect().height <= 22),
        hScroll: sc.scrollWidth > sc.clientWidth + 1000, first: lines[0].querySelector('.dv-ln').textContent, last: lines[299].querySelector('.dv-ln').textContent,
        err: lines[7].classList.contains('lv-error'), warn: lines[9].classList.contains('lv-warn'), plain: !lines[0].className.includes('lv-error'),
        text: lines[7].querySelector('.dv-tx').textContent,
      };
    });
    ok(lay.title === 'grep -n style_id app.log | tail -300' && lay.n === 300 && lay.first === '1' && lay.last === '300', '标题是命令，300 行带行号', lay);
    ok(lay.oneRow && lay.hScroll, '长行不折行，横向滚动', lay);
    ok(lay.err && lay.warn && lay.text === LOG[7], '按级别着色，文字不变', lay);
    await shot('log-open');
    await page.click('.dv-lv.lv-error');
    await until(() => document.querySelector('.dv-text .dv-count').textContent === '6 / 300 行', '只看 ERROR：6 行');
    await page.fill('.dv-text .dv-find', 'ads.go:57 ');
    await until(() => document.querySelector('.dv-text .dv-count').textContent === '1 / 300 行' && document.querySelector('.dv-line:not([hidden]) mark')?.textContent === 'ads.go:57 ', '过滤与 ERROR 叠加，命中处标出');
    await shot('log-filter');
    // FT145-02: the shown lines, copied as they are and sent to the Agent with how they were picked.
    await page.fill('.dv-text .dv-find', '');
    await until(() => document.querySelector('.dv-text .dv-count').textContent === '6 / 300 行', '清空过滤词后仍只看 ERROR');
    const errLines = LOG.filter((l) => /:Error /.test(l));
    await page.click('.dv-copy-shown');
    await until((want) => window.__copied.at(-1) === want, '「复制显示的行」是筛出的原文、不带行号', errLines.join('\n'));
    const before = (await req(`/__mock/terminals/${agent.id}/input-log`, undefined, 'GET')).data.length;
    await page.click('.dv-send-shown');
    const sent = await (async () => {
      for (let t0 = Date.now(); Date.now() - t0 < 10000; await sleep(100)) {
        const d = (await req(`/__mock/terminals/${agent.id}/input-log`, undefined, 'GET')).data.slice(before);
        if (d.includes('\x1b[201~')) return d;
      }
      return '';
    })();
    ok(sent.includes('输出（共 300 行，已按 ERROR 过滤出 6 行）:') && sent.includes('> 命令: grep -n style_id app.log | tail -300') && errLines.every((l) => sent.includes(l))
      && !sent.includes(':Info ') && !/\r$/.test(sent), '「发给 Agent」只发筛出的 6 行、写明过滤方式，不回车', sent.slice(0, 300));
    await until(() => [...document.querySelectorAll('.toast')].some((t) => /^已发给 .+（未回车）$/.test((t.querySelector('.toast-text') || t).textContent)), '发送后提示写目标名（deliver，FT147-01）');
    await focusShell();
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '输出查看器关闭');

    // Palette entry: the selected block.
    ok(await ev(async () => (await import('/js/commands.js')).run('viewCommandOutput') !== false), '命令面板「在查看器里打开命令输出」可用');
    await until(() => document.querySelectorAll('.dv-dialog .dv-line').length === 300, '命令面板打开同一条输出');
    await page.keyboard.press('Escape');

    // FT60-01: only the start scrolled away (the end is still there): the
    // rest opens, marked as missing its start.
    await block(41, ['kept 1', 'kept 2']);
    await page.click(`.pane[data-term="${id}"] .cmd-mark`);
    const rest = await menuItem('在查看器里打开输出');
    await pane((id) => __loom.term.paneOf(id).blocks.recs.get(41).marks.start.marker.dispose());
    await rest.click();
    await until(() => document.querySelector('.dv-dialog .dv-sub')?.textContent.startsWith('开头已不在终端里'), '开头滚走：打开剩下的输出并注明');
    ok(await ev(() => [...document.querySelectorAll('.dv-dialog .dv-line')].some((l) => l.textContent.includes('kept 2'))), '剩下的输出在查看器里');
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '输出查看器关闭');

    // The output scrolls away (start and end) between opening the menu and choosing the row.
    await block(42, ['short output']);
    await page.click(`.pane[data-term="${id}"] .cmd-mark`);
    const item = await menuItem('在查看器里打开输出');
    await pane((id) => { const m = __loom.term.paneOf(id).blocks.recs.get(42).marks; m.start.marker.dispose(); m.end.marker.dispose(); });
    await item.click();
    await until(() => [...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent === '这条命令的输出已不在终端缓冲里'), '输出已滚走时沿用现有提示');
    ok(await ev(() => !document.querySelector('.dv-dialog')), '输出已滚走不打开查看器');

    // FT145-01: a log preview's own actions; 重新读取 keeps the filter and scrolls to the end.
    const log = path.join(roots.api, 'pack-dev.log');
    fs.writeFileSync(log, Array.from({ length: 80 }, (_, i) => `${i % 20 === 3 ? 'ERROR' : 'INFO'} line ${i}`).join('\n') + '\n');
    await ev(() => { window.__opened = []; __loom.bus.on('open-path', (f) => window.__opened.push(f.path)); });
    const logPreview = ev(({ ws, p, h }) => import('/js/data-preview.js').then((m) => m.openDataPreview({ ws, path: p, hostID: h })), { ws: ws.id, p: log, h: HOST }).catch((e) => e);
    await until(() => !!document.querySelector('.dv-dialog .dv-actions'), '日志预览带文件操作');
    const acts = await ev(() => [...document.querySelectorAll('.dv-dialog .dv-actions button')].map((b) => b.textContent));
    const editor = await ev(async () => (await import('/js/caps.js')).hasCap('editor'));
    ok(JSON.stringify(acts) === JSON.stringify(['重新读取', ...(editor ? ['在 VS Code 中打开'] : []), '下载', '复制路径']), '操作：重新读取 / VS Code / 下载 / 复制路径', { acts, editor });
    await page.click('.dv-dialog .dv-lv.lv-error');
    await until(() => document.querySelector('.dv-text .dv-count').textContent === '4 / 80 行', '日志只看 ERROR：4 行');
    // Enough new ERROR lines that the filtered view scrolls, so 「滚到最后」 is visible.
    fs.appendFileSync(log, Array.from({ length: 400 }, (_, i) => `${i % 2 === 0 ? 'ERROR' : 'INFO'} new ${i}`).join('\n') + '\n');
    await page.click('.dv-actions button:has-text("重新读取")');
    await until(() => document.querySelector('.dv-text .dv-count').textContent === '204 / 480 行', '重新读取后读到新行，ERROR 开关不变');
    const rr = await ev(() => { const sc = document.querySelector('.dv-scroll'); return { sub: document.querySelector('.dv-dialog .dv-sub').textContent, end: sc.scrollHeight > sc.clientHeight + 100 && sc.scrollTop + sc.clientHeight >= sc.scrollHeight - 2, pressed: document.querySelector('.dv-dialog .dv-lv.lv-error').getAttribute('aria-pressed') }; });
    ok(/^480 行 · 读取于 \d\d:\d\d$/.test(rr.sub) && rr.end && rr.pressed === 'true', '标题下写读取时刻，滚到最后', rr);
    await shot('log-preview-reread');
    // The file goes away between two reads: an error, the shown lines stay.
    fs.rmSync(log);
    await page.click('.dv-actions button:has-text("重新读取")');
    await until(() => [...document.querySelectorAll('.toast')].some((t) => (t.querySelector('.toast-text') || t).textContent.startsWith('重新读取失败')), '文件不在时重新读取报错');
    ok(await ev(() => document.querySelector('.dv-text .dv-count').textContent === '204 / 480 行'), '读取失败时保留已显示的内容');
    fs.writeFileSync(log, 'INFO back\n');
    await page.click('.dv-actions button:has-text("复制路径")');
    await until((want) => window.__copied.at(-1) === want, '复制路径', log);
    const download = page.waitForEvent('download', { timeout: 10000 });
    await page.click('.dv-actions button:has-text("下载")');
    ok((await download).suggestedFilename() === 'pack-dev.log', '「下载」下载这个文件');
    ok(editor, 'mock 有编辑器能力（VS Code 入口要测到）');
    await page.click('.dv-actions button:has-text("在 VS Code 中打开")');
    await until((want) => window.__opened.includes(want) && !document.querySelector('.dv-dialog'), '「在 VS Code 中打开」关掉预览并打开文件', log);
    ok((await logPreview) === undefined, '日志预览正常结束', String(await logPreview));
    fs.rmSync(log);
    // A csv table preview carries the same file actions (no 重新读取).
    const csv = path.join(roots.api, 'out.csv');
    fs.writeFileSync(csv, 'a,b\n1,2\n');
    const csvPreview = ev(({ ws, p, h }) => import('/js/data-preview.js').then((m) => m.openDataPreview({ ws, path: p, hostID: h })), { ws: ws.id, p: csv, h: HOST }).catch((e) => e);
    await until(() => !!document.querySelector('.data-dialog .dv-actions'), 'csv 预览带文件操作');
    ok(JSON.stringify(await ev(() => [...document.querySelectorAll('.data-dialog .dv-actions button')].map((b) => b.textContent))) === JSON.stringify(['在 VS Code 中打开', '下载', '复制路径']), 'csv 预览：VS Code / 下载 / 复制路径');
    await page.keyboard.press('Escape');
    ok((await csvPreview) === undefined, 'csv 预览正常结束', String(await csvPreview));
    fs.rmSync(csv);

    // FT114-02: a text view of JSON lines switches to records and back.
    await block(43, recs);
    await page.click(`.pane[data-term="${id}"] .cmd-mark`);
    await (await menuItem('在查看器里打开输出')).click();
    await until(() => !!document.querySelector('.dv-dialog .dv-records:not([hidden])'), '输出查看器带「JSON 记录」');
    await page.click('.dv-records');
    await until(() => !!document.querySelector('.dv-records-tree:not([hidden]) .dv-row') && document.querySelector('.dv-scroll').closest('[hidden], .dv-scroll[hidden]') !== null, '切到记录视图');
    ok(await ev(() => document.querySelector('.dv-records-tree .dv-row .dv-n').textContent === '3 条记录' && document.querySelector('.dv-records').textContent === '看原文'), '文本视图按 JSON 记录看：3 条');
    await page.click('.dv-records');
    ok(await ev(() => !document.querySelector('.dv-scroll').hidden && document.querySelector('.dv-records-tree').hidden), '「看原文」切回文本');
    await page.keyboard.press('Escape');

    // ---------- FT143-01 / FT145-03: the LogID pane ----------
    // loomd's /api/ext/example/logs/* stand-in: checks the id it was given; counts queries.
    // The query is a POST: like loomd, it wants the page key (BG10-01).
    const pageKey = await ev(() => localStorage.getItem('loom.pageKey'));
    const LOGS = Array.from({ length: 150 }, (_, i) => (i === 6 ? 'INFO resp={"code":0,"data":{"ads":[{"style":"endcard"}],"expire_at":"2026-11-05T17:45:00Z"}} req={"x":1}'
      : i % 30 === 3 ? `ERROR 2026-11-06T03:00:0${i % 10}Z timeout ${i}` : `INFO line ${i} ` + 'y'.repeat(300)));
    const logCalls = { query: 0, page: [] };
    await page.route('**/api/ext/example/logs/query', (route) => {
      logCalls.query++;
      if (!/^[0-9a-f]{64}$/.test(pageKey || '') || route.request().headers()['x-loom-session'] !== pageKey) { route.fulfill({ status: 401, json: { error: 'unauthorized' } }); return; }
      route.fulfill({ json: { id: 'q1', total: LOGS.length, psm: 'ad.acme.api' } });
    });
    await page.route('**/api/ext/example/logs/page**', (route) => {
      const u = new URL(route.request().url()), off = Number(u.searchParams.get('offset')), lim = Number(u.searchParams.get('limit'));
      logCalls.page.push(off);
      if (u.searchParams.get('id') !== 'q1' || !(lim > 0)) { route.fulfill({ status: 400, json: { error: 'bad page request' } }); return; }
      route.fulfill({ json: { offset: off, total: LOGS.length, lines: LOGS.slice(off, off + lim).map((text, k) => ({ n: off + k + 1, text })) } });
    });
    const LOGID = '20261106120000ABCDEF0123';
    await ev(({ id, ctx }) => import('/js/ext/logs.js').then((m) => m.openLogPane(id, { ctx })), { id: LOGID, ctx: CTX });
    await until(() => document.querySelectorAll('.lg-pane .lg-line').length === 100, '日志窗格第一页 100 行');
    const L = (n) => `.lg-pane .lg-line[data-n="${n}"]`;
    // FT145-03: the zoned time gets a hint on hover; the text is unchanged.
    await page.hover(`${L(7)} .zoned-time`);
    const hint = await ev((sel) => { const z = document.querySelector(sel + ' .zoned-time'); return { title: z.title, text: document.querySelector(sel + ' .tx').textContent }; }, L(7));
    ok(/11-06 01:45/.test(hint.title) && hint.text === LOGS[6], '日志窗格行里的 …Z 时间悬停换算成 +8，行文字不变', hint);
    // A line's menu: copy it; 作为 JSON 查看 only where the line holds JSON.
    await page.click(L(2), { button: 'right' });
    ok(!(await ev(() => [...document.querySelectorAll('.menu [role="menuitem"]')].some((b) => b.dataset.itemLabel === '作为 JSON 查看'))), '没有 JSON 的行不出现「作为 JSON 查看」');
    await (await menuItem('复制这一行')).click();
    await until((want) => window.__copied.at(-1) === want, '「复制这一行」复制整行原文', LOGS[1]);
    await page.focus(L(7));
    await page.keyboard.press('Shift+F10');
    await (await menuItem('作为 JSON 查看')).click();
    await until(() => !!document.querySelector('.dialog.dv-dialog .dv-tree'), '日志行的 JSON 打开');
    const lj = await ev(() => ({ keys: [...document.querySelectorAll('.dv-row[aria-level="2"] .dv-k')].map((k) => k.textContent), zoned: !!document.querySelector('.dv-row .dv-string .zoned-time') }));
    ok(lj.keys.join() === 'code,data' && lj.zoned, '取行里第一段 JSON（resp，不是 req），JSON 字符串里的时间也有悬停', lj);
    await page.keyboard.press('Escape');
    await until(() => !document.querySelector('.dv-dialog'), '日志行 JSON 关闭');
    // 在查看器中打开: the pages read so far, with their line numbers; no new query.
    await page.click('.lg-pane .lg-foot button:has-text("下一页")');
    await until(() => !!document.querySelector('.lg-pane .lg-line[data-n="150"]'), '翻到第二页');
    await page.click('.lg-pane button:has-text("在查看器中打开")');
    await until(() => document.querySelectorAll('.dv-dialog .dv-line').length === 150, '查看器里是已读到的 150 行');
    const lv = await ev(() => ({ title: document.querySelector('.dv-dialog h2').textContent, first: document.querySelector('.dv-line .dv-ln').textContent,
      last: [...document.querySelectorAll('.dv-line .dv-ln')].at(-1).textContent, zoned: document.querySelectorAll('.dv-line .zoned-time').length }));
    ok(lv.title === `日志 ${LOGID}` && lv.first === '1' && lv.last === '150' && lv.zoned === 6, '标题是 LogID，行号与窗格一致，时间有悬停', lv);
    await page.click('.dv-dialog .dv-lv.lv-error');
    await until(() => document.querySelector('.dv-text .dv-count').textContent === '5 / 150 行', '查看器里按 ERROR 筛出 5 行');
    ok(logCalls.query === 1 && JSON.stringify(logCalls.page) === '[0,100]', '打开查看器不再查询、不多读页', logCalls);
    await shot('logid-viewer');
    await page.keyboard.press('Escape');
    // Over TIME_HINT_LINES the text view leaves lines plain (no scan per line).
    await until(() => !document.querySelector('.dv-dialog'), '查看器关闭（日志）');
    await ev(() => import('/js/data-viewer.js').then((m) => { m.viewText(Array.from({ length: m.TIME_HINT_LINES + 1 }, () => 'at 2026-11-05T17:45:00Z').join('\n')); }));
    await until(() => document.querySelectorAll('.dv-dialog .dv-line').length === 2001, '2001 行的文本视图');
    ok(await ev(() => !document.querySelector('.dv-dialog .zoned-time')), '超过 2000 行不做时间悬停');
    await page.keyboard.press('Escape');

    ok(!errors.length, '页面无异常', errors);
  } finally {
    await browser?.close().catch(() => {});
    mock.proc.kill();
    fs.rmSync(home, { recursive: true, force: true });
  }
}

const pw = await loadPlaywright();
let failed = false;
for (const engine of ENGINES) {
  console.log(`== ${engine}`);
  try { await runEngine(pw, engine); } catch (e) { failed = true; console.error(`✗ [${engine}]`, e.message); }
}
console.log(failed ? 'FAIL' : 'PASS');
process.exit(failed ? 1 : 0);
