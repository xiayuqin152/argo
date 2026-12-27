#!/usr/bin/env node
// IA-01…IA-04: the command palette's 「>」 mode finds settings and the
// right-click-only features, and says why a command cannot run; the settings
// page is grouped the way users look for things.
//
//   1. 「>token」 lists 用量统计… (keyword) and the status-bar setting; picking
//      the setting opens 终端与显示 with that switch focused and outlined;
//   2. 「>网关」 jumps to 连接与网络 › 网关 (the gateway group comes first);
//   3. a command that cannot run (停止广播输入, 退役任务… on a repo) is listed
//      dimmed; Enter keeps the palette open and shows its one-line reason;
//      a setting that needs the Mac app says so the same way;
//   4. 「>leader」 → 新建团队 Leader… opens the ＋ menu with 团队 Leader ticked;
//   5. the settings categories are in the new order and the two continuation
//      switches each state where they run;
//   6. IA-06 / FT45-02 ②: 「新」 beside a new command and a new settings
//      category until it is used once; the shell's update notes add one;
//   7. UX-C02: ⌘K finds an Agent and a plain terminal by name under their
//      workspace with the Agent's status; Enter focuses that terminal;
//   8. FT53-01/02, FT58-01, FT78-01: 「》」 opens command mode, English id
//      words and pinyin find Chinese titles, no search while an IME
//      composes, a bare ⌘K ↵ leaves the current context, commands that
//      cannot run sit after the others with their reason on the row;
//   9. FT58-02/03: a mouse click on a workspace row or a directory picked in
//      「选择工作目录」 puts the keyboard in that context's terminal (and says
//      so); Enter on a sidebar row keeps the keyboard in the sidebar;
//      回到上一个上下文 flips between the last two places;
//  10. WOW-05: a bare 「>」 starts with 常用 under a heading; a command run
//      from the palette comes back first under 最近用过, listed once (a run
//      from another entry is not recorded).
//
//   node web/dev/e2e-palette-ia.mjs [--shots DIR] [--keep]
//
// Runs against web/dev/mock.mjs in headless Chromium over CDP with a
// throwaway HOME and a random port. Never touches a real Loom server.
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

