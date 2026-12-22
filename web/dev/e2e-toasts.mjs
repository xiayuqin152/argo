#!/usr/bin/env node
// Toasts in a real browser against web/dev/mock.mjs (private HOME, headless
// Chromium):
//   FT61-06  both live regions (polite status, alert) exist and are empty
//            before the first toast; errors go to the alert one.
//   FT73-01  error/warning toasts hold while hovered or focused and restart
//            their time after; × closes, 复制 copies the whole text (a refused
//            clipboard selects it instead), more than two lines fold behind
//            展开, the text can be selected with the mouse; toastUpdate keeps
//            the controls; plain toasts stay plain.
//   FT73-02  「最近的提示」 lists toasts that are already gone, errors first in
//            red, with the context they appeared in and a copy button per row;
//            a reload starts empty.
//
//   node web/dev/e2e-toasts.mjs [--shots DIR]
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from './seed.mjs';
import { launchChrome, connectPage, connectNewPage } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const argv = process.argv.slice(2);
const SHOTS = argv.includes('--shots') ? argv[argv.indexOf('--shots') + 1] : '';
const home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-toasts-home-'));
const roots = seed(home);
const mock = spawn(process.execPath, [path.join(DIR, 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
const info = await new Promise((resolve, reject) => {
  mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) resolve(JSON.parse(m[1])); });
  mock.on('exit', (c) => reject(new Error('mock exited ' + c)));
});
const BASE = `http://127.0.0.1:${info.port}`;
const apiPost = async (p, body, method = 'POST') => {
  const r = await fetch(BASE + p, { method, headers: { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' }, body: JSON.stringify(body || {}) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
await page.send('Runtime.enable');
await page.send('Page.enable');
await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 860, deviceScaleFactor: 1, mobile: false });

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ev = (js) => page.evaluate(js);
const checks = [];
function ok(cond, msg) { if (!cond) throw new Error('断言失败：' + msg); checks.push(msg); console.log('  ✓', msg); }
async function until(js, msg, timeout = 10000) {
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
  const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
const mouse = async (type, x, y) => page.send('Input.dispatchMouseEvent', { type, x, y, button: 'left', clickCount: 1 });
const click = async (x, y) => { await mouse('mouseMoved', x, y); await mouse('mousePressed', x, y); await mouse('mouseReleased', x, y); };
const key = async (k, code, vk, modifiers = 0) => {
  for (const type of ['keyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent', { type, key: k, code, windowsVirtualKeyCode: vk, modifiers, ...(type === 'keyDown' && k === 'Enter' ? { text: '\r' } : {}) });
};
const rect = (sel) => ev(`(() => { const b = (${sel}).getBoundingClientRect(); return { x: b.left, y: b.top, w: b.width, h: b.height, cx: b.left + b.width / 2, cy: b.top + b.height / 2 }; })()`);
// Toasts are made with the page's own ui.js module (same URL, same instance).
const make = (text, kind, ms) => ev(`import('/js/ui.js').then(({ toast }) => { window.__t = toast(${JSON.stringify(text)}, ${JSON.stringify(kind)}, ${ms}); return !!window.__t; })`);
const LONG = '创建 worktree 失败：fatal: \'feat/x\' is already checked out at \'/srv/data/home/user/workspaces/demo_workspace/repos/loom/worktrees/feat-x\'；' +
  'hint: 先在那个 worktree 里切到别的分支，或者删掉它：git worktree remove /srv/data/home/user/workspaces/demo_workspace/repos/loom/worktrees/feat-x';

let failed = null;
try {
  const ws = await createProjectFixture(apiPost, 'toasts', [roots.web]);
  await page.send('Page.navigate', { url: `${BASE}/?t=${encodeURIComponent(info.token)}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '测试工作区');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + roots.web)})`);
  await until(`document.title.includes('toasts') && document.querySelector('#statusbar .ctx')?.innerText.includes('toasts')`, '系统标题保留上下文，窗内只在状态栏显示');
  ok(await ev(`!document.getElementById('titlebar')`), '不再单独绘制重复标题');
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: 5, y: 5 });

  console.log('FT61-06 播报区预建');
  ok(await ev(`(() => { const s = document.querySelectorAll('.toasts [role=status][aria-live=polite]'), a = document.querySelectorAll('.toasts [role=alert]');
    return s.length === 1 && a.length === 1 && !s[0].children.length && !a[0].children.length; })()`), '第一条 toast 之前，polite 和 alert 两个播报区都已存在且为空');
  await make('已复制路径', '', 3500);
  await make('先出一条错误', 'err', 6000);
  ok(await ev(`!!document.querySelector('.toasts [role=status] .toast:not(.err)') && document.querySelector('.toasts [role=alert] .toast.err')?.textContent.includes('先出一条错误')`), '错误进 alert 区，普通提示进 polite 区');
  ok(await ev(`!document.querySelector('.toasts [role=status] .toast:not(.err) button')`), '普通提示不加按钮');
  await ev(`document.querySelector('.toasts').replaceChildren()`); // what several e2e scripts do between steps
  await make('清空之后', 'err', 300);
  ok(await ev(`!!document.querySelector('.toasts [role=alert] .toast.err') && !!document.querySelector('.toasts [role=status]')`), '有人清空 .toasts 后，下一条 toast 把两个播报区补回来');
  await until(`!document.querySelector('.toast.err')`, '清空后的那条消失', 3000);
  await make(LONG, 'err', 6000);

  console.log('FT73-01 读得完、复制得了');
  const errSel = `document.querySelector('.toast.err')`;
  const folded = await ev(`(() => { const t = ${errSel}.querySelector('.toast-text'); return { h: t.clientHeight, full: t.scrollHeight, lh: parseFloat(getComputedStyle(t).lineHeight) }; })()`);
  ok(folded.full > folded.h && folded.h <= folded.lh * 2 + 1, `超过两行的正文折叠成两行（${folded.h}/${folded.full} px）`);
  const more = `${errSel}.querySelector('.toast-more')`;
  ok(await ev(`${more}?.getAttribute('aria-expanded') === 'false'`), '有「展开」按钮，aria-expanded=false');
  await shot('err-folded');
  let p = await rect(more);
  await click(p.cx, p.cy);
  ok(await ev(`(() => { const t = ${errSel}.querySelector('.toast-text'); return ${more}.getAttribute('aria-expanded') === 'true' && t.clientHeight >= t.scrollHeight; })()`), '点「展开」显示全文');
  await shot('err-expanded');

  // The pointer is still on the toast: it must not count down.
  await sleep(6600);
  ok(await ev(`${errSel}?.isConnected === true`), '鼠标停在错误 toast 上，6 秒后仍在');
  // Select part of the text with a real drag.
  const tr = await rect(`${errSel}.querySelector('.toast-text')`);
  await mouse('mouseMoved', tr.x + 2, tr.y + 6);
  await mouse('mousePressed', tr.x + 2, tr.y + 6);
  await mouse('mouseMoved', tr.x + tr.w - 4, tr.y + 6);
  await mouse('mouseReleased', tr.x + tr.w - 4, tr.y + 6);
  ok(await ev(`(() => { const s = getSelection().toString(); return s.length > 10 && ${JSON.stringify(LONG)}.includes(s.trim()); })()`), '正文能用鼠标拖选');

  // 复制: the real clipboard once, then a refused one.
  await page.send('Browser.grantPermissions', { origin: BASE, permissions: ['clipboardReadWrite', 'clipboardSanitizedWrite'] });
  p = await rect(`${errSel}.querySelector('.toast-copy')`);
  ok(await ev(`${errSel}.querySelector('.toast-copy').getAttribute('aria-label') === '复制全文'`), '复制按钮有读屏名称');
  await click(p.cx, p.cy);
  await until(`navigator.clipboard.readText().then((t) => t === ${JSON.stringify(LONG)})`, '剪贴板里是全文');
  ok(await ev(`${errSel}.querySelector('.toast-copy').title === '已复制'`), '复制后按钮写「已复制」');
  await ev(`window.__realWrite = navigator.clipboard.writeText; window.__wrote = []; navigator.clipboard.writeText = (t) => { window.__wrote.push(t); return Promise.reject(new DOMException('denied', 'NotAllowedError')); }`);
  await click(p.cx, p.cy);
  await until(`getSelection().toString() === ${JSON.stringify(LONG)}`, '复制被拒时选中全文');
  ok(await ev(`window.__wrote.length === 1 && window.__wrote[0] === ${JSON.stringify(LONG)} && ${errSel}.querySelector('.toast-copy').title.includes('已选中')`), '剪贴板被拒：传入的是全文，正文被选中并提示用 ⌘C');
  await ev(`navigator.clipboard.writeText = window.__realWrite; getSelection().removeAllRanges()`);

  // Leaving restarts the time; × closes at once.
  await mouse('mouseMoved', 5, 5);
  await make('网络抖动，正在重连', 'warn', 400);
  const warn = `[...document.querySelectorAll('.toast.warn')].at(-1)`;
  await ev(`window.__warn = ${warn}`);
  p = await rect(`window.__warn`);
  await mouse('mouseMoved', p.cx, p.cy);
  await sleep(800);
  ok(await ev(`window.__warn.isConnected`), '鼠标停在警告 toast 上不计时');
  await mouse('mouseMoved', 5, 5);
  await sleep(250);
  ok(await ev(`window.__warn.isConnected`), '离开后重新计时（不是接着旧的时间立刻关）');
  await until(`!window.__warn.isConnected`, '离开后按完整时长关闭', 3000);
  await make('只聚焦不悬停', 'warn', 400);
  await ev(`window.__warn = ${warn}; window.__warn.querySelector('.toast-copy').focus()`);
  await sleep(800);
  ok(await ev(`window.__warn.isConnected`), '焦点在 toast 的按钮上时不计时');
  await ev(`window.__warn.querySelector('.toast-close').focus()`);
  ok(await ev(`window.__warn.querySelector('.toast-close').getAttribute('aria-label') === '关闭提示'`), '× 有读屏名称');
  await key('Enter', 'Enter', 13);
  ok(await ev(`!window.__warn.isConnected`), '× 立即关闭');
  p = await rect(`${errSel}.querySelector('.toast-close')`);
  await click(p.cx, p.cy);
  ok(await ev(`!document.querySelector('.toast.err')`), '鼠标点 × 关闭错误 toast');
  await mouse('mouseMoved', 5, 5);

  // toastUpdate keeps the controls and the one-per-text rule still holds.
  await ev(`import('/js/ui.js').then(({ toast, toastUpdate }) => { window.__u = toast('断开 1 次', 'warn'); toast('断开 1 次', 'warn'); toastUpdate(window.__u, '断开 2 次'); })`);
  ok(await ev(`document.querySelectorAll('.toast.warn').length === 1 && window.__u.querySelector('.toast-text').textContent === '断开 2 次' && !!window.__u.querySelector('.toast-copy')`), 'toastUpdate 只改正文、保留按钮；同文案不叠加');

  console.log('FT73-02 最近的提示');
  const where = await ev(`document.title.replace(/^\\(\\d+\\) /, '').replace(/ — Argo$/, '')`);
  await make('后台检查失败：exit 1', 'err', 300);
  await make('已保存', '', 300);
  await until(`!document.querySelector('.toast:not(.warn)')`, '新提示都已消失', 3000);
  ok(await ev(`window.loom.command('recentToasts') === true`), '命令「最近的提示」可运行');
  await until(`!!document.querySelector('.dialog .toast-log')`, '列表弹层打开');
  const rows = await ev(`[...document.querySelectorAll('.dialog .toast-log li')].map((li) => ({ text: li.querySelector('.tl-text').textContent, err: li.classList.contains('err'), where: li.querySelector('.tl-where')?.textContent || '' }))`);
  ok(rows[0].text === '后台检查失败：exit 1' && rows[0].err && rows[1].text === LONG && rows[1].err, '已经消失的错误都在，按新到旧置顶');
  const firstPlain = rows.findIndex((r) => !r.err);
  ok(firstPlain === 4 && rows.slice(firstPlain).every((r) => !r.err) && rows[firstPlain].text === '已保存' && rows.filter((r) => r.text.startsWith('断开')).map((r) => r.text).join() === '断开 2 次', '其余提示在全部 4 条错误之后，toastUpdate 的只记一条且是最新文字');
  ok(where.includes('toasts') && rows[0].where === where, `记下当时所在的上下文（${rows[0].where}）`);
  ok(await ev(`getComputedStyle(document.querySelector('.dialog .toast-log li.err .tl-kind')).color !== getComputedStyle(document.querySelector('.dialog .toast-log li:not(.err) .tl-kind')).color`), '错误行标红');
  await shot('recent-toasts');
  p = await rect(`document.querySelector('.dialog .toast-log li .tl-copy')`);
  await click(p.cx, p.cy);
  await until(`navigator.clipboard.readText().then((t) => t === '后台检查失败：exit 1')`, '每条可复制');
  ok(true, '行内「复制」复制这一条全文');
  await key('Escape', 'Escape', 27);
  await until(`!document.querySelector('.dialog .toast-log')`, 'Esc 关闭列表');
  await ev(`import('/js/palette.js').then(({ openPalette }) => openPalette('commands', '提示'))`);
  await until(`[...document.querySelectorAll('.palette li')].some((li) => li.textContent.includes('最近的提示'))`, '命令面板搜「提示」能找到');
  ok(true, '命令面板里搜「提示」有「最近的提示」');
  await key('Escape', 'Escape', 27);

  console.log('FT142-01 列表里保留提示的按钮');
  await ev(`import('/js/ui.js').then(({ toast }) => {
    window.__ran = { undo: 0, open: 0, inToast: 0, argo: 0, system: 0 };
    toast('新端口 3000', '', { ms: 300, action: [{ label: 'Argo 打开', run: () => { window.__ran.argo++; } }, { label: '系统浏览器', run: () => { window.__ran.system++; } }] });
    toast('已删除「甲」', '', { ms: 300, action: { label: '撤销', run: () => { window.__ran.undo++; } } });
    toast('定时任务「乙」完成：退出码 0', '', { ms: 300, open: () => { window.__ran.open++; } });
    window.__c = toast('已删除「丙」', '', { ms: 5000, action: { label: '撤销', run: () => { window.__ran.inToast++; } } });
  })`);
  p = await rect(`window.__c.querySelector('.toast-action')`);
  await click(p.cx, p.cy);
  await mouse('mouseMoved', 5, 5);
  await until(`!document.querySelector('.toast.has-action, .toast.link')`, '带按钮的提示都已消失', 3000);
  await ev(`window.loom.command('recentToasts')`);
  await until(`!!document.querySelector('.dialog .toast-log')`, '列表弹层打开');
  const rowOf = (text) => `[...document.querySelectorAll('.dialog .toast-log li')].find((li) => li.querySelector('.tl-text').textContent === ${JSON.stringify(text)})`;
  const act = (text) => `${rowOf(text)}?.querySelector('.tl-act')`;
  ok(await ev(`${act('已删除「甲」')}?.textContent === '撤销' && !${act('已删除「甲」')}.disabled && ${act('定时任务「乙」完成：退出码 0')}?.textContent === '打开'`), '错过的提示在列表里保留同名按钮（撤销 / 点击打开 → 打开）');
  ok(await ev(`!${act('已保存')}`), '没有按钮的提示在列表里也没有');
  ok(await ev(`(() => { const b = ${act('已删除「甲」')}; return document.getElementById(b.getAttribute('aria-describedby'))?.textContent === '已删除「甲」'; })()`), '列表里的按钮读屏时带上是哪一条');
  ok(await ev(`[...${rowOf('新端口 3000')}.querySelectorAll('.tl-act')].map((b) => b.textContent).join() === 'Argo 打开,系统浏览器'`), '多个按钮的提示（FT57-02）在列表里每个按钮都保留');
  p = await rect(`${rowOf('新端口 3000')}.querySelectorAll('.tl-act')[1]`);
  await click(p.cx, p.cy);
  ok(await ev(`window.__ran.system === 1 && window.__ran.argo === 0 && [...${rowOf('新端口 3000')}.querySelectorAll('.tl-act')].map((b) => b.textContent + b.disabled).join() === '已处理true'`), '点其中一个只跑那一个，整条变成已处理');
  await shot('recent-toasts-actions');
  for (const text of ['已删除「甲」', '定时任务「乙」完成：退出码 0']) { p = await rect(act(text)); await click(p.cx, p.cy); }
  ok(await ev(`window.__ran.undo === 1 && window.__ran.open === 1`), '点列表里的按钮跑的是原来的动作');
  ok(await ev(`${act('已删除「甲」')}.disabled && ${act('已删除「甲」')}.textContent === '已处理' && ${rowOf('已删除「甲」')}.classList.contains('done')`), '点过的那条标「已处理」');
  p = await rect(act('已删除「甲」'));
  await click(p.cx, p.cy);
  ok(await ev(`window.__ran.undo === 1`), '同一条只能点一次');
  ok(await ev(`${act('已删除「丙」')}.disabled && ${act('已删除「丙」')}.textContent === '已处理' && window.__ran.inToast === 1`), '已经在 toast 里点过的，列表里显示已处理、不能再点');
  await key('Escape', 'Escape', 27);
  await until(`!document.querySelector('.dialog .toast-log')`, '关闭列表');
  await ev(`window.loom.command('recentToasts')`);
  await until(`!!document.querySelector('.dialog .toast-log')`, '再次打开列表');
  ok(await ev(`${act('已删除「甲」')}.disabled && ${act('定时任务「乙」完成：退出码 0')}.disabled`), '重新打开列表，点过的仍是已处理');
  await key('Escape', 'Escape', 27);
  await until(`!document.querySelector('.dialog .toast-log')`, '关闭列表');

  console.log('FT73-03 复制带上失败的请求');
  const failed = await ev(`import('/js/api.js').then(({ api }) => api.scheduledRun('r-nope').then(() => null, (e) => ({ message: e.message, detail: e.detail })))`);
  ok(failed && !failed.message.includes('/api/') && failed.detail === 'GET /api/scheduled/runs/r-nope', `接口错误的正文不带路径，路径在 detail（${failed?.message}）`);
  await make('读取运行记录失败：' + failed.message, 'err', 6000);
  p = await rect(`[...document.querySelectorAll('.toast.err')].at(-1).querySelector('.toast-copy')`);
  await click(p.cx, p.cy);
  await until(`navigator.clipboard.readText().then((t) => t === ${JSON.stringify('读取运行记录失败：' + failed.message + '\n请求：GET /api/scheduled/runs/r-nope')})`, '复制带上请求');
  ok(true, '「复制」= 正文 + 「请求：GET /api/…」，提示里看不到路径');
  await mouse('mouseMoved', 5, 5);
  await make('git push 失败：remote: token=e2eSecret123456 rejected', 'err', 300);

  console.log('FT134-03 重新载入后还在');
  await ev(`window.__beforeReload = true`);
  await page.send('Page.reload', {});
  await until(`!window.__beforeReload && document.documentElement.dataset.ready === '1' && !!window.loom?.command`, '刷新后就绪', 30000);
  await ev(`window.loom.command('recentToasts')`);
  await until(`!!document.querySelector('.dialog .toast-log')`, '刷新后列表弹层');
  const after = await ev(`[...document.querySelectorAll('.dialog .toast-log li')].map((li) => li.classList.contains('tl-divider') ? '— ' + li.textContent : li.querySelector('.tl-text').textContent)`);
  ok(/^— 页面重新载入于 \d\d:\d\d$/.test(after[0]), `列表最上面是重新载入的分隔线（${after[0]}）`);
  ok(after.includes('后台检查失败：exit 1') && after.includes('已删除「甲」'), '重新载入前的提示都还在');
  ok(after.includes('git push 失败：remote: token=*** rejected') && !after.some((t) => t.includes('e2eSecret')), '存下来的文字先脱敏（token 值变成 ***）');
  ok(await ev(`!document.querySelector('.dialog .tl-act')`), '重新载入后按钮不再出现（原来的代码已经不在了）');
  p = await rect(`[...document.querySelectorAll('.dialog .toast-log li')].find((li) => li.querySelector('.tl-text')?.textContent.startsWith('读取运行记录失败')).querySelector('.tl-copy')`);
  await click(p.cx, p.cy);
  await until(`navigator.clipboard.readText().then((t) => t.endsWith('请求：GET /api/scheduled/runs/r-nope'))`, '重新载入后复制仍带请求');
  ok(true, '重新载入后「复制」仍带上请求');
  ok(await ev(`!JSON.stringify(sessionStorage).includes('e2eSecret')`), 'sessionStorage 里没有原始密文');
  await key('Escape', 'Escape', 27);
  const other = await connectNewPage(chrome.port, `${BASE}/?t=${encodeURIComponent(info.token)}`);
  await other.send('Runtime.enable');
  for (let i = 0; i < 300 && !(await other.evaluate(`document.documentElement.dataset.ready === '1' && !!window.loom?.command`).catch(() => false)); i++) await sleep(100);
  await other.evaluate(`window.loom.command('recentToasts')`);
  for (let i = 0; i < 50 && !(await other.evaluate(`!!document.querySelector('.dialog .toast-log-empty')`)); i++) await sleep(100);
  ok(await other.evaluate(`!!document.querySelector('.dialog .toast-log-empty')`), '另一个窗口的列表是空的（只留在本窗口）');
  other.close();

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
console.log(failed ? `E2E（toasts）失败（${checks.length} 项通过后）` : `E2E（toasts）通过（${checks.length} 项断言）`);
process.exit(failed ? 1 : 0);
