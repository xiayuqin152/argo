#!/usr/bin/env node
// 隐藏页轮询回归：真实 Chromium + 私有 mock。Fetch 拦截只负责提供确定的
// scanning/transcript 响应；计数发生在浏览器请求已经发出之后。
//   node web/dev/e2e-hidden-polling.mjs
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-hidden-polling-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
let chrome = null;

try {
  const info = await new Promise((resolve, reject) => {
    let out = '';
    const timer = setTimeout(() => reject(new Error('mock 15 秒未就绪')), 15000);
    mock.stdout.on('data', (data) => {
      out += data;
      const match = out.match(/LOOM_MOCK (.*)/);
      if (match) { clearTimeout(timer); resolve(JSON.parse(match[1])); }
    });
    mock.once('exit', (code) => { clearTimeout(timer); reject(new Error('mock 退出 ' + code)); });
  });
  const base = `http://127.0.0.1:${info.port}`;
  const apiPost = async (route, body, method = 'POST') => {
    const response = await fetch(base + route, {
      method,
      headers: { Authorization: `Bearer ${info.token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(body || {}),
    });
    const text = await response.text();
    if (!response.ok) throw new Error(`${route}: ${response.status} ${text}`);
    return text ? JSON.parse(text) : null;
  };
  const ws = await createProjectFixture(apiPost, 'hidden-polling', [roots.web], { focus: [roots.web] });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const errors = [];
  const counts = { usage: 0, transcript: 0 };
  const usageURLs = [];
  page.on('Runtime.exceptionThrown', (event) => errors.push(event.exceptionDetails.exception?.description || event.exceptionDetails.text));
  page.on('Fetch.requestPaused', (event) => {
    void (async () => {
      const url = new URL(event.request.url);
      let payload;
      if (url.pathname === '/api/usage/summary') {
        counts.usage++;
        usageURLs.push(event.request.url);
        payload = { days: Number(url.searchParams.get('days')), scanning: true };
      } else if (url.pathname === '/api/tasks/task-hidden/transcript') {
        counts.transcript++;
        payload = { generation: 1, next: 0, text: '', status: 'running', ended: false };
      } else {
        await page.send('Fetch.continueRequest', { requestId: event.requestId });
        return;
      }
      await page.send('Fetch.fulfillRequest', {
        requestId: event.requestId,
        responseCode: 200,
        responseHeaders: [{ name: 'Content-Type', value: 'application/json' }, { name: 'Cache-Control', value: 'no-store' }],
        body: Buffer.from(JSON.stringify(payload)).toString('base64'),
      });
    })().catch((error) => errors.push(String(error)));
  });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Network.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  await page.send('Emulation.setFocusEmulationEnabled', { enabled: true });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    window.__pollingHidden = false;
    window.__setPollingHidden = (value) => {
      window.__pollingHidden = value;
      document.dispatchEvent(new Event('visibilitychange'));
    };
    const visibility = Object.getOwnPropertyDescriptor(Document.prototype, 'visibilityState');
    Object.defineProperty(document, 'hidden', { configurable: true, get: () => window.__pollingHidden });
    Object.defineProperty(document, 'visibilityState', { configurable: true,
      get: () => window.__pollingHidden ? 'hidden' : visibility.get.call(document) });
  })()` });
  await page.send('Fetch.enable', { patterns: [
    { urlPattern: '*/api/usage/summary*', requestStage: 'Request' },
    { urlPattern: '*/api/tasks/task-hidden/transcript*', requestStage: 'Request' },
  ] });

  const ev = (js) => page.evaluate(js);
  async function until(js, what, timeout = 12000) {
    const end = Date.now() + timeout;
    let last;
    while (Date.now() < end) {
      try { last = await ev(js); if (last) return last; } catch (error) { last = error.message; }
      await sleep(50);
    }
    throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}；计数：${JSON.stringify(counts)}）`);
  }
  function ok(condition, message) {
    if (!condition) throw new Error(`${message}（计数：${JSON.stringify(counts)}）`);
    console.log('  ✓', message);
  }

  await page.send('Page.navigate', { url: `${base}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, '页面就绪', 30000);
  await ev(`(() => { const p = __loom.term.addPane({ k: 'transcript', id: 'task-hidden' }, { ctx: __loom.app.ui.ctx, focus: true }); return !!p; })()`);
  await until(`!!document.querySelector('[data-pane="transcript:task-hidden"]')`, 'transcript 窗格打开');
  await until('window.__pollingHidden === false && document.visibilityState === "visible"', '页面初始可见');
  await until(`__loom.term.visiblePane('transcript:task-hidden')`, 'transcript 初始可见');
  const initial = { ...counts };
  // Node 侧计数不能放进 page.evaluate，轮询条件由这里显式求值。
  const waitCounts = async (usage, transcript, what, timeout = 12000) => {
    const end = Date.now() + timeout;
    while (Date.now() < end) {
      if (counts.usage >= usage && counts.transcript >= transcript) return;
      await sleep(50);
    }
    throw new Error(`等待超时：${what}（计数：${JSON.stringify(counts)}）`);
  };
  await waitCounts(initial.usage + 2, initial.transcript + 2, '两个轮询周期');
  const progressOnly = (raw) => {
    const params = new URL(raw).searchParams;
    return params.get('days') === '1' && !params.has('refresh');
  };
  ok(usageURLs.slice(initial.usage).every(progressOnly), '状态栏轮询只读当天进度，不强制重新扫描');

  await ev('window.__setPollingHidden(true)');
  await sleep(250); // 让已经在途的响应完成；它不得开启新周期。
  const hidden = { ...counts };
  await sleep(1700);
  ok(counts.usage === hidden.usage && counts.transcript === hidden.transcript, 'hidden 后 usage 与 transcript 请求都停止');

  await ev('window.__setPollingHidden(false)');
  await waitCounts(hidden.usage + 1, hidden.transcript + 1, 'visible 后立即各补读一次', 1000);
  ok(usageURLs.slice(hidden.usage).every(progressOnly), 'visible 后立即恢复，不强制重新扫描');

  await ev('(async () => { await __loom.term.newTerminal(); return true; })()');
  await until(`!__loom.term.visiblePane('transcript:task-hidden')`, '切到另一个终端标签');
  await sleep(250);
  const inactive = counts.transcript;
  await sleep(1400);
  ok(counts.transcript === inactive, '切走的 transcript 标签不再轮询');
  await ev(`__loom.term.revealPane('transcript:task-hidden', { focus: true })`);
  await waitCounts(counts.usage, inactive + 1, '回到 transcript 标签立即补读', 1000);
  ok(true, '回到 transcript 标签立即恢复');
  ok(errors.length === 0, '页面没有 JS 异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  console.log('全部通过');
} finally {
  if (chrome) await chrome.close();
  mock.kill('SIGKILL');
  fs.rmSync(home, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
}
