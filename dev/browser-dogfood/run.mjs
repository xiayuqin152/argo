// Real libraries + real loomd + fake Mac host + trusted Chromium input.
// The task runner ONLY uses the public loomd browser CLI. CDP/evaluate below
// implements the native host and screenshots, never an Agent task shortcut.
import fs from 'node:fs';
import path from 'node:path';
import http from 'node:http';
import { spawn, spawnSync } from 'node:child_process';
import { createRequire } from 'node:module';
import { fileURLToPath } from 'node:url';
import { openPage, agentSource } from '../../web/dev/browser-agent-page.mjs';
import { createHash } from 'node:crypto';
import { freePort, connectTarget } from '../../web/dev/cdp.mjs';
import { wrapPage } from '../../web/dev/browser-agent-page.mjs';
import { createProjectFixture } from '../../web/dev/project-fixture.mjs';
import { runTasks } from './tasks.mjs';
import { eventTrace } from './trace.mjs';
import { popupCloseSignal, closedPopupClick } from './popup-close.mjs';

const here = path.dirname(fileURLToPath(import.meta.url)), repo = path.resolve(here, '../..');
const argv = process.argv.slice(2), opt = (key, fallback) => argv.includes(key) ? argv[argv.indexOf(key) + 1] : fallback;
const output = path.resolve(opt('--output', 'browser-dogfood-evidence'));
const enhanced = opt('--phase', 'before') === 'after';
const agentBundle = opt('--agent-source') ? fs.readFileSync(path.resolve(opt('--agent-source')), 'utf8') : agentSource();
const frameOptions = { agentSource: agentBundle };
const base = process.env.LOOM_DOGFOOD_PRIVATE;
if (!base) throw new Error('Use web/dev/run-browser-dogfood.sh (sandbox required)');
if (fs.existsSync(output) && fs.readdirSync(output).length) throw new Error('Output directory is not empty; use a new directory: ' + output);
fs.mkdirSync(output, { recursive: true });
const trace = eventTrace(output, argv.includes('--trace-events'));
fs.writeFileSync(path.join(output, 'ownership.json'), JSON.stringify({ privateDir: base, namespacePID: process.pid }, null, 2));
const deps = process.env.LOOM_DOGFOOD_DEPS;
const require = createRequire(path.join(deps, 'package.json'));
const packages = ['@arco-design/web-react', '@douyinfe/semi-ui', 'antd', 'react', 'react-dom', 'react-quill', '@dnd-kit/core', '@dnd-kit/sortable', 'esbuild'];
const versions = Object.fromEntries(packages.map(name => [name, JSON.parse(fs.readFileSync(path.join(deps, 'node_modules', name, 'package.json'), 'utf8')).version]));
fs.writeFileSync(path.join(output, 'versions.json'), JSON.stringify(versions, null, 2));
const build = path.join(base, 'static');
await require('esbuild').build({ entryPoints: [path.join(here, 'app.jsx')], bundle: true, outdir: build, nodePaths: [path.join(deps, 'node_modules')],
  loader: { '.svg': 'file', '.ttf': 'file', '.woff': 'file', '.woff2': 'file', '.eot': 'file' }, define: { 'process.env.NODE_ENV': '"production"' }, logLevel: 'warning' });
