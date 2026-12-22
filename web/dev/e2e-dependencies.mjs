#!/usr/bin/env node
// D37: real daemon startup stays usable after a failed background download;
// real Chromium then drives search dependency progress/retry against
// the existing mock, with health responses controlled over CDP. No network.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { spawn } from 'node:child_process';
import { seed } from './seed.mjs';
import { launchChrome, connectPage, freePort, processStart, killStarted } from './cdp.mjs';
import { loomdBinary, shotsDir, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, path.join(os.tmpdir(), 'dependency-shots'));
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-deps-'));
const env = { ...process.env, PATH: safePath(), SHELL: '/bin/sh', HTTPS_PROXY: '', https_proxy: '', NO_PROXY: '127.0.0.1,localhost', no_proxy: '' };
trackTestEnv(env);
for (const [key, dir] of Object.entries({ HOME: 'h', XDG_DATA_HOME: 'd', XDG_STATE_HOME: 's', XDG_CONFIG_HOME: 'c', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'r', TMPDIR: 't' })) {
  env[key] = path.join(base, dir); fs.mkdirSync(env[key], { mode: 0o700 });
}
const token = 'd'.repeat(64), binary = loomdBinary(argv), port = await freePort();
const tokenFile = path.join(base, 'token'); fs.writeFileSync(tokenFile, token, { mode: 0o600 });
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'));
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom/config.json'), JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' } }));
const pause = ms => new Promise(r => setTimeout(r, ms));
async function until(label, fn, timeout = 15000) {
  const end = Date.now() + timeout;
  while (Date.now() < end) { const value = await fn(); if (value) return value; await pause(30); }
  throw new Error('Timed out: ' + label);
}
let proxyRequests = 0, daemon, mock, mockStart, chrome, page;
const proxy = http.createServer((req, res) => res.writeHead(503).end());
proxy.on('connect', (req, socket) => { proxyRequests++; socket.end('HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\n\r\n'); });
await new Promise(r => proxy.listen(0, '127.0.0.1', r));
env.HTTPS_PROXY = `http://127.0.0.1:${proxy.address().port}`;
const results = [], errors = [];
function ok(value, label) { assert.ok(value, label); results.push(label); console.log('✓', label); }
try {
  // No setup/install command is run: serve itself must schedule the attempt.
  daemon = spawn(binary, ['serve', '--local', '--port', String(port), '--token-file', tokenFile], { env, stdio: ['ignore', 'ignore', 'pipe'] });
  let daemonLog = ''; daemon.stderr.on('data', d => { daemonLog += d; });
  const auth = { Authorization: 'Bearer ' + token };
  const real = `http://127.0.0.1:${port}`;
  const health = await until('serve-owned install fails without stopping HTTP', async () => {
    try { const r = await fetch(real + '/api/health', { headers: auth }); const h = await r.json(); return r.ok && h.installations?.rg?.state === 'failed' ? h : false; } catch { return false; }
  });
  ok(proxyRequests > 0 && !health.rg && health.installations.rg.managed && /代理/.test(health.installations.rg.error), 'serve automatically attempts pinned download and reports proxy failure');
  assert.deepEqual(Object.keys(health.installations), ['rg']);
  ok(!('vscode' in health) && !health.capabilities.includes('editor'), 'no IDE dependency or editor probe');
  const root = path.join(base, 'project'); fs.mkdirSync(root);
  const post = async (url, body) => {
    const r = await fetch(real + url, { method: 'POST', headers: { ...auth, 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
    const value = await r.json(); assert.ok(r.ok, JSON.stringify(value)); return value;
  };
  const project = await post('/api/projects', { name: 'Dependencies', path: root });
  const terminal = await post('/api/terminals', { ws: project.workspace.id, cwd: root, context: 'root:' + root, command: ['/bin/sh', '-c', 'printf still-usable; exec /bin/sleep 30'] });
  ok(terminal.alive, 'real terminal can start after optional installation failure');
  fs.writeFileSync(path.join(shots, 'daemon.log'), daemonLog);
  await stopOwned(recordOwned(env), env);

  // Exercise retry and the same query with a locally installed tool.
  const roots = seed(env.HOME);
  mock = spawn(process.execPath, ['web/dev/mock.mjs', '--home', env.HOME, '--fast'], { env, stdio: ['ignore', 'pipe', 'inherit'] });
  mockStart = processStart(mock.pid);
  const info = await new Promise((resolve, reject) => {
    mock.stdout.on('data', d => { const m = String(d).match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    mock.on('exit', code => reject(new Error('mock exited ' + code)));
  });
  const origin = `http://127.0.0.1:${info.port}`;
  const created = await fetch(origin + '/api/projects', { method: 'POST', headers: { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' }, body: JSON.stringify({ name: 'Dependency UI', path: roots.api }) });
  assert.ok(created.ok, await created.text());
  const normalHealth = await (await fetch(origin + '/api/health', { headers: { Authorization: 'Bearer ' + info.token } })).json();
  const jobs = { rg: { state: 'idle', managed: false } };
  const retries = { rg: 0 }, calls = { health: 0 };
  chrome = await launchChrome(); page = await connectPage(chrome.port);
  page.on('Runtime.exceptionThrown', p => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  page.on('Fetch.requestPaused', p => { void (async () => {
    const u = new URL(p.request.url);
    let body, status = 200;
    if (u.pathname === '/api/health') {
      calls.health++;
      body = { ...normalHealth, rg: jobs.rg.state === 'ready', installations: jobs };
    } else if (u.pathname.startsWith('/api/dependencies/')) {
      const name = u.pathname.split('/')[3]; assert.equal(name, 'rg'); retries[name]++;
      assert.equal(p.request.method, 'POST'); assert.ok(!p.request.postData && !u.search, 'retry has no client parameters');
      jobs[name] = { state: 'downloading', done: 0, total: 75 * 1048576, managed: true };
      status = 202; body = jobs[name];
    } else if (u.pathname === '/api/sessions/vault') {
      status = jobs.rg.state === 'ready' ? 200 : 503;
      body = status === 200 ? { sessions: [], total: 0, scan: { scanning: false }, projects: [], workspaces: [] } : { error: '搜索工具未就绪', dependency: 'rg', installation: jobs.rg };
    } else { await page.send('Fetch.continueRequest', { requestId: p.requestId }); return; }
    await page.send('Fetch.fulfillRequest', { requestId: p.requestId, responseCode: status, responseHeaders: [{ name: 'Content-Type', value: 'application/json' }], body: Buffer.from(JSON.stringify(body)).toString('base64') });
  })().catch(e => errors.push(String(e))); });
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/health' }, { urlPattern: '*/api/dependencies/*' }, { urlPattern: '*/api/sessions/vault?*' }] });
  await page.send('Page.navigate', { url: origin + '/?t=' + info.token });
  const ev = js => page.evaluate(js);
  await until('page ready', () => ev(`document.documentElement?.dataset.ready==='1'`));
  await ev(`window.loom.command('sessionBodySearch')`);
  await until('history panel search', () => ev(`document.activeElement === document.querySelector('.ahp-search') && document.querySelector('.ahp-body-btn')?.getAttribute('aria-pressed') === 'true'`));
  ok(true, '正文搜索命令聚焦右侧栏并选择正文模式');
  const historyClick = label => ev(`[...document.querySelectorAll('.ahp-empty button')].find(b => b.textContent === '${label}').click()`);
  await until('local search setup', () => ev(`document.querySelector('.ahp-empty')?.textContent.includes('~/.local/bin/rg')`));
  ok(!await ev(`document.querySelector('.ahp-empty').textContent.includes('去整页安装')`), '本机有安装指引，未提供不可用的远端安装');
  jobs.rg = { state: 'downloading', managed: true, done: 1048576, total: 2097152 };
  await historyClick('重新检测');
  await until('history dependency links to the full-page library', () => ev(`[...document.querySelectorAll('.ahp-empty button')].some((b) => b.textContent === '去整页安装')`));
  await ev(`[...document.querySelectorAll('.ahp-empty button')].find((b) => b.textContent === '去整页安装').click()`);
  await until('history input', () => ev(`!!document.querySelector('input[aria-label="搜索历史会话"]')`));
  await ev(`(()=>{const e=document.querySelector('input[aria-label="搜索历史会话"]');e.value='needle';e.dispatchEvent(new Event('input',{bubbles:true}));const m=document.querySelector('select[aria-label="搜索范围"]');m.value='body';m.dispatchEvent(new Event('change',{bubbles:true}));})()`);
  ok(await ev(`document.querySelector('select[aria-label="搜索范围"]').value === 'body'`), '整页会话库保留真正的正文模式');
  await until('rg download view', () => ev(`document.querySelector('.vault-status')?.textContent.includes('1.0 / 2.0 MB')`));
  jobs.rg = { state: 'failed', managed: true, error: 'lookup download.example: no such host <script>unsafe</script>。请配置 HTTPS_PROXY 后重试' };
  await until('rg failure', () => ev(`document.querySelector('.vault-status')?.textContent.includes('搜索工具 rg 安装失败')`));
  ok(await ev(`(() => {
    const box = document.querySelector('.vault-status');
    const detail = box.querySelector('details.err-detail');
    return detail && !detail.open && !box.querySelector('script') && !box.textContent.includes('HTTPS_PROXY')
      && !!detail.querySelector('.err-copy') && box.textContent.includes('连接与网络');
  })()`), '网络错误保留设置入口，原始文本折叠并可复制');
  await ev(`[...document.querySelectorAll('.vault-status button')].find((b) => b.textContent === '重试').click()`);
  await until('rg retry', () => retries.rg === 1);
  jobs.rg = { state: 'idle', managed: false };
  await until('local installation instructions', () => ev(`document.querySelector('.vault-status')?.textContent.includes('~/.local/bin/rg')`));
  const checks = calls.health;
  await pause(1250);
  assert.equal(calls.health, checks, 'no installation polling when the host cannot install');
  jobs.rg = { state: 'ready', managed: false };
  await ev(`[...document.querySelectorAll('.vault-status button')].find(b => b.textContent === '重新检测').click()`);
  assert.equal(retries.rg, 1, 'manual recheck never requests an installation');
  await until('search resumes automatically', () => ev(`document.querySelector('.vault-status')?.textContent.includes('正文中没有匹配')`));
  ok(true, 'rg uses the same progress/retry view and resumes search');
  ok(!await ev(`/argo setup|argo rg install/.test(document.querySelector('.vault-status').textContent)`), 'search has no install command');
  ok(errors.length === 0, 'no page exceptions: ' + errors.join('\n'));
  fs.writeFileSync(path.join(shots, 'results.json'), JSON.stringify({ results, retries, calls }, null, 2));
  console.log('D37 e2e passed:', results.length, 'checks');
} catch (error) {
  if (page) {
    try {
      fs.writeFileSync(path.join(shots, 'failure.html'), await page.evaluate('document.documentElement?.outerHTML || "no document"'));
      fs.writeFileSync(path.join(shots, 'failure-state.json'), JSON.stringify(await page.evaluate(`import('/js/state.js').then(m=>({ws:m.app.wsId,ui:m.app.ui,workspaces:m.app.workspaces.length,body:document.body.innerText}))`), null, 2));
      fs.writeFileSync(path.join(shots, 'failure.png'), Buffer.from((await page.send('Page.captureScreenshot', { format: 'png' })).data, 'base64'));
    } catch (e) { console.error('diagnostic:', e.message); }
  }
  console.error('page exceptions:', errors);
  throw error;
} finally {
  page?.close(); if (chrome) await chrome.close();
  if (mock && mock.exitCode === null) killStarted(mock.pid, mockStart, 'SIGTERM');
  await stopOwned(recordOwned(env), env);
  await new Promise(r => proxy.close(r));
  fs.rmSync(base, { recursive: true, force: true });
}
