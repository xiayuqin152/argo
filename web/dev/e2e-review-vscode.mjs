#!/usr/bin/env node
// Real VS Code fixture for the unified review view (v1.28): the embedded
// loom-bridge in a private openvscode-server, driven through the Loom page.
// Private HOME/XDG, random loopback ports, disposable SDK extraction; no user
// VS Code, service, credential or live Codebase is touched.
//
//   node web/dev/e2e-review-vscode.mjs [--loomd <path>] [--shots <dir>]
//
// Needs LOOM_VSCODE_TARBALL (default /tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz);
// run-e2e.sh skips the script when it is missing.
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import path from 'node:path';
import os from 'node:os';
import net from 'node:net';
import { spawn, execFileSync } from 'node:child_process';
import { once } from 'node:events';
import { fileURLToPath } from 'node:url';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { installVSCode, runMarker, trackTestEnv, loomdBinary, shotsDir, recordOwned, stopOwned } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const binary = loomdBinary(argv);
const shots = shotsDir(argv, '/tmp/loom-review-vscode');
const base = await fs.mkdtemp('/tmp/loom-review-vscode-');
const env = { ...runMarker(), PATH: safePath(), SHELL: '/bin/bash', LANG: 'C.UTF-8' };
for (const [key, dir] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime', XDG_CONFIG_DIRS: 'config-dirs', XDG_DATA_DIRS: 'data-dirs', TMPDIR: 'tmp' })) {
  env[key] = path.join(base, dir); await fs.mkdir(env[key], { recursive: true, mode: 0o700 });
}
trackTestEnv(env);
const config = path.join(env.XDG_CONFIG_HOME, 'loom');
await fs.mkdir(config, { recursive: true });
await fs.writeFile(path.join(config, 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [] }));

const repo = path.join(env.HOME, 'ok-repo');
await fs.mkdir(path.join(repo, 'src'), { recursive: true });
const git = (...a) => execFileSync('/usr/bin/git', a, { cwd: repo, env, stdio: 'pipe', encoding: 'utf8' });
git('init', '-q', '-b', 'main');
await fs.writeFile(path.join(repo, 'src/app.js'), 'export const value = 1;\n');
git('add', '-A');
git('-c', 'user.name=Fixture', '-c', 'user.email=f@example.com', 'commit', '-q', '-m', 'init');
await fs.writeFile(path.join(repo, 'src/app.js'), 'export const value = 2;\nexport const added = true;\n');

