#!/usr/bin/env node
// ＋ menu cache behaviour against web/dev/mock.mjs:
//   - F11: the persisted Agent catalog is keyed by host identity, so a legacy
//     origin-scoped entry and another host's entry are never shown;
//   - F5: when the catalog read fails and nothing is cached, the menu says
//     "读取 Agent 列表失败：…" instead of staying on the loading row;
//   - the menu stays open and usable in both cases;
//   - FT43-01: ⌘⇧N opens on 「再开一个 〈last CLI〉」 even when that CLI's group
//     sorts after Claude 系, Enter starts it, and the new-task dialog's CLI
//     defaults to it too;
//   - FT21-01: a CLI row's subtitle carries its load from launch-hints (warn
//     color at the upstream threshold), the model is in the hover title, and
//     a failed hints read leaves the rows as they were;
//   - FT33-01: with another Agent in the checkout, 「在新工作树里启动」 opens the
//     new-task dialog prefilled; off, the new Agent's pane says so once and
//     「跳到它」 opens that Agent;
//   - FT8-03: 「再开一个」 and the new-worktree path obey the picked level;
//   - FT117-01: in a task the ＋ menu attaches the task brief by default
//     (off for one launch), and a quick command's Agent gets it too;
//   - FT118-04: after /clear the session view offers 「重新附上任务说明」 once;
//   - FT8-02: with no CLI, 「添加 Agent CLI…」 opens the manual-add dialog and
//     「重新检测」 asks loomd for a fresh pass (rescan=1) and lists what it finds;
//   - CLI-9: 「没找到？添加 CLI…」 under the Agent rows adds a CLI that shows in
//     the next menu;
//   - CLI-8: an Agent pane head names the model of its latest call.
//
//   node web/dev/e2e-add-menu.mjs [--keep]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const KEEP = process.argv.includes('--keep');
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-add-menu-'));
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
page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') errors.push('console.error: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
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
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}

