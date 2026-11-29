#!/usr/bin/env node
// FT126-03 in a real browser against a real loomd that just finished a
// cross-review round (driven by cmd/loomd TestE2ECrossReviewWritesFindingsAndCapsTaskChains;
// private HOME/XDG, fake CLIs). The two user entries of 「交给 coder」:
//   --step toast    the round's toast carries the button; one click queues the
//                   findings, and 设置 › 最近的自动化记录 shows the round as handed
//                   (a neutral row, not an error, without the button).
//   --step records  the next round is handed from its row in the records list.
//
// Usage: node web/dev/review-notice-dom.mjs --base <url> --token <t> --step toast|records [--shots <prefix>]
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { launchChrome, connectPage } from './cdp.mjs';

const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const BASE = opt('--base'), TOKEN = opt('--token'), STEP = opt('--step');
const SHOTS = opt('--shots') || path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-review-notice-')), 'review-notice');
if (!BASE || !TOKEN || !['toast', 'records'].includes(STEP)) {
  console.error('missing arguments');
  process.exit(2);
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
const ev = (js) => page.evaluate(js);
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 15000) {
  const t0 = Date.now();
  let last;
  while (Date.now() - t0 < timeout) {
    try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${STEP}-${name}.png`;
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
async function click(selector) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
  await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
}
const row = (text) => `[...document.querySelectorAll('.auto-records li')].find((li) => li.textContent.includes(${JSON.stringify(text)}))`;
const rowButton = (text, label) => `[...(${row(text)}?.querySelectorAll('button') || [])].find((b) => b.textContent === ${JSON.stringify(label)})`;

try {
  page.on('Runtime.exceptionThrown', (p) => errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text));
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 860, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.navigate', { url: `${BASE}/?t=${TOKEN}` });
  await until(`!!window.loom?.command`, '页面就绪');

  if (STEP === 'toast') {
    const toastButton = `[...document.querySelectorAll('.toast.has-action')].find((t) => t.textContent.includes('交叉审阅 1/2：P1×1'))?.querySelector('.toast-action')`;
    await until(`${toastButton}?.textContent === '交给 coder'`, '审阅这一轮弹出带「交给 coder」的提示');
    await shot('toast');
    await click(toastButton);
    await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('审阅意见已放进 coder 的输入队列'))`, '点击后提示已交给 coder');
  }
  // The user goes to the records after seeing the round's toast.
  else await until(`[...document.querySelectorAll('.toast.has-action')].some((t) => t.textContent.includes('交叉审阅 2/2'))`, '第 2 轮也弹出提示');
  ok(await ev(`window.loom.command('settingsPanel')`), '打开设置');
  const tab = `document.querySelector('.settings-tab[data-cat="automation"]')`;
  await until(`!!${tab}`, '设置里有「自动化」');
  await click(tab);
  await until(`!!${row('交叉审阅 1/2')}`, '设置里列出这一轮的记录');
  if (STEP === 'toast') {
    await until(`${row('交叉审阅 1/2')}.textContent.includes('已交给 coder') && !${rowButton('交叉审阅 1/2', '交给 coder')}`, '记录显示已交给 coder，按钮消失');
    ok(await ev(`!${row('交叉审阅 1/2')}.classList.contains('err') && ${row('交叉审阅 1/2')}.querySelector('.tl-kind').textContent === '交叉审阅'`), '审阅记录是信息类，不是红色错误');
    ok(await ev(`!!${rowButton('交叉审阅 1/2', '看意见')} && !!${rowButton('交叉审阅 1/2', 'reviewer 任务')}`), '记录可以打开意见和 reviewer 任务');
  } else {
    await until(`!!${rowButton('交叉审阅 2/2', '交给 coder')}`, '第 2 轮记录带「交给 coder」');
    // The group repaints once its switches have loaded; click after that.
    await until(`document.querySelector('.auto-records')?.closest('.set-group')?.querySelector('[data-key="crossReview"]')?.getAttribute('aria-disabled') === 'false'`, '自动化设置已读到');
    await click(rowButton('交叉审阅 2/2', '交给 coder'));
    await until(`${row('交叉审阅 2/2')}.textContent.includes('已交给 coder') && !${rowButton('交叉审阅 2/2', '交给 coder')}`, '从记录里交给 coder 后更新这一行');
  }
  await shot('records');
  ok(errors.length === 0, '页面没有未捕获异常：' + errors.join(' | '));
  console.log('REVIEW_NOTICE_DOM_OK');
} finally {
  try { page.close(); } catch { /* already closed */ }
  try { await chrome.close(); } catch { /* already gone */ }
}
