#!/usr/bin/env node
// Workspace stacked lineage E2E: real private loomd, Chromium and Playwright
// WebKit. No user daemon, real terminal, external service or Mac UI is touched.
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { startExtRuntime } from './ext-runtime.mjs';
import { launchEngine } from './page-engine.mjs';
import { disposeAll, finishResources, opt, recordOwned, trackTestEnv } from './e2e-args.mjs';
import { processIdentity } from './test-resources.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error(`--engine 需要 chromium|webkit|both，收到 ${engineArg}`);
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-workspace-lineage'));
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const runtime = await startExtRuntime(argv);
trackTestEnv(runtime.env, { root: runtime.home });
const { roots, info, base: BASE } = runtime;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json', Origin: BASE };
const api = async (method, p, body) => {
  const r = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};
const fixture = (p, body, method) => api(method || 'POST', p, body);

let failed = null;
const errors = [];
try {
  for (const engine of ENGINES) {
    const results = [];
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
    const root = await createProjectFixture(fixture, `基础改动 ${engine}`, [roots.api], { focus: [roots.api] });
    const child = await api('POST', '/api/workspaces', { projectId: root.projectId, name: `平台适配 ${engine}` });
    const grand = await api('POST', '/api/workspaces', { projectId: root.projectId, name: `返工修复 ${engine}` });
    const otherProject = await createProjectFixture(fixture, `其他项目 ${engine}`, [roots.notes], { focus: [roots.notes] });
    const other = otherProject;
    const free = await api('POST', '/api/workspaces', { projectId: other.projectId, name: `独立工作区 ${engine}` });
    await api('PUT', `/api/workspaces/${grand.id}/parent`, { parentId: child.id });
    await api('PUT', `/api/workspaces/${other.id}/parent`, { parentId: root.id });
    let browser = null;
    try {
      browser = await launchEngine(engine);
      const page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => errors.push(`[${engine}] exception: ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1440, height: 900, deviceScaleFactor: 1, mobile: false });
      await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(root.id))});` });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 25000) => {
        const t0 = Date.now(); let last;
        while (Date.now() - t0 < timeout) {
          try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
          await sleep(100);
        }
        throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
      };
      const q = (selector) => `document.querySelector(${JSON.stringify(selector)})`;
      const row = (id) => `.t-row[data-id="ws:${id}"]`;
      const pinnedRow = (id) => `.t-row[data-id="pinned-ws:${id}"]`;
      const card = (id) => `.ws-card[data-ws-card="${id}"]`;
      const click = async (js, what = js) => {
        const done = await ev(`(() => { const e = ${js}; if (!e) return false; e.click(); return true; })()`);
        if (!done) throw new Error('找不到元素：' + what);
        await sleep(120);
      };
      const clickText = async (text, role = 'menuitem') => {
        const done = await ev(`(() => { const e = [...document.querySelectorAll('.menu [role="${role}"]')].find((x) => (x.textContent || '').trim() === ${JSON.stringify(text)}); if (!e) return false; e.click(); return true; })()`);
        if (!done) throw new Error(`找不到 ${role}：${text}`);
        await sleep(120);
      };
      const key = async (k) => {
        const vk = { Home: 36, ArrowDown: 40, ArrowLeft: 37, ArrowRight: 39, Enter: 13, Escape: 27 }[k] ?? k.toUpperCase().charCodeAt(0);
        const base = { key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: 0 };
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyDown', text: k === 'Enter' ? '\r' : undefined });
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyUp' });
        await sleep(100);
      };
      const openMenu = async (id) => {
        await until(`!!${q(row(id) + ' .row-more')}`, '工作区菜单按钮');
        await click(q(row(id) + ' .row-more'), '工作区菜单');
        await until(`!!document.querySelector('.menu')`, '工作区菜单');
      };
      const closeDialog = async () => { await key('Escape'); await until(`!document.querySelector('.dialog')`, '对话框关闭'); };
      const depth = (id) => `${q(card(id))}?.dataset.lineageDepth`;
      const parentOf = async (id) => (await api('GET', '/api/workspaces')).find((w) => w.id === id)?.parentId;
      const shot = async (name) => {
        const r = await page.send('Page.captureScreenshot', { format: 'png' });
        const file = path.join(SHOTS, `${engine}-${name}.png`);
        fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
        console.log('  📷', file);
      };

      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 35000);
      await until(`!!${q(row(root.id))} && !!${q(row(child.id))} && !!${q(row(grand.id))}`, '三层工作区行');

      // Set the child's parent through the real menu and a keyboard-driven
      // native select. The modal root participates in the Mac overlay registry.
      await openMenu(child.id);
      await clickText('设为…的子工作区');
      await until(`!!document.querySelector('.backdrop[data-native-overlay] #ws-parent-select')`, '父工作区选择弹层');
      ok(await ev(`!document.querySelector('#ws-parent-select option[value="${child.id}"]')`), '父级候选排除自己');
      const rootIndex = await ev(`[...document.querySelector('#ws-parent-select').options].findIndex((o) => o.value === ${JSON.stringify(root.id)})`);
      ok(rootIndex > 0, '父级候选包含根工作区');
      await ev(`document.querySelector('#ws-parent-select').focus()`);
      await key('Home');
      for (let i = 0; i < rootIndex; i++) await key('ArrowDown');
      await key('Enter'); // WebKit commits the native-select popup on Enter.
      await until(`document.querySelector('#ws-parent-select').value === ${JSON.stringify(root.id)}`, '键盘选择根工作区为父级');
      ok(true, '键盘选择根工作区为父级');
      await click(`[...document.querySelectorAll('.dialog .btn.primary')].at(-1)`, '保存父级');
      await until(`${depth(child.id)} === '1'`, '子工作区缩进');
      ok(await parentOf(child.id) === root.id, '父级写入 workspaces.json 并经 API 读回');

      await until(`${depth(grand.id)} === '2' && ${depth(other.id)} === '1'`, '孙级与跨项目子级缩进');
      const order = await ev(`[...document.querySelectorAll('.ws-card')].map((e) => e.dataset.wsCard)`);
      ok(order.indexOf(root.id) < order.indexOf(child.id) && order.indexOf(child.id) < order.indexOf(grand.id) && order.indexOf(grand.id) < order.indexOf(other.id), '侧栏按 root → child → grand → 其他项目子级的前序排列');
      ok(await ev(`${q(row(root.id))}.getAttribute('aria-level') === '2' && ${q(row(child.id))}.getAttribute('aria-level') === '3' && ${q(row(grand.id))}.getAttribute('aria-level') === '4'`), '树行 aria-level 与层级一致');
      ok(await ev(`${q(card(other.id) + ' .ws-meta')}.textContent.includes(${JSON.stringify('其他项目 ' + engine)})`), '跨项目子行保留自己的项目名');

      // The root picker cannot offer any descendant, so no UI path can create a cycle.
      await openMenu(root.id);
      await clickText('设为…的子工作区');
      await until(`!!document.querySelector('#ws-parent-select')`, '根工作区父级选择');
      const candidates = await ev(`[...document.querySelectorAll('#ws-parent-select option')].map((o) => o.value)`);
      ok(!candidates.includes(root.id) && !candidates.includes(child.id) && !candidates.includes(grand.id) && !candidates.includes(other.id) && candidates.includes(free.id), '父级候选排除全部后代并保留同机独立工作区');
      await closeDialog();

      // ArrowLeft collapses descendants; ArrowRight restores them. The unrelated
      // root stays visible, and no mouse-only gesture is required.
      await ev(`${q(row(root.id))}.focus()`);
      await key('ArrowLeft');
      await until(`!${q(row(child.id))} && !${q(row(grand.id))} && !${q(row(other.id))}`, '折叠根工作区隐藏全部后代');
      ok(await ev(`!!${q(row(free.id))} && ${q(row(root.id))}.getAttribute('aria-expanded') === 'false'`), '折叠不影响独立根工作区且 aria-expanded 正确');
      await ev(`${q(row(root.id))}.focus()`);
      await key('ArrowRight');
      await until(`!!${q(row(child.id))} && !!${q(row(grand.id))} && !!${q(row(other.id))}`, '键盘展开恢复后代');
      await shot('hierarchy');

      // Legacy groups remain stored, but even a collapsed group adds no UI
      // layer and hides no project. Workspace lineage and pins keep their depth.
      console.log(`  ${engine} 旧布局夹具前 API 布局：`, JSON.stringify(await api('GET', '/api/project-layout')));
      const grouped = await api('POST', '/api/project-groups', { name: `层级项目组 ${engine}`, projectId: root.projectId });
      const lineageGroup = grouped.groups.find((g) => g.projectIds.includes(root.projectId));
      await api('PUT', `/api/project-groups/${lineageGroup.id}`, { collapsed: true });
      for (const ws of [root, child, grand]) await api('PUT', `/api/workspaces/${ws.id}/pin`, { pinned: true });
      console.log(`  ${engine} 固定后 API 布局：`, JSON.stringify(await api('GET', '/api/project-layout')));
      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}&lineage-layout=1` });
      await until(`document.documentElement.dataset.ready === '1' && document.querySelectorAll('.pinned-ws-row').length === 3`, '项目与固定区就绪', 35000).catch(async (e) => {
        const [layout, pageState] = await Promise.allSettled([
          api('GET', '/api/project-layout'),
          ev(`({ ready: document.documentElement.dataset.ready, layout: window.__loom?.app.projectLayout,
            pinned: [...document.querySelectorAll('.pinned-ws-row')].map((e) => e.dataset.id),
            groups: [...document.querySelectorAll('.project-group-row')].map((e) => e.dataset.id) })`),
        ]);
        console.error(`  ${engine} 项目/固定失败状态：`, JSON.stringify({ layout, page: pageState }));
        throw e;
      });
      const layout = await api('GET', '/api/project-layout');
      ok(JSON.stringify(layout.pinnedWorkspaces) === JSON.stringify([root.id, child.id, grand.id]) && layout.groups.some((g) => g.id === lineageGroup.id && g.collapsed && g.projectIds.includes(root.projectId)), '旧折叠组数据与三个固定项经 API 读回');
      const projectRow = `.t-row[data-id="project:${root.projectId}"]`;
      ok(await ev(`!document.querySelector('.project-group-row') && ${q(projectRow)}.getAttribute('aria-level') === '1'`), '旧折叠组不生成组行，项目直接位于第一层');
      ok(await ev(`${q(row(root.id))}.getAttribute('aria-level') === '2' && ${q(row(child.id))}.getAttribute('aria-level') === '3' && ${q(row(grand.id))}.getAttribute('aria-level') === '4'`), '项目下父子工作区保持二三四层，旧组收起不隐藏项目');
      ok(await ev(`${q(pinnedRow(root.id))}.dataset.lineageDepth === '0' && ${q(pinnedRow(child.id))}.dataset.lineageDepth === '1' && ${q(pinnedRow(grand.id))}.dataset.lineageDepth === '2'`), '固定区 root/child/grand 保持三级缩进');
      ok(await ev(`!${q(pinnedRow(other.id))} && !${q(pinnedRow(free.id))}`), '未固定子级与独立工作区不混入固定区');
      await ev(`${q(pinnedRow(root.id))}.focus()`);
      await key('ArrowLeft');
      await until(`!${q(pinnedRow(child.id))} && !${q(pinnedRow(grand.id))} && !${q(row(child.id))} && !${q(row(grand.id))}`, '固定区折叠同步隐藏固定和原项目后代');
      await ev(`${q(pinnedRow(root.id))}.focus()`);
      await key('ArrowRight');
      await until(`!!${q(pinnedRow(child.id))} && !!${q(pinnedRow(grand.id))} && !!${q(row(child.id))} && !!${q(row(grand.id))}`, '固定区展开同步恢复两个区域');
      await ev(`${q(projectRow)}.focus()`);
      await key('ArrowLeft');
      await until(`!${q(row(root.id))} && !!${q(pinnedRow(root.id))} && !!${q(pinnedRow(child.id))}`, '折叠项目不影响固定区');
      await ev(`${q(projectRow)}.focus()`);
      await key('ArrowRight');
      await until(`!!${q(row(root.id))} && !!${q(row(child.id))} && !!${q(row(grand.id))}`, '展开项目恢复工作区层级行');
      ok(JSON.stringify((await api('GET', '/api/project-layout')).groups) === JSON.stringify(layout.groups), '项目展开收起保持旧组数据不变');
      await shot('project-pinned-lineage');

      // Direct parent navigation and the direct-children dialog both switch workspaces.
      await openMenu(grand.id);
      await clickText('打开父工作区');
      await until(`${q(row(child.id))}.getAttribute('aria-selected') === 'true'`, '打开直接父工作区');
      await openMenu(root.id);
      await clickText('列出子工作区');
      await until(`!!document.querySelector('.dialog[aria-labelledby] .session-list')`, '子工作区列表');
      const listed = await ev(`[...document.querySelectorAll('.dialog .session-row .nm')].map((e) => e.textContent)`);
      ok(listed.includes(child.name) && listed.includes(other.name) && !listed.includes(grand.name), '子工作区列表只列直接子级');
      await click(`[...document.querySelectorAll('.dialog .session-row')].find((e) => e.textContent.includes(${JSON.stringify(child.name)}))`, '打开列表中的子工作区');
      await until(`${q(row(child.id))}.getAttribute('aria-selected') === 'true'`, '从子工作区列表跳转');

      // Details names both directions and keeps native-overlay registration.
      await openMenu(child.id);
      await clickText('工作区详情…');
      await until(`!!document.querySelector('.ws-details-pop[data-native-overlay] .ws-lineage-details')`, '详情父子区域');
      ok(await ev(`document.querySelector('.ws-details-pop .ws-lineage-open-parent')?.textContent.includes(${JSON.stringify(root.name)})`), '详情显示父工作区');
      ok(await ev(`[...document.querySelectorAll('.ws-details-pop .ws-lineage-open-child')].some((e) => e.textContent.includes(${JSON.stringify(grand.name)}))`), '详情显示直接子工作区');
      await click(`document.querySelector('.ws-details-pop .ws-lineage-open-parent')`, '详情打开父工作区');
      await until(`${q(row(root.id))}.getAttribute('aria-selected') === 'true' && !document.querySelector('.ws-details-pop')`, '详情父级按钮导航并关闭弹层');

      // Delete confirmation names every direct child. Only their parent links clear.
      await openMenu(root.id);
      await clickText('删除工作区…');
      await until(`!!document.querySelector('.dialog .btn.danger')`, '删除确认');
      const confirmation = await ev(`document.querySelector('.dialog .body').textContent`);
      ok(confirmation.includes(child.name) && confirmation.includes(other.name) && confirmation.includes('不会级联删除'), '删除确认列出直接子工作区并说明不级联删除');
      await click(`document.querySelector('.dialog .btn.danger')`, '确认删除父工作区');
      await until(`!${q(row(root.id))} && ${depth(child.id)} === '0' && ${depth(grand.id)} === '1' && ${depth(other.id)} === '0'`, '删除后层级重投影');
      ok(await parentOf(child.id) === '' && await parentOf(other.id) === '' && await parentOf(grand.id) === child.id, '删除父级仅清空直接子级，孙级关系保留');

      const backups = await api('GET', '/api/workspaces/deleted');
      const backup = backups.find((b) => b.id === root.id);
      ok(!!backup, '父工作区删除备份存在');
      const restored = await api('POST', `/api/workspaces/deleted/${encodeURIComponent(backup.name)}/restore`);
      ok(restored.workspace.id === root.id && restored.workspace.parentId === '', '父工作区随备份恢复且自己的父级正确');
      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1' && !!${q(row(root.id))}`, '恢复后页面重载', 35000);
      ok(await parentOf(child.id) === '' && await parentOf(other.id) === '', '恢复父工作区不会擅自重新挂回已断开的子级');
      // Both engines share this private daemon. Restore only this scenario's
      // layout: deleting root removed its pin, while child/grand stayed pinned.
      for (const ws of [root, child, grand]) await api('PUT', `/api/workspaces/${ws.id}/pin`, { pinned: false });
      await api('DELETE', `/api/project-groups/${lineageGroup.id}`);
      console.log(`  ✓ ${engine}：${results.length} 项断言`);
    } finally {
      try { await browser?.close?.(); }
      catch (e) { errors.push(`[${engine}] browser cleanup: ${e.stack || e.message}`); }
    }
  }
  if (errors.length) throw new Error('页面错误：\n' + errors.join('\n'));
} catch (e) {
  failed = e;
  console.error('✗', e.stack || e.message);
  if (errors.length) console.error('页面异常：\n' + errors.join('\n'));
} finally {
  const owned = recordOwned(runtime.env);
  try {
    await disposeAll([
      () => runtime.close(),
      () => {
        // close removes HOME, so inspect captured kernel identities directly;
        // rebuilding an environment selector after its directory is gone fails.
        const remaining = [...owned.values()].filter((identity) => {
          const current = processIdentity(identity.pid);
          return current?.uid === identity.uid && current.start === identity.start && current.boot === identity.boot;
        });
        if (remaining.length) throw new Error(`runtime.close 后仍有本场景进程：${remaining.map((p) => p.pid)}`);
      },
      () => finishResources(),
    ]);
  } catch (e) {
    failed ||= e;
    console.error('清理失败：', e.stack || e.message);
  }
  console.log(failed ? 'E2E（父子工作区）失败' : 'E2E（父子工作区）通过');
  process.exitCode = failed ? 1 : 0;
}
