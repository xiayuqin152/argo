#!/usr/bin/env node
// err_proto: a loomd error body {error, detail, code} in a real browser (on
// web/dev/mock.mjs). Clicking 「新建终端」 fails with the body loomd sends for a missing
// command; asserts:
//   - the toast reads 「新建终端失败：」 + the summary, unchanged one line;
//   - the original text sits behind a collapsed 「详情」, 「复制」 copies the
//     line and the original text;
//   - an open 「详情」 keeps the toast; folding it lets the toast go as before;
//   - a body without detail is the old one-line toast with no 「详情」;
//   - a 507 disk_full body raises one banner per mount (FT47-02) instead of
//     a toast each; its only actions are read-only;
//   - no page exception.
//
//   node web/dev/e2e-error-detail.mjs [--shots <dir>]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { shotsDir } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const SHOTS = shotsDir(process.argv.slice(2), '/tmp/loom-error-detail');
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-errdetail-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();
// N8 creates the terminal over a GET /api/terminals/new/io WebSocket; loomd
// refuses with a {type:"error",status,...body} frame. Intercept just that one
// socket (real product refusal/toast path), leave every other socket live.
const failCreate = (status, body) => ev(`(() => {
  const WS = window.WebSocket;
  window.WebSocket = function (url, ...rest) {
    if (String(url).includes('/api/terminals/new/io')) {
      window.WebSocket = WS;
      let onm = null, onc = null;
      const s = { binaryType: '', send() {}, close() { setTimeout(() => onc && onc({}), 0); },
        set onmessage(fn) { onm = fn; }, set onclose(fn) { onc = fn; }, set onerror(fn) {} };
      setTimeout(() => { onm && onm({ data: JSON.stringify({ type: 'error', status: ${status}, ...${JSON.stringify(body)} }) }); setTimeout(() => onc && onc({}), 0); }, 5);
      return s;
    }
    return new WS(url, ...rest);
  };
  Object.assign(window.WebSocket, { CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 });
  window.WebSocket.prototype = WS.prototype;
})()`);

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
async function until(js, what, ms = 5000) {
  for (const t0 = Date.now(); Date.now() - t0 < ms; await sleep(50)) { const v = await ev(js).catch(() => null); if (v) return v; }
  throw new Error('等待超时：' + what);
}
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
}
// The empty pane's 「新建终端」 button, the user's own click.
const clickNew = () => until(`(() => { const b = [...document.querySelectorAll('button.btn.primary')].find((x) => x.textContent.trim() === '新建终端' && x.checkVisibility()); if (!b) return false; b.click(); return true; })()`, '「新建终端」按钮');
const SUMMARY = '找不到命令 foo，确认已经安装并在 PATH 里';
const DETAIL = 'exec: "foo": executable file not found in $PATH';
const toastJS = `(() => { const t = [...document.querySelectorAll('.toast.err')].find((x) => x.textContent.startsWith('新建终端失败')); if (!t) return null;
  const d = t.querySelector('details.err-detail');
  return { line: t.querySelector('.err-summary')?.textContent, details: !!d, open: !!d?.open, label: d?.querySelector('summary')?.textContent, raw: d?.querySelector('pre.err-raw')?.textContent, copy: d?.querySelector('button.err-copy')?.textContent }; })()`;

