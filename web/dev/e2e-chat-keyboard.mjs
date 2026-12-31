#!/usr/bin/env node
// Actual AgentChat/ChatNavigation and shipped CSS, with private in-memory API
// data. No loomd, PTY, model CLI or user records. --seed serves the staged
// AgentChat/CSS to reproduce the pre-fix behavior; --case layout isolates it.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, opt, REPO, finishResources } from './e2e-args.mjs';
import { ownedTempDir, registerDisposer, trackTestEnv } from './test-resources.mjs';

const args = process.argv.slice(2), engine = opt(args, '--engine', 'chromium'), only = opt(args, '--case', 'all');
assert.ok(['chromium', 'webkit'].includes(engine));
assert.ok(['all', 'keyboard', 'focus', 'rebind', 'layout'].includes(only));
const out = path.resolve(opt(args, '--shots', '/tmp/argo-chat-keyboard'));
fs.mkdirSync(out, { recursive: true });
const root = ownedTempDir('argo-chat-keyboard-'), env = { ...process.env };
for (const [key, sub] of Object.entries({ HOME: 'home', XDG_CONFIG_HOME: 'config', XDG_STATE_HOME: 'state', XDG_DATA_HOME: 'data', XDG_CACHE_HOME: 'cache', XDG_RUNTIME_DIR: 'run' })) {
  env[key] = path.join(root, sub); fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
}
trackTestEnv(env);
const seed = args.includes('--seed'), overrides = new Map();
if (seed) for (const file of ['js/agent-chat.js', 'css/agent-chat.css']) overrides.set('/' + file, execFileSync('git', ['show', ':web/' + file], { cwd: REPO }));

