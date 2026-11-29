#!/usr/bin/env node
// modal() draft guard and submitting state (FT54-01/03) against web/dev/mock.mjs
// in headless Chromium. Input comes from CDP (trusted events, as from a user).
//   - untouched: the backdrop closes; changed: the backdrop shakes, Esc and ×
//     ask 「放弃已填的内容？」, changed-back or programmatic values are not a draft;
//   - draftKey: content left by Esc / × / 取消 comes back on 「恢复上次没提交的内容」
//     (multi-byte text, wildcards), a submit after restoring forgets it;
//   - while onClick runs: Esc, the backdrop and 取消 do not close; × turns into
//     「后台继续」 only after 400 ms (a quick save never flashes it); after it,
//     onLate gets the result, and a false result toasts the error with 「打开」;
//   - the new-task dialog restores its name and repo choice;
//   - BG93-01: a multi-row form restores by row key, not by position, and
//     says how many changes had no row to go back to;
//   - FT61-03: a danger confirmation focuses its safe button (Enter cancels)
//     and its text is the dialog's aria-describedby; forms are unchanged.
//
//   node web/dev/e2e-modal-draft.mjs [--shots <dir>] [--keep]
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
const SHOTS = process.argv.includes('--shots') ? process.argv[process.argv.indexOf('--shots') + 1] : '';
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-modal-draft-'));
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
    await sleep(50);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
const KEYS = { Escape: 27, Backspace: 8, Enter: 13 };
async function key(k) {
  const vk = KEYS[k];
  await page.send('Input.dispatchKeyEvent', { type: k === 'Enter' ? 'keyDown' : 'rawKeyDown', key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, ...(k === 'Enter' ? { text: '\r' } : {}) });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: k, code: k, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk });
  await sleep(60);
}
const type = (s) => page.send('Input.insertText', { text: s });
async function press(x, y) {
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x, y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x, y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x, y, button: 'left', clickCount: 1 });
  await sleep(80);
}
async function click(selector) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + Math.min(b.width / 2, 20), y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await press(r.x, r.y);
}
async function shot(name) {
  if (!SHOTS) return;
  fs.mkdirSync(SHOTS, { recursive: true });
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(SHOTS, name + '.png'), Buffer.from(r.data, 'base64'));
}
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const byText = (sel, text) => `[...document.querySelectorAll(${JSON.stringify(sel)})].find((e) => e.textContent.includes(${JSON.stringify(text)}))`;
const dialogs = () => ev(`document.querySelectorAll('#overlays .dialog').length`);
const top = (sel) => `[...document.querySelectorAll('#overlays .dialog')].at(-1)?.querySelector(${JSON.stringify(sel)})`;
const backdrop = () => press(6, 6); // the top-left corner is backdrop, never dialog

