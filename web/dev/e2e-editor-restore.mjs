#!/usr/bin/env node
// Real loomd + Argo's own openvscode-server + headless Chromium, private
// HOME/XDG (installVSCode from the pinned tarball). Editor state across
// rebuilds (backlog 2026-11-05 editor):
//
//   E-01  the files a tab had open come back after a page reload, after a
//         network drop followed by a reload, and the page still reaches its
//         own iframe after loomd restarts (connection sequence continues).
//   E-02  hidden iframes beyond 3, or idle, are unloaded with their extension
//         hosts (numbers printed as E02_NUMBERS), and come back as they were.
//   E-07  after the editor server restarts, the open editor reloads by itself
//         (no 「无法重新连接」) and keeps its files and an unsaved buffer.
//   E-09  the user edits a file while an Agent writes it: Argo says so in the
//         editor bar and in VS Code, and offers the comparison. BG95-01: our
//         own autosaves of a BOM or GBK file are not reported.
//   FT12-01  a compile error Loom parsed from a terminal block offers
//         「让 Agent 修」 and 「在终端里查看产生它的命令」 in VS Code's quick fix
//         menu; the latter selects that block in the Argo terminal.
//
//   LOOM_VSCODE_TARBALL=/tmp/ovs/openvscode-server-v1.109.5-linux-x64.tar.gz \
//     node web/dev/e2e-editor-restore.mjs [--loomd <path>] [--shots DIR]
//   LOOM_VSCODE_DATA_SEED=<dir> node web/dev/e2e-editor-restore.mjs   (offline, see e2e-args.mjs)
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import net from 'node:net';
import { spawn, execFileSync } from 'node:child_process';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { runMarker, trackTestEnv, loomdBinary, installVSCode, recordOwned, stopOwned, opt } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const SHOTS = opt(argv, '--shots', null);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-editor-restore-'));
const env = { ...runMarker(), PATH: safePath(), SHELL: '/bin/bash', LANG: 'C.UTF-8' };
for (const [k, d] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_CACHE_HOME: 'cache', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_RUNTIME_DIR: 'runtime', TMPDIR: 'tmp' })) {
  env[k] = path.join(base, d); fs.mkdirSync(env[k], { recursive: true, mode: 0o700 });
}
trackTestEnv(env);
// FT12-01: a fake `go` whose build prints one compiler error (no real Go).
const fakeBin = path.join(base, 'bin'); fs.mkdirSync(fakeBin);
fs.writeFileSync(path.join(fakeBin, 'go'), '#!/bin/sh\necho "a.go:3:6: undefined: missingThing"\nexit 1\n', { mode: 0o755 });
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'), { recursive: true });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, ext: false, profiles: [] }));
const loomd = loomdBinary(argv);
installVSCode(loomd, env); // or offline from LOOM_VSCODE_DATA_SEED (e2e-args.mjs)
const INSTALL = fs.readdirSync(path.join(env.XDG_DATA_HOME, 'loom', 'vscode')).map((d) => path.join(env.XDG_DATA_HOME, 'loom', 'vscode', d)).find((d) => fs.statSync(d).isDirectory());
const repos = [];
for (const n of ['r1', 'r2', 'r3', 'r4']) {
  const repo = path.join(base, n); fs.mkdirSync(repo);
  for (const f of ['a.go', 'b.go', 'c.go', 'd.go']) fs.writeFileSync(path.join(repo, f), `package ${n}\n\nfunc ${f[0]}() {}\n`);
  execFileSync('git', ['init', '-q', repo], { env });
  repos.push(repo);
}
// BG95-01: a UTF-8 file with a BOM and a GBK one (plain text in r1 is GBK).
const BOM = Buffer.from([0xef, 0xbb, 0xbf]), GBK_ZW = Buffer.from([0xd6, 0xd0, 0xce, 0xc4]); // 中文
fs.writeFileSync(path.join(repos[0], 'bom.go'), Buffer.concat([BOM, Buffer.from('package r1\n')]));
fs.writeFileSync(path.join(repos[0], 'gbk.txt'), Buffer.concat([GBK_ZW, Buffer.from('\n')]));
fs.mkdirSync(path.join(repos[0], '.vscode'));
fs.writeFileSync(path.join(repos[0], '.vscode', 'settings.json'), JSON.stringify({ '[plaintext]': { 'files.encoding': 'gbk' } }));