// Serialized into the browser document. Only API results and pane plumbing
// are fakes: all controls, handlers, IME guards, navigation and layout are real.
function setupFixture(AgentChat, app, loadDrafts, setDraft) {
  const host = 'self', run = 'keyboard-run', terminal = 'keyboard-terminal';
  const native = new URLSearchParams(location.search).has('native');
  let seen = 0;
  const el = document.querySelector('#fixture-pane'), head = document.createElement('div'), hostEl = document.createElement('div');
  head.innerHTML = '<div class="acts"></div>'; head.hidden = true; hostEl.className = 'xterm-host'; el.append(head, hostEl);
  const pane = { el, head, host: hostEl, id: terminal, hostID: host, ws: 'private-fixture', agent: native ? null : { run, engine: 'claude' }, info: native ? { unmanaged: { engine: 'claude', state: 'done' } } : {}, markSeen() { seen++; }, flushOutbox() {}, refit() {}, focus() {} };
  let identity = { ...(!native && { run }), engine: 'claude', session: 'keyboard-session' };
  const calls = [];
  let card = { run, state: 'done' }, pendingReply, pendingRead, pendingStop;
  const items = Array.from({ length: 36 }, (_, i) => ({ id: 'message-' + i, offset: i, type: 'message', role: i % 2 ? 'assistant' : 'user', text: `Private fixture message ${i}\nKeyboard and layout evidence.` }));
  const snapshot = () => ({ identity, items, start: 0, end: 36, older: false, newer: false });
  app.agents.set(run, card);
  const chat = new AgentChat(pane);
  chat.api = {
    terminalChat: () => pendingRead ? new Promise((resolve, reject) => {
      pendingRead.resolve = () => { pendingRead = null; resolve(snapshot()); };
      pendingRead.reject = () => { pendingRead = null; reject(Error('private fixture read failed')); };
    }) : Promise.resolve(snapshot()),
    terminalChatNavigation: () => Promise.resolve(snapshot()), agentApprovals: async () => [],
    replyAgent: (id, body) => { calls.push(body); return new Promise((resolve, reject) => { pendingReply = { resolve: () => resolve({ status: 'sent', id: body.questionID }), reject: () => reject(Error('private fixture write failed')) }; }); },
    interruptAgent: () => new Promise((resolve, reject) => { pendingStop = { resolve: () => resolve({ sent: true, stopped: true }), reject: () => reject(Error('private fixture interrupt failed')) }; }),
  };
  chat.approvalItems = new Map(); chat.schedulePoll = () => {}; chat.canRender = () => chat.canPoll();
  window.fixture = {
    chat, calls, seen: () => seen,
    ask(id) { card = { run, state: 'waiting', unread: true, waitingIDs: [id], ask: { questionID: id, kind: 'question', text: 'Private free answer?', options: ['Continue', 'Pause'] } }; app.agents.set(run, card); chat.answeredQuestion = null; chat.renderQuestion(); },
    updateOptions(options) { card.ask = { ...card.ask, options }; chat.renderQuestion(); },
    state(state) { card = { run, state }; app.agents.set(run, card); chat.renderQuestion(); },
    settleReply(ok) { const pending = pendingReply; pendingReply = null; pending[ok ? 'resolve' : 'reject'](); },
    holdRead() { pendingRead = {}; }, releaseRead(ok = true) { pendingRead[ok ? 'resolve' : 'reject'](); },
    prepareRebind(session = 'keyboard-session-B') {
      identity = { engine: 'claude', session };
      setDraft(loadDrafts(localStorage, chat.draftStoreKey), localStorage, chat.draftStoreKey,
        `${pane.ws}:${pane.id}:${identity.session}`, { text: 'new native draft', caret: 2, refs: [], ws: pane.ws }, Date.now());
      chat.mode = 'history'; chat.stuck = false; chat.jump.hidden = false; pendingRead = {};
    },
    draft(session) { return loadDrafts(localStorage, chat.draftStoreKey).get(`${pane.ws}:${pane.id}:${session}`); },
    settleStop(ok) { const pending = pendingStop; pendingStop = null; pending[ok ? 'resolve' : 'reject'](); },
    hasRead: () => !!pendingRead?.resolve, hasStop: () => !!pendingStop,
  };
  chat.setActive(true); chat.visible = true; chat.poll();
}
const html = `<!doctype html><html lang="zh-CN" data-theme="dark"><meta charset="utf-8"><title>Private Chat keyboard fixture</title>
<link rel="stylesheet" href="/css/app.css"><link rel="stylesheet" href="/css/agent-chat.css" data-loom="agent-chat">
<style>body{display:block;padding:12px;overflow:auto}#fixture-pane{display:flex;flex-direction:column;width:720px;height:440px;min-width:0;overflow:hidden;border:0}#other{margin-top:12px}</style>
<section id="fixture-pane" class="pane-term"></section><button id="other" class="btn">Other control</button><input id="other-text" aria-label="Other input"><div id="overlays"></div>
<script type="module">import { AgentChat } from '/js/agent-chat.js';import { app } from '/js/state.js';import { loadDrafts,setDraft } from '/js/delivery-model.js';(${setupFixture.toString()})(AgentChat,app,loadDrafts,setDraft);</script></html>`;
const web = path.join(REPO, 'web'), sockets = new Set();
const server = http.createServer((req, res) => {
  const pathname = decodeURIComponent(new URL(req.url, 'http://fixture').pathname);
  if (pathname === '/') { res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' }); res.end(html); return; }
  if (pathname.startsWith('/api/')) { res.writeHead(501, { 'Content-Type': 'application/json' }); res.end('{"error":"fixture API not configured"}'); return; }
  const file = path.resolve(web, '.' + pathname);
  if (!file.startsWith(web + path.sep) || !fs.existsSync(file) || !fs.statSync(file).isFile()) { res.writeHead(404); res.end(); return; }
  const type = { '.js': 'text/javascript', '.mjs': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.woff2': 'font/woff2' }[path.extname(file)] || 'application/octet-stream';
  res.writeHead(200, { 'Content-Type': type }); res.end(overrides.get(pathname) || fs.readFileSync(file));
});
server.on('connection', socket => { sockets.add(socket); socket.on('close', () => sockets.delete(socket)); });
let browser, page, failure;
const checks = [], errors = [], rectangles = [];
const dispose = registerDisposer(async () => {
  await browser?.close();
  for (const socket of sockets) socket.destroy();
  if (server.listening) await new Promise(resolve => server.close(resolve));
});
const pass = text => { checks.push(text); console.log('PASS', engine, text); };
const frames = () => page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
try {
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(0, '127.0.0.1', resolve); });
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
  browser = await pw[engine].launch({ env, headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
  page = await browser.newPage({ viewport: { width: 1100, height: 760 } });
  page.on('pageerror', error => errors.push(error.stack || error.message));
  await page.goto(`http://127.0.0.1:${server.address().port}/`);
  await page.waitForFunction(() => !!window.fixture?.chat.identity && !fixture.chat.loading);
  await page.evaluate(() => document.fonts.ready);
  await frames();
  const free = page.getByRole('textbox', { name: '回复这个问题', exact: true });
  const input = page.locator('.chat-input'), jump = page.locator('.chat-jump'), stop = page.locator('.chat-stop'), other = page.locator('#other');
  if (only === 'all' || only === 'keyboard') {
    await page.evaluate(() => fixture.ask('free-1')); await free.fill(''); await free.press('Enter');
    assert.equal(await page.evaluate(() => fixture.calls.length), 0);
    for (const modifier of ['ctrlKey', 'metaKey']) {
      const result = await free.evaluate((el, modifier) => {
        let reachedRoot = false;
        const root = el.closest('.agent-chat'), reached = () => { reachedRoot = true; };
        root.addEventListener('keydown', reached);
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'f', [modifier]: true, bubbles: true, cancelable: true }));
        root.removeEventListener('keydown', reached);
        const opened = !fixture.chat.navigation.panel.hidden;
        fixture.chat.navigation.close(true);
        const expected = /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent) ? 'metaKey' : 'ctrlKey';
        return { reachedRoot, opened, expected: modifier === expected };
      }, modifier);
      assert.equal(result.reachedRoot, true); assert.equal(result.opened, result.expected);
    }
    const composingShortcutOwned = await free.evaluate(el => {
      el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
      el.dispatchEvent(new KeyboardEvent('keydown', { key: 'f', ctrlKey: true, metaKey: true, bubbles: true, cancelable: true }));
      el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
      return fixture.chat.navigation.panel.hidden;
    });
    assert.equal(composingShortcutOwned, true);
    pass('free-answer Ctrl/Meta+F reach Chat; platform search opens, while composition keeps its shortcut ownership');
    for (const language of ['中文回答', '日本語回答']) {
      await free.fill(language);
      const result = await free.evaluate((el, keyupFirst) => {
        el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }));
        el.setSelectionRange(1, 3);
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', keyCode: 229, isComposing: true, bubbles: true, cancelable: true }));
        fixture.updateOptions([keyupFirst ? '再确认' : '确认', '等待']);
        const preserved = el.isConnected && document.activeElement === el && el.selectionStart === 1 && el.selectionEnd === 3;
        el.dispatchEvent(new CompositionEvent('compositionend', { bubbles: true }));
        if (keyupFirst) el.dispatchEvent(new KeyboardEvent('keyup', { key: 'Enter', bubbles: true }));
        const bare = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }); el.dispatchEvent(bare);
        el.dispatchEvent(new KeyboardEvent('keyup', { key: 'Enter', bubbles: true }));
        return { preserved, prevented: bare.defaultPrevented, text: el.value };
      }, language === '日本語回答');
      assert.deepEqual(result, { preserved: true, prevented: true, text: language }); assert.equal(await page.evaluate(() => fixture.calls.length), 0); await frames();
    }
    pass('live option changes preserve the composing input, focus, selection and Enter guard');
    await free.fill('keyboard answer'); await free.press('Enter');
    await page.waitForFunction(() => fixture.calls.length === 1);
    await free.press('Enter'); await free.press('Enter'); assert.equal(await page.evaluate(() => fixture.calls.length), 1);
    await page.evaluate(() => fixture.settleReply(false));
    await page.waitForFunction(() => document.querySelector('.chat-notice').textContent.includes('回答未发送'));
    assert.equal(await free.inputValue(), 'keyboard answer');
    await free.press('Enter'); await page.waitForFunction(() => fixture.calls.length === 2);
    await page.evaluate(() => fixture.settleReply(true)); await page.waitForFunction(() => !document.querySelector('[aria-label="回复这个问题"]'));
    await page.evaluate(() => fixture.ask('free-2')); await free.fill('mouse answer'); await page.getByRole('button', { name: '回复', exact: true }).click();
    await page.waitForFunction(() => fixture.calls.length === 3); await page.evaluate(() => fixture.settleReply(true));
    pass('ordinary Enter/click share delivery; empty text, Chinese/Japanese confirm + bare redispatch and pending Enter repeats do not send; failed text retries');
  }
  if (only === 'all' || only === 'focus') {
    await page.evaluate(() => { fixture.state('done'); fixture.chat.mode = 'history'; fixture.chat.stuck = false; fixture.chat.jump.hidden = false; });
    await jump.focus(); await jump.press('Enter'); await page.waitForFunction(() => document.activeElement === fixture.chat.scroller);
    const bottom = await page.locator('.chat-scroll').evaluate(el => el.scrollTop);
    await page.keyboard.press('PageUp'); await page.waitForFunction(top => fixture.chat.scroller.scrollTop < top - 1, bottom);
    pass('keyboard latest hands focus to the scroll region when its button hides');
    for (const returnToBody of [false, true]) {
      await page.evaluate(() => { fixture.chat.mode = 'history'; fixture.chat.stuck = false; fixture.chat.jump.hidden = false; fixture.holdRead(); });
      await jump.focus(); await jump.press('Enter'); await page.waitForFunction(() => fixture.hasRead());
      await other.focus(); if (returnToBody) await other.evaluate(el => el.blur());
      await page.evaluate(() => fixture.releaseRead()); await page.waitForFunction(() => !fixture.chat.loading);
      assert.equal(await page.evaluate(() => document.activeElement === fixture.chat.scroller), false);
    }
    pass('delayed latest preserves a moved focus, including an explicit move followed by blur');
    for (const order of ['state-first', 'response-first', 'moved', 'failed']) {
      await page.evaluate(() => fixture.state('working'));
      await input.fill('草稿 keep selected text'); await input.evaluate(el => el.setSelectionRange(2, 8, 'backward'));
      await stop.focus(); await stop.press('Enter'); await page.waitForFunction(() => fixture.hasStop());
      if (order === 'moved') { await other.focus(); await other.evaluate(el => el.blur()); }
      if (order === 'failed') {
        await page.evaluate(() => fixture.settleStop(false)); await page.waitForFunction(() => document.querySelector('.chat-notice').textContent.includes('打断失败'));
        await other.focus(); await other.evaluate(el => el.blur());
      }
      if (order === 'response-first') { await page.evaluate(() => fixture.settleStop(true)); await frames(); }
      await page.evaluate(() => fixture.state('done')); await frames();
      const got = await input.evaluate(el => ({ focused: document.activeElement === el, text: el.value, start: el.selectionStart, end: el.selectionEnd, direction: el.selectionDirection }));
      assert.equal(got.focused, order === 'state-first' || order === 'response-first');
      assert.deepEqual([got.text, got.start, got.end, got.direction], ['草稿 keep selected text', 2, 8, 'backward']);
      if (order === 'state-first') { await other.focus(); await page.evaluate(() => fixture.settleStop(true)); await frames(); assert.equal(await other.evaluate(el => document.activeElement === el), true); }
      if (order === 'moved') await page.evaluate(() => fixture.settleStop(true));
    }
    pass('interrupt state/response ordering preserves exact draft selection; moved focus, failure and late responses never reclaim it');
  }
  if (['all', 'focus', 'rebind'].includes(only)) {
    await page.goto(`http://127.0.0.1:${server.address().port}/?native=1`);
    await page.waitForFunction(() => !!window.fixture?.chat.identity && !fixture.chat.loading);
    const otherText = page.locator('#other-text');
    await input.fill('old native draft');
    await input.evaluate(el => { el.setSelectionRange(3, 3); fixture.chat.saveDraft(); });
    await page.evaluate(() => { fixture.chat.mode = 'history'; fixture.chat.stuck = false; fixture.chat.jump.hidden = false; fixture.holdRead(); });
    await jump.focus(); await jump.press('Enter'); await page.waitForFunction(() => fixture.hasRead());
    await otherText.fill('editing another input');
    await page.evaluate(() => fixture.releaseRead(false)); await page.waitForFunction(() => !fixture.chat.loading);
    let got = await page.evaluate(() => ({ session: fixture.chat.identity.session, disabled: fixture.chat.input.disabled,
      text: fixture.chat.input.value, caret: fixture.chat.input.selectionStart, otherFocused: document.activeElement === document.querySelector('#other-text') }));
    assert.deepEqual(got, { session: 'keyboard-session', disabled: false, text: 'old native draft', caret: 3, otherFocused: true });
    assert.match(await page.locator('.chat-notice').textContent(), /读取失败/);
    pass('failed latest keeps the current native draft editable and preserves another text input focus');
    await page.evaluate(() => fixture.prepareRebind());
    await jump.focus(); await jump.press('Enter'); await page.waitForFunction(() => fixture.hasRead());
    await otherText.fill('editing while latest is pending');
    const seen = await page.evaluate(() => fixture.seen());
    await page.evaluate(() => fixture.releaseRead()); await page.waitForFunction(() => fixture.chat.identity.session === 'keyboard-session-B' && !fixture.chat.loading); await frames();
    await page.evaluate(() => { fixture.chat.input.dispatchEvent(new Event('select')); window.dispatchEvent(new Event('pagehide')); });
    got = await page.evaluate(() => ({ disabled: fixture.chat.input.disabled, text: fixture.chat.input.value,
      pendingCaret: fixture.chat.draftCaret, savedCaret: fixture.draft('keyboard-session-B').caret, seen: fixture.seen(),
      otherFocused: document.activeElement === document.querySelector('#other-text'), oldDraft: fixture.draft('keyboard-session') }));
    assert.equal(got.otherFocused, true);
    assert.deepEqual([got.disabled, got.text, got.pendingCaret, got.savedCaret, got.seen], [false, 'new native draft', 2, 2, seen]);
    assert.deepEqual([got.oldDraft.text, got.oldDraft.caret], ['old native draft', 3]);
    assert.equal(await page.locator('.chat-send').isEnabled(), true); assert.equal(await page.locator('.chat-attach').isEnabled(), true);
    await page.keyboard.press('End'); await page.keyboard.type(' continued');
    assert.equal(await otherText.inputValue(), 'editing while latest is pending continued');
    assert.equal(await input.inputValue(), 'new native draft');
    await other.focus();
    for (let i = 0; i < 4; i++) await page.keyboard.press('Shift+Tab');
    assert.equal(await input.evaluate(el => document.activeElement === el), true);
    await page.waitForFunction(() => fixture.chat.draftCaret === null);
    assert.deepEqual(await input.evaluate(el => [el.selectionStart, el.selectionEnd, fixture.chat.draftCaret]), [2, 2, null]);
    await page.keyboard.type('!'); assert.equal(await input.inputValue(), 'ne!w native draft');
    pass('direct latest rebind preserves continuous input and markSeen; pending caret survives background select/pagehide and restores on focus');
    await page.evaluate(() => fixture.prepareRebind('keyboard-session-C'));
    await jump.focus(); await jump.press('Enter'); await page.waitForFunction(() => fixture.hasRead());
    await otherText.focus(); await page.evaluate(() => fixture.releaseRead());
    await page.waitForFunction(() => fixture.chat.identity.session === 'keyboard-session-C' && !fixture.chat.loading);
    const box = await input.boundingBox();
    await input.click({ position: { x: Math.min(box.width - 12, 300), y: 12 } });
    assert.deepEqual(await input.evaluate(el => [el.selectionStart, el.selectionEnd, fixture.chat.draftCaret]), [16, 16, null]);
    await page.keyboard.press('Shift+ArrowLeft'); await page.keyboard.press('Shift+ArrowLeft');
    assert.deepEqual(await input.evaluate(el => [el.selectionStart, el.selectionEnd]), [14, 16]);
    await page.keyboard.type('!'); assert.equal(await input.inputValue(), 'new native dra!');
    pass('pointer focus honors the clicked caret and subsequent selected text instead of the saved draft caret');
  }
  if (only === 'all' || only === 'layout') for (const width of [200, 720]) {
    await page.evaluate(width => { document.querySelector('#fixture-pane').style.width = width + 'px'; fixture.state('done'); }, width);
    await input.fill('窄栏草稿保留'); await input.evaluate(el => { el.focus(); el.setSelectionRange(2, 6); });
    const findKey = await page.evaluate(() => /Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent) ? 'Meta+f' : 'Control+f');
    await input.press(findKey); await page.waitForFunction(() => !fixture.chat.navigation.panel.hidden); await frames();
    const query = page.getByRole('searchbox', { name: '查找本会话消息', exact: true }); await query.fill('fixture'); await frames();
    await page.waitForFunction(() => fixture.chat.navigation.window.visible.length > 0 && !fixture.chat.navigation.loading);
    const close = page.getByRole('button', { name: '关闭会话导航', exact: true });
    await query.focus(); await query.press('Tab'); await page.keyboard.press('Tab'); await page.keyboard.press('Tab');
    assert.equal(await close.evaluate(el => document.activeElement === el), true);
    const geometry = await page.locator('.agent-chat').evaluate(el => {
      const rect = node => { const r = node.getBoundingClientRect(); return { left: r.left, top: r.top, right: r.right, bottom: r.bottom, width: r.width, height: r.height }; };
      const panel = el.querySelector('.chat-find-panel'), controls = el.querySelector('.chat-find-controls'), close = controls.querySelector('[aria-label="关闭会话导航"]'), style = getComputedStyle(close);
      return { chat: rect(el), panel: rect(panel), controls: rect(controls), clientWidth: panel.clientWidth, scrollWidth: panel.scrollWidth,
        buttons: [...controls.children].map(rect), outline: parseFloat(style.outlineWidth) + parseFloat(style.outlineOffset), outlineStyle: style.outlineStyle, closeFocusVisible: close.matches(':focus-visible'), close: rect(close) };
    });
    rectangles.push({ width, ...geometry });
    assert.ok(Math.abs(geometry.chat.width - width) <= 1 && Math.abs(geometry.chat.height - 440) <= 1, JSON.stringify(geometry));
    assert.ok(geometry.scrollWidth <= geometry.clientWidth + 1, JSON.stringify(geometry));
    for (const r of geometry.buttons) assert.ok(r.width > 0 && r.height > 0 && r.left >= geometry.panel.left && r.right <= geometry.panel.right + 1 && r.top >= geometry.panel.top && r.bottom <= geometry.panel.bottom + 1, JSON.stringify(geometry));
    assert.ok(geometry.closeFocusVisible && geometry.outlineStyle !== 'none' && geometry.outline > 0, JSON.stringify(geometry));
    if (width === 200) assert.ok(geometry.close.right + geometry.outline <= geometry.panel.right + 1 && geometry.close.left - geometry.outline >= geometry.panel.left, JSON.stringify(geometry));
    await page.screenshot({ path: path.join(out, `${engine}-${width}x440.png`) });
    await close.click(); assert.equal(await page.locator('.chat-find-panel').isHidden(), true);
    assert.equal(await input.evaluate(el => document.activeElement === el && el.value === '窄栏草稿保留' && el.selectionStart === 2 && el.selectionEnd === 6), true);
    pass(`${width}x440 real container: editable query, all four control rectangles fit, keyboard close/focus ring visible, click restores draft and selection`);
  }
  assert.deepEqual(errors, []);
} catch (error) { failure = error.stack || String(error); console.error(failure); }
finally {
  try { await dispose(); } catch (error) { failure ||= error.stack || String(error); }
  const resources = await finishResources();
  fs.writeFileSync(path.join(out, 'result.json'), JSON.stringify({ engine, seed, case: only, method: 'real AgentChat/ChatNavigation and CSS in browser; fake API data; synthetic composition ordering, no native IME or daemon', checks, rectangles, errors, resources, failure, passed: !failure && !errors.length && !resources.errors.length }, null, 2));
  if (failure || errors.length || resources.errors.length) process.exitCode = 1;
}
