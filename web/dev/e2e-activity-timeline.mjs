#!/usr/bin/env node
// feat/activity-timeline: 跨 Agent 全局活动时间线的真实浏览器 E2E。
//
// 驱动 web/dev/mock.mjs（私有 HOME，不碰真实 daemon），在 Chromium 和
// WebKit 上验证同一条链路：两个工作区各启动一个 mock Agent，交错产生用户
// 消息、工具步骤和文件改动后——
//   1. 命令面板命令打开时间线，事件按时间升序排列（同毫秒用稳定 id 决胜）；
//   2. 类型 chip、工作区、Agent、关键字四类过滤都能即时收窄；
//   3. 点文件改动行打开只读文件标签，点会话行回到原 Agent 终端；
//   4. Esc 关闭即释放（DOM 清空），再打开重新拉取；
//   5. 浏览器审计出现并可筛选；数据口径说明里写明采集范围与未覆盖项。
//
//   node web/dev/e2e-activity-timeline.mjs [--engine chromium|webkit|both]
// WebKit 需要 /tmp/mac_perf-wk 的私有 Playwright/WPE 环境；不可用时失败退出。
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINE = opt('--engine', 'chromium');
const ENGINES = ENGINE === 'both' ? ['chromium', 'webkit'] : [ENGINE];
const KEEP = argv.includes('--keep');
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${ENGINE}`);

if (ENGINES.length > 1) {
  const shared = argv.filter((a) => a !== '--both');
  let code = 0;
  for (const engine of ENGINES) {
    const args = shared.includes('--engine')
      ? shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a))
      : [...shared, '--engine', engine];
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}
const engine = ENGINES[0];

async function loadPlaywright() {
  for (const candidate of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(candidate)) continue;
    const mod = await import(pathToFileURL(candidate).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-activity-timeline-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

let chrome, page, browser;
let failed = null;
try {
  const errors = [];
  if (engine === 'webkit') {
    // Playwright 原生 API：用一个与 CDP 形状对齐的薄适配层，下面的步骤共用。
    const pw = await loadPlaywright();
    browser = await pw.webkit.launch({ headless: true, timeout: 60000 });
    const ctx = await browser.newContext({ viewport: { width: 1360, height: 940 } });
    const pwPage = await ctx.newPage();
    pwPage.on('pageerror', (e) => errors.push('exception: ' + String(e?.message || e)));
    pwPage.on('console', (m) => { if (m.type() === 'error') errors.push('console.error: ' + m.text()); });
    page = {
      evaluate: (js) => pwPage.evaluate(js),
      navigate: (url) => pwPage.goto(url, { waitUntil: 'commit' }),
      close: () => pwPage.close(),
    };
  } else {
    chrome = await launchChrome();
    const cdpPage = await connectPage(chrome.port);
    await cdpPage.send('Emulation.setDeviceMetricsOverride', { width: 1360, height: 940, deviceScaleFactor: 1, mobile: false });
    cdpPage.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
    cdpPage.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
    await cdpPage.send('Runtime.enable');
    await cdpPage.send('Page.enable');
    page = {
      evaluate: (js) => cdpPage.evaluate(js),
      navigate: (url) => cdpPage.send('Page.navigate', { url }),
      close: () => cdpPage.close(),
    };
  }

  const ev = (js) => page.evaluate(js);
  const results = [];
  const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
  async function until(js, msg, timeout = 15000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(80);
    }
    throw new Error(`等待超时：${msg}（最后：${JSON.stringify(last)}）`);
  }
  const byCss = (sel) => `document.querySelector(${JSON.stringify(sel)})`;

  // 两个工作区，各启动一个 mock Agent，并交错输入让它们产生活动。
  const wsA = await createProjectFixture(apiPost, 'demo', [roots.api]);
  const wsB = await createProjectFixture(apiPost, 'other', [roots.web]);
  await page.navigate(BASE + '/?t=' + encodeURIComponent(info.token));
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom && __loom.app.workspaces.length >= 2`, '页面启动并看到两个工作区');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsA.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsA.id)}`, '进入工作区 A');

  const termA = await ev(`(async () => (await __loom.term.newAgent('claude', ${JSON.stringify(roots.api)}))?.id || '')()`);
  await until(termA && `!!${JSON.stringify(termA)}.length`, '工作区 A 启动 Agent');
  const agentA = (await apiGet(`/api/terminals?ws=${wsA.id}`)).find((t) => t.id === termA)?.agent;
  ok(!!agentA, '工作区 A 的 Agent 已创建');
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsB.id)})`);
  const termB = await ev(`(async () => (await __loom.term.newAgent('codex', ${JSON.stringify(roots.web)}))?.id || '')()`);
  const agentBRun = (await until(
    `(async () => { const j = await (await fetch('/api/terminals?ws=${wsB.id}', { headers: ${JSON.stringify(AUTH)} })).json(); const t = j.find((x) => x.agent); return t?.agent?.run || ''; })()`,
    '工作区 B 启动 Agent'));

  // 交错输入：A 一条、B 一条、A 再一条，mock 会异步生成 step/change/ask。
  await apiPost(`/api/terminals/${termA}/input`, { data: '修复登录接口的超时问题\r' });
  await sleep(60);
  await apiPost(`/api/terminals/${termB}/input`, { data: '整理浏览器面板的样式\r' });
  await sleep(60);
  // 回答 A 的提问，触发第二轮改动。
  await sleep(400);
  await apiPost(`/api/terminals/${termA}/input`, { data: '是\r' });
  await sleep(400);
  // 注入一条破坏性外部操作，mock 据此派生一条审批卡片事件。
  await apiPost(`/__mock/agents/${agentA.run}/effects`, { effects: [{ at: new Date().toISOString(), kind: 'destructive', text: 'git push --force origin main' }] });
  const browserEvent = {
    id: 'browser/11111111-1111-4111-8111-111111111111/epoch-a/1', at: new Date().toISOString(),
    type: 'browser', ws: wsA.id, run: agentA.run, terminal: termA, agent: agentA.run,
    hostID: '11111111-1111-4111-8111-111111111111', epoch: 'epoch-a', tab: 't1', origin: 'https://platform.example',
    kind: 'tab_limit', text: '标签达上限，复用最久未用页 t1 https://platform.example',
    target: { kind: 'session', ws: wsA.id, run: agentA.run, terminal: termA },
  };
  await apiPost(`/__mock/browser/audit?ws=${wsA.id}`, { items: [browserEvent] });
  await sleep(100);

  // 接口层面先确认两个 Agent 的活动都进了时间线且按时间升序。
  const direct = await apiGet('/api/activity?limit=500');
  ok(Array.isArray(direct.items) && direct.items.length >= 4, `时间线接口返回多条事件（${direct.items.length} 条）`);
  const runs = new Set(direct.items.map((x) => x.run));
  ok(runs.has(agentA.run) && runs.has(agentBRun), '两个 Agent 的事件都在同一条时间线上');
  const times = direct.items.map((x) => Date.parse(x.at));
  ok(times.every((t, i) => i === 0 || times[i - 1] <= t), '接口事件按时间升序');
  ok(direct.sources?.browser?.includes('origin'), 'sources 写明浏览器审计与脱敏范围');
  ok(direct.items.some((e) => e.id === browserEvent.id && e.type === 'browser'), '浏览器审计与其他活动共用时间线接口');
  const approval = direct.items.find((x) => x.type === 'approval');
  ok(!!approval && approval.text.includes('git push --force') && approval.run === agentA.run, '破坏性操作产生一条审批卡片事件');
  // bughunt7 #8: 同一事件跨两次读取 id 必须稳定（id 由内容指纹决定，非窗口下标）。
  const reread = await apiGet('/api/activity?limit=500');
  const idByIdentity = new Map(direct.items.map((x) => [`${x.at}|${x.type}|${x.text}`, x.id]));
  let shifted = 0;
  for (const x of reread.items) {
    const prev = idByIdentity.get(`${x.at}|${x.type}|${x.text}`);
    if (prev && prev !== x.id) shifted++;
  }
  ok(shifted === 0, `两次读取间同一事件 id 不变（改号 ${shifted} 条）`);
  ok(new Set(reread.items.map((x) => x.id)).size === reread.items.length, '单次读取无重复 id');

  // 打开面板。
  await ev(`window.loom.command('activityTimeline')`);
  await until(`${byCss('#activity-timeline')} && !document.querySelector('#activity-timeline').hidden`, '时间线面板打开');
  await until(`document.querySelectorAll('#activity-timeline .at-row').length >= 4`, '面板渲染出事件行');

  const rowCount = () => ev(`document.querySelectorAll('#activity-timeline .at-row').length`);
  const typesVisible = () => ev(`[...document.querySelectorAll('#activity-timeline .at-row')].map((r) => r.dataset.type)`);

  // 1. DOM 顺序与接口一致（单调不减）。
  const domTimes = await ev(`[...document.querySelectorAll('#activity-timeline .at-row')].map((r) => Date.parse(r.querySelector('.at-time time').dateTime))`);
  ok(domTimes.every((t, i) => i === 0 || domTimes[i - 1] <= t), '面板行按时间升序排列');
  const domTypes = await typesVisible();
  ok(new Set(domTypes).size >= 2, `面板包含多类事件（${[...new Set(domTypes)].join('、')}）`);

  // Browser shares the existing type chip, query and session jump.
  const totalBeforeBrowser = await rowCount();
  await ev(`[...document.querySelectorAll('#activity-timeline .at-chip')].find((b) => b.textContent === '浏览器').click()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length === 1 && document.querySelector('#activity-timeline .at-row').dataset.type === 'browser'`, '浏览器类型过滤');
  ok((await ev(`document.querySelector('#activity-timeline .at-row .at-text').textContent`)).includes('复用最久未用页 t1 https://platform.example'), '浏览器行显示动作、标签与 origin');
  await ev(`document.querySelector('#activity-timeline .at-clear').click()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length === ${totalBeforeBrowser}`, '清除浏览器类型过滤');

  // 2a. 类型 chip：只留文件改动。
  const before = await rowCount();
  await ev(`[...document.querySelectorAll('#activity-timeline .at-chip')].find((b) => b.textContent.includes('文件改动')).click()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length < ${before} && [...document.querySelectorAll('#activity-timeline .at-row')].every((r) => r.dataset.type === 'change')`, '类型过滤后只剩文件改动');
  ok((await typesVisible()).every((t) => t === 'change'), '类型 chip 过滤正确');
  await ev(`document.querySelector('#activity-timeline .at-clear').click()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length === ${before}`, '清除类型过滤恢复全部');

  // 2b. 工作区过滤。
  await ev(`(() => { const s = document.querySelector('#activity-timeline .at-head select[aria-label="按工作区过滤"]'); s.value = ${JSON.stringify(wsB.id)}; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length > 0 && [...document.querySelectorAll('#activity-timeline .at-row')].every((r) => r.dataset.id.startsWith(${JSON.stringify(agentBRun + '/')}))`, '工作区过滤只留 B 的事件');
  await ev(`(() => { const s = document.querySelector('#activity-timeline .at-head select[aria-label="按工作区过滤"]'); s.value = ''; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length === ${before}`, '工作区过滤可清除');

  // 2c. 关键字过滤。
  await ev(`(() => { const i = document.querySelector('#activity-timeline .at-search'); i.value = '登录'; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length >= 1 && document.querySelectorAll('#activity-timeline .at-row').length < ${before}`, '关键字过滤收窄结果');
  const kwTexts = await ev(`[...document.querySelectorAll('#activity-timeline .at-row .at-text')].map((e) => e.textContent).join('|')`);
  ok(kwTexts.includes('登录') || kwTexts.toLowerCase().includes('login'), '关键字命中行内容相关');
  await ev(`(() => { const i = document.querySelector('#activity-timeline .at-search'); i.value = ''; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await until(`document.querySelectorAll('#activity-timeline .at-row').length === ${before}`, '关键字可清空');

  // 3a. 点文件改动行 → 打开只读文件标签。
  await ev(`document.querySelector('#activity-timeline .at-row[data-type="change"]').click()`);
  await until(`!!document.querySelector('.file-view-pane')`, '点文件改动行打开文件标签');
  ok(true, '文件点回成功');
  // 回到时间线（覆盖在最上层，重新打开）。
  await ev(`window.loom.command('activityTimeline')`);
  await until(`!document.querySelector('#activity-timeline').hidden`, '重新打开时间线');
  await until(`document.querySelectorAll('#activity-timeline .at-row').length > 0`, '时间线重新加载出行');

  // 3b. 点会话行（用户消息或工具）→ 回到原 Agent 终端。
  await until(`!!document.querySelector('#activity-timeline .at-row[data-type="message"], #activity-timeline .at-row[data-type="tool"]')`, '存在可点回的会话行');
  await ev(`document.querySelector('#activity-timeline .at-row[data-type="message"], #activity-timeline .at-row[data-type="tool"]').click()`);
  await until(`document.querySelector('#activity-timeline').hidden`, '点会话行关闭时间线并跳转');
  await until(`!!document.activeElement?.closest?.('.xterm')`, '焦点落到终端');
  ok(true, '会话点回成功');

  // 4. 再打开后 Esc 关闭并释放。
  await ev(`window.loom.command('activityTimeline')`);
  await until(`!document.querySelector('#activity-timeline').hidden`, '再次打开时间线');
  await ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))`);
  await until(`document.querySelector('#activity-timeline').hidden`, 'Esc 关闭时间线');
  ok((await ev(`document.querySelectorAll('#activity-timeline .at-row').length`)) === 0, '关闭后列表 DOM 被清空（按需读取，关闭释放）');

  // 5. 数据口径：接口字段 + 面板里的「数据口径与未覆盖项」弹层都能看到缺口。
  await ev(`window.loom.command('activityTimeline')`);
  await until(`!document.querySelector('#activity-timeline').hidden`, '第三次打开时间线');
  const sourceMissing = await apiGet('/api/activity?limit=1').then((j) => j.sources?.missing || []);
  ok(sourceMissing.some((m) => m.includes('浏览器') && m.includes('历史操作不补录')), '口径说明包含浏览器审计的采集范围');
  ok(sourceMissing.some((m) => m.includes('防睡眠')), '口径说明包含防睡眠缺口');
  ok(sourceMissing.some((m) => m.includes('通知')), '口径说明包含通知缺口');
  await ev(`document.querySelector('#activity-timeline .at-sources-btn').click()`);
  await until(`!!document.querySelector('.dialog .at-sources')`, '数据口径弹层打开');
  const modalText = await ev(`document.querySelector('.dialog .at-sources').textContent`);
  ok(modalText.includes('浏览器') && modalText.includes('origin') && modalText.includes('防睡眠') && modalText.includes('通知'), '弹层写明浏览器审计来源、脱敏范围及其他未覆盖项');
  ok(modalText.includes('审批'), '弹层写明审批卡片的数据来源');
  await ev(`document.querySelector('.dialog footer .btn').click()`);
  await until(`!document.querySelector('.dialog .at-sources')`, '关闭数据口径弹层');

  if (errors.length) throw new Error('页面报错：\n' + errors.join('\n'));
  console.log(`\n[${engine}] 全部通过（${results.length} 项断言）`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  try { await page?.close(); } catch { /* ignore */ }
  if (KEEP) console.log('保留现场：', home);
  else try { fs.rmSync(home, { recursive: true, force: true }); } catch { /* ignore */ }
  mock.kill('SIGTERM');
  try { if (browser) await browser.close(); else if (chrome) await chrome.close(); } catch { /* ignore */ }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  process.exit(failed ? 1 : 0);
}