const results = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); }
async function until(fn, what, timeout = 60000) {
  const end = Date.now() + timeout;
  let last;
  while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = String(e); } await sleep(150); }
  throw new Error('等待超时：' + what + '（' + JSON.stringify(last) + '）');
}
const vlog = () => { try { return fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom/vscode/vscode.log'), 'utf8'); } catch { return ''; } };
const launched = () => (vlog().match(/Launched Extension Host Process/g) || []).length;
// Extension hosts and their RSS: processes running from the private install.
function extHosts() {
  const out = [];
  for (const pid of fs.readdirSync('/proc').filter((x) => /^\d+$/.test(x))) {
    try {
      const cmd = fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8');
      if (!cmd.includes(INSTALL) || !/--type=extensionHost/.test(cmd)) continue;
      out.push(Math.round(+(fs.readFileSync(`/proc/${pid}/status`, 'utf8').match(/VmRSS:\s+(\d+)/)?.[1] || 0) / 1024));
    } catch { /* gone */ }
  }
  return out;
}

const port = await freePort();
const serveLog = fs.openSync(path.join(base, 'serve.log'), 'a');
const startServe = () => spawn(loomd, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serveLog, serveLog] });
let token, api, chrome, page, ws, failed = null;
// A proxy the test can cut, standing in for the Mac tunnel.
const sockets = new Set();
let linkUp = true;
const proxy = net.createServer((c) => {
  if (!linkUp) { c.destroy(); return; }
  const u = net.connect(port, '127.0.0.1');
  sockets.add(c); sockets.add(u);
  c.pipe(u); u.pipe(c);
  const end = () => { c.destroy(); u.destroy(); sockets.delete(c); sockets.delete(u); };
  c.on('error', end); u.on('error', end); c.on('close', end); u.on('close', end);
});
await new Promise((r) => proxy.listen(0, '127.0.0.1', r));
const PAGE = `http://127.0.0.1:${proxy.address().port}`;
const ev = (js) => page.evaluate(js);
const frameDoc = `document.querySelector('.code-frame:not([hidden]) iframe')?.contentDocument`;
const editorTabs = () => ev(`[...(${frameDoc}?.querySelectorAll('.tab .label-name') || [])].map((e) => e.textContent).sort()`);
const openFile = (repo, file) => ev(`(async () => { (await import('/js/util.js')).bus.emit('open-path', { ctx: ${JSON.stringify('root:' + repo)}, path: ${JSON.stringify(path.join(repo, file))}, line: 1, column: 1 }); })()`);
const activeIs = (file) => ev(`${frameDoc}?.querySelector('.tab.active .label-name')?.textContent === ${JSON.stringify(file)}`);
// Type into the shown editor: focus Monaco's own input element (a click from
// CDP does not reliably move focus into the iframe) and wait until it shows.
async function typeInEditor(text) { // '' only focuses
  const input = `.editor-group-container.active .monaco-editor .native-edit-context, .editor-group-container.active .monaco-editor textarea.inputarea`;
  await until(() => ev(`!!${frameDoc}?.querySelector(${JSON.stringify(input)})`), '编辑区');
  await sleep(300);
  await ev(`(() => { const f = document.querySelector('.code-frame:not([hidden]) iframe'); f.focus(); f.contentDocument.querySelector(${JSON.stringify(input)}).focus(); })()`);
  if (!text) return;
  await page.send('Input.insertText', { text });
  const mark = text.trim().split('\n')[0];
  // Monaco renders spaces as U+00A0.
  await until(() => ev(`${frameDoc}?.querySelector('.editor-group-container.active .monaco-editor .view-lines')?.textContent.replace(/\u00a0/g, ' ').includes(${JSON.stringify(mark)})`), '输入进了编辑器');
}
const bridgeOnline = () => ev(`!!__loom.code.source()?.window`);
// VS Code keeps a workspace's editor list in IndexedDB (same origin as the
// page, key memento/workbench.parts.editor) and writes it about 5 s after a
// change; a reload before that write restores the previous list. Tests wait
// for the write instead of sleeping.
const stateHas = (name) => ev(`(async () => {
  for (const d of await indexedDB.databases()) {
    if (!/vscode-web-state-db/.test(d.name || '') || /global/.test(d.name)) continue; // the workspace's own database
    const db = await new Promise((ok, no) => { const q = indexedDB.open(d.name); q.onsuccess = () => ok(q.result); q.onerror = no; });
    try {
      for (const s of db.objectStoreNames) {
        const v = await new Promise((ok) => { const q = db.transaction(s).objectStore(s).get('memento/workbench.parts.editor'); q.onsuccess = () => ok(q.result); q.onerror = () => ok(null); });
        if (typeof v === 'string' && v.includes(${JSON.stringify(name)})) return true;
      }
    } finally { db.close(); }
  }
  return false;
})()`);
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
}
async function boot() {
  await page.send('Page.navigate', { url: `${PAGE}/?t=${encodeURIComponent(token)}` });
  await until(() => ev(`document.documentElement?.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`), '页面就绪');
}
async function reloadPage() {
  await page.send('Page.reload', {});
  await until(() => ev(`document.documentElement?.dataset.ready === '1'`), '重载后页面就绪');
}

