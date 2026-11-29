#!/usr/bin/env node
// Real loomd + ptyd + Chromium e2e for the usage popover's 「实时」 section
// (U162): a private HOME holds Claude and Codex transcripts whose calls are
// minutes old, plus 300 extra sessions so the on-demand transcript read sees
// hundreds of transcripts. The API must report the recorded counters and the
// Codex first-token time; the page must show the live speed in the status bar,
// hide it when idle, open the panel fast, show one chart by default and all
// three through details, switch their metrics and hover a value.
//
//   node web/dev/e2e-tps-usage.mjs [--loomd <path>] [--shots <dir>] [--engine chromium|webkit]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { runMarker, trackTestEnv, loomdBinary, shotsDir, recordOwned, stopOwned } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const args = process.argv.slice(2);
const engine = optEngine(args);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/loom-tps-usage');

function optEngine(argv) {
  const at = argv.indexOf('--engine');
  const value = at >= 0 ? argv[at + 1] : 'chromium';
  if (value !== 'chromium' && value !== 'webkit') throw new Error(`--engine 需要 chromium|webkit，收到 ${value}`);
  return value;
}

const runtime = fs.mkdtempSync(path.join(os.tmpdir(), 'tps-usage-e2e-'));
const env = {
  ...runMarker(),
  PATH: safePath(path.join(runtime, 'bin')), HOME: `${runtime}/home`, SHELL: '/bin/bash',
  LANG: 'C.UTF-8', TZ: 'UTC',
  XDG_CONFIG_HOME: `${runtime}/config`, XDG_STATE_HOME: `${runtime}/state`,
  XDG_DATA_HOME: `${runtime}/data`, XDG_CACHE_HOME: `${runtime}/cache`,
  XDG_RUNTIME_DIR: `${runtime}/run`,
};
const proj = `${runtime}/work/live-project`;
const claudeDir = `${runtime}/home/.claude/projects/-work-live`;
const codexDir = `${runtime}/home/.codex/sessions/2026/11/11`;
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_DATA_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, `${runtime}/bin`, claudeDir, codexDir, proj]) {
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
}

const base = Date.now();
const iso = (ms) => new Date(ms).toISOString();
const claudeUser = (at) => JSON.stringify({
  type: 'user', timestamp: iso(at), cwd: proj, sessionId: 's-live', uuid: 'u-' + at,
  message: { role: 'user', content: 'go' },
}) + '\n';
const claudeCall = (at, id, input, output, cacheRead, cacheWrite) => JSON.stringify({
  type: 'assistant', timestamp: iso(at), cwd: proj, sessionId: 's-live', uuid: 'a-' + id,
  message: {
    id, model: 'claude-sonnet-4-5-20250929',
    usage: { input_tokens: input, output_tokens: output, cache_read_input_tokens: cacheRead, cache_creation_input_tokens: cacheWrite },
  },
}) + '\n';
const codex = (at, type, payload) => JSON.stringify({ timestamp: iso(at), type, payload }) + '\n';

const claudeFile = `${claudeDir}/s-live.jsonl`;
fs.writeFileSync(claudeFile,
  claudeUser(base - 200_000) + claudeCall(base - 190_000, 'msg-1', 1000, 300, 20000, 500) +
  claudeUser(base - 120_000) + claudeCall(base - 110_000, 'msg-2', 2000, 400, 30000, 600) +
  claudeUser(base - 40_000) + claudeCall(base - 30_000, 'msg-3', 500, 100, 5000, 0),
  { mode: 0o600 });
const codexFile = `${codexDir}/rollout-live.jsonl`;
fs.writeFileSync(codexFile,
  codex(base - 130_000, 'turn_context', { cwd: proj, model: 'gpt-6.1', turn_id: 't1' }) +
  codex(base - 130_000, 'event_msg', { type: 'task_started', turn_id: 't1' }) +
  codex(base - 120_000, 'token_usage_record', {
    response_id: 'resp-live', turn_id: 't1',
    usage: { input_tokens: 3000, cached_input_tokens: 1000, cache_write_input_tokens: 100, output_tokens: 200, total_tokens: 3200 },
    thread_token_usage: { total_tokens: 3200 },
  }) +
  codex(base - 119_000, 'event_msg', { type: 'task_complete', turn_id: 't1', time_to_first_token_ms: 2500 }),
  { mode: 0o600 });

// 300 more sessions, written now (so the on-demand read discovers and tracks
// them) but with calls three hours old: they are outside the hour, as on a
// machine with a long history.
for (let i = 0; i < 300; i++) {
  const dir = `${runtime}/home/.claude/projects/-work-bulk-${i}`;
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const file = `${dir}/s.jsonl`;
  fs.writeFileSync(file,
    claudeUser(base - 3 * 3600_000 - i * 1000) + claudeCall(base - 3 * 3600_000 - i * 1000 + 9000, 'bulk-' + i, 10, 10, 0, 0),
    { mode: 0o600 });
  fs.utimesSync(file, new Date(), new Date());
}

