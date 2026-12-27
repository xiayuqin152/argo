// Regression coverage for v1.0.117 frontend fixes:
// 1. code-context.js: addQuote & moveReference route non-restored quotes to
//    p.chat.addQuoteChip when Chat mode is active instead of hidden .dq-composer.
// 2. multisend.js & quickcommands.js: floating-pane cross-host/workspace owner
//    isolation (targets, recall history, openQueue hostID, focusTerminal guard)
//    and cancellation of deferred ';' snippet lookups on blur/Escape/scope switch.
// 3. cmdblocks.js & terminals.js: sendToAgent refuses off-host/off-workspace/released
//    panes and forwards hostID to deliver().
// 4. notifyout.js: per-instance cache/reloadSeq, apiFor(hostID) pinning, disabled
//    save/add buttons until loaded (and on failed load), cross-host Undo pinning,
//    and preview timer/controller cleanup on modal close.
// 5. network-settings.js: sequenced load/test/save/gateway requests, disabled
//    in-flight Save & Unban buttons, retry buttons on load errors, and host-scoped
//    save toast.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { CodeContexts, MAX_CODE_CONTEXTS } from '../../js/code-context-model.js';
import { installCommandBlocks, CommandBlocks } from '../../js/cmdblocks.js';
import { createMultisendPage } from './support/multisend-page.mjs';
import { createDOM } from './support/overlay-dom.mjs';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('code-context.js: addQuote and moveReference route active Chat-mode panes to chat.addQuoteChip while preserving restored terminal quotes', () => {
  const src = readText('../../js/code-context.js');
  const start = src.indexOf('export function addQuote(termId, quote) {');
  const end = src.indexOf('export function finishPins(', start);
  assert.ok(start >= 0 && end > start);

  const contexts = new CodeContexts();
  const chatQuotes = [];
  let chatAccept = true;
  let composerOpened = 0;
  let rendered = 0;
  const granted = [];
  const toasts = [];
  const panes = {
    chatPane: {
      id: 'chatPane', ws: 'w1', ctx: 'root:/r', agent: { run: 'r-chat' },
      chat: { active: true, addQuoteChip: (q) => { if (!chatAccept) return false; chatQuotes.push(q); return true; } },
      el: { querySelector: () => null },
      label: () => 'Chat Agent',
    },
    termPane: {
      id: 'termPane', ws: 'w1', ctx: 'root:/r', agent: { run: 'r-term' },
      chat: { active: false },
      el: { querySelector: () => ({ focus() {} }) },
      label: () => 'Term Agent',
    },
  };
  const scopeOf = (p) => ({ ws: p.ws, context: p.ctx, terminal: p.id, run: p.agent?.run });
  const env = vm.runInNewContext(
    `${src.slice(start, end).replace(/^export /gm, '')}\n({ addQuote, moveReference })`,
    {
      paneOf: (id) => panes[id],
      validPane: (p) => !!p,
      ensureStylesheet() {},
      asset: (x) => x,
      contexts,
      scopeOf,
      MAX_CODE_CONTEXTS,
      ensureComposer: () => { composerOpened++; },
      renderCodeContexts: () => { rendered++; },
      contextTerminals: () => [],
      app: { ui: { ctx: 'root:/r' } },
      toast: (m, k) => toasts.push([m, k]),
      toastError: (m) => toasts.push([m, 'err']),
      grantPageTo: (to, tab, ws) => granted.push([to.id, tab, ws]),
      freeze: async () => ({ text: '', dirty: false }),
    },
  );

  // 1. Active Chat-mode pane receives terminal/web quotes in chat.addQuoteChip, NOT hidden .dq-composer:
  const q1 = { kind: 'terminal', label: '引用 1', text: 'out' };
  assert.equal(env.addQuote('chatPane', q1), true);
  assert.deepEqual(chatQuotes, [q1]);
  assert.equal(composerOpened, 0, 'must not open hidden .dq-composer when Chat mode is active');
  assert.equal(contexts.pinned(scopeOf(panes.chatPane)).length, 0);

  // Rejection from chat.addQuoteChip propagates false cleanly:
  chatAccept = false;
  assert.equal(env.addQuote('chatPane', { kind: 'web', label: 'web', text: 'x' }), false);
  chatAccept = true;

  // 2. Restored quotes ('restored') still use terminal CodeContexts path:
  assert.equal(env.addQuote('chatPane', { kind: 'restored', label: 'r', text: 'restored' }), true);
  assert.equal(contexts.pinned(scopeOf(panes.chatPane)).length, 1);
  assert.equal(composerOpened, 1);

  // 3. Terminal-mode quote moved via moveReference to Chat-mode pane hands off to chat.addQuoteChip & grants page:
  const webQ = { kind: 'web', label: '网页引用', text: 'page', tab: 'tab-9', ws: 'w1' };
  assert.equal(env.addQuote('termPane', webQ), true);
  const pinnedOnTerm = contexts.pinned(scopeOf(panes.termPane));
  assert.equal(pinnedOnTerm.length, 1);
  env.moveReference(pinnedOnTerm[0], panes.chatPane);
  assert.equal(contexts.pinned(scopeOf(panes.termPane)).length, 0, 'unpinned from source terminal composer');
  assert.equal(chatQuotes.at(-1), webQ, 'moved quote added to target Chat composer');
  assert.deepEqual(granted, [['chatPane', 'tab-9', 'w1']]);
});

