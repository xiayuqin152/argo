#!/usr/bin/env node
// Run against an isolated mock server and a temporary home. --shots DIR saves
// both themes, a compact pane, and the composer over an existing conversation.
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const SHOTS = opt('--shots') || null;
const KEEP = argv.includes('--keep');

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-session-start-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiPost = async (p, body, method = 'POST') => (await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) })).json();

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
page.on('Log.entryAdded', (p) => { if (p.entry.level === 'error') errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || '')); });
await page.send('Runtime.enable');
await page.send('Log.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });


const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const results = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`), Buffer.from(r.data, 'base64'));
}
const size = (width, height) => page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
const theme = (value) => ev(`(async () => { __loom.app.settings.uiAppearance = '${value}'; (await import('/js/appearance.js')).applyAppearance(false); })()`);
const input = `document.querySelector('.ctx-space:not([hidden]) .start-input')`;
const start = `document.querySelector('.ctx-space:not([hidden]) .start-submit')`;
const goal = '检查最近的构建记录，找出启动变慢的原因。';
let failed = null;
try {
  const a = await createProjectFixture(apiPost, 'Atlas', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await apiPost('/api/workspaces/' + a.id, { name: 'default' }, 'PUT');
  const b = await createProjectFixture(apiPost, 'Argo', [roots.tools], { focus: [roots.tools] });
  await apiPost('/api/workspaces/' + b.id, { name: '发布准备' }, 'PUT');
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(a.id)} && __loom.term.workspaceStatus() === 'ready'`, '进入 Atlas');
  ok(await ev(`__loom.app.settings.workspaceMode === 'terminal' && document.querySelector('.start-shell') != null`), '原有终端工作流默认保留');
  await ev(`document.querySelector('.sb-mode[data-mode=session]').click()`);
  await until(`!!${input} && document.querySelector('.start-cli option[value="codex"]') != null`, '直接显示输入框');
  await ev(`document.querySelector('.ws-card[data-active=true] .ws-compose').click()`);
  await until(`document.activeElement === ${input}`, '工作区入口聚焦当前目录');
  ok(await ev(`!document.querySelector('.sb-compose') && document.querySelector('.ws-card[data-active=true] .ws-compose').checkVisibility()`), '新会话只在所属工作区显示');
  ok(await ev(`document.activeElement === ${input} && ${start}.disabled`), '新会话聚焦输入框，空消息不可提交');
  ok(await ev(`!!document.querySelector('.ws-card[data-active=true] .ws-compose[aria-label$="新会话"] svg') && document.querySelector('.ws-card[data-active=true] .ws-compose').innerText === ''`), '入口只显示图标，保留无障碍名称');
  await ev(`const picker = document.querySelector('.start-cli'); picker.value = 'codex'; picker.dispatchEvent(new Event('change')); ${input}.focus()`);
  await page.send('Input.insertText', { text: goal });
  await ev(`__loom.term.showContext(__loom.app.ui.ctx); 0`);
  ok(await ev(`document.activeElement === ${input} && ${input}.value === ${JSON.stringify(goal)}`), '同一上下文重绘保留输入和焦点');
  await ev(`localStorage.setItem('loom.agent.recent.' + __loom.activeHostID(), JSON.stringify(['unavailable', 'codex']));
    document.querySelector('.sb-mode[aria-pressed=false]').click()`);
  ok(await ev(`document.querySelector('.start-again')?.innerText.includes('Codex') && document.querySelector('.start-again').title.includes(${JSON.stringify(roots.api)})`), '只提供本机最近可用的 CLI，沿用当前目录');
  ok(await ev(`document.querySelector('.start-terminal.primary')?.checkVisibility() && !${input} && __loom.app.settings.workspaceMode === 'terminal'`), '终端模式保留一键启动终端');
  await shot('terminal-mode');
  await ev(`document.querySelector('.tabbar .workspace-tools').click(); 0`);
  ok(await ev(`document.querySelector('.menu')?.innerText.includes('工作区文件')`), '终端模式的工作区菜单保留文件入口');
  await ev(`(async () => (await import('/js/ui.js')).closeMenu('escape'))()`);
  await ev(`document.querySelector('.sb-mode[aria-pressed=false]').click()`);
  ok(await ev(`${input}.value === ${JSON.stringify(goal)} && document.querySelector('.start-cli').value === 'codex'`), '模式切换保留会话草稿和 CLI');
  await ev(`${input}.focus()`);
  await theme('dark');
  await ev(`document.fonts.ready.then(() => true)`);
  await shot('start-dark');
  // The page stages a local image before creating the terminal. Count the
  // upload separately from the eventual POST of the first message.
  await ev(`(async () => {
    const canvas = Object.assign(document.createElement('canvas'), {width: 280, height: 186});
    const g = canvas.getContext('2d');
    g.fillStyle = '#d5e8e4'; g.fillRect(0, 0, 280, 186);
    g.fillStyle = '#1b4c49'; g.font = 'bold 23px system-ui'; g.fillText('Startup', 22, 38);
    for (const [i,w] of [67,76,65,129,134,128,131,144].entries()) {
      g.fillStyle = i < 3 ? '#458d79' : '#cc723c'; g.fillRect(i*30+22,162-w*.74,20,w*.74);
    }
    const transfer = new DataTransfer();
    transfer.items.add(new File([await new Promise(done => canvas.toBlob(done))], 'chart-'.repeat(30) + 'startup.png', {type:'image/png'}));
    window.screenshot = el => el.dispatchEvent(new ClipboardEvent('paste', {bubbles:true, cancelable:true, clipboardData:transfer}));
    window.dropChart = el => el.dispatchEvent(new DragEvent('drop', {bubbles:true, cancelable:true, dataTransfer:transfer}));
    window.pastes = 0;
    const fetchBeforePaste = window.fetch;
    window.fetch = (url, init) => {
      if (new URL(url, location.href).pathname === '/api/paste-image') pastes++;
      return fetchBeforePaste(url, init);
    };
    ${input}.dispatchEvent(new ClipboardEvent('paste', { bubbles: true }));
    screenshot(${input}); dropChart(${input});
  })()`);
  await until(`document.querySelectorAll('.start-image-preview img').length === 2 && [...document.querySelectorAll('.start-image-preview img')].every(el => el.naturalWidth)`, '粘贴与拖入都能看到缩略图');
  await ev(`document.querySelector('.start-image-remove').click(); document.querySelector('.start-image-preview').click(); 0`);
  await until(`document.querySelector('.image-dialog img')?.naturalWidth > 0`, '图片可放大');
  await ev(`document.querySelector('.image-dialog .dlg-close').click(); 0`);
  ok(await ev(`!pastes && document.querySelectorAll('.start-image').length === 1 && ${input}.value === ${JSON.stringify(goal)}`), '预览和移除图片保留原文，发送前不上传');
  await shot('first-image');
  await theme('light');
  await shot('start-light');
  await size(880, 630);
  await shot('start-compact');
  ok(await ev(`[...document.querySelectorAll('.session-start,.start-bar')].every(e => e.scrollWidth <= e.clientWidth)`), '窄窗不横向溢出');
  await size(1440, 900);
  await theme('dark');
  await ev(`window.sent = []; const req = window.fetch; window.fetch = (path, init) => {
    if (String(path).endsWith('/api/redact/spans')) return Promise.resolve(Response.json({ spans:JSON.parse(init.body).lines.map(() => []) }));
    if (String(path).endsWith('/api/agents') && init?.method === 'POST') sent.push(JSON.parse(init.body));
    return req(path, init);
  }; 0`);
  await ev(`${input}.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', ctrlKey: true, bubbles: true, isComposing: true })); 0`);
  ok(await ev(`!sent.length && !${start}.disabled`), '中文输入法确认候选词不发送');
  await ev(`${input}.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', ctrlKey: true, bubbles: true })); ${start}?.click(); 0`);
  await until(`sent.length && document.querySelector('.pane.chat-active') != null`, '通过快捷键启动 Codex 并进入聊天');
  ok(await ev(`pastes === 1 && sent[0].images.length === 1 && sent[0].images[0].endsWith('.png')`), '首条消息同时带上文字和图片，上传一次');
  ok(await ev(`sent.length === 1 && sent[0].cwd === ${JSON.stringify(roots.api)} && sent[0].profile === 'codex' && sent[0].prompt === ${JSON.stringify(goal)}`), '只发送一次，自动使用工作区活动目录');
  await ev(`document.querySelector('.sb-mode[aria-pressed=false]').click()`);
  await until(`!document.querySelector('.pane.chat-active') && __loom.app.terms.size === 1`, '切到现有终端');
  const patch = ['• Edited internal/start.go (+1 -1)', '    21  func start() {', '    22 -    index(root)', '    22 +    go index(root)', '    23  }'];
  await ev(`window.testPane = __loom.term.paneOf([...__loom.app.terms.values()][0].id); 0`);
  await until(`testPane.term?.element && !testPane.syncing`, '原生终端已连接');
  await ev(`document.fonts.ready.then(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(true)))))`);
  const output = '\x1b[2J\x1b[H' + ['• 在恢复工作区后启动索引。', '', ...patch, '', '• 测试通过', '', '› '].join('\r\n');
  await ev(`new Promise(resolve => testPane.term.write(${JSON.stringify(output)}, () => resolve(true)))`);
  await until(`document.querySelector('.term-edits button')?.innerText.includes('internal/start.go')`, '原生 CLI 折叠改动');
  const rawRows = `Array.from({length:5}, (_,i)=>testPane.term.buffer.active.getLine(testPane.term.buffer.active.baseY + i + 2).translateToString(true))`;
  ok(await ev(`JSON.stringify(${rawRows}) === ${JSON.stringify(JSON.stringify(patch))} && !document.querySelector('.term-edits').innerText.includes('index(root)')`), '折叠只影响显示，底层 xterm 原文完整');
  ok(await ev(`document.querySelector('.term-edits').getBoundingClientRect().bottom <= document.querySelector('.xterm-screen').getBoundingClientRect().top + testPane.term.buffer.active.cursorY * testPane.term._core._renderService.dimensions.css.cell.height`), '折叠不覆盖输入光标');
  ok(await ev(`Math.abs(document.querySelector('.term-edits').getBoundingClientRect().bottom - document.querySelector('.xterm-screen').getBoundingClientRect().top - 7 * testPane.term._core._renderService.dimensions.css.cell.height) < 1`), '折叠条完整覆盖最后一行改动');
  await shot('cli-fold');
  await until(`!!document.querySelector('.term-edits button')`, '截屏调整布局后折叠条仍可用');
  await ev(`document.querySelector('.term-edits button').click(); 0`);
  ok(await ev(`document.querySelector('.term-edits.is-expanded')?.checkVisibility() && testPane.term.buffer.active.cursorY === 10`), '可以展开且保留原光标行');
  await ev(`document.querySelector('.term-edits button').click(); testPane.term.select(0, testPane.term.buffer.active.baseY + 5, 28); 0`);
  await until(`!document.querySelector('.term-edits') && testPane.term.getSelection().includes('go index(root)')`, '选择或搜索时保留原始改动');
  await ev(`testPane.term.clearSelection(); 0`);
  await until(`document.querySelector('.term-edits') != null`, '取消选区后恢复折叠');
  await ev(`window.loomNative = { ...window.loomNative, presentation: true }; window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'presentation'}})); 0`);
  ok(await ev(`!document.querySelector('.term-edits')`), '演示模式立即撤下紧凑显示，交给终端遮罩');
  await ev(`window.loomNative.presentation = false; window.dispatchEvent(new CustomEvent('loom:native',{detail:{type:'presentation'}})); 0`);
  const writeTerminal = lines => ev(`new Promise(resolve => testPane.term.write(${JSON.stringify('\x1b[2J\x1b[H' + lines.join('\r\n'))}, () => resolve(true)))`);
  const folder = `document.querySelector('.term-edits')`;
  const foldedFile = name => `[...document.querySelectorAll('.term-edits button')].find(b => b.title === ${JSON.stringify(name)})`;
  await writeTerminal([
    '\x1b[1;32m• 编译通过\x1b[0m',
    '  \x1b]8;;https://example.org/report\x07构建报告\x1b]8;;\x07',
    '  https://example.org/status',
    '• Edited 2 files (+2 -1)',
    '  └ start.go (+1 -1)', '    1 -index(root)', '    1 +go index(root)', '',
    '  └ config.go (+1 -0)', '    3 +const enabled = true', '', '› ',
  ]);
  await until(`!!${foldedFile('config.go')} && !!${foldedFile('start.go')}`, '显示每个文件的折叠行');
  await ev(`${foldedFile('start.go')}.click(); 0`);
  ok(await ev(`${folder}.innerText.includes('go index(root)') && !${folder}.innerText.includes('const enabled') && ${foldedFile('start.go')}.ariaExpanded === 'true'`), '多文件只展开选择的改动');
  await ev(`${foldedFile('start.go')}.click(); 0`);
  ok(await ev(`(() => {
    const rows = [...${folder}.querySelectorAll('[data-history-row]')];
    const heading = rows.find(n => n.textContent.includes('编译通过'));
    const styled = heading.firstElementChild;
    const link = (text, x) => {
      const el = rows.find(n => n.textContent.includes(text));
      const rect = el.getBoundingClientRect();
      return testPane.urlAtEvent({ target:el, clientX:rect.left + testPane.term._core._renderService.dimensions.css.cell.width * x, clientY:rect.top + 5 });
    };
    return getComputedStyle(styled).color !== getComputedStyle(heading).color && Number(getComputedStyle(styled).fontWeight) >= 600
      && link('构建报告', 3) === 'https://example.org/report' && link('example.org/status', 6) === 'https://example.org/status';
  })()`), '折叠前的终端颜色和两种链接保持可用');
  await shot('cli-multi');
  await ev(`(async () => { window.termSearch = await import('/js/termsrch.js'); termSearch.openTerminalSearch(testPane); })()`);
  await until(`!${folder} && testPane.searchUI?.el.isConnected`, '终端搜索时显示完整原文');
  await ev(`termSearch.closeTerminalSearch(testPane); 0`);
  await until(`!!${folder}`, '退出搜索后恢复折叠');
  await ev(`window.foldEdits = async enabled => { __loom.app.settings.termFoldEdits = enabled; (await import('/js/util.js')).bus.emit('settings', __loom.app.settings); }; foldEdits(false)`);
  ok(await ev(`!${folder} && !__loom.app.settings.termFoldEdits`), '可关闭 CLI 折叠');
  await ev(`foldEdits(true)`);
  await until(`!!${folder}`, '再次启用立即折叠');
  await writeTerminal(['• Edited \x1b[8mprivate-path\x1b[0m (+1 -0)', '    1 +secret', '', '› ']);
  await until(`${folder}?.innerText.includes('••••')`, '隐形文件名不进入折叠摘要');
  ok(await ev(`!${folder}.outerHTML.includes('private-path')`), '标题和读屏标签也未包含隐藏的文件名');
  const large = Array.from({ length: 260 }, (_,i) => '    ' + String(i+1).padStart(3) + ' +changed=' + i);
  await writeTerminal(['• Added long.go (+260 -0)', ...large, '', '› ']);
  await until(`!!${foldedFile('long.go')}`, '跨多屏改动默认折叠');
  await ev(`${foldedFile('long.go')}.click(); 0`);
  await until(`!${folder} && testPane.term.buffer.active.viewportY < testPane.term.buffer.active.baseY`, '长改动从原文首行开始阅读');
  await ev(`testPane.term.scrollToBottom(); 0`);
  await until(`!!${foldedFile('long.go')}`, '滚回输入处恢复摘要');
  await writeTerminal(['plain terminal output', '› ']);
  await until(`!${folder}`, '改动被清屏后无旧摘要遮挡新内容');

  // The user can show a single chat while the global layout is still a terminal.
  await ev(`testPane.chat.setActive(true, true); 0`);
  await until(`testPane.chat.active && __loom.app.settings.workspaceMode === 'terminal'`, '先在终端模式打开当前会话');
  await ev(`document.querySelector('.sb-mode[data-mode=session]').click()`);
  await until(`document.querySelector('.pane.chat-active') && __loom.app.terms.size === 1 && __loom.app.settings.workspaceMode === 'session'`, '保留进程返回聊天');
  const footerOwnsDetails = `testPane.chat.metaPath.contains(testPane.dirEl) && testPane.chat.meta.contains(testPane.usageEl)`;
  ok(await ev(footerOwnsDetails), '已打开的聊天切换全局模式后保留目录与用量');
  await ev(`document.querySelector('.sb-mode[data-mode=terminal]').click()`);
  await until(`!testPane.chat.active && testPane.head.contains(testPane.dirEl) && testPane.head.contains(testPane.usageEl)`, '切回终端恢复目录与用量');
  await ev(`document.querySelector('.sb-mode[data-mode=session]').click()`);
  await until(footerOwnsDetails, '再次切回会话只移动已有的目录与用量控件');
  await ev(`(async () => {
    const run = [...__loom.app.terms.values()][0].agent.run;
    const row = (id, name, opts) => ({ id, taskID: id, run, name, cli: 'Codex', autonomy: 'readonly', state: 'running', created: new Date(Date.now() - (id.length * 13000 + 75000)).toISOString(), ...opts });
    window.fixtureRows = [
      row('notes', '整理发布说明'), row('pkg', '核对安装包签名', { progress: '正在比对更新清单和发布文件' }),
      row('layout', '检查多窗口恢复'), row('arm', '验证 arm64 构建'),
      row('build', '比较两次构建的耗时', { state:'done', outcome:'blocked', ask:'采用哪次构建？' }),
      row('test', '补齐回归测试', { state:'done', outcome:'reported_done' }),
      row('index', '重建本地索引', { run: '', state: 'queued' }),
    ];
    const members = [
      { id: 'cold-runs', name:'验证冷启动', status:'complete', model:'Codex', activity:'基准测试通过' },
      { id: 'resume', name:'检查窗口恢复', status:'active', model:'Codex', activity:'已恢复 3 个窗口，正在检查草稿', started:new Date(Date.now() - 25000).toISOString() },
    ];
    window.fixtureLead = { ...testPane.chat.currentCard(), run, leader:true, members };
    __loom.app.agents.bound(testPane.hostID).set(run, fixtureLead);
    __loom.app.agentsByWs.set(testPane.ws, [fixtureLead]);
    testPane.updateAgentInfo();
    window.detailReads = []; window.heldReads = [];
    const original = window.fetch;
    const send = (url, init) => {
      const path = new URL(url, location.href).pathname;
      if (window.fixtureLead && path === '/api/agents' && new URL(url, location.href).searchParams.get('ws') === testPane.ws) return Promise.resolve(Response.json([fixtureLead]));
      if (!path.includes('/members/')) return original(url, init);
      const id = path.split('/').at(-1);
      detailReads.push(id);
      if (id === 'resume') return new Promise(resolve => {
        window.heldReads.push({ signal:init.signal, finish:text=>resolve(Response.json({ id, run, result:{text} })) });
      });
      return Promise.resolve(Response.json({ id, run, dispatch:'对比冷启动耗时，使用相同的工作目录和缓存。', result:{text:'连续运行 5 次，中位数从 2.5 秒降至 0.7 秒。'} }));
    };
    const { CAP, hasCap, setCaps } = await import('/js/caps.js');
    window.rosterCaps = { setCaps, CAP, was: Object.values(CAP).filter(hasCap) };
    window.rosterReads = [];
    window.fetch = (url, init) => {
      const { pathname, searchParams } = new URL(url, location.href);
      if (pathname !== '/api/tasks') return send(url, init);
      if (!searchParams.has('history')) return Promise.resolve(Response.json({ tasks: fixtureRows }));
      const query = Object.fromEntries(searchParams);
      rosterReads.push({ query, signal: init.signal });
      if (window.readRoster) return readRoster(query, init.signal);
      return Promise.resolve(Response.json({ rows: fixtureRows.filter(t => t.run === run), scopeRun: run }));
    };
    await (await import('/js/bgtasks.js')).refreshBgTasks();
  })()`);
  const noChildren = `!document.querySelector('.session-task, .agent-sublist, .agent-team-entry')`;
  ok(await ev(noChildren), '会话模式不在侧栏展示委派任务');
  const switchMode = () => ev(`document.querySelector('.sb-mode[aria-pressed=false]').click()`);
  await switchMode();
  await until(`document.querySelectorAll('.session-task').length === 3 && document.querySelectorAll('.subagent-row').length === 1`, '混合委派共用三行，独立任务另列');
  ok(await ev(`document.querySelector('.session-task').dataset.id === 'task:build' && !document.querySelector('[data-id="task:test"]') && !!document.querySelector('[data-id="task:index"]')`), '受阻任务优先，成功任务不挤占侧栏');
  ok(await ev(`document.querySelector('.agent-team-count')?.textContent === '6' && !document.querySelector('.session-task[aria-expanded], .task-more, .subagent-overflow, .task-total') && document.querySelector('.agent-team-entry').title.includes('共 6 项')`), '只标总数，没有展开和收起入口');
  ok(await ev(`!!document.querySelector('.agent-team-entry')`), '完整成员仍可在会话详情查看');
  ok(await ev(`(() => {
    const first = document.querySelector('.agent-sublist');
    const next = first.nextElementSibling;
    return next.matches('.session-task') && Math.abs(first.getBoundingClientRect().left - next.getBoundingClientRect().left - parseFloat(getComputedStyle(next, '::before').left)) < 1;
  })()`), '原生子代理和后台任务共用一条缩进线');
  const searchTasks = text => ev(`(() => { const input = document.querySelector('.sb-search input'); input.value = ${JSON.stringify(text)}; input.dispatchEvent(new Event('input')); })()`);
  await searchTasks('整理发布说明');
  await until(`document.querySelectorAll('.session-task').length === 1 && !!document.querySelector('[data-id="task:notes"]')`, '搜索可直接定位预览以外的任务');
  await searchTasks('');
  await until(`document.querySelector('.agent-team-count')?.textContent === '6'`, '清空搜索后仍保持三行');
  await ev(`[...document.querySelectorAll('button')].find(el => el.textContent === '知道了' && el.checkVisibility())?.click(); 0`);
  await shot('terminal-team');
  await switchMode();
  await until(`document.querySelector('.chat-active') && ${noChildren}`, '切回会话时侧栏恢复简洁');
  // A synthetic transcript uses the same HTTP shape as a managed run.
  // Exercise the real projection, including adjacent reads and folded edits.
  const messages = [
    { role: 'user', text: goal },
    { name: 'read_file', args: { path: 'build.log' } },
    { name: 'read_file', args: { path: 'startup.go' } },
    { name: 'exec_command', args: { cmd: 'go test -bench BenchmarkStart ./...' } },
    { role: 'assistant', text: '**冷启动多了 1.8 秒。** 新版每次启动都在遍历整个仓库，等索引完成后才显示第一个窗口。\n\n可以先恢复上次打开的工作区，再在后台补齐索引。' },
    { role: 'user', text: '按这个思路改，顺便看下切换工作区会不会丢状态。' },
    { name: 'spawn_agent', args: { task_name:'验证冷启动', message:'在相同工作目录下对比改动前后的首次启动耗时，记录中位数。' }, output:'{"agent_id":"cold-runs"}' },
    { name: 'spawn_agent', args: { task_name:'检查窗口恢复', message:'检查切换工作区和断网重连时的窗口、草稿与滚动位置。' }, output:'{"agent_id":"resume"}' },
    { name: 'read_file', args: { path: 'workspace.go' } },
    { name: 'apply_patch', args: { input: '*** Begin Patch\n*** Update File: startup.go\n@@\n- index(root)\n+ restore(root)\n+ go index(root)\n*** Add File: internal/startup_test.go\n+func TestRestore(t *testing.T) {\n+    checkWorkspace(t)\n+}\n*** End Patch' } },
    { name: 'exec_command', args: { cmd: 'go test -race ./...' } },
    { name: 'followup_task', args: { target: 'resume', message: '再复测一次离线重连。' }, output: '{}' },
    { name: 'exec_command', args: { cmd: 'go test -bench BenchmarkStart ./...' } },
    { role: 'assistant', text: '首个窗口现在 **0.7 秒** 就能打开，原来需要 **2.5 秒**。\n\n在 `startup.go` 里把索引移到了后台。切换工作区时，旧索引会取消，回来后能继续之前的会话。\n\n已跑过冷启动基准和工作区切换测试，竞态检查通过。' },
  ].map(({ role, text, name, args, output = 'ok' }, i) => ({
    id: 'sample-' + i, offset: i * 8, at: new Date(1763200000000 + i * 11000).toISOString(),
    ...role ? { type: 'message', role, text } : { type: 'tool', name, call: 'c' + i, text: JSON.stringify(args), completed: true, output },
  }));
  await ev(`(async () => {
    const pane = __loom.term.paneOf([...__loom.app.terms.values()][0].id);
    const run = pane.agent.run, page = { engine:'codex', run, identity: { run, engine:'codex', session:'sample' },
      source:'sample', alive:true, start:0, end:110, items:${JSON.stringify(messages)} };
    window.samplePage = page;
    const send = window.fetch;
    window.fetch = (url, init) => {
      const p = new URL(url, location.href);
      if (p.pathname.endsWith('/user-turns')) return Promise.resolve(Response.json({userTurns:page.items.filter(i => i.role === 'user')}));
      if (p.pathname.endsWith('/chat/navigation')) {
        const query = p.searchParams.get('q');
        const items = page.items.filter(i => i.type === 'message' && (query ? i.text.includes(query) : i.role === p.searchParams.get('role')));
        return Promise.resolve(Response.json({...page,items}));
      }
      if (!p.pathname.endsWith('/chat')) return send(url, init);
      const id = p.pathname.split('/').at(-2);
      if (id !== pane.id) {
        const run = __loom.term.paneOf(id)?.agent?.run;
        if (!run || window.waitForRecord) return send(url, init);
        return Promise.resolve(Response.json({ alive: true, engine: 'codex', run, identity: { engine:'codex', run, session:id },
          source:id, start:0, end:0, items:[] }));
      }
      const cursor = p.searchParams.get('after');
      return Promise.resolve(Response.json(cursor != null ? {...page, items:page.items.filter(it => it.offset >= +cursor)} : page));
    };
    [...document.querySelectorAll('button')].find(el => el.textContent === '知道了' && el.checkVisibility())?.click();
    await pane.chat.load('latest');
  })()`);
  await until(`document.querySelectorAll('.chat-turn').length === 2`, '渲染真实会话组件');
  ok(await ev(`document.querySelector('.chat-process-summary').title.includes('2 次读取') && document.querySelector('.chat-process-summary').textContent === '已完成 3 步 · 33 秒' && !document.querySelector('.chat-process[open]')`), '相邻读取按实际次数计入过程，代码默认折叠');
  await ev(`document.querySelector('.pane.chat-active .chat-input').focus(); 0`);
  const draft = '再跑一遍离线模式下的恢复测试。';
  await page.send('Input.insertText', { text: draft });
  await sleep(250);
  await ev(`document.querySelector('.ws-card[data-active=true] .ws-compose').dispatchEvent(new PointerEvent('pointerenter')); 0`);
  ok(await ev(`document.querySelector('.ws-card[data-active=true] .ws-compose').title.includes(${JSON.stringify(roots.api)})`), '图标悬停说明会话目录');
  const rolesAligned = `[...document.querySelectorAll('.chat-list > [data-role=user]')].every(el => {
    const column = el.parentNode.getBoundingClientRect(), msg = el.getBoundingClientRect();
    const reply = el.nextElementSibling.querySelector('.chat-message[data-role="assistant"]').getBoundingClientRect();
    return Math.abs(msg.right - column.right) < 1 && msg.left > reply.left + 12 && Math.abs(reply.left - column.left) < 1;
  }) && document.querySelectorAll('.chat-list > [data-role=user]').length === 2`;
  ok(await ev(rolesAligned), '用户消息靠右，Agent 回复在左');
  const sharedTitle = `(() => {
    const q = s => document.querySelector(s), bounds = s => q(s).getBoundingClientRect();
    const tab = bounds('.tabbar'), pane = bounds('.chat-active .pane-head');
    return Math.abs(pane.top - tab.top) < 1 && Math.abs(pane.bottom - tab.bottom) < 1;
  })()`;
  const titleControls = `[...document.querySelectorAll('.tabbar button, .chat-active .pane-head button')].every(btn => {
    const r = btn.getBoundingClientRect();
    if (!r.width || !r.height || btn.disabled) return true;
    return btn.contains(document.elementFromPoint(r.x + r.width/2, r.y + r.height/2));
  })`;
  ok(await ev(sharedTitle), '单会话宽窗只用一行标题');
  ok(await ev(titleControls), '单行标题的每个操作都可以点击');
  const notice = `document.querySelector('.chat-active .pane-head .pane-interrupted')`;
  await ev(`${notice}.hidden = false`);
  ok(!await ev(sharedTitle) && await ev(titleControls), '出现中断提示时留足整行且所有操作可点击');
  await ev(`${notice}.hidden = true`);
  ok(await ev(sharedTitle), '中断提示消失后恢复单行');
  ok(await ev(`(() => {
    const row = document.querySelector('.chat-changes');
    return document.querySelectorAll('.chat-changes').length === 1
      && row === document.querySelector('.chat-turn:last-child .chat-turn-body').lastElementChild.lastElementChild
      && row.querySelector('.chat-changes-label').innerText === '共修改 2 个文件'
      && row.querySelector('.added').innerText === '+5' && row.querySelector('.removed').innerText === '−1';
  })()`), '只在有成功编辑的轮次末尾展示文件数量和增删');
  for (const scripted of [false, true]) {
    ok(await ev(`(async () => {
      const items = samplePage.items, answer = items.at(-1);
      const previous = items.slice(0, -1).filter(it => !${scripted} || !['spawn_agent', 'followup_task'].includes(it.name));
      samplePage.items = [...previous, { type:'event', id:'boundary', name:'compact', text:'自动压缩', offset:answer.offset-1 }, answer];
      try {
        await testPane.chat.load('latest');
        const list = testPane.chat.list, turn = list.lastElementChild;
        const message = turn.querySelector('.chat-message'), progress = testPane.chat.delegations.dock.querySelector('.delegate-group');
        const changes = turn.querySelector('.chat-changes');
        return testPane.chat.delegations.dock.querySelectorAll('.delegate-group').length === 1 && !list.querySelector('.delegate-group')
          && !!message && !!progress && !progress.open && !!changes
          && progress.classList.contains('delegate-batch') === ${scripted}
          && message.getBoundingClientRect().bottom <= changes.getBoundingClientRect().top
          && changes.getBoundingClientRect().bottom <= progress.getBoundingClientRect().top;
      } finally {
        samplePage.items = items;
        await testPane.chat.load('latest');
      }
    })()`), `${scripted ? '脚本派发' : '直接派发'}跨压缩后仍按回复、子任务、文件改动排序`);
  }
  await ev(`document.querySelector('.chat-changes').click(); 0`);
  await until(`!!document.querySelector('.change-dialog .change-code')`, '会话内查看本轮文件差异');
  ok(await ev(`document.querySelectorAll('.change-file').length === 2
    && document.querySelector('.change-code').innerText.includes('go index(root)')
    && !document.querySelector('.change-code').innerText.includes('TestRestore')`), '只渲染选中的文件');
  await shot('turn-changes');
  await ev(`document.querySelector('.change-file').dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowDown',bubbles:true})); 0`);
  ok(await ev(`document.activeElement === document.querySelectorAll('.change-file')[1]
    && document.querySelector('.change-code').innerText.includes('checkWorkspace(t)')`), '键盘切换文件和补丁');
  await ev(`document.querySelector('.change-dialog .dlg-close').click(); 0`);
  await until(`!document.querySelector('.change-dialog') && !document.querySelector('.chat-process[open]')`, '关闭差异后保持工作步骤折叠');
  await ev(`(async () => {
    const {openTurnChanges} = await import('/js/change-view.js');
    const edits = Array.from({ length: 101 }, (_,i) => ({patch:'@@\\n-old\\n+new' + i}));
    openTurnChanges({files:[{path:'repeated.go',status:'M',edits}]},{
      hostID:testPane.hostID, ws:testPane.ws, ctx:testPane.ctx, terminal:testPane.id,
    });
  })()`);
  await until(`document.querySelectorAll('.change-step').length === 4`, '长轮次分批渲染重复编辑');
  await ev(`document.querySelector('.change-scroll > .change-more').click(); 0`);
  ok(await ev(`document.querySelectorAll('.change-step').length === 8 &&
    document.activeElement?.textContent.includes('第 5 次编辑') &&
    document.querySelector('.change-scroll > .change-more').textContent.includes('93')`),
    '同一文件上百次编辑只按需展示后续步骤，焦点跟随');
  await ev(`document.querySelector('.change-dialog .dlg-close').click(); 0`);
  // Same button as a real click in the title bar, with no editor service.
  await ev(`(async () => {
    const { CAP, hasCap, setCaps, boot } = await import('/js/caps.js');
    const caps = (boot.capabilities || []).filter(hasCap);
    const f = window.gitFixture = { get:window.fetch, caps, setCaps, calls:[], fail:true, old:false };
    window.fetch = async (input, options) => {
      const url = new URL(input.url || input, location.href);
      if (url.pathname.includes('/api/vscode/')) f.calls.push({route:'vscode'});
      if (!url.pathname.includes('/api/review/')) return f.get(input, options);
      const route = url.pathname.split('/').pop(), q=Object.fromEntries(url.searchParams);
      f.calls.push({route,...q});
      if (route === 'agent-repos') return Response.json({repos:[
        {repo:'/work/engine', name:'engine', files:3}, {repo:'/work/client', name:'client', files:1},
      ]});
      if (route === 'files') {
        const files = q.kind==='worktree' ? [] : q.repo==='/work/client'
          ? [{path:'src/client.js',status:'A',added:1,removed:0}] : [
            {path:'src/main.go',status:'M',added:2,removed:1},
            {path:'cmd/check.go',status:'R',oldPath:'cmd/list.go',added:3,removed:1},
            {path:'icons/mark.png',status:'A',added:0,removed:0,binary:true},
          ];
        return Response.json({compare:{kind:q.kind,inferred:'snapshot'},files,totals:files.length===1 ? {added:1,removed:0} : {added:5,removed:2}});
      }
      if (route === 'patch') {
        if (f.old) return new Response('404 page not found', {status:404});
        if (q.path==='cmd/check.go' && f.fail) { f.fail=false; return Response.json({error:'无法读取这个文件的差异'}, {status:500}); }
        if (q.path==='src/client.js') await new Promise(resolve => {f.release=resolve});
        return Response.json({patch:'@@ -9,2 +9,3 @@  '+q.path+'\\n func main() {\\n-  restore()\\n+  go restore()\\n+  watch(root)\\n'});
      }
      throw Error('意外审阅请求 '+route);
    };
  })()`);
  const changePos = await ev(`(() => { const r=testPane.changeBtn.getBoundingClientRect(); return {x:r.left+r.width/2,y:r.top+r.height/2}; })()`);
  for (const type of ['mousePressed','mouseReleased']) await page.send('Input.dispatchMouseEvent', {type,...changePos,button:'left',clickCount:1});
  await until(`document.querySelector('.change-code')?.innerText.includes('watch(root)')`, '真实点击顶部文件改动直接展示 Git 差异');
  ok(await ev(`document.querySelector('.change-repo').value==='/work/engine' && document.querySelector('.change-modes [aria-pressed=true]').dataset.kind==='agent'
    && document.querySelectorAll('.change-file').length===3 && document.querySelector('.change-line[data-kind=add] button').dataset.line==='10'
    && !document.querySelector('.change-line[data-kind=del] button')
    && gitFixture.calls.filter(q=>q.route==='patch').length===1
    && gitFixture.calls.find(q=>q.route==='patch' && q.ws===__loom.app.wsId && q.run===testPane.agent.run && q.path==='src/main.go' && q.status==='M' && q.kind==='agent')`),
    '按会话定位仓库，只取选中的文件，源文件跳转使用右侧行号');
  await shot('git-changes');
  await ev(`document.querySelectorAll('.change-file')[1].click()`);
  await until(`!!document.querySelector('.change-empty button')`, '读取失败显示重试操作');
  await ev(`document.querySelector('.change-empty button').click()`);
  await until(`document.querySelector('.change-code')?.innerText.includes('cmd/check.go') && document.querySelector('.change-path').innerText.includes('cmd/list.go')`, '重试恢复重命名文件差异');
  await ev(`document.querySelectorAll('.change-file')[2].click()`);
  ok(await ev(`document.querySelector('.change-detail').innerText.includes('二进制') && !gitFixture.calls.some(q=>q.path==='icons/mark.png')`), '二进制文件不读取文本');
  await ev(`(() => { const el=document.querySelector('.change-repo'); el.value='/work/client'; el.dispatchEvent(new Event('change')); })()`);
  await until(`!!gitFixture.release`, '选择其他仓库时读取新的比较');
  await ev(`document.querySelector('.change-modes [data-kind=worktree]').click(); 0`);
  await until(`document.querySelector('.change-detail').innerText.includes('没有未提交')`, '切换到整仓比较后空状态说明范围');
  await ev(`gitFixture.release(); 0`);
  await sleep(50);
  ok(await ev(`!document.querySelector('.change-code') && gitFixture.calls.some(q=>q.route==='files' && q.repo==='/work/client' && q.kind==='worktree' && !q.run)`), '迟到的上一仓库结果不能覆盖当前范围');
  await ev(`gitFixture.old=true; document.querySelector('.change-modes [data-kind=agent]').click(); 0`);
  await until(`document.querySelector('.change-detail').innerText.includes('升级 Argo 服务端')`, '旧服务器仍可列出文件和打开原文');
  ok(await ev(`!gitFixture.calls.some(q=>q.route==='vscode') && !!document.querySelector('.change-file-head button')`), '打开 Git 改动不启动嵌入式 IDE');
  await ev(`document.querySelector('.change-dialog .dlg-close').click(); window.fetch=gitFixture.get; gitFixture.setCaps([...gitFixture.caps, rosterCaps.CAP.taskHistory]); delete window.gitFixture; 0`);
  await until(`!document.querySelector('.change-dialog')`, '关闭文件改动');
  const inlineTeam = `document.querySelector('.chat-delegate-dock .delegate-group')`;
  await until(`${inlineTeam}?.querySelectorAll('.delegate-row').length === 2`, '同一批协作任务在正文中折为一行');
  ok(await ev(`detailReads.length === 0 && ${noChildren} && !${inlineTeam}.open && !testPane.chat.el.innerText.includes('采用哪次构建')
    && !testPane.chat.el.innerText.includes('验证冷启动') && !testPane.chat.el.innerText.includes('待答复')`), '默认只显示步骤摘要，不把子任务问题交给用户');
  ok(await ev(`testPane.membersBtn.checkVisibility() && testPane.membersBtn.innerText.includes('子代理')`), '会话标题保留子代理概览入口');
  await ev(`testPane.membersBtn.click(); 0`);
  const roster = `document.querySelector('.delegates-pane')`;
  await until(`!${roster}.hidden && ${roster}.innerText.includes('检查窗口恢复') && ${roster}.innerText.includes('整理发布说明')`, '右栏合并该会话原生子代理和 Argo Task');
  ok(await ev(`!${roster}.innerText.includes('重建本地索引') && !${roster}.innerText.includes('验证冷启动') && !${roster}.innerText.includes('采用哪次构建') && !testPane.membersBtn.checkVisibility() && !detailReads.length`), '进行中筛选不泄漏独立任务，不显示内部提问，不拉详情');
  ok(await ev(`${inlineTeam}.innerText.includes('2/8 完成') && ${inlineTeam}.innerText.includes('5 进行中') && ${inlineTeam}.innerText.includes('1 受阻') && ${inlineTeam}.innerText.includes('正在检查草稿') && ${inlineTeam}.innerText.includes('检查窗口恢复') && !${inlineTeam}.querySelector('.delegate-line')`), '合并脚本批量启动的任务，收起时只画进度摘要，右栏打开也保留');
  ok(await ev(`!rosterReads.length && ${roster}.innerText.includes('正在比对更新清单和发布文件') && !${roster}.innerText.includes('采用哪次构建')`), '右栏直接读当前进度，打开时不扫描全部历史');
  await shot('session-tasks');
  await ev(`${roster}.querySelector('button:nth-child(2)').click();0`);
  await until(`rosterReads.length === 1 && rosterReads[0].query.teamRun === fixtureLead.run && !rosterReads[0].query.run && ${roster}.querySelector('[aria-busy=false]') && ${roster}.innerText.includes('验证冷启动') && ${roster}.innerText.includes('补齐回归测试') && ${roster}.querySelectorAll('.delegates-item').length === 8`, '全部筛选保留结束记录');
  ok(await ev(`(async () => {
    const { bus } = await import('/js/util.js'), panel = ${roster};
    const put = (card) => { __loom.app.agents.bound(testPane.hostID).set(card.run, card); bus.emit('agents'); };
    const members = Array.from({ length: 142 }, (_, i) => ({ id: 'long-' + i, status: 'complete', name: '索引校验 ' + i, workflow: '构建', phase: '检查' }));
    const next = { ...fixtureLead, members, memberRetention: { total: 150, retained: 142, omittedHistory: 12 } };
    put(next);
    try {
      const size = () => panel.querySelectorAll('.delegates-item').length;
      if (size() !== 40 || panel.querySelectorAll('.delegates-path').length !== 1) return false;
      panel.querySelector('.delegates-more').click();
      if (size() !== 80 || !panel.innerText.includes('142/150')) return false;
      const search = panel.querySelector('.delegates-search');
      search.value = '索引校验 113'; search.dispatchEvent(new Event('input'));
      put({ ...next, members: [...members] });
      return size() === 1 && panel.innerText.includes('索引校验 113') && !detailReads.length;
    } finally { panel.querySelector('.delegates-filters button').click(); put(fixtureLead); }
  })()`), '超长任务只绘首 40 项，可继续加载、筛选并保留刷新前的条件，已裁剪记录单独标记');
  await ev(`document.querySelector('[aria-label="收起右侧面板"]').click();0`);
  await until(`${roster}.hidden && testPane.membersBtn.checkVisibility()`, '收起侧栏保留当前对话');
  await ev(`(() => {
    const lead = fixtureLead.run;
    const row = { ...fixtureRows.find(t => t.id === 'test'), round: 2, rounds: 2 };
    const older = { ...row, run: 'earlier-lead', id: 'first', round: 1, summary: '早期验证已通过', created: '2026-02-12T14:25:00Z' };
    const result = (rows, next) => Response.json({ rows, next, scopeRun: lead });
    let refreshed = false;
    window.readRoster = async q => {
      if (q.teamRun !== lead || q.ws !== testPane.ws) throw new Error('incorrect task scope');
      if (q.family) return result([row, older]);
      if (q.before === 'old-cursor') {
        refreshed = true;
        return Response.json({ code:'task_history_changed', error:'请重新读取' }, { status:400 });
      }
      if (q.before === 'next') return result([{ ...older, id:'early', taskID:'early', name:'验证早期版本', rounds:1 }]);
      if (q.q) return new Promise(resolve => { window.lateHistory = () => resolve(result([{ ...older, name:'过期回复' }])); });
      return result([row], refreshed ? 'next' : 'old-cursor');
    };
    testPane.membersBtn.click();
    ${roster}.querySelector('.delegates-filters button:last-child').click();
  })()`);
  await until(`${roster}.querySelector('.delegates-rounds')?.innerText.includes('2 轮') && ${roster}.querySelectorAll('.delegates-item').length === 8`, '历史和实时列表同一执行只显示一次，可按需查看轮次');
  await ev(`${roster}.querySelector('.delegates-rounds').click(); 0`);
  await until(`${roster}.innerText.includes('早期验证已通过') && ${roster}.innerText.includes('第 2 轮') && ${roster}.querySelectorAll('.delegates-item').length === 2 && rosterReads.at(-1).query.family === 'test'`, '保留原会话范围核对历史轮次，直接查看结果摘要');
  await shot('delegate-rounds');
  await ev(`${roster}.querySelector('.delegates-back').click(); 0`);
  ok(await ev(`document.activeElement.matches('.delegates-rounds') && !${roster}.innerText.includes('早期验证已通过')`), '从轮次返回原列表和焦点');
  await ev(`${roster}.querySelector('.delegates-more').click(); 0`);
  await until(`rosterReads.at(-2).query.before === 'old-cursor' && ${roster}.querySelector('.delegates-more')?.innerText.includes('更早')`, '游标过期自动重读首页，保留已选会话');
  await ev(`${roster}.querySelector('.delegates-more').click(); 0`);
  await until(`${roster}.innerText.includes('验证早期版本') && rosterReads.at(-1).query.before === 'next' && ${roster}.querySelectorAll('.delegates-item').length === 9`, '翻页读取已接续会话的早期任务');
  ok(await ev(`${roster}.querySelectorAll('.delegates-section').length === 1 && !!${roster}.querySelector('.delegates-title .delegates-rounds')
    && !${roster}.querySelector('.delegates-item[data-tone=active] .delegates-state')
    && !!${roster}.querySelector('.delegates-item[data-tone=active] .sr-only')`), '用一个分隔标题区分历史任务，保留辅助朗读和行内轮次入口');
  await shot('delegates-all');
  await ev(`(() => { const roster = ${roster}; roster.querySelector('.delegates-filters button:first-child').click();
    roster.querySelector('.delegates-filters button:last-child').click(); })()`);
  await until(`${roster}.querySelector('.delegates-search').checkVisibility()`, '有未读历史时提供搜索');
  await ev(`(() => { const field = ${roster}.querySelector('.delegates-search'); field.value = '已经切走'; field.dispatchEvent(new Event('input')); })()`);
  await until(`!!window.lateHistory && rosterReads.at(-1).query.q === '已经切走'`, '历史搜索使用当前会话');
  await ev(`document.querySelector('[aria-label="收起右侧面板"]').click(); 0`);
  await until(`${roster}.hidden && rosterReads.at(-1).signal.aborted`, '关闭侧栏即取消历史读取');
  await ev(`rosterCaps.setCaps(rosterCaps.was.filter(c => c !== rosterCaps.CAP.taskHistory)); 0`);
  await ev(`window.lateHistory(); delete window.readRoster; testPane.membersBtn.click(); 0`);
  await until(`!${roster}.hidden && !${roster}.innerText.includes('过期回复') && ${roster}.innerText.includes('检查窗口恢复') && !detailReads.length`, '旧响应不能覆盖重新打开的实时列表，未拉取独立子任务详情');
  await ev(`window.readRoster=async () => Response.json({ rows:fixtureRows });
    ${roster}.querySelector('.delegates-filters button:last-child').click(); 0`);
  await until(`rosterReads.at(-1).query.run === fixtureLead.run && !rosterReads.at(-1).query.teamRun && ${roster}.querySelector('[aria-busy=false]') && !${roster}.innerText.includes('重建本地索引')`, '旧服务沿用精确 run 范围，不混入其他任务');
  await ev(`document.querySelector('[aria-label="收起右侧面板"]').click(); delete window.readRoster; rosterCaps.setCaps(rosterCaps.was); 0`);
  ok(await ev(`(() => {
    const group = ${inlineTeam}, dock = group.closest('.chat-delegate-dock'), summary = group.querySelector('summary');
    const composer = testPane.chat.composer;
    const rect = summary.getBoundingClientRect(), text = el => group.querySelector(el).getBoundingClientRect();
    return !!dock && rect.bottom <= composer.getBoundingClientRect().top
      && Math.abs(text('.delegate-current').top - text('.delegate-heading').top) < 5 && text('.delegate-current').width > 160
      && text('.delegate-current').right <= text('.delegate-count').left && summary.scrollWidth <= summary.clientWidth;
  })()`), '运行中子任务常驻底部输入区上方，宽屏进度与完成数同一行');
  ok(await ev(`(() => {
    const bar = document.querySelector('.ws-card[data-active="true"] > .ws-row');
    const count = bar.querySelector('.ws-agents-toggle');
    return count.innerText.trim() === '1' && count.title.includes('1 个进行中') && !bar.querySelector(':scope > .ws-agents-working');
  })()`), '工作区内所有会话都在运行时只显示一次计数');
  await shot('summary');
  await ev(`(() => {
    const pad = document.createElement('div');
    pad.id = 'scroll-distance';
    pad.style.minHeight = '1200px';
    testPane.chat.list.append(pad);
    testPane.chat.scroller.scrollTop = 0;
  })()`);
  await until(`${inlineTeam}.checkVisibility() && ${inlineTeam}.innerText.includes('检查窗口恢复') && !testPane.chat.el.querySelector('.delegate-jump')`, '滚离底部时运行中子任务仍常驻底部无需定位跳转');
  await ev(`${inlineTeam}.querySelector(':scope > summary').click(); 0`);
  await until(`${inlineTeam}.open && !detailReads.length`, '底部直接展开名单且不读详情');
  await ev(`document.getElementById('scroll-distance').remove(); testPane.chat.bottom(); 0`);
  await until(`${inlineTeam}.innerText.includes('验证冷启动') && ${inlineTeam}.innerText.includes('检查窗口恢复')`, '展开过程后才看到协作列表');
  ok(await ev(`detailReads.length === 0 && !${inlineTeam}.querySelector('.delegate-detail')`), '成员列表无需下载任务详情');
  await until(`${inlineTeam}.querySelectorAll('.delegate-line').length === 6 && ${inlineTeam}.innerText.includes('整理发布说明')`, '展开同一组下没有单条派发命令的任务');
  ok(await ev(`!${inlineTeam}.innerText.includes('采用哪次构建') && !${inlineTeam}.innerText.includes('重建本地索引') && !detailReads.length`), '不带入其他会话的任务或子任务的内部问题');
  ok(await ev(`${inlineTeam}.innerText.includes('正在比对更新清单') && ${inlineTeam}.innerText.includes('正在检查草稿') && !${inlineTeam}.innerText.includes('等待主会话')`), '两类任务直接展示进展，已结束的受阻轮次不计为运行');
  await shot('batch-progress');
  await size(760, 720);
  await theme('light');
  // WPE supports keyboard input; only Chromium can switch pointer type at runtime.
  const keyboard = process.env.LOOM_E2E_ENGINE === 'webkit';
  if (!keyboard) await page.send('Emulation.setTouchEmulationEnabled', { enabled: true, maxTouchPoints: 1 });
  await ev(`document.documentElement.style.setProperty('--fs-reading','21px');0`);
  const toggleSummary = async () => {
    if (keyboard) {
      await ev(`${inlineTeam}.querySelector(':scope > summary').focus()`);
      ok(await ev(`document.activeElement === ${inlineTeam}.querySelector(':scope > summary')`), '键盘可选中协作进度');
      for (const type of ['keyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, code: 'Space', key: ' ', windowsVirtualKeyCode: 32 });
      return;
    }
    const hit = await ev(`(() => {
      const summary = ${inlineTeam}.querySelector(':scope > summary');
      summary.scrollIntoView({ block: 'center', behavior: 'instant' });
      const { left, top, width, height } = summary.getBoundingClientRect();
      return { x: left + 26, y: top + height / 2, height, width, coarse: matchMedia('(pointer: coarse)').matches };
    })()`);
    ok(hit.coarse && hit.height >= 44 && hit.width > 100, '触屏下整行进度都可以点按');
    await page.send('Input.dispatchTouchEvent', { type: 'touchStart', touchPoints: [{ x: hit.x, y: hit.y }] });
    await page.send('Input.dispatchTouchEvent', { type: 'touchEnd', touchPoints: [] });
  };
  if (!keyboard) await until(`matchMedia('(pointer: coarse)').matches && ${inlineTeam}.checkVisibility()`, '启用触摸模拟');
  await toggleSummary();
  await until(`!${inlineTeam}.open`, '收起进度');
  ok(await ev(`${inlineTeam}.scrollWidth <= ${inlineTeam}.clientWidth && ${inlineTeam}.innerText.includes('2/8 完成')`), '窄窗大字号仍能阅读任务进度');
  await sleep(270);
  await shot(keyboard ? 'batch-keyboard' : 'batch-touch');
  await toggleSummary();
  await until(`${inlineTeam}.open && ${inlineTeam}.querySelector('.delegate-extra').checkVisibility()`, '展开任务');
  if (!keyboard) await page.send('Emulation.setTouchEmulationEnabled', { enabled: false });
  await ev(`document.documentElement.style.removeProperty('--fs-reading');0`);
  await size(1440, 900);
  await theme('dark');
  await ev(`[...${inlineTeam}.querySelectorAll('.delegate-row-head')].find(el => el.textContent.includes('验证冷启动')).click(); 0`);
  await until(`${inlineTeam}.innerText.includes('连续运行 5 次')`, '展开后按需读取对应成员的结果');
  ok(await ev(`detailReads.join(',') === 'cold-runs' && !${inlineTeam}.innerText.includes('在相同工作目录下') && !${inlineTeam}.innerText.includes('agent_id')`), '默认只显示执行结果');
  await ev(`${inlineTeam}.querySelector('.delegate-compare').click(); 0`);
  ok(await ev(`${inlineTeam}.innerText.includes('在相同工作目录下') && !${inlineTeam}.innerText.includes('agent_id')`), '对比时才显示原任务，原始调用仍折叠');
  await ev(`testPane.chat.bottom(); 0`);
  await sleep(100);
  await shot('delegates-open');
  await size(760, 700);
  await theme('light');
  await ev(`${inlineTeam}.scrollIntoView({block:'center'}); 0`);
  await until(`${inlineTeam}.querySelector('.delegate-row[open] .delegate-text section:last-child').getBoundingClientRect().top > ${inlineTeam}.querySelector('.delegate-row[open] .delegate-text section').getBoundingClientRect().bottom`, '窄屏的指令和回报自动上下排版');
  ok(await ev(`${inlineTeam}.scrollWidth === ${inlineTeam}.clientWidth && detailReads.length === 1`), '缩放与换主题保留展开状态，不重复取数');
  await shot('delegates-narrow');
  await size(1440, 900);
  await theme('dark');
  await ev(`${inlineTeam}.querySelector('.delegate-receipts > .chat-tool summary').click(); 0`);
  await until(`${inlineTeam}.innerText.includes('agent_id')`, '可以核对原始工具调用');
  const second = `${inlineTeam}.querySelectorAll('.delegate-row')[1]`;
  await ev(`${inlineTeam}.querySelector('.delegate-row-head').click(); ${second}.open = true; 0`);
  await until(`${second}.querySelector('.delegate-detail')?.innerText.includes('正在检查草稿')`, '已有进度直接可读');
  ok(await ev(`heldReads.length === 0 && detailReads.length === 1`), '读取当前进度不额外发请求');
  ok(await ev(`${second}.querySelectorAll('.delegate-receipts > .chat-tool').length === 2
    && ${second}.querySelector('.delegate-title').textContent === '检查窗口恢复'
    && ${inlineTeam}.querySelector('.delegate-fraction').textContent === '2/8 完成'`), '追发只算一个成员，原派发与跟进均可查阅');
  await ev(`(() => {
    const next = { ...fixtureLead, members: fixtureLead.members.map(m => m.id === 'resume' ? { ...m, activity: '' } : m) };
    __loom.app.agents.bound(testPane.hostID).set(next.run, next);
    __loom.app.agentsByWs.set(testPane.ws, [next]);
    testPane.updateAgentInfo();
  })()`);
  await until(`heldReads.length === 1`, '进展缺失时按需读取第二个成员');
  await ev(`${inlineTeam}.open = false; 0`);
  await until(`heldReads[0].signal.aborted`, '收起整个过程取消读取');
  await ev(`${inlineTeam}.open = true; 0`);
  await until(`heldReads.length === 2`, '再次展开只恢复已打开成员的读取');
  await ev(`heldReads[1].finish('重连成功'); 0`);
  await until(`${second}.innerText.includes('重连成功')`, '再打开显示本次读取的结果');
  await ev(`heldReads[0].finish('过期记录'); 0`);
  await sleep(50);
  ok(await ev(`${second}.innerText.includes('重连成功') && !${second}.textContent.includes('过期记录') && detailReads.join(',') === 'cold-runs,resume,resume'`), '已取消的结果不能覆盖新的成员详情');
  await ev(`${second}.open = false; ${inlineTeam}.open = false; testPane.chat.bottom(); 0`);
  ok(await ev(`!testPane.chat.el.innerText.includes('采用哪次构建') && !testPane.chat.el.innerText.includes('重建本地索引')`), '无关联的委派和独立任务不在会话正文里另列清单');
  const find = `document.querySelector('.chat-active .chat-find-query')`;
  await ev(`document.querySelector('.chat-active [aria-label="查找"]').click()`);
  await until(`document.activeElement === ${find} && document.querySelectorAll('.chat-find-result').length === 2`, '搜索打开本人的提问目录');
  ok(await ev(`!document.querySelector('.chat-active .chat-outline-toggle').checkVisibility()`), '会话标题仅保留一个查找入口');
  await page.send('Input.insertText', { text: '冷启动' });
  await until(`document.querySelector('.chat-find-result mark')?.textContent === '冷启动'`, '输入关键词切换到全文检索');
  ok(!await ev(`document.querySelector('.chat-find-results').textContent.includes('**')`), '搜索结果保留命中高亮，省去 Markdown 标记');
  await shot('find-in-chat');
  await ev(`${find}.value = ''; ${find}.dispatchEvent(new Event('input')); 0`);
  await until(`document.querySelectorAll('.chat-find-result').length === 2`, '清空恢复提问目录');
  await ev(`document.querySelector('.chat-active [aria-label="查找"]').click()`);
  ok(await ev(`document.querySelector('.chat-active .chat-input').value`) === draft, '查找和目录都不覆盖未发送消息');
  await theme('light');
  await ev(`testPane.chat.bottom(); 0`);
  await shot('conversation-light');
  await size(875, 720);
  ok(await ev(rolesAligned), '窄窗仍按角色左右区分');
  ok(!await ev(sharedTitle), '窄窗自动拆开标题，给工作目录留出空间');
  ok(await ev(titleControls), '窄窗标题操作不互相遮挡');
  await shot('conversation-compact');
  ok(await ev(`[...document.querySelectorAll('.chat-scroll,.chat-dock,.chat-compose-actions')].every(el => el.scrollWidth <= el.clientWidth)`), '紧凑会话没有横向溢出');
  await size(1440, 900);
  await theme('dark');
  await ev(`document.querySelectorAll('.chat-process > summary')[1].click(); 0`);
  await until(`document.querySelector('.chat-process[open]')?.innerText.includes('startup.go')`, '展开过程可定位文件');
  await shot('conversation-expanded');
  await ev(`document.querySelectorAll('.chat-process > summary')[1].click(); 0`);
  const composerBeforePreview = await ev(`(() => {
    const r = testPane.chat.composer.getBoundingClientRect();
    return { width: Math.round(r.width), height: Math.round(r.height) };
  })()`);
  // Feed a synthetic native catalog through the production frame bridge. Only
  // the Mac client owns the remote page. Verify the frame, focus and ownership.
  await ev(`(() => {
    window.browserMessages = [];
    window.loomNative.hostID = testPane.hostID;
    localStorage.setItem('loom.layout.owner', testPane.hostID);
    window.webkit = { messageHandlers: { loom: { postMessage: msg => browserMessages.push(msg) } } };
    window.browserEvents = __loom.browser._debug;
    const ws = __loom.app.wsId, run = testPane.agent.run, terminal = testPane.id;
    const group = 'group-a', session = ws + '/run/' + run;
    const tab = { id: 'page-a', group, ws, title: 'Startup', owner:'agent:' + run, url:'https://build.example.org/start?token=sample-secret' };
    window.sampleActivity = { type: 'browserActivity', op:'snapshot', ws, run, terminal, session, group, tab: tab.id };
    testPane.chat.input.focus();
    window.setLocalHost = (connected) => browserEvents.onEvent({ type:'host', ws, host:{connected,ready:connected,available:connected} });
    setLocalHost(true);
    browserEvents.onEvent({ type:'tabs', ws, groups: [{ id:group, ws, terminal, session, current:tab.id }], tabs:[tab] });
    browserEvents.onEvent(sampleActivity);
    browserEvents.onEvent(sampleActivity);
    window.browserPane = [...browserEvents.panes.values()][0];
  })()`);
  await until(`browserPane?.previewBar?.checkVisibility() && browserPane.frame().visible`, 'Agent 使用浏览器时出现小窗');
  ok(await ev(`document.activeElement === testPane.chat.input && browserEvents.panes.size === 1`), '小窗复用同一页且保留输入焦点');
  ok(await ev(`browserPane.previewBar.innerText.includes('build.example.org') && browserPane.previewBar.innerText.includes('读取页面') && !browserPane.previewBar.outerHTML.includes('sample-secret')`), '小窗只展示站点和动作，隐藏网址参数');
  const composerWithPreview = await ev(`(() => {
    const r = testPane.chat.composer.getBoundingClientRect();
    return { width: Math.round(r.width), height: Math.round(r.height) };
  })()`);
  ok(composerWithPreview.width === composerBeforePreview.width && composerWithPreview.height === composerBeforePreview.height, '浏览器小窗不挤压输入框宽高');
  const separate = `(() => {
    const a = testPane.chat.composer.getBoundingClientRect(), b = browserPane.el.getBoundingClientRect();
    return a.right <= b.left || a.bottom <= b.top || b.bottom <= a.top;
  })()`;
  ok(await ev(separate), '网页不会遮挡输入框');
  await until(`browserMessages.some(m => m.type === 'browserFrame' && m.visible && m.preview && m.tab === 'page-a' && m.rect.width < 400)`, '复用原有浏览器的原生画面');
  ok(await ev(`(() => {
    const card = browserPane.el.getBoundingClientRect();
    const view = browserPane.view.getBoundingClientRect();
    const bar = browserPane.previewBar.getBoundingClientRect();
    return Math.abs(view.width - (card.width - 2)) <= 2 && Math.abs(view.top - bar.bottom) <= 2 && Math.abs(view.bottom - (card.bottom - 1)) <= 2;
  })()`), '浏览器小窗画面区域无黑边留白完整铺满卡片');
  const dragStart = await ev(`(() => {
    const bar = browserPane.previewBar.querySelector('.bw-preview-open').getBoundingClientRect();
    const box = browserPane.el.getBoundingClientRect();
    return { x: Math.round(bar.left + 28), y: Math.round(bar.top + bar.height / 2), left: Math.round(box.left), top: Math.round(box.top), width: Math.round(box.width), height: Math.round(box.height) };
  })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: dragStart.x, y: dragStart.y, button: 'none' });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: dragStart.x, y: dragStart.y, button: 'left', buttons: 1, clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: dragStart.x - 160, y: dragStart.y + 90, button: 'left', buttons: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: dragStart.x - 160, y: dragStart.y + 90, button: 'left', buttons: 0, clickCount: 1 });
  await until(`(() => {
    const box = browserPane.el.getBoundingClientRect();
    return browserPane.previewBar.checkVisibility() && Math.round(box.left) <= ${dragStart.left - 120} && Math.round(box.top) >= ${dragStart.top + 60};
  })()`, '拖动浏览器小窗顶栏可移动位置且不会误触发展开');
  const resizeGrip = await ev(`(() => {
    const g = browserPane.previewResize.getBoundingClientRect();
    return { x: Math.round(g.left + g.width / 2), y: Math.round(g.top + g.height / 2) };
  })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: resizeGrip.x, y: resizeGrip.y, button: 'none' });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: resizeGrip.x, y: resizeGrip.y, button: 'left', buttons: 1, clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: resizeGrip.x + 60, y: resizeGrip.y + 50, button: 'left', buttons: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: resizeGrip.x + 60, y: resizeGrip.y + 50, button: 'left', buttons: 0, clickCount: 1 });
  await until(`(() => {
    const box = browserPane.el.getBoundingClientRect();
    return browserPane.previewBar.checkVisibility() && Math.round(box.width) >= ${dragStart.width + 45} && Math.round(box.height) >= ${dragStart.height + 35};
  })()`, '拖动浏览器小窗右下角可调整大小且不会误触发展开');
  await ev(`delete browserPane.st.previewPos; delete browserPane.st.previewSize; browserPane.syncPreviewPosition(); 0`);
  ok(await ev(`browserMessages.some(m => m.type === 'layoutSave') && !document.querySelector('.toast')`), '小窗和主会话一起保存布局');
  await ev(`testPane.chat.bottom(); 0`);
  await shot('web-preview');
  await ev(`browserEvents.onEvent({...sampleActivity,op:'click'}); 0`);
  await until(`browserPane.previewBar.innerText.includes('点击')`, '活动变化更新当前小窗');
  await ev(`setLocalHost(false); 0`);
  await until(`!browserPane.previewBar.checkVisibility() && browserPane.connectionState.checkVisibility() && browserPane.connectionState.innerText.includes('未连接')`, '断连提示不会被小窗遮挡');
  await ev(`setLocalHost(true); 0`);
  await until(`browserPane.previewBar.checkVisibility()`, '连接恢复后回到小窗');
  await ev(`window.previews = async enabled => { __loom.app.settings.browserPreview = enabled; (await import('/js/util.js')).bus.emit('settings', __loom.app.settings); }; previews(false)`);
  await until(`!browserPane.previewBar.checkVisibility() && browserPane.frame().rect.width > 400`, '关闭设置改为并排');
  await ev(`previews(true)`);
  await until(`browserPane.previewBar.checkVisibility()`, '重新开启小窗即时生效');
  await size(890, 650);
  await until(`browserPane.previewBar.checkVisibility() && !browserPane.frame().visible`, '窄窗收成一行动作栏');
  ok(await ev(separate), '缩小时仍能输入和展开');
  await shot('web-strip');
  await size(1440, 900);
  await ev(`browserPane.previewBar.querySelector('.bw-preview-open').click(); 0`);
  await until(`!browserPane.previewBar.checkVisibility() && browserPane.frame().rect.width > 400`, '就地展开同一网页');
  await until(`browserMessages.some(m => m.type === 'browserFrame' && m.visible && m.tab === 'page-a' && m.rect.width > 400 && !m.preview)`, '展开后恢复普通原生画面');
  ok(await ev(`browserEvents.panes.size === 1 && browserPane.cur().id === 'page-a' && browserPane.previewToggle.checkVisibility()`), '展开后保持页面、提供缩至小窗入口');
  await ev(`browserPane.previewToggle.click(); __loom.browser.openAgentTab(testPane.agent.run,{focus:false})`);
  await until(`!browserPane.previewBar.checkVisibility() && browserPane.frame().rect.width > 400`, '显式打开手动缩小的页面回到并排');
  await ev(`browserPane.previewToggle.click(); browserPane.previewBar.querySelector('.bw-preview-take').click(); 0`);
  ok(await ev(`browserMessages.some(m => m.type === 'browser' && m.op === 'takeover' && m.tab === 'page-a')`), '接管只针对当前小窗');
  await ev(`browserPane.previewToggle.click(); browserPane.previewBar.querySelector('[aria-label="收起浏览器"]').click(); 0`);
  await until(`browserEvents.panes.size === 0`, '收起小窗');
  await ev(`browserEvents.onEvent(sampleActivity); 0`);
  ok(await ev(`browserEvents.panes.size === 0 && browserEvents.tabs.some(t => t.id === 'page-a') && !browserMessages.some(m => m.op === 'close')`), '收起不关页，同一会话接下来的操作也不会弹回');
  const currentBadge = `document.querySelector('.agent-row[aria-selected="true"] .bw-busy')`;
  await until(`${currentBadge} && !${currentBadge}.checkVisibility() && testPane.head.querySelector('.bw-busy')?.checkVisibility()`, '收起小窗后当前会话只在标题提供浏览器入口');
  ok(await ev(`(() => {
    const badge = ${currentBadge}, row = badge.closest('.agent-row');
    row.setAttribute('aria-selected', 'false');
    try {
      const globe = badge.querySelector('svg');
      return badge.checkVisibility() && globe?.checkVisibility() && globe.getBoundingClientRect().width >= 14
        && badge.innerText === '' && badge.title.includes('浏览器') && badge.getAttribute('aria-label').includes('浏览器');
    } finally { row.setAttribute('aria-selected', 'true'); }
  })()`), '后台会话以可点击的小地球展示浏览器，悬停和辅助技术仍可读到状态');
  await ev(`(() => {
    window.setBrowserAsk = (ask) => {
      const card = ask ? {...fixtureLead, state:'waiting', stateText:'等待操作', ask:{kind:'browser',tab:'page-a'}} : fixtureLead;
      __loom.app.agents.bound(testPane.hostID).set(card.run, card);
      __loom.app.agentsByWs.set(testPane.ws, [card]);
      testPane.update();
      browserEvents.onEvent(sampleActivity);
    };
    setBrowserAsk(true);
  })()`);
  await until(`${currentBadge}?.classList.contains('ask') && ${currentBadge}.checkVisibility()
    && testPane.head.querySelector('.bw-busy.ask')?.checkVisibility() && !testPane.stateChip.checkVisibility()`, '请求人工接管时侧栏和当前窗格都可操作');
  await ev(`setBrowserAsk(false); delete window.webkit; delete window.loomNative.hostID; localStorage.removeItem('loom.layout.owner'); testPane.chat.input.focus(); 0`);
  await ev(`(async () => {
    const extra = [
      {type:'message',role:'user',text:'再查一下休眠恢复。'},
      {type:'message',role:'user',text:'重点看这几种情况。关闭窗口后重新打开、离线期间输入、网络恢复后继续之前的会话，都要保留我已经写好的草稿。\\n\\n' + 'workspace/changes/'.repeat(13)},
      {type:'event',role:'system',name:'persona_relay',text:'已完成离线场景的验证，仍在检查休眠后的草稿恢复。'},
      {type:'message',role:'assistant',text:'休眠恢复后草稿还在，离线重连的用例也通过了。'},
    ];
    samplePage.items.push(...extra.map((v,i)=>({...v,id:'next-'+i,offset:120+i*10})));
    samplePage.end = 160;
    await testPane.chat.load('latest');
  })()`);
  await until(`document.querySelectorAll('.chat-list > [data-role=user]').length===4 && document.querySelector('.chat-relay')`, '追问和 Persona 转发分别显示');
  const checkSides = `(() => {
    const list = testPane.chat.list, col = list.getBoundingClientRect();
    return [...list.querySelectorAll('[data-role=user]')].every(n => {
      const b=n.getBoundingClientRect();
      return Math.abs(col.right-b.right)<1 && b.left>col.left+12;
    }) && [...list.querySelectorAll('[data-role=assistant],.chat-relay')].every(n=>Math.abs(n.getBoundingClientRect().left-col.left)<1)
      && list.scrollWidth<=list.clientWidth;
  })()`;
  ok(await ev(checkSides), '多条连续消息和无空格长文本靠右，转发内容独立靠左');
  await size(1080, 975);
  ok(await ev(sharedTitle) && await ev(titleControls), '单个会话与浏览器活动并排时仍只有一行标题');
  ok(await ev(`(() => {
    const groups = testPane.chat.el.querySelectorAll('.delegate-group');
    const summary = groups[groups.length - 1].querySelector('summary');
    return groups.length === 1
      && summary.querySelector('.delegate-fraction').textContent === '1/6 完成'
      && summary.querySelector('.delegate-count').textContent === '5 进行中'
      && summary.textContent.includes('检查窗口恢复');
  })()`), '跨轮子任务合并为底部单栏汇总，保留当前进展');
  const previewInRow = `(() => {
    const c = testPane.chat, bubble = c.receipts.querySelector('summary').getBoundingClientRect();
    const status = c.receiptStatus.getBoundingClientRect();
    const text = c.receiptPreview.getBoundingClientRect();
    return c.receiptPreview.checkVisibility() && status.left >= text.right
      && Math.abs(status.top + status.height / 2 - text.top - text.height / 2) < 1
      && bubble.width >= c.receipts.clientWidth - 1
      && c.receipts.scrollWidth <= c.receipts.clientWidth;
  })()`;
  await ev(`(() => {
    const c = testPane.chat;
    window.pendingSample = {id:'receipt',kind:'sending',text:'把这几项一起加到回归用例里。',boundaryOffset:160,
      context:{identity:c.identity, source:c.source, hostID:c.p.hostID, ws:c.p.ws, terminal:c.p.id, run:c.p.agent.run}};
    c.pending = [pendingSample];
    c.renderPending();
  })()`);
  await until(previewInRow, '入库前消息和发送状态同一行，正文在左、状态在右');
  await shot('sending');
  await ev(`(() => {
    const c = testPane.chat;
    c.pending = [{...pendingSample, kind:'queued', queueItemId:'queued-one'}];
    window.queueSample = {run:c.p.agent.run, state:'working', hold:'Agent 正在工作，完成后按顺序送达',
      items:[{id:'queued-one',source:'chat',text:pendingSample.text}],later:[],sent:[]};
    c.applyQueueView(queueSample);
  })()`);
  const queueRow = `(() => {
    const c=testPane.chat, panel=c.queuePanel, row=panel.querySelector('.chat-queue-row');
    const preview=row?.querySelector('.chat-queue-text');
    return !!row && c.receipts.hidden && !panel.querySelector('.chat-queue-head,.chat-queue-hold,.chat-queue-src')
      && preview?.innerText === pendingSample.text && row.querySelector('.chat-queue-send-now')
      && row.querySelector('.chat-queue-state')?.innerText.includes('本轮结束后发送')
      && row.scrollWidth<=row.clientWidth && panel.scrollWidth<=panel.clientWidth;
  })()`;
  await until(queueRow, '一条普通排队只占一行并保留立即发送和撤回');
  ok(await ev(`(() => {
    const r=testPane.chat.queuePanel;
    const left=r.querySelector('.chat-queue-text').getBoundingClientRect();
    const right=r.querySelector('.chat-queue-state').getBoundingClientRect();
    return !testPane.head.querySelector('.dq-badge')?.checkVisibility() && left.right < right.left && left.width > 80 && Math.abs(left.top+left.height/2-right.top-right.height/2) < 1;
  })()`), '排队正文与状态对齐');
  await shot('one-queued');
  await size(480, 680);
  await until(queueRow,'窄窗排队不溢出');
  await shot('one-queued-narrow');
  await size(1080, 975);
  await ev(`(() => {
    const c = testPane.chat;
    c.applyQueueView({...queueSample,state:'waiting',hold:'Agent 在等你回答，回答后它继续工作，完成后再送达'});
  })()`);
  ok(await ev(`!testPane.chat.queuePanel.querySelector('.chat-queue-send-now') && testPane.chat.queuePanel.querySelector('.chat-queue-state').textContent.includes('待你回答')`), '等待回答时不提供立即发送');
  await ev(`(() => {
    const c=testPane.chat;
    c.applyQueueView({...queueSample,items:[],hold:''});
    c.pending=[pendingSample]; c.renderPending();
  })()`);

  ok(await ev(`(() => {
    const c = testPane.chat;
    c.receipts.open = true;
    const one = !c.receiptPreview.checkVisibility() && c.receiptList.querySelector('summary').innerText === pendingSample.text;
    c.receipts.open = false;
    c.pending.push({...pendingSample, id:'second'});
    c.renderPending();
    return one && !c.receiptPreview.checkVisibility() && c.receiptCount.innerText === '2 条发送记录';
  })()`), '展开时只显示一份预览，多条待发送时保留计数');
  ok(await ev(`(() => {
    const c = testPane.chat;
    for (const extra of [{failed:'失败'}, {unknown:true}, {context:{...pendingSample.context,source:'other'}}]) {
      c.pending = [{...pendingSample, ...extra}];
      c.renderPending();
      c.receipts.open = false;
      if (c.receiptPreview.textContent) return false;
    }
    c.pending = [{...pendingSample,text:'',images:['a','b']}];
    c.renderPending();
    return c.receiptPreview.innerText === '[2 张图片]';
  })()`), '失败、未确认和其他来源不显示发送预览，纯图片显示张数');
  await ev(`testPane.chat.pending = [{...pendingSample, text:'workspace/changes/'.repeat(20)}]; testPane.chat.renderPending()`);
  await size(520, 720);
  await until(previewInRow, '窄窗长消息预览不超出右边界');
  ok(await ev(`(() => {
    const c = testPane.chat, it = c.pending[0];
    it.kind = 'delivered';
    c.reconcilePending([{type:'message',role:'user',id:'echo',offset:160,text:it.text}]);
    c.renderPending();
    return c.receipts.hidden && !c.receiptPreview.textContent && c.input.value === ${JSON.stringify(draft)};
  })()`), '入库后预览消失，后续草稿不受影响');
  await size(760, 680);
  await until(checkSides, '小屏换行不改变左右归属');
  await ev(`testPane.chat.list.lastElementChild.scrollIntoView({block:'end'}); 0`);
  await shot('followups');

  await size(520, 720);
  await until(titleControls, '窄窗里仍能点击浏览器状态、切换模式和会话操作');
  ok(await ev(`!document.querySelector('.chat-active .pane-head .nm').checkVisibility()`), '窄窗只展示一次会话名');
  await size(760, 680);
  await ev(`document.documentElement.style.setProperty('--fs-reading','21px'); testPane.chat.list.lastElementChild.scrollIntoView({block:'end'}); 0`);
  ok(await ev(checkSides), '大字号下本人消息仍靠右，转发留在左侧');
  ok(await ev(`(() => {
    const first = document.querySelector('.chat-list > [data-role=user]:has(+ [data-role=user])');
    const next = first.nextElementSibling;
    const tools = first.querySelector('.chat-message-actions').getBoundingClientRect();
    const a = first.getBoundingClientRect(), b = next.getBoundingClientRect();
    return tools.right <= a.left + 1 && b.top - a.bottom < 12 && tools.left >= first.parentElement.getBoundingClientRect().left;
  })()`), '连续追问保持紧凑间距，引用和复制按钮不盖住原文');
  await ev(`document.documentElement.style.removeProperty('--fs-reading'); 0`);
  await size(1680, 940);
  await theme('light');
  await ev(`(async () => {
    const c = testPane.chat;
    window.savedPage = {...samplePage};
    window.savedDraft = c.input.value;
    const items = [];
    const add = it => items.push({ ...it, id:'progress-' + items.length, offset:items.length*8, at:new Date(Date.now() - 600000 + items.length*16000).toISOString() });
    add({type:'message', role:'user', text:'最近每次打开都要等，帮我看看慢在哪儿。'});
    add({type:'message', role:'assistant', phase:'final_answer', text:'启动时会先扫描整个项目。工作区越大，窗口出现得越晚。\\n\\n我记录了这次启动的耗时，首个窗口需要 **2.5 秒**。'});
    add({type:'message', role:'user', text:'可以先开窗口，再继续扫描吗？'});
    add({type:'message', role:'assistant', phase:'final_answer', text:'可以。先恢复上次的会话和草稿，窗口打开后再更新文件索引。'});
    add({type:'message', role:'user', text:'帮我把窗口恢复和离线启动都测一下，看看还有什么影响。'});
    const notes = [
      '我先按启动顺序检查了窗口恢复和索引准备。首屏加载在等待整个项目的扫描结束。',
      '已经把索引移到后台。现在可以在首个窗口打开后继续扫描，切换工作区时会停下上一轮扫描。',
      '断开网络后，最近使用的工作区能重新打开。我再检查一下有未保存草稿时的恢复情况。',
      '找到一处遗漏。恢复草稿时只对比了目录名，所以两个同名目录会读到同一份内容。',
      '草稿现在按主机、工作区和会话分别保存。两台设备交替打开同名目录，内容都能正确恢复。',
      '已核对冷启动和重连。首个窗口从 **2.5 秒** 降到 **0.7 秒**，正在复测带图片的长会话。',
    ];
    for (const [i, text] of notes.entries()) {
      const n = [5,3,6,4,5,4][i];
      for (let j=0;j<n;j++) add({type:'tool', name:j<2?'exec_command':'read_file', text:JSON.stringify(j<2?{cmd:'go test ./workspace'}:{path:'workspace.go'}), completed:true, output:'ok'});
      add({type:'message', role:'assistant', phase:'commentary', text});
    }
    add({type:'tool', name:'exec_command', text:JSON.stringify({cmd:'go test -race ./workspace -run TestRestoreImages'})});
    samplePage.items = items; samplePage.end = items.length*8;
    samplePage.performance = {outputPerSecond:161, ttftMs:7500};
    window.longCard = {...fixtureLead, engine:c.identity.engine, id:c.identity.session, terminal:testPane.id,
      usage:{...fixtureLead.usage, model:'gpt-6.2-sol',context:282000,window:1024000,percent:27}, effort:'xhigh', permission:'full', state:'working', stateStartedAt:items[0].at};
    window.savedLead = fixtureLead;
    window.fixtureLead = longCard;
    __loom.app.agents.bound(testPane.hostID).set(fixtureLead.run, longCard);
    __loom.app.agentsByWs.bound(testPane.hostID).set(testPane.ws, [longCard]);
    c.bottom();
    await c.load('latest');
    testPane.updateAgentInfo();
    c.renderModel(longCard);
    c.renderRun(longCard);
    c.updateComposer();
    c.bottom();
  })()`);
  const column = `testPane.chat.list.getBoundingClientRect()`;
  const progress = `document.querySelectorAll('.chat-message[data-phase=commentary]')`;
  await until(`${progress}.length === 6 && testPane.chat.runStatus.checkVisibility()`, '长任务显示阶段更新和当前工作');
  ok(await ev(`getComputedStyle(${progress}[5].querySelector('.chat-message-content')).borderLeftWidth === '2px'
    && testPane.chat.runText.innerText.includes('TestRestoreImages') && !document.querySelector('.chat-process[open]')`), '阶段进展有浅竖线，步骤收拢，当前命令在输入区旁');
  ok(await ev(`(async () => {
    const c = testPane.chat;
    const active = () => c.list.querySelector('.chat-process[data-running=true]');
    const node = active();
    if (!node || node.open) return false;
    node.querySelector('summary').click();
    if (!node.open) return false;
    const last = samplePage.items.at(-1);
    samplePage.items = [...samplePage.items, { ...last, id: 'next-step', offset: samplePage.end, text: JSON.stringify({cmd:'go test ./next'}) }];
    samplePage.end += 8;
    await c.load('latest');
    const kept = active()?.open;
    if (kept) active().querySelector('summary').click();
    samplePage.items = samplePage.items.slice(0, -1); samplePage.end -= 8;
    await c.load('latest'); c.bottom();
    return kept && !active()?.open;
  })()`), '正在工作默认收起，追加步骤时保留手动展开或收起状态');
  await shot('progress');
  ok(await ev(`testPane.chat.modelBtn.innerText.includes('gpt-6.2-sol') && testPane.chat.effortBtn.innerText.includes('xhigh')
    && testPane.chat.access.innerText.includes('完全自主') && testPane.chat.speed.innerText.includes('161 tok/s')
    && testPane.chat.firstToken.innerText.includes('7.5s')
    && !testPane.chat.dock.innerText.includes('原生托管') && testPane.usageContext.textContent.includes('282k/1.02M')
    && testPane.chat.meta.contains(testPane.usageEl) && testPane.chat.meta.contains(testPane.dirEl)
    && !testPane.chat.keyboardHint.checkVisibility()`), '模型、强度、目录和上下文使用当前会话的数据');
  await ev(`testPane.chat.input.value = ''; testPane.chat.updateComposer(); 0`);
  ok(await ev(`testPane.chat.composer.contains(testPane.chat.stopAction) && testPane.chat.stopAction.checkVisibility()
    && testPane.chat.runStatus.contains(testPane.chat.stopBtn)
    && !testPane.chat.sendBtn.checkVisibility() && !testPane.chat.interjectBtn.checkVisibility()`), '空草稿运行时显示停止按钮，状态行保留中断快捷键');
  ok(await ev(`(() => {
    const b = testPane.chat.stopAction, s = getComputedStyle(b), r = b.getBoundingClientRect();
    const light = rgb => rgb.match(/[0-9]+/g).slice(0,3).reduce((v,n,i) => v + [0.2126,0.7152,0.0722][i] *
      (n <= 10 ? n / 3294.6 : ((n / 255 + 0.055) / 1.055) ** 2.4), 0);
    const a = light(s.color), z = light(s.backgroundColor);
    return (Math.max(a,z)+0.05)/(Math.min(a,z)+0.05) >= 3 && b.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2));
  })()`), '停止图标与背景对比度至少 3:1，按钮中心可点击');
  const checkFooter = `(() => {
    const c = testPane.chat, bar = c.meta.getBoundingClientRect(), dir = c.metaPath.getBoundingClientRect();
    const stats = c.metaStats.getBoundingClientRect(), usage = testPane.usageEl.getBoundingClientRect();
    if (dir.left - bar.left > 12) return false;
    return stats.width ? bar.right - stats.right <= 12 && Math.abs(usage.left + usage.right - bar.left - bar.right) < 3
      : bar.right - usage.right <= 12;
  })()`;
  ok(await ev(checkFooter), '目录靠左，上下文居中，实测速率与首字延迟靠右');
  ok(await ev(`testPane.chat.effortBtn.getAttribute('aria-label') === '推理强度 · xhigh'
    && testPane.chat.access.getAttribute('aria-label') === '启动权限 · 完全自主'`), '读屏可读出当前推理强度和权限');
  ok(await ev(`(() => {
    const all = [...${progress}], body = all[0]?.closest('.chat-turn-body');
    if (!body || all.length !== 6 || all.some(m => m.closest('.chat-process') || !m.checkVisibility())) return false;
    const direct = [...body.children];
    const order = direct.filter(el => el.matches('.chat-process, .chat-message[data-phase=commentary]'));
    const steps = [5, 3, 6, 4, 5, 4];
    if (order.length !== 13 || direct.at(-1) !== order[12]) return false;
    for (let i = 0; i < 6; i++) {
      const proc = order[i * 2], note = order[i * 2 + 1];
      if (!proc.matches('.chat-process[data-failed=false][data-running=false]') || proc.open
          || proc.querySelectorAll('.chat-tool').length === 0 || proc.querySelectorAll('.chat-message').length
          || !new RegExp('^已完成 ' + steps[i] + ' 步').test(proc.querySelector('.chat-process-summary').textContent)) return false;
      if (note !== all[i]) return false;
      if (note.getBoundingClientRect().top < proc.getBoundingClientRect().bottom - 0.5) return false;
      if (i && proc.getBoundingClientRect().top < order[i * 2 - 1].getBoundingClientRect().bottom - 0.5) return false;
    }
    const running = order[12];
    return running.matches('.chat-process[data-running=true]') && !running.open
      && running.querySelector('.chat-tool[data-id="progress-38"]')
      && running.getBoundingClientRect().top >= all.at(-1).getBoundingClientRect().bottom - 0.5;
  })()`), '六条阶段进展按时间顺序全程可见，步骤按阶段收拢且互不遮挡');
  ok(await ev(`(() => {
    const first = ${progress}[0], step = first.previousElementSibling;
    if (!step?.matches('.chat-process') || step.open) return false;
    step.querySelector('summary').click();
    const shown = step.open && step.querySelectorAll('.chat-tool').length > 0
      && step.querySelectorAll('.chat-message').length === 0
      && [...${progress}].every(m => m.checkVisibility() && !m.closest('.chat-process'));
    step.querySelector('summary').click();
    testPane.chat.bottom();
    return shown && !step.open;
  })()`), '展开历史步骤只读工具明细，阶段进展继续保持全部可见');
  await shot('running');
  await ev(`testPane.chat.renderPerformance(null); 0`);
  ok(await ev(checkFooter + ' && !testPane.chat.metaStats.checkVisibility()'), '没有速度数据时上下文自动靠右');
  await ev(`testPane.chat.renderPerformance(samplePage.performance); testPane.chat.extraBtn.click(); 0`);
  ok(await ev(`(() => {
    const menu = document.querySelector('.menu[aria-label=会话工具]');
    const rows = [...menu.querySelectorAll('[role=menuitem]')];
    return rows.every(r => r.innerText.trim() && !r.innerText.includes('undefined')) && menu.innerText.includes('插入斜杠命令')
      && !menu.innerText.includes('查找消息') && !menu.innerText.includes('切到终端');
  })()`), '加号菜单仅列出当前会话可用的操作');
  const addCommand = `document.querySelector('.menu[aria-label=会话工具] [role=menuitem]')`;
  await ev(`${addCommand}.click(); 0`);
  await until(`testPane.chat.slashMenu.checkVisibility() && testPane.chat.input.value === '/'
    && document.activeElement === testPane.chat.input && testPane.chat.slashMenu.innerText.includes('/compact')`, '插入斜杠后聚焦草稿并显示当前 CLI 命令');
  ok(await ev(`(() => {
    const c = testPane.chat;
    let stops = 0;
    const original = c.interrupt;
    c.interrupt = () => { stops++; };
    try {
      c.input.dispatchEvent(new KeyboardEvent('keydown', {key:'Escape', bubbles:true, cancelable:true}));
      return !c.slashMenuOpen && c.input.value === '/' && !stops;
    } finally { c.interrupt = original; }
  })()`), 'Esc 先收命令菜单，不清草稿也不中断会话');
  await ev(`testPane.chat.input.value = ''; testPane.chat.updateComposer(); 0`);
  ok(await ev(`(() => {
    const c = testPane.chat;
    let clicks = 0;
    const original = c.interrupt;
    c.interrupt = () => { clicks++; };
    try {
      const esc = options => c.input.dispatchEvent(new KeyboardEvent('keydown', {key:'Escape', bubbles:true, cancelable:true, ...options}));
      esc({isComposing:true}); esc({shiftKey:true}); esc({repeat:true});
      c.navigation.open('search'); esc({}); c.navigation.close(false);
      if (clicks) return false;
      esc({});
      return clicks === 1;
    } finally { c.interrupt = original; }
  })()`), '查找、输入法、组合键与长按 Esc 均不会误中断');

  await ev(`testPane.chat.input.value = savedDraft; testPane.chat.updateComposer(); 0`);
  ok(await ev(`testPane.chat.runStatus.contains(testPane.chat.stopBtn) && testPane.chat.sendBtn.checkVisibility()`), '开始输入后可发送，停止移到当前操作旁');
  await ev(`testPane.chat.extraBtn.click(); 0`);
  ok(await ev(`${addCommand}.getAttribute('aria-disabled') === 'true' && testPane.chat.input.value === savedDraft`), '非空草稿禁止插入会改变输入语义的斜杠命令');
  await ev(`(async () => (await import('/js/ui.js')).closeMenu('escape'))()`);
  await ev(`testPane.chat.locateMessage(samplePage.items.find(m => m.text.includes('同名目录会读到')), '同名目录会读到')`);
  await until(`document.querySelector('.chat-turn-body > .chat-message[data-phase=commentary] mark[data-chat-find]')?.checkVisibility()`, '搜索早期进展直接定位顶层原文');
  ok(await ev(`!document.querySelector('.chat-process[open]')`), '定位早期阶段进展无需展开步骤');
  await ev(`testPane.chat.revealLatest(); 0`);
  const openTools = `document.querySelector('.tabbar .workspace-tools').click(); 0`;
  await ev(openTools);
  await until(`['工作区文件','新建浏览器窗格','新建终端或 Agent…','向右拆分'].every(t => document.querySelector('.menu')?.innerText.includes(t))`, '合并的工作区菜单保留文件、浏览器、终端和拆分入口');
  await ev(`(async () => (await import('/js/ui.js')).closeMenu('escape'))()`);
  const openRead = `testPane.moreBtn.click(); 0`;
  const choice = (label) => `document.querySelector('.menu [role=menuitemradio][aria-label="${label}"]')`;
  await size(1680, 580);
  await until(`testPane.chat.scroller.scrollTop > 90`, '低窗口仍能定位到最新进展');
  const wheelTarget = await ev(`(() => {
    const b = testPane.chat.scroller.getBoundingClientRect();
    return { x: b.left + b.width / 2, y: b.top + b.height / 2 };
  })()`);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseWheel', ...wheelTarget, deltaX: 0, deltaY: -230 });
  await until(`!testPane.chat.stuck`, '上滚进入阅读状态');
  // WebKit animates native wheel events over several frames. Capture the
  // reading position after scrolling, before changing the column width.
  await ev(`(async () => {
    const scroller = testPane.chat.scroller;
    for (let last, still = 0; still < 3;) {
      await new Promise(requestAnimationFrame);
      still = last === scroller.scrollTop ? still + 1 : 0;
      last = scroller.scrollTop;
    }
  })()`);
  await ev(`window.anchor = testPane.chat.captureScrollState(); ${openRead}`);
  await until(`${choice('行宽 舒适')}?.getAttribute('aria-checked') === 'true'`, '会话菜单内直接调整行宽和字号');
  await ev(`${choice('行宽 宽屏')}.click(); 0`);
  await until(`Math.abs(${column}.width - 1080) < 2`, '宽屏使用 1080 像素，输入区同步');
  ok(await ev(`Math.abs(testPane.chat.composer.getBoundingClientRect().width - ${column}.width) < 2
    && testPane.chat.captureScrollState().anchorId === anchor.anchorId && testPane.chat.input.value === savedDraft`), '更改宽度保留阅读位置和草稿');
  await shot('reading-options');
  await ev(`${choice('行宽 紧凑')}.click(); ${choice('字号 大')}.click(); 0`);
  await until(`Math.abs(${column}.width - 780) < 2 && getComputedStyle(testPane.chat.input).fontSize === '18px'`, '紧凑行宽和大字可同时使用');
  await ev(`${choice('行宽 铺满')}.click(); 0`);
  ok(await ev(`${column}.width > 1200 && JSON.parse(localStorage.getItem('loom.settings')).chatWidth === 'full'`), '铺满设置持久化');
  await ev(`${choice('行宽 舒适')}.click(); ${choice('字号 标准')}.click(); (async () => (await import('/js/ui.js')).closeMenu('escape'))()`);
  await until(`Math.abs(${column}.width - 900) < 2 && !document.querySelector('.menu')`, '恢复舒适宽度');
  await ev(`(async () => {
    const c = testPane.chat;
    window.fixtureLead = savedLead;
    __loom.app.agentsByWs.bound(testPane.hostID).set(testPane.ws, [fixtureLead]);
    delete samplePage.performance;
    testPane.updateAgentInfo();
    __loom.app.agents.bound(testPane.hostID).set(fixtureLead.run, fixtureLead);
    c.renderRun(fixtureLead);
    const text = Array.from({length:26}, (_, i) => i === 24 ? '定位折叠正文里的未读标记' : ('第 ' + (i+1) + ' 项 · 核对长期任务切换时的草稿与阅读进度。')).join('\\n\\n');
    window.longQuestion = {type:'message', role:'user', text, id:'long-prompt', offset:0};
    samplePage.items = [longQuestion, ...samplePage.items.slice(1)];
    samplePage.end = samplePage.items.length * 8;
    c.bottom(); await c.load('latest');
    c.scroller.scrollTop = 0;
  })()`);
  const moreText = `document.querySelector('[data-id="long-prompt"] .chat-prompt-more')`;
  await until(`${moreText}?.checkVisibility() && ${moreText}.getAttribute('aria-expanded') === 'false'`, '长提问按自然行高折叠');
  const clip = `${moreText}.previousElementSibling`;
  ok(await ev(`${clip}.clientHeight < ${clip}.scrollHeight && ${clip}.textContent.includes('未读标记')`), '折叠只限制显示高度，保留完整内容');
  await ev(`${moreText}.click(); 0`);
  await until(`${clip}.clientHeight === ${clip}.scrollHeight`, '展开长提问');
  await ev(`${moreText}.click(); 0`);
  await until(`${clip}.clientHeight < ${clip}.scrollHeight`, '收起长提问');
  await ev(`(async () => { window.readingState = await import('/js/state.js'); __loom.app.settings.chatFoldPrompts = false; readingState.saveSettings(); })()`);
  ok(await ev(`!${moreText}.checkVisibility() && ${clip}.clientHeight === ${clip}.scrollHeight`), '可在设置中关闭折叠');
  await ev(`__loom.app.settings.chatFoldPrompts = true; readingState.saveSettings(); testPane.chat.locateMessage(longQuestion, '未读标记')`);
  await until(`${moreText}.getAttribute('aria-expanded') === 'true' && (() => {
    const hit = document.querySelector('.chat-list mark[data-chat-find]')?.getBoundingClientRect();
    const r = testPane.chat.scroller.getBoundingClientRect();
    return hit && hit.top >= r.top && hit.bottom <= r.bottom;
  })()`, '查找长提问会展开并滚到命中处');
  await until(`!testPane.chat.stuck && testPane.chat.mode === 'latest'`, '阅读位置在实时页的历史消息上');
  await ev(`(async () => {
    const c = testPane.chat;
    window.pushSample = async row => {
      samplePage.items.push({...row, offset:samplePage.end, id:'append-' + samplePage.end});
      samplePage.end += 8;
      await c.load('tail');
    };
    await pushSample({type:'tool',name:'read_file',text:'{}'});
  })()`);
  await until(`testPane.chat.jump.innerText.includes('有新进展')`, '离开底部时显示新进展');
  await ev(`(async () => { await pushSample({type:'message',role:'assistant',text:'草稿恢复验证结束。'}); await pushSample({type:'tool', name:'read_file',text:'{}'}); })()`);
  ok(await ev(`testPane.chat.jump.innerText.includes('有新消息') && testPane.chat.input.value === savedDraft`), '后续工具动作不覆盖未读消息或草稿');
  await ev(`testPane.chat.jump.click(); 0`);
  await until(`testPane.chat.jump.hidden && testPane.chat.list.innerText.includes('草稿恢复验证结束')`, '回到最新后呈现新消息');
  // A long native run can have hundreds of tool steps between short
  // messages. Cross both boundaries through the real renderer and scroller.
  await ev(`(async () => {
    const c = testPane.chat;
    window.historyFixture = { api:c.api, setting:__loom.app.settings.chatContinuous, before:[], after:[], rows:[] };
    const f = historyFixture;
    f.rows = Array.from({length:1200}, (_, i) => {
      const n = i % 300, id = 'scroll-' + i;
      const base = { id, offset:i*8, at:new Date(1763210000000+i*1500).toISOString() };
      if (n % 3 !== 2) return { ...base, type:'message', role:n % 2 ? 'assistant' : 'user',
        text:'历史段落 ' + i + '，验证中英文和 emoji 🔎。' + '这段话应在加载前后保持原位。'.repeat(5) };
      return { ...base, type:'tool', name:'read_file', call:'r'+i, text:'{"path":"src/main.go"}', completed:true };
    });
    c.api = { ...f.api, terminalChat: async (id, q) => {
      const end = q.before != null ? q.before/8 : q.after != null ? Math.min(f.rows.length, q.after/8+300) : f.rows.length;
      const start = q.after != null ? q.after/8 : Math.max(0, end-300);
      if (q.before != null) { f.before.push(q.before); await new Promise(resolve => setTimeout(resolve, 130)); }
      if (q.after != null) f.after.push(q.after);
      return { ...samplePage, start:start*8, end:end*8, newer:end<f.rows.length, items:f.rows.slice(start, end) };
    }};
    f.wheel = deltaY => c.scroller.dispatchEvent(new WheelEvent('wheel', {deltaY, bubbles:true}));
    f.top = id => [...c.list.querySelectorAll('.chat-message')].find(m=>m._chatIds?.includes(id))?.getBoundingClientRect().top;
    f.up = () => { c.markUserScrollIntent({away:true}); c.scroller.scrollTop = 0; f.wheel(-50); };
    c.bottom(); await c.load('latest');
  })()`);
  await until(`!testPane.chat.loading && testPane.chat.start === 7200 && testPane.chat.scroller.scrollHeight > testPane.chat.scroller.clientHeight`, '工具密集会话首屏仍保持真实分页');
  ok(await ev(`testPane.chat.continuousHistory && testPane.chat.earlier.innerText.trim() === '更早的消息' && testPane.chat.items.size === 300`), '默认连续阅读，隐藏跨页工具配对信息');
  await ev(`(() => {
    const c = testPane.chat, f = historyFixture;
    c.input.focus(); c.markUserScrollIntent({away:true}); c.scroller.scrollTop=0;
    f.first = f.top('scroll-900');
    f.wheel(-35); f.wheel(-50); f.wheel(-50);
  })()`);
  await until(`testPane.chat.start === 4800 && !testPane.chat.loading`, '滚到顶部自动补入上一页');
  await sleep(180);
  ok(await ev(`historyFixture.before.length === 1 && document.activeElement === testPane.chat.input && Math.abs(historyFixture.top('scroll-900') - historyFixture.first) <= 2 && testPane.chat.items.size === 600`), '反复滚轮只读取一次，相同消息位置和输入焦点不变');
  await ev(`(async () => {
    const f=historyFixture, c=testPane.chat;
    f.rows.push({id:'scroll-fresh', offset:9600, type:'message', role:'assistant', text:'新的验证结果'});
    await c.load('tail');
  })()`);
  ok(await ev(`testPane.chat.tailEnd === 9608 && !testPane.chat.items.has('scroll-fresh') && Math.abs(historyFixture.top('scroll-900') - historyFixture.first) <= 2`), '阅读期间的新增回复只提示，不移动当前消息');
  await ev(`historyFixture.up()`);
  await until(`!testPane.chat.loading && testPane.chat.mode === 'history' && !testPane.chat.next.hidden`, '继续上翻淘汰最远一侧，保留后续消息入口');
  await ev(`(() => { const c = testPane.chat; c.scroller.scrollTop=c.scroller.scrollHeight; historyFixture.wheel(50); })()`);
  await until(`!testPane.chat.loading && testPane.chat.mode === 'latest' && testPane.chat.items.has('scroll-fresh')`, '向下滚动可连续返回最新消息');
  ok(await ev(`testPane.chat.items.size <= 900 && testPane.chat.windowPage.byId.size === testPane.chat.windowPage.items.length`), '跨页后缓存有界且消息不重复');
  await ev(`(async () => {
    const f = historyFixture, c = testPane.chat;
    __loom.app.settings.chatContinuous = false;
    c.bottom(); await c.load('latest'); f.before.length = 0; f.up();
  })()`);
  await sleep(220);
  ok(await ev(`historyFixture.before.length === 0 && !testPane.chat.earlier.hidden`), '关闭连续阅读后保留手动翻页');
  await ev(`testPane.chat.earlier.click(); 0`);
  await until(`!testPane.chat.loading && testPane.chat.mode === 'history' && testPane.chat.items.size === 300`, '关闭自动加载仍能按页阅读');
  await ev(`(async () => {
    const f = historyFixture, c = testPane.chat;
    __loom.app.settings.chatContinuous = true;
    f.rows = f.rows.slice(0, 1200).map((item, n) => ({ id:item.id, offset:item.offset, type:'tool',
      name:'read_file', text:'{"path":"src/test.go"}', call:'read-' + n, completed:true }));
    f.before.length = 0; c.userScrollAwayUntil = 0; c.bottom(); await c.load('latest');
  })()`);
  await until(`historyFixture.before.length === 2 && testPane.chat.items.size === 900 && !testPane.chat.loading`, '全是折叠工具时，首屏补读到有界窗口上限');
  await ev(`testPane.chat.load('tail')`);
  ok(await ev(`historyFixture.before.length === 2 && testPane.chat.stuck && testPane.chat.mode === 'latest' && testPane.chat.jump.hidden`), '短页轮询仍跟随最新，不继续翻历史');
  await ev(`(async () => {
    const f = historyFixture, c = testPane.chat;
    for (let i = 0; i < f.rows.length; i += 30) {
      const row = f.rows[i], role = i % 150 ? 'assistant' : 'user';
      f.rows[i] = { id:row.id, offset:row.offset, type:'message', role,
        text:'历史正文 ' + i + '，' + '这是一个比较长的段落。'.repeat(70) };
    }
    f.before.length = 0; c.bottom(); await c.load('latest');
  })()`);
  ok(await ev(`historyFixture.before.join(',') === '7200,4800' && testPane.chat.stuck && testPane.chat.mode === 'latest'
    && testPane.chat.items.has('scroll-1199') && testPane.chat.items.has('scroll-450')
    && testPane.chat.scroller.scrollHeight > 3 * testPane.chat.scroller.clientHeight
    && testPane.chat.items.size <= 900 && testPane.chat.windowPage.byId.size === testPane.chat.items.size`),
    '300 条里只有两条提问时，即使内容已经铺满多屏也自动补历史，并保留最新消息与可见游标');
  await ev(`(() => {
    const c = testPane.chat; c.api = historyFixture.api; __loom.app.settings.chatContinuous = historyFixture.setting;
    delete window.historyFixture;
  })()`);
  await ev(`(async () => {
    Object.assign(samplePage, savedPage);
    const c = testPane.chat;
    c.bottom(); await c.load('latest');
    window.fixtureLead = null;
  })()`);
  await theme('dark');
  await size(1440, 900);
  const newDraft = `document.activeElement?.matches('.start-page .start-input')`;
  const settled = () => ev(`document.fonts.ready.then(() => new Promise(resolve =>
    requestAnimationFrame(() => requestAnimationFrame(() => resolve(true)))))`);
  await settled();
  await ev(`(() => {
    const c = testPane.chat;
    c.cancelLayoutPin();
    c.scroller.scrollTop = Math.floor((c.scroller.scrollHeight - c.scroller.clientHeight) / 4);
  })()`);
  await settled();
  await ev(`window.originTab = document.querySelector('.tab[aria-selected=true]').dataset.tab;
    window.originSize = __loom.app.terms.size;
    window.oldScroll = testPane.chat.scroller.scrollTop; window.oldPlace = testPane.chat.captureScrollState();
    document.querySelector('.ws-card[data-active=true] .ws-compose').click()`);
  await until(newDraft, '已有会话时显示同一编辑器');
  ok(await ev(`(() => {
    const page = document.querySelector('.start-page'), panel = page.closest('.ctx-space');
    const sail = page.querySelector('.start-sail');
    return !page.closest('.dialog') && sail.checkVisibility()
      && getComputedStyle(sail).backgroundImage.includes('argo-horizon.svg')
      && ['width','height','top','left'].every(key => Math.abs(page.getBoundingClientRect()[key] - panel.getBoundingClientRect()[key]) < 1)
      && !testPane.el.checkVisibility() && !!document.querySelector('.session-draft[aria-selected=true]');
  })()`), '新会话铺满会话区并显示帆船，原会话仍在后台');
  await ev(`window.oldInput = document.activeElement;
    document.querySelector('.start-page .start-cli').focus(); window.loom.command('newSession'); 0`);
  ok(await ev(`oldInput === document.activeElement && document.querySelectorAll('.session-draft').length === 1
    && __loom.app.terms.size === originSize && sent.length === 1`), '重复新建聚焦同一张草稿，发送前不创建终端');
  const cancelDraft = (ime) => ev(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown',
    { key:'Escape', code:'Escape', bubbles:true, cancelable:true, isComposing:${ime} })); 0`);
  await cancelDraft(true);
  ok(await ev(newDraft), 'Esc 先退出中文输入法，不关闭草稿');
  await cancelDraft(false);
  await until(`!document.querySelector('.session-draft') && testPane.el.checkVisibility()`, 'Esc 回到原会话');
  await settled();
  ok(await ev(`document.querySelector('.tab[aria-selected=true]').dataset.tab === originTab
    && !oldPlace.stuck && Math.abs(testPane.chat.scroller.scrollTop - oldScroll) < 2 && __loom.app.terms.size === originSize`), '草稿关闭后原会话选择与阅读位置保持不变');
  await ev(`window.loom.command('newSession')`);
  await until(newDraft, '快捷键进入当前目录的新会话');
  await page.send('Input.insertText', { text: '列出这周还没有处理的回归问题' });
  await shot('start-over-chat');
  await size(745, 630);
  await settled();
  ok(await ev(`(() => {
    const panel = document.querySelector('.start-page'), box = panel.querySelector('.session-start');
    return box.clientWidth < 520 && panel.scrollWidth <= panel.clientWidth && box.scrollWidth <= box.clientWidth
      && box.querySelector('.start-sail').getBoundingClientRect().bottom < box.querySelector('h2').getBoundingClientRect().top;
  })()`), '窄窗帆船移到标题上方，输入框不溢出');
  await shot('start-over-chat-narrow');
  await size(1440, 900);
  await ev(`document.querySelector('.tab[data-tab="' + CSS.escape(originTab) + '"]').click(); 0`);
  await until(`!document.querySelector('.session-draft') && testPane.el.checkVisibility()`, '点旧标签退出新会话');
  await ev(`window.loom.command('newSession')`);
  await until(newDraft, '切回草稿页');
  ok(await ev(`document.activeElement.value === '列出这周还没有处理的回归问题' && window.loom.command('closeTab')
    && !document.querySelector('.start-page') && __loom.app.terms.size === originSize && testPane.el.checkVisibility()`),
    '切回保留文字，用关闭窗格快捷键只关闭草稿');
  await ev(`window.loom.command('newSession')`);
  await until(newDraft, '重新打开草稿页');
  await ev(`screenshot(document.activeElement); 0`);
  await ev(`document.querySelector('.session-draft .close').click(); document.querySelector('.ws-card[data-active=true] .ws-compose').click(); 0`);
  await until(`document.activeElement?.matches('.start-page .start-input')`, '返回当前工作区草稿');
  ok(await ev(`document.activeElement?.value === '列出这周还没有处理的回归问题' && document.querySelectorAll('.start-page .start-image').length === 1`), '关闭再打开会保留文字和图片草稿');
  await ev(`document.querySelector('.session-draft .close').click(); document.querySelector('.ws-card[data-ws-card="${b.id}"] .ws-compose').click(); 0`);
  await until(`__loom.app.wsId === '${b.id}' && document.activeElement === ${input}`, '在另一个工作区新建');
  ok(await ev(`${input}.value === '' && !${input}.closest('.session-start').querySelector('.start-image') && ${input}.closest('.session-start').querySelector('.start-location').title === ${JSON.stringify(roots.tools)}`), '跨工作区自动定位目录，草稿不串用');
  await ev(`document.querySelector('.ws-card[data-ws-card="${a.id}"] .ws-compose').click(); 0`);
  await until(`__loom.app.wsId === '${a.id}' && document.activeElement?.matches('.start-page .start-input')`, '切回上个工作区');
  ok(await ev(`document.activeElement.value === '列出这周还没有处理的回归问题'`), '切回原工作目录保留未发的消息');
  await ev(`document.querySelector('.session-draft .close').click();
    window.queries = [];
    window.failPage = true;
    const sendTasks = window.fetch;
    const commit = 'a7c4b625'.repeat(5);
    window.fixtureRows = fixtureRows.map(t => ({ ...t, model: 'gpt-6.3-astra',
      worktree: { base: commit, baseCommit: commit, distance: { ahead: 0, behind: 0 } } }));
    const latest = { ...fixtureRows[0], name: '整理发布说明', model: 'gpt-6.2-sol', summary: '已整理安装方式及版本变化，等待核对。', round: 3, rounds: 3 };
    const old = { ...latest, id: 'earlier', summary: '目前只完成了初稿', state: 'done', outcome: 'partial', round: 2 };
    window.fetch = (url, init) => {
      const p = new URL(url, location.href);
      if (p.pathname.includes('/api/tasks/earlier/')) return Promise.resolve(Response.json({ lines: [], offset: 0, ended: true, state: 'done' }));
      if (!p.searchParams.has('history')) return sendTasks(url, init);
      const q = Object.fromEntries(p.searchParams);
      queries.push(q);
      if (q.before && failPage) { window.failPage = false; return Promise.reject(new Error('读取下一页失败')); }
      const rows = q.family ? [latest, old] : q.q ? [old] : q.before ? [{ ...latest, id: 'next' }] : [latest, ...fixtureRows.slice(1)];
      return Promise.resolve(Response.json({ rows, total: rows.length, next: q.q || q.family || q.before ? '' : 'index' }));
    };
    (async () => {
      await (await import('/js/bgtasks.js')).refreshBgTasks();
      document.querySelector('.sb-nav-item[title="后台任务"]').click();
    })()`);
  await until(`!!document.querySelector('.history-rounds')`, '任务历史已打开');
  ok(await ev(`queries.length === 1 && queries[0].ws === '${a.id}' && document.querySelector('.history-more').checkVisibility()`), '历史只查询当前工作区，按需翻页');
  ok(await ev(`!document.querySelector('.history-rows').innerText.includes('a7c4b625') &&
    document.querySelector('.history-info').innerText.includes('Atlas / 全部 7 个任务') &&
    document.querySelectorAll('.history-branch:not([hidden])').length === 0`), '固定提交不显示成最新分支，任务数量标明范围');
  await shot('task-history');
  await ev(`(async () => {
    window.liveHistoryEntry = document.querySelector('.history-entry[data-execution="pkg"] .history-open');
    liveHistoryEntry.focus();
    window.fixtureRows = fixtureRows.map(t => t.id !== 'pkg' ? t :
      { ...t, state:'done', outcome:'reported_done', summary:'安装包签名已验证', worktree:{ ...t.worktree, distance:{ ahead:1, behind:0 } } });
    await (await import('/js/bgtasks.js')).refreshBgTasks();
  })()`);
  await until(`liveHistoryEntry.innerText.includes('汇报完成') && liveHistoryEntry.innerText.includes('安装包签名已验证')`, '任务完成后历史中的状态和汇报原地更新');
  ok(await ev(`liveHistoryEntry === document.activeElement && queries.length === 1 && liveHistoryEntry.innerText.includes('领先 1')
    && !liveHistoryEntry.innerText.includes('a7c4b625')`), '焦点和分页位置保持不变，没有重复查询历史');
  await shot('task-history-live');
  await ev(`(async () => {
    window.fixtureRows = fixtureRows.map(t => t.id === 'pkg' ? { ...t, summary:'补充了校验结果' } : t);
    await (await import('/js/bgtasks.js')).refreshBgTasks();
  })()`);
  await until(`liveHistoryEntry.innerText.includes('补充了校验结果') && liveHistoryEntry === document.activeElement`, '同一状态的迟到汇报原地刷新');
  await ev(`document.querySelector('.history-more').click()`);
  await until(`document.querySelector('.history-more').checkVisibility() && document.querySelector('.history-info').textContent.includes('无法连接')`, '翻页失败可重试');
  ok(await ev(`document.activeElement.matches('.history-more') && !!document.querySelector('.history-rounds')`), '翻页失败保留记录、光标和重试入口');
  await ev(`document.querySelector('.history-more').click()`);
  await until(`!!document.querySelector('[data-execution=next]')`, '第二页');
  await ev(`document.querySelector('.history-rounds').click()`);
  await until(`!!document.querySelector('[data-execution=earlier]')`, '看往期轮次');
  ok(await ev(`queries.at(-1).family === 'notes' && document.querySelector('[data-execution=earlier]').innerText.includes('第 2 轮')`), '查看全部轮次及每轮状态');
  await ev(`document.querySelector('.history-back').click(); 0`);
  ok(await ev(`!!document.querySelector('[data-execution=next]') && document.activeElement.matches('.history-rounds')`), '返回后保留已加载页面与焦点');
  await ev(`const search = document.querySelector('.history-search input'); search.focus(); search.value='初稿'; search.dispatchEvent(new InputEvent('input', {bubbles:true})); 0`);
  await until(`!!document.querySelector('[data-execution=earlier]')`, '搜索历史');
  await ev(`document.querySelector('.history-open').click(); 0`);
  await until(`!!document.querySelector('.tr-pane[data-pane="transcript:earlier"]')`, '定位历史轮次');
  ok(await ev(`queries.at(-1).q === '初稿' && !document.querySelector('.task-history-dialog')`), '命中上一轮时直接打开对应执行');
  const pick = id => ev(`document.querySelector('.ws-card[data-ws-card="${id}"] .ws-compose').click(); 0`);
  const dialog = `document.querySelector('.start-page .start-input')`;
  await pick(a.id);
  await until(`${dialog}?.value === '列出这周还没有处理的回归问题'`, '提交已有草稿');
  await ev(`(() => {
    const send = window.fetch;
    window.calls = 0;
    window.fetch = (url, init) => {
      if (new URL(url, location.href).pathname !== '/api/agents' || init?.method !== 'POST') return send(url, init);
      calls++;
      return new Promise(resolve => { window.finishPost = answer => {
        window.finishPost = null;
        resolve(answer ? send(url, init) : Response.json({ error: '合成启动失败' }, { status: 409 }));
      }; });
    };
    document.querySelector('.start-page .start-submit').click();
  })()`);
  await until(`!!window.finishPost`, '等待模拟慢响应');
  await ev(`document.querySelector('.session-draft .close').click(); 0`);
  await pick(a.id);
  await until(`${dialog}?.readOnly`, '等待中重开保留只读状态');
  await ev(`document.querySelector('.start-page .start-submit').click(); window.finishPost(false); 0`);
  await until(`!document.querySelector('.start-page .start-submit').disabled`, '失败后新表单解锁');
  ok(await ev(`calls === 1 && pastes === 2 && document.querySelector('.start-page .start-image') && ${dialog}.value === '列出这周还没有处理的回归问题'`), '慢启动重开不会重复投递，失败后可用原文重试');
  await ev(`document.querySelector('.start-page .start-submit').click(); 0`);
  await until(`!!window.finishPost && calls === 2`, '明确重试');
  await ev(`document.querySelector('.session-draft .close').click(); 0`);
  await pick(b.id);
  await until(`__loom.app.wsId === '${b.id}' && document.activeElement === ${input}`, '慢回执期间切到另一个工作区');
  await page.send('Input.insertText', { text: '另一个工作区的草稿' });
  await ev(`window.finishPost(true); 0`);
  await until(`sent.length === 2`, '收到了原始工作区的请求');
  await until(`import("/js/api.js").then(({api})=>api.agents("${a.id}")).then(list=>list.length>1)`, '服务已接收两个会话');
  ok(await ev(`__loom.app.wsId === '${b.id}' && ${input}.value === '另一个工作区的草稿' && document.activeElement === ${input}`), '迟到的回执不抢走其他工作区的输入焦点');
  await pick(a.id);
  await until(`__loom.app.wsId === '${a.id}' && ${dialog} && !${dialog}.readOnly`, '返回提交成功的会话');
  ok(await ev(`!${dialog}.value && !document.querySelector('.start-page .start-image') && calls === 2 && pastes === 2 && sent[1].images.length === 1`), '重试复用上传，跨工作区成功回执清空已消费的图文草稿');
  await ev(`screenshot(${dialog}); 0`);
  ok(await ev(`!document.querySelector('.start-page .start-submit').disabled && !${dialog}.value`), '纯图片也可以开始会话');
  await ev(`document.querySelector('.session-draft .close').click(); 0`);
  await pick(b.id);
  await until(`__loom.app.wsId === '${b.id}' && !!${input}`, '切回未启动的工作区');
  await ev(`document.querySelector('.sb-mode[data-mode=terminal]').click(); 0`);
  await until(`document.querySelector('.ctx-space:not([hidden]) .start-again')?.innerText.includes('Codex')`, '当前主机保留最近启动的 CLI');
  await ev(`const again = document.querySelector('.ctx-space:not([hidden]) .start-again'); again.click(); again.click(); 0`);
  await until(`!!window.finishPost && calls === 3`, '快速启动时拦截测试请求');
  await ev(`window.finishPost(true); 0`);
  await until(`sent.length === 3 && !!document.querySelector('.ctx-space:not([hidden]) .pane:not(.chat-active)')`, '从终端模式启动直接进入 CLI');
  ok(await ev(`calls === 3 && sent[2].profile === 'codex' && sent[2].cwd === ${JSON.stringify(roots.tools)} && sent[2].ws === '${b.id}' && !sent[2].prompt && !sent[2].images`), '快速启动不携带聊天草稿，连点只投递一次');
  // Multiple tabs have a separate workspace toolbar. Exercise it with real
  // mock sessions, including the inactive workspace and narrowest sidebar.
  await ev(`document.querySelector('.sb-mode[data-mode=session]').click(); 0`);
  await until(`__loom.term.paneOf(__loom.term.currentTerminalId())?.chat?.active`, '切到会话模式保留当前会话');
  const another = await apiPost('/api/terminals', { ws: b.id, cwd: roots.tools, title: '发布校验', context: 'root:' + roots.tools });
  await apiPost(`/__mock/terminals/${another.id}/foreground`, { process: 'agy', state: 'done', title: '发布校验' });
  await ev(`(async () => {
    window.releasePane = __loom.term.paneOf(__loom.term.currentTerminalId());
    await __loom.sidebar.refreshAgentTerminals();
    await __loom.term.openTerminal(${JSON.stringify(another.id)});
    await __loom.term.openTerminal(releasePane.id);
  })()`);
  await until(`releasePane.head.checkVisibility() && releasePane.chat.active && releasePane.scopeBtn.checkVisibility()`, '多会话展示工作区操作行');
  const card = `document.querySelector('.ws-card[data-ws-card="${b.id}"]')`;
  const other = `document.querySelector('.ws-card[data-ws-card="${a.id}"]')`;
  const buttonsFit = `[ ${card}, ${other} ].every(card => {
    const row = card.querySelector('.ws-row'), bounds = row.getBoundingClientRect();
    return ['.ws-compose', '.row-more'].every(selector => {
      const button = row.querySelector(selector), box = button.getBoundingClientRect();
      return button.checkVisibility({ opacityProperty: true, visibilityProperty: true }) && box.width >= 18
        && box.right <= bounds.right + 1 && button.contains(document.elementFromPoint(box.x + box.width/2, box.y + box.height/2));
    });
  })`;
  for (const appearance of ['light','dark']) {
    await theme(appearance);
    await until(`(() => {
      const head = releasePane.head.getBoundingClientRect(), scope = releasePane.scopeBtn.getBoundingClientRect();
      const menu = releasePane.moreBtn.getBoundingClientRect();
      const bar = releasePane.head.closest('.term-body').previousElementSibling;
      const tab = bar.querySelector('.tab[aria-selected="true"]'), sibling = bar.querySelector('.tab[aria-selected="false"]');
      const neutral = color => {
        const [r,g,b] = color.match(/[0-9]+/g).map(Number);
        return r === g && g === b;
      };
      return tab && sibling && neutral(getComputedStyle(tab, '::after').backgroundColor)
        && neutral(getComputedStyle(${card}.querySelector('.ws-compose')).color)
        && getComputedStyle(tab).backgroundColor !== getComputedStyle(sibling).backgroundColor
        && getComputedStyle(tab, '::after').display !== 'none' && getComputedStyle(bar).borderBottomWidth !== '0px'
        && getComputedStyle(${card}).boxShadow !== 'none' && releasePane.scopeBtn.innerText === '发布准备'
        && scope.left < head.left + 35 && menu.right > head.right - 64 && menu.left > head.left + head.width / 2;
    })()`, `${appearance} 模式标签、边线和工具分区`);
    ok(await ev(buttonsFit), `${appearance} 模式当前和非当前工作区都可直接新建和操作`);
    ok(await ev(`(() => {
      const mark = name => ${card}.querySelector('.agent-row .logo[data-cli="' + name + '"]');
      const agy = mark('agy'), codex = mark('codex');
      return agy?.querySelector('circle') && codex?.querySelector('path')
        && getComputedStyle(agy).color === '${appearance === 'light' ? 'rgb(91, 92, 230)' : 'rgb(129, 140, 248)'}'
        && getComputedStyle(agy).color !== getComputedStyle(codex).color;
    })()`), `${appearance} 模式手动 AGY 独立于 Codex 和 Gemini 标志`);
    await shot('workspace-tabs-' + appearance);
  }
  await ev(`releasePane.moreBtn.click(); 0`);
  await until(`document.querySelector('.menu')?.innerText.includes('回顾我的要求')`, '在更多菜单回顾我的要求');
  await ev(`(async () => (await import('/js/ui.js')).closeMenu('escape'))()`);
  await size(925, 760);
  await ev(`document.querySelector('#sidebar').style.setProperty('--sb-w','195px')`);
  await until(`${card}.querySelectorAll('.agent-row .logo').length >= 2 && ${buttonsFit}`, '窄侧栏仍保留 CLI 标识和常用按钮');
  const toggle = `${card}.querySelector('.ws-agents-toggle')`;
  await ev(`${toggle}.click(); 0`);
  await until(`${toggle}.getAttribute('aria-expanded') === 'false' && !${card}.querySelector('.agent-row')`, '点击计数收起会话');
  await ev(`(() => {
    const row = ${card}.querySelector('.ws-row');
    row.focus();
    row.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
  })()`);
  await until(`${toggle}.getAttribute('aria-expanded') === 'true' && ${card}.contains(document.activeElement)`, '方向键展开后保留工作区焦点');
  ok(await ev(`__loom.term.currentTerminalId() === releasePane.id && calls === 3`), '工作区收放不切换或新建终端');
  await shot('workspace-tabs-narrow');
  await ev(`window.loom.command('newSession')`);
  await until(newDraft, '从多个会话打开新一页');
  await page.send('Input.insertText', { text:'从新页发送' });
  await ev(`document.querySelector('.start-page .start-submit').click(); 0`);
  await until(`!!window.finishPost && calls === 4`, '新页请求等待接收');
  await ev(`window.waitForRecord = true; window.finishPost(true); 0`);
  await until(`sent.length === 4 && __loom.app.terms.size >= 3 && document.activeElement.matches('.chat-composer')
    && __loom.term.paneOf(__loom.term.currentTerminalId())?.chat?.waiting`, '收到新会话的终端，等待会话记录时焦点留在编辑区域');
  await ev(`window.waitForRecord = false; __loom.term.paneOf(__loom.term.currentTerminalId()).chat.load('latest')`);
  await until(`!document.querySelector('.session-draft') && __loom.term.currentTerminalId() !== releasePane.id &&
    __loom.term.paneOf(__loom.term.currentTerminalId())?.chat?.input === document.activeElement`, '启动成功后将焦点交给新会话');
  ok(await ev(`sent.length === 4 && sent[3].prompt.endsWith('从新页发送') && sent[3].cwd === ${JSON.stringify(roots.tools)}
    && releasePane.el.isConnected && !releasePane.el.checkVisibility()`), '整页发送一次，保留原会话，继承当前目录');
  await ev(`window.loom.command('newSession')`);
  await until(newDraft, '重新打开新会话');
  await page.send('Input.insertText', { text:'延迟接收' });
  await ev(`document.querySelector('.start-page .start-submit').click(); 0`);
  await until(`!!window.finishPost && calls === 5`, '第二个请求尚未返回');
  await ev(`__loom.term.focusTerminal(releasePane.id); releasePane.chat.input.focus(); window.finishPost(true); 0`);
  await until(`sent.length === 5 && __loom.app.terms.size >= 4`, '同一工作区的后台会话已经创建');
  await settled();
  ok(await ev(`__loom.term.currentTerminalId() === releasePane.id && document.activeElement === releasePane.chat.input
    && !document.querySelector('.session-draft')`), '提交后主动切回同一工作区的旧会话，迟到的回执不抢焦点');
  await ev(`__loom.bus.emit('unauthorized'); __loom.bus.emit('unauthorized'); 0`);
  ok(await ev(`(() => {
    const dialogs = [...document.querySelectorAll('.dialog')].filter(d => d.querySelector('h2')?.textContent === '需要访问口令');
    const body = dialogs[0]?.innerText;
    return dialogs.length === 1 && body.includes('argo token') && body.includes(location.origin + '/?t=<口令>') && !body.includes('远程');
  })()`), '单机访问提示使用当前地址和端口，重复请求只弹出一次');
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  try { await shot('failure'); } catch { /* ignore */ }
} finally {
  const realErrors = errors;
  if (realErrors.length) console.error('页面错误：\n' + realErrors.join('\n'));
  else console.log('  ✓ Argo 页面控制台无异常、无 console.error');
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed || realErrors.length ? 'E2E（session-start）失败' : `E2E（session-start）通过（${results.length} 项断言）`);
  process.exit(failed || realErrors.length ? 1 : 0);
}