trackTestEnv(env);
function start(argv, name) {
  const log = fs.openSync(`${out}/${name}.log`, 'a', 0o600);
  const child = spawn(binary, argv, { env, stdio: ['ignore', log, log], detached: true });
  fs.closeSync(log);
  return child;
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// A Playwright page.evaluate has no deadline: a stuck WebKit page would hang
// the whole run. Every page call gets one, and the stage log says where a
// failing run stopped.
const withTimeout = (promise, ms, what) => Promise.race([
  promise,
  sleep(ms).then(() => { throw new Error(`等待超时：${what}`); }),
]);
const stage = (what) => console.log(`[tps-usage] ${what}`);
const socket = `${env.XDG_STATE_HOME}/loom/ptyd-v1.sock`;
const port = await freePort();
const baseURL = `http://127.0.0.1:${port}`;
const token = 'd'.repeat(64);
const tokenFile = `${runtime}/token`;
fs.writeFileSync(tokenFile, token, { mode: 0o600 });
const headers = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
async function api(method, url) {
  const r = await fetch(baseURL + url, { method, headers });
  const text = await r.text();
  assert.equal(r.status, 200, `${method} ${url}: ${text}`);
  return text ? JSON.parse(text) : null;
}
async function wait(fn, label, ms = 20000) {
  const end = Date.now() + ms;
  let last;
  while (Date.now() < end) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${label}（${JSON.stringify(last)}）`);
}

const sum = (list) => (list || []).reduce((a, b) => a + b, 0);

let chrome, page;
let failed = null;
try {
  start(['ptyd'], 'ptyd');
  await wait(() => fs.existsSync(socket), '私有 ptyd socket');
  start(['serve', '--port', String(port), '--token-file', tokenFile], 'loomd');
  await wait(async () => {
    try { return (await fetch(baseURL + '/api/health', { headers })).ok; } catch { return false; }
  }, 'Argo 健康检查');

  // The first read backfills the hour and discovers the 300 sessions; a second
  // read is the warm one the open panel performs.
  const first = await api('GET', '/api/tps/history?range=1h&step=60s');
  assert.equal(first.step, 60);
  assert.equal(first.usage.output.length, 61);
  assert.equal(sum(first.usage.input), 6500);
  assert.equal(sum(first.usage.output), 1000);
  assert.equal(sum(first.usage.cacheRead), 56000);
  assert.equal(sum(first.usage.cacheWrite), 1200);
  assert.equal(sum(first.usage.requests), 4);
  assert.equal(sum(first.usage.ttftRequests), 1, '只有 Codex 记录首 Token 时间');
  const ttftAt = first.usage.ttftRequests.findIndex((n) => n > 0);
  assert.equal(first.usage.ttft[ttftAt], 2500);
  const t0 = performance.now();
  const warm = await api('GET', '/api/tps/history?range=1h&step=60s');
  const warmMs = performance.now() - t0;
  assert.equal(sum(warm.usage.requests), 4);
  assert.ok(warmMs < 300, `预热后的实时读取 ${warmMs.toFixed(1)}ms ≥ 300ms`);
  fs.writeFileSync(`${out}/tps-history.json`, JSON.stringify(warm, null, 2) + '\n', { mode: 0o600 });

  stage(`启动 ${engine}`);
  // WebKit's WPE build needs the EGL/LLVM variables of the environment that
  // launches it (see /tmp/mac_perf-wk/wk-env.sh); the page itself still gets
  // the private HOME through the daemon's environment.
  const browserEnv = engine === 'webkit' ? { ...process.env, ...env } : { ...env };
  for (const key of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']) delete browserEnv[key];
  chrome = await withTimeout(launchEngine(engine, [], browserEnv), 90000, '启动浏览器');
  page = await chrome.connect();
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  if (engine === 'chromium') {
    page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
    page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text); });
  }
  await page.send('Runtime.enable');
  if (engine === 'chromium') await page.send('Log.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  if (engine === 'chromium') await page.send('Emulation.setTimezoneOverride', { timezoneId: 'Asia/Shanghai' });
  stage('打开页面');
  await withTimeout(page.send('Page.navigate', { url: `${baseURL}/?t=${token}` }), 60000, '页面导航');
  const ev = (js) => withTimeout(page.evaluate(js), 20000, '页面脚本');
  const capture = async (name) => {
    const shot = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(`${out}/${name}`, Buffer.from(shot.data, 'base64'));
  };
  await wait(() => ev(`document.documentElement.dataset.ready === '1'`), '页面就绪');
  await wait(() => ev(`!!document.querySelector('.sb-item.usage')`), '状态栏用量项');
  stage('页面就绪');

  // A call finishing now: its output is inside the 10 s window the status bar
  // reads, so the suffix appears; ten seconds later it must vanish.
  const liveAt = Date.now();
  fs.appendFileSync(claudeFile,
    claudeUser(liveAt) + claudeCall(liveAt + 2000, 'msg-live', 100, 600, 0, 0));
  await wait(() => ev(`/ · ~?\\d+ tok\\/s$/.test(document.querySelector('.sb-item.usage').textContent)`), '状态栏实时速度', 25000);
  const liveText = await ev(`document.querySelector('.sb-item.usage').textContent.trim()`);
  assert.ok(liveText.length < 48, `底栏项仍然很短：${liveText}`);
  assert.match(liveText, /tok\/s$/);
  await wait(() => ev(`!document.querySelector('.sb-item.usage').textContent.includes('tok/s')`), '空闲后隐藏速度', 30000);
  stage('状态栏速度出现并在空闲后隐藏');

  // Open the panel and time the click that builds it from the live answer the
  // status bar already polled.
  const opened = await ev(`(() => {
    const t0 = performance.now();
    document.querySelector('.sb-item.usage').click();
    const dt = performance.now() - t0;
    return {
      dt,
      panel: !!document.querySelector('.usage-panel'),
      cards: document.querySelectorAll('.us-live-card').length,
      visible: [...document.querySelectorAll('.us-live-card')].filter((c) => !c.closest('details:not([open]), [hidden]') && c.getClientRects().length).length,
      drawn: [...document.querySelectorAll('.us-live-card')].filter((card) =>
        [...card.querySelectorAll('.chart svg path.chart-line')].some((p) => (p.getAttribute('d') || '').length > 4) ||
        card.querySelectorAll('.chart-marks i').length > 0).length,
      status: document.querySelector('.us-live-status')?.textContent || '',
    };
  })()`);
  assert.ok(opened.panel, '弹层已打开');
  assert.ok(opened.dt < 300, `弹层打开 ${opened.dt.toFixed(1)}ms ≥ 300ms`);
  assert.equal(opened.visible, 1, '默认只显示实时吞吐量图');
  assert.equal(await ev(`document.querySelector('.us-live-details').open`), false, '首 Token 和已记录用量默认收起');
  for (const theme of ['light', 'dark']) {
    await ev(`document.documentElement.setAttribute('data-theme', ${JSON.stringify(theme)})`);
    await capture(`tps-usage-default-${theme}.png`);
  }
  await ev(`document.querySelector('.us-live-details > summary').click()`);
  assert.equal(await ev(`[...document.querySelectorAll('.us-live-card')].filter((c) => !c.closest('details:not([open]), [hidden]') && c.getClientRects().length).length`), 3, '展开可访问全部三张原图');
  assert.equal(opened.cards, 3, `吞吐量、首 Token 延迟、已记录用量三张卡：${JSON.stringify({ opened, errors })}`);
  assert.equal(opened.drawn, 3, '三张图都画出了曲线（只有一个样本时是点）');
  assert.match(opened.status, /近 1 小时/);
  stage('弹层与三张图');
  assert.match(opened.status, /次请求/);
  const unit = await ev(`document.querySelector('.us-live-card .chart-unit')?.textContent`);
  assert.equal(unit, 'tok/分');

  // Hover the middle of the throughput chart: the tooltip names the minute
  // and the value with its unit.
  const tip = await ev(`(() => {
    const plot = document.querySelector('.us-live-card .chart-plot');
    const r = plot.getBoundingClientRect();
    plot.dispatchEvent(new PointerEvent('pointermove', { clientX: r.left + r.width - 2, clientY: r.top + r.height / 2, bubbles: true }));
    const t = document.querySelector('.chart-tip');
    return { hidden: t.hidden, text: t.textContent };
  })()`);
  assert.equal(tip.hidden, false, '悬停出现读数');
  assert.match(tip.text, /\d{2}:\d{2}/, '读数带时间');
  assert.match(tip.text, /tok\/分/, '读数带单位');

  // TPM → TPS switches the same curve to the per-second figure.
  const before = await ev(`document.querySelector('.us-live-card .chart').getAttribute('aria-label')`);
  assert.match(before, /吞吐量 TPM/);
  await ev(`[...document.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'TPS').click()`);
  const after = await ev(`document.querySelector('.us-live-card .chart').getAttribute('aria-label')`);
  assert.match(after, /吞吐量 TPS/);
  assert.notEqual(after, before);
  assert.equal(await ev(`document.querySelector('.us-live-card .chart-unit')?.textContent`), 'tok/s');
  assert.equal(await ev(`[...document.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'TPS').getAttribute('aria-pressed')`), 'true');
  assert.equal(await ev(`[...document.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'TPM').getAttribute('aria-pressed')`), 'false');

  // The recorded usage chart switches between cumulative and per-minute, and
  // between tokens and requests.
  const recordedCard = `[...document.querySelectorAll('.us-live-card')].slice(-1)[0]`;
  assert.match(await ev(`${recordedCard}.querySelector('.chart').getAttribute('aria-label')`), /累计/);
  await ev(`[...${recordedCard}.querySelectorAll('.us-live-group button')].find((b) => b.textContent === '每分钟').click()`);
  assert.match(await ev(`${recordedCard}.querySelector('.chart').getAttribute('aria-label')`), /每分钟/);
  assert.equal(await ev(`${recordedCard}.querySelector('.chart-unit')?.textContent`), 'tok/分');
  await ev(`[...${recordedCard}.querySelectorAll('.us-live-group button')].find((b) => b.textContent === '请求').click()`);
  assert.match(await ev(`${recordedCard}.querySelector('.chart').getAttribute('aria-label')`), /次\/分/);

  // The first-token card exists only because the Codex transcript recorded
  // one; its values are seconds.
  const ttft = await ev(`[...document.querySelectorAll('.us-live-card .chart')].map((c) => c.getAttribute('aria-label')).find((s) => s.includes('首 Token 延迟'))`);
  assert.ok(ttft, '有 Codex 样本时显示首 Token 延迟');
  assert.match(ttft, /秒/);

  // Back to the defaults for the report: TPM, cumulative tokens.
  await ev(`[...document.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'TPM').click()`);
  await ev(`[...${recordedCard}.querySelectorAll('.us-live-group button')].find((b) => b.textContent === '累计').click()`);
  await ev(`[...${recordedCard}.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'Token').click()`);

  // Light and dark appearance, for the report.
  await ev(`document.documentElement.setAttribute('data-theme', 'light')`);
  await sleep(150);
  let shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/tps-usage-light.png`, Buffer.from(shot.data, 'base64'));
  await ev(`document.documentElement.setAttribute('data-theme', 'dark')`);
  await sleep(150);
  shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(`${out}/tps-usage-dark.png`, Buffer.from(shot.data, 'base64'));

  // Disclosure toggles leave the chart instances mounted; the selected
  // throughput metric remains the existing saved preference on a reopen.
  await ev(`(() => {
    window.__recordedChart = [...document.querySelectorAll('.us-live-card')].slice(-1)[0].querySelector('.chart');
    document.querySelector('.us-live-details > summary').click();
    document.querySelector('.us-live-details > summary').click();
  })()`);
  assert.equal(await ev(`window.__recordedChart === [...document.querySelectorAll('.us-live-card')].slice(-1)[0].querySelector('.chart')`), true, '折叠展开复用原图表');
  await ev(`delete window.__recordedChart; [...document.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'TPS').click()`);

  // Closing the panel removes its live charts and stops its refresh.
  await ev(`document.querySelector('.usage-head .icon-btn').click()`);
  assert.equal(await ev(`!!document.querySelector('.us-live')`), false, '关闭后实时区随之销毁');
  await ev(`document.querySelector('.sb-item.usage').click()`);
  assert.equal(await ev(`[...document.querySelectorAll('.us-live-group button')].find((b) => b.textContent === 'TPS').getAttribute('aria-pressed')`), 'true', '重开保留既有吞吐量偏好');
  assert.equal(await ev(`document.querySelector('.us-live-details').open`), false, '新视图详情恢复默认收起');
  await ev(`document.querySelector('.usage-head .icon-btn').click()`);

  if (errors.length) throw new Error('页面错误：' + errors.join(' | '));
  console.log('✓ 实时用量 e2e 通过');
  console.log('  API:', `${out}/tps-history.json`);
  console.log('  打开耗时:', opened.dt.toFixed(1) + 'ms', ' 预热读取:', warmMs.toFixed(1) + 'ms');
  console.log('  截图:', `${out}/tps-usage-light.png`, `${out}/tps-usage-dark.png`);
} catch (e) {
  failed = e;
  console.error(e.stack || e.message);
} finally {
  try { page?.close(); } catch { /* closed */ }
  try { await withTimeout(chrome?.close(), 15000, '关闭浏览器'); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  assert.deepEqual(await stopOwned(recordOwned(env), env), [], 'all private fixture processes exited');
  fs.rmSync(runtime, { recursive: true, force: true });
}
if (failed) process.exitCode = 1;
