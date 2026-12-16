#!/usr/bin/env node
// The main page's restore bar against web/dev/mock.mjs (private HOME,
// headless Chromium). The mock's /api/restore and /api/restore/ended follow
// internal/restore: unknown ids fail a whole reopen (a dismissal skips them,
// BG263-02; runs no longer offered come back as gone, FT149-03), a dismissed
// Agent leaves both offers.
//   FT166-01 「选择…」: every offered terminal, all checked; 「只选 Agent」;
//     「恢复所选」/「忽略所选」 send only those ids, the rest stay and the bar
//     counts them; an entry gone while the list is open fails visibly.
//   FT166-02 no restore list but Agents a ptyd restart ended: the same bar
//     with 「全部续接」/「忽略」; with both, one bar and 「恢复」 does both.
//   BG231-01 「忽略」 sends what the bar showed: an Agent that ended after the
//     bar was drawn stays offered.
//   BG263-02 one of those handled in another window before the click does
//     not fail the rest; a failed dismissal still rereads the offers.
//   FT63-01 a restore into the current, drawn workspace keeps its panes, tab
//     strip and keyboard focus, and draws the restored terminal's saved tab.
//   FT149-03 「全部续接」 first lists each Agent's re-cache cost, all checked;
//     only the checked runs are sent, one gone since the confirm is reported
//     and does not stop the rest, 取消 resumes nothing.
//   FT167-01 the palette finds 恢复/续接/自愈, and 「恢复上次的终端/Agent…」
//     opens the list, continues, or says there is nothing.
//   FT63-04 another workspace's offers show as 「待恢复 N」 on its sidebar
//     row (read at start and after terminal-ended; a failed read is retried
//     then); clicking the row switches there; a dismissal leaves no count.
//
//   node web/dev/e2e-restore-bar.mjs [--shots DIR]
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
const SHOTS = argv.includes('--shots') ? argv[argv.indexOf('--shots') + 1] : '';
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-restore-bar-home-'));
const roots = seed(home);