test('multisend.js: floating pane isolates cross-host targets/history/openQueue/focusTerminal and cancels zombie ; snippet popups', async () => {
  let pendingLoad = null;
  let cachedCmds = null;
  const requestedHosts = [];
  const f = createMultisendPage({
    messageCommands: (_pid, hID) => { requestedHosts.push(['sync', hID]); return cachedCmds; },
    loadMessageCommands: (_pid, hID) => {
      requestedHosts.push(['async', hID]);
      return new Promise((resolve) => { pendingLoad = () => { cachedCmds = [{ id: 'c1', name: 'Greet', kind: 'message', text: 'hello' }]; resolve(cachedCmds); }; });
    },
  });

  // Mount floating pane on host-a, record history on host-b, verify floating pane on host-a does NOT leak host-b targets or history:
  const floatA = f.mount({ hostID: 'host-a', run: 'run-a', terminal: 'term-a', other: 'other-a' });
  const rootChip = floatA.root.querySelector('.ms-to');
  assert.equal(rootChip.hidden, false, 'multi-target chip visible while on owning host-a');

  // Record a multi-send while on host-a so detail list renders with openQueue & focusTerminal buttons:
  floatA.pick('other-a');
  const sendA = f.start(floatA, 'msg on A');
  await f.waitForPosts(2);
  f.accept(0);
  f.accept(1, 'unknown');
  await sendA.done;

  // Switch active host to host-b (without disposing floatA, simulating a floating terminal pane!)
  f.switchHost('host-b');
  const paneB = f.mount({ hostID: 'host-b', run: 'run-b', terminal: 'term-b', other: 'other-b' });
  const sendB = f.start(paneB, 'secret host-b prompt');
  await f.waitForPosts(3);
  f.accept(2);
  await sendB.done;
  assert.equal(f.history('host-b').get('run-b')[0].text, 'secret host-b prompt');

  // Repaint triggered by host switch hides floatA's multi-target chip on host-b:
  await new Promise((r) => setTimeout(r, 25));
  assert.equal(rootChip.hidden, true, 'floating pane hides active-host target picker while viewing host-b');

  // Recalling history in floatA while viewing host-b recalls ONLY host-a history, NEVER host-b!
  floatA.ta.value = '';
  floatA.ta.setSelectionRange(0, 0);
  assert.equal(floatA.addon.keydown({ key: 'ArrowUp', altKey: true, preventDefault() {} }), true);
  assert.equal(floatA.ta.value, 'msg on A', 'floating pane recalls its own host-a history, never host-b');

  // Clicking 查看队列 on floatA's detail row while on host-b passes { hostID: 'host-a' } and clicking 切到 does NOT focus wrong host's terminal:
  const detailBtns = [...floatA.root.querySelectorAll('button')];
  const queueBtn = detailBtns.find((b) => b.textContent === '查看队列');
  const goBtn = detailBtns.find((b) => b.classList.contains('ms-detail-go'));
  assert.ok(queueBtn && goBtn);
  queueBtn.onclick();
  assert.deepEqual(JSON.parse(JSON.stringify(f.queues.at(-1))), { run: 'run-a', opts: { hostID: 'host-a' } });
  goBtn.onclick();
  assert.deepEqual(f.focusedTerms, [], 'focusTerminal blocked while viewing host-b');

  // Switch back to host-a and test zombie ';' snippet cancellation on blur / Escape:
  f.switchHost('host-a');
  cachedCmds = null;
  const lastEl = f.document.createElement('div');
  lastEl.className = 'dq-composer';
  floatA.root.classList.add('dq-composer');
  floatA.ta.focus();
  floatA.ta.value = ';gr';
  floatA.ta.setSelectionRange(3, 3);
  floatA.ta.dispatchEvent({ type: 'input' });
  assert.ok(typeof pendingLoad === 'function', 'triggered async loadMessageCommands');

  // Blur textarea BEFORE loadMessageCommands resolves -> must NOT spawn zombie .ms-snippets popup!
  f.document.activeElement = f.document.body;
  floatA.ta.dispatchEvent({ type: 'blur' });
  const finishLoad = pendingLoad;
  pendingLoad = null;
  finishLoad();
  await new Promise(setImmediate);
  const snippetList = floatA.root.querySelector('.ms-snippets');
  if (snippetList) assert.equal(snippetList.hidden, true, 'blurred composer never opens zombie snippet popup');
});

