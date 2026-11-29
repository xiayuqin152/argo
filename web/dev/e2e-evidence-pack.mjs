#!/usr/bin/env node
// Evidence-pack acceptance on a real private loomd and both browser engines.
// extcli, the Agent CLI and the Mac browser host are local fixtures; no real
// internal platform, model, user daemon or production browser is touched.
//   node web/dev/e2e-evidence-pack.mjs --engine both [--loomd PATH] [--shots DIR]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { startExtRuntime } from './ext-runtime.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { loomdBinary, opt, shotsDir, trackTestEnv } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', argv.includes('--both') ? 'both' : 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => e === 'chromium' || e === 'webkit')) throw new Error('--engine 需要 chromium|webkit|both');
const SHOTS = shotsDir(argv, '/tmp/argo-evidence-pack-e2e');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (engines.length > 1) {
  const shared = argv.filter((a) => a !== '--both');
  if (!argv.includes('--shots')) shared.push('--shots', SHOTS);
  if (!argv.includes('--loomd')) shared.push('--loomd', loomdBinary(argv));
  let code = 0;
  for (const engine of engines) {
    const args = shared.includes('--engine') ? shared.map((a, i) => (shared[i - 1] === '--engine' ? engine : a)) : [...shared, '--engine', engine];
    const child = spawn(process.execPath, [process.argv[1], ...args], { stdio: 'inherit' });
    code = await new Promise((r) => child.on('exit', (c) => r(c ?? 1)));
    if (code) break;
  }
  process.exit(code);
}

const engine = engines[0];
const runtime = await startExtRuntime(argv);
trackTestEnv(runtime.env);
const { base: BASE, info, roots, fake } = runtime;
const results = [], browserCommands = [], pageErrors = [];
const ok = (condition, message) => {
  if (!condition) throw new Error('断言失败：' + message);
  results.push(message);
  console.log(`  ✓ [${engine}] ${message}`);
};
let browser = null, host = null, failed = null;

