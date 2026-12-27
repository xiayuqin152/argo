#!/usr/bin/env node
// Private real-browser DOM acceptance for manually started agent CLIs.
//
// It drives the real Loom page (real loomd + real ptyd, private HOME/XDG and
// random loopback port, fake CLI fixtures only) over the repository's tiny CDP
// client. It covers paths the pure Node tests cannot:
//   - a wrapper that outlasts the 8 s probes still becomes a Codex Agent
//   - two CLIs in the same cwd count as two Agents and keep distinct labels
//   - a user rename survives the next native observation refresh
//   - a delayed GET /api/terminals/{id} that returns after a workspace switch
//     never pollutes the new workspace
//   - Ctrl+C returns to the shell and clears the tag/count
//   - the pane aria-label names the engine, never "[object Object]"
//
// Usage: node web/dev/manual-agent-dom.mjs --base <url> --token <t> --home <dir>
//   --ws-a <id> --ws-b <id> --cwd-a <dir> --codex-id <id> --claude-id <id>
//   [--shots <prefix>]
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { launchChrome, connectPage } from './cdp.mjs';

const argv = process.argv.slice(2);
const opt = (k) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : null);
const BASE = opt('--base');
const TOKEN = opt('--token');
const HOME = opt('--home');
const WS_A = opt('--ws-a');
const WS_B = opt('--ws-b');
const CWD_A = opt('--cwd-a');
const CODEX_ID = opt('--codex-id');
const CLAUDE_ID = opt('--claude-id');
// A standalone run keeps screenshots in its own private temp dir. The Go test
// always passes --shots, so its default is isolated as well.
const SHOTS = opt('--shots') || path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'loom-manual-agent-')), 'manual-agent');
if (!BASE || !TOKEN || !HOME || !WS_A || !WS_B || !CWD_A || !CODEX_ID || !CLAUDE_ID) {
  console.error('missing arguments');
  process.exit(2);
}

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const chrome = await launchChrome();
const page = await connectPage(chrome.port);
const errors = [];
let step = 0;
const ev = (js) => page.evaluate(js);
const q = (sel) => `document.querySelector(${JSON.stringify(sel)})`;
const paneSel = (id) => `.pane[data-pane="terminal:${id}"]`;
const tabSel = (id) => `.tab[data-tab="tab-${id}"]`;