fs.writeFileSync(path.join(build, 'index.html'), '<!doctype html><html lang="zh-CN"><meta charset="utf-8"><link rel="stylesheet" href="/app.css"><div id="root"></div><script src="/app.js"></script></html>');
fs.writeFileSync(path.join(build, 'authorize.html'), '<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>公司账号授权</title><h1>公司账号授权</h1><button onclick="opener.postMessage({type:\'authorized\'},location.origin);window.close()">确认授权</button></html>');
const srv = http.createServer((req, res) => {
  const url = new URL(req.url, 'http://localhost');
  const file = path.join(build, url.pathname === '/' ? 'index.html' : path.basename(url.pathname));
  if (!fs.existsSync(file)) { res.writeHead(404); res.end('missing'); return; }
  res.setHeader('Content-Type', ({ '.html': 'text/html; charset=utf-8', '.js': 'text/javascript', '.css': 'text/css' })[path.extname(file)] || 'application/octet-stream');
  res.end(fs.readFileSync(file));
});
await new Promise(resolve => srv.listen(0, '127.0.0.1', resolve));
const origin = `http://127.0.0.1:${srv.address().port}`;
const env = { ...process.env };
for (const key of Object.keys(env)) if (/^(LOOM_|ORCA_|CLAUDE_CONFIG_DIR|CODEX_HOME|http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY)/.test(key)) delete env[key];
for (const [key, sub] of Object.entries({ HOME: 'home', XDG_STATE_HOME: 'state', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'run' })) {
  env[key] = path.join(base, sub); fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
}
const bin = path.join(base, 'bin'); fs.mkdirSync(bin);
const loomd = path.join(bin, 'loomd');
if (opt('--loomd')) fs.copyFileSync(path.resolve(opt('--loomd')), loomd);
else {
  const r = spawnSync('/usr/local/go/bin/go', ['build', '-o', loomd, './cmd/loomd'], { cwd: repo, env: { ...process.env, GOFLAGS: '-buildvcs=false' }, encoding: 'utf8' });
  if (r.status !== 0) throw new Error(r.stderr);
}
env.PATH = bin + ':' + env.PATH;
const digest = bytes => createHash('sha256').update(bytes).digest('hex');
fs.writeFileSync(path.join(output, 'source.json'), JSON.stringify({ agentSHA256: digest(agentBundle), appSHA256: digest(fs.readFileSync(path.join(here, 'app.jsx'))), packageLockSHA256: digest(fs.readFileSync(path.join(here, 'package-lock.json'))), loomdSHA256: digest(fs.readFileSync(loomd)) }, null, 2));
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort(), endpoint = `http://127.0.0.1:${port}`;
const project = path.join(env.HOME, 'project'); fs.mkdirSync(project);
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: project, env });
fs.writeFileSync(path.join(project, 'sample.txt'), 'browser dogfood upload\n');
let host, beat;
const pages = new Map();
const popupClosures = new Map();
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
let currentTab;
try {
  const start = run('serve', '--daemon', '--port', String(port));
  if (start.status !== 0) throw new Error(start.stdout + start.stderr);
  const token = run('token').stdout.trim();
  const api = async (p, body, method = 'POST') => {
    const r = await fetch(endpoint + p, { method, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    if (!r.ok) throw new Error(await r.text()); return r.json();
  };
  const ws = await createProjectFixture(api, 'browser-dogfood', [project]);
  host = new WebSocket(`ws://127.0.0.1:${port}/api/browser/host`, { headers: { Authorization: 'Bearer ' + token, Origin: endpoint } });
  const inbox = [];
  let command;
  host.onmessage = e => { const m = JSON.parse(e.data); if (m.type === 'command' && command) void command(m); else inbox.push(m); };
  await new Promise((resolve, reject) => { host.onopen = resolve; host.onerror = reject; });
  const next = async type => { for (let i = 0; i < 200; i++) { const at = inbox.findIndex(x => x.type === type); if (at >= 0) return inbox.splice(at, 1)[0]; await sleep(25); } throw new Error('Host missing ' + type); };
  const hello = await next('hello');
  const send = m => host.send(JSON.stringify({ ...m, epoch: hello.epoch }));
  send({ type: 'ready', protocol: 1, revision: hello.revision });
  send({ type: 'grant', token: 'g_dogfood', workspace: ws.id }); await next('grantState');
  beat = setInterval(() => send({ type: 'heartbeat', token: 'g_dogfood', workspace: ws.id }), 4000);
  const pageOf = async p => ({ url: await p.evaluate('location.href'), title: await p.evaluate('document.title'), navigated: false });
  const sequences = new Map();
  const state = async (tab, p) => { const seq = (sequences.get(tab) || 1) + 1; sequences.set(tab, seq); send({ type: 'state', tab, seq, fields: { url: await p.evaluate('location.href'), title: await p.evaluate('document.title'), loading: false } }); };
  const watchPopups = async (p, opener) => {
    await p.send('Target.setDiscoverTargets', { discover: true });
    p.on('Target.targetCreated', async ({ targetInfo: t }) => {
      if (t.type !== 'page' || !t.openerId) return;
      try {
        const targets = await (await fetch(`http://127.0.0.1:${p.debugPort}/json/list`)).json();
        const info = targets.find(x => x.id === t.targetId);
        if (!info) throw new Error('Popup target missing');
        const cdp = await connectTarget(info.webSocketDebuggerUrl);
        const popup = await wrapPage({ send: cdp.send, on: cdp.on, close: async () => cdp.close(), width: 600, height: 500, frameOptions });
        const requestId = 'popup-' + t.targetId;
        send({ type: 'adopt', requestId, provisional: t.targetId, opener, ws: ws.id, url: t.url || origin + '/authorize.html', user: false });
        const adopted = await next('adopted');
        pages.set(adopted.tab.id, popup);
        const closure = popupCloseSignal(); popupClosures.set(adopted.tab.id, closure);
        p.on('Target.targetDestroyed', ({ targetId }) => {
          if (targetId !== t.targetId) return;
          trace.mark(requestId, 'popup', 'target.destroyed', { tab: adopted.tab.id, targetId });
          pages.delete(adopted.tab.id);
          send({ type: 'closed', tab: adopted.tab.id, reason: 'web_close' });
          cdp.close(); closure.close();
        });
        await state(adopted.tab.id, popup);
      } catch (e) { fs.appendFileSync(path.join(output, 'host-errors.log'), e.stack + '\n'); }
    });
  };
  // The same native-host operations as BrowserAutomation.swift. No task
  // knows a CSS class, DOM path, page-world variable, or component library.
  command = async m => {
    const a = m.args || {};
    let p = pages.get(m.tab), result = {};
    const writes = ['goto', 'click', 'hover', 'fill', 'select', 'press', 'type', 'scroll', 'drag', 'upload'];
    let notices = [];
    trace.mark(m.id, m.op, 'begin', { ref: a.ref, key: a.key });
    try {
      if (m.op === 'open') { p = await openPage({ width: 1280, height: 900, launchEnv: env, frameOptions }); pages.set(m.tab, p); await trace.attach(p); await watchPopups(p, m.tab); }
      if (!p) throw new Error('标签不存在');
      currentTab = m.tab;
      if (enhanced && writes.includes(m.op)) notices = await p.frames.feedbackStart();
      if (writes.includes(m.op) && !['click', 'hover'].includes(m.op)) await p.frames.commitWrite({ ...a, focused: !a.ref && ['type', 'press'].includes(m.op) });
      switch (m.op) {
        case 'open': case 'goto': await p.goto(a.url); await sleep(200); result = m.op === 'open' ? { tabState: { url: a.url, title: await p.evaluate('document.title'), loading: false, takeover: false, seq: 1 } } : {}; break;
        case 'snapshot': result = { snapshot: (await p.snapshot(a)).text }; break;
        case 'find': result = await p.find(a); break;
        case 'text': result = { text: await p.frames.text() }; break;
        case 'click': case 'hover': {
          const scrollBefore = await p.evaluate('[scrollX,scrollY]');
          let pt;
          trace.mark(m.id, m.op, 'actionable.start', { ref: a.ref });
          try { pt = a.ref ? await p.frames.actionPoint(a.ref, m.op, a.timeout ?? 5000) : { ...a, ok: true }; }
          catch (e) { fs.appendFileSync(path.join(output, 'host-actions.jsonl'), JSON.stringify({ op: m.op, ref: a.ref, scrollBefore, scrollAfter: await p.evaluate('[scrollX,scrollY]'), error: e.message }) + '\n'); throw e; }
          if (!pt.ok) throw new Error(`${m.op} @${a.ref} 无法执行：${pt.reason}`);
          trace.mark(m.id, m.op, 'actionable.end', { point: { x: pt.x, y: pt.y }, relocated: pt.relocated });
          if (pt.relocated) result.relocated = pt.relocated;
          if (m.op === 'click') await p.click(pt); else await p.hover(pt); break;
        }
        case 'fill': {
          const pt = await p.frames.actionPoint(a.ref, 'fill', a.timeout ?? 5000);
          if (!pt.ok) throw new Error('fill 不可操作：' + pt.reason);
          const state = await p.call(a.ref, 'fillPrepare', a.text);
          if (state.mode === 'needsinput') { if (a.text) await p.insertText(a.text); else await key(p, 'Backspace'); }
          result = await p.call(a.ref, 'fillVerify', a.text, state.before); break;
        }
        case 'select': {
          const pt = await p.frames.actionPoint(a.ref, 'select', a.timeout ?? 5000);
          if (!pt.ok) throw new Error('select 不可操作：' + pt.reason);
          result = { selected: await p.call(a.ref, 'select', a.values || [a.value]) }; break;
        }
        case 'press': if (a.ref) { const pt = await p.frames.actionPoint(a.ref, 'press', a.timeout ?? 5000); if (!pt.ok) throw new Error(pt.reason); await p.call(a.ref, 'focus'); } await key(p, a.key); result = { pressed: a.key }; break;
        case 'type': await p.insertText(a.text); result = { typed: a.text.length }; break;
        case 'scroll': result = { scroll: a.ref ? await p.call(a.ref, 'scrollBy', a.dx || 0, a.dy || 0) : await p.evaluate(`(scrollBy(${Number(a.dx || 0)},${Number(a.dy || 0)}),{x:scrollX,y:scrollY})`) }; break;
        case 'drag': result = await p.frames.drag(a.ref, { to: a.to, offset: a.offset, by: a.by }); break;
        case 'upload': {
          // Native file picker interception (like WKOpenPanel), then CDP
          // assigns checked dev-machine files to the chosen file input.
          let picker;
          await p.send('Page.setInterceptFileChooserDialog', { enabled: true });
          p.on('Page.fileChooserOpened', x => { picker = x; });
          const pt = await p.frames.actionPoint(a.ref, 'click', 5000); if (!pt.ok) throw new Error(pt.reason);
          await p.click(pt);
          for (let i = 0; !picker && i < 100; i++) await sleep(10);
          if (!picker) throw new Error('没有打开文件选择框');
          await p.send('DOM.setFileInputFiles', { backendNodeId: picker.backendNodeId, files: a.files.map(x => x.path) });
          result = { files: a.files.map(x => x.name), via: 'picker' }; break;
        }
        case 'wait': {
          const end = Date.now() + (a.timeout || 5000);
          while (Date.now() < end && !(await p.agent('hasText', a.text))) await sleep(50);
          if (!(await p.agent('hasText', a.text))) throw new Error('wait --text 超时：' + a.text);
          result = { text: a.text }; break;
        }
        case 'close': await p.close(); pages.delete(m.tab); break;
        default: throw new Error('Dogfood host does not implement ' + m.op);
      }
      if (writes.includes(m.op)) {
        await sleep(150); result.page = pages.has(m.tab) ? await pageOf(p) : { url: 'about:blank', title: '已关闭', navigated: false };
        if (enhanced && pages.has(m.tab)) { const messages = await p.frames.feedbackFinish(notices); if (messages.length) result.notices = messages; }
        if (pages.has(m.tab)) await state(m.tab, p);
        if (pages.has(m.tab) && (a.diff || a.snapshot)) result.snapshot = (await p.snapshot({ interactive: true, diff: !!a.diff })).text;
      }
      send({ type: 'reply', id: m.id, ok: true, result });
      trace.mark(m.id, m.op, 'end');
    } catch (e) {
      trace.mark(m.id, m.op, 'error', { error: e.message });
      if (enhanced && p && pages.has(m.tab)) { try { await p.frames.feedbackFinish(notices); } catch { /* navigated/closed */ } }
      // Native click returns before window.close tears down the view. CDP
      // can lose its mouse-up reply first. Wait for the opener's separate
      // authoritative Target event; a disconnect alone is still an error.
      if (await closedPopupClick(m.op, e, popupClosures.get(m.tab))) {
        trace.mark(m.id, m.op, 'popup.close.confirmed', { tab: m.tab });
        send({ type: 'reply', id: m.id, ok: true, result: { page: { url: 'about:blank', title: '标签已关闭', navigated: false } } });
      }
      else send({ type: 'reply', id: m.id, ok: false, code: e.code || 'failed', error: e.message });
    }
  };
  const commands = [];
  let scenario = 'setup';
  const cli = (...args) => new Promise((resolve, reject) => {
    const full = ['browser', '--workspace', ws.id, ...args];
    const proc = spawn(loomd, full, { env });
    let stdout = '', stderr = '';
    const timer = setTimeout(() => proc.kill('SIGTERM'), 45000);
    proc.stdout.on('data', b => { stdout += b; }); proc.stderr.on('data', b => { stderr += b; }); proc.on('error', reject);
    proc.on('close', code => { clearTimeout(timer); const row = { scenario, argv: ['loomd', ...full], code, stdout, stderr, bytes: Buffer.byteLength(stdout + stderr) }; commands.push(row); fs.appendFileSync(path.join(output, 'commands.jsonl'), JSON.stringify(row) + '\n'); resolve({ code, out: stdout + stderr }); });
  });
  await cli('open', origin);
  const shots = async name => {
    const p = pages.get(currentTab);
    for (const width of [1280, 900]) { await p.send('Emulation.setDeviceMetricsOverride', { width, height: 900, deviceScaleFactor: 1, mobile: false }); await sleep(50); const img = await p.send('Page.captureScreenshot', { format: 'png' }); fs.writeFileSync(path.join(output, `${name}-${width}.png`), Buffer.from(img.data, 'base64')); }
    await p.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  };
  const results = await runTasks({ cli, origin, project, shots, setScenario: s => { scenario = s; }, args: argv });
  for (const r of results) { const rows = commands.filter(x => x.scenario === r.scenario); r.commands = rows.length; r.bytes = rows.reduce((n, x) => n + x.bytes, 0); r.failures = rows.filter(x => x.code !== 0).length; }
  fs.writeFileSync(path.join(output, 'results.json'), JSON.stringify(results, null, 2));
  const grouped = [];
  for (const lib of ['arco', 'semi', 'ant']) for (let task = 1; task <= (lib === 'ant' ? 12 : 8); task++) { const rows = results.filter(x => x.lib === lib && x.task === task); if (!rows.length) continue; grouped.push({ lib, task, ok: rows.every(x => x.ok), commands: rows.reduce((n, x) => n + x.commands, 0), bytes: rows.reduce((n, x) => n + x.bytes, 0), failures: rows.reduce((n, x) => n + x.failures, 0), reasons: rows.filter(x => !x.ok).map(x => x.scenario + ': ' + x.reason) }); }
  fs.writeFileSync(path.join(output, 'summary.json'), JSON.stringify(grouped, null, 2));
  fs.writeFileSync(path.join(output, 'summary.md'), '| 库 | 任务 | 成功 | 命令 | 输出字节 | CLI 失败 |\n|---|---|---|---:|---:|---:|\n' + grouped.map(x => `| ${x.lib} | ${x.task} | ${x.ok ? '是' : '否'} | ${x.commands} | ${x.bytes} | ${x.failures} |`).join('\n') + '\n');
  console.log(JSON.stringify(grouped, null, 2));
} finally {
  clearInterval(beat); if (host) host.close();
  for (const p of pages.values()) await p.close();
  run('shutdown'); await new Promise(resolve => srv.close(resolve));
}

async function key(p, chord) {
  const parts = chord.split('+'), key = parts.pop();
  const modifiers = (parts.includes('Control') ? 2 : 0) | (parts.includes('Meta') ? 4 : 0) | (parts.includes('Shift') ? 8 : 0) | (parts.includes('Alt') ? 1 : 0);
  const codes = { Enter: 13, Tab: 9, Escape: 27, Backspace: 8, ArrowDown: 40, ArrowUp: 38, ArrowLeft: 37, ArrowRight: 39, Home: 36, End: 35, Space: 32 };
  const code = key.length === 1 ? 'Key' + key.toUpperCase() : key;
  for (const type of ['keyDown', 'keyUp']) await p.send('Input.dispatchKeyEvent', { type, key: key === 'Space' ? ' ' : key, code, windowsVirtualKeyCode: codes[key] || key.toUpperCase().charCodeAt(0), modifiers, ...(type === 'keyDown' && key === 'Enter' ? { text: '\r' } : {}) });
}