const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-palette-ia-home-'));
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
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 1000, deviceScaleFactor: 1, mobile: false });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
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
async function key(k, code, vk) {
  await page.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
}
const enter = () => key('Enter', 'Enter', 13);
const escape = () => key('Escape', 'Escape', 27);
// Opens the palette in 「>」 mode with `q` typed through the input event path.
async function palette(q) {
  if (!(await ev(`!!document.querySelector('.palette')`))) {
    ok(await ev(`window.loom.command('commandPalette')`), '打开命令面板');
    await until(`!!document.querySelector('.palette input')`, '命令面板');
  }
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = ${JSON.stringify('>' + q)}; i.dispatchEvent(new Event('input')); })()`);
  await until(`document.querySelector('.palette li[role=option]')`, `「>${q}」有结果`);
}
const rows = () => ev(`[...document.querySelectorAll('.palette li[role=option]')].map((li) => ({ text: li.textContent, label: li.querySelector('.base')?.textContent || '', off: li.getAttribute('aria-disabled') === 'true', sel: li.getAttribute('aria-selected') === 'true' }))`);
// Moves the palette selection to the row whose text includes `text`.
async function select(text) {
  // Async settings can add the target after this query already has other rows.
  await until(`[...document.querySelectorAll('.palette li[role=option] .base')].some((el) => el.textContent.startsWith(${JSON.stringify(text)}))`, `列表出现「${text}」`);
  const list = await rows();
  const i = list.findIndex((r) => r.label.startsWith(text));
  ok(i >= 0, `列表里有「${text}」`);
  for (let n = list.findIndex((r) => r.sel); n < i; n++) await key('ArrowDown', 'ArrowDown', 40);
  await until(`document.querySelector('.palette li[aria-selected="true"]')?.textContent.includes(${JSON.stringify(text)})`, `选中「${text}」`);
}
const settingsOpen = `!document.getElementById('settings').hidden`;
const activeCat = `document.querySelector('.settings-tab[aria-selected="true"]')?.dataset.cat`;
const closeSettings = async () => { await ev(`document.querySelector('.settings-back')?.click()`); await until(`document.getElementById('settings').hidden`, '设置关闭'); };

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'alpha', [roots.api, roots.web], { focus: [roots.api, roots.web] });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  // Keep the fixture inside the two-week announcement window.
  await ev(`import('/js/whats-new.js').then(({ marks }) => {
    const since = new Date().toISOString();
    marks.add(['cmd:newLeader', 'set:resume', 'set:network'].map(id => ({ id, since })));
  })`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && !!__loom.app.ui.ctx`, '进入 alpha 并选中上下文');
  await until(`__loom.term.workspaceStatus() === 'ready'`, '终端列表已读完');

  console.log('1. 「>token」：关键词命中命令；开关类设置在面板里直接切换（FT154-04）');
  await palette('token');
  let list = await rows();
  ok(list.some((r) => r.text.includes('用量统计') && r.text.includes('token')), '「用量统计…」靠关键词 token 命中，并标出命中的词');
  ok(list.some((r) => r.text.includes('状态栏显示今日 Token') && r.text.includes('设置')), '设置项「状态栏显示今日 Token」出现在命令里');
  const usageBefore = await ev(`!!__loom.app.settings.usageIndicator`);
  await select('设置：状态栏显示今日 Token');
  await shot('palette-token');
  await enter();
  await until(`!document.querySelector('.palette') && __loom.app.settings.usageIndicator === ${!usageBefore}`, '回车直接切换开关，面板关闭');
  ok(await ev(`document.getElementById('settings').hidden`), '开关在原地切换，不打开设置页');
  await palette('token');
  await select('设置：状态栏显示今日 Token');
  await enter();
  await until(`__loom.app.settings.usageIndicator === ${usageBefore}`, '再切一次回到原值');

  console.log('1b. IA-01 关键词挂在页面自己的条目上：「>font」找到「设置：字号」，跳到分区并聚焦');
  await palette('font');
  ok((await rows()).some((r) => r.text.includes('设置：字号')), '「font」只写在 IA-01 关键词里，命中终端字号这一行');
  await select('设置：字号');
  await enter();
  await until(settingsOpen, '设置页打开');
  await until(`${activeCat} === 'terminal'`, '跳到「终端与显示」');
  await until(`document.activeElement?.dataset?.key === 'termFont'`, '焦点在「字号」输入框上');
  ok(await ev(`document.activeElement.closest('.set-row').classList.contains('set-flash')`), '这一行短暂闪一下');
  ok(await ev(`document.querySelector('.settings-tab[aria-selected="true"]').textContent.trim() === '终端与显示'`), '分区名「终端与显示」');
  await shot('settings-font-focused');
  await closeSettings();

  console.log('2. 「>解封」：跳到连接与网络，网关组在代理前面');
  await palette('解封');
  await select('设置：网关：谁能连进来');
  await enter();
  await until(`${activeCat} === 'network'`, '跳到「连接与网络」');
  await until(`document.activeElement?.closest?.('.gw-group') && !document.querySelector('.gw-group').hidden`, '焦点进入网关组');
  ok(await ev(`(() => { const g = document.querySelector('#settings-panel-network .gw-group'), p = document.querySelector('#settings-panel-network .net-h'); return !!(g.compareDocumentPosition(p) & Node.DOCUMENT_POSITION_FOLLOWING); })()`), '网关组排在「出网代理」之前');
  ok(await ev(`document.querySelector('#settings-panel-network .gw-group h3').textContent === '网关：谁能连进来'`), '网关组标题说清楚是谁能连进来');
  await shot('settings-gateway');
  await closeSettings();

  console.log('3. 现在不能用的命令：变暗，回车不关面板，显示一行原因');
  await palette('停止广播');
  await select('停止广播');
  ok((await rows()).find((r) => r.sel).off, '「停止广播输入」标为不可用');
  await until(`document.querySelector('.palette .p-why:not([hidden])')?.textContent === '现在没有在广播输入'`, '选中即显示原因');
  await enter();
  await sleep(150);
  ok(await ev(`!!document.querySelector('.palette') && !document.querySelector('.dialog')`), '回车后面板还在，没有弹窗');
  ok(await ev(`document.querySelector('.palette .p-why').textContent === '现在没有在广播输入'`), '原因还在');
  await palette('退役');
  await select('退役任务');
  await until(`document.querySelector('.palette .p-why:not([hidden])')?.textContent === '先在侧栏选中一个任务'`, '仓库上下文里「退役任务…」说明要先选任务');
  await palette('完成时通知');
  await select('设置：完成时通知');
  await until(`document.querySelector('.palette .p-why:not([hidden])')?.textContent === 'Agent 通知由 Mac 版 Argo 发出'`, '浏览器里通知开关说明要 Mac 版');
  await shot('palette-why');
  await enter();
  await sleep(150);
  ok(await ev(`!!document.querySelector('.palette') && document.getElementById('settings').hidden`), '不可用的设置项不打开设置页');
  await palette('');
  ok(!(await rows()).some((r) => r.text.includes('设置') && r.text.includes('终端字号')), '空的「>」只列命令，不列设置项');
  await escape();
  await until(`!document.querySelector('.palette')`, '面板关闭');

  console.log('4. 「>leader」：新建团队 Leader… 打开 ＋ 菜单并勾好 Leader');
  await palette('leader');
  await select('新建团队 Leader');
  ok(await ev(`!!document.querySelector('.palette li[aria-selected="true"] .new-dot')`), '新命令旁有「新」');
  await shot('palette-new');
  await enter();
  await until(`[...document.querySelectorAll('.menu [role^=menuitem]')].find((e) => e.textContent.includes('团队 Leader'))?.getAttribute('aria-checked') === 'true'`, '＋ 菜单里「团队 Leader」已勾选');
  await shot('leader-menu');
  await escape();
  await palette('leader');
  ok(!(await ev(`!!document.querySelector('.palette li[role=option] .new-dot')`)), '用过一次以后「新」消失');
  await escape();
  await until(`!document.querySelector('.palette')`, '面板关闭');

  console.log('5. 设置分区与两个续跑开关的生效范围（都由开发机执行）');
  ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
  await until(settingsOpen, '设置页打开');
  const cats = await ev(`[...document.querySelectorAll('.settings-tab')].filter((t) => !t.hidden).map((t) => t.querySelector('span').textContent.trim())`);
  ok(JSON.stringify(cats.slice(0, 7)) === JSON.stringify(['外观', '通知', '键盘快捷键', '终端与显示', '常用命令', '工作区与 Git', '浏览器与手机']), `分区顺序：${cats.join(' / ')}`);
  ok(cats.includes('通知') && cats.includes('浏览器与手机') && cats.includes('连接与网络') && !cats.includes('自动化与团队') && !cats.includes('VS Code') && !cats.includes('上游错误自愈'), '旧的杂物分区不在了');
  ok(await ev(`!!document.querySelector('.settings-tab[data-cat="resume"] .new-dot') && !document.querySelector('.settings-tab[data-cat="network"] .new-dot')`), '没打开过的新分区有「新」，打开过的（第 2 步）没有');
  await ev(`document.querySelector('.settings-tab[data-cat="resume"]').click()`);
  ok(!(await ev(`!!document.querySelector('.settings-tab[data-cat="resume"] .new-dot')`)), '打开分区后「新」消失');
  const scope = await ev(`Object.fromEntries(['autoResume', 'continuePlan'].map((k) => [k, document.querySelector('#settings-panel-resume [data-key="' + k + '"]').closest('.set-row').querySelector('.set-scope')?.textContent]))`);
  // Both are loomd's since FT154-01 (errors in /api/agents/continue/settings).
  ok(scope.autoResume === '由会话所在主机执行，关闭窗口后仍生效' && scope.continuePlan === scope.autoResume, `两个续跑开关的生效范围：${JSON.stringify(scope)}`);
  ok(await ev(`!!document.querySelector('#settings-panel-resume [data-key="healRules"]')`), '自愈规则在同一分区');
  await shot('settings-resume');
  await ev(`document.querySelector('.settings-tab[data-cat="agent"]').click()`);
  await until(`!!document.querySelector('#settings-panel-agent #team-roles-h') && !!document.querySelector('#settings-panel-agent #team-cli-h')`, 'Agent 分区收纳团队角色与 Agent CLI');
  await ev(`document.querySelector('.settings-tab[data-cat="automation"]').click()`);
  ok(await ev(`!!document.querySelector('#settings-panel-automation [data-key="checkpointAuto"]')`), '自动创建检查点在「自动化」');
  await closeSettings();

  ok(JSON.parse(await ev(`localStorage.getItem('loom.seen')`)).used['set:resume'] > 0, '「用过」记在 loom.seen');

  console.log('6. 更新说明里的 [cmd:id] 给命令加「新」');
  ok(await ev(`window.loom.whatsNew('看看今天的用量 [cmd:usageStats]\\n[cmd:noSuchCommand] 已删除的命令')`) === 1, 'whatsNew 只标记页面注册过的命令');
  await palette('用量统计');
  await select('用量统计');
  ok(await ev(`!!document.querySelector('.palette li[aria-selected="true"] .new-dot')`), '「用量统计…」有「新」');
  await escape();
  await until(`!document.querySelector('.palette')`, '面板关闭');

  console.log('7. ⌘K 按名字找 Agent 和终端');
  const CTX = 'root:' + roots.api;
  const agentTerm = await apiPost('/api/agents', { ws: ws.id, cwd: roots.api, profile: 'claude', context: CTX });
  const agent = { run: agentTerm.agent.run };
  const shell = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.web, context: 'root:' + roots.web, cols: 80, rows: 24, title: '账单回归测试' });
  // Terminals opened by another client: a resync shows them in this page
  // (tabs, and the sidebar's all-workspace list the switcher reads).
  await ev(`__loom.bus.emit('manual-reconnect'); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready' && __loom.app.terms.has(${JSON.stringify(shell.id)})`, '页面读到新终端');
  await ev(`__loom.bus.emit('terminals-changed'); 0`);
  await apiPost(`/__mock/agents/${agent.run}/state`, { state: 'waiting' });
  await until(`__loom.app.agents.get(${JSON.stringify(agent.run)})?.state === 'waiting'`, 'Agent 等你回答');
  const title = await ev(`__loom.app.agents.get(${JSON.stringify(agent.run)}).title || 'claude'`);
  ok(await ev(`window.loom.command('switchContext')`), '打开 ⌘K');
  await until(`!!document.querySelector('.palette input')`, '切换器');
  const typeQ = (q) => ev(`(() => { const i = document.querySelector('.palette input'); i.value = ${JSON.stringify(q)}; i.dispatchEvent(new Event('input')); })()`);
  await typeQ(title);
  await until(`[...document.querySelectorAll('.palette li.p-group')].some((g) => g.textContent === 'alpha · Agent 与终端')`, '按工作区分组', 25000);
  const agentRow = `[...document.querySelectorAll('.palette li[role=option]')].find((li) => li.getAttribute('aria-label').includes('Agent，') && li.textContent.includes(${JSON.stringify(title)}))`;
  await until(agentRow, 'Agent 行');
  ok(await ev(`${agentRow}.getAttribute('aria-label').includes('等你') || ${agentRow}.getAttribute('aria-label').includes('需要你')`), 'Agent 行带状态');
  await shot('switcher-agent-rows');
  await until(`__loom.sidebar.agentTerminals().some((t) => t.id === ${JSON.stringify(shell.id)})`, '侧栏的全部终端列表里有新终端');
  await typeQ('账单回归');
  const shellRow = `[...document.querySelectorAll('.palette li[role=option]')].find((li) => li.textContent.includes('账单回归测试'))`;
  await until(shellRow, '普通终端按标题找到');
  await ev(`(() => { const r = ${shellRow}; r.dispatchEvent(new MouseEvent('mousemove', { bubbles: true })); })()`);
  await enter();
  await until(`!document.querySelector('.palette') && !!document.activeElement?.closest('.pane[data-term="${shell.id}"]')`, '回车后焦点在那个终端里');
  await shot('switcher-focused');

  console.log('8. 中文输入法与命令面板');
  await palette('');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = '》拆分'; i.dispatchEvent(new InputEvent('input')); })()`);
  await until(`document.querySelector('.palette input').value === '>拆分' && [...document.querySelectorAll('.palette li[role=option]')].some((li) => li.textContent.includes('向右拆分终端'))`, '「》」切到命令模式并就地换成「>」');
  for (const [q, title] of [['split', '向右拆分终端'], ['xjzd', '新建终端'], ['chongxin', '重新打开关闭的终端']]) {
    await palette(q);
    ok((await rows()).some((r) => r.text.includes(title)), `「>${q}」找到「${title}」`);
  }
  const listText = `document.querySelector('.palette ul').textContent`;
  const before = await ev(listText);
  await ev(`(() => { const i = document.querySelector('.palette input'); i.dispatchEvent(new CompositionEvent('compositionstart')); i.value = '>zhongd'; i.dispatchEvent(new InputEvent('input', { isComposing: true })); })()`);
  await sleep(100);
  ok(await ev(listText) === before, '组字中不刷新列表');
  await ev(`(() => { const i = document.querySelector('.palette input'); i.value = '>终端'; i.dispatchEvent(new CompositionEvent('compositionend', { data: '终端' })); })()`);
  await until(`${listText} !== ${JSON.stringify(before)}`, '组字结束后搜一次');
  list = await rows();
  const firstOff = list.findIndex((r) => r.off);
  ok(firstOff > 0 && list.slice(firstOff).every((r) => r.off), `用不了的命令排在能用的后面（第 ${firstOff + 1} 行起）`);
  ok(await ev(`(() => { const li = [...document.querySelectorAll('.palette li[aria-disabled="true"]')][0]; const why = li.getAttribute('aria-label').split('现在不可用：')[1]; return !!why && li.querySelector('.dir').textContent === why; })()`), '灰显的行右侧写原因');
  await escape();
  await until(`!document.querySelector('.palette')`, '面板关闭');
  const here = await ev(`__loom.app.ui.ctx`);
  ok(await ev(`window.loom.command('switchContext')`), '打开 ⌘K');
  await until(`!!document.querySelector('.palette li[aria-selected="true"]')`, '有默认选中');
  ok(!(await ev(`document.querySelector('.palette li[aria-selected="true"]').textContent.includes('当前')`)), '不输字时默认选中的不是当前上下文');
  await enter();
  await until(`__loom.app.ui.ctx && __loom.app.ui.ctx !== ${JSON.stringify(here)}`, '⌘K ↵ 回到另一个上下文');

  console.log('9. 侧栏点工作区、对话框选目录后焦点进终端；回到上一个上下文');
  const clickAt = async (expr) => {
    const p = await ev(`(() => { const e = ${expr}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + Math.min(40, b.width / 2), y: b.top + b.height / 2 }; })()`);
    ok(!!p, '找到要点的元素');
    for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: p.x, y: p.y, button: 'left', clickCount: 1 });
  };
  const inTerm = (id) => `!!document.activeElement?.classList.contains('xterm-helper-textarea') && !!document.activeElement.closest(${JSON.stringify(id ? `.pane[data-term="${id}"]` : '.pane')})`;
  const beta = await createProjectFixture(apiPost, 'beta', [roots.tools], { focus: [roots.tools] });
  const betaTerm = await apiPost('/api/terminals', { ws: beta.id, cwd: roots.tools, context: 'root:' + roots.tools, cols: 80, rows: 24 });
  const webTerm = await apiPost('/api/terminals', { ws: ws.id, cwd: roots.web, context: 'root:' + roots.web, cols: 80, rows: 24 });
  await ev(`import('/js/state.js').then((m) => m.refreshProjectViews())`);
  await ev(`__loom.bus.emit('manual-reconnect'); 0`);
  await until(`__loom.term.workspaceStatus() === 'ready' && __loom.app.terms.has(${JSON.stringify(webTerm.id)})`, '页面读到新终端');
  const wsRow = (name) => `[...document.querySelectorAll('#sidebar .ws-row')].find((r) => r.textContent.includes(${JSON.stringify(name)}))`;
  await until(wsRow('beta'), '侧栏有 beta');
  await clickAt(wsRow('beta'));
  await until(`__loom.app.wsId === ${JSON.stringify(beta.id)} && ${inTerm(betaTerm.id)}`, '鼠标点工作区后焦点进它的终端');
  ok(await ev(`document.getElementById('sb-live')?.textContent.includes('已切换到')`), '读屏播报「已切换到…」');
  await ev(`${wsRow('alpha')}.focus()`);
  await enter();
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '侧栏回车切到 alpha');
  await sleep(400);
  ok(await ev(`!!document.activeElement?.closest('#sidebar')`), '侧栏里用键盘选不抢焦点');
  const chooseDirectory = async () => {
    await clickAt(`document.querySelector('#sidebar .sb-more')`);
    await clickAt(`[...document.querySelectorAll('.menu [role=menuitem]')].find(e => e.textContent.includes('选择工作目录'))`);
  };
  await chooseDirectory();
  await until(`!!document.querySelector('.dialog .directory-option')`, '工作目录对话框');
  const webOpt = `[...document.querySelectorAll('.dialog .directory-option')].find((o) => o.textContent.includes('svc-web') || o.title?.includes(${JSON.stringify(roots.web)}))`;
  // Every element that got the keyboard between the pick and the terminal.
  await ev(`(() => { window.__focusLog = []; document.addEventListener('focusin', (e) => window.__focusLog.push(e.target.getAttribute('aria-label') || e.target.className || e.target.tagName)); })()`);
  await clickAt(webOpt);
  await until(`!document.querySelector('.dialog') && __loom.app.ui.ctx === ${JSON.stringify('root:' + roots.web)} && ${inTerm()} && __loom.term.paneOf(document.activeElement.closest('.pane').dataset.term)?.ctx === ${JSON.stringify('root:' + roots.web)}`, '对话框选中目录后焦点进它的终端，不回到按钮');
  ok(true, '对话框选目录后焦点在终端');
  ok(!(await ev(`window.__focusLog.includes('更多工具')`)), `关掉对话框时焦点没有回到「更多工具」按钮（${await ev('window.__focusLog.join(" → ")')}）`);
  // The dialog's other entry: a workspace that follows no repository yet
  // offers the project's ones; 「关注并打开」 (focusProjectRoot) lands the same way.
  const gamma = await createProjectFixture(apiPost, 'gamma', [roots.api, roots.tools], { focus: [] });
  const gammaTerm = await apiPost('/api/terminals', { ws: gamma.id, cwd: roots.tools, context: 'root:' + roots.tools, cols: 80, rows: 24 });
  await ev(`import('/js/state.js').then((m) => m.refreshProjectViews())`);
  await until(wsRow('gamma'), '侧栏有 gamma');
  await ev(`__loom.switchWorkspace(${JSON.stringify(gamma.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(gamma.id)} && __loom.term.workspaceStatus() === 'ready'`, '切到 gamma');
  await chooseDirectory();
  const toolsOpt = `document.querySelector(${JSON.stringify(`.dialog .directory-option[data-root="${roots.tools}"]`)})`;
  await until(toolsOpt, '没有关注仓库的工作区，对话框列出项目的 tools');
  await ev(`window.__focusLog = []; 0`);
  await clickAt(toolsOpt);
  await until(`!document.querySelector('.dialog') && __loom.app.ui.ctx === ${JSON.stringify('root:' + roots.tools)} && ${inTerm(gammaTerm.id)}`, '「关注并打开」后焦点进它的终端');
  ok(!(await ev(`window.__focusLog.includes('更多工具')`)), `「关注并打开」关对话框时焦点没有回到按钮（${await ev('window.__focusLog.join(" → ")')}）`);
  await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}); 0`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '回到 alpha');
  // A click on the workspace the user is already in also lands in its terminal.
  await ev(`${wsRow('alpha')}.focus()`);
  await clickAt(wsRow('alpha'));
  await until(inTerm(), '点当前工作区的行，焦点也进终端');
  ok(true, '点当前工作区的行，焦点进终端');
  // The previous place is in another workspace: it goes there.
  await ev(`__loom.switchWorkspace(${JSON.stringify(beta.id)}, ${JSON.stringify('root:' + roots.tools)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(beta.id)}`, '切到 beta');
  ok(await ev(`window.loom.command('previousContext')`), '跨工作区回到上一个上下文');
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && __loom.app.ui.ctx === ${JSON.stringify('root:' + roots.web)} && ${inTerm()}`, '回到 alpha 的 svc-web，焦点在终端');
  const where = `JSON.stringify([__loom.app.wsId, __loom.app.ui.ctx])`;
  const a = await ev(where);
  ok(await ev(`window.loom.command('previousContext')`), '回到上一个上下文');
  await until(`${where} !== ${JSON.stringify(a)} && ${inTerm()}`, '到了上一个上下文，焦点在终端');
  ok(await ev(`window.loom.command('previousContext')`), '再按一次');
  await until(`${where} === ${JSON.stringify(a)}`, '再按一次回到原处');
  ok(true, '连按两次在两个上下文之间来回');

  console.log('10. 「>」默认分组：最近用过 → 常用 → 按分类');
  await ev(`localStorage.removeItem('loom.cmdRecent')`);
  const groups = `[...document.querySelectorAll('.palette li.p-group')].map((g) => g.textContent)`;
  const count = (list, t) => list.filter((r) => r.text.includes(t)).length;
  await palette('');
  ok((await ev(groups))[0] === '常用' && (await rows())[0].text.includes('新建 Agent'), '没用过命令时首组是「常用」，第一行是新建 Agent');
  await select('显示/隐藏侧栏');
  await enter();
  await until(`!document.querySelector('.palette') && __loom.app.ui.sidebarHidden`, '运行后面板关闭、侧栏收起');
  ok(await ev(`window.loom.command('toggleSidebar')`), '菜单入口再切回侧栏');
  await palette('');
  const g = await ev(groups);
  list = await rows();
  ok(g[0] === '最近用过' && g[1] === '常用' && list[0].text.includes('显示/隐藏侧栏'), `刚用过的命令排在「最近用过」第一行（${g.slice(0, 3).join(' / ')}）`);
  ok(g.filter((x) => x === '最近用过').length === 1 && list.findIndex((r) => r.text.includes('新建 Agent')) === 1, '只记面板里运行的那一次：最近用过只有一行');
  ok(count(list, '显示/隐藏侧栏') === 1, '同一个命令只列一次');
  await shot('palette-groups');
  await escape();

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
  await shot('failure').catch(() => {});
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed ? 'E2E（palette-ia）失败' : 'E2E（palette-ia）通过');
  process.exit(failed ? 1 : 0);
}
