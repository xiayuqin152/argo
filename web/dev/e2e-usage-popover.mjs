#!/usr/bin/env node
// Terminal usage popover wording (the user's 「哪有 1 亿 token」 question):
// fresh input, output and cache reads sit on their own rows with what each is,
// the context share says whose figure it reproduces, and a compaction count
// that is still being worked out says so. The numbers are that real Codex
// session's. Runs on Chromium and WebKit (--engine); screenshots in both
// appearances go to --shots.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchEngine } from './page-engine.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { opt, shotsDir } from './e2e-args.mjs';

const engine = opt(process.argv, '--engine', 'chromium');
const out = shotsDir(process.argv, '/tmp/argo-usage-popover');
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-usage-popover-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(path.dirname(fileURLToPath(import.meta.url)), 'mock.mjs'), '--home', home, '--fast',
  ...(opt(process.argv, '--web') ? ['--web', opt(process.argv, '--web')] : [])], { stdio: ['ignore', 'pipe', 'inherit'] });
let browser, page;
try {
  const info = await new Promise((resolve, reject) => {
    mock.stdout.on('data', data => { const m = data.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
    mock.once('exit', code => reject(Error('private mock exited ' + code)));
  });
  const origin = `http://127.0.0.1:${info.port}`;
  const api = async (url, body, method = 'POST') => {
    const response = await fetch(origin + url, { method, headers: { authorization: 'Bearer ' + info.token, 'content-type': 'application/json' }, body: JSON.stringify(body) });
    assert.ok(response.ok, url + ' ' + response.status); return response.json();
  };
  const ws = await createProjectFixture(api, 'usage-popover', [roots.api]);
  const terminal = await api('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'codex', context: 'root:' + roots.api, cols: 100, rows: 30 });
  const run = terminal.agent.run;
  const usage = (body) => api(`/__mock/agents/${run}/usage`, body);
  // The session behind the question: 283.7万 fresh input, 21.5万 output and
  // about 1亿 of cache reads over 514 requests, 73,898 of a 475,000 window.
  await usage({ source: 'codex', context: 73898, window: 475000, percent: 13, compactions: 6,
    telemetry: { requests: 514, inputTokens: 2836830, outputTokens: 214600, cacheReadTokens: 104414592, cacheCreationTokens: 0 } });
  await api(`/__mock/agents/${run}/state`, { state: 'done' });
  browser = await launchEngine(engine); page = await browser.connect();
  const errors = [];
  page.on('Runtime.exceptionThrown', p => errors.push(p.exceptionDetails));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: origin + '/?t=' + info.token });
  const ev = source => page.evaluate(source);
  const until = async (source, label) => {
    for (const end = Date.now() + 20000; Date.now() < end; await new Promise(resolve => setTimeout(resolve, 40))) if (await ev(source)) return;
    throw Error('usage popover timeout: ' + label);
  };
  const pass = label => console.log('PASS', engine, label);
  await until(`document.documentElement?.dataset.ready==='1'`, 'ready');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`!!__loom.term.paneOf(${JSON.stringify(terminal.id)})`, 'Agent pane');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(terminal.id)})`);
  const button = `document.querySelector('.pane[data-term="${terminal.id}"] .pane-usage')`;
  await until(`!!${button}`, 'usage button');
  await ev(`${button}.click()`);
  await until(`!!document.querySelector('.usage-pop')`, 'popover open');

  const row = label => `[...document.querySelectorAll('.usage-pop .up-row')].find(r => r.querySelector('.k').firstChild.textContent === ${JSON.stringify(label)})`;
  const value = label => ev(`${row(label)}?.querySelector('.v').textContent`);
  const shotPop = async name => {
    const box = await ev(`(() => { const r = document.querySelector('.usage-pop').getBoundingClientRect(); return { x: Math.max(0, r.left - 24), y: Math.max(0, r.top - 24), width: r.width + 48, height: r.height + 48 }; })()`);
    const shot = await page.send('Page.captureScreenshot', { format: 'png', clip: { ...box, scale: 1 } });
    fs.writeFileSync(path.join(out, `${name}-${engine}.png`), Buffer.from(shot.data, 'base64'));
  };
  const appearance = mode => ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(mode)}; applyAppearance(); return document.documentElement.dataset.theme; })`);

  // 1. Cumulative counters: three rows, each saying what it is.
  await until(`!!${row('缓存读')}`, 'cache read row');
  assert.equal(await ev(`document.querySelector('.usage-pop .up-sub')?.textContent`), '整个会话累计（不是当前上下文占用）');
  assert.equal(await value('未缓存输入'), '283.7万');
  assert.equal(await value('输出'), '21.5万');
  assert.equal(await value('缓存读'), '1亿 · 514 次请求');
  const note = await ev(`${row('缓存读')}.querySelector('small').textContent`);
  assert.ok(note.includes('每次请求都会重复读入已有上下文') && note.includes('单价远低于输入'), note);
  assert.equal(await ev(`${row('累计消耗')} === undefined`), true, 'no vague 累计消耗 row once the counters are known');
  assert.doesNotMatch(await ev(`document.querySelector('.usage-pop').textContent`), /input_tokens|token_count/);
  pass('未缓存输入 / 输出 / 缓存读 on their own rows, cache reads explained');

  // 2. Context share: Codex's own 13% (raw ratio 16%), with the reason on hover.
  assert.equal(await value('上下文占用'), '7.4万 / 47.5万 · 13%');
  assert.match(await ev(`${row('上下文占用')}.querySelector('.v').title`), /与 Codex 底栏一致.*1\.2 万固定内容/);
  assert.equal(await value('压缩'), '6 次');
  pass('context share 13% like the Codex footer, compactions 6');

  // 3. Both appearances.
  assert.equal(await appearance('light'), 'light');
  await shotPop('usage-popover-light');
  assert.equal(await appearance('dark'), 'dark');
  assert.equal(await ev(`getComputedStyle(document.querySelector('.usage-pop .up-sub')).borderTopColor !== getComputedStyle(document.querySelector('.usage-pop')).backgroundColor`), true, 'the sub-heading rule is visible in dark');
  await shotPop('usage-popover-dark');
  pass('screenshots in light and dark');

  // 4. A big transcript still being counted says so instead of a bare dash.
  await usage({ compactions: -1, compactionNote: '会话记录较大，正在分段统计压缩次数（已读 40%）' });
  await until(`${row('压缩')}?.querySelector('.v').textContent === '统计中'`, 'counting');
  assert.match(await ev(`${row('压缩')}.querySelector('.v').title`), /已读 40%/);
  await shotPop('usage-popover-counting-dark');
  assert.equal(await appearance('light'), 'light');
  await shotPop('usage-popover-counting-light');
  pass('compactions 统计中 with progress on hover');

  // 5. Claude Code: the share counts input tokens only (its documented
  // example, 15500 of 200000, is 8%); cache writes get their own row.
  await usage({ source: 'statusline', context: 15500, window: 200000, percent: 8, compactions: 1, compactionNote: '',
    telemetry: { requests: 14, inputTokens: 8500, outputTokens: 1200, cacheReadTokens: 2000, cacheCreationTokens: 5000 } });
  await until(`${row('缓存写')}?.querySelector('.v').textContent === '5000'`, 'Claude cache write row');
  assert.equal(await value('上下文占用'), '1.6万 / 20万 · 8%');
  assert.match(await ev(`${row('上下文占用')}.querySelector('.v').title`), /与 Claude Code 一致，只算输入侧/);
  assert.match(await ev(`${row('缓存写')}.querySelector('small').textContent`), /单价略高于输入/);
  await shotPop('usage-popover-claude-light');
  pass('Claude share input-side only, cache write row');

  // 6. No counters reported: one honest row with the reason on hover.
  await usage({ telemetry: null, source: 'codex' });
  await until(`!!${row('累计消耗')}`, 'unknown consumption row');
  assert.equal(await value('累计消耗'), '—');
  assert.equal(await ev(`${row('累计消耗')}.querySelector('.v').title`), 'Codex 的会话记录里没有这一项');
  assert.equal(await ev(`!document.querySelector('.usage-pop .up-sub')`), true);
  pass('missing counters say why');

  assert.deepEqual(errors, []);
} finally {
  page?.close(); await browser?.close();
  if (mock.exitCode === null) { mock.kill('SIGTERM'); await new Promise(resolve => mock.once('exit', resolve)); }
  fs.rmSync(home, { recursive: true, force: true });
}