let daemon, chrome, page, code = 1;
try {
  // The pinned openvscode-server plus the zh-hans language pack VSIX, both
  // offline: without the VSIX VS Code would fetch it from the marketplace.
  installVSCode(binary, env);

  const port = await freePort();
  const url = `http://127.0.0.1:${port}`;
  daemon = spawn(binary, ['serve', '--port', String(port)], { env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  const logs = [];
  for (const s of [daemon.stdout, daemon.stderr]) s.on('data', (b) => logs.push(b.toString()));
  const token = await (async () => {
    for (let i = 0; i < 200; i++) { try { return (await fs.readFile(path.join(env.XDG_STATE_HOME, 'loom/token'), 'utf8')).trim(); } catch { await new Promise((r) => setTimeout(r, 100)); } }
    throw new Error('no argo token\n' + logs.join(''));
  })();
  const api = async (p, method = 'GET', body) => {
    const r = await fetch(url + p, { method, headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
    const data = await r.json();
    assert.equal(r.status, 200, `${p}: ${r.status} ${JSON.stringify(data)}`);
    return data;
  };
  for (let i = 0; i < 100; i++) { try { await api('/api/health'); break; } catch { await new Promise((r) => setTimeout(r, 100)); } }
  const ws = await createProjectFixture((p, b, m) => api(p, m, b), '审阅 fixture', [repo]);

  chrome = await launchChrome(['--headless=new', '--window-size=1440,920'], env);
  page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  const ev = (js) => page.evaluate(js);
  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const until = async (js, msg, timeout = 60000) => {
    const end = Date.now() + timeout; let last;
    while (Date.now() < end) { try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; } await sleep(120); }
    throw new Error(`等待超时：${msg}（${JSON.stringify(last)}）`);
  };
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const f = path.join(shots, `${name}.png`); await fs.writeFile(f, Buffer.from(r.data, 'base64')); console.log('  📷', f);
  };
  const nativeDoc = `document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument`;
  const nativeHas = (js) => `(() => { const d = ${nativeDoc}; return !!d && (${js}); })()`;
  const clickAt = async (x, y) => {
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount: 1 });
  };

  await page.send('Page.navigate', { url: `${url}/?t=${token}` });
  await until(`document.documentElement?.dataset.ready === '1'`, 'Argo 页面就绪');
  await ev(`(async()=>{await __loom.switchWorkspace(${JSON.stringify(ws.id)});(await import('/js/util.js')).bus.emit('open-path',{ctx:${JSON.stringify('root:' + repo)},path:${JSON.stringify(path.join(repo, 'src/app.js'))},line:1,column:1});})()`);
  await until(nativeHas(`!!d.querySelector('.monaco-workbench .part.editor')`), '原生 VS Code 工作台', 120000);
  await sleep(1500);
  // Open a real file in the native workbench first: that focuses the
  // workbench document deterministically, then ask its command palette for
  // the unified review entry.
  // The explorer renders its rows some time after the workbench appears
  // (seconds under load, on the baseline too): wait for the row.
  const appPoint = await until(`(() => { const d = ${nativeDoc}; const f = document.querySelector('.code-frame:not([hidden]) iframe'); const e = [...(d?.querySelectorAll('.part.sidebar .monaco-list-row') || [])].find((x) => x.textContent.includes('app.js')); if (!e) return null; const a = f.getBoundingClientRect(), b = e.getBoundingClientRect(); return {x: a.x + b.x + 20, y: a.y + b.y + b.height/2}; })()`, 'explorer app.js row', 30000);
  await clickAt(appPoint.x, appPoint.y);
  await until(nativeHas(`d.querySelector('.tab.active .label-name')?.textContent === 'app.js'`), '打开 app.js');
  // The page → bridge → extension entry is the same path the sidebar and
  // Agent buttons use. Retry it until the extension host is active: VS Code's
  // SCM container can be rendered before loom-bridge registers its view.
  let reviewShown = false;
  for (let i = 0; i < 30; i++) {
    await ev(`(async () => { const { sendToCode } = await import('/js/vsbridge.js'); sendToCode({ type: 'review', context: ${JSON.stringify('root:' + repo)}, mode: 'worktree', repo: ${JSON.stringify(repo)} }); })()`);
    await sleep(2000);
    // The header can exist while the extension is still connecting (welcome
    // text "正在连接 Loom…"). Only content proves the bridge delivered.
    if (await ev(nativeHas(`d.body.innerText.includes('对象：未提交改动')`))) { reviewShown = true; break; }
  }
  if (!reviewShown) {
    const scmActive = await ev(nativeHas(`(() => { const d = ${nativeDoc}; return [...d.querySelectorAll('.activitybar .action-item')].some((x) => x.classList.contains('checked') && /Source Control|源代码管理/.test((x.querySelector('a')?.getAttribute('aria-label') || x.title || ''))); })()`));
    if (!scmActive) {
      await ev(nativeHas(`(() => { const d = ${nativeDoc}; const e = [...d.querySelectorAll('.activitybar .action-item a.action-label')].find((x) => /Source Control|源代码管理/.test(x.getAttribute('aria-label') || x.title || '')); if (!e) return false; e.click(); return true; })()`));
    }
  }
  await until(nativeHas(`[...d.querySelectorAll('.pane-header')].some((x) => x.textContent.trim() === '审阅')`), '审阅 section', 60000);
  // VS Code may keep the contributed section collapsed. Click only when it is
  // actually collapsed (clicking an expanded header would hide the tree), and
  // retry while the view's first refresh completes.
  for (let i = 0; i < 10; i++) {
    if (await ev(nativeHas(`d.body.innerText.includes('对象：未提交改动')`))) break;
    const expanded = await ev(nativeHas(`(() => { const h = [...d.querySelectorAll('.pane-header')].find((x) => x.textContent.trim() === '审阅'); return h ? h.getAttribute('aria-expanded') : null; })()`));
    if (expanded === 'false') {
      await ev(nativeHas(`(() => { const d = ${nativeDoc}; const h = [...d.querySelectorAll('.pane-header')].find((x) => x.textContent.trim() === '审阅'); if (!h) return false; h.click(); return true; })()`));
    }
    await sleep(800);
  }
  await until(nativeHas(`d.body.innerText.includes('对象：未提交改动')`), '审阅视图', 60000);
  const text = await ev(nativeHas('d.body.innerText'));
  assert.match(text, /对象：未提交改动/);
  assert.match(text, /HEAD → 工作区/);
  assert.match(text, /1 个文件/);
  await shot('view');
  // Click the changed file row; the native diff opens with the object and
  // both ends in its title.
  const rowPoint = async (text) => ev(`(() => { const d = ${nativeDoc}; const f = document.querySelector('.code-frame:not([hidden]) iframe'); const h = [...d.querySelectorAll('.pane-header')].find((x) => /^审阅(过滤：|$)/.test(x.textContent.trim())); if (!h) return null; const e = [...h.parentElement.querySelectorAll('.monaco-list-row')].find((x) => x.textContent.trim() === ${JSON.stringify(text)} || x.textContent.includes(${JSON.stringify(text)})); if (!e) return null; const t = e.querySelector('.monaco-icon-label') || e; const a = f.getBoundingClientRect(), b = t.getBoundingClientRect(); return {x: a.x + b.x + Math.min(b.width - 4, 40), y: a.y + b.y + b.height/2}; })()`);
  const srcPoint = await rowPoint('src');
  assert.ok(srcPoint, 'src row missing');
  await clickAt(srcPoint.x, srcPoint.y);
  // Scope the wait to the review pane: the native Source Control list also
  // contains app.js and would otherwise satisfy a whole-document check.
  await until(nativeHas(`(() => { const d = ${nativeDoc}; const h = [...d.querySelectorAll('.pane-header')].find((x) => x.textContent.trim() === '审阅'); if (!h) return false; return [...h.parentElement.querySelectorAll('.monaco-list-row')].some((x) => x.textContent.includes('app.js')); })()`), 'expand src');
  const filePoint = await rowPoint('app.js');
  assert.ok(filePoint, 'file row missing');
  await clickAt(filePoint.x, filePoint.y);
  await until(nativeHas(`d.querySelector('.tab.active .label-name')?.textContent.includes('app.js')`), 'diff tab');
  await sleep(800);
  const tab = await ev(nativeHas(`d.querySelector('.tab.active .label-name')?.textContent`));
  assert.match(tab, /app\.js — 未提交改动/);
  await shot('diff');

  // WF-06: a file written outside VS Code (an Agent's shell command) shows up
  // in the visible review without a save or a manual refresh, and the list
  // stays on screen while it re-reads (no 「正在加载…」).
  const reviewText = `(() => { const d = ${nativeDoc}; const h = [...(d?.querySelectorAll('.pane-header') || [])].find((x) => x.textContent.trim() === '审阅'); return h ? h.parentElement.innerText : ''; })()`;
  const t0 = Date.now();
  await fs.writeFile(path.join(repo, 'src/gen.js'), 'export const generated = true;\n');
  let flashed = false, seen = '';
  while (Date.now() - t0 < 20000) {
    seen = await ev(reviewText);
    if (/正在加载/.test(seen)) flashed = true;
    if (/2 个文件/.test(seen)) break;
    await sleep(50);
  }
  assert.match(seen, /2 个文件/, 'review did not refresh after a write outside VS Code');
  assert.equal(flashed, false, 'automatic refresh showed a loading state');
  const refreshMs = Date.now() - t0;
  // RV-15: the keyboard goes to the next unviewed file, and marks one viewed
  // on the way, in the real workbench (the bindings must win over VS Code's
  // own defaults there).
  const chord = async (key, code, vk) => {
    for (const type of ['keyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, modifiers: 3, key, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  };
  await until(nativeHas(`d.querySelector('.tab.active .label-name')?.textContent.includes('app.js')`), 'app.js 的对比仍是当前标签');
  // Keys go to the focused element: put the focus into the diff editor
  // the way a user does, by clicking its text.
  const edPoint = await ev(`(() => { const d = ${nativeDoc}; const f = document.querySelector('.code-frame:not([hidden]) iframe'); const e = d.querySelector('.editor-instance .modified .view-lines') || d.querySelector('.editor-instance .view-lines'); if (!e) return null; const a = f.getBoundingClientRect(), b = e.getBoundingClientRect(); return {x: a.x + b.x + 30, y: a.y + b.y + 8}; })()`);
  assert.ok(edPoint, 'diff editor text missing');
  await clickAt(edPoint.x, edPoint.y);
  await sleep(300);
  await chord(']', 'BracketRight', 221);
  // gen.js is untracked: it opens as the plain file (no left side).
  await until(nativeHas(`/^gen\\.js/.test(d.querySelector('.tab.active .label-name')?.textContent || '')`), 'Ctrl+Alt+] 打开下一个未看文件 gen.js', 15000);
  console.log('  ✓ Ctrl+Alt+] →', await ev(`(() => { const d = ${nativeDoc}; return d.querySelector('.tab.active .label-name')?.textContent; })()`));
  await chord('v', 'KeyV', 86);
  await until(nativeHas(`/app\\.js — 未提交改动/.test(d.querySelector('.tab.active .label-name')?.textContent || '')`), 'Ctrl+Alt+V 标已看并回到 app.js', 15000);
  await until(`${reviewText}.includes('已看 1/2')`, '总计行显示已看 1/2', 15000);
  console.log('  ✓ Ctrl+Alt+V 标已看 gen.js 并打开 app.js，总计行「已看 1/2」');
  await shot('keyboard');
  console.log(`  ✓ 磁盘改动 ${refreshMs} ms 后出现在审阅视图（无加载态）`);
  await shot('refreshed');

  // RV-01: marking a file 已看 is a review point; 「上次审阅之后」 then lists
  // only what changed after it (gen.js and app.js were there before).
  const post = async (p, body) => {
    const r = await fetch(url + p, { method: 'POST', headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    const data = await r.json();
    assert.ok(r.status === 200 || r.status === 201, `${p}: ${r.status} ${JSON.stringify(data)}`);
    return data;
  };
  await post('/api/review/viewed', { ws: ws.id, repo, path: 'src/app.js', viewed: true });
  await fs.writeFile(path.join(repo, 'src/later.js'), 'export const later = 1;\n');
  await ev(`(async () => { const { sendToCode } = await import('/js/vsbridge.js'); sendToCode({ type: 'review', context: ${JSON.stringify('root:' + repo)}, mode: 'since', repo: ${JSON.stringify(repo)} }); })()`);
  seen = '';
  for (const t1 = Date.now(); Date.now() - t1 < 30000; await sleep(100)) {
    seen = await ev(reviewText);
    if (/对象：上次审阅之后/.test(seen) && /1 个文件/.test(seen)) break;
  }
  assert.match(seen, /对象：上次审阅之后/, 'since view did not open');
  assert.match(seen, /上次审阅（.*标已看）/);
  assert.match(seen, /1 个文件/, `since lists more than the change after the point: ${seen}`);
  console.log('  ✓ 标已看之后「上次审阅之后」只列出之后的 1 个文件');
  await shot('since');
  // BG1-12: refreshing the open since view while files change writes no git
  // objects (only git's empty blob, once): snapshots are taken at review
  // points and Agent starts, never per file list.
  const loose = async () => {
    let n = 0;
    for (const d of await fs.readdir(path.join(repo, '.git/objects'))) {
      if (/^[0-9a-f]{2}$/.test(d)) n += (await fs.readdir(path.join(repo, '.git/objects', d))).length;
    }
    return n;
  };
  const objects0 = await loose();
  for (let i = 0; i < 3; i++) {
    await fs.writeFile(path.join(repo, 'src/later.js'), `export const later = ${i + 2};\n`);
    await sleep(2500); // one automatic refresh each
  }
  assert.match(await ev(reviewText), /对象：上次审阅之后/);
  const grown = (await loose()) - objects0;
  assert.ok(grown <= 1, `refreshing the since view wrote ${grown} git objects`);
  console.log(`  ✓ 3 次自动刷新后仓库对象数 +${grown}（≤ 1：只有空 blob）`);
  // RV-05: a thread written outside the editor (an Agent's comment or
  // answer) shows up through the push, without a focus change or polling.
  // Let the refreshes the writes above started settle first: each of them
  // also re-reads the threads and would hide a missing push.
  await sleep(3000);
  assert.doesNotMatch(await ev(reviewText), /条未解决/);
  const t2 = Date.now();
  await post('/api/review/notes', { ws: ws.id, repo, path: 'src/app.js', startLine: 1, endLine: 1, body: '推送测试' });
  seen = '';
  while (Date.now() - t2 < 5000) {
    seen = await ev(reviewText);
    if (/1 条未解决/.test(seen)) break;
    await sleep(50);
  }
  assert.match(seen, /1 条未解决/, 'a thread written outside the view did not show up');
  console.log(`  ✓ 视图外新增的评论 ${Date.now() - t2} ms 后出现（推送，无轮询）`);
  // FT71-03: a thread sent with 让 Agent 改 says whether its lines changed
  // since; is:untouched (as the session pane's 「未改」 opens it) lists it
  // on any file, and it reads 「发出后已改动」 once the Agent edited them.
  const listed = await (await fetch(`${url}/api/review/notes?ws=${ws.id}&repo=${encodeURIComponent(repo)}`, { headers: { Authorization: `Bearer ${token}` } })).json();
  await post('/api/review/notes/send', { ws: ws.id, ids: listed.map((n) => n.id), mode: 'fix', requestId: 'e2e-touched', to: { run: 'run-x', name: 'Claude' } });
  await post('/api/review/notes/send/confirm', { ws: ws.id, requestId: 'e2e-touched' });
  const openSince = (filter) => ev(`(async () => { const { sendToCode } = await import('/js/vsbridge.js'); sendToCode({ type: 'review', context: ${JSON.stringify('root:' + repo)}, mode: 'since', repo: ${JSON.stringify(repo)}, filter: ${JSON.stringify(filter)} }); })()`);
  // A filter adds 「过滤：…」 to the view's header; read the rows' whole text
  // (the narrow view cuts them off on screen).
  const reviewRowsText = `(() => { const d = ${nativeDoc}; const h = [...(d?.querySelectorAll('.pane-header') || [])].find((x) => /^审阅(过滤：|$)/.test(x.textContent.trim())); return h ? [...h.parentElement.querySelectorAll('.monaco-list-row')].map((r) => r.textContent).join('\\n') : ''; })()`;
  await openSince('is:untouched');
  await until(`${reviewRowsText}.includes('发出后未改动')`, 'is:untouched 列出发出后未改动的评论', 15000);
  const src = await fs.readFile(path.join(repo, 'src/app.js'), 'utf8');
  await fs.writeFile(path.join(repo, 'src/app.js'), '// fixed by the Agent\n' + src.split('\n').slice(1).join('\n'));
  await openSince('app.js'); // a page open without a filter keeps the view's own
  await until(`${reviewRowsText}.includes('发出后已改动')`, '改了评论所在的行之后显示「发出后已改动」', 15000);
  console.log('  ✓ 让 Agent 改之后：未动 →「发出后未改动」（is:untouched 列出），改了第 1 行 →「发出后已改动」');
  await shot('touched');
  // FT174-01: an Agent at a workspace root reviews a repository it reached
  // by path, deeper than VS Code's git scan of the folder. The review opens
  // it in VS Code's git, so the diff's left side (a git: URI) has content.
  const inner = path.join(repo, 'deep/a/inner');
  await fs.mkdir(inner, { recursive: true });
  await fs.appendFile(path.join(repo, '.git/info/exclude'), 'deep/\n');
  const gitInner = (...a) => execFileSync('/usr/bin/git', a, { cwd: inner, env, stdio: 'pipe', encoding: 'utf8' });
  gitInner('init', '-q', '-b', 'main');
  await fs.writeFile(path.join(inner, 'inner.js'), 'export const before = "committed";\n');
  gitInner('add', '-A');
  gitInner('-c', 'user.name=Fixture', '-c', 'user.email=f@example.com', 'commit', '-q', '-m', 'init');
  await fs.writeFile(path.join(inner, 'inner.js'), 'export const before = "edited";\n');
  await ev(`(async () => { const { sendToCode } = await import('/js/vsbridge.js'); sendToCode({ type: 'review', context: ${JSON.stringify('root:' + repo)}, mode: 'worktree', repo: ${JSON.stringify(inner)}, filter: 'inner' }); })()`); // replaces the filter of the step above
  await until(`${reviewRowsText}.includes('inner.js')`, '嵌套仓库的改动列在审阅里', 30000);
  const innerPoint = await rowPoint('inner.js');
  assert.ok(innerPoint, 'inner.js row missing');
  await clickAt(innerPoint.x, innerPoint.y);
  await until(nativeHas(`d.querySelector('.tab.active .label-name')?.textContent.includes('inner.js')`), '打开嵌套仓库文件的对比', 15000);
  await until(nativeHas(`(d.querySelector('.editor-instance .original .view-lines')?.textContent || '').includes('committed')`), '对比左侧读出了提交里的内容', 15000);
  console.log('  ✓ 比扫描深度更深的嵌套仓库：对比左侧从 git 读到提交内容');
  await shot('nested-repo');
  assert.deepEqual(errors, []);
  console.log('真实 VS Code 审阅 fixture 通过');
  code = 0;
} catch (e) {
  console.error('E2E 失败：', e.message);
  try {
    const frames = await page.evaluate(`[...document.querySelectorAll('iframe')].map(f=>({cls:f.className,hidden:f.hidden,src:f.src,doc:!!f.contentDocument,parent:f.parentElement?.className,display:getComputedStyle(f.parentElement).display}))`);
    console.error('frames', JSON.stringify(frames));
    const labels = await page.evaluate(`(() => { const d = document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument; if (!d) return 'no doc'; return {activity: [...d.querySelectorAll('.activitybar a, .activitybar .action-label')].map(x=>x.getAttribute('aria-label')||x.title||x.textContent.trim()).filter(Boolean), sidebar: (d.querySelector('.part.sidebar')?.innerText||'').slice(0,1600), html: [...d.querySelectorAll('.pane-header')].map(x=>x.outerHTML.slice(0,300))}; })()`);
    console.error('labels', JSON.stringify(labels));
  } catch (err) { console.error('debug failed', err.message); }
  try { console.error('iframes', JSON.stringify(await ev(`[...document.querySelectorAll('iframe')].map(f=>({cls:f.className,hidden:f.hidden,src:f.src,doc:!!f.contentDocument,frame:f.parentElement?.className}))`))); console.error('source', JSON.stringify(await ev('__loom.code.source()'))); } catch {}
  try { const r = await page.send('Page.captureScreenshot', { format: 'png' }); await fs.writeFile(path.join(shots, 'failure.png'), Buffer.from(r.data, 'base64')); console.error('  📷', path.join(shots, 'failure.png')); } catch {}
  process.exitCode = 1;
} finally {
  // Close the page first: an open workbench reconnects when its server goes
  // away, and serve answers that with a new supervisor on demand (setsid,
  // outside every group signalled here). Then serve, so nothing starts one,
  // then VS Code. ptyd outlives serve by design; stopOwned ends it and
  // anything else carrying this run's XDG marker before the temp HOME goes.
  try { await chrome?.close(); } catch {}
  if (daemon && daemon.exitCode === null && daemon.signalCode === null) {
    const ended = once(daemon, 'exit');
    try { process.kill(-daemon.pid, 'SIGTERM'); } catch { /* exited */ }
    await ended;
  }
  try {
    execFileSync(binary, ['vscode', 'stop'], { env, encoding: 'utf8', stdio: 'pipe', timeout: 20000 });
  } catch (e) {
    console.error('argo vscode stop 失败：', String(e.stderr || e.message).trim());
    code = 1;
  }
  const left = await stopOwned(recordOwned(env), env);
  if (left.length) { console.error('残留进程', left); code = 1; }
  await fs.rm(base, { recursive: true, force: true }).catch(() => {});
  process.exitCode = code;
}
