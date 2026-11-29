#!/usr/bin/env node
// Non-Git worktree cleanup protection, against a real private loomd and its
// actual VS Code bridge socket. Chromium + WebKit drive the same review UI.
//   node web/dev/e2e-cleanup-protection.mjs [--engine chromium|webkit|both] [--shots DIR] [--loomd PATH]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { startExtRuntime } from './ext-runtime.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { launchEngine } from './page-engine.mjs';
import { opt } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const engines = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!engines.every((e) => ['chromium', 'webkit'].includes(e))) throw new Error('--engine 需要 chromium|webkit|both');
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-cleanup-protection'));
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

for (const engine of engines) {
  const runtime = await startExtRuntime(argv);
  const { roots, fake, api, pageApi, base, info } = runtime;
  const git = (cwd, ...args) => {
    const r = spawnSync('git', ['-C', cwd, ...args], { env: {
      ...runtime.env,
      GIT_AUTHOR_NAME: 'fixture', GIT_AUTHOR_EMAIL: 'fixture@invalid',
      GIT_COMMITTER_NAME: 'fixture', GIT_COMMITTER_EMAIL: 'fixture@invalid',
    }, encoding: 'utf8' });
    if (r.status !== 0) throw new Error(`git ${args.join(' ')}: ${r.stderr}`);
    return r.stdout.trim();
  };
  let browser = null;
  const errors = [];
  const removeRequests = [];
  try {
    await pageApi('POST', '/api/ext/example/switch', { ext: true });
    await pageApi('POST', '/api/ext/example/switch', { tracker: true });
    const fixture = (p, body, method) => api(method || 'POST', p, body);
    const ws = await createProjectFixture(fixture, '清理保护验收', [roots.api], { focus: [roots.api] });
    await api('POST', `/api/workspaces/${ws.id}/tasks`, { name: 'cleanup-task', repos: [roots.api], base: 'master' });
    const protectedWT = path.join(path.dirname(roots.api), 'worktrees', 'cleanup-task');
    for (let i = 0; i < 100 && !fs.existsSync(protectedWT); i++) await sleep(50);
    if (!fs.existsSync(protectedWT)) throw new Error('任务工作树未创建');
    const plain = path.join(path.dirname(roots.api), 'worktrees', 'cleanup-plain');
    const moved = path.join(path.dirname(roots.api), 'worktrees', 'cleanup-moved');
    git(roots.api, 'worktree', 'add', '-q', '-b', 'cleanup-plain', plain);
    git(roots.api, 'worktree', 'add', '-q', '-b', 'cleanup-moved', moved);
    const projectID = (await api('GET', '/api/projects')).find((p) => p.name === '清理保护验收').id;
    for (const p of [plain, moved]) await api('POST', `/api/projects/${projectID}/roots`, { path: p });
    await api('POST', '/api/ext/example/tracker/bind', { ws: ws.id, task: 'cleanup-task', project: 'TTMP', id: '42', name: '清理保护需求' });
    await api('POST', '/api/review/notes', { ws: ws.id, repo: protectedWT, path: 'README.md', startLine: 1, endLine: 1, body: '还没发给 Agent 的评论' });
    fake.patch((state) => {
      const merged = state.mrs.find((m) => m.Number === 11);
      merged.Status = 'merged';
      state.mrs.push({
        Id: 'cleanup-mr-77', Number: 77, Status: 'open', SourceBranchName: 'cleanup-task', TargetBranchName: 'master',
        Title: 'feat: 清理保护', CreatedBy: { Id: '1', Username: 'loom', DisplayName: { Content: '织机' } },
        URL: 'https://code.example.com/demo/svc-api/merge_requests/77', TargetRepository: { Path: 'demo/svc-api' },
        CheckRunSummaryStatus: 'passed', ReviewStatus: null, Reviewers: null, Draft: false,
        UpdatedAt: '2026-11-10T08:00:00Z', MergeInProgress: false, MergeError: '', _reviewer: false,
      });
    });

    browser = await launchEngine(engine);
    const page = await browser.connect();
    const recordRequest = (url, method, body) => {
      if (method === 'POST' && /\/worktrees\/remove$/.test(new URL(url).pathname)) removeRequests.push(JSON.parse(body));
    };
    if (engine === 'webkit') browser.browser.contexts()[0].pages()[0].on('request', (r) => recordRequest(r.url(), r.method(), r.postData()));
    else {
      page.on('Network.requestWillBeSent', ({ request: r }) => recordRequest(r.url, r.method, r.postData));
      await page.send('Network.enable');
    }
    page.on('Runtime.exceptionThrown', (p) => errors.push(`[${engine}] ` + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
    await page.send('Runtime.enable');
    await page.send('Page.enable');
    await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
    const ev = (js) => page.evaluate(js);
    const until = async (js, msg, timeout = 20000) => {
      const t0 = Date.now(); let last;
      while (Date.now() - t0 < timeout) {
        try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(80);
      }
      throw new Error(`等待超时：${msg}（最后：${JSON.stringify(last)}）`);
    };
    const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log(`  ✓ [${engine}] ${msg}`); };
    const shot = async (name) => {
      const r = await page.send('Page.captureScreenshot', { format: 'png' });
      const file = path.join(SHOTS, `${engine}-${name}.png`);
      fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
      console.log('  📷', file);
    };
    await page.send('Page.navigate', { url: `${base}/?t=${info.token}` });
    await until(`document.documentElement?.dataset.ready === "1" && window.__loom`, '页面就绪');
    await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, ${JSON.stringify('root:' + protectedWT)})`);
    await sleep(300);
    // Saved, ended terminal context + the logical editor tab are existing page
    // data. No live terminal is created, so Running does not mask this facet.
    await ev(`(() => {
      const ctx = ${JSON.stringify('root:' + protectedWT)}, root = ${JSON.stringify(protectedWT)};
      __loom.app.ui.ctx = ctx;
      __loom.app.ui.contexts[ctx] = { tabs: [{ id: 'ended-terminal', tree: { k: 'agent-session', id: 'ended-session' }, focus: 'ended-session' }], active: 'ended-terminal', lastRoot: root };
      __loom.app.ui.editorTabs = { tabs: [{ id: 'cleanup-editor', title: 'cleanup-task', context: ctx, roots: [root] }], active: 'cleanup-editor', manual: true };
      __loom.app.ui.codeHidden = false;
      __loom.app.settings.rightPanel = 'editor';
      import('/js/util.js').then(({ bus }) => bus.emit('editor-show', { ctx, root }));
    })()`);
    const scope = await until(`(() => {
      const f = [...document.querySelectorAll('.code-frame')].find((f) => !f.hidden && f.dataset.ctx === ${JSON.stringify('root:' + protectedWT)});
      const src = f?.querySelector('iframe')?.src;
      return src && new URL(src).searchParams.get('workspace');
    })()`, '实际编辑器 iframe scope').catch(async (e) => {
      console.error(await ev(`(async()=>({ caps: (await import('/js/caps.js')).boot, roots: __loom.app.ws?.roots, ctx: __loom.app.ui.ctx, hidden: __loom.app.ui.codeHidden, frames: [...document.querySelectorAll('.code-frame')].map((f) => ({ ctx: f.dataset.ctx, hidden: f.hidden, html: f.innerHTML.slice(0, 300) })) }))()`));
      throw e;
    });
    await runtime.connectBridge(ws.id, protectedWT, scope);
    const answered = new Set();
    const statusTimer = setInterval(() => {
      for (const m of runtime.bridgeLog) {
        if (m.type !== 'editor_status' || m.id === undefined || answered.has(m.id)) continue;
        answered.add(m.id);
        runtime.sendBridge({ id: m.id, result: {
          dirty: 1,
          dirtyFiles: [{ path: protectedWT + '/README.md', label: 'README.md', active: true, dirty: true }],
          recentFiles: [{ path: protectedWT + '/README.md', label: 'README.md', active: true, dirty: true }],
        } });
      }
    }, 5);
    try {
      await until(`window.__cleanupBadge !== undefined || (async()=>{const m=await import('/js/ext/mr.js');window.__mr=m;window.__cleanupBadge=!!m.badgeForPath(${JSON.stringify(protectedWT)})?.mr;return window.__cleanupBadge})()`, '预读侧栏 MR 徽标');
      await ev(`window.__mr.refreshBadges()`);
      await until(`window.__mr.badgeForPath(${JSON.stringify(protectedWT)})?.mr?.number === 77`, 'cleanup-task 的 MR !77');
      const callsBefore = fake.calls().filter((c) => c.args?.includes('mr') && c.args?.includes('list')).length;
      await ev(`import('/js/worktrees.js').then((m) => m.openWorktrees({ projectId: ${JSON.stringify(projectID)} }))`);
      await until(`document.querySelector('.wt-table tbody tr[data-path=${JSON.stringify(protectedWT)}]')`, '工作树管理列表');
      const initial = await api('GET', `/api/worktrees?project=${encodeURIComponent(projectID)}`);
      fs.writeFileSync(path.join(SHOTS, `${engine}-initial-worktrees.json`), JSON.stringify(initial, null, 2));
      fs.writeFileSync(path.join(SHOTS, `${engine}-initial-rows.json`), JSON.stringify(await ev(`[...document.querySelectorAll('.wt-table tbody tr')].map((row) => ({ path: row.dataset.path, text: row.textContent }))`), null, 2));
      const initialFor = (p) => initial.worktrees.find((e) => e.path === p);
      const individual = [protectedWT, plain, moved, roots.apiWt].some((p) => initialFor(p).occupantsUnknown);
      await until(`document.querySelector('.wt-table tbody tr[data-path=${JSON.stringify(protectedWT)}] .wt-badge')?.textContent === ${JSON.stringify(initialFor(protectedWT).occupantsUnknown ? '占用情况未知' : '需复核')}`, '受保护行按实际占用显示复核状态');
      const rowText = await ev(`document.querySelector('.wt-table tbody tr[data-path=${JSON.stringify(protectedWT)}]')?.textContent`);
      for (const text of ['未保存的编辑器修改', '未解决审阅评论', 'Tracker 需求', '最近打开']) ok(rowText.includes(text), `列表显示保留原因：${text}`);
      const callsAfter = fake.calls().filter((c) => c.args?.includes('mr') && c.args?.includes('list')).length;
      ok(callsAfter === callsBefore, '打开清理页没有新增 Codebase MR 查询');

      const openRow = async (p) => {
        const entry = (await api('GET', `/api/worktrees?project=${encodeURIComponent(projectID)}`)).worktrees.find((e) => e.path === p);
        await ev(`document.querySelector('.wt-table tbody tr[data-path=${JSON.stringify(p)}] td.wt-actions button').click()`);
        await until(`document.querySelector('.wt-review-row[data-path=${JSON.stringify(p)}]')`, '单项显式复核 ' + path.basename(p));
        if (entry.occupantsUnknown) ok(await ev(`!!document.querySelector('.wt-review-row .wt-occupants-unknown')`), '复核明确显示实际 unknown：' + path.basename(p));
        return entry;
      };
      const cancelReview = async () => {
        await ev(`[...document.querySelectorAll('.dialog.wt-review-dialog footer button')].find((b) => b.textContent === '取消').click()`);
        await until(`!document.querySelector('.dialog.wt-review-dialog')`, '关闭复核');
      };
      const checkRequest = (entry, from) => {
        const sent = removeRequests.slice(from).find((r) => r.path === entry.path);
        ok(sent?.force === true && sent.ignoreOccupants === true && sent.fingerprint === entry.fingerprint && sent.expectedHead === entry.head,
          '复核请求携带精确 fingerprint、HEAD 和占用确认：' + path.basename(entry.path));
      };
      const removeRow = async (p) => {
        const entry = await openRow(p), from = removeRequests.length;
        await ev(`document.querySelector('.dialog.wt-review-dialog footer .danger').click()`);
        await until(`!document.querySelector('.dialog.wt-review-dialog') && !document.querySelector('.wt-table tbody tr[data-path=${JSON.stringify(p)}]')`, '显式复核删除后刷新');
        checkRequest(entry, from);
      };
      if (individual) {
        ok([protectedWT, plain, moved, roots.apiWt].every((p) => !initialFor(p).safe), '实际 unknown 工作树全部不标安全');
        ok(await ev(`document.querySelector('.wt-toolbar .btn.primary').disabled`), '安全批量操作不接纳 unknown');
        await openRow(protectedWT);
      } else {
        await ev(`document.querySelector('.wt-toolbar .btn.primary').click()`);
        await until(`document.querySelector('.dialog.wt-review-dialog')`, '批量复核顶部弹层');
      }
      const review = await ev(`(() => {
        const d = document.querySelector('.dialog.wt-review-dialog');
        const row = d.querySelector('.wt-review-row[data-path=${JSON.stringify(protectedWT)}]');
        const mergedRow = d.querySelector('.wt-review-row[data-path=${JSON.stringify(roots.apiWt)}]');
        return {
          center: d.parentElement.classList.contains('center'),
          protectedChecked: row.querySelector('input[type=checkbox]').checked,
          mergedChecked: mergedRow?.querySelector('input[type=checkbox]').checked,
          mergedGroups: mergedRow ? [...mergedRow.querySelectorAll('.wt-keep-group')].map((g) => g.dataset.kind) : null,
          groups: [...row.querySelectorAll('.wt-keep-group')].map((g) => g.dataset.kind),
          text: row.textContent,
          selected: [...d.querySelectorAll('.wt-review-row input[type=checkbox]')].filter((x) => x.checked).length,
        };
      })()`);
      ok(!review.center, '复核弹层不在屏幕正中');
      if (individual) ok(review.protectedChecked && review.selected === 1, '用户从单行发起复核只选择这一棵受保护树');
      else {
        ok(!review.protectedChecked && review.selected === 3, '受保护树默认保留，两棵干净树与已合入 MR 树默认勾选');
        ok(review.mergedChecked && review.mergedGroups.length === 0, 'merged MR 不产生保留原因，也不影响默认勾选');
      }
      for (const kind of ['editor', 'review', 'link', 'context']) ok(review.groups.includes(kind), `复核分组 ${kind}`);
      for (const text of ['README.md', '未发送', '!77', 'TTMP story#42', 'ended-terminal', '编辑器标签']) ok(review.text.includes(text), `复核证据 ${text}`);
      await shot('01-review-1280');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 820, deviceScaleFactor: 1, mobile: false });
      await sleep(250);
      const bounds = await ev(`(() => { const r = document.querySelector('.dialog.wt-review-dialog').getBoundingClientRect(); return { left: r.left, right: r.right, top: r.top, width: innerWidth }; })()`);
      ok(bounds.left >= 0 && bounds.right <= bounds.width + 1 && bounds.top >= 0, '900px 复核弹层完整可见');
      await shot('02-review-900');
      await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

      let movedEntry = initialFor(moved);
      if (individual) {
        await cancelReview();
        ok(fs.existsSync(protectedWT), '取消 unknown 与保留原因复核后工作树仍在');
        await openRow(roots.apiWt);
        ok(await ev(`document.querySelector('.wt-review-row input[type=checkbox]').checked && document.querySelectorAll('.wt-review-row .wt-keep-group').length === 0`), 'merged MR 不产生保留原因，仍单独显示占用 unknown');
        await cancelReview();
        movedEntry = await openRow(moved);
      }

      // The reviewed HEAD moves after the dialog opened. Keep it and the
      // protected row; unchanged rows delete only after their own confirmation.
      fs.writeFileSync(path.join(moved, 'new-head.txt'), 'new head\n');
      git(moved, 'add', '-A'); git(moved, 'commit', '-qm', 'moved after review');
      const oldHead = await ev(`document.querySelector('.wt-review-row[data-path=${JSON.stringify(moved)}] .wt-expected-head')?.textContent`);
      const beforeHeadRequest = removeRequests.length;
      await ev(`document.querySelector('.dialog.wt-review-dialog footer .danger').click()`);
      await until(`document.querySelector('.dialog.wt-review-dialog .wt-changed')`, 'HEAD 变化后重新复核');
      if (individual) {
        checkRequest(movedEntry, beforeHeadRequest);
        ok(fs.existsSync(moved) && fs.existsSync(protectedWT) && fs.existsSync(plain) && fs.existsSync(roots.apiWt), 'HEAD 变化拒绝删除，其它未复核树全部保留');
      }
      ok(oldHead.includes('复核 HEAD'), '复核行显示确认时的 expectedHead');
      const toasts = await ev(`[...document.querySelectorAll('.toast')].map((t) => t.textContent).join(' | ')`);
      ok(toasts.includes('HEAD 已变化'), '提示明确写出 HEAD 已变化');
      await ev(`[...document.querySelectorAll('.dialog.wt-review-dialog footer button')].find((b) => b.textContent === '取消').click()`);
      await until(`!document.querySelector('.dialog.wt-review-dialog')`, '关闭变化后的单项复核');
      if (individual) {
        await removeRow(plain);
        await removeRow(roots.apiWt);
      }
      ok(fs.existsSync(moved) && fs.existsSync(protectedWT) && !fs.existsSync(plain) && !fs.existsSync(roots.apiWt), 'HEAD 变化树和受保护树都在，确认过的干净树与 merged MR 树已删除');

      // Explicitly choose only the protected row. No other remaining row is
      // included in this review, so the moved tree stays.
      let protectedEntry;
      if (individual) protectedEntry = await openRow(protectedWT);
      else {
        await ev(`document.querySelector('.wt-toolbar .btn.primary').click()`);
        await until(`document.querySelector('.dialog.wt-review-dialog')`, '第二次批量复核');
      }
      await ev(`(() => {
        const rows = [...document.querySelectorAll('.dialog.wt-review-dialog .wt-review-row')];
        for (const row of rows) {
          const box = row.querySelector('input[type=checkbox]');
          const want = row.dataset.path === ${JSON.stringify(protectedWT)};
          if (box.checked !== want) box.click();
        }
      })()`);
      await shot('03-protected-selected');
      const beforeProtectedRequest = removeRequests.length;
      await ev(`document.querySelector('.dialog.wt-review-dialog footer .danger').click()`);
      await until(`!document.querySelector('.dialog.wt-review-dialog')`, '受保护树复核删除完成');
      for (let i = 0; i < 100 && fs.existsSync(protectedWT); i++) await sleep(50);
      ok(!fs.existsSync(protectedWT) && fs.existsSync(moved), '只有显式勾选的受保护树被删除');
      if (individual) checkRequest(protectedEntry, beforeProtectedRequest);
      ok(errors.length === 0, '页面没有脚本错误：' + errors.join(' | '));
    } finally { clearInterval(statusTimer); }
  } finally {
    fs.writeFileSync(path.join(SHOTS, `${engine}-remove-requests.json`), JSON.stringify(removeRequests, null, 2));
    if (browser) await browser.close();
    await runtime.close();
  }
}
console.log('\n清理保护浏览器验收完成。截图：' + SHOTS);
