#!/usr/bin/env node
// W6 第 2 轮：页面对请求的时限，用真实时长在真实浏览器里验证（跑在 web/dev/mock.mjs 上）。
//
//   GET  慢 body：响应头立刻到，body 每秒 1 KB 持续 20 s → 能完成，只发一次请求；
//   POST 处理 20 s：页面不主动 abort → 成功，只发一次；
//   GET  收不到响应头：15 s 后在新请求上重试一次 → 重试成功。
//
// 三个场景并行，总耗时约 20 s。
//
//   node web/dev/e2e-request-limits.mjs
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-req-limits-home-'));
seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const behave = (b) => fetch(BASE + '/__mock/behave', { method: 'POST', headers: AUTH, body: JSON.stringify(b) }).then((r) => r.json());

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
const requests = [];
page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
page.on('Network.requestWillBeSent', (p) => requests.push({ method: p.request.method, path: new URL(p.request.url).pathname, at: Date.now() }));
await page.send('Runtime.enable');
await page.send('Network.enable');
await page.send('Page.enable');
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const count = (method, p) => requests.filter((r) => r.method === method && r.path === p).length;

let failed = null;
try {
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  for (let i = 0; i < 300; i++) { if (await page.evaluate(`document.documentElement.dataset.ready === '1'`).catch(() => false)) break; await sleep(100); }
  await page.evaluate(`import('/js/api.js').then((m) => { window.__api = m.api; window.__ApiError = m.ApiError; return 1; })`);

  // Three slow things, armed together.
  await behave({ method: 'GET', path: '/api/browser/settings', kind: 'drip', seconds: 20, bytesPerSec: 1024 });
  await behave({ method: 'POST', path: '/api/quick-commands', kind: 'delay', seconds: 20 });
  await behave({ method: 'GET', path: '/api/channels', kind: 'silent', times: 1 });
  await sleep(300);
  requests.length = 0;
  const t0 = Date.now();
  const run = (js) => page.evaluate(`(async () => { const t = Date.now(); try { const v = await (${js}); return { ok: true, ms: Date.now() - t, v }; } catch (e) { return { ok: false, ms: Date.now() - t, e: String(e.message || e), name: e.name }; } })()`);
  console.log('W6. 真实时长（约 20 s）');
  const [drip, post, silent] = await Promise.all([
    run(`window.__api.browserSettings()`),
    run(`window.__api.createQuickCommand({ name: 'slow-post', kind: 'shell', command: 'echo hi', scope: 'global' })`),
    run(`window.__api.channels()`),
  ]);
  console.log(`  · 慢 body GET ${drip.ms} ms，慢 POST ${post.ms} ms，无响应头 GET ${silent.ms} ms`);
  ok(drip.ok && drip.v?.pad?.length === 20 * 1024, `慢 body 的 GET（1 KB/s × 20 s）完成，收到 ${drip.v?.pad?.length} 字节（${drip.ms} ms；${drip.e || ''}）`);
  ok(drip.ms >= 19500, '它确实超过了 15 s 的响应头时限而没有被截断');
  ok(count('GET', '/api/browser/settings') === 1, `慢 body 的 GET 只发了 1 次（实际 ${count('GET', '/api/browser/settings')}）`);
  ok(post.ok && post.ms >= 19500, `处理 20 s 的 POST 成功（${post.ms} ms；${post.e || ''}）`);
  ok(count('POST', '/api/quick-commands') === 1, `这个 POST 只发了 1 次（实际 ${count('POST', '/api/quick-commands')}）`);
  ok(silent.ok && silent.ms >= 14500 && silent.ms < 20000, `没有响应头的 GET 在约 15 s 后重试并成功（${silent.ms} ms；${silent.e || ''}）`);
  ok(count('GET', '/api/channels') === 2, `它恰好重试了 1 次（共 ${count('GET', '/api/channels')} 次请求）`);
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
  console.log(`  · 总耗时 ${Date.now() - t0} ms`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（request-limits）失败' : `E2E（request-limits）通过（${results.length} 项断言）`);
  process.exit(failed || errors.length ? 1 : 0);
}
