#!/usr/bin/env node
// Workspace manual status E2E: real private loomd + synthetic MR source, Chromium and
// Playwright WebKit. No real terminal, daemon, Codebase or Mac UI is touched.
// Covers sidebar/details entries, five manual lanes, filters, native-select and
// ContextMenu keyboard alternatives, namespaced drag/drop, completion hints that
// never write status, and dark/light token palettes.
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { startExtRuntime } from './ext-runtime.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-workspace-status-board'));
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const runtime = await startExtRuntime(argv);
const { roots, info, base: BASE } = runtime;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json', Origin: BASE };
const api = async (method, p, body) => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};
const fixture = (p, body, method) => api(method || 'POST', p, body);
const started = new Date(Date.now() - 60_000).toISOString();
const fakeAgent = (run, ws, state, title) => ({
  run, ws, cwd: roots.notes, terminal: 't-' + run, profile: 'codex', engine: 'codex', title,
  state, stateText: state, attention: state === 'done' ? 0 : 1, activity: '', members: [],
  usage: { context: 0, window: 0, percent: -1, compactions: 0 }, stateStartedAt: started,
});

let failed = null;
const errors = [];
try {
  for (const engine of ENGINES) {
    const results = [];
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
    const wsA = await createProjectFixture(fixture, `无状态 ${engine}`, [roots.notes], { focus: [roots.notes] });
    const wsB = await api('POST', '/api/workspaces', { projectId: wsA.projectId, name: `待办 ${engine}` });
    const wsC = await api('POST', '/api/workspaces', { projectId: wsA.projectId, name: `进行中 ${engine}` });
    const wsD = await api('POST', '/api/workspaces', { projectId: wsA.projectId, name: `待审 ${engine}` });
    const wsE = await api('POST', '/api/workspaces', { projectId: wsA.projectId, name: `已完成 ${engine}` });
    const mrWS = await createProjectFixture(fixture, `MR收尾 ${engine}`, [roots.api, roots.apiWt], { focus: [roots.api, roots.apiWt] });
    for (const [ws, status] of [[wsB, 'todo'], [wsC, 'in-progress'], [wsD, 'in-review'], [wsE, 'completed']]) {
      await api('PUT', `/api/workspaces/${ws.id}/status`, { status });
    }
    const fakeAgents = [fakeAgent('done-' + engine, wsA.id, 'done', '已完成 Agent ' + engine), fakeAgent('working-' + engine, wsB.id, 'working', '运行 Agent ' + engine)];
    const initSource = `(() => {
      const agents = ${JSON.stringify(fakeAgents)};
      const real = window.fetch.bind(window);
      window.__statusWrites = [];
      window.fetch = async (u, o) => {
        const s = String(u), method = (o?.method || 'GET').toUpperCase();
        if (method === 'PUT' && /\\/api\\/workspaces\\/[^/]+\\/status$/.test(s)) window.__statusWrites.push(s);
        if (method === 'GET' && /\\/api\\/agents(\\?|$)/.test(s) && !/[?&]ws=/.test(s)) {
          const base = await (await real(u, o)).json();
          return new Response(JSON.stringify([...base, ...agents]), { headers: { 'Content-Type': 'application/json' } });
        }
        return real(u, o);
      };
      localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(mrWS.id))});
    })();`;

    let browser = null;
    try {
      browser = await launchEngine(engine);
      const page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => errors.push(`[${engine}] exception: ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
      await page.send('Page.addScriptToEvaluateOnNewDocument', { source: initSource });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 25000) => {
        const t0 = Date.now(); let last;
        while (Date.now() - t0 < timeout) {
          try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
          await sleep(100);
        }
        throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
      };
      const click = async (js, what = js) => {
        const done = await ev(`(() => { const e = ${js}; if (!e) return false; e.click(); return true; })()`);
        if (!done) throw new Error('找不到元素：' + what);
        await sleep(100);
      };
      const clickText = async (selector, text, role = 'menuitem') => {
        const done = await ev(`(() => { const e = [...document.querySelectorAll(${JSON.stringify(selector)})].find((x) => x.getAttribute('role') === ${JSON.stringify(role)} && (x.textContent || '').trim() === ${JSON.stringify(text)}); if (!e) return false; e.click(); return true; })()`);
        if (!done) throw new Error(`找不到 ${role}：${text}`);
        await sleep(100);
      };
      const key = async (k) => {
        const vk = { ArrowDown: 40, Enter: 13, Escape: 27 }[k] ?? k.toUpperCase().charCodeAt(0);
        const base = { key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: 0 };
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyDown', text: k === 'Enter' ? '\r' : undefined });
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyUp' });
        await sleep(80);
      };
      const shot = async (name) => {
        const r = await page.send('Page.captureScreenshot', { format: 'png' });
        const file = path.join(SHOTS, `${engine}-${name}.png`);
        fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
        console.log('  📷', file);
      };
      const row = `.t-row[data-id="ws:${wsA.id}"]`;
      const rowMore = `document.querySelector(${JSON.stringify(row + ' .row-more')})`;
      const openRowMenu = async () => { await click(rowMore, '侧栏工作区菜单'); await until(`!!document.querySelector('.menu')`, '工作区菜单'); };
      const statusOf = async (id) => (await api('GET', '/api/workspaces')).find((w) => w.id === id)?.status;
      const openDetails = async () => {
        await openRowMenu();
        await clickText('.menu [role="menuitem"]', '工作区详情…');
        await until(`!!document.querySelector('.ws-details-pop .ws-status-select')`, '详情人工状态');
      };
      const openBoard = async () => {
        await ev(`window.loom.command('overview')`);
        await until(`!!document.querySelector('#overview:not([hidden]) .ov-view[data-view="board"]')`, '总览打开');
        await click(`document.querySelector('#overview .ov-view[data-view="board"]')`, '工作区看板视图');
        await fillBoardQuery(engine);
        await until(`document.querySelectorAll('#overview .ov-ws-card').length === 6`, '六个工作区卡片');
      };
      const fillBoardQuery = async (value) => {
        await ev(`(() => { const i = document.querySelector('#overview .ov-filter'); i.value = ${JSON.stringify(value)}; i.dispatchEvent(new Event('input', { bubbles: true })); })()`);
        await sleep(100);
      };

      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 35000);
      await ev(`(async () => {
        const { registerOverviewMRSource } = await import('/js/ext-api.js');
        registerOverviewMRSource({
          available: () => true,
          info: root => root === ${JSON.stringify(roots.api)} ? { at: Date.now(), mr: { status: 'merged' } } : null,
        });
      })()`);
      await until(`!!document.querySelector(${JSON.stringify(row + ' .row-more')})`, '侧栏工作区行');

      // Sidebar radio entry, with a visible badge and a real persisted write.
      await ev(`(() => { const r = document.querySelector(${JSON.stringify(row)}); const b = r.getBoundingClientRect(); r.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: b.left + 20, clientY: b.top + 8 })); })()`);
      await until(`!!document.querySelector('.menu')`, '侧栏右键菜单');
      await clickText('.menu [role="menuitemradio"]', '进行中', 'menuitemradio');
      await until(`document.querySelector(${JSON.stringify(row + ' .ws-manual-status[data-status="in-progress"]')})`, '侧栏进行中徽标');
      ok(await statusOf(wsA.id) === 'in-progress', '侧栏右键菜单设置进行中并持久化');
      await openRowMenu();
      await clickText('.menu [role="menuitemradio"]', '无状态', 'menuitemradio');
      await until(`!document.querySelector(${JSON.stringify(row + ' .ws-manual-status')})`, '侧栏无状态徽标消失');
      ok(await statusOf(wsA.id) === '', '侧栏可清除人工状态');

      // Details popover has an independent native-select entry.
      await openDetails();
      ok(await ev(`document.querySelector('.ws-details-pop .ws-status-select').value === ''`), '详情弹层读取默认无状态');
      await ev(`(() => { const s = document.querySelector('.ws-details-pop .ws-status-select'); s.value = 'in-review'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
      await until(`document.querySelector('.ws-details-pop .ws-status-select').value === 'in-review' && !document.querySelector('.ws-details-pop .ws-status-select').disabled`, '详情待审保存');
      ok(await statusOf(wsA.id) === 'in-review', '工作区详情弹层设置待审');
      await key('Escape');
      await openRowMenu();
      await clickText('.menu [role="menuitemradio"]', '无状态', 'menuitemradio');
      await until(`!document.querySelector(${JSON.stringify(row + ' .ws-manual-status')})`, '详情后清除状态');

      // The existing Agent card wall keeps its derived state and also exposes
      // the workspace's separate manual-status menu.
      await ev(`window.loom.command('overview')`);
      const agentCard = `document.querySelector('#overview .ov-card[data-run="${'done-' + engine}"]')`;
      const agentGroup = `[...document.querySelectorAll('#overview .ov-ws')].find((e) => e.querySelector('.ov-ws-name')?.textContent === ${JSON.stringify(wsA.name)})`;
      await until(`!!${agentCard}`, 'Agent 卡片墙');
      await shot('agent-wall');
      await ev(`(() => { const c = ${agentCard}; const r = c.getBoundingClientRect(); c.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: r.left + 12, clientY: r.top + 12 })); })()`);
      await shot('agent-status-menu');
      await clickText('.menu [role="menuitemradio"]', '待办', 'menuitemradio');
      await until(`!!${agentGroup}?.querySelector('.ws-manual-status[data-status="todo"]')`, 'Agent 分组人工状态徽标');
      ok(await statusOf(wsA.id) === 'todo', '总览 Agent 卡片菜单设置人工状态');
      await ev(`(() => { const c = ${agentCard}; const r = c.getBoundingClientRect(); c.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, cancelable: true, clientX: r.left + 12, clientY: r.top + 12 })); })()`);
      await clickText('.menu [role="menuitemradio"]', '无状态', 'menuitemradio');
      await until(`!${agentGroup}?.querySelector('.ws-manual-status')`, 'Agent 卡片菜单清除状态');
      await ev(`window.loom.command('overview')`);

      await openBoard();
      const laneOf = (id) => `document.querySelector('#overview .ov-ws-card[data-ws="${id}"]')?.dataset.status`;
      ok(await ev(`${laneOf(wsA.id)} === '' && ${laneOf(wsB.id)} === 'todo' && ${laneOf(wsC.id)} === 'in-progress' && ${laneOf(wsD.id)} === 'in-review' && ${laneOf(wsE.id)} === 'completed'`), '五种人工状态各自归入正确 lane');
      ok(await ev(`document.querySelectorAll('#overview .ov-lane').length === 5`), '五个 lane 都保留（含空 lane 放置目标）');
      await until(`document.querySelector('#overview .ov-ws-card[data-ws="${wsA.id}"] .ov-ws-hint')?.textContent.includes('Agent 已完成')`, 'Agent 完成提示');
      await until(`document.querySelector('#overview .ov-ws-card[data-ws="${mrWS.id}"] .ov-ws-hint')?.textContent.includes('MR 已合并')`, 'MR 合并提示', 35000);
      const writesAtHints = await ev(`window.__statusWrites.length`);
      await sleep(400);
      ok(await statusOf(wsA.id) === '' && await statusOf(mrWS.id) === '' && await ev(`window.__statusWrites.length`) === writesAtHints, 'Agent/MR 完成提示没有写人工状态');
      ok(await ev(`document.querySelector('#overview .ov-ws-card[data-ws="${wsA.id}"] .ov-ws-agent')?.textContent.includes('已完成')`), 'Agent 派生摘要独立保留');

      // Manual status facet, with the text query still applied.
      await click(`document.querySelector('#overview .ov-chip[data-facet="workspace-status"][data-key="todo"]')`, '待办过滤');
      ok(await ev(`document.querySelectorAll('#overview .ov-ws-card').length === 1 && !!document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]')`), '按人工状态过滤只显示待办工作区');
      await click(`document.querySelector('#overview .ov-clear')`, '清除看板过滤');
      await fillBoardQuery(engine);
      await until(`document.querySelectorAll('#overview .ov-ws-card').length === 6`, '清除后恢复工作区');

      // Native select: focus + ArrowDown is the keyboard equivalent of dragging
      // todo -> in-progress. Then ContextMenu keyboard entry moves it back.
      await ev(`document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"] .ov-ws-status').focus()`);
      await key('ArrowDown');
      await until(`document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]')?.dataset.status === 'in-progress'`, '键盘下拉移到进行中');
      ok(await statusOf(wsB.id) === 'in-progress', '原生 select 键盘操作写入进行中');
      await ev(`(() => { const c = document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]'); c.focus(); c.dispatchEvent(new KeyboardEvent('keydown', { key: 'ContextMenu', bubbles: true })); })()`);
      await until(`!!document.querySelector('.menu [role="menuitemradio"]')`, '卡片键盘菜单');
      await clickText('.menu [role="menuitemradio"]', '待办', 'menuitemradio');
      await until(`document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]')?.dataset.status === 'todo'`, '键盘菜单移回待办');

      // Namespaced HTML5 drag/drop into completed. Same-lane and plain-text drops
      // issue no status write.
      const dropped = await ev(`(() => {
        const card = document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]');
        const lane = document.querySelector('#overview .ov-lane[data-status="completed"]');
        const dt = new DataTransfer();
        card.dispatchEvent(new DragEvent('dragstart', { bubbles: true, cancelable: true, dataTransfer: dt }));
        lane.dispatchEvent(new DragEvent('dragover', { bubbles: true, cancelable: true, dataTransfer: dt }));
        lane.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: dt }));
        card.dispatchEvent(new DragEvent('dragend', { bubbles: true, dataTransfer: dt }));
        return true;
      })()`);
      ok(dropped, '派发工作区拖拽事件');
      await until(`document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]')?.dataset.status === 'completed'`, '拖拽移到已完成');
      ok(await statusOf(wsB.id) === 'completed', '拖拽换 lane 持久化');
      const beforeNoop = await ev(`window.__statusWrites.length`);
      await ev(`(() => {
        const card = document.querySelector('#overview .ov-ws-card[data-ws="${wsB.id}"]');
        const lane = document.querySelector('#overview .ov-lane[data-status="completed"]');
        const dt = new DataTransfer();
        card.dispatchEvent(new DragEvent('dragstart', { bubbles: true, cancelable: true, dataTransfer: dt }));
        lane.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: dt }));
        card.dispatchEvent(new DragEvent('dragend', { bubbles: true, dataTransfer: dt }));
        const plain = new DataTransfer(); plain.setData('text/plain', ${JSON.stringify(wsB.id)});
        lane.dispatchEvent(new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: plain }));
      })()`);
      await sleep(250);
      ok(await ev(`window.__statusWrites.length`) === beforeNoop, '同 lane 与普通文本 drop 都不发写请求');

      // Existing tokens work in dark and in the light palette used by the theme
      // tests. Body and secondary text keep AA contrast on the actual card.
      const contrast = `(() => {
        const lum = (rgb) => { const scale = rgb.trim().startsWith('color(') ? 1 : 255; const v = rgb.match(/[\\d.]+/g).slice(0, 3).map((x) => +x / scale).map((x) => x <= .04045 ? x / 12.92 : ((x + .055) / 1.055) ** 2.4); return .2126 * v[0] + .7152 * v[1] + .0722 * v[2]; };
        const ratio = (a, b) => { const x = lum(a), y = lum(b); return (Math.max(x, y) + .05) / (Math.min(x, y) + .05); };
        const card = document.querySelector('#overview .ov-ws-card[data-ws="${wsA.id}"]');
        const bg = getComputedStyle(card).backgroundColor;
        return { bg, bodyColor: getComputedStyle(card.querySelector('.ov-ws-open')).color, secondaryColor: getComputedStyle(card.querySelector('.ov-ws-project')).color, body: ratio(getComputedStyle(card.querySelector('.ov-ws-open')).color, bg), secondary: ratio(getComputedStyle(card.querySelector('.ov-ws-project')).color, bg) };
      })()`;
      const originalAppearance = await ev('__loom.app.settings.uiAppearance');
      if (process.env.LOOM_E2E_APPEARANCE !== 'dark') await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = 'dark'; applyAppearance(); })`);
      await sleep(250);
      const dark = await ev(contrast);
      ok(dark.body >= 4.5 && dark.secondary >= 4.5, `暗色板卡片文字对比度 ${dark.body.toFixed(1)}/${dark.secondary.toFixed(1)}`);
      await shot('board-dark');
      if (process.env.LOOM_E2E_APPEARANCE !== 'dark') {
        // Read every drawn frame: the new text must never sit on an old,
        // transitioning surface. A delay before a screenshot misses that.
        const frames = await ev(`(async () => {
          const { applyAppearance } = await import('/js/appearance.js');
          __loom.app.settings.uiAppearance = 'light'; applyAppearance();
          const samples = [];
          for (let i = 0; i < 12; i++) {
            await new Promise(requestAnimationFrame);
            samples.push(${contrast});
          }
          return samples;
        })()`);
        ok(frames.every((f) => f.body >= 4.5 && f.secondary >= 4.5), '切换亮色的每一帧，卡片文字都保持 AA 对比度：' + JSON.stringify(frames));
        const light = frames.at(-1);
        console.log('  · 浅色取色', JSON.stringify(light));
        ok(light.bg !== dark.bg && light.body >= 4.5 && light.secondary >= 4.5, `浅色变量下卡片与文字对比度 ${light.body.toFixed(1)}/${light.secondary.toFixed(1)}`);
        await shot('board-light');
        await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(originalAppearance)}; applyAppearance(); })`);
      }
      console.log(`  ✓ ${engine}：${results.length} 项断言`);
    } finally {
      await browser?.close?.();
    }
  }
  if (errors.length) throw new Error('页面错误：\n' + errors.join('\n'));
} catch (e) {
  failed = e;
  console.error('✗', e.stack || e.message);
} finally {
  await runtime.close();
  console.log(failed ? 'E2E（工作区人工状态）失败' : 'E2E（工作区人工状态）通过');
  process.exit(failed ? 1 : 0);
}