// A test dialog through the page's own ui.js. __t.open() resolves into
// __t.res; an onClick awaits __t.gate when one is set.
const SETUP = `(async () => {
  const ui = await import('/js/ui.js'), { h } = await import('/js/util.js');
  window.__t = {
    ui, h, res: 'pending', late: [], gate: null, release: null,
    hold() { __t.gate = new Promise((r) => { __t.release = r; }); },
    open({ draftKey, onLate = (v) => __t.late.push(v), quick = false, fail = false, dup = false } = {}) {
      const name = h('input.text', { id: 't-name', 'aria-label': '名称' });
      const note = h('textarea.text', { id: 't-note', 'aria-label': '说明', rows: '3' });
      const kind = h('select.text', { id: 't-kind', 'aria-label': '种类' }, h('option', { value: 'a' }, 'A'), h('option', { value: 'b' }, 'B'));
      const filter = h('input.text', { type: 'search', 'aria-label': '筛选' });
      const err = h('div.error-text', { role: 'alert' });
      __t.res = 'pending';
      __t.ctl = null;
      ui.modal({ title: '测试表单', draftKey, onLate, init: (c) => { __t.ctl = c; },
        body: h('div', filter, name, note, kind, dup ? [h('input.text.tag', { 'aria-label': '标签' }), h('input.text.tag', { 'aria-label': '标签' })] : null, err),
        buttons: [{ label: '取消', value: null }, { label: '保存', primary: true, onClick: async () => {
          if (quick) { await new Promise((r) => setTimeout(r, 100)); return { name: name.value }; }
          const v = __t.gate ? await __t.gate : { name: name.value };
          if (fail && !__t.failedOnce) { __t.failedOnce = true; err.textContent = '名字已被使用'; return false; }
          return v;
        } }],
      }).then((v) => { __t.res = v; });
    },
  };
})()`;

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'demo', [roots.api]);
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `localStorage.setItem('loom.lastWs', ${JSON.stringify(JSON.stringify(ws.id))});` });
  await page.send('Page.navigate', { url: `${BASE}/?t=${info.token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '进入测试工作区');
  await ev(SETUP);

  console.log('1. 没改动：遮罩、Esc 照旧直接关');
  await ev(`__t.open()`);
  await until(q('#t-name'), '对话框');
  await backdrop();
  ok(await ev(`__t.res === null`) && await dialogs() === 0, '未改动时点遮罩直接关闭');

  console.log('2. 改了内容：遮罩轻抖不关，Esc / × 先问');
  await ev(`__t.open()`);
  await until(q('#t-name'), '对话框');
  await click(q('#t-name'));
  await type('x');
  await backdrop();
  ok(await dialogs() === 1 && await ev(`__t.res === 'pending'`), '有改动时点遮罩不关闭');
  ok(await ev(`document.querySelector('#overlays .dialog').classList.contains('shake')`), '对话框轻抖一下');
  await key('Escape');
  ok(await dialogs() === 2 && await ev(`${top('h2')}.textContent === '放弃已填的内容？'`), 'Esc 弹「放弃已填的内容？」');
  await shot('discard-confirm');
  await click(byText('#overlays .dialog:last-child footer .btn', '继续编辑'));
  ok(await dialogs() === 1 && await ev(`document.getElementById('t-name').value === 'x'`), '「继续编辑」回到对话框，内容还在');
  await click(q('#overlays .dialog header .dlg-close'));
  ok(await dialogs() === 2, '× 同样先问');
  await click(byText('#overlays .dialog:last-child footer .btn', '放弃'));
  ok(await dialogs() === 0 && await ev(`__t.res === null`), '「放弃」后关闭');

  console.log('3. 改回原样、程序填值、筛选框都不算草稿');
  await ev(`__t.open()`);
  await until(q('#t-note'), '对话框');
  await click(q('#t-note'));
  await type('ab');
  await key('Backspace'); await key('Backspace');
  await ev(`(() => { const k = document.getElementById('t-kind'); k.value = 'b'; k.dispatchEvent(new Event('change', { bubbles: true })); })()`); // the dialog's own fill, not the user's
  await click(q('#overlays .dialog input[type=search]'));
  await type('svc');
  await key('Escape');
  ok(await dialogs() === 0 && await ev(`__t.res === null`), '改回原样 + 程序填值 + 筛选文字：Esc 直接关');

  console.log('4. draftKey：放弃的内容下次可恢复，多字节与通配符原样');
  const text = '需求 *?[ 😀 第二段';
  await ev(`__t.open({ draftKey: 'e2e' })`);
  await until(q('#t-name'), '对话框');
  ok(!await ev(q('.draft-restore')), '第一次打开没有恢复入口');
  await click(q('#t-name')); await type('feat-草稿*?[');
  await click(q('#t-note')); await type(text);
  await key('Escape');
  await click(byText('#overlays .dialog:last-child footer .btn', '放弃'));
  await ev(`__t.open({ draftKey: 'e2e' })`);
  await until(q('.draft-restore .btn'), '恢复入口');
  ok(await ev(`document.getElementById('t-name').value === '' && document.getElementById('t-note').value === ''`), '不自动填回，点了才恢复');
  ok(await ev(`document.querySelector('.dialog .body').firstElementChild.classList.contains('draft-restore')`), '「恢复上次没提交的内容」在顶部');
  await shot('restore-bar');
  await click(q('.draft-restore .btn'));
  ok(await ev(`document.getElementById('t-name').value`) === 'feat-草稿*?[' && await ev(`document.getElementById('t-note').value`) === text, '恢复后内容逐字一致（含中文、emoji、* ? [）');
  ok(await ev(`!document.querySelector('.draft-restore') && document.activeElement.id === 't-name'`), '入口消失，焦点在第一个恢复的字段');
  await click(byText('#overlays .dialog footer .btn', '取消'));
  ok(await dialogs() === 0, '「取消」直接关（明确按钮不问）');
  await ev(`__t.open({ draftKey: 'e2e' })`);
  await until(q('.draft-restore .btn'), '取消后仍有恢复入口');
  await click(q('.draft-restore .btn'));
  await click(byText('#overlays .dialog footer .btn', '保存'));
  await until(`__t.res && __t.res.name === 'feat-草稿*?['`, '提交恢复的内容');
  await ev(`__t.open({ draftKey: 'e2e' })`);
  await until(q('#t-name'), '对话框');
  ok(!await ev(q('.draft-restore')), '提交成功后不再提示恢复');
  await key('Escape');

  console.log('5. 确认和执行之间对话框被代码关掉');
  await ev(`__t.open()`);
  await until(q('#t-name'), '对话框');
  await click(q('#t-name')); await type('y');
  await key('Escape');
  ok(await dialogs() === 2, '弹出确认');
  await ev(`__t.ctl.close('by-code')`);
  await click(byText('#overlays .dialog:last-child footer .btn', '放弃'));
  ok(await dialogs() === 0 && await ev(`__t.res === 'by-code'`), '代码先关了：结果是代码给的值，「放弃」不再改它');

  console.log('6. 提交中：快速保存不闪「后台继续」');
  await ev(`__t.open({ quick: true })`);
  await until(q('#t-name'), '对话框');
  await ev(`(() => { const b = document.querySelector('.dlg-close'); window.__flips = 0; new MutationObserver((m) => { window.__flips += m.length; }).observe(b, { childList: true, attributes: true, subtree: true }); })()`);
  await click(byText('#overlays .dialog footer .btn', '保存'));
  await until(`__t.res && __t.res !== 'pending'`, '快速保存完成');
  ok(await ev(`window.__flips === 0`), '100 ms 的保存期间 × 一次都没变');

  console.log('7. 提交中：Esc / 遮罩 / 取消 不关，× 变「后台继续」，结果交给 onLate');
  await ev(`__t.late = []; __t.hold(); __t.open()`);
  await until(q('#t-name'), '对话框');
  await click(q('#t-name')); await type('bg');
  await click(byText('#overlays .dialog footer .btn', '保存'));
  await key('Escape');
  await backdrop();
  await click(byText('#overlays .dialog footer .btn', '取消'));
  ok(await dialogs() === 1 && await ev(`__t.res === 'pending'`), '提交中 Esc、遮罩、取消都不关闭，也不弹放弃确认');
  await until(`document.querySelector('.dlg-close').textContent === '后台继续'`, '× 变「后台继续」');
  await shot('background-button');
  ok(await ev(`document.querySelector('.dlg-close').title.includes('不会取消') && document.querySelector('.dlg-close').getAttribute('aria-label').includes('不会取消')`), '写明关掉不会取消（title 与 aria-label）');
  await click(q('.dlg-close'));
  ok(await dialogs() === 0 && await ev(`__t.res === null`), '「后台继续」关闭对话框，调用方拿到 null');
  await ev(`__t.release({ id: 'late-1' })`);
  await until(`__t.late.length === 1`, 'onLate 被调用');
  ok(await ev(`__t.late[0].id === 'late-1'`), 'onLate 拿到 onClick 的结果');

  console.log('8. 后台继续后失败：提示原因，「打开」带回原对话框');
  await ev(`__t.late = []; __t.failedOnce = false; __t.hold(); __t.open({ fail: true, draftKey: 'e2e-fail' })`);
  await until(q('#t-name'), '对话框');
  await click(q('#t-name')); await type('dup');
  await click(byText('#overlays .dialog footer .btn', '保存'));
  await until(`document.querySelector('.dlg-close').textContent === '后台继续'`, '后台继续');
  await click(q('.dlg-close'));
  await ev(`__t.gate = null; __t.release({ id: 'never' })`);
  const failToast = await until(`[...document.querySelectorAll('.toast')].find((t) => t.textContent.includes('没有完成'))?.textContent`, '失败提示');
  ok(failToast.includes('「测试表单」没有完成：名字已被使用'), `失败 toast 带原因（${failToast}）`);
  await click(byText('.toast .toast-action', '打开'));
  ok(await dialogs() === 1 && await ev(`document.getElementById('t-name').value === 'dup' && document.querySelector('.dialog .error-text').textContent === '名字已被使用'`), '「打开」带回原对话框：内容和错误都在');
  await click(byText('#overlays .dialog footer .btn', '保存'));
  await until(`__t.late.length === 1`, '重开后提交走 onLate');
  ok(await ev(`__t.late[0].name === 'dup' && __t.res === null && document.querySelectorAll('#overlays .dialog').length === 0`), '重开后成功：onLate 拿到结果，原 promise 仍是 null');

  console.log('9. 没有 onLate 的调用方：完成时提示');
  await ev(`__t.hold(); __t.open({ onLate: null })`);
  await until(q('#t-name'), '对话框');
  await click(byText('#overlays .dialog footer .btn', '保存'));
  await until(`document.querySelector('.dlg-close').textContent === '后台继续'`, '后台继续');
  await click(q('.dlg-close'));
  await ev(`__t.release({})`);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent === '「测试表单」已在后台完成')`, '完成提示');
  ok(true, '「测试表单」已在后台完成');

  console.log('10. 新建任务：任务名和勾选的仓库可恢复');
  ok(await ev(`window.loom.command('newTask')`), 'newTask 命令');
  await until(q('#nt-name'), '新建任务对话框');
  await click(q('#nt-name')); await type('feat-draft');
  await click(`[...document.querySelectorAll('.repo-row')].find((r) => r.textContent.includes('svc-api')).querySelector('input')`);
  await backdrop();
  ok(await dialogs() === 1, '填了任务名后点遮罩不关');
  await key('Escape');
  await click(byText('#overlays .dialog:last-child footer .btn', '放弃'));
  ok(await dialogs() === 0, '放弃后关闭');
  await ev(`window.loom.command('newTask')`);
  await until(q('.draft-restore .btn'), '新建任务的恢复入口');
  await shot('new-task-restore');
  await click(q('.draft-restore .btn'));
  ok(await ev(`document.getElementById('nt-name').value === 'feat-draft'`), '任务名恢复');
  ok(await ev(`[...document.querySelectorAll('.repo-row')].filter((r) => r.querySelector('input').checked).map((r) => r.textContent).join() .includes('svc-api')`), '勾选的仓库恢复');
  ok(await ev(`document.querySelector('.dialog .hint[aria-live]').textContent.startsWith('已选 1 个仓库')`), '恢复触发表单自己的更新（已选 1 个仓库）');
  await click(byText('#overlays .dialog footer .btn', '取消'));

  console.log('11. 多行表单（自愈规则）按行 key 恢复（BG93-01）');
  await apiPost('/api/heal/rules', { rules: [
    { id: 'rule-a', match: 'aaa', description: '规则 A', command: ['echo', 'A'], timeoutSeconds: 60 },
    { id: 'rule-b', match: 'bbb', description: '规则 B', command: ['echo', 'B'], timeoutSeconds: 60 },
  ] }, 'PUT');
  const healRow = (id) => `[...document.querySelectorAll('.heal-edit-row')].find((r) => r.querySelector('code')?.textContent === ${JSON.stringify(id)})`;
  const healCmd = (id) => ev(`${healRow(id)}?.querySelector('textarea')?.value`);
  await ev(`void import('/js/heal.js').then((m) => m.editHealRulesDialog())`);
  await until(healRow('rule-b'), '自愈规则对话框');
  await click(`${healRow('rule-a')}.querySelector('[aria-label="删除规则"]')`);
  ok(!await ev(healRow('rule-a')), '删掉规则 A');
  await click(`${healRow('rule-b')}.querySelector('textarea')`);
  await ev(`(() => { const t = ${healRow('rule-b')}.querySelector('textarea'); t.setSelectionRange(t.value.length, t.value.length); })()`);
  await type('\nfor-B');
  await click(byText('#overlays .dialog .heal-edit-actions .btn', '添加规则'));
  await click(`[...document.querySelectorAll('.heal-edit-row')].at(-1).querySelector('textarea')`);
  await type('new-row');
  await key('Escape');
  await click(byText('#overlays .dialog:last-child footer .btn', '放弃'));
  await ev(`void import('/js/heal.js').then((m) => m.editHealRulesDialog())`);
  await until(q('.draft-restore .btn'), '自愈规则的恢复入口');
  await click(q('.draft-restore .btn'));
  ok(await healCmd('rule-b') === 'echo\nB\nfor-B', `B 的命令恢复到 B（${JSON.stringify(await healCmd('rule-b'))}）`);
  ok(await healCmd('rule-a') === 'echo\nA', `A 的命令没被改（${JSON.stringify(await healCmd('rule-a'))}）`);
  const healNote = await ev(`document.querySelector('.dialog .draft-restore')?.textContent || ''`);
  ok(healNote.includes('1 项') && healNote.includes('已不存在'), `新加的那行已不存在：丢弃并提示（${healNote}）`);
  await click(byText('#overlays .dialog footer .btn', '取消'));

  console.log('12. 没有行 key 的同名字段只有位置：不恢复，同样提示');
  await ev(`__t.open({ draftKey: 'e2e-dup', dup: true })`);
  await until(q('.tag'), '对话框');
  await click(`document.querySelectorAll('.tag')[1]`); await type('second');
  await click(q('#t-name')); await type('named');
  await key('Escape');
  await click(byText('#overlays .dialog:last-child footer .btn', '放弃'));
  await ev(`__t.open({ draftKey: 'e2e-dup', dup: true })`);
  await until(q('.draft-restore .btn'), '恢复入口');
  await click(q('.draft-restore .btn'));
  ok(await ev(`document.getElementById('t-name').value === 'named' && [...document.querySelectorAll('.tag')].every((t) => t.value === '')`), '有名字的字段恢复，同名字段不按位置填');
  ok((await ev(`document.querySelector('.dialog .draft-restore')?.textContent || ''`)).includes('1 项改动对应的行已不存在'), '没恢复的那一项有提示');
  await click(byText('#overlays .dialog footer .btn', '取消'));

  console.log('13. 危险确认框：焦点在安全按钮，正文被念（FT61-03）');
  // The dialog's accessible description, as a screen reader computes it.
  const described = `(() => { const d = [...document.querySelectorAll('#overlays .dialog')].at(-1); const ids = (d.getAttribute('aria-describedby') || '').split(' ').filter(Boolean); return ids.map((id) => document.getElementById(id)?.textContent || '').join(' '); })()`;
  await ev(`void (window.__cf = 'pending', __t.ui.confirmDialog('结束并关闭？', '会结束 Agent 进程，未保存的输出会丢失。', { ok: '结束并关闭', danger: true }).then((v) => { window.__cf = v; }))`);
  await until(q('#overlays .dialog'), '危险确认框');
  ok(await ev(`document.activeElement?.textContent === '取消' && document.activeElement.closest('footer') !== null`), `初始焦点在「取消」（实际：${await ev(`document.activeElement?.textContent || document.activeElement?.getAttribute('aria-label')`)}）`);
  ok(await ev(described) === '会结束 Agent 进程，未保存的输出会丢失。', '正文是对话框的 aria-describedby');
  await key('Enter');
  await until(`window.__cf !== 'pending'`, '回车结果');
  ok(await ev(`window.__cf === false && !document.querySelector('#overlays .dialog')`), '直接回车 = 取消，不执行');
  // A danger dialog built on modal() directly (worktree / task delete shape), and 「保留它们」 as its safe button.
  await ev(`void __t.ui.modal({ title: '删除工作树？', center: true, body: __t.h('div', __t.h('p', '会丢失：未跟踪文件。'), __t.h('ul', __t.h('li', 'lost.txt'))), buttons: [{ label: '保留它们', value: false }, { label: '仍然删除', value: true, danger: true }] })`);
  await until(q('#overlays .dialog'), '自建危险对话框');
  ok(await ev(`document.activeElement?.textContent === '保留它们'`), '自建危险对话框：焦点在不危险的按钮');
  ok((await ev(described)).includes('会丢失：未跟踪文件。') && (await ev(described)).includes('lost.txt'), '自建对话框的正文也被念');
  await key('Escape');
  // A form keeps its first field focused and is not described as one long text.
  await ev(`__t.open()`);
  await until(q('#t-name'), '表单对话框');
  ok(await ev(`document.activeElement === document.querySelector('#overlays .dialog input[type=search]') && !document.querySelector('#overlays .dialog').hasAttribute('aria-describedby')`), '表单：焦点仍在第一个输入框，不加 aria-describedby');
  await key('Escape');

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
  console.log(failed ? 'E2E（modal draft）失败' : `E2E（modal draft）通过（${results.length} 项断言）`);
  process.exit(failed ? 1 : 0);
}