const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
const apiGet = async (p) => (await fetch(BASE + p, { headers: AUTH })).json();
const apiPost = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: JSON.stringify(body || {}) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console.' + p.type + ': ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = typeof js === 'function' ? await js() : await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(60);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
let step = 0;
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
const bar = `document.querySelector('.restore-bar')`;
const label = `${bar}?.querySelector('.nm')?.textContent`;
const button = (text) => `[...${bar}.querySelectorAll('button')].find((b) => b.textContent.trim() === ${JSON.stringify(text)})`;
const boxes = `[...${bar}.querySelectorAll('.restore-pick input[type=checkbox]')]`;
const toastHas = (text) => `[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes(${JSON.stringify(text)}))`;
const clearToasts = () => ev(`document.querySelectorAll('.toast').forEach((t) => t.remove())`);
const refresh = () => ev(`(async () => { await (await import('/js/restore.js')).refresh(); return true; })()`);

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'restore', [roots.web], { focus: [roots.web] });
  const cwd = roots.web;
  const entry = (id, kind, extra = {}) => ({ id, ws: ws.id, kind, cwd, context: 'root:' + cwd, created: new Date().toISOString(), ...extra });
  const offer = (terminals, ended = [], knobs = {}) => apiPost('/__mock/restore', { terminals, ended, ...knobs });
  const endedRun = (run, title, cost = {}) => ({ run, ws: ws.id, title, profile: 'claude', engine: 'claude', session: 's-' + run, reason: 'ptyd_restart', ended: new Date().toISOString(), ...cost });
  // FT149-03: the confirm before every 「全部续接」.
  const resumeDialog = `[...document.querySelectorAll('.dialog')].find((d) => d.querySelector('h2')?.textContent === '全部续接')`;
  const resumeRows = `[...(${resumeDialog})?.querySelectorAll('.resume-cost-row') || []].map((r) => r.textContent)`;
  const confirmResume = async (what) => {
    await until(`!!${resumeDialog}`, what + '：先出续接确认框');
    await ev(`[...(${resumeDialog}).querySelectorAll('footer .btn')].find((b) => b.textContent === '续接所选').click()`);
    await until(`!${resumeDialog}`, what + '：确认后关闭');
  };
  await offer([
    entry('a1', 'agent', { title: 'lead', profile: 'claude', run: 'run-a1', session: 'sid-1' }),
    entry('a2', 'agent', { title: 'worker-a', profile: 'codex', run: 'run-a2' }),
    entry('a3', 'agent', { title: 'old', profile: 'claude', run: 'run-a3', session: 'sid-3', running: true }),
    entry('s1', 'shell', { title: 'zsh' }), entry('s2', 'shell', { cwd: path.join(cwd, 'sub') }), entry('s3', 'shell'),
  ]);
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)}`, '页面就绪', 30000);

  console.log('FT166-01 选择…');
  await until(`${label} === '上次有 6 个终端/Agent'`, '恢复条出现');
  ok(await ev(`${bar}.dataset.mode`) === 'restore', '只有恢复清单：restore 模式');
  await ev(`${button('选择…')}.click()`);
  await until(`${boxes}.length === 6`, '展开 6 项');
  ok(await ev(`${boxes}.every((b) => b.checked)`), '默认全选');
  ok(await ev(`${button('选择…')}.getAttribute('aria-expanded')`) === 'true', '「选择…」标为展开');
  const rowText = await ev(`[...${bar}.querySelectorAll('.restore-pick-row')].map((r) => r.textContent)`);
  ok(rowText[0].includes('Agent') && rowText[0].includes('lead') && rowText[0].includes('claude · 续接原会话'), `Agent 行写名字、类型、CLI、是否续接：${rowText[0]}`);
  ok(rowText[2].includes('仍在运行，不会重开') && rowText[4].includes('终端') && rowText[4].includes('sub'), '仍在运行的 Agent 和终端的目录末段');
  await shot('picker');
  await ev(`${button('只选 Agent')}.click()`);
  ok(JSON.stringify(await ev(`${boxes}.filter((b) => b.checked).map((b) => b.value)`)) === JSON.stringify(['a1', 'a2']), '「只选 Agent」：不含仍在运行的那个');
  await ev(`${button('恢复所选')}.click()`);
  await until(toastHas('已恢复 2 个'), '提示「已恢复 2 个」');
  await until(`${label} === '上次有 4 个终端/Agent'`, '恢复条剩 4 项');
  ok(JSON.stringify((await apiGet('/__mock/restore')).terminals.map((e) => e.id)) === JSON.stringify(['a3', 's1', 's2', 's3']), '没选的留在列表里');

  await ev(`${button('选择…')}.click()`);
  await until(`${boxes}.length === 4`, '再展开');
  await ev(`(() => { for (const b of ${boxes}) b.checked = b.value === 's1'; })()`);
  await ev(`${button('忽略所选')}.click()`);
  await until(`${label} === '上次有 3 个终端/Agent'`, '忽略 1 项后剩 3 项');
  ok(!(await apiGet('/__mock/restore')).terminals.some((e) => e.id === 's1'), '只忽略了所选的那一项');

  console.log('展开着列表时有一项被别处恢复了');
  await clearToasts();
  await ev(`${button('选择…')}.click()`);
  await until(`${boxes}.length === 3`, '再展开');
  await offer((await apiGet('/__mock/restore')).terminals.filter((e) => e.id !== 's2'));
  await ev(`${button('恢复所选')}.click()`);
  await until(toastHas('恢复失败：待恢复列表里没有这些终端'), '提示列表已经变了');
  ok(await ev(`!!${bar} && ${button('恢复所选')} && !${button('恢复所选')}.disabled`), '失败后恢复条和按钮都还在，可以再操作');
  await refresh();
  await until(`${label} === '上次有 2 个终端/Agent'`, '重读后显示当前的 2 项');

  console.log('BG263-02 「忽略所选」确认后、提交前另一窗口处理掉一项');
  await clearToasts();
  // A reread keeps the open list (A3 morph): the gone row leaves, the ticks stay.
  await until(`${boxes}.length === 2 && ${boxes}.every((b) => b.checked)`, '重读后列表仍展开，剩 2 项，勾选不变');
  await offer((await apiGet('/__mock/restore')).terminals.filter((e) => e.id !== 's3'));
  await ev(`${button('忽略所选')}.click()`);
  await until(`!${bar}`, '仍在的那项被忽略，横幅消失');
  ok(!(await ev(toastHas('忽略失败'))) && (await apiGet('/__mock/restore')).terminals.length === 0, '已不在的那项不让整次失败');

  console.log('FT166-02 没有恢复清单，只有被 ptyd 重启结束的 Agent');
  await clearToasts();
  await offer([], [endedRun('r1', 'lead'), endedRun('r2', 'worker-b')]);
  await refresh();
  await until(`${label} === '2 个 Agent 因 ptyd 重启结束'`, '同一条横幅写明原因和数量');
  ok(await ev(`${bar}.dataset.mode`) === 'ended' && !(await ev(`!!${button('选择…')}`)), '续接模式：没有「选择…」');
  ok(await ev(`${bar}.querySelector('.det').textContent`) === 'lead、worker-b', '列出将续接的 Agent');
  await shot('ended');
  await offer([], [endedRun('r1', 'lead', { context: 480_000, recache: { at: new Date().toISOString(), tokens: 480_000, expired: true, usd: 1.8 } }), endedRun('r2', 'worker-b')]);
  await ev(`${button('全部续接')}.click()`);
  await until(`${resumeRows}.length === 2`, '「全部续接」先列出每个 Agent');
  ok(JSON.stringify(await ev(resumeRows)) === JSON.stringify(['lead约 48万 token（约 $1.80）', 'worker-b大小未知']), '每行写明重新缓存的大致代价，拿不到写「大小未知」');
  ok(await ev(`[...(${resumeDialog}).querySelectorAll('input[type=checkbox]')].every((b) => b.checked)`), '默认全选');
  ok(await ev(`(${resumeDialog}).querySelector('.resume-cost-total').textContent`) === '合计约 48万 token，1 个大小未知', '合计只算已知的，另写未知个数');
  await shot('resume-cost');
  await confirmResume('全部续接');
  await until(toastHas('已恢复 2 个'), '「全部续接」提示已恢复');
  ok(JSON.stringify((await apiGet('/__mock/restore')).lastEnded.runs) === JSON.stringify(['r1', 'r2']), '请求带上勾选的 run');
  await until(`!${bar}`, '续接后横幅消失');
  ok((await apiGet(`/api/restore/ended?ws=${ws.id}`)).count === 0, '可续接列表清空');

  await offer([], [endedRun('r3', 'reviewer')]);
  await refresh();
  await until(`${label} === '1 个 Agent 因 ptyd 重启结束'`, '再有一个可续接');
  await offer([], [endedRun('r3', 'reviewer'), endedRun('r6', 'late')]); // ends after the bar was drawn
  await ev(`${button('忽略')}.click()`);
  await until(`${label} === '1 个 Agent 因 ptyd 重启结束' && ${bar}.querySelector('.det').textContent === 'late'`, '忽略后横幅只剩后来结束的那个');
  ok(JSON.stringify((await apiGet('/__mock/restore')).ended.map((x) => x.run)) === JSON.stringify(['r6']), '忽略只带显示过的 run：后来结束的不被忽略');
  await ev(`${button('忽略')}.click()`);
  await until(`!${bar}`, '再忽略后横幅消失');

  console.log('BG263-02 忽略失败也重读；再点时其中一个已在别处续接');
  await offer([], [endedRun('r7', 'a')]);
  await refresh();
  await until(`${label} === '1 个 Agent 因 ptyd 重启结束'`, '一个可续接');
  await offer([], [endedRun('r7', 'a'), endedRun('r8', 'b')], { failDismiss: 1 });
  await ev(`${button('忽略')}.click()`);
  await until(toastHas('忽略失败：记录忽略失败：mock'), '失败有提示');
  await until(`${label} === '2 个 Agent 因 ptyd 重启结束'`, '失败后也重读，横幅显示当前的 2 个');
  await clearToasts();
  await offer([], [endedRun('r7', 'a')]);
  await ev(`${button('忽略')}.click()`);
  await until(`!${bar}`, '再点：仍在的被忽略，横幅消失');
  ok(!(await ev(toastHas('忽略失败'))) && (await apiGet('/__mock/restore')).ended.length === 0, '已续接的那个不让整次失败，没有残留');

  console.log('FT149-03 取消勾选、确认后其中一个已在别处续接、取消');
  await clearToasts();
  await offer([], [endedRun('r10', 'a', { context: 300_000 }), endedRun('r11', 'b', { context: 900_000 }), endedRun('r12', 'c', { context: 250_000 })]);
  await refresh();
  await until(`${label} === '3 个 Agent 因 ptyd 重启结束'`, '三个可续接');
  await ev(`${button('全部续接')}.click()`);
  await until(`${resumeRows}.length === 3`, '列出三个');
  await ev(`[...(${resumeDialog}).querySelectorAll('input[type=checkbox]')][1].click()`);
  ok(await ev(`(${resumeDialog}).querySelector('.resume-cost-total').textContent`) === '合计约 55万 token', '取消勾选后合计只算勾选的');
  // Between the confirm and the click: c is continued in another window.
  await offer([], [endedRun('r10', 'a'), endedRun('r11', 'b')]);
  await confirmResume('取消勾选后');
  await until(toastHas('已恢复 1 个，1 个已不在可续接列表'), '已不在的那个写明，其余照常续接');
  const left = await apiGet('/__mock/restore');
  ok(JSON.stringify(left.lastEnded.runs) === JSON.stringify(['r10', 'r12']) && JSON.stringify(left.ended.map((x) => x.run)) === JSON.stringify(['r11']), '只发勾选的；没勾的留在可续接列表里');
  await until(`${label} === '1 个 Agent 因 ptyd 重启结束'`, '横幅剩没勾的那个');
  await apiPost('/__mock/restore', { terminals: [], ended: left.ended });
  await ev(`${button('全部续接')}.click()`);
  await until(`!!${resumeDialog}`, '再开确认框');
  await ev(`[...(${resumeDialog}).querySelectorAll('footer .btn')].find((b) => b.textContent === '取消').click()`);
  await until(`!${resumeDialog}`, '取消关闭确认框');
  await sleep(300);
  ok((await apiGet('/__mock/restore')).lastEnded === null && await ev(`${label}`) === '1 个 Agent 因 ptyd 重启结束', '取消：不续接，横幅还在');
  await ev(`${button('忽略')}.click()`);
  await until(`!${bar}`, '忽略后横幅消失');

  console.log('两类同时存在：一条横幅，「恢复」先恢复清单再续接');
  await clearToasts();
  await offer([entry('s9', 'shell')], [endedRun('r4', 'lead-2')]);
  await refresh();
  await until(`${label} === '上次有 1 个终端/Agent'`, '只显示一条');
  ok(await ev(`document.querySelectorAll('.restore-bar').length`) === 1 && (await ev(`${bar}.querySelector('.det').textContent`)).includes('另有 1 个 Agent 可续接'), '横幅写明另有可续接的 Agent');
  await ev(`${button('恢复')}.click()`);
  await confirmResume('恢复清单之后的续接');
  await until(`!${bar}`, '两类都处理完，横幅消失');
  // The bar hides when the list is reopened, before the confirmed resume lands.
  let after;
  for (const t0 = Date.now(); Date.now() - t0 < 15000; await sleep(60)) { after = await apiGet('/__mock/restore'); if (!after.ended.length) break; }
  ok(after.terminals.length === 0 && after.ended.length === 0, '恢复清单和可续接列表都处理了');

  console.log('FT167-01 命令面板');
  await ev(`import('/js/palette.js').then((m) => m.openPalette('commands'))`);
  await until(`document.querySelector('.palette input')`, '命令面板打开');
  const titles = async (q) => {
    await ev(`(() => { const i = document.querySelector('.palette input'); i.value = ${JSON.stringify('>' + q)}; i.dispatchEvent(new Event('input')); })()`);
    await sleep(200);
    return ev(`[...document.querySelectorAll('.palette [role=option]')].map((o) => o.textContent)`);
  };
  ok((await titles('恢复')).some((t) => t.includes('恢复上次的终端/Agent…')), '输「恢复」能找到「恢复上次的终端/Agent…」');
  ok((await titles('续接')).some((t) => t.includes('全部续接被 ptyd 重启打断的 Agent')), '输「续接」能找到「全部续接…」');
  ok((await titles('重启')).some((t) => t.includes('全部续接被 ptyd 重启打断的 Agent')), '输「重启」也能找到');
  ok((await titles('自愈')).some((t) => t.includes('编辑自愈规则…')), '输「自愈」能找到「编辑自愈规则…」');
  await ev(`document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))`);
  await until(`!document.querySelector('.palette')`, '关闭命令面板');
  await clearToasts();
  await ev(`window.loom.command('restoreTerminals')`);
  await until(toastHas('没有需要恢复的终端'), '什么都没有时说明');
  await ev(`window.loom.command('resumeEndedAgents')`);
  await until(toastHas('没有被 ptyd 重启打断、可以续接的 Agent'), '没有可续接时说明');
  await offer([entry('s10', 'shell'), entry('a10', 'agent', { title: 'lead-3', profile: 'claude', run: 'run-a10' })]);
  await ev(`window.loom.command('restoreTerminals')`);
  await until(`${boxes}.length === 2`, '有恢复清单：直接打开选择列表');
  ok(true, '「恢复上次的终端/Agent…」打开选择列表');
  await offer([], [endedRun('r5', 'lead-4')]);
  await clearToasts();
  await ev(`window.loom.command('restoreTerminals')`);
  await confirmResume('命令面板');
  await until(toastHas('已恢复 1 个'), '只有可续接的 Agent：确认后全部续接');
  ok((await apiGet('/__mock/restore')).ended.length === 0, '续接完成');
  await ev(`window.loom.command('editHealRules')`);
  await until(`[...document.querySelectorAll('.dialog h2')].some((e) => e.textContent.includes('自愈'))`, '打开自愈规则对话框');
  ok(true, '「编辑自愈规则…」打开规则对话框');
  // FT167 only asserts the dialog opens; cancel it so it does not leave a modal
  // over the terminal area for the in-place restore checks that follow.
  await ev(`[...document.querySelectorAll('.dialog footer .btn')].find((b) => b.textContent.trim() === '取消')?.click()`);
  await until(`!document.querySelector('.dialog')`, '关闭自愈规则对话框');

  console.log('FT63-01 恢复：当前终端区原位补上，不清空、不丢焦点');
  await clearToasts();
  const live = `[...document.querySelectorAll('.pane[data-term]')].filter((p) => __loom.app.terms.has(p.dataset.term))`;
  const ctx = 'root:' + cwd;
  const layout = `__loom.app.ui.contexts[${JSON.stringify(ctx)}]`;
  // With the saved active tab pruned the normal fallback is the first
  // surviving tab. A different selection is an edit and should be kept.
  const keepId = await ev(`${layout}.tabs[0].tree.id`);
  await ev(`__loom.term.focusTerminal(${JSON.stringify(keepId)})`);
  await until(`document.activeElement?.closest?.('.pane[data-term]')?.dataset.term === ${JSON.stringify(keepId)}`, '焦点在首个活窗格');
  const saveTab = (from) => ev(`(() => {
    const current = ${layout};
    const tab = { id: 'tab-saved-${from}', tree: { k: 'terminal', id: '${from}' }, focus: 'terminal:${from}' };
    const saved = { ...current, tabs: [...current.tabs, tab], active: tab.id };
    localStorage.setItem('loom.restore.' + __loom.app.hostId + '.' + __loom.app.wsId,
      JSON.stringify({ [${JSON.stringify(ctx)}]: saved }));
  })()`);
  await saveTab('s20');
  await offer([entry('s20', 'shell', { title: 'saved' })]);
  await refresh();
  await until(`${label} === '上次有 1 个终端/Agent'`, '恢复条出现');
  await ev(`(() => {
    window.__kept = ${live}; window.__notice = 0; window.__tabsEmptied = 0;
    window.__mo = new MutationObserver(() => {
      if (document.querySelector('.ws-notice')) window.__notice++;
      if (document.querySelector('[aria-label="终端标签"]')?.childElementCount === 0) window.__tabsEmptied++;
    });
    window.__mo.observe(document.body, { childList: true, subtree: true });
  })()`);
  await ev(`${button('恢复')}.click()`);
  await until(toastHas('已恢复 1 个'), '提示「已恢复 1 个」');
  const s20 = await until(`(() => { const t = [...__loom.app.terms.values()].find((t) => t.title === 'saved'); return t && t.id; })()`, '恢复出的终端进入列表');
  await until(`__loom.term.workspaceStatus() === 'ready' && !!document.querySelector('.term-tabview:not([hidden]) .pane[data-term=' + JSON.stringify(${JSON.stringify(s20)}) + ']')`, '恢复出的终端回到保存的标签并显示');
  ok(await ev(`${layout}.active === 'tab-saved-s20' && ${layout}.tabs.find((t) => t.id === 'tab-saved-s20')?.tree.id === ${JSON.stringify(s20)}`), '原标签 ID 和新终端对应');
  ok(await ev(`window.__kept.every((p) => p.isConnected && p === document.querySelector('.pane[data-term=' + JSON.stringify(p.dataset.term) + ']'))`), '原有窗格还是原来的元素');
  ok(await ev(`window.__notice === 0 && window.__tabsEmptied === 0`), `终端区没出现加载提示、标签栏没清空（提示 ${await ev('window.__notice')} 次，清空 ${await ev('window.__tabsEmptied')} 次）`);
  ok(await ev(`!!document.activeElement?.closest?.('.pane[data-term]') && !document.activeElement.closest('[hidden]')`), `键盘焦点在可见的终端里（${await ev(`document.activeElement?.closest?.('.pane[data-term]')?.dataset.term || document.activeElement?.tagName`)}）`);
  await ev(`window.__mo.disconnect(); 0`);

  console.log('恢复请求未返回时切换终端，完成后保留新的选择');
  await clearToasts();
  await saveTab('s21');
  await offer([entry('s21', 'shell', { title: 'late' })]);
  await refresh();
  await until(`${label} === '上次有 1 个终端/Agent'`, '再次显示恢复条');
  let held;
  const unsubscribe = page.on('Fetch.requestPaused', ({ requestId }) => { held = requestId; });
  await page.send('Fetch.enable', { patterns: [{ urlPattern: BASE + '/api/restore', requestStage: 'Request' }] });
  await ev(`${button('恢复')}.click()`);
  await until(() => held, '拦下恢复请求');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(keepId)})`);
  const atFirst = `document.activeElement?.closest?.('.pane[data-term]')?.dataset.term === ${JSON.stringify(keepId)}`;
  await until(atFirst, '等待时主动选中原终端');
  await page.send('Fetch.continueRequest', { requestId: held });
  unsubscribe();
  await page.send('Fetch.disable');
  await until(toastHas('已恢复 1 个'), '第二次恢复成功');
  const s21 = await until(`[...__loom.app.terms.values()].find((t) => t.title === 'late')?.id`, '另一个恢复出的终端进入列表');
  ok(await ev(`${layout}.tabs.find((t) => t.id === 'tab-saved-s21')?.tree.id === ${JSON.stringify(s21)}`), '后台恢复到保存的标签');
  ok(await ev(`__loom.term.currentTerminalId() === ${JSON.stringify(keepId)} && ${atFirst}`), '迟到的恢复保留用户选定的终端及键盘焦点');
  await ev(`__loom.term.focusTerminal(${JSON.stringify(s21)})`);
  await until(`document.activeElement?.closest?.('.pane[data-term]')?.dataset.term === ${JSON.stringify(s21)}`, '后台恢复的终端可以切入并接受输入');

  console.log('FT63-04 别的工作区「待恢复 N」');
  const ws2 = await createProjectFixture(apiPost, 'restore-2', [roots.api], { focus: [roots.api] });
  const rowOf = (id) => `document.querySelector('.ws-row[data-ws=${JSON.stringify(id)}]')`;
  const pill = (id) => `${rowOf(id)}?.querySelector('.restore-pending')?.textContent || ''`;
  const other = (id) => ({ ...entry(id, 'shell'), ws: ws2.id, cwd: roots.api });
  // The first read without ws fails: the page carries on and the next
  // terminal-ended reads again.
  await offer([entry('s20', 'shell'), other('o1'), other('o2')]);
  await apiPost('/__mock/restore', { ...(await apiGet('/__mock/restore')), failAll: 1 });
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1' && __loom.app.wsId === ${JSON.stringify(ws.id)} && ${rowOf(ws2.id)}`, '重新加载');
  await until(`${label} === '上次有 1 个终端/Agent'`, '当前工作区照常显示恢复条');
  await until(`(async () => (await (await fetch('/__mock/restore', { headers: { Authorization: 'Bearer ' + ${JSON.stringify(info.token)} } })).json()).failAll === 0)()`, '启动时读过一次全部工作区');
  ok(await ev(pill(ws2.id)) === '', '读取失败：不显示计数');
  await ev(`import('/js/util.js').then((m) => m.bus.emit('terminal-ended', {}))`);
  await until(`${pill(ws2.id)} === '待恢复 2'`, 'terminal-ended 后重读：另一工作区显示「待恢复 2」');
  ok(await ev(pill(ws.id)) === '', '当前工作区行不显示（有恢复条）');
  ok((await ev(`${rowOf(ws2.id)}.getAttribute('aria-label')`)).includes('待恢复 2'), '读屏标签带「待恢复 2」');
  await shot('pending-pill');
  await ev(`${rowOf(ws2.id)}.click()`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws2.id)} && ${label} === '上次有 2 个终端/Agent'`, '点击切过去，恢复条显示那 2 项');
  await until(`${pill(ws.id)} === '待恢复 1' && ${pill(ws2.id)} === ''`, '原工作区变成「待恢复 1」，当前的不显示');
  await ev(`${button('忽略')}.click()`);
  await until(`!${bar}`, '忽略后横幅消失');
  await ev(`${rowOf(ws.id)}.click()`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)} && ${label} === '上次有 1 个终端/Agent'`, '切回');
  ok(await ev(pill(ws2.id)) === '', '忽略过的不再计数');

  ok(errors.length === 0, '没有页面错误' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('FAIL', e.message);
  if (errors.length) console.error(errors.join('\n'));
  await shot('failure').catch(() => {});
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch (e) { console.error('清理浏览器失败：' + e.message); }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  fs.rmSync(home, { recursive: true, force: true });
}
console.log(failed ? `E2E（restore-bar）失败（${checks.length} 项通过后）` : `E2E（restore-bar）通过（${checks.length} 项断言）`);
process.exit(failed ? 1 : 0);