let failed = null;
try {
  await createProjectFixture(apiPost, 'demo', [roots.container, roots.api], { focus: [roots.api] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId`, '页面就绪', 30000);
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await ev(`(() => { window.__copied = []; Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText: async (s) => { window.__copied.push(s); } } }); return 1; })()`);

  console.log('1. 有原文的错误：摘要一行 + 折叠的「详情」');
  await failCreate(400, { error: SUMMARY, detail: DETAIL, code: 'exec_not_found' });
  await clickNew();
  const t = await until(toastJS, '新建终端失败的提示');
  ok(t.line === '新建终端失败：' + SUMMARY, `摘要不变：${t.line}`);
  ok(t.details && !t.open && t.label === '详情', '「详情」默认折叠');
  ok(t.raw === DETAIL, `详情里是 Argo 的原文：${t.raw}`);
  await shot('toast-collapsed');

  console.log('2. 展开后提示不消失，「复制」带上摘要和原文');
  await ev(`document.querySelector('.toast.err details.err-detail > summary').click()`);
  await until(`${toastJS}?.open`, '详情展开');
  await ev(`document.querySelector('.toast.err button.err-copy').click()`);
  await until(`window.__copied.length === 1`, '复制');
  ok(await ev(`window.__copied[0]`) === `新建终端失败：${SUMMARY}\n\n${DETAIL}`, '复制的是可见的一行和原文');
  ok((await ev(toastJS)).copy === '已复制', '按钮显示「已复制」');
  await shot('toast-open');
  await sleep(6800);
  ok(!!(await ev(toastJS)), '展开的详情过了 6 秒仍在（没有被自动关掉）');

  console.log('3. 收起后按原来的时间消失');
  await ev(`document.querySelector('.toast.err details.err-detail > summary').click()`);
  await sleep(6500);
  ok(!(await ev(toastJS)), '收起后 6 秒内消失');

  console.log('4. 没有原文的错误：摘要一行，详情退化为请求定位（method+path），不编造正文');
  await failCreate(400, { error: '请求无效：command 不能为空' });
  await clickNew();
  const plain = await until(toastJS, '没有原文的提示');
  ok(plain.line === '新建终端失败：请求无效：command 不能为空', '摘要仍是一行');
  ok(plain.details && !plain.open, '仍有可展开的「详情」（保留可复制的定位）');
  ok(plain.raw === 'GET /api/terminals/new/io', '无 Argo 原文时详情是请求定位，不编造正文：' + plain.raw);
  await ev(`document.querySelector('.toast.err details.err-detail > summary').click()`);
  await ev(`document.querySelector('.toast.err button.err-copy').click()`);
  await until(`window.__copied.length === 2`, '复制无原文错误');
  ok((await ev(`window.__copied[1]`)) === `新建终端失败：请求无效：command 不能为空\n\nGET /api/terminals/new/io`, '复制的是摘要加请求定位');
  await ev(`document.querySelector('.toast.err details.err-detail > summary').click()`);
  await sleep(6500);
  ok(!(await ev(toastJS)), '6 秒后照常消失');

  console.log('5. 盘满（FT47-02）：不逐条弹提示，同一挂载点一条横幅');
  const disk = (free) => [507, { error: `开发机 /srv/data 磁盘已满（剩余 ${free}），这次没有写入`, detail: 'open /srv/data/x: no space left on device', code: 'disk_full', mount: '/srv/data', free: 0 }];
  await failCreate(...disk('120 MB'));
  await clickNew();
  await until(`document.querySelectorAll('.disk-bar').length === 1`, '磁盘横幅');
  await failCreate(...disk('80 MB'));
  await clickNew();
  await until(`document.querySelector('.disk-bar .det')?.textContent.startsWith('2 次')`, '第二次写入失败计入同一横幅');
  const bar = await ev(`(() => { const b = document.querySelectorAll('.disk-bar'); return { n: b.length, line: b[0].querySelector('.nm').textContent, det: b[0].querySelector('.det').textContent, mount: b[0].dataset.mount, buttons: [...b[0].querySelectorAll('button')].map((x) => x.textContent || x.getAttribute('aria-label')) }; })()`);
  ok(bar.n === 1 && bar.mount === '/srv/data' && bar.line === '开发机 /srv/data 磁盘已满（剩余 80 MB），这次没有写入', `一条横幅，用最新的剩余空间：${bar.line}`);
  ok(bar.det === '2 次写入都没有生效，清理空间后再试', bar.det);
  ok(JSON.stringify(bar.buttons) === JSON.stringify(['陈旧可删的工作树', '关闭磁盘提示']), `只读入口，没有删除按钮：${bar.buttons}`);
  ok(!(await ev(toastJS)), '没有逐条弹「新建终端失败」');
  await shot('disk-banner');
  await ev(`[...document.querySelectorAll('.disk-bar button')].find((x) => x.textContent === '陈旧可删的工作树').click()`);
  await until(`document.querySelector('.dialog .wt-filter[aria-pressed="true"]')?.dataset.filter === 'stale'`, '工作树管理以「陈旧可删」打开');
  ok(true, '「陈旧可删的工作树」打开工作树管理并选中该筛选');
  await ev(`document.querySelector('.dialog header .icon-btn').click()`);
  await ev(`document.querySelector('.disk-bar button[aria-label="关闭磁盘提示"]').click()`);
  ok(await ev(`document.querySelectorAll('.disk-bar').length === 0`), '关闭后横幅消失');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  if (failed) console.error('toasts:', await ev(`[...document.querySelectorAll('.toast')].map((t) => t.className + ' ' + t.textContent)`).catch(() => '?'));
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('e2e-error-detail: OK');