test('cmdblocks.js: sendToAgent refuses off-host/off-workspace/released panes and forwards hostID to deliver', async () => {
  const toasts = [], deliveries = [];
  let focus = { hostID: 'host-b', wsID: 'ws-b' };
  let targetsCalled = 0;

  const term = {
    rows: 10,
    buffer: {
      active: {
        type: 'normal', cursorX: 0, cursorY: 2, baseY: 0, viewportY: 0,
        lines: ['$ echo hi', 'hi', '$ '],
        getLine(i) {
          const s = this.lines[i];
          return s === undefined ? undefined : { isWrapped: false, translateToString: () => s };
        },
      },
    },
    options: {},
    registerMarker: () => ({ line: 1, isDisposed: false, onDispose() {}, dispose() {} }),
    registerDecoration: () => ({ onRender: () => ({ dispose() {} }), dispose() {} }),
    scrollToLine() {}, scrollToBottom() {},
  };
  const mkEl = () => ({
    children: [], dataset: {}, style: {}, classList: { add() {}, remove() {}, toggle() {}, contains: () => false },
    append(...k) { this.children.push(...k); }, setAttribute() {}, addEventListener() {}, textContent: '',
  });
  const prevDoc = globalThis.document;
  const prevNode = globalThis.Node;
  class FakeNode {}
  globalThis.Node = FakeNode;
  globalThis.document = { createElement: () => Object.assign(new FakeNode(), mkEl()) };
  try {
    const pane = { id: 'float-shell', hostID: 'host-a', ws: 'ws-a', released: false, el: mkEl(), term, write(b) { if (typeof b === 'function') b(); } };
    const blocks = new CommandBlocks(pane);
    blocks.place = () => {};
    pane.blocks = blocks;
    const r = { b: { seq: 1, state: 'done', exit: 0, start: 1, end: 5, command: 'echo hi' }, marks: { start: { marker: { line: 1, isDisposed: false }, x: 0 }, end: { marker: { line: 2, isDisposed: false }, x: 0 } } };
    blocks.recs.set(1, r);

    const reg = new Map();
    const openMenu = installCommandBlocks({
      register: (id, def) => reg.set(id, def),
      isMac: false,
      focused: () => pane,
      focusRef: () => focus,
      targets: () => { targetsCalled++; return [{ id: 'agent-1', agent: true, alive: true }]; },
      deliver: async (payload) => { deliveries.push(payload); return { delivered: true, name: 'Agent 1' }; },
      focusTerminal() {},
      toast: (msg, kind) => toasts.push([msg, kind]),
      contextMenu: (_x, _y, items) => { openMenu.items = items; },
      copy() {},
      rerun() {},
    });

    // 1. Off-host floating shell pane is refused before targets/deliver:
    openMenu(pane)(1, 0, 0);
    openMenu.items.find((i) => i.label === '发给 Agent').onClick();
    assert.equal(targetsCalled, 0, 'must not query active-host targets for off-host pane');
    assert.equal(deliveries.length, 0);
    assert.match(toasts.at(-1)[0], /切回这个终端所在的主机和工作区/);

    // 2. Released pane is refused:
    focus = { hostID: 'host-a', wsID: 'ws-a' };
    pane.released = true;
    reg.get('sendCommandToAgent').run();
    assert.equal(deliveries.length, 0);

    // 3. Matching host & workspace forwards hostID: 'host-a' to deliver():
    pane.released = false;
    reg.get('sendCommandToAgent').run();
    await new Promise(setImmediate);
    assert.equal(deliveries.length, 1);
    assert.equal(deliveries[0].hostID, 'host-a');
    assert.equal(deliveries[0].terminal, 'agent-1');
  } finally {
    globalThis.document = prevDoc;
    if (prevNode === undefined) delete globalThis.Node;
    else globalThis.Node = prevNode;
  }
});