try {
  const ws = await createProjectFixture((p, b, m) => runtime.api(m, p, b), 'Evidence pack', [roots.apiWt]);
  const CTX = 'root:' + roots.apiWt;
  await runtime.pageApi('POST', '/api/ext/example/switch', { ext: true });
  const agent = await runtime.api('POST', '/api/agents', { ws: ws.id, cwd: roots.apiWt, context: CTX, profile: 'FakeAgent', cols: 110, rows: 28 });

  // A minimal Mac host: catalog adoption is real; the three evidence commands
  // are answered with bounded mock page data and their caller is checked.
  host = new WebSocket(`ws://127.0.0.1:${info.port}/api/browser/host`, { headers: { Authorization: 'Bearer ' + info.token, Origin: BASE } });
  const inbox = [];
  let onCommand = null;
  host.onmessage = (event) => {
    const message = JSON.parse(event.data);
    if (message.type === 'command' && onCommand) onCommand(message); else inbox.push(message);
  };
  await new Promise((resolve, reject) => { host.onopen = resolve; host.onerror = () => reject(new Error('浏览器宿主连接失败')); });
  const next = async (type) => {
    for (let i = 0; i < 400; i++) {
      const at = inbox.findIndex((m) => m.type === type);
      if (at >= 0) return inbox.splice(at, 1)[0];
      await sleep(25);
    }
    throw new Error('宿主没收到 ' + type);
  };
  const hello = await next('hello');
  const send = (message) => host.send(JSON.stringify({ ...message, epoch: hello.epoch }));
  send({ type: 'ready', protocol: 1, revision: hello.revision });
  send({ type: 'grant', token: 'evidence-grant', workspace: '*' });
  await next('grantState');
  send({ type: 'adopt', requestId: 'evidence-adopt', provisional: 'evidence-tab', ws: ws.id, url: 'https://shop.example/checkout', user: true });
  const adopted = await next('adopted');
  const tab = adopted.tab.id;
  onCommand = (message) => {
    browserCommands.push(message);
    const at = new Date().toISOString();
    let result;
    if (message.op === 'snapshot') result = { title: '结算失败 password=hunter2!', url: 'https://shop.example/checkout?token=abcdef123456!', snapshot: '可见错误：支付请求失败 token=abcdef123456!' };
    else if (message.op === 'console') result = { total: 1, entries: [{ seq: 1, level: 'error', text: 'Uncaught TypeError password=hunter2!', stack: 'pay@https://shop.example/app.js:10:5', at }] };
    else if (message.op === 'network') result = { total: 1, entries: [{ seq: 2, method: 'POST', url: 'https://shop.example/api/pay', status: 500, duration: 120, body: '{"error":"token=abcdef123456!"}', at }] };
    else { send({ type: 'reply', id: message.id, ok: false, error: 'unexpected ' + message.op }); return; }
    send({ type: 'reply', id: message.id, ok: true, result });
  };

  browser = await launchEngine(engine, [], runtime.env);
  const page = await browser.connect();
  page.on('Runtime.exceptionThrown', (p) => pageErrors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 960, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `(() => {
    window.__posts = [];
    window.loom = { shell: { build: 1, caps: ['browser.problems', 'browser.quote'] } };
    window.webkit = { messageHandlers: { loom: { postMessage: (m) => window.__posts.push(m) } } };
    window.__download = ''; window.__blobText = '';
    const create = URL.createObjectURL;
    URL.createObjectURL = function (blob) { blob.text().then((text) => { window.__blobText = text; }); return create.call(URL, blob); };
    const click = HTMLAnchorElement.prototype.click;
    HTMLAnchorElement.prototype.click = function () { if (this.download) { window.__download = this.download; return; } return click.call(this); };
  })();` });
  const ev = (js) => page.evaluate(js);
  const until = async (js, message, timeout = 20000) => {
    const end = Date.now() + timeout;
    let last;
    while (Date.now() < end) {
      try { last = typeof js === 'function' ? await js() : await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(60);
    }
    throw new Error(`等待超时：${message}（最后 ${JSON.stringify(last)}）`);
  };
  const shot = async (name) => {
    const result = await page.send('Page.captureScreenshot', { format: 'png' });
    fs.writeFileSync(path.join(SHOTS, `${engine}-${name}.png`), Buffer.from(result.data, 'base64'));
  };
  const setField = async (selector, value) => {
    await ev(`(() => { const el = document.querySelector(${JSON.stringify(selector)}); el.value = ${JSON.stringify(value)}; el.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  };
  const collectIdle = () => until(`document.querySelector('.ep-collect') && !document.querySelector('.ep-collect').disabled`, '采集完成', 30000);

  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1' && document.documentElement.dataset.ext === 'on'`, '页面与内部适配就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && !!__loom.term.paneOf(${JSON.stringify(agent.id)})?.agent`, 'Agent 终端就绪');
  await ev(`(() => { __loom.app.ui.browser = __loom.app.ui.browser || {}; __loom.app.ui.browser.evpack = { tab: ${JSON.stringify(tab)}, run: null }; return !!__loom.term.addPane({ k: 'browser', id: 'evpack' }, { ctx: ${JSON.stringify(CTX)} }); })()`);
  await until(`document.querySelector('.bw-evidence') && !document.querySelector('.bw-evidence').hidden`, '浏览器工具栏证据包入口');

  // The shell need not support appearance for independent page actions.
  await ev(`document.querySelector('[data-op="pageMenu"]').click()`);
  await until(`[...document.querySelectorAll('.menu [role="menuitem"]')].some((el) => el.textContent.includes('生成排障证据包'))`, '页面菜单保留独立能力入口');
  ok(await ev(`!document.querySelector('.menu').textContent.includes('网页暗色设置')`), '缺少外观能力时只隐藏网页暗色选项');
  await shot('page-menu');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape' });

  await ev(`document.querySelector('.bw-evidence').click()`);
  await until(`document.querySelector('.ep-section[data-section="page"]')`, '浏览器页面摘要预览');
  await collectIdle();
  ok(await ev(`document.querySelector('.ep-dialog').parentElement.hasAttribute('data-native-overlay')`), '证据包弹层注册 data-native-overlay');
  ok(await ev(`['page','console','network'].every((id) => !!document.querySelector('.ep-section[data-section="' + id + '"]'))`), '工具栏一键生成页面、console、network 三段');
  const firstText = await ev(`document.querySelector('.ep-sections').textContent`);
  ok(!firstText.includes('hunter2') && !firstText.includes('abcdef123456') && firstText.includes('***'), '浏览器证据在预览前已脱敏');
  ok(browserCommands.length >= 3 && browserCommands.every((m) => ['snapshot', 'console', 'network'].includes(m.op) && m.caller?.user === true), '浏览器内容仅以用户 caller 调用现有只读操作');

  await setField('.ep-psm', 'ad.demo');
  await setField('.ep-expr', 'sum:rate:ad.demo.result{result=*}');
  await setField('.ep-mr', 'demo/svc-api!11');
  await ev(`document.querySelector('.ep-collect').click()`);
  await until(`['logs','metrics','checks'].every((id) => !!document.querySelector('.ep-section[data-section="' + id + '"]'))`, '平台证据预览', 30000);
  await collectIdle();
  ok(await ev(`document.querySelectorAll('.ep-section').length === 6`), '页面、console、network、PSM、Bosun、MR 共六段');
  ok(await ev(`document.querySelector('.ep-range').value === '15m' && document.querySelector('.ep-section[data-section="logs"] .ep-window').textContent.includes('时间窗')`), '默认时间窗为最近 15 分钟且逐段显示来源/窗口');
  const logCall = fake.calls().find((args) => args.includes('search-prod-instance-log'));
  const option = (name) => { const i = logCall.indexOf(name); return i >= 0 ? logCall[i + 1] : ''; };
  ok(Number(option('--end')) - Number(option('--start')) === 900, 'PSM 查询使用同一截止时间的 900 秒窗口');
  ok(fake.calls().some((args) => args.includes('bosun') && args.includes('sum:rate:ad.demo.result{result=*}')), 'Bosun 使用 mock 曲线查询');
  ok(await ev(`document.querySelector('.ep-section[data-section="checks"]').textContent.includes('Unit Test')`), 'MR 失败检查复用失败日志摘录');
  await shot('preview');

  await ev(`document.querySelector('.ep-section[data-section="console"] input[type="checkbox"]').click()`);
  await ev(`document.querySelector('.ep-export').click()`);
  await until(`window.__download && window.__blobText`, 'Markdown 导出');
  const markdown = await ev('window.__blobText');
  ok((await ev('window.__download')).endsWith('.md'), '导出为 Markdown 文件');
  ok(markdown.includes('## 浏览器页面摘要') && markdown.includes('## PSM 日志') && markdown.includes('## Bosun 曲线') && markdown.includes('## MR 失败检查日志'), '导出包含已勾选来源');
  ok(!markdown.includes('## 浏览器 console 错误'), '取消勾选的段不进入导出');
  ok(!markdown.includes('hunter2') && !markdown.includes('abcdef123456'), '导出内容与脱敏预览一致');
  ok(Buffer.byteLength(markdown, 'utf8') <= 200 * 1024, '导出不超过 200 KiB');

  await ev(`document.querySelector('.ep-section[data-section="console"] input[type="checkbox"]').click()`);
  const inputFile = path.join(runtime.home, 'agent-input-' + agent.agent.run);
  const beforeInput = fs.existsSync(inputFile) ? fs.readFileSync(inputFile, 'utf8') : '';
  await ev(`document.querySelector('.ep-attach').click()`);
  await until(`document.querySelector('.ac-name')?.textContent.includes('排障证据包')`, '证据包进入 Agent 引用附件');
  ok(await ev(`!document.querySelector('.ep-dialog') && document.querySelector('.dq-input')`), '附件只进入输入框并关闭证据弹层');
  const afterInput = fs.existsSync(inputFile) ? fs.readFileSync(inputFile, 'utf8') : '';
  ok(afterInput === beforeInput, '放进附件后没有自动回车或写入 Agent 终端');
  await until(async () => {
    const catalog = await runtime.api('GET', '/api/browser/tabs?ws=' + encodeURIComponent(ws.id));
    return catalog.tabs.find((t) => t.id === tab)?.grantedRuns?.includes(agent.agent.run);
  }, '复用引用此页授权');
  ok(true, '包含浏览器证据时按现有 grant 路径授权给目标 Agent');

  await ev(`document.querySelector('.ep-composer-attach').click()`);
  await until(`[...document.querySelectorAll('.menu [role="menuitem"]')].some((e) => e.textContent.includes('排障证据包'))`, 'Agent 附件菜单');
  await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find((e) => e.textContent.includes('排障证据包')).click()`);
  await until(`document.querySelector('.ep-target')?.value === ${JSON.stringify(agent.id)}`, '附件入口预选当前 Agent');
  ok(true, 'Agent 输入框附件菜单打开同一弹层并预选目标');
  await ev(`document.querySelector('.ep-dialog .dlg-close').click()`);
  await ev(`import('/js/palette.js').then((m) => m.openPalette('commands', '排障证据'))`);
  await until(`document.querySelector('.palette [role="option"][aria-label="生成排障证据包…"]')`, '命令面板入口');
  ok(true, '命令面板可检索「生成排障证据包…」');
  await ev(`import('/js/palette.js').then((m) => m.closePalette())`);

  const writes = fake.calls().filter((args) => ['merge', 'close', 'reopen', 'operate', 'comment'].some((op) => args.includes(op)));
  ok(writes.length === 0, 'mock 平台没有任何外部写操作');
  ok(pageErrors.length === 0, '页面没有异常' + (pageErrors.length ? '：' + pageErrors.join(' | ') : ''));
  console.log(`PASS [${engine}] ${results.length} 项证据包验收`);
} catch (e) {
  failed = e;
  console.error(`✗ [${engine}]`, e.stack || e);
  try {
    const page = await browser?.connect();
    console.error('Page errors:', JSON.stringify(pageErrors));
    console.error('Diagnostics:', JSON.stringify(await page.evaluate(`({commands: window.loom?.commands?.().filter((x) => x.toLowerCase().includes('evidence')), evidenceButton: document.querySelector('.bw-evidence')?.outerHTML, ext: document.documentElement.dataset.ext})`)));
    console.error(await page.evaluate(`document.body.innerText`));
  } catch { /* page already closed */ }
} finally {
  try { host?.close(); } catch { /* already closed */ }
  await browser?.close();
  await runtime.close();
}
if (failed) process.exit(1);
