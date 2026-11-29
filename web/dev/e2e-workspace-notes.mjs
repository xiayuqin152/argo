#!/usr/bin/env node
// WN E2E: 「工作区详情」——Markdown 备注 + 需求/MR/文档链接。真实私有 loomd +
// 假 extcli（绝不碰真实 Codebase），Playwright Chromium / WebKit。
// 覆盖：
//   - 侧栏工作区菜单「工作区详情…」打开贴入口的弹层（不是屏幕中间模态）；
//   - 备注：编辑、保存、按 file-markdown.js 渲染、侧栏出现备注标记、API 读回；
//   - 链接：添加需求/MR/文档，内部 MR 复用侧栏徽标状态（检查失败→红色），
//     点开走现有 MR 详情；移除；非法链接留在弹层里报错；
//   - 不新增请求风暴：每次打开每个 MR 链接最多一次 `codebase mr get`，停留、
//     重新打开（30 秒缓存内）都不再读；
//   - 重载后仍在；总览分组头与卡片菜单的入口；删除工作区后 404，恢复备份后
//     备注与链接原样回来；
//   - Agent 并发写入触发 409，页面可载入最新或明确覆盖，链接共用 revision；
//   - A 的迟到读取不会写进 B，B 保存的仍是自己的备注。
// 私有 HOME/XDG、随机回环端口、只跑假 CLI。
//
//   node web/dev/e2e-workspace-notes.mjs [--engine chromium|webkit|both] [--loomd <path>] [--shots <dir>]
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
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-workspace-notes'));
fs.mkdirSync(SHOTS, { recursive: true });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const runtime = await startExtRuntime(argv);
const { roots, fake, info, base: BASE } = runtime;
const AUTH = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json', Origin: BASE };
const api = async (method, p, body, ifMatch = '') => {
  const r = await fetch(BASE + p, { method, headers: { ...AUTH, ...(ifMatch ? { 'If-Match': ifMatch } : {}) }, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};
const apiStatus = async (p) => {
  const r = await fetch(BASE + p, { headers: AUTH });
  await r.text();
  return r.status;
};

const NOTE = '# 结账改造\n\n- 等 **SCM** 合并\n- 需求与文档见链接';
const MR_URL = 'https://code.example.com/demo/svc-api/merge_requests/11';
const MR_READS = () => fake.calls().filter((a) => a.join(' ').includes('codebase mr get')).length;

let failed = null;
const errors = [];
try {
  // Internal MR badges need the adapter switch on (the fixture's extcli is fake).
  await runtime.pageApi('POST', '/api/ext/example/switch', { ext: true });
  const fixture = (p, body, method) => api(method || 'POST', p, body);

  for (const engine of ENGINES) {
    // Each engine gets its own workspace: the note and links are server state,
    // so the second engine must not inherit the first one's scenario.
    const wsView = await createProjectFixture(fixture, `结账需求 · ${engine}`, [roots.api, roots.apiWt], { focus: [roots.api, roots.apiWt] });
    const wsId = wsView.id;
    const results = [];
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); results.push(msg); console.log('  ✓', msg); };
    let browser = null;
    let expectedHttpErrors = false;
    try {
      browser = await launchEngine(engine);
      const page = await browser.connect();
      page.on('Runtime.exceptionThrown', (p) => errors.push(`[${engine}] exception: ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
      await page.send('Runtime.enable');
      await page.send('Page.enable');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
      await page.send('Page.addScriptToEvaluateOnNewDocument', {
        source: `(() => {
          window.__opened = [];
          window.open = (u) => { window.__opened.push(String(u)); return null; };
          localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(wsId))});
        })();`,
      });
      const ev = (js) => page.evaluate(js);
      const until = async (js, msg, timeout = 20000) => {
        const t0 = Date.now();
        let last;
        while (Date.now() - t0 < timeout) {
          try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
          await sleep(100);
        }
        throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
      };
      const shot = async (name) => {
        const r = await page.send('Page.captureScreenshot', { format: 'png' });
        const file = path.join(SHOTS, `${engine}-${name}.png`);
        fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
        console.log('  📷', file);
      };
      const VK = { Tab: 9, Enter: 13, Escape: 27, ArrowDown: 40, ArrowUp: 38, ArrowLeft: 37, ArrowRight: 39, ' ': 32 };
      async function key(k) {
        const code = k === ' ' ? 'Space' : (/^[a-z]$/i.test(k) ? 'Key' + k.toUpperCase() : k);
        const vk = VK[k] ?? k.toUpperCase().charCodeAt(0);
        const base = { key: k, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers: 0 };
        const text = k === 'Enter' ? '\r' : k === ' ' ? ' ' : (k.length === 1 ? k : undefined);
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyDown', text });
        await page.send('Input.dispatchKeyEvent', { ...base, type: 'keyUp' });
        await sleep(80);
      }
      const click = async (js, what = js) => {
        const done = await ev(`(() => { const e = ${js}; if (!e) return false; e.click(); return true; })()`);
        if (!done) throw new Error('找不到元素：' + what);
        await sleep(120);
      };
      const clickText = async (sel, text) => {
        const done = await ev(`(() => { const e = [...document.querySelectorAll(${JSON.stringify(sel)})].find((x) => (x.textContent || '').includes(${JSON.stringify(text)})); if (!e) return false; e.click(); return true; })()`);
        if (!done) throw new Error(`菜单项不存在：${text}`);
        await sleep(150);
      };
      const fill = async (label, value) => {
        const done = await ev(`(() => { const i = document.querySelector('.ws-details-pop [aria-label=${JSON.stringify(label)}]'); if (!i) return false; i.value = ${JSON.stringify(value)}; i.dispatchEvent(new Event('input', { bubbles: true })); i.dispatchEvent(new Event('change', { bubbles: true })); return true; })()`);
        if (!done) throw new Error('找不到输入框：' + label);
        await sleep(60);
      };
      const pop = `document.querySelector('.ws-details-pop')`;
      const row = `.t-row[data-id="ws:${wsId}"]`;
      const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
      const openWorkspaceRow = async (rowSelector) => {
        await until(`!!${q(rowSelector + ' .row-more')}`, '侧栏工作区行');
        await click(q(rowSelector + ' .row-more'), '工作区菜单按钮');
        await until(`!!document.querySelector('.menu')`, '工作区菜单打开');
        await clickText('.menu [role="menuitem"]', '工作区详情');
        await until(`!!${pop}`, '工作区详情弹层');
      };
      const openFromSidebar = () => openWorkspaceRow(row);

      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1' && document.documentElement.dataset.ext === 'on'`, '页面就绪且 ext 打开', 30000);
      await until(`!!${q(row)}`, '侧栏画出工作区行');

      // 1. 入口：贴入口的弹层，不是屏幕中间模态。
      await openFromSidebar();
      const box = await ev(`(() => { const r = ${pop}.getBoundingClientRect(); return { left: r.left, top: r.top, right: r.right, width: r.width, center: r.left + r.width / 2 }; })()`);
      ok(await ev(`!document.querySelector('.dialog')`), '打开的是弹层，没有屏幕中间模态');
      ok(box.left < 420 && box.top > 0, '弹层贴在侧栏入口旁（left=' + Math.round(box.left) + '）');
      ok(Math.abs(box.center - 640) > 100, '弹层没有居中');
      ok(await ev(`${pop}.textContent.includes(${JSON.stringify('结账需求')})`), '弹层标题带工作区名');

      // 2. 备注：编辑、保存、Markdown 渲染。
      ok(await ev(`${pop}.textContent.includes('还没有备注')`), '新工作区先给一句空备注提示');
      await click(`${pop}.querySelector('.ws-notes-edit-btn')`, '编辑备注');
      await until(`${pop}.querySelector('.ws-notes-edit').hidden === false`, '备注编辑框出现');
      await fill('工作区备注（Markdown）', NOTE);
      await click(`${pop}.querySelector('.ws-notes-edit .btn.primary')`, '保存备注');
      await until(`${pop}.querySelector('.ws-notes-edit').hidden === true && !!${pop}.querySelector('.ws-notes-md .fmd-h1')`, '备注保存并渲染');
      ok(await ev(`${pop}.querySelector('.ws-notes-md .fmd-h1')?.textContent === '结账改造' && !!${pop}.querySelector('.ws-notes-md strong')`), '备注按 Markdown 渲染（标题与加粗）');
      ok((await api('GET', `/api/workspaces/${wsId}/notes`)).text === NOTE, '备注存进 loomd');
      await until(`!!${q(row + ' .ws-detail-mark')}`, '侧栏出现备注标记');
      ok((await ev(`${q(row + ' .ws-detail-mark')}.title`)) === '有备注', '侧栏标记写明有备注');
      await shot('details-note');

      // 3. 链接：内部 MR 复用徽标状态；每次打开最多读一次。
      await click(`${pop}.querySelector('.ws-link-add-toggle')`, '添加链接');
      await until(`${pop}.querySelector('.ws-link-form').hidden === false`, '链接表单出现');
      await fill('链接类型', 'mr');
      await fill('链接标题', '账单 MR 汇总');
      await fill('链接地址', MR_URL);
      const readsBefore = MR_READS();
      await click(`${pop}.querySelector('.ws-link-form .btn.primary')`, '添加 MR 链接');
      await until(`!!${pop}.querySelector('.ws-link[data-kind="mr"]')`, 'MR 链接行出现');
      await until(`!!${pop}.querySelector('.ws-link[data-kind="mr"] .ws-link-state')`, 'MR 徽标读到状态', 30000);
      ok(await ev(`${pop}.querySelector('.ws-link[data-kind="mr"] .ws-link-state').dataset.tone === 'failed'`), '内部 MR 复用徽标状态（检查失败）');
      // The loomd-side read cache can already hold this MR (the other engine
      // read it moments ago), so at most one new extcli read is the bound.
      ok(MR_READS() - readsBefore <= 1, '添加一条内部 MR 链接最多读一次 MR');
      await shot('details-mr');

      // 停留不轮询；缓存期内重新打开也不再读。
      const readsAfterBadge = MR_READS();
      await sleep(2200);
      ok(MR_READS() === readsAfterBadge, '弹层停留不轮询 MR');
      await key('Escape');
      ok(await ev(`!${pop}`), 'Esc 关闭弹层');
      await openFromSidebar();
      await until(`!!${pop}.querySelector('.ws-link[data-kind="mr"] .ws-link-state')`, '重开后徽标仍在');
      ok(MR_READS() === readsAfterBadge, '缓存期内重新打开不新增 MR 请求');

      // 4. 需求与文档链接；非法链接留在弹层里报错、不发写请求。
      const addLink = async (kind, title, url) => {
        const label = kind === 'requirement' ? '需求' : kind === 'mr' ? 'MR' : '文档';
        await click(`${pop}.querySelector('.ws-link-add-toggle')`, '添加链接');
        await until(`${pop}.querySelector('.ws-link-form').hidden === false`, '链接表单出现');
        await fill('链接类型', kind);
        await fill('链接标题', title);
        await fill('链接地址', url);
        await click(`${pop}.querySelector('.ws-link-form .btn.primary')`, '提交链接');
        await until(`[...${pop}.querySelectorAll('.ws-link-kind')].some((e) => e.textContent === ${JSON.stringify(label)} && e.closest('.ws-link').textContent.includes(${JSON.stringify(title)}))`, '链接行出现');
      };
      await addLink('requirement', '账单 PRD', 'https://examplecorp.docs.example.com/docx/prd-7001');
      await addLink('doc', '技术方案', 'https://examplecorp.docs.example.com/docx/tech-7001');
      ok(await ev(`[...${pop}.querySelectorAll('.ws-link')].length === 3`), '需求、MR、文档三条链接都在');
      ok(MR_READS() === readsAfterBadge, '添加非 MR 链接不读 MR');
      // A visibly invalid URL is refused in the popover, with no request.
      await click(`${pop}.querySelector('.ws-link-add-toggle')`, '添加链接');
      await fill('链接类型', 'doc');
      await fill('链接标题', '坏链接');
      await fill('链接地址', 'ftp://example.com/x');
      await click(`${pop}.querySelector('.ws-link-form .btn.primary')`, '提交坏链接');
      ok(await ev(`(${pop}.querySelector('.ws-link-form .error-text')?.textContent || '').includes('http(s)')`), '非法链接在弹层里报错');
      ok((await api('GET', `/api/workspaces/${wsId}/links`)).links.length === 3, '非法链接没有写入');
      await click(`${pop}.querySelector('.ws-link-form .btn:not(.primary)')`, '取消添链接');
      await shot('details-links');

      // 5. 重载后仍在。
      await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
      await until(`document.documentElement.dataset.ready === '1'`, '重载后页面就绪', 30000);
      await until(`!!${q(row)}`, '重载后侧栏行');
      await openFromSidebar();
      await until(`!!${pop}.querySelector('.ws-notes-md .fmd-h1')`, '重载后备注');
      ok(await ev(`${pop}.querySelectorAll('.ws-link').length === 3 && ${pop}.textContent.includes('技术方案')`), '重载后备注与三条链接都在');
      await key('Escape');

      // 6. 移除链接。
      await openFromSidebar();
      await click(`${pop}.querySelector('.ws-link[data-kind="doc"] .ws-link-remove')`, '移除文档链接');
      await until(`[...${pop}.querySelectorAll('.ws-link')].length === 2`, '文档链接移除');
      ok((await api('GET', `/api/workspaces/${wsId}/links`)).links.length === 2, '移除写进 loomd');
      await key('Escape');

      // 7. 总览：分组头「详情」与卡片菜单「工作区详情…」。
      await api('POST', '/api/agents', { ws: wsId, cwd: roots.api, context: 'root:' + roots.api, profile: 'FakeAgent' });
      await ev(`window.loom.command('overview')`);
      await until(`document.querySelectorAll('#overview .ov-card').length > 0 && !!document.querySelector('#overview .ov-ws-detail')`, '总览分组头出现详情入口', 30000);
      await click(`document.querySelector('#overview .ov-ws-detail')`, '总览详情入口');
      await until(`!!${pop}`, '总览入口打开弹层');
      ok(await ev(`!document.querySelector('.dialog')`), '总览入口同样不是屏幕中间模态');
      await shot('details-overview');
      await key('Escape');
      await ev(`(() => { const c = document.querySelector('#overview .ov-card'); const r = c.getBoundingClientRect(); c.dispatchEvent(new MouseEvent('contextmenu', { bubbles: true, clientX: r.left + 10, clientY: r.top + 10 })); return true; })()`);
      await until(`!!document.querySelector('.menu')`, '卡片菜单打开');
      await clickText('.menu [role="menuitem"]', '工作区详情');
      await until(`!!${pop}`, '卡片菜单打开弹层');
      await key('Escape');
      await ev(`window.loom.command('overview')`);
      await sleep(200);

      // 8. 删除工作区后详情 404；恢复备份后原样回来。
      expectedHttpErrors = true;
      const deleted = await api('DELETE', `/api/workspaces/${wsId}?close=1`);
      ok((await apiStatus(`/api/workspaces/${wsId}/notes`)) === 404, '删除工作区后备注 404');
      await api('POST', `/api/workspaces/deleted/${encodeURIComponent(deleted.backup)}/restore`, {});
      ok((await api('GET', `/api/workspaces/${wsId}/notes`)).text === NOTE, '恢复备份后备注原样回来');
      const restoredLinks = (await api('GET', `/api/workspaces/${wsId}/links`)).links;
      ok(restoredLinks.length === 2 && restoredLinks.some((l) => l.kind === 'mr' && l.title === '账单 MR 汇总'), '恢复备份后链接原样回来');
      expectedHttpErrors = false;

      // 9. 用户编辑期间 Agent 写入：旧 revision 保存必须 409，草稿保留，
      // 「载入最新」明确放弃草稿并显示 Agent 的当前内容。
      await openFromSidebar();
      await until(`!!${pop}.querySelector('.ws-notes-md .fmd-h1')`, '恢复后的备注弹层');
      await click(`${pop}.querySelector('.ws-notes-edit-btn')`, '编辑恢复后的备注');
      await fill('工作区备注（Markdown）', '页面草稿：不能静默丢失');
      const beforeAgentSave = await api('GET', `/api/workspaces/${wsId}/notes`);
      await api('PUT', `/api/workspaces/${wsId}/notes`, { text: 'Agent 并发更新' }, beforeAgentSave.revision);
      await click(`${pop}.querySelector('.ws-notes-edit .btn.primary')`, '保存旧 revision');
      await until(`!!${pop}.querySelector('.ws-conflict-latest')`, '备注冲突选择出现');
      ok(await ev(`${pop}.querySelector('.ws-notes-input').value === '页面草稿：不能静默丢失'`), '409 后页面草稿仍在');
      await click(`${pop}.querySelector('.ws-conflict-latest')`, '载入最新备注');
      await until(`${pop}.querySelector('.ws-notes-view')?.textContent.includes('Agent 并发更新')`, '页面载入 Agent 最新备注');
      ok((await api('GET', `/api/workspaces/${wsId}/notes`)).text === 'Agent 并发更新', '载入最新没有覆盖 Agent 更新');

      // 10. 链接与备注共用 revision：外部加链接后，旧弹层移除需求链接
      // 冲突；只有点「覆盖」才以 If-Match: * 删除目标并保留外部新链接。
      const beforeAgentLink = await api('GET', `/api/workspaces/${wsId}/links`);
      await api('POST', `/api/workspaces/${wsId}/links`, { kind: 'doc', title: 'Agent 并发文档', url: 'https://example.com/agent-doc' }, beforeAgentLink.revision);
      await click(`${pop}.querySelector('.ws-link[data-kind="requirement"] .ws-link-remove')`, '旧弹层移除需求链接');
      await until(`!!${pop}.querySelector('.ws-conflict-overwrite')`, '链接冲突选择出现');
      await click(`${pop}.querySelector('.ws-conflict-overwrite')`, '明确覆盖并移除需求链接');
      await until(`!${pop}.querySelector('.ws-link[data-kind="requirement"]') && [...${pop}.querySelectorAll('.ws-link-title')].some((e) => e.textContent === 'Agent 并发文档')`, '覆盖后目标移除且 Agent 链接保留');
      const afterForcedRemove = await api('GET', `/api/workspaces/${wsId}/links`);
      ok(!afterForcedRemove.links.some((l) => l.kind === 'requirement') && afterForcedRemove.links.some((l) => l.title === 'Agent 并发文档'), '链接覆盖没有回滚外部新增内容');
      await key('Escape');

      // 11. A 的读取挂起时打开 B，再释放 A：真实模块、真实 loomd、真实
      // Chromium 下，A 的备注/链接不能进入 B，更不能从 B 的编辑器保存回去。
      const raceView = await createProjectFixture(fixture, `竞态工作区 B · ${engine}`, [roots.api], { focus: [roots.api] });
      const openRace = async (id, name) => {
        await ev(`(async () => {
          const { activeHostID } = await import('/js/host-client.js');
          const wn = await import('/js/workspace-notes.js');
          return wn.openWorkspaceDetails({ id: ${JSON.stringify(id)}, name: ${JSON.stringify(name)}, hostID: activeHostID() }, { x: 40, y: 40 });
        })()`);
        await until(`!!${pop}`, '竞态工作区弹层 ' + id);
      };
      await ev(`(() => {
        const original = window.fetch;
        const target = ${JSON.stringify(wsId)};
        window.__raceOriginalFetch = original;
        window.__raceHeld = [];
        window.fetch = (input, init = {}) => {
          const url = String(input);
          const method = (init.method || 'GET').toUpperCase();
          if (method === 'GET' && (url.endsWith('/api/workspaces/' + target + '/notes') || url.endsWith('/api/workspaces/' + target + '/links'))) {
            return new Promise((resolve, reject) => window.__raceHeld.push(() => original(input, init).then(resolve, reject)));
          }
          return original(input, init);
        };
        return true;
      })()`);
      await openRace(wsId, `结账需求 · ${engine}`);
      await until(`window.__raceHeld.length === 2`, 'A 的备注与链接读取都被挂起');
      await openRace(raceView.id, `竞态工作区 B · ${engine}`);
      await until(`${pop}.textContent.includes(${JSON.stringify('竞态工作区 B')}) && ${pop}.textContent.includes('还没有备注')`, 'B 已完成自己的读取');
      await ev(`(() => { const held = window.__raceHeld.splice(0); for (const release of held) release(); return held.length; })()`);
      await sleep(500);
      ok(await ev(`${pop}.textContent.includes(${JSON.stringify('竞态工作区 B')}) && ${pop}.textContent.includes('还没有备注') && !${pop}.textContent.includes('Agent 并发更新')`), 'A 的迟到备注没有写进 B');
      ok(await ev(`${pop}.querySelectorAll('.ws-link').length === 0`), 'A 的迟到链接没有写进 B');
      await click(`${pop}.querySelector('.ws-notes-edit-btn')`, '编辑 B 自己的备注');
      await fill('工作区备注（Markdown）', 'B 自己的备注');
      await click(`${pop}.querySelector('.ws-notes-edit .btn.primary')`, '保存 B 自己的备注');
      await until(`${pop}.querySelector('.ws-notes-view')?.textContent.includes('B 自己的备注')`, 'B 保存完成');
      ok((await api('GET', `/api/workspaces/${raceView.id}/notes`)).text === 'B 自己的备注', 'B 保存的是自己的内容');
      ok((await api('GET', `/api/workspaces/${wsId}/notes`)).text === 'Agent 并发更新', 'A 的内容没有被 B 的保存改动');
      await ev(`window.fetch = window.__raceOriginalFetch; delete window.__raceHeld; delete window.__raceOriginalFetch; true`);

      console.log(`  ✓ ${engine}：${results.length} 项断言`);
    } finally {
      await browser?.close?.();
    }
  }
  if (errors.length) throw new Error('页面错误：\n' + errors.join('\n'));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  await runtime.close();
  console.log(failed ? 'E2E（工作区详情）失败' : 'E2E（工作区详情）通过');
  process.exit(failed ? 1 : 0);
}