try {
  startServe();
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')), 'token');
  token = execFileSync(loomd, ['token'], { env, encoding: 'utf8' }).trim();
  const auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  api = async (p, body, method) => {
    const r = await fetch(`http://127.0.0.1:${port}${p}`, { method: method || (body === undefined ? 'GET' : 'POST'), headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    if (!r.ok) throw new Error(p + ' ' + r.status + ' ' + await r.text());
    return r.json();
  };
  await until(() => api('/api/health'), 'health');
  ws = await createProjectFixture(api, 'editor-restore', repos);
  chrome = await launchChrome([], env);
  page = await connectPage(chrome.port);
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1600, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true }); // typing into the workbench needs a focused page
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    localStorage.setItem('loom.lastWs', JSON.stringify(${JSON.stringify(ws.id)}));
  ` });
  await boot();

  console.log('E-01 1. 重新加载页面：已打开的文件还在');
  const r1 = repos[0];
  for (const f of ['a.go', 'b.go', 'c.go']) { await openFile(r1, f); await until(() => activeIs(f), '打开 ' + f, 90000); }
  const opened = await editorTabs();
  ok(JSON.stringify(opened) === '["a.go","b.go","c.go"]', `打开了 3 个文件：${opened}`);
  const t0 = Date.now();
  await until(() => stateHas('c.go'), 'VS Code 把已打开的编辑器写进浏览器存储', 60000);
  console.log(`  · VS Code 在打开最后一个文件 ${Date.now() - t0} ms 后写入编辑器状态`);
  const l0 = launched();
  const url0 = await ev(`document.querySelector('.code-frame:not([hidden]) iframe').src`);
  await reloadPage();
  await until(() => ev(`!!document.querySelector('.code-frame:not([hidden]) iframe')?.src`), '重载后 iframe');
  const url1 = await ev(`document.querySelector('.code-frame:not([hidden]) iframe').src`);
  const lock = await ev(`__loom.code.seedLock()`);
  const lockWait = lock.at - lock.requestedAt;
  // Module download/parse precedes the request on a shared host. The lock's
  // acquisition latency is measured from the actual native request.
  ok(lock.owned && lockWait >= 0 && lockWait < 500, `重载后请求种子锁 ${Math.round(lockWait)} ms 内获得（不拖慢第一次打开）：${JSON.stringify({lock, requested:lock.requestedAt, nav:await ev('performance.timeOrigin')})}`);
  ok(url0 === url1, `重载后 iframe 打开同一个 workspace URI（${url0 === url1 ? '相同' : url0 + ' → ' + url1}）`);
  await until(async () => JSON.stringify(await editorTabs()) === '["a.go","b.go","c.go"]', '重载后恢复 3 个文件', 60000);
  ok(true, '页面重载后 VS Code 恢复同样的 3 个文件');
  await until(bridgeOnline, '重载后页面找到自己 iframe 的连接');
  await openFile(r1, 'd.go');
  await until(() => activeIs('d.go'), '重载后经 bridge 打开 d.go', 60000);
  ok(launched() - l0 === 1, `重载只新起 1 个扩展宿主（${launched() - l0}）`);
  await shot('e01-after-reload');

  console.log('E-01 2. 断网 5 秒再重载：旧连接还挂着，页面不会认错');
  await until(() => stateHas('d.go'), 'd.go 写进编辑器状态', 60000);
  linkUp = false; for (const s of sockets) s.destroy(); sockets.clear();
  await sleep(5000); linkUp = true;
  await reloadPage();
  await until(async () => JSON.stringify(await editorTabs()) === '["a.go","b.go","c.go","d.go"]', '断网重载后恢复 4 个文件', 90000);
  ok(true, '断网后重载恢复 4 个文件');
  await until(bridgeOnline, '断网重载后连接就绪');
  const own = await ev(`__loom.code.source().window`);
  // Close d.go through the page's bridge target: it must land in the visible iframe.
  await openFile(r1, 'a.go');
  await until(() => activeIs('a.go'), '断网重载后打开请求到达可见 iframe（不是挂着的旧连接）', 60000);
  ok(!!own, `页面连到的是新连接 ${own}`);

  console.log('E-01 3. Argo 重启：页面保留 iframe，仍能打开文件');
  const owned = recordOwned(env);
  execFileSync(loomd, ['stop'], { env, timeout: 30000 });
  startServe();
  await until(() => api('/api/health'), 'Argo 重新起来');
  await until(bridgeOnline, 'Argo 重启后扩展重新连上、页面认出自己的连接', 60000);
  await openFile(r1, 'b.go');
  await until(() => activeIs('b.go'), 'Argo 重启后打开 b.go', 60000);
  ok(true, 'Argo 重启后页面仍能经 bridge 打开文件');
  void owned;

  console.log('E-02 隐藏的编辑器卸载：扩展宿主数量与内存（同一页面，先关掉卸载再打开）');
  const chromeRSS = () => {
    let kb = 0;
    for (const pid of fs.readdirSync('/proc').filter((x) => /^\d+$/.test(x))) {
      try { if (/chrome/.test(fs.readFileSync(`/proc/${pid}/cmdline`, 'utf8'))) kb += +(fs.readFileSync(`/proc/${pid}/status`, 'utf8').match(/VmRSS:\s+(\d+)/)?.[1] || 0); } catch { /* gone */ }
    }
    return Math.round(kb / 1024);
  };
  const live = () => ev(`[...document.querySelectorAll('.code-frame iframe')].filter((f) => f.src.includes('/vscode/')).length`);
  const showRepo = async (r, file) => {
    await ev(`(() => { __loom.code.selectRoot('root:' + ${JSON.stringify(r)}, ${JSON.stringify(r)}); __loom.code.show(); })()`);
    await openFile(r, file);
    await until(() => activeIs(file), `${path.basename(r)} 打开 ${file}`, 90000);
  };
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 12 })`); // before: nothing is unloaded
  for (const r of repos.slice(1)) await showRepo(r, 'a.go');
  await sleep(8000);
  const before = { frames: await live(), hosts: extHosts(), chrome: chromeRSS() };
  // Step 2's network drop left one host waiting for its 3 h reconnection
  // grace time (no page owns it any more); it is counted apart.
  const orphan = before.hosts.length - before.frames;
  ok(before.frames === 4 && orphan >= 0, `关闭卸载时 4 个标签 = ${before.frames} 个 iframe、${before.hosts.length} 个扩展宿主（其中 ${orphan} 个是断网留下的；共 ${before.hosts.reduce((a, b) => a + b, 0)} MB），Chromium ${before.chrome} MB`);
  // Production keeps 3 hidden clean ones (shown + 3 = all 4 here); 2 shows the cap.
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 2 })`);
  await until(async () => (await live()) === 3, '隐藏的干净编辑器超过 2 个时卸载最久没看的');
  await until(() => extHosts().length === 3 + orphan, '扩展宿主随之退出', 30000);
  await sleep(8000);
  const capped = { frames: await live(), hosts: extHosts(), chrome: chromeRSS() };
  ok(true, `隐藏上限 2：${capped.frames} 个 iframe、${capped.hosts.length} 个扩展宿主（${capped.hosts.reduce((a, b) => a + b, 0)} MB），Chromium ${capped.chrome} MB`);
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 1500, maxHidden: 3 })`);
  await until(async () => (await live()) === 1, '空闲后只剩显示中的一个', 30000);
  await until(() => extHosts().length === 1 + orphan, '只剩 1 个扩展宿主', 30000);
  await sleep(8000);
  const idle = { frames: await live(), hosts: extHosts(), chrome: chromeRSS() };
  ok(true, `空闲后：${idle.frames} 个 iframe、${idle.hosts.length} 个扩展宿主（${idle.hosts.reduce((a, b) => a + b, 0)} MB），Chromium ${idle.chrome} MB`);
  await ev(`__loom.code.setUnloadPolicy({ idleMs: 3600000, maxHidden: 3 })`);
  await ev(`(() => { __loom.code.selectRoot('root:' + ${JSON.stringify(r1)}, ${JSON.stringify(r1)}); __loom.code.show(); })()`);
  await until(async () => JSON.stringify(await editorTabs()) === '["a.go","b.go","c.go","d.go"]', '卸载过的 r1 再显示时恢复 4 个文件', 90000);
  ok(true, '卸载过的标签再显示时恢复原来的 4 个文件');
  console.log('E02_NUMBERS ' + JSON.stringify({ orphan, before, capped, idle }));

  console.log('E-07 编辑器服务重启：已打开的编辑器自动重载，不卡在「无法重新连接」');
  // An edit made just before must survive too (saved by autosave, or
  // restored from VS Code's backup when the save could not happen).
  await openFile(r1, 'a.go'); await until(() => activeIs('a.go'), 'a.go 激活');
  await typeInEditor('// UNSAVED\n');
  await sleep(3000); // autosave (1 s) or VS Code's backup
  const frameBefore = await ev(`(window.__e07Frame = document.querySelector('.code-frame:not([hidden]) iframe'), true)`);
  void frameBefore;
  execFileSync(loomd, ['vscode', 'stop'], { env, timeout: 30000 });
  // The workbench's own reconnect attempts reach loomd, which starts the
  // server again and tells the page; the page reloads that iframe.
  await until(() => ev(`document.querySelector('.code-frame:not([hidden]) iframe') !== window.__e07Frame`), '页面换了一个新 iframe', 90000);
  await until(async () => JSON.stringify(await editorTabs()) === '["a.go","b.go","c.go","d.go"]', '重载后 4 个文件都在', 90000);
  ok(true, '服务重启后页面自动重载编辑器，4 个文件都在');
  ok(!(await ev(`!!${frameDoc}?.querySelector('.monaco-dialog-box')`)), '没有 VS Code 的「无法重新连接」对话框');
  await openFile(r1, 'a.go'); await until(() => activeIs('a.go'), 'a.go 再次激活');
  await until(() => ev(`${frameDoc}?.querySelector('.monaco-editor .view-lines')?.textContent.includes('UNSAVED')`), '重启前的改动还在', 30000);
  ok(true, '重启前刚做的改动没有丢');
  await until(() => extHosts().length >= 1, '新 server 下的扩展宿主', 30000);
  ok(true, `新 server 下有扩展宿主在运行（${extHosts().length} 个）`);


  console.log('BG95-01 带 BOM、GBK 编码的文件开着自动保存连续输入：不误报「都改了」');
  const conflictChip = `document.querySelector('.code-bar .code-conflict')`;
  const vsWarnings = () => ev(`[...(${frameDoc}?.querySelectorAll('.notifications-toasts .notification-list-item-message') || [])].map((n) => n.textContent).join(' | ')`);
  for (const [file, head] of [['bom.go', BOM], ['gbk.txt', GBK_ZW]]) {
    await openFile(r1, file); await until(() => activeIs(file), `${file} 激活`);
    await typeInEditor(' ');
    // Our own autosave reported while the user types on: after each save,
    // type again, then write the same bytes back with the same mtime (the
    // watcher reports our own write again, and VS Code's next save does not
    // call the file newer). Measured: unaided, the report comes 70–150 ms
    // after onDidSave and only sometimes finds the buffer dirty.
    let seen = '';
    const look = async () => { if (!seen && ((await ev(`!!${conflictChip}`)) || /Agent/.test(await vsWarnings()))) seen = `${await ev(`${conflictChip}?.textContent`)} ${await vsWarnings()}`; };
    const onDisk = () => fs.readFileSync(path.join(r1, file));
    for (let i = 0; i < 3; i++) {
      await page.send('Input.insertText', { text: `T${i}` });
      await until(() => onDisk().includes(Buffer.from(`T${i}`)), `${file} 自动保存了 T${i}`, 10000);
      await page.send('Input.insertText', { text: 'u' });
      await sleep(150); // dirty again; autosave hides the tab's dirty mark
      const st = fs.statSync(path.join(r1, file));
      fs.writeFileSync(path.join(r1, file), onDisk());
      fs.utimesSync(path.join(r1, file), st.atime, st.mtime); // VS Code's etag is mtime + size
      for (const t0 = Date.now(); Date.now() - t0 < 800;) { await look(); await sleep(50); }
    }
    await until(() => onDisk().includes(Buffer.from('T2u')), `${file} 最后一次自动保存`, 10000);
    const bytes = onDisk();
    ok((file === 'bom.go' ? bytes.subarray(0, 3).equals(head) : bytes.includes(head)), `${file} 自动保存了，写盘仍保留 ${file === 'bom.go' ? 'BOM' : 'GBK 编码'}`);
    ok(!seen, `${file} 自己的自动保存在继续输入时被报告，也没有冲突提示${seen ? '：' + seen : ''}`);
  }

  console.log('E-09 你和 Agent 同时改了一个文件：说清楚，给对比，不让 Agent 的改动被一键覆盖');
  const conflictFile = path.join(r1, 'c.go');
  await openFile(r1, 'c.go'); await until(() => activeIs('c.go'), 'c.go 激活');
  await typeInEditor('// USER EDIT\n');
  const agentText = 'package r1\n\n// AGENT EDIT\nfunc c() { return }\n';
  fs.writeFileSync(conflictFile, agentText); // the Agent writes before autosave (1 s) runs
  const chip = `document.querySelector('.code-bar .code-conflict')`;
  await until(() => ev(`${chip}?.textContent.includes('c.go')`), '编辑器栏指出冲突的文件', 20000);
  ok((await ev(`${chip}.textContent`)).includes('都改了'), `编辑器栏：${await ev(`${chip}.textContent`)}`);
  ok(fs.readFileSync(conflictFile, 'utf8') === agentText, '磁盘上仍是 Agent 的版本（自动保存没有覆盖它）');
  const warn = () => ev(`[...(${frameDoc}?.querySelectorAll('.notifications-toasts .notification-list-item-message') || [])].map((n) => n.textContent).join(' | ')`);
  await until(async () => /Agent/.test(await warn()), 'VS Code 里也说明是 Agent 改了磁盘', 20000);
  ok(/覆盖/.test(await warn()), `VS Code 提示写明「覆盖」会丢掉 Agent 的改动：${await warn()}`);
  await ev(`${chip}.click()`);
  await until(() => ev(`!!${frameDoc}?.querySelector('.monaco-diff-editor')`), '点击后打开「你的版本 ↔ 磁盘」对比', 20000);
  await until(() => ev(`[...${frameDoc}.querySelectorAll('.monaco-diff-editor .view-lines')].some((e) => e.textContent.replace(/\u00a0/g, ' ').includes('AGENT EDIT')) && [...${frameDoc}.querySelectorAll('.monaco-diff-editor .view-lines')].some((e) => e.textContent.replace(/\u00a0/g, ' ').includes('USER EDIT'))`), '对比两边分别是 Agent 的磁盘版本和你的版本', 20000);
  ok(true, '对比两边分别是 Agent 的磁盘版本和你的未保存版本');
  await shot('e09-conflict');

  console.log('FT12-01 问题面板里的编译错误：「让 Agent 修」和「查看产生它的命令」');
  const shell = await api(`/api/terminals`, { ws: ws.id, cwd: r1, context: 'root:' + r1, cols: 100, rows: 30 });
  await ev(`(__loom.term.adoptTerminal(${JSON.stringify(shell)}, { placement: 'tab', focus: true }), true)`);
  await until(() => ev(`!!__loom.term.paneOf(${JSON.stringify(shell.id)})`), 'shell 窗格');
  await sleep(1500); // the integrated prompt
  // By absolute path: the integrated login shell rebuilds PATH from the profile.
  await api(`/api/terminals/${shell.id}/input`, { data: path.join(fakeBin, 'go') + ' build ./...\r' });
  await until(() => ev(`(__loom.term.paneOf(${JSON.stringify(shell.id)})?.blocks?.targets().length || 0) > 0`), '命令块', 30000);
  await openFile(r1, 'a.go'); await until(() => activeIs('a.go'), 'a.go 激活');
  await until(() => ev(`[...(${frameDoc}?.querySelectorAll('.squiggly-error') || [])].length > 0`), 'a.go 里出现 Argo 解析的错误', 30000);
  await ev(`(__loom.bus.emit('open-path', { ctx: ${JSON.stringify('root:' + r1)}, path: ${JSON.stringify(path.join(r1, 'a.go'))}, line: 3, column: 7 }), true)`);
  await sleep(800);
  await typeInEditor(''); // focus only
  // VS Code chooses its modifier from the renderer platform; WPE identifies as Macintosh.
  const quickFixModifier = await ev(`${frameDoc}.defaultView.navigator.userAgent.includes('Macintosh') ? 4 : 2`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: '.', code: 'Period', windowsVirtualKeyCode: 190, modifiers: quickFixModifier });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: '.', code: 'Period', windowsVirtualKeyCode: 190, modifiers: quickFixModifier });
  const fixes = await until(() => ev(`(() => { const t = [...(${frameDoc}?.querySelectorAll('.action-widget .action-label, .action-widget .monaco-list-row') || [])].map((e) => e.textContent); return t.length ? t : null; })()`), '快速修复菜单', 20000);
  ok(fixes.some((t) => t.includes('让 Agent 修这个错误')) && fixes.some((t) => t.includes('在终端里查看产生它的命令')), `快速修复菜单：${fixes.slice(0, 4).join(' / ')}`);
  await shot('ft12-quickfix');
  await ev(`[...${frameDoc}.querySelectorAll('.action-widget .monaco-list-row')].find((e) => e.textContent.includes('在终端里查看产生它的命令')).dispatchEvent(new MouseEvent('mousedown', { bubbles: true }))`);
  await ev(`[...(${frameDoc}.querySelectorAll('.action-widget .monaco-list-row') || [])].find((e) => e.textContent.includes('在终端里查看产生它的命令'))?.click()`).catch(() => {});
  await until(() => ev(`__loom.term.focusedPane()?.id === ${JSON.stringify(shell.id)} && __loom.term.paneOf(${JSON.stringify(shell.id)}).blocks.sel !== null`), '回到那个终端并选中命令块', 20000);
  ok(true, '「在终端里查看产生它的命令」切到终端并选中那条命令块');
  console.log(`E2E（editor restore）通过（${results.length} 项断言）`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  console.error(vlog().split('\n').filter((l) => !/open-vsx|grace-time\]/.test(l)).slice(-25).join('\n'));
  console.error('ext hosts', extHosts());
} finally {
  try { page?.close(); } catch {}
  try { await chrome?.close(); } catch {}
  try { execFileSync(loomd, ['vscode', 'stop'], { env, timeout: 30000 }); } catch {}
  try { execFileSync(loomd, ['stop'], { env, timeout: 30000 }); } catch {}
  proxy.close();
  const left = await stopOwned(recordOwned(env), env);
  if (left.length) { console.error('残留进程', left); failed ||= new Error('残留进程'); }
  fs.rmSync(base, { recursive: true, force: true });
  if (failed) process.exit(1);
}
