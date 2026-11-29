#!/usr/bin/env node
// D39: the local Mac serve reports no `editor` capability, so the page must
// expose no editor entries; the normal dev machine (editor capability) keeps
// the right-hand VS Code pane. Uses only web/dev/mock.mjs fixtures.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const chrome = await launchChrome();
let failed = null;
const results = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); }
async function until(page, js, msg, timeout = 15000) {
  const end = Date.now() + timeout;
  let last;
  while (Date.now() < end) { try { last = await page.evaluate(js); if (last) return last; } catch (e) { last = String(e); } await sleep(100); }
  throw new Error('等待超时：' + msg + '（' + JSON.stringify(last) + '）');
}
async function runPhase(noEditor) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-editor-cap-'));
  const roots = seed(home);
  const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast', ...(noEditor ? ['--no-editor'] : [])], { stdio: ['ignore', 'pipe', 'inherit'] });
  const info = await new Promise((resolve, reject) => {
    mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const auth = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
  const api = async (p, body, method = 'GET') => {
    const r = await fetch(base + p, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
    const j = await r.json();
    if (!r.ok) throw new Error(p + ': ' + JSON.stringify(j));
    return j;
  };
  const ws = await createProjectFixture(async (p, body, method) => api(p, body, method), 'editor-cap', [roots.api], { focus: [roots.api] });
  const page = await connectPage(chrome.port);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' @ ' + (p.entry.url || '')); });
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `window.__posts=[]; window.webkit={messageHandlers:{loom:{postMessage:(m)=>window.__posts.push(m)}}};` });
  try {
    await page.send('Page.navigate', { url: `${base}/?t=${info.token}` });
    try {
      await until(page, `document.documentElement.dataset.ready === '1'`, '页面就绪');
    } catch (e) {
      console.error('ready debug', JSON.stringify(await page.evaluate(`({ready:document.documentElement.dataset.ready, body:(document.body?.innerText||'').slice(0,500), url:location.href})`)).slice(0,1500), errors);
      throw e;
    }
    const health = await api('/api/health');
    ok(health.capabilities.includes('editor') === !noEditor, (noEditor ? '本机 serve 不报 editor 能力' : '开发机 serve 报 editor 能力'));
    ok(await page.evaluate(`__loom.hasCap('editor') === ${!noEditor}`), '页面按 capability 切换');
    ok(await page.evaluate(`document.body.classList.contains('no-editor') === ${noEditor}`), noEditor ? '本机模式标记 no-editor' : '开发机模式不标记 no-editor');
    if (noEditor) {
      ok(await page.evaluate(`document.querySelector('#code').classList.contains('collapsed') === true`), '编辑器窗格收起');
      const codeBtnHidden = await page.evaluate(`(() => { const b = document.querySelector('.tabbar .icon-btn[aria-label="VS Code"]'); return !!b && b.hidden; })()`);
      ok(codeBtnHidden, '终端条不显示编辑器按钮');
      ok(await page.evaluate(`window.loom.command('toggleCode') === false`), '⌘B 编辑器命令不可执行');
      ok(await page.evaluate(`document.querySelectorAll('.code-frame iframe').length === 0`), '没有创建 VS Code iframe');
      ok(await page.evaluate(`window.loom.command('reviewChanges') === false`), '审阅命令不可执行');
      const file = path.join(roots.api, 'go.mod');
      await page.evaluate(`__loom.bus.emit('open-path', {ctx:'root:' + ${JSON.stringify(roots.api)}, path:${JSON.stringify(file)}})`);
      await sleep(200);
      ok(await page.evaluate(`window.__posts.some((m) => m.type === 'openExternal' && m.url === ${JSON.stringify(file)})`), '本机文件链接交给 Mac 默认应用');
    } else {
      await page.evaluate(`(() => { __loom.switchContext('root:' + ${JSON.stringify(roots.api)}); window.loom.command('toggleCode'); window.dispatchEvent(new Event('resize')); })()`);
      await until(page, `document.querySelectorAll('.code-frame iframe').length > 0`, '开发机编辑器 iframe 打开');
      ok(await page.evaluate(`document.querySelector('#code').classList.contains('collapsed') === false`), '编辑器窗格可用');
      const codeBtnHidden = await page.evaluate(`(() => { const b = document.querySelector('.tabbar .icon-btn[aria-label="VS Code"]'); return !!b && b.hidden; })()`);
      ok(!codeBtnHidden, '终端条显示编辑器按钮');
      ok(await page.evaluate(`window.loom.command('toggleCode') === true`), '⌘B 编辑器命令可执行');
      ok(await page.evaluate(`document.querySelectorAll('.code-frame iframe').length > 0`), '开发机右侧 VS Code 照常打开');
    }
    const realErrors = errors.filter((e) => !(/ERR_CONNECTION_REFUSED|ERR_INCOMPLETE_CHUNKED_ENCODING/.test(e) && /\/api\//.test(e)));
    if (realErrors.length) throw new Error('页面错误：' + realErrors.slice(0, 3).join(' | '));
  } finally {
    try { page.close(); } catch {}
    mock.kill('SIGTERM');
    await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
    fs.rmSync(home, { recursive: true, force: true });
  }
}
try {
  console.log('1. D39 本机模式：无编辑器能力/入口');
  await runPhase(true);
  console.log('2. 开发机模式：编辑器照常打开');
  await runPhase(false);
  console.log(`E2E（editor capability）通过（${results.length} 项断言）`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  try { await chrome.close(); } catch {}
  if (failed) process.exit(1);
}