function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  console.log('  ✓', msg);
}
async function until(js, msg, timeout = 10000) {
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
  const file = `${SHOTS}-${String(++step).padStart(2, '0')}-${name}.png`;
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
  console.log('  📷', file);
  return file;
}
const MODS = { alt: 1, ctrl: 2, meta: 4, shift: 8 };
const KEYS = { Enter: 13, Escape: 27 };
async function key(k, { ctrl, shift, alt, meta } = {}) {
  const modifiers = (ctrl ? MODS.ctrl : 0) | (shift ? MODS.shift : 0) | (alt ? MODS.alt : 0) | (meta ? MODS.meta : 0);
  let code = k, keyName = k, vk = KEYS[k];
  if (/^[a-z]$/i.test(k)) { code = 'Key' + k.toUpperCase(); vk = k.toUpperCase().charCodeAt(0); keyName = shift ? k.toUpperCase() : k.toLowerCase(); }
  const text = !ctrl && !meta && !alt && keyName.length === 1 ? keyName : k === 'Enter' ? '\r' : undefined;
  await page.send('Input.dispatchKeyEvent', { type: text ? 'keyDown' : 'rawKeyDown', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers, text });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: keyName, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
}
const type = (s) => page.send('Input.insertText', { text: s });
async function click(selector, { count = 1 } = {}) {
  const r = await ev(`(() => { const e = ${selector}; if (!e) return null; e.scrollIntoView({ block: 'nearest' }); const b = e.getBoundingClientRect(); return { x: b.left + Math.min(b.width / 2, 40), y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('找不到元素：' + selector);
  await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
  for (let c = 1; c <= count; c++) {
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: c });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: c });
  }
  await sleep(150);
}
const tagVisible = (id) => `(() => { const p = ${q(paneSel(id))}; if (!p) return false; const t = p.querySelector('.pane-tag'); return !!t && !t.hidden && t.textContent.includes('未托管'); })()`;
const tabText = (id) => `${q(tabSel(id) + ' .label')}?.textContent || ''`;
const agentRow = (id) => q(`#sidebar .agent-row[data-id="agent:${id}"]`);
const noStatusbarAgents = `!${q('#statusbar .sb-item[data-key="agents"]')}`;
// The overview retains the current host's all-workspace total, independent
// of each CLI's running/waiting state and the selected workspace.
const expectOverviewCount = async (n, msg) => {
  await ev(`import('/js/overview.js').then((m) => m.openOverview({ allProjects: true }))`);
  await until(`!${q('#overview')}.hidden
    && [...document.querySelectorAll('#overview .ov-summary .ov-count')].some((e) => e.textContent === ${JSON.stringify(`共 ${n} 个 Agent`)})
    && document.querySelectorAll('#overview .ov-card').length === ${n}
    && ${n === 0 ? `${q('#overview .ov-empty h3')}?.textContent === '还没有 Agent'` : 'true'}`, msg);
  ok(await ev(noStatusbarAgents), `${msg}；旧底栏统计入口不存在`);
  await ev(`import('/js/overview.js').then((m) => m.closeOverview())`);
};
const screenText = (id) => ev(`(() => { const p = __loom.term.paneOf(${JSON.stringify(id)}); const b = p?.term?.buffer?.active; if (!b) return ''; const out = []; for (let i = 0; i < b.length; i++) { const l = b.getLine(i); if (l) out.push(l.translateToString(true)); } return out.join('\\n'); })()`);

async function focus(id) {
  await ev(`__loom.term.focusTerminal(${JSON.stringify(id)})`);
  for (let i = 0; i < 50; i++) {
    if (await ev(`document.activeElement?.classList?.contains('xterm-helper-textarea')`)) return;
    await sleep(50);
  }
  throw new Error('terminal did not take focus');
}
// A read dispatched before Ctrl+C may reach the daemon after the CLI
// has exited. Limit the expected conflict to that exact transcript.
let exitingURL;
const exitConflicts = [];
async function exitCLI(id, session) {
  await focus(id);
  const pane = `__loom.term.paneOf(${JSON.stringify(id)})`;
  const url = new URL(`/api/terminals/${id}/user-turns?session=${session}`, BASE).href;
  // loadTurns coalesces calls while a read is pending. Wait for the rail to
  // be idle and dispatch our own conditional read in the same page task.
  const etag = await until(`(async () => {
    const rail = ${pane}.rail;
    if (rail?.unmanagedSession !== ${JSON.stringify(session)} || !rail.turnsLoaded || rail.loading) return;
    const tag = rail.etag;
    await rail.loadTurns();
    return tag;
  })()`, 'first rail read retained its ETag');
  ok(validated.get(url) === etag, 'unchanged turns revalidated over HTTP');
  exitingURL = url;
  await key('c', { ctrl: true });
  await until(`!(${tagVisible(id)}) && !${agentRow(id)}
    && !${pane}.rail && !${pane}.info.unmanaged && !${pane}.chat?.identity
    && !${pane}.el.querySelector('.agent-rail-tick')`, 'exit removes tag, row, rail, cache and identity', 8000);
  exitingURL = null;
}

const validated = new Map();
async function runCommand(id, line) {
  await focus(id);
  await type(line);
  await key('Enter');
}

try {
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  await page.send('Network.enable');
  page.on('Network.responseReceived', ({ response }) => {
    if (response.status === 304) validated.set(response.url, new Headers(response.headers).get('etag'));
  });
  await page.send('Page.enable');
  page.on('Runtime.exceptionThrown', (p) => errors.push('exception: ' + (p.exceptionDetails.exception?.description || p.exceptionDetails.text)));
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error' || p.type === 'assert') errors.push('console: ' + p.args.map((a) => a.value ?? a.description).join(' ')); });
  // ExampleCorp MR badges are an unrelated integration; a private fixture has no
  // ext config, so its 400 is expected and must not mask this flow's errors.
  page.on('Log.entryAdded', (p) => {
    const { level, url, text, networkRequestId } = p.entry;
    if (level !== 'error' || url?.includes('/api/ext/example/')) return;
    if (exitingURL && url === exitingURL && networkRequestId && text.includes('409')) {
      exitConflicts.push(networkRequestId);
    } else errors.push('log: ' + text + ' ' + (url || ''));
  });
  await page.send('Page.navigate', { url: `${BASE}/?t=${TOKEN}` });
  await until(`!!(window.__loom && __loom.app && __loom.app.wsId)`, 'page booted and selected a workspace', 15000);
  await ev(`__loom.switchWorkspace(${JSON.stringify(WS_A)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(WS_A)} && __loom.term.workspaceStatus() === 'ready'`, 'workspace A ready');
  await until(`!!${q('.sb-tree')} && !!${q('.ws-card[data-ws-card="' + WS_A + '"]')} && !!${q('#statusbar')}`, 'sidebar workspace and status bar rendered');
  await expectOverviewCount(0, 'overview starts with no Agent');
  await shot('empty');

  // One CLI per terminal; both in the same cwd.
  const t1 = await ev(`__loom.term.newTerminal(${JSON.stringify(CWD_A)})`);
  ok(!!t1?.id, 'first terminal created through the page');
  await focus(t1.id);
  await runCommand(t1.id, 'echo shell-$((2+2))');
  let shellReady = false;
  for (let i = 0; i < 60 && !shellReady; i++) { shellReady = (await screenText(t1.id)).includes('shell-4'); if (!shellReady) await sleep(100); }
  ok(shellReady, 'shell answers before the delayed wrapper starts');

  // This wrapper outlasts every startup probe. The shared all-workspace
  // observation must update the pane and delivery targets as well as its row.
  await runCommand(t1.id, `${HOME}/bin/codex-slow ${CODEX_ID}`);
  await sleep(900);
  ok(!(await ev(tagVisible(t1.id))), 'slow wrapper is not identified before the real CLI starts');
  await expectOverviewCount(0, 'Agent count stays empty while only the wrapper runs');
  await until(tagVisible(t1.id), 'slow wrapper becomes a Codex Agent after exec', 30000);
  await until(`${q(tabSel(t1.id) + ' .label')}?.textContent === '浏览器 Codex'`, 'tab shows the bound native title', 5000);
  const aria1 = await ev(`${q(paneSel(t1.id))}.getAttribute('aria-label')`);
  ok(aria1.includes('Codex') && !aria1.includes('[object Object]'), 'pane aria-label names the engine (no [object Object])');
  const tip = await ev(`${q(paneSel(t1.id) + ' .pane-tag')}.title`);
  ok(tip.includes('手动启动') && tip.includes('用量') && !/可证明|不伪造|只读观测/.test(tip), 'tooltip is product-facing (manual start + usage state)');
  await expectOverviewCount(1, 'overview counts the manual Agent');
  await shot('delayed-codex');

  // Second CLI, same cwd, different engine and native title.
  const t2 = await ev(`__loom.term.newTerminal(${JSON.stringify(CWD_A)})`);
  await focus(t2.id);
  await runCommand(t2.id, `echo ready-$((3+3))`);
  for (let i = 0; i < 50 && !(await screenText(t2.id)).includes('ready-6'); i++) await sleep(100);
  await runCommand(t2.id, `${HOME}/bin/claude --session-id ${CLAUDE_ID}`);
  await until(tagVisible(t2.id), 'second CLI becomes an Agent', 6000);
  await until(`${q(tabSel(t2.id) + ' .label')}?.textContent === '浏览器 Claude'`, 'second tab has its own native title', 5000);
  await expectOverviewCount(2, 'two CLIs in the same cwd count as two overview Agents');
  ok((await ev(tabText(t1.id))) !== (await ev(tabText(t2.id))), 'two same-cwd CLIs keep distinct labels');
  await shot('two-agents');

  const shell = await ev(`__loom.term.newTerminal(${JSON.stringify(CWD_A)})`);
  await focus(shell.id);
  ok((await ev(`__loom.term.contextTerminals(__loom.app.ui.ctx).filter((t) => t.agent).length`)) === 2, 'context counts both hand-started CLIs as Agents');
  ok((await ev(`__loom.term.targetTerminal(__loom.app.ui.ctx).id`)) !== shell.id, 'default delivery chooses an Agent while a plain shell is focused');
  await ev(`window.__pickerResult = import('/js/review.js').then((m) => m.sendTextToAgent('manual Agent fixture')); true`);
  await until(`!!${q('#pa-agent')}`, 'reference picker opens for hand-started Agents');
  const options = await ev(`[...document.querySelectorAll('#pa-agent option')].map((o) => ({ value: o.value, text: o.textContent }))`);
  ok(options.some((o) => o.value === 'terminal:' + t1.id && o.text.includes('Codex')) && options.some((o) => o.value === 'terminal:' + t2.id && o.text.includes('Claude')), 'reference picker lists both Agents with terminal targets');
  await ev(`[...document.querySelectorAll('button')].find((b) => b.textContent === '取消' && b.offsetParent)?.click(); true`);
  await until(`!${q('#pa-agent')}`, 'reference picker cancelled');
  await ev(`window.loom.attention({ hostID: __loom.activeHostID(), ws: ${JSON.stringify(WS_A)}, run: 'unmanaged:' + ${JSON.stringify(t1.id)}, terminal: ${JSON.stringify(t1.id)} })`);
  ok((await ev(`__loom.term.currentTerminalId()`)) === t1.id, 'native attention target opens the hand-started Agent terminal');

  // A user rename must survive the next native observation refresh.
  await click(q(tabSel(t1.id)), { count: 2 });
  await until(`!!${q('.tab-rename[data-rename-id="' + t1.id + '"]')}`, 'rename input opened');
  await ev(`(() => { const i = ${q('.tab-rename')}; i.focus(); i.select(); })()`);
  await type('我的终端');
  await key('Enter');
  await until(`${q(tabSel(t1.id) + ' .label')}?.textContent === '我的终端'`, 'renamed tab shows the user title', 5000);
  ok(await ev(`__loom.app.terms.get(${JSON.stringify(t1.id)})?.pinned === true`), 'server marks the renamed terminal pinned');
  // Trigger another observation (empty Enter) and make sure the native title
  // does not override the pinned name.
  await runCommand(t1.id, '');
  await sleep(2200);
  ok((await ev(tabText(t1.id))) === '我的终端', 'native title does not override the user rename');
  ok((await ev(`${q(tabSel(t1.id))}.getAttribute('aria-label')`)).includes('我的终端'), 'tab aria-label keeps the user rename');
  await until(`${agentRow(t1.id)}?.textContent.includes('我的终端') && !${agentRow(t1.id)}?.textContent.includes('浏览器 Codex')`, 'sidebar uses the pinned Agent name');
  await ev(`import('/js/overview.js').then(m => m.openOverview())`);
  const renamedCard = q('.ov-card[data-run="unmanaged:' + t1.id + '"]');
  await until(`${renamedCard}?.textContent.includes('我的终端') && !${renamedCard}?.textContent.includes('浏览器 Codex')`, 'overview uses the pinned Agent name');
  await ev(`import('/js/overview.js').then(m => m.closeOverview())`);
  ok(await ev(noStatusbarAgents), 'manual Agent rename reaches tab, sidebar and overview; old status-bar entry stays absent');
  await shot('renamed');

  // Exit the second CLI (never renamed, but the same plain shell) before the
  // workspace switch: Ctrl+C must hand control back and clear its tag/count.
  await exitCLI(t2.id, CLAUDE_ID);
  await expectOverviewCount(1, 'overview count drops to one after the first exit');

  // A delayed terminal GET that returns after switching workspace must not
  // touch the new workspace's terminal map or Agent count.
  let held = null, hold = false;
  const onPaused = async (p) => {
    const url = p.request.url;
    if (hold && !held && p.request.method === 'GET' && url.includes('/api/terminals/' + t1.id)) {
      held = p.requestId;
      hold = false;
      return;
    }
    await page.send('Fetch.continueRequest', { requestId: p.requestId });
  };
  page.on('Fetch.requestPaused', onPaused);
  await page.send('Fetch.enable', { patterns: [{ urlPattern: '*/api/terminals/*', requestStage: 'Request' }] });
  hold = true;
  await runCommand(t1.id, '');
  for (let i = 0; i < 80 && !held; i++) await sleep(100);
  ok(!!held, 'terminal refresh request captured');
  await ev(`__loom.switchWorkspace(${JSON.stringify(WS_B)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(WS_B)} && __loom.term.workspaceStatus() === 'ready'`, 'workspace B ready while the old request is held', 10000);
  ok(!(await ev(`__loom.app.terms.has(${JSON.stringify(t1.id)})`)), 'workspace B terminal map has no workspace A terminal');
  await expectOverviewCount(1, 'overview all-project Agent count stays 1 in empty workspace B');
  await page.send('Fetch.continueRequest', { requestId: held });
  held = null;
  await sleep(1500);
  ok((await ev(`__loom.app.wsId`)) === WS_B, 'late response does not switch the workspace back');
  ok(!(await ev(`__loom.app.terms.has(${JSON.stringify(t1.id)})`)), 'late response does not pollute workspace B app.terms');
  await expectOverviewCount(1, 'late response keeps the overview all-project Agent count at 1');
  await shot('workspace-b');
  hold = false;
  await page.send('Fetch.disable');

  await ev(`__loom.switchWorkspace(${JSON.stringify(WS_A)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(WS_A)} && __loom.term.workspaceStatus() === 'ready'`, 'workspace A ready again');
  await until(tagVisible(t1.id), 'the manual Agent returns after switching back', 8000);
  ok((await ev(tabText(t1.id))) === '我的终端', 'pinned rename survives a workspace switch');
  await expectOverviewCount(1, 'overview count is 1 after returning to workspace A');

  // Ctrl+C returns the shell; the tag and count clear without a keypress Enter.
  await exitCLI(t1.id, CODEX_ID);
  await expectOverviewCount(0, 'overview count returns to none');
  await shot('exited');

  for (const requestId of exitConflicts) {
    const { body } = await page.send('Network.getResponseBody', { requestId });
    ok(JSON.parse(body).code === 'session_changed', 'in-flight read observed the CLI exit');
  }
  ok(errors.length === 0, 'no page exceptions or console errors' + (errors.length ? ': ' + errors.join(' | ') : ''));
  console.log('MANUAL_AGENT_DOM_OK');
} finally {
  try { page.close(); } catch { /* already closed */ }
  try { await chrome.close(); } catch { /* already gone */ }
}