test('notifyout.js & network-settings.js: host-pinned APIs, pre-load disabled buttons, preview cleanup, and sequenced network requests', async () => {
  const dom = createDOM();
  let activeHost = 'host-a';
  const calls = [];
  const toasts = [];
  let modalRelease = null;

  const pending = () => { let resolve, reject; const promise = new Promise((r, j) => { resolve = r; reject = j; }); return { promise, resolve, reject }; };
  const netGates = [];
  const previewSignals = [];

  const apiByHost = (hostID) => ({
    notifyTargets: async () => {
      calls.push([hostID, 'notifyTargets']);
      if (hostID === 'host-fail') throw new Error('offline');
      return { publicUrl: `https://${hostID}.example`, targets: hostID === 'host-a' ? [{ id: 't1', name: 'BotA', kind: 'lark', url: 'https://bot.a', events: ['waiting'], enabled: true, hasSecret: true }] : [] };
    },
    notifyStatus: async () => ({ targets: [] }),
    updateNotifyTargets: async (body) => { calls.push([hostID, 'updateNotifyTargets', body]); return body; },
    restoreNotifyTarget: async (id) => { calls.push([hostID, 'restoreNotifyTarget', id]); return { publicUrl: 'https://host-a.example', targets: [] }; },
    notifyPreview: async (_req, opts) => {
      calls.push([hostID, 'notifyPreview']);
      if (opts?.signal) previewSignals.push(opts.signal);
      return new Promise(() => {}); // stays in-flight until aborted on modal close!
    },
    testNotifyTarget: async () => ({}),
    notifyHistory: async () => ({ records: [] }),
    retryNotifyDelivery: async () => ({}),
    networkProxy: () => { const g = pending(); netGates.push({ kind: 'load', hostID, ...g }); return g.promise; },
    testNetworkProxy: () => { const g = pending(); netGates.push({ kind: 'test', hostID, ...g }); return g.promise; },
    setNetworkProxy: (d) => { const g = pending(); netGates.push({ kind: 'save', hostID, draft: d, ...g }); return g.promise; },
    gatewayRefusals: async () => ({ enabled: true, refusals: [{ address: '198.51.100.9', banned: true, reasons: 'bad token', total: 3, last: '1m' }] }),
    gatewayDisconnects: async () => ({ disconnects: [] }),
    unbanGateway: (addr) => { const g = pending(); netGates.push({ kind: 'unban', hostID, addr, ...g }); return g.promise; },
  });

  const h = (sel, ...parts) => {
    const props = parts[0] && typeof parts[0] === 'object' && !parts[0].nodeType ? parts.shift() : {};
    const el = dom.document.createElement(sel.split(/[.#]/)[0] || 'div');
    for (const m of sel.matchAll(/([.#])([\w-]+)/g)) {
      if (m[1] === '#') el.id = m[2]; else el.classList.add(m[2]);
    }
    for (const [k, v] of Object.entries(props)) {
      if (k.startsWith('on') && typeof v === 'function') { el[k] = v; el.addEventListener(k.slice(2), v); }
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (v != null && v !== false) el.setAttribute(k, v === true ? '' : v);
    }
    for (const p of parts.flat(Infinity)) if (p != null && p !== false) el.append(p);
    return el;
  };
  const put = (el, ...kids) => el.replaceChildren(...kids.flat(Infinity).filter((x) => x != null && x !== false));
  const ctx = vm.createContext({
    document: dom.document, AbortController, Event: class { constructor(t) { this.type = t; } },
    Date, String, Array, Map, Set, Object, Promise, queueMicrotask, setTimeout, clearTimeout,
  });
  const syn = (vals) => new vm.SyntheticModule(Object.keys(vals), function () {
    for (const [k, v] of Object.entries(vals)) this.setExport(k, v);
  }, { context: ctx });
  const notifyModel = await import('../../js/notifyout-model.js');
  const netModel = await import('../../js/network-model.js');
  const gwRefusals = await import('../../js/gateway-refusals.js');
  const gwDrops = await import('../../js/gateway-disconnects.js');
  const busHandlers = new Map();
  const testBus = {
    on(ev, fn) { if (!busHandlers.has(ev)) busHandlers.set(ev, new Set()); busHandlers.get(ev).add(fn); return () => busHandlers.get(ev).delete(fn); },
    emit(ev, d) { for (const fn of [...(busHandlers.get(ev) || [])]) fn(d); },
  };
  const deps = {
    './util.js': { h, put, icon: () => h('svg'), bus: testBus, asset: (x) => x, ensureStylesheet() {} },
    './time-text.js': { whenText: () => '10:00' },
    './api.js': { apiFor: apiByHost, onLinkRecovery() {} },
    './host-client.js': { activeHostID: () => activeHost },
    './ui.js': {
      modal: () => new Promise((r) => { modalRelease = r; }),
      toast: (m, k, opts) => toasts.push({ m, k, opts }),
      keyboardFocusIn: () => false,
    },
    './error-detail.js': { showError: (el, e, p) => { el.textContent = p + e.message; }, errorView: (e, p) => p + e.message },
    './digest.js': { digestSettings: () => null },
    './error-model.js': { errorLine: (e) => e.message },
    './notifyout-model.js': notifyModel,
    './bridge.js': { inNativeShell: () => false },
    './gateway-refusals.js': gwRefusals,
    './network-model.js': netModel,
    './gateway-disconnects.js': gwDrops,
  };

  const notifyMod = new vm.SourceTextModule(await readFile(new URL('../../js/notifyout.js', import.meta.url), 'utf8'), { context: ctx });
  await notifyMod.link((n) => syn(deps[n]));
  await notifyMod.evaluate();

  // 1. Mount notifyOutSettings while hidden: saveBase and add start disabled before load!
  const hiddenHost = h('div', { hidden: true });
  dom.document.body.append(hiddenHost);
  const groupA = notifyMod.namespace.notifyOutSettings();
  hiddenHost.append(groupA);
  const [addBtnA, saveBaseA] = [groupA.querySelector('.nw-head button'), groupA.querySelector('.nw-base-row button')];
  assert.equal(addBtnA.disabled, true, 'add disabled before initial load');
  assert.equal(saveBaseA.disabled, true, 'saveBase disabled before initial load');

  // Reveal & load on host-a:
  hiddenHost.hidden = false;
  const groupA2 = notifyMod.namespace.notifyOutSettings();
  dom.document.body.append(groupA2);
  testBus.emit('settings-visibility');
  await new Promise(setImmediate);
  await new Promise(setImmediate);
  assert.equal(groupA2.querySelector('.nw-base-row button').disabled, false, 'enabled once loaded');

  // Open edit modal on host-a -> starts notifyPreview -> close modal -> preview signal aborted!
  const editBtn = [...groupA2.querySelectorAll('button')].find((b) => b.getAttribute('aria-label') === '编辑 BotA');
  assert.ok(editBtn);
  const editDone = editBtn.onclick();
  await new Promise(setImmediate);
  assert.equal(previewSignals.length, 1);
  assert.equal(previewSignals[0].aborted, false);
  modalRelease(null);
  await editDone;
  assert.equal(previewSignals[0].aborted, true, 'closing edit modal aborts in-flight notifyPreview');

  // Delete BotA on host-a, switch to host-b, click Undo -> restoreNotifyTarget hits host-a, NOT host-b!
  const delBtn = [...groupA2.querySelectorAll('button')].find((b) => b.getAttribute('aria-label') === '删除 BotA');
  await delBtn.onclick({ currentTarget: delBtn });
  const undoToast = toasts.find((t) => t.opts?.action?.label === '撤销');
  assert.ok(undoToast);
  activeHost = 'host-b';
  groupA2.remove();
  await undoToast.opts.action.run();
  assert.deepEqual(calls.filter((c) => c[1] === 'restoreNotifyTarget'), [['host-a', 'restoreNotifyTarget', 't1']],
    'Undo after switching to host-b still restores on originating host-a');

  // Failed load on host-fail keeps buttons disabled so Save cannot wipe targets:
  activeHost = 'host-fail';
  const groupFail = notifyMod.namespace.notifyOutSettings();
  dom.document.body.append(groupFail);
  testBus.emit('settings-visibility');
  await new Promise(setImmediate);
  await new Promise(setImmediate);
  assert.equal(groupFail.querySelector('.nw-head button').disabled, true);
  assert.equal(groupFail.querySelector('.nw-base-row button').disabled, true);

  // 2. Test network-settings.js: retry button on load error, out-of-order testNetworkProxy ignored, and cross-host save toast suppressed!
  activeHost = 'host-a';
  const netMod = new vm.SourceTextModule(await readFile(new URL('../../js/network-settings.js', import.meta.url), 'utf8'), { context: ctx });
  await netMod.link((n) => syn(deps[n]));
  await netMod.evaluate();

  const netBox = h('div');
  dom.document.body.append(netBox);
  netMod.namespace.networkSettings(netBox);
  await new Promise(setImmediate);

  // Fail initial networkProxy load -> renders Retry button!
  netGates.find((g) => g.kind === 'load').reject(new Error('timeout'));
  await new Promise(setImmediate);
  const retryBtn = [...netBox.querySelectorAll('button')].find((b) => b.textContent === '重试');
  assert.ok(retryBtn, 'failed networkProxy load renders a Retry button');
  retryBtn.onclick();
  netGates.filter((g) => g.kind === 'load').at(-1).resolve({ mode: 'custom', proxy: 'http://127.0.0.1:8080', noProxyMode: 'append', noProxy: [] });
  await new Promise(setImmediate);

  // Click 测试连接 twice; second resolves ok FIRST, first resolves failure SECOND -> stale first result ignored!
  const testBtn = [...netBox.querySelectorAll('button')].find((b) => b.textContent === '测试连接');
  testBtn.onclick();
  testBtn.onclick();
  const [test1, test2] = netGates.filter((g) => g.kind === 'test');
  test2.resolve({ ok: true, via: 'proxy', ms: 12, status: 200 });
  await new Promise(setImmediate);
  assert.match(netBox.querySelector('.net-result').textContent, /连接成功/);
  test1.resolve({ ok: false, via: 'proxy', ms: 15000, error: 'i/o timeout' });
  await new Promise(setImmediate);
  assert.match(netBox.querySelector('.net-result').textContent, /连接成功/, 'stale earlier test result must not clobber newer success');

  // Click 保存, switch activeHost to host-b while in-flight -> saves to host-a without firing misleading toast on host-b!
  const toastsBeforeSave = toasts.length;
  const saveBtn = [...netBox.querySelectorAll('button')].find((b) => b.textContent === '保存');
  saveBtn.onclick();
  assert.equal(saveBtn.disabled, true, 'save button disabled while in flight');
  activeHost = 'host-b';
  netGates.find((g) => g.kind === 'save').resolve({ mode: 'custom', proxy: 'http://127.0.0.1:8080', noProxyMode: 'append', noProxy: [] });
  await new Promise(setImmediate);
  assert.equal(toasts.length, toastsBeforeSave, 'hostless save toast suppressed after switching to host-b');
});
