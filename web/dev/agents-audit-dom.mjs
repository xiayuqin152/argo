#!/usr/bin/env node
// Browser half of TestAgentAuditSidebarStates: with the real loomd and a fake
// Claude CLI already in the states under test, open the page at ~1280 and
// ~900 px wide and check that each Agent row in the sidebar shows the title
// and state loomd computed, then save a screenshot of each width.
//
// Usage: node web/dev/agents-audit-dom.mjs --base <url> --token <t> --ws <id>
//   --expect <json: {terminalId: {scenario, state, title}}> --shots <prefix>
import fs from 'node:fs';
import path from 'node:path';
import { launchChrome, connectPage } from './cdp.mjs';

const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const BASE = opt('--base'), TOKEN = opt('--token'), WS = opt('--ws'), SHOTS = opt('--shots');
const expect = JSON.parse(fs.readFileSync(opt('--expect'), 'utf8'));
if (!BASE || !TOKEN || !WS || !SHOTS) { console.error('missing arguments'); process.exit(2); }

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
    await sleep(150);
  }
  throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
}
async function shot(name) {
  const r = await page.send('Page.captureScreenshot', { format: 'png' });
  const file = `${SHOTS}-${name}.png`;
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
}
const rows = () => ev(`[...document.querySelectorAll('.agent-row')].map((r) => ({ id: r.id || r.dataset.id || '', label: r.getAttribute('aria-label') || '', text: r.textContent, w: r.getBoundingClientRect().width, h: r.getBoundingClientRect().height }))`);

try {
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Page.enable');
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Log.entryAdded', (p) => {
    if (p.entry.level === 'error' && !(p.entry.url || '').includes('/api/ext/example/')) errors.push('log: ' + p.entry.text + ' ' + (p.entry.url || ''));
  });
  for (const [width, height, name] of [[1280, 800, 'w1280'], [900, 800, 'w900']]) {
    await page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
    await page.send('Page.navigate', { url: `${BASE}/?t=${TOKEN}` });
    await until(`!!(window.__loom && __loom.app && __loom.app.wsId)`, 'page booted', 20000);
    await ev(`__loom.switchWorkspace(${JSON.stringify(WS)})`);
    await until(`__loom.app.wsId === ${JSON.stringify(WS)} && __loom.term.workspaceStatus() === 'ready'`, 'workspace ready');
    await until(`document.querySelectorAll('.agent-row').length >= ${Object.keys(expect).length}`, `${Object.keys(expect).length} agent rows in the sidebar`);
    // the cards arrive over the page's own socket: wait until each row shows its state
    for (const [id, want] of Object.entries(expect)) {
      await until(`(() => { const r = [...document.querySelectorAll('.agent-row')].find((x) => (x.getAttribute('aria-label') || '').includes(${JSON.stringify(want.title)})); return !!r && r.getAttribute('aria-label').includes(${JSON.stringify(want.state)}); })()`,
        `[${width}] ${want.scenario}: row "${want.title}" shows 「${want.state}」`);
      ok(true, `[${width}] ${want.scenario}: row shows 「${want.state}」 for "${want.title}"`);
    }
    const list = await rows();
    ok(list.every((r) => r.w > 20 && r.h > 10), `[${width}] every Agent row is rendered with a size`);
    await shot(name);
  }
  ok(errors.length === 0, '页面没有 JS 错误' + (errors.length ? '：' + errors.join(' | ') : ''));
  console.log('AGENTS_AUDIT_DOM_OK');
} catch (e) {
  console.error(e.message);
  if (errors.length) console.error(errors.join('\n'));
  try { await shot('failure'); } catch { /* page gone */ }
  process.exitCode = 1;
} finally {
  page.close();
  await chrome.close();
}