// Close the top dialog; a dialog with edits asks 「放弃已填的内容？」 first (modal draft guard).
async function closeDialog(msg) {
  await ev(`document.querySelector('.dialog header .icon-btn')?.click()`);
  await until(`!document.querySelector('.dialog') || [...document.querySelectorAll('#overlays .dialog h2')].some((h) => h.textContent === '放弃已填的内容？')`, msg + '：关闭或询问放弃');
  await ev(`[...document.querySelectorAll('#overlays .dialog footer .btn')].find((b) => b.textContent === '放弃')?.click()`);
  await until(`!document.querySelector('.dialog')`, msg);
}

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'demo', [roots.api, roots.web]);
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '进入测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, '上下文就绪');

  // F11: only the entry for the host loomd reports is eligible.
  await ev(`import('/js/profiles-cache.js').then(m => m.forgetProfiles(__loom.activeHostID()))`);
  await ev(`(() => {
    localStorage.clear();
    localStorage.setItem('loom.agent.profiles', JSON.stringify([{ name: 'LEGACY-ORIGIN' }]));
    localStorage.setItem('loom.agent.profiles.other-host', JSON.stringify([{ name: 'OTHER-HOST' }]));
    localStorage.setItem('loom.agent.profiles.mock-devbox', JSON.stringify([{ name: 'CACHED-THIS-HOST', engine: 'claude', available: true }]));
    __loom.app.profiles = [];
    window.__realFetch = window.fetch;
    window.fetch = (u, o) => String(u).includes('/api/agents/profiles') ? Promise.reject(new Error('offline')) : window.__realFetch(u, o);
  })()`);
  await ev(`__loom.term.openAddMenu()`);
  await until(`!!document.querySelector('.menu')`, '菜单出现');
  await sleep(200); // let the failing refresh settle; the cached rows must stay
  const text = await ev(`document.querySelector('.menu').textContent`);
  ok(text.includes('CACHED-THIS-HOST'), '首帧使用本机 hostID 键下的缓存');
  ok(!text.includes('LEGACY-ORIGIN'), '不读取旧的 origin 键');
  ok(!text.includes('OTHER-HOST'), '不显示其他主机的缓存');
  await ev(`__loom.term.closeAddMenu()`);

  // F5: no cache + a failed read → a visible error, not an endless loading row.
  await ev(`import('/js/profiles-cache.js').then(m => m.forgetProfiles(__loom.activeHostID()))`);
  await ev(`(() => { localStorage.clear(); __loom.app.profiles = []; })()`);
  await ev(`__loom.term.openAddMenu()`);
  await until(`(() => { const m = document.querySelector('.menu'); return !!m && /读取 Agent 列表失败/.test(m.textContent) && m.textContent.includes('无法连接 Argo'); })()`, '失败提示出现');
  const failedText = await ev(`document.querySelector('.menu').textContent`);
  ok(!failedText.includes('正在读取 Agent 列表'), '失败后不再停留在加载行');
  ok(/读取 Agent 列表失败：无法连接 Argo/.test(failedText), `失败提示带原因（${failedText.match(/读取 Agent 列表失败：[^\\n]*/)?.[0] || ''}）`);
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`window.fetch = window.__realFetch; 0`);

  // FT43-01 cold path: with no cached catalog the first paint only has a
  // loading row, so when the catalog arrives and inserts 「再开一个」 the menu
  // moves focus to it — but never after the user moved the selection. The
  // catalog response is held, so these are real asynchronous first opens (the
  // in-memory catalog is per page session; the second case reloads to get the
  // same cold state a fresh app launch has).
  const installProfileGate = () => ev(`import('/js/profiles-cache.js').then(m => { m.forgetProfiles(__loom.activeHostID()); return (() => {
    window.__realFetch = window.__realFetch || window.fetch;
    localStorage.clear();
    __loom.app.profiles = [];
    window.__profileGate = null;
    window.fetch = (u, o) => {
      if (String(u).includes('/api/agents/profiles') && (!o || !o.method || o.method === 'GET')) {
        return window.__realFetch(u, o).then((r) => new Promise((resolve) => { window.__profileGate = () => resolve(r); }));
      }
      return window.__realFetch(u, o);
    };
  })(); })`);
  const openCold = async (opts) => {
    await installProfileGate();
    await ev(`localStorage.setItem('loom.agent.recent.' + __loom.activeHostID(), JSON.stringify(['codex', 'claude']))`);
    await ev(`__loom.term.openAddMenu(${opts === 'agentsOnly' ? 'undefined, { agentsOnly: true }' : ''})`);
  };
  const releaseProfiles = async () => {
    await until(`typeof window.__profileGate === 'function'`, 'catalog 响应已在闸门上等待');
    await ev(`window.__profileGate()`);
  };

  // 1) No user move: focus lands on the only available row while loading,
  // then jumps to the newly-arrived 「再开一个」 anchor.
  await openCold('agentsOnly');
  await until(`!!document.querySelector('.menu [aria-disabled]')?.textContent.includes('正在读取 Agent 列表')`, '冷开首帧只有加载行');
  ok(await ev(`!!document.querySelector('.menu').contains(document.activeElement)`), '加载行不可点，焦点仍在菜单内');
  await releaseProfiles();
  await until(`document.activeElement?.dataset?.itemLabel === '再开一个 Codex'`, 'catalog 到达后焦点自动纠正到「再开一个 Codex」');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`window.fetch = window.__realFetch; 0`);

  // 2) Fresh page (cold catalog memory), full menu: the user presses ↓ onto
  // another row before the catalog answers; the arriving rows must not steal
  // that selection.
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, 'reload 后页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, 'reload 后回到测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, 'reload 后上下文就绪');
  await openCold('full');
  await until(`document.activeElement?.dataset?.itemLabel === '新建终端'`, '完整菜单冷开焦点在「新建终端」');
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'ArrowDown', code: 'ArrowDown', windowsVirtualKeyCode: 40 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'ArrowDown', code: 'ArrowDown', windowsVirtualKeyCode: 40 });
  const userLabel = await until(`(() => { const l = document.activeElement?.dataset?.itemLabel; return l && l !== '新建终端' ? l : ''; })()`, '用户先按 ↓ 移到下一项');
  ok(userLabel !== '再开一个 Codex', `用户在 catalog 到达前选了「${userLabel}」`);
  await releaseProfiles();
  await sleep(300); // let the catalog refresh insert the Agent rows
  ok((await ev(`document.activeElement?.dataset?.itemLabel || ''`)) === userLabel, 'catalog 到达后不抢用户已移动的焦点');
  ok(!!await ev(`[...document.querySelectorAll('.menu [role^="menuitem"]')].some((b) => b.dataset.itemLabel === '再开一个 Codex')`), '「再开一个 Codex」仍正常出现在菜单里');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`window.fetch = window.__realFetch; 0`);

  // FT43-01: the last CLI was Codex; Claude 系 rows still come first.
  const catalog = await (await fetch(BASE + '/api/agents/profiles', { headers: AUTH })).json();
  await ev(`(() => {
    localStorage.clear();
    localStorage.setItem('loom.agent.profiles.mock-devbox', ${JSON.stringify(JSON.stringify(catalog))});
    localStorage.setItem('loom.agent.recent.' + __loom.activeHostID(), JSON.stringify(['codex', 'claude']));
    __loom.app.profiles = [];
    window.__agentPosts = [];
    window.fetch = (u, o) => { if (String(u).endsWith('/api/agents') && o?.method === 'POST') window.__agentPosts.push(JSON.parse(o.body).profile); return window.__realFetch(u, o); };
  })()`);
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`document.activeElement?.dataset?.itemLabel === '再开一个 Codex'`, '菜单打开时焦点在「再开一个 Codex」');
  const labels = await ev(`[...document.querySelectorAll('.menu [role^="menuitem"], .menu .mh')].map((n) => n.dataset.itemLabel || n.textContent)`);
  ok(labels.indexOf('再开一个 Codex') < labels.indexOf('Claude 系') && labels.indexOf('Claude 系') < labels.indexOf('Codex 系'), `「再开一个」在 Agent 列表上方，组顺序不变（${labels.slice(0, 5).join(' / ')}）`);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  await until(`window.__agentPosts.length === 1`, 'Enter 启动一个 Agent');
  ok((await ev(`window.__agentPosts[0]`)) === 'codex', 'Enter 启动的是上次的 CLI（codex）');
  await ev(`window.loom.command('newTask')`);
  await until(`!!document.getElementById('nt-agents')`, '新建任务对话框');
  // FT54-04: one CLI row per chosen repository; the first row is #nt-cli.
  await ev(`[...document.querySelectorAll('.repo-row')].find((r) => r.title === ${JSON.stringify(roots.api)})?.querySelector('input').click()`);
  await ev(`document.getElementById('nt-agents').click()`);
  await until(`document.getElementById('nt-cli')?.value === 'codex'`, '任务对话框的 CLI 默认是全局最近一个（codex），不是 Claude 系第一个');
  ok(true, '任务对话框的 CLI 默认是全局最近一个（codex），不是 Claude 系第一个');
  await closeDialog('任务对话框关闭');

  // ---- FT21-01 / FT33-01: launch hints ----
  const hints = {
    checkouts: { [roots.api]: [{ run: 'r-other', ws: ws.id, terminal: 't-other', title: '订单导出' }] },
    clis: { codex: { working: 3, rate: 41.2, upstream: 2, model: 'gpt-6.1-terra' } },
  };
  await ev(`(() => {
    window.__hints = ${JSON.stringify(hints)};
    window.__hintURLs = [];
    window.__digest = [];
    __loom.bus.on('digest-open', (t) => window.__digest.push(t));
    window.fetch = (u, o) => {
      const s = String(u);
      if (s.includes('/api/agents/launch-hints')) {
        window.__hintURLs.push(s);
        return window.__hints === 'fail' ? Promise.reject(new TypeError('offline'))
          : Promise.resolve(new Response(JSON.stringify(window.__hints), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      if (s.endsWith('/api/agents') && o?.method === 'POST') { window.__agentPosts.push(JSON.parse(o.body).profile); window.__agentBodies.push(JSON.parse(o.body)); }
      return window.__realFetch(u, o);
    };
    window.__agentBodies = [];
  })()`);
  const row = (label) => `[...document.querySelectorAll('.menu [role^="menuitem"]')].find((b) => b.dataset.itemLabel === ${JSON.stringify(label)})`;
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`!!${row('在新工作树里启动')}`, '同一检出里有别的 Agent 时出现「在新工作树里启动」');
  ok((await ev(`window.__hintURLs.length === 1 && window.__hintURLs[0].endsWith('ws=' + ${JSON.stringify(ws.id)})`)), '打开菜单只读一次 launch-hints，带当前工作区');
  ok((await ev(`${row('在新工作树里启动')}.getAttribute('aria-checked')`)) === 'false', '「在新工作树里启动」默认关');
  const codex = await ev(`(() => { const b = ${row('Codex')}; const sub = b.querySelector('.sub'); return { sub: sub?.textContent, warn: sub?.classList.contains('warn'), title: b.title }; })()`);
  ok(codex.sub === '上游出错 2 · 在跑 3 · 41 t/s' && codex.warn, `Codex 行副标题是负载，上游出错到阈值标警告（${codex.sub}）`);
  ok(codex.title.includes('近 15 分钟 41.2 t/s') && codex.title.includes('模型 gpt-6.1-terra'), '完整说法和模型在悬停里');
  ok((await ev(`${row('Claude Code')}.querySelector('.sub')`)) === null, '没有数据的 CLI 不写副标题');
  await ev(`${row('在新工作树里启动')}.click()`);
  await until(`${row('在新工作树里启动')}?.getAttribute('aria-checked') === 'true'`, '打开「在新工作树里启动」');
  await ev(`${row('团队 Leader')}.click()`);
  await until(`${row('团队 Leader')}?.getAttribute('aria-checked') === 'true'`, '这次以团队 Leader 启动');
  await ev(`${row('Codex')}.click()`);
  await until(`!!document.getElementById('nt-name')`, '走新建任务对话框');
  const dlg = await ev(`({ name: document.getElementById('nt-name').value, agents: document.getElementById('nt-agents').checked, cli: document.getElementById('nt-cli').value, posts: window.__agentPosts.length })`);
  ok(/^agent-\d{4}-\d{6}$/.test(dlg.name) && dlg.agents && dlg.cli === 'codex' && dlg.posts === 1, `对话框预填任务名、勾选启动 Agent、CLI 是所选的（${dlg.name}），还没有启动`);
  // The user changes the CLI in the dialog before 创建: the new choice is
  // what starts, and team mode (chosen with Codex) is not carried over.
  await ev(`(() => { const s = document.getElementById('nt-cli'); s.value = 'claude'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await ev(`document.querySelector('.dialog footer .btn.primary').click()`);
  await until(`window.__agentBodies.length === 1`, '创建任务后在新工作树里启动 Agent', 20000);
  const started = await ev(`window.__agentBodies[0]`);
  ok(started.profile === 'claude' && started.leader === false && started.cwd !== roots.api && started.cwd.includes(dlg.name) && started.context === 'task:' + dlg.name, `启动的是对话框里改后的 CLI（不带 Leader），在新工作树 ${started.cwd}`);

  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, '回到 svc-api 的检出');
  // Unchanged CLI: team mode reaches the Agent in the new worktree. The
  // automatic name has second resolution: wait so it is a new task.
  await sleep(1100);
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`!!${row('在新工作树里启动')}`, '再次出现「在新工作树里启动」');
  await ev(`${row('在新工作树里启动')}.click()`);
  await until(`${row('在新工作树里启动')}?.getAttribute('aria-checked') === 'true'`, '再次打开开关');
  await ev(`${row('团队 Leader')}.click()`);
  await until(`${row('团队 Leader')}?.getAttribute('aria-checked') === 'true'`, '再次选团队 Leader');
  await ev(`${row('Codex')}.click()`);
  await until(`!!document.getElementById('nt-name')`, '再次走新建任务对话框');
  await ev(`document.querySelector('.dialog footer .btn.primary').click()`);
  await until(`window.__agentBodies.length === 2`, '第二个任务的 Agent 启动', 20000);
  const lead = await ev(`window.__agentBodies[1]`);
  ok(lead.profile === 'codex' && lead.leader === true, `CLI 没改时团队 Leader 带进新工作树（${lead.profile}, leader=${lead.leader}）`);
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, '回到 svc-api 的检出');
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`${row('在新工作树里启动')}?.getAttribute('aria-checked') === 'false'`, '再次打开时开关回到关');
  await ev(`${row('Codex')}.click()`);
  await until(`window.__agentPosts.length === 4 && [...document.querySelectorAll('.pane-note')].some((n) => n.textContent.includes('和「订单导出」在同一个检出里改文件'))`, '不开开关照常启动，新窗格写一次「和 A 在同一个检出里」');
  await ev(`[...document.querySelectorAll('.pane-note button')].find((b) => b.textContent === '跳到它').click()`);
  ok((await ev(`JSON.stringify(window.__digest)`)) === JSON.stringify([{ id: 'r-other', ws: ws.id }]) && (await ev(`![...document.querySelectorAll('.pane-note')].some((n) => n.textContent.includes('订单导出'))`)), '「跳到它」打开那个 Agent，提示关掉');

  // FT8-03 × FT43-01/FT33-01: 「再开一个」 and the new-worktree path obey the
  // picked permission level like the plain CLI rows.
  const lower = async (label) => {
    await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
    await until(`!!${row('启动权限')}`, `${label}：＋ 菜单`);
    await ev(`${row('启动权限')}.click()`);
    await until(`!!${row('只读')}`, `${label}：列出权限档`);
    await ev(`${row('只读')}.click()`);
    await until(`${row('启动权限')}?.querySelector('.sub')?.textContent === '只读 · 不能改文件'`, `${label}：选了「只读」`);
  };
  await ev(`localStorage.setItem('loom.agent.recent.' + __loom.activeHostID(), JSON.stringify(['dscc', 'codex']))`);
  await lower('包装 CLI');
  ok(await ev(`${row('再开一个 dscc')}?.getAttribute('aria-disabled') === 'true' && ${row('再开一个 dscc')}.querySelector('.sub')?.textContent === '不支持此权限档'`), '「只读」下「再开一个 dscc」同样置灰并说明');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`localStorage.setItem('loom.agent.recent.' + __loom.activeHostID(), JSON.stringify(['codex']))`);
  await lower('再开一个');
  await ev(`${row('再开一个 Codex')}.click()`);
  await until(`window.__agentBodies.length === 4`, '「再开一个 Codex」启动');
  ok((await ev(`window.__agentBodies[3]`)).autonomy === 'readonly', '「再开一个」的启动请求带所选的 autonomy=readonly');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, '回到 svc-api 的检出');
  await sleep(1100); // a new automatic task name
  await lower('新工作树');
  await ev(`${row('在新工作树里启动')}.click()`);
  await until(`${row('在新工作树里启动')}?.getAttribute('aria-checked') === 'true'`, '低档下打开「在新工作树里启动」');
  await ev(`${row('Codex')}.click()`);
  await until(`!!document.getElementById('nt-name')`, '低档下走新建任务对话框');
  // A CLI changed in the dialog keeps the level: it never turns into full.
  await ev(`(() => { const s = document.getElementById('nt-cli'); s.value = 'claude'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  await ev(`document.querySelector('.dialog footer .btn.primary').click()`);
  await until(`window.__agentBodies.length === 5`, '低档任务的 Agent 启动', 20000);
  const low = await ev(`window.__agentBodies[4]`);
  ok(low.profile === 'claude' && low.autonomy === 'readonly' && low.context.startsWith('task:'), `新工作树里的 Agent 带所选的权限档，改过 CLI 也不变成完全自主（${low.profile}, ${low.autonomy}）`);

  // Option-click lists every root: the busy checkout says how many Agents.
  await ev(`__loom.term.openAddMenu(undefined, { any: true })`);
  await until(`window.__hintURLs.length === 7 && /已有 1 个 Agent/.test(${row('svc-api')}?.querySelector('.sub')?.textContent || '')`, '仓库行写「已有 1 个 Agent」');
  ok(!(await ev(`/已有/.test(${row('svc-web')}?.querySelector('.sub')?.textContent || '')`)), '空闲的仓库行不写');
  await ev(`__loom.term.closeAddMenu()`);

  await ev(`window.__hints = 'fail'`);
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`window.__hintURLs.length === 8`, '再次打开读 launch-hints（失败）');
  await sleep(100);
  ok((await ev(`!!${row('Codex')} && ${row('Codex')}.querySelector('.sub') === null && !${row('在新工作树里启动')}`)), 'launch-hints 读不到时菜单照常画，不写负载');
  await ev(`__loom.term.closeAddMenu()`);

  // ---- FT117-01: an Agent started later in a task is told the task ----
  const brief = 'brief-t';
  const made = await apiPost(`/api/workspaces/${ws.id}/tasks`, { name: brief, repos: [roots.api, roots.web], requirement: { text: '跳过时长按素材配置' } });
  const [apiWt, webWt] = [roots.api, roots.web].map((r) => made.repos.find((x) => x.root === r).path);
  await ev(`__loom.bus.emit('workspace-updated', { ws: ${JSON.stringify(made.workspace)} })`);
  await until(`__loom.app.ws.tasks.some((t) => t.name === ${JSON.stringify(brief)})`, '页面读到新任务');
  await ev(`__loom.switchContext(${JSON.stringify('task:' + brief)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('task:' + brief)}`, '切到任务上下文');
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`!!${row('附上任务说明')}`, '任务上下文的 ＋ 菜单有「附上任务说明」');
  ok(await ev(`${row('附上任务说明')}.getAttribute('aria-checked') === 'true' && ${row('附上任务说明')}.querySelector('.sub').textContent === '需求 + 另外 1 个仓库的路径'`), '默认开，副标题写明附上什么');
  ok(await ev(`${row('附上任务说明')}.title.includes('跳过时长按素材配置')`), '悬停能看全文');
  const posts = await ev(`window.__agentBodies.length`);
  await ev(`${row('Codex')}.click()`);
  await until(`window.__agentBodies.length === ${posts + 1}`, '任务里从 ＋ 启动 Codex');
  const told = await ev(`window.__agentBodies[${posts}]`);
  const [self, other] = told.cwd === apiWt ? [apiWt, webWt] : [webWt, apiWt];
  told.prompt ||= '';
  ok(told.prompt.includes(`你负责 ${self}`) && told.prompt.includes(other) && told.prompt.includes('跳过时长按素材配置') && told.prompt.endsWith('这是任务背景，等用户给出具体要做的事。'), '第一条消息是任务说明：需求、另一个仓库的 worktree，末尾说等用户开口');
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`${row('附上任务说明')}?.getAttribute('aria-checked') === 'true'`, '再次打开又是默认开（只对一次启动生效）');
  await ev(`${row('附上任务说明')}.click()`);
  await until(`${row('附上任务说明')}?.getAttribute('aria-checked') === 'false'`, '关掉');
  await ev(`${row('Codex')}.click()`);
  await until(`window.__agentBodies.length === ${posts + 2}`, '关掉后启动');
  ok(!('prompt' in (await ev(`window.__agentBodies[${posts + 1}]`))), '关掉时不发任务说明');
  // A quick command that starts an Agent in a task worktree gets the brief
  // before its own prompt.
  await apiPost('/api/quick-commands', { scope: 'project', projectId: await ev(`__loom.app.ws.projectId`), name: '任务里开工', kind: 'agent', cli: 'codex', prompt: '先跑单测', cwd: { kind: 'path', path: apiWt } });
  await ev(`__loom.term.openAddMenu()`);
  await until(`!!${row('任务里开工')}`, '＋ 菜单里有这条常用命令');
  await ev(`${row('任务里开工')}.click()`);
  await until(`window.__agentBodies.length === ${posts + 3}`, '常用命令启动 Agent');
  const quick = (await ev(`window.__agentBodies[${posts + 2}]`)).prompt || '';
  ok(quick.includes(`你负责 ${apiWt}`) && quick.includes(webWt) && quick.endsWith('跳过时长按素材配置\n\n先跑单测'), '常用命令的 prompt 前面附上任务说明，它自己的文字是需求');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.api)})`);
  await until(`__loom.app.ui.ctx === ${JSON.stringify('root:' + roots.api)}`, '回到 svc-api 的检出');
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`!!${row('团队 Leader')}`, '普通根目录的 ＋ 菜单');
  ok(await ev(`!${row('附上任务说明')}`), '不在任务里没有「附上任务说明」');
  await ev(`__loom.term.closeAddMenu()`);

  // ---- FT118-04: after /clear the session view offers the brief again ----
  const terms = await (await fetch(`${BASE}/api/terminals?ws=${ws.id}`, { headers: AUTH })).json();
  const cleared = terms.find((t) => t.agent && t.cwd === self);
  const clearRun = cleared.agent.run;
  await ev(`(() => { window.__queued = []; const f = window.fetch; window.fetch = (u, o) => { const s = String(u); if (s.includes('/api/agents/') && new URL(s, location.origin).pathname.endsWith('/queue') && o?.method === 'POST') window.__queued.push(JSON.parse(o.body)); return f(u, o); }; })()`);
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(clearRun)})`);
  await until(`!!document.querySelector('.agent-session-pane .asp-actions')`, '打开会话信息');
  // A fresh render of the session view (the Agent's revision moves): the
  // absence checks below look at a render made after the change.
  let titles = 0;
  const rerendered = async (label) => {
    await ev(`document.querySelector('.agent-session-pane .asp-actions').dataset.old = '1'`);
    await apiPost(`/__mock/terminals/${cleared.id}/title`, { title: `改名 ${++titles}` });
    await until(`!!document.querySelector('.agent-session-pane .asp-actions:not([data-old])')`, `${label}：会话信息重画`);
  };
  await rerendered('/clear 之前');
  ok(await ev(`!document.querySelector('.agent-session-pane .dr-cleared')`), '没有 /clear 时不提示');
  await apiPost(`/__mock/agents/${clearRun}/clear`);
  const notice = `document.querySelector('.agent-session-pane .dr-cleared')`;
  await until(`${notice}?.textContent.includes('会话已清空，任务说明不在了')`, '/clear 之后会话信息提示任务说明不在了');
  await ev(`[...${notice}.querySelectorAll('button')].find((b) => b.textContent === '重新附上任务说明').click()`);
  await until(`!!document.getElementById('brief-text')`, '打开可编辑的任务说明');
  const draft = await ev(`document.getElementById('brief-text').value`);
  ok(draft.includes(`你负责 ${self}`) && draft.includes(other) && draft.includes('跳过时长按素材配置') && draft.endsWith('这是任务背景，等用户给出具体要做的事。'), '内容与 ＋ 菜单附上的任务说明相同');
  await ev(`(() => { const f = document.getElementById('brief-text'); f.value += '\\n先看 ad_style'; f.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  // Another /clear while the dialog is open: the text sent after it covers it.
  const before = await ev(`__loom.app.agents.get(${JSON.stringify(clearRun)})?.cleared`);
  await apiPost(`/__mock/agents/${clearRun}/clear`);
  await until(`__loom.app.agents.get(${JSON.stringify(clearRun)})?.cleared !== ${JSON.stringify(before)}`, '对话框开着时又一次 /clear');
  await ev(`document.querySelector('.dialog footer .btn.primary').click()`);
  await until(`window.__queued.length === 1 && !document.getElementById('brief-text')`, '发送后对话框关闭');
  const sent = await ev(`window.__queued[0]`);
  ok(sent.text.endsWith('先看 ad_style') && sent.text.includes(`你负责 ${self}`) && sent.submit === true && sent.source === 'task-brief', '发出去的是改过的说明，并提交');
  await until(`!${notice}`, '发送后提示消失');
  await ev(`__loom.bus.emit('open-agent', ${JSON.stringify(clearRun)})`); // sending focused the terminal
  await until(`!!document.querySelector('.agent-session-pane .asp-actions')`, '回到会话信息');
  await rerendered('发送之后');
  ok(await ev(`!${notice}`), '同一次 /clear 不再提示');
  await apiPost(`/__mock/agents/${clearRun}/clear`);
  await until(`!!${notice}`, '又一次 /clear 再提示');
  await ev(`[...${notice}.querySelectorAll('button')].find((b) => b.textContent === '不用了').click()`);
  await until(`!${notice}`, '「不用了」关掉提示');
  ok(await ev(`window.__queued.length === 1`), '「不用了」不发送');

  // ---- FT8-02: no CLI yet ----
  await ev(`(() => {
    localStorage.removeItem('loom.agent.profiles.mock-devbox');
    __loom.app.profiles = [];
    window.__profileURLs = [];
    const prev = window.fetch;
    window.fetch = (u, o) => {
      const s = String(u);
      if (s.includes('/api/agents/profiles') && (!o || !o.method || o.method === 'GET')) {
        window.__profileURLs.push(s);
        if (!s.includes('rescan=1')) return Promise.resolve(new Response('[]', { status: 200, headers: { 'Content-Type': 'application/json' } }));
      }
      return prev(u, o);
    };
  })()`);
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`!!${row('添加 Agent CLI…')} && !!${row('重新检测')}`, '没有 CLI 时给出「添加 Agent CLI…」和「重新检测」');
  ok(!(await ev(`!!${row('没找到？添加 CLI…')}`)), '空态只有一行「添加」，CLI-9 那行不重复列出');
  await ev(`${row('重新检测')}.click()`);
  await until(`!!${row('Codex')}`, '重新检测后列出找到的 CLI');
  ok((await ev(`window.__profileURLs.some((s) => s.endsWith('/api/agents/profiles?rescan=1'))`)), '「重新检测」请求 rescan=1');
  await ev(`__loom.term.closeAddMenu()`);
  await ev(`(() => { localStorage.removeItem('loom.agent.profiles.mock-devbox'); __loom.app.profiles = []; })()`);
  await ev(`__loom.term.openAddMenu(undefined, { agentsOnly: true })`);
  await until(`!!${row('添加 Agent CLI…')}`, '再次是空态');
  await ev(`${row('添加 Agent CLI…')}.click()`);
  await until(`document.querySelector('.dialog h2')?.textContent === '手动添加 Agent CLI'`, '「添加 Agent CLI…」打开手动添加弹窗');
  await closeDialog('关闭手动添加弹窗');
  await ev(`window.fetch = window.__realFetch; 0`);

  // CLI-9: a CLI that detection missed is one row away: the ＋ menu's last
  // Agent row opens the same form as 设置 › Agent CLI, and the new CLI is in
  // the next menu without a reload.
  await ev(`__loom.term.openAddMenu()`);
  await until(`[...document.querySelectorAll('.menu [role="menuitem"]')].some(e => e.textContent.includes('没找到？添加 CLI…'))`, '「没找到？添加 CLI…」出现');
  const rows = await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].map(e => e.textContent)`);
  const addAt = rows.findIndex((t) => t.includes('没找到？添加 CLI…'));
  const lastAgent = rows.map((t, i) => (/Claude|Codex|Gemini|TraeX/.test(t) ? i : -1)).reduce((a, b) => Math.max(a, b), -1);
  ok(addAt > lastAgent, `「没找到？添加 CLI…」在 Agent 行之后（第 ${addAt} 行，最后一个 Agent 第 ${lastAgent} 行）`);
  await ev(`[...document.querySelectorAll('.menu [role="menuitem"]')].find(e => e.textContent.includes('没找到？添加 CLI…')).click()`);
  await until(`!document.querySelector('.menu') && [...document.querySelectorAll('.dialog')].some(d => d.textContent.includes('手动添加 Agent CLI'))`, '添加表单打开、菜单关闭');
  await ev(`(() => {
    const d = [...document.querySelectorAll('.dialog')].find(x => x.textContent.includes('手动添加 Agent CLI'));
    const set = (label, v) => { const i = d.querySelector('[aria-label="' + label + '"]'); i.value = v; i.dispatchEvent(new Event('input', { bubbles: true })); };
    set('命令', 'coco'); set('显示名', 'Coco Agent');
    [...d.querySelectorAll('button')].find(b => b.textContent === '添加').click();
  })()`);
  await until(`![...document.querySelectorAll('.dialog')].some(d => d.textContent.includes('手动添加 Agent CLI'))`, '表单关闭');
  await ev(`__loom.term.openAddMenu()`);
  await until(`[...document.querySelectorAll('.menu [role="menuitem"]')].some(e => e.textContent.includes('Coco Agent'))`, '新加的 CLI 出现在 ＋ 菜单');
  ok(true, '「没找到？添加 CLI…」添加的 CLI 下次打开 ＋ 菜单就在');
  await ev(`__loom.term.closeAddMenu()`);

  // CLI-8: the Agent pane head names the model the CLI's latest call used.
  const term = await ev(`(async () => (await __loom.term.newAgent('claude', ${JSON.stringify(roots.api)}))?.id || '')()`);
  await until(`(() => { const m = document.querySelector('.pane[data-term="${term}"] .pane-model'); return !!m && !m.hidden && m.textContent === 'claude-opus-4-1'; })()`, 'pane 头显示模型');
  ok(await ev(`document.querySelector('.pane[data-term="${term}"] .pane-model').title.includes('claude-opus-4-1')`), 'pane 头模型带完整悬停说明');
  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  page.close();
  mock.kill('SIGTERM');
  try { await chrome.close(); } catch { /* ignore */ }
  await new Promise((r) => (mock.exitCode !== null ? r() : mock.once('exit', r)));
  if (!KEEP) fs.rmSync(home, { recursive: true, force: true });
  console.log(failed ? 'E2E（add menu）失败' : `E2E（add menu）通过（${results.length} 项断言）`);
  process.exit(failed ? 1 : 0);
}
