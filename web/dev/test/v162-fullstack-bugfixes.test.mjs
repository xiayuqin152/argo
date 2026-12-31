// Regression tests for Stage 58 (v1.0.162) 18 Web Frontend bugfixes:
//   WCM-01..06, WMH-01..06, WEB-TFB-01..06
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as sessionViewModel from '../../js/session-view-model.js';
import { safeTSVCell, tableTSV } from '../../js/table-model.js';
import { parseRichMarkdown, richSchema } from '../../js/rich-markdown-model.js';
import { EditorState } from '../../vendor/rich-markdown/rich-markdown.mjs';
import { HostScopedMap, HostScopedSet, setHostDirectory, setActiveHost, activeHostID, sameHostID, workspaceKey } from '../../js/host-client.js';
import { beginNavigation, navigationIntent } from '../../js/navigation.js';
import * as browserModel from '../../js/browser-model.js';
import { hasFiles, isVscodeDrag } from '../../js/drop-format.js';
import { isRemoteDrag, readRemoteDrag } from '../../js/xfer-format.js';
import { waitingSeenRead, waitingSeenReceipt } from '../../js/waiting-seen-reads.js';
import { unseenOf, markAllSeen, keepUnread as keepUnreadModel } from '../../js/seen-all-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const setupHosts = () => setHostDirectory([
  { id: 'self', name: 'Local', local: true },
  { id: 'host-a', name: 'Host A' },
  { id: 'host-b', name: 'Host B' },
]);

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const settle = async (n = 12) => { for (let i = 0; i < n; i++) await Promise.resolve(); };
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

// ---------------- WCM-01: SessionPane.more empty live refresh ----------------

test('WCM-01: SessionPane.more({ quiet: true }) does not flash bottomEl, leak empty pages, or evict >240 visible nodes on empty refreshes', async () => {
  const reads = [];
  class Element {
    constructor(sel) {
      this.selector = sel;
      this.children = [];
      this.dataset = {};
      this.value = '';
      this.hidden = false;
      this.parent = null;
      this.scrollTop = 0;
      this.scrollHeight = 5000;
      this.clientHeight = 400;
      this.offsetTop = 0;
      this.offsetHeight = 20;
      this.classList = { add() {}, toggle() {} };
    }
    append(...nodes) {
      for (const n of nodes.filter((x) => x != null && x !== false)) {
        if (n instanceof Element) n.parent = this;
        this.children.push(n);
      }
    }
    prepend(...nodes) {
      const added = nodes.filter((x) => x != null && x !== false);
      for (const n of added) if (n instanceof Element) n.parent = this;
      this.children.unshift(...added);
    }
    replaceChildren(...nodes) {
      for (const c of this.children) if (c instanceof Element) c.parent = null;
      this.children = [];
      this.append(...nodes.flat(Infinity));
    }
    remove() {
      if (this.parent) {
        const idx = this.parent.children.indexOf(this);
        if (idx >= 0) this.parent.children.splice(idx, 1);
        this.parent = null;
      }
    }
    addEventListener() {}
    focus() {}
    get childElementCount() { return this.children.length; }
    get textContent() { return this.children.map((x) => (x instanceof Element ? x.textContent : String(x ?? ''))).join(''); }
    set textContent(v) { this.children = v === '' ? [] : [String(v)]; }
  }
  const h = (sel, attrs, ...children) => {
    if (!attrs || attrs instanceof Element || Array.isArray(attrs) || typeof attrs !== 'object') {
      children.unshift(attrs);
      attrs = {};
    }
    const el = Object.assign(new Element(sel), attrs);
    el.replaceChildren(...children);
    return el;
  };
  const timers = new Map();
  let timerID = 0;
  let observer = null;
  const eventMap = new Map();
  const bus = {
    on(name, fn) {
      if (!eventMap.has(name)) eventMap.set(name, new Set());
      eventMap.get(name).add(fn);
      return () => eventMap.get(name)?.delete(fn);
    },
    emit(name, val) { for (const fn of [...(eventMap.get(name) || [])]) fn(val); },
  };
  const context = {
    ...sessionViewModel,
    h,
    bus,
    app: { wsId: 'w1' },
    api: {
      sessionTranscript(id, query) {
        const d = deferred();
        reads.push({ id, query, ...d });
        return d.promise;
      },
    },
    document: { hidden: false, addEventListener() {}, removeEventListener() {} },
    IntersectionObserver: class { constructor(fn) { observer = { fn }; } observe() {} disconnect() {} },
    pendingJumps: new Map(),
    NEAR: 240,
    cliLogo: () => null,
    cliLabel: (x) => x,
    timeTag: () => null,
    toast() {},
    toastError() {},
    confirmDialog: async () => true,
    closePane() {},
    visiblePane: () => true,
    renderMarkdown: (t) => [t],
    renderPersonaRelay: (t) => h('aside.chat-relay', t),
    createPaneCloseButton: () => null,
    openExternal() {},
    openAnswer() {},
    checkAnswerSource() {},
    copyLater: async () => {},
    activeHostID: () => 'host-a',
    launchNativeSession: async () => 'done',
    sessionCliChoice: () => ({ placeholder: '', options: [{ value: 'claude', label: 'Claude' }] }),
    cachedProfiles: () => [],
    refreshProfiles: async () => [],
    requestAnimationFrame: (fn) => fn(),
    setTimeout(fn) { const id = ++timerID; timers.set(id, fn); return id; },
    clearTimeout(id) { timers.delete(id); },
  };
  const soonLine = read('js/util.js').match(/^export const soon = .*;$/m)[0].replace('export ', '');
  const src = read('js/session-view.js');
  const body = src.slice(src.indexOf('class SessionPane'), src.indexOf("registerPaneType('session'"));
  vm.runInNewContext(`${soonLine}\n${body}\nthis.SessionPane = SessionPane;`, context);

  const pane = new context.SessionPane({ id: 's1', engine: 'claude', title: 'Large Session', ws: 'w1' });
  observer.fn([{ isIntersecting: true }]);
  // Initial load with 260 items (> maxDomNodes = 240)
  const items260 = Array.from({ length: 260 }, (_, i) => ({ type: 'message', role: 'user', text: `msg-${i}`, at: '2026-12-24T00:00:00Z' }));
  reads[0].resolve({
    id: 's1', engine: 'claude', title: 'Large Session', context: 'ctx', cwd: '/repo',
    start: 100, end: 5000, older: true, newer: false, items: items260,
  });
  await settle();
  assert.equal(pane.listEl.children.length, 260);
  assert.equal(pane.pages.length, 1);
  assert.equal(pane.bottomEl.hidden, true);

  // Trigger 3 unrelated workspace agent-event refreshes that return empty after=5000 pages
  for (let rev = 1; rev <= 3; rev++) {
    bus.emit('agent-event', { ws: 'w1', run: 'other-run', revision: rev, hostID: 'host-a' });
    for (const fn of [...timers.values()]) { timers.clear(); fn(); }
    assert.equal(pane.bottomEl.hidden, true, 'quiet background refresh never flashes bottomEl');
    reads.at(-1).resolve({
      id: 's1', engine: 'claude', title: 'Large Session', context: 'ctx', cwd: '/repo',
      start: 5000, end: 5000, older: true, newer: false, items: [],
    });
    await settle();
  }
  assert.equal(pane.pages.length, 1, 'empty live-refresh pages are never pushed onto this.pages');
  assert.equal(pane.listEl.children.length, 260, 'visible >240 transcript nodes are never evicted by empty refreshes');
  assert.equal(pane.start, 100);
  assert.equal(pane.end, 5000);

  // Empty page whose cursor DOES advance (e.g., skipped oversized record) updates contiguous boundary cursor
  bus.emit('agent-event', { ws: 'w1', run: 'other-run', revision: 4, hostID: 'host-a' });
  for (const fn of [...timers.values()]) { timers.clear(); fn(); }
  reads.at(-1).resolve({
    id: 's1', engine: 'claude', title: 'Large Session', context: 'ctx', cwd: '/repo',
    start: 5000, end: 5200, older: true, newer: false, items: [],
  });
  await settle();
  assert.equal(pane.pages.length, 1);
  assert.equal(pane.end, 5200);
  assert.equal(pane.pages[0].end, 5200, 'boundary page end cursor advances contiguously');
});

// ---------------- WCM-02: AgentChat.syncNodes & ChatDelegations.showExtra ----------------

test('WCM-02: syncNodes removes eclipsed duplicate-ID nodes and ChatDelegations.showExtra avoids leaking empty-id rows or serializing row.tool', () => {
  const dom = createDOM();
  const patchDOMNode = (el) => {
    if (!el.replaceWith) {
      el.replaceWith = (fresh) => {
        if (!el.parentNode) return;
        const p = el.parentNode;
        const idx = p.childNodes.indexOf(el);
        if (fresh.parentNode) fresh.remove();
        if (idx >= 0) {
          p.childNodes.splice(idx, 1, fresh);
          el.parentNode = null;
          fresh.parentNode = p;
        }
      };
    }
    if (!el.insertBefore) {
      el.insertBefore = (node, ref) => {
        if (node.parentNode) node.remove();
        if (!ref) { el.append(node); return node; }
        const idx = el.childNodes.indexOf(ref);
        if (idx >= 0) {
          el.childNodes.splice(idx, 0, node);
          node.parentNode = el;
        } else {
          el.append(node);
        }
        return node;
      };
    }
    return el;
  };
  const chatSrc = read('js/agent-chat.js');
  const syncStart = chatSrc.indexOf('  syncNodes(');
  const syncEnd = chatSrc.indexOf('  sameTranscriptValue(', syncStart);
  const syncObj = vm.runInNewContext(`({ ${chatSrc.slice(syncStart, syncEnd)} })`, {
    promptObserver: { unobserve() {} },
    programmaticToggle: new WeakMap(),
  });

  const parent = patchDOMNode(dom.document.createElement('div'));
  const makeNode = (it) => {
    const el = patchDOMNode(dom.document.createElement('div'));
    el.textContent = it.label;
    return el;
  };
  // Even if caller passes duplicate empty IDs, syncNodes never leaks orphaned nodes across ticks
  for (let tick = 0; tick < 4; tick++) {
    syncObj.syncNodes(parent, [{ id: '', label: `a-${tick}` }, { id: '', label: `b-${tick}` }], makeNode, null, false);
    assert.equal(parent.children.length, 2, `tick ${tick}: parent.children never grows past 2`);
  }

  // Verify ChatDelegations.showExtra assigns unique wrapper IDs without mutating row.id and excludes row.tool from keyOf
  const delSrc = read('js/agent-chat-delegation.js');
  const showStart = delSrc.indexOf('  showExtra(group) {');
  const showEnd = delSrc.indexOf('  updateGroup(group, children) {', showStart);
  const capturedKeys = [];
  const h = (tag, attrs, ...kids) => {
    const [elTag, ...cls] = tag.split('.');
    const el = patchDOMNode(dom.document.createElement(elTag || 'div'));
    if (cls.length) el.className = cls.join(' ');
    if (attrs && typeof attrs === 'object' && !attrs.nodeType) {
      if (attrs.dataset) Object.assign(el.dataset, attrs.dataset);
      if (attrs.onclick) el.onclick = attrs.onclick;
    } else if (attrs) {
      kids.unshift(attrs);
    }
    for (const k of kids) {
      if (k == null || k === false) continue;
      el.append(k);
    }
    return el;
  };
  const delObj = vm.runInNewContext(`({ ${delSrc.slice(showStart, showEnd)} })`, {
    h,
    rowElapsed: () => '2s',
    openDelegateSide: () => {},
    setText: (el, t) => { el.textContent = t; },
  });
  delObj.chat = {
    p: { id: 't1' },
    syncNodes(p, items, make, update, transcript, keyOf) {
      if (keyOf) for (const it of items) capturedKeys.push(JSON.stringify(keyOf(it)));
      return syncObj.syncNodes(p, items, make, update, transcript, keyOf);
    },
  };

  const extra = patchDOMNode(dom.document.createElement('div'));
  const more = patchDOMNode(dom.document.createElement('button'));
  const rows = [
    { id: '', tone: 'active', title: 'worker-1', state: '启动中', started: '', tool: { id: 'tu-1', bigOutput: 'X'.repeat(5000) } },
    { id: '', tone: 'active', title: 'worker-2', state: '启动中', started: '', tool: { id: 'tu-2', bigOutput: 'Y'.repeat(5000) } },
    { id: '', tone: 'failed', title: 'worker-3', state: '失败', started: '', tool: null },
  ];
  const group = { additional: rows, extra, more, limit: 12 };
  for (let tick = 0; tick < 5; tick++) {
    capturedKeys.length = 0;
    delObj.showExtra(group);
    assert.equal(extra.children.length, 3, `tick ${tick}: exact 3 delegate-line nodes`);
    assert.equal(rows[0].id, '', 'row.id stays unmutated so isOngoing(row) semantics are preserved');
    assert.equal(extra.children[0]._row, rows[0], 'line._row points to original row');
    assert.ok(capturedKeys.every((k) => !k.includes('bigOutput')), 'keyOf omits heavy row.tool payload');
  }
});

// ---------------- WCM-03: delivery.js sendAsFile ----------------

test('WCM-03: sendAsFile aborts on close, never closes a replacement composer, and dispatches with "auto" instead of stale lastWhen', async () => {
  setupHosts(); setActiveHost('host-a');
  const deliverySrc = read('js/delivery.js');
  const start = deliverySrc.indexOf('  let uploadCtl = null;');
  const end = deliverySrc.indexOf('  // AG-15:', start);
  const block = deliverySrc.slice(start, end);

  const makeHarness = () => {
    const sentModes = [];
    const closeCalls = [];
    const uploadSignals = [];
    let uploadNext = () => Promise.resolve([{ path: '/tmp/uploaded.txt' }]);
    let activeRun = 'run-1';
    const composers = new HostScopedMap();
    const app = { wsId: 'w1' };
    const el = { isConnected: true };
    composers.bound('host-a').set('t1', { el, run: 'run-1' });
    const ta = { value: 'x'.repeat(300 * 1024), readOnly: false };
    const notice = { textContent: '', dataset: {} };
    const asFile = { disabled: false };
    const state = { sending: false, lastWhen: 'interrupt' };
    const ctx = {
      id: 't1',
      hostID: 'host-a',
      ws: 'w1',
      app,
      el,
      ta,
      notice,
      asFile,
      state,
      composers,
      AbortController,
      FormData: class { append() {} },
      File: class { constructor(parts, name) { this.name = name; } },
      activeHostID: () => activeHostID(),
      agentActive: () => activeRun === 'run-1',
      composerAlive: () => activeHostID() === 'host-a' && app.wsId === 'w1' && activeRun === 'run-1' && el.isConnected && composers.bound('host-a').get('t1')?.el === el,
      closeComposer: (cid, opts) => { composers.bound('host-a').delete(cid); closeCalls.push([cid, opts]); },
      setBusy: () => {},
      showSize: () => {},
      grow: () => {},
      M: {
        TEXT_MAX: 256 * 1024,
        textSize: (s) => ({ bytes: s.length }),
        attachmentNote: (p) => `@${p}\nattached`,
      },
      hostApi: {
        upload: (_form, opts) => { uploadSignals.push(opts?.signal || null); return uploadNext(); },
      },
      send: async (when) => { sentModes.push(when); },
    };
    vm.runInNewContext(`${block}\nthis.sendAsFile = sendAsFile; this.abortUpload = () => { uploadCtl?.abort(); uploadCtl = null; };`, ctx);
    return { ctx, ta, state, composers, sentModes, closeCalls, uploadSignals, setUpload: (fn) => { uploadNext = fn; }, setRun: (r) => { activeRun = r; }, el };
  };

  // 1. Closing composer mid-upload aborts upload signal and never dispatches send()
  const h1 = makeHarness();
  const up1 = deferred();
  h1.setUpload(() => up1.promise);
  const p1 = h1.ctx.sendAsFile();
  assert.equal(h1.uploadSignals[0]?.aborted, false);
  h1.el.isConnected = false;
  h1.composers.bound('host-a').delete('t1');
  h1.ctx.abortUpload();
  assert.equal(h1.uploadSignals[0]?.aborted, true, 'unmask aborts in-flight upload');
  up1.resolve([{ path: '/tmp/msg1.txt' }]);
  await p1;
  assert.deepEqual(h1.sentModes, [], 'closed composer never sends after upload');

  // 2. Replacement composer c2 on same terminal id when run-1 ends is NEVER closed by c1's late upload resolution
  const h2 = makeHarness();
  const up2 = deferred();
  h2.setUpload(() => up2.promise);
  const p2 = h2.ctx.sendAsFile();
  const replacementEl = { isConnected: true };
  h2.setRun('run-2');
  h2.composers.bound('host-a').set('t1', { el: replacementEl, run: 'run-2' });
  up2.resolve([{ path: '/tmp/msg2.txt' }]);
  await p2;
  assert.equal(h2.composers.bound('host-a').get('t1')?.el, replacementEl, 'replacement composer c2 stays open');
  assert.deepEqual(h2.closeCalls, []);
  assert.deepEqual(h2.sentModes, []);

  // 3. Live composer with stale state.lastWhen='interrupt' sends with 'auto'
  const h3 = makeHarness();
  await h3.ctx.sendAsFile();
  assert.deepEqual(h3.sentModes, ['auto'], 'sendAsFile always dispatches with auto rather than stale lastWhen');
});

// ---------------- WCM-04: BG50-02 TSV formula-injection escaping ----------------

test('WCM-04: safeTSVCell and session-markdown tableToTSV neutralize spreadsheet formulas while keeping numbers/placeholders and handling NodeList', () => {
  assert.equal(safeTSVCell('=HYPERLINK("https://evil.example","x")'), '\'=HYPERLINK("https://evil.example","x")');
  assert.equal(safeTSVCell('+cmd|\'/C calc\'!A0'), '\'+cmd|\'/C calc\'!A0');
  assert.equal(safeTSVCell('-cmd|\'/C calc\'!A0'), '\'-cmd|\'/C calc\'!A0');
  assert.equal(safeTSVCell('@SUM(A1:A2)'), '\'@SUM(A1:A2)');
  assert.equal(safeTSVCell('-0.5'), '-0.5');
  assert.equal(safeTSVCell('+3.2%'), '+3.2%');
  assert.equal(safeTSVCell('-'), '-');
  assert.equal(safeTSVCell('—'), '—');
  assert.equal(safeTSVCell('\\frac{a}{b}'), '\\frac{a}{b}');

  // Evaluate session-markdown.js in unmodule VM WITHOUT safeTSVCell injected (matching legacy VM tests)
  const mdCode = read('js/session-markdown.js').replace(/^import .*;\n/gm, '').replaceAll('export ', '');
  const fn = vm.runInNewContext(`${mdCode}\n({ tableToTSV })`, {
    h: () => ({}),
    icon: () => ({}),
  });
  // Fake table WITHOUT .rows or .cells, returning iterable NodeList-like objects without .map()
  const makeNodeList = (arr) => ({ [Symbol.iterator]: () => arr[Symbol.iterator]() });
  const cell = (text) => ({ childNodes: [], textContent: text });
  const row1 = { querySelectorAll: () => makeNodeList([cell('Metric'), cell('Expr')]) };
  const row2 = { querySelectorAll: () => makeNodeList([cell('-0.5'), cell('=CMD|\'/C calc\'!A0')]) };
  const fakeTable = { querySelectorAll: () => makeNodeList([row1, row2]) };
  assert.equal(fn.tableToTSV(fakeTable), "Metric\tExpr\n-0.5\t'=CMD|'/C calc'!A0");
});

// ---------------- WCM-05: AgentChat cross-run draft isolation & preview chip refresh ----------------

test('WCM-05: AgentChat clears leaked composer draft on cross-run transitions while preserving same-run drafts and re-rendering revoked blob previews', () => {
  const chatSrc = read('js/agent-chat.js');
  const applyStart = chatSrc.indexOf('  applyWaitingPage(page) {');
  const applyEnd = chatSrc.indexOf('  clearDeliveredSlashReceipts(', applyStart);
  const invStart = chatSrc.indexOf('  invalidateSession(reason =');
  const invEnd = chatSrc.indexOf('  invalidateReceipts(', invStart);
  const draftMap = new Map();
  const proto = vm.runInNewContext(`({
    get draftID() { return \`\${this.p.ws}:\${this.p.id}:\${this.identity?.session || 'unbound'}\`; },
    ${chatSrc.slice(applyStart, applyEnd)},
    ${chatSrc.slice(invStart, invEnd)},
  })`, {
    loadDrafts: () => draftMap,
    setDraft: (m, _s, _k, id, val) => m.set(id, val),
    store: {},
  });

  const makeChat = () => {
    let renderAttCount = 0;
    const chat = Object.create(proto);
    Object.assign(chat, {
      p: { ws: 'w1', id: 't1', agent: { run: 'run-a' }, info: { alive: true } },
      draftStoreKey: 'k',
      identity: { engine: 'codex', run: 'run-a', session: 's-1' },
      identityKey: 'id-1',
      unboundWritable: null,
      pending: [],
      sending: new Set(),
      claimedEchoRows: new Set(),
      attachmentPreviews: new Map([['att-1', 'blob:http://127.0.0.1/revoked-1']]),
      attachments: [{ id: 'att-1', kind: 'image', comment: 'run-a-note' }],
      input: { value: 'draft from run-a', disabled: false },
      notice: { textContent: '' },
      earlier: { hidden: false },
      next: { hidden: false },
      readNote: '',
      waiting: false,
      applyLifecycle() {},
      isDead: () => false,
      clearDeliveredSlashReceipts() {},
      saveDraft() {
        draftMap.set(this.draftID, { text: this.input.value, refs: [...this.attachments] });
      },
      restoreDraft() {
        const d = draftMap.get(this.draftID);
        this.input.value = d?.text || '';
        this.attachments = d?.refs ? [...d.refs] : [];
      },
      cancelRead() {},
      cancelQueueRead() {},
      invalidateReceipts() {},
      pruneAttachmentPreviews() { this.attachmentPreviews.clear(); },
      renderAttachments() { renderAttCount++; },
      resizeInput() {},
      syncDraftPresence() {},
      renderPending() {},
      renderModel() {},
      resetSessionActions() {},
      clearUploadState() {},
      resetWindow() {},
      renderItems() {},
      updateComposer() {},
      schedulePoll() {},
      currentCard: () => null,
      getRenderAttCount: () => renderAttCount,
    });
    return chat;
  };

  // 1. Same-run transition (run-a -> run-a) preserves live composer edits + re-renders revoked blob chip
  const sameRunChat = makeChat();
  sameRunChat.applyWaitingPage({ writable: true, engine: 'codex', run: 'run-a' });
  assert.equal(sameRunChat.input.value, 'draft from run-a', 'same-run waiting page preserves typed draft');
  assert.equal(sameRunChat.attachments[0]?.comment, 'run-a-note', 'same-run waiting page preserves attachment comment');
  assert.ok(sameRunChat.getRenderAttCount() >= 1, 'revoking blob preview re-renders attachment chips');

  // 2. Cross-run transition (run-a -> run-b) saves run-a under s-1, clears run-a draft from composer, and starts clean for run-b
  draftMap.clear();
  const crossRunChat = makeChat();
  crossRunChat.p.agent = { run: 'run-b' };
  crossRunChat.applyWaitingPage({ writable: true, engine: 'codex', run: 'run-b' });
  assert.equal(draftMap.get('w1:t1:s-1')?.text, 'draft from run-a', 'run-a draft remains saved under s-1');
  assert.equal(crossRunChat.input.value, '', 'run-a draft does not leak into run-b composer');
  assert.deepEqual(crossRunChat.attachments, [], 'run-a attachments do not leak into run-b composer');

  // 3. Dead/released run-a -> new run-b also clears run-a's disabled composer draft before restoring run-b
  draftMap.clear();
  const deadThenNewChat = makeChat();
  let deadFlag = true;
  deadThenNewChat.isDead = () => deadFlag;
  deadThenNewChat.applyWaitingPage({ waiting: '会话已结束' });
  assert.equal(deadThenNewChat.identity, null);
  assert.equal(deadThenNewChat.input.value, 'draft from run-a', 'dead state keeps draft visible while disabled');
  deadFlag = false;
  deadThenNewChat.p.agent = { run: 'run-b' };
  deadThenNewChat.applyWaitingPage({ writable: true, engine: 'codex', run: 'run-b' });
  assert.equal(deadThenNewChat.input.value, '', 'dead run-a draft never leaks into new run-b');
  assert.deepEqual(deadThenNewChat.attachments, []);
});

// ---------------- WCM-06: chat-mermaid.js async settle & detach guard ----------------

test('WCM-06: renderChatMermaidBlock skips disposed blocks and dispatches chat-image-settle when stuck at bottom', async () => {
  const dom = createDOM();
  const mermaidSrc = read('js/chat-mermaid.js');
  const start = mermaidSrc.indexOf('export function renderChatMermaidBlock(');
  const end = mermaidSrc.indexOf('export function openCodeZoomModal(', start);
  const pendingRenders = [];
  let mountCalls = 0;

  const h = (tag, attrs, ...kids) => {
    const [elTag, ...cls] = tag.split('.');
    const el = dom.document.createElement(elTag || 'div');
    if (cls.length) el.className = cls.join(' ');
    if (attrs && typeof attrs === 'object' && !attrs.nodeType) {
      for (const [k, v] of Object.entries(attrs)) {
        if (k === 'hidden') el.hidden = !!v;
        else if (k === 'onclick') el.onclick = v;
        else if (v !== undefined) el.setAttribute(k, String(v));
      }
    } else if (attrs != null) {
      kids.unshift(attrs);
    }
    for (const c of kids) {
      if (c == null || c === false) continue;
      el.append(c);
    }
    return el;
  };

  const renderedSources = [];
  const fn = vm.runInNewContext(
    `let mermaidSeq = 0;\n${mermaidSrc.slice(start, end).replace('export ', '')}\nrenderChatMermaidBlock;`,
    {
      h,
      icon: () => dom.document.createElement('span'),
      isDarkTheme: () => true,
      getCachedSVG: () => '',
      namespaceMermaidSVGIds: (s) => s,
      mountSanitizedSVG: (host) => { mountCalls++; host.textContent = 'svg'; return true; },
      renderMermaidSVG: (srcText) => { renderedSources.push(srcText); const d = deferred(); pendingRenders.push(d); return d.promise; },
      openMermaidZoomModal: () => {},
      copyText: async () => true,
      CustomEvent: globalThis.CustomEvent || class CustomEvent { constructor(type, opts) { this.type = type; this.bubbles = !!opts?.bubbles; } },
    },
  );

  // 1. Disposed/detached block skips DOM mount on resolve
  const detachedBlock = fn({ text: 'graph TD; A-->B;' });
  assert.equal(detachedBlock.isConnected, false);
  pendingRenders[0].resolve('<svg></svg>');
  await settle();
  assert.equal(mountCalls, 0, 'truly detached Mermaid block skips SVG sanitization/mount');

  // 2. Mounted block in stuck scroller dispatches chat-image-settle
  const scroller = dom.document.createElement('div');
  scroller.className = 'chat-scroll';
  Object.defineProperties(scroller, {
    scrollHeight: { value: 500, configurable: true },
    scrollTop: { value: 100, writable: true, configurable: true },
    clientHeight: { value: 400, configurable: true },
  });
  const list = dom.document.createElement('div');
  list.className = 'chat-list';
  let settleFired = 0;
  list.dispatchEvent = (ev) => { if (ev?.type === 'chat-image-settle') settleFired++; return true; };
  scroller.append(list);
  dom.document.body.append(scroller);

  const liveBlock = fn({ text: 'graph TD; C-->D;' });
  list.append(liveBlock);

  pendingRenders[1].resolve('<svg></svg>');
  await settle();
  assert.deepEqual(renderedSources, ['graph TD; A-->B;', 'graph TD; C-->D;']);
  assert.equal(mountCalls, 1);
  assert.equal(settleFired, 1, 'stuck scroller receives chat-image-settle after async Mermaid render');
});

// ---------------- WMH-01: agents-feed.js optional callback chaining ----------------

test('WMH-01: agentEventsFeed does not throw when background feed omits onLaunch, onRename, or onEvent', () => {
  const feedCode = read('js/agents-feed.js').replace(/^import .*;\n/gm, '').replace('export ', '');
  let handler = null;
  const agentEventsFeed = vm.runInNewContext(`${feedCode}\nagentEventsFeed;`, {
    subscribeFeed: (_ch, _id, _p, opts) => { handler = opts; return {}; },
    unsubscribeFeed: () => {},
  });
  agentEventsFeed({
    core: false,
    workspaces: () => ['ws-bg'],
    read: () => {},
  });
  handler.onState('open');
  assert.doesNotThrow(() => {
    handler.onData({ ws: 'ws-bg', launch: true });
    handler.onData({ ws: 'ws-bg', terminal: 't-1', title: 'Renamed' });
    handler.onData({ ws: 'ws-bg', run: 'run-1', revision: 2 });
  });
});

// ---------------- WMH-02: openAgentRow & focusSwitcherTerminal intent cancellation ----------------

test('WMH-02: openAgentRow and focusSwitcherTerminal honor beginNavigation() cancellation and host-scope landingOn()', async () => {
  setupHosts(); setActiveHost('host-a');
  const sideSrc = read('js/sidebar.js');
  const openStart = sideSrc.indexOf('async function openAgentRow(');
  const openSlice = sideSrc.slice(openStart, sideSrc.indexOf('// N5:', openStart));
  const landingSlice = sideSrc.slice(sideSrc.indexOf('let landing = null;'), sideSrc.indexOf('let pressed = null;'));

  const pickGate = deferred();
  const opened = [];
  const app = { wsId: 'ws-shared', ui: { ctx: 'ctx-1' }, workspaces: [{ id: 'ws-shared' }, { id: 'ws-2' }], terms: new Map() };
  const sideCtx = {
    navSeq: 0,
    app,
    activeHostID,
    sameHostID,
    beginNavigation,
    navigationIntent,
    paneOf: () => null,
    isFocusedWs: (ws) => (ws.hostID || activeHostID()) === activeHostID() && app.wsId === ws.id,
    workspaceSettling: () => false,
    focusTerminal: () => false,
    openTerminal: (id, opts) => { opened.push({ id, ok: opts.intent() }); return true; },
    hooks: { pick: () => pickGate.promise },
    toastError: () => {},
    renderSoon: () => {},
  };
  vm.runInNewContext(`${landingSlice}\n${openSlice}\nthis.openAgentRow = openAgentRow; this.landingOn = landingOn;`, sideCtx);

  // Clicking a remote workspace row with identical ws.id ('ws-shared') must NOT highlight landingOn() on host-a!
  const navPromise = sideCtx.openAgentRow({ id: 'ws-shared', hostID: 'host-b' }, { terminalId: 't-remote', context: 'ctx-1' });
  assert.equal(sideCtx.landingOn(), null, 'remote host landing never bleeds onto active host with same wsId');

  // Simulate user opening Settings/Overview (beginNavigation) before pick settles, then landing on host-b
  beginNavigation();
  setupHosts(); setActiveHost('host-b');
  pickGate.resolve(false);
  await navPromise;
  assert.equal(opened.length, 0, 'cancelled navigation intent never calls openTerminal');

  // Also test focusSwitcherTerminal in main.js
  setupHosts(); setActiveHost('host-a');
  const mainSrc = read('js/main.js');
  const swStart = mainSrc.indexOf('let switcherTerminalSeq = 0;');
  const swEnd = mainSrc.indexOf('async function focusLastTerminal()', swStart);
  const swGate = deferred();
  const swOpened = [];
  const mainCtx = {
    app,
    activeHostID,
    beginNavigation,
    switchWorkspace: () => swGate.promise,
    term: {
      forgetTerminal: () => {},
      workspaceStatus: () => 'ready',
      openTerminal: (id) => { swOpened.push(id); return true; },
    },
    toast: () => {},
    toastError: () => {},
  };
  vm.runInNewContext(`${mainSrc.slice(swStart, swEnd)}\nthis.focusSwitcherTerminal = focusSwitcherTerminal;`, mainCtx);
  const swRun = mainCtx.focusSwitcherTerminal({ hostID: 'host-a', ws: 'ws-2', context: 'ctx-1', terminal: 't-2' });
  beginNavigation(); // User presses Cmd+, while switchWorkspace is in flight
  app.wsId = 'ws-2';
  swGate.resolve(undefined);
  assert.equal(await swRun, false, 'focusSwitcherTerminal aborts when navigation intent was superseded');
  assert.equal(swOpened.length, 0);
});

// ---------------- WMH-03: overview.js mid-flight invalidated 304 ----------------

test('WMH-03: overview loadCurrentHost and loadOneHost never resurrect mid-flight invalidated ETags on 304', async () => {
  setupHosts(); setActiveHost('host-a');
  const ovSrc = read('js/overview.js');
  const curSlice = ovSrc.slice(ovSrc.indexOf('async function loadCurrentHost('), ovSrc.indexOf('// One host of'));
  const oneSlice = ovSrc.slice(ovSrc.indexOf('async function loadOneHost('), ovSrc.indexOf('async function loadAllHosts('));

  const agentsGate = deferred();
  const hostResults = new Map([
    ['host-a', {
      status: 'ok', name: 'A', error: '', agents: [], truncated: 0, total: 0,
      agentsEtag: '"E1"', agentsData: [], terminalsEtag: '"T1"', terminalsData: [], fetchedAt: 1000,
    }],
  ]);
  const ctx = {
    seq: 1,
    error: '',
    pending: false,
    pendingForceAll: false,
    visible: () => true,
    activeHostID: () => 'host-a',
    apiFor: () => ({
      agents: () => agentsGate.promise,
      terminals: async () => ({ notModified: true, etag: '"T1"' }),
    }),
    hostResultCurrent: () => true,
    HOST_SCOPE_CURRENT: 'current',
    HOST_SCOPE_ALL: 'all',
    HOST_TIMEOUT_MS: 2000,
    AbortController,
    setTimeout,
    clearTimeout,
    hostResults,
    hostNameOf: () => 'A',
    keepUnread: (v) => v,
    unmanagedAgents: () => [],
    capHostCards: (v) => ({ agents: v, dropped: 0 }),
    waitingSeenRead,
  };
  vm.runInNewContext(`${curSlice}\n${oneSlice}\nthis.loadCurrentHost = loadCurrentHost; this.loadOneHost = loadOneHost; this.getPending = () => ({ pending, pendingForceAll });`, ctx);

  const p = ctx.loadCurrentHost(1);
  // Mid-flight seen-undone clears agentsEtag & fetchedAt on hostResults entry
  hostResults.get('host-a').agentsEtag = '';
  hostResults.get('host-a').fetchedAt = 0;
  agentsGate.resolve({ notModified: true, etag: '"E1"' });
  await p;

  assert.equal(hostResults.get('host-a').agentsEtag, '', 'mid-flight cleared agentsEtag is NOT resurrected by stale 304');
  assert.equal(hostResults.get('host-a').fetchedAt, 0, 'fetchedAt stays 0 so follow-up refresh is not throttled');
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.getPending())), { pending: true, pendingForceAll: true });
});

// ---------------- WMH-04: agents.js refreshWs vs refreshAllWorkspaces ordering & invalidated 304 ----------------

test('WMH-04: older refreshWs does not overwrite newer refreshAllWorkspaces and invalidated 304 triggers immediate 200 reread', async () => {
  setupHosts(); setActiveHost('host-a');
  const agSrc = read('js/agents.js');
  const start = agSrc.indexOf('const pendingRuns = new Map();');
  const end = agSrc.indexOf('async function loadFollowDetail(');
  const wsGate = deferred();
  const allGate = deferred();
  let wsCalls = 0;
  let wsResponder = () => wsGate.promise;

  const app = {
    wsId: 'w1',
    workspaces: [{ id: 'w1' }],
    agentsByWs: new HostScopedMap(),
    agents: new HostScopedMap(),
    ui: {},
  };
  const ctx = {
    app, AbortController,
    activeHostID: () => 'host-a',
    hostFocused: (h) => h === 'host-a',
    workspaceKey,
    HostScopedMap,
    soon: (fn) => fn,
    bus: { on() {}, emit() {} },
    catalogOf: () => ({ workspaces: [{ id: 'w1' }] }),
    apiFor: () => ({
      agents: (wsId, opts) => {
        if (!wsId) return allGate.promise;
        wsCalls++;
        return wsResponder(opts);
      },
    }),
    stampHost: (list) => list,
    keepUnread: (list) => list,
    prepareAgentMembers: () => {},
    autoLimitNotified: new HostScopedMap(),
    noteAutoResume: () => {},
    confirmAgents: () => {},
    inspector: null,
    loadFollowDetail: () => {},
    updateBadge: () => {},
    scheduleExpiry: () => {},
    followSeen: new HostScopedMap(),
    followSynced: new HostScopedMap(),
    followLoading: new HostScopedSet(),
    modelDrafts: new HostScopedMap(),
  };
  const cleanSlice = agSrc.slice(start, end).replaceAll('export ', '');
  vm.runInNewContext(`${cleanSlice}\nthis.refreshWs = refreshWs; this.refreshAllWorkspaces = refreshAllWorkspaces; this.invalidateAgentListing = invalidateAgentListing;`, ctx);

  // Scenario A: refreshWs starts first (seq 1), refreshAllWorkspaces starts second (seq 2) and finishes first
  const rWs = ctx.refreshWs('w1', undefined, 'host-a');
  const rAll = ctx.refreshAllWorkspaces(['w1'], 'host-a');
  allGate.resolve([{ run: 'fresh-run', ws: 'w1', state: 'done' }]);
  await rAll;
  assert.equal(app.agentsByWs.bound('host-a').get('w1')[0].run, 'fresh-run');

  // Older refreshWs settles afterward with stale snapshot — must NOT overwrite fresh-run!
  wsGate.resolve({ data: [{ run: 'stale-run', ws: 'w1', state: 'working' }], etag: '"E-stale"' });
  await rWs;
  assert.equal(app.agentsByWs.bound('host-a').get('w1')[0].run, 'fresh-run', 'stale refreshWs never overwrites newer refreshAllWorkspaces');

  // Scenario B: Populate ETag, then invalidate mid-flight during 304 -> must immediately issue 200 recovery GET
  wsCalls = 0;
  wsResponder = async () => ({ data: [{ run: 'v1', ws: 'w1', state: 'done' }], etag: '"E1"' });
  await ctx.refreshWs('w1', undefined, 'host-a');
  assert.equal(wsCalls, 1);

  const midGate = deferred();
  wsResponder = (opts) => {
    if (opts?.conditional?.etag === '"E1"') return midGate.promise;
    return Promise.resolve({ data: [{ run: 'v2-recovered', ws: 'w1', state: 'done' }], etag: '"E2"' });
  };
  const rRecover = ctx.refreshWs('w1', undefined, 'host-a');
  ctx.invalidateAgentListing('host-a', 'w1'); // Mid-flight ETag invalidation!
  midGate.resolve({ notModified: true, etag: '"E1"' });
  await rRecover;
  assert.equal(wsCalls, 3, 'invalidated 304 immediately triggers unconditional 200 reread');
  assert.equal(app.agentsByWs.bound('host-a').get('w1')[0].run, 'v2-recovered');
});

// ---------------- WMH-05: seen-all.js undo + re-mark-all & multi-host seen-marked ----------------

test('WMH-05: markSeen after Undo clears kept map so keepUnread never resurrects unread, and seen-undone carries items', async () => {
  setupHosts(); setActiveHost('host-a');
  const events = [];
  const listeners = new Map();
  const bus = {
    on(ev, fn) { if (!listeners.has(ev)) listeners.set(ev, []); listeners.get(ev).push(fn); },
    emit(ev, payload) { events.push([ev, payload]); for (const fn of listeners.get(ev) || []) fn(payload); },
  };
  let undoAction = null;
  const recentAt = new Date(Date.now() - 60_000).toISOString();
  const app = { agentsByWs: new HostScopedMap(), agents: new HostScopedMap() };
  const card = { run: 'r-1', hostID: 'host-a', state: 'done', unread: true, attention: 2, stateStartedAt: recentAt };
  app.agentsByWs.bound('host-a').set('w1', [card]);
  app.agents.bound('host-a').set('r-1', card);

  const seenSrc = read('js/seen-all.js').replace(/^import .*;\n/gm, '').replaceAll('export ', '');
  const seenMod = vm.runInNewContext(`${seenSrc}\n({ markSeen, keepUnread })`, {
    app,
    apiFor: () => ({ agentSeen: async () => ({}) }),
    activeHostID: () => 'host-a',
    HostScopedMap,
    sameHostID,
    bus,
    toast: (_msg, _kind, opts) => { if (opts?.action?.run) undoAction = opts.action.run; },
    waitingSeenReceipt,
    unseenOf,
    markAllSeen,
    keep: keepUnreadModel,
  });

  // 1. Mark all seen -> click Undo -> kept has r-1
  await seenMod.markSeen([card]);
  assert.equal(card.unread, false);
  assert.ok(undoAction, 'Undo toast action offered');
  undoAction();
  const undonePayload = events.find(([e]) => e === 'seen-undone')?.[1];
  assert.deepEqual(JSON.parse(JSON.stringify(undonePayload)), {
    hostIDs: ['host-a'],
    items: [{ run: 'r-1', hostID: 'host-a', at: recentAt }],
  });
  seenMod.keepUnread([card], 'host-a');
  assert.equal(card.unread, true, 'Undo restores unread via keepUnread');

  // 2. Mark all seen a SECOND time -> must clear kept so keepUnread no longer resurrects unread!
  await seenMod.markSeen([card]);
  assert.equal(card.unread, false);
  const freshServerCopy = [{ ...card, unread: false }];
  seenMod.keepUnread(freshServerCopy, 'host-a');
  assert.equal(freshServerCopy[0].unread, false, 'second markSeen cleared kept entry so unread does not resurrect');
});

// ---------------- WMH-06: agent-history.js pinned host & synchronous host listener ----------------

test('WMH-06: agent-history aborts/clears departing unpinned host on synchronous host switch and preserves pinned remote host on local workspace switches', () => {
  setupHosts(); setActiveHost('host-a');
  const histSrc = read('js/agent-history.js');
  const busListeners = new Map();
  let reloads = 0;
  let aborted = 0;
  let lastPaintedLoading = null;

  const initStart = histSrc.indexOf('  const currentSourceKey =');
  const initEnd = histSrc.indexOf('  const onHostWorkspaces =', initStart);
  const ctx = {
    active: true,
    hostPinned: false,
    panelHost: 'host-a',
    filters: { q: '', body: false, engine: '', who: '', hideEmpty: true, favorites: false, end: '' },
    rows: [{ id: 's-1' }],
    total: 1,
    nextOffset: 100,
    loadedOffset: 100,
    selectedKey: 'k1',
    rowQuery: '',
    error: '',
    scan: { scanning: true, scanned: 5, total: 10 },
    rowScan: { scanning: true },
    resultQuery: 'old',
    searchSetup: 'err',
    searchTimer: 0,
    loadedOnce: true,
    loading: false,
    replacementPending: false,
    listEl: { replaceChildren() {} },
    currentHost: () => ctx.panelHost,
    effectiveFilters: () => ({ ws: ctx.hostPinned ? undefined : 'w1' }),
    historyQuery: (f, offset) => ({ ...f, offset }),
    soon: (fn) => fn,
    bus: { on: (ev, fn) => busListeners.set(ev, fn) },
    closeExternal: () => {},
    followActiveHost: () => {
      if (ctx.hostPinned || ctx.panelHost === activeHostID()) return false;
      ctx.panelHost = activeHostID();
      return true;
    },
    refreshHostChoices: () => {},
    cachedProfiles: () => [],
    refreshProfilesSoon: () => {},
    suspendRead: () => { aborted++; ctx.loading = false; },
    clearTimeout: () => {},
    visible: () => true,
    paint: () => { lastPaintedLoading = ctx.loading; },
    paintControls: () => {},
    reload: () => { reloads++; ctx.rowQuery = ctx.computeKey(); },
  };
  vm.runInNewContext(`${histSrc.slice(initStart, initEnd)}\nthis.computeKey = currentSourceKey;`, ctx);

  // 1. Pinned remote host-b is NOT wiped or reloaded when local workspace switches on host-a
  ctx.hostPinned = true;
  ctx.panelHost = 'host-b';
  ctx.rowQuery = ctx.computeKey('host-b');
  reloads = 0;
  busListeners.get('workspace')();
  assert.equal(reloads, 0, 'pinned remote host skips reload on local workspace switch');
  assert.equal(ctx.rows.length, 1, 'pinned remote host retains paginated rows');
  assert.equal(ctx.loadedOffset, 100);

  // 2. Unpinned host switch (host-a -> host-b) synchronously aborts read, clears stale scan/rows, paints loading state, and triggers reload
  ctx.hostPinned = false;
  ctx.panelHost = 'host-a';
  ctx.scan = { scanning: true, scanned: 5, total: 10 };
  setActiveHost('host-b');
  busListeners.get('host')();
  assert.equal(aborted, 1, 'departing host in-flight request aborted synchronously');
  assert.deepEqual(JSON.parse(JSON.stringify(ctx.scan)), {}, 'departed host scan progress cleared');
  assert.equal(lastPaintedLoading, true, 'paints loading placeholder rather than false empty state');
  assert.equal(reloads, 1);
});

// ---------------- WEB-TFB-01 & WEB-TFB-02: browser.js tabsSig invalidation & workspace-scoped demo ----------------

test('WEB-TFB-01 & WEB-TFB-02: out-of-band mutations clear tabsSig and same-host workspace switches detach recording cleanly', () => {
  setupHosts(); setActiveHost('host-a');
  const bSrc = read('js/browser.js');

  // Verify tabsSig = null in applyTakeover, BrowserPane.rename, and onHost
  const takeoverBlock = bSrc.slice(bSrc.indexOf('function applyTakeover(m)'), bSrc.indexOf('const newId ='));
  const renameBlock = bSrc.slice(bSrc.indexOf('  async rename(name) {'), bSrc.indexOf('  async beforeClose() {'));
  const onHostBlock = bSrc.slice(bSrc.indexOf('function onHost(ev) {'), bSrc.indexOf('function onEvent(m) {'));
  assert.match(takeoverBlock, /tabsSig\s*=\s*null;/);
  assert.match(renameBlock, /tabsSig\s*=\s*null;/);
  assert.match(onHostBlock, /tabsSig\s*=\s*null;/);

  // Execute real recording + detachRecording + onDemo + syncWorkspace in VM
  const actions = [];
  const toasts = [];
  const sliceBetween = (s, a, b) => s.slice(s.indexOf(a), s.indexOf(b, s.indexOf(a) + a.length));
  const sandbox = {
    M: browserModel,
    HostScopedMap,
    HostScopedSet,
    activeHostID: () => 'host-a',
    app: { wsId: 'w1' },
    workspace: 'w1',
    workspaceHost: 'host-a',
    tabs: [{ id: 't1', ws: 'w1', title: 'W1 Tab', url: 'https://example.com' }],
    histories: new Map(),
    zooms: new Map(),
    actionCues: new Map(),
    bpanes: new Map(),
    nativeFocus: new Map(),
    lastPointerPane: null,
    sock: null,
    resetBrowserControl: () => {},
    closeHistoryPopover: () => {},
    findPane: () => null,
    pickTarget: () => ({ id: 'agent-w2' }),
    tabById: (id) => sandbox.tabs.find((t) => t.id === id) || null,
    defaultDemoName: (t) => t || 'demo',
    reviewDemo: () => {},
    renderAll: () => {},
    toast: (m, k) => toasts.push([m, k]),
    nativeAction: (msg) => actions.push(msg),
    inShell: () => true,
  };
  const code = [
    sliceBetween(bSrc, 'let recording = null;', '\n// S1 / BUG-08'),
    sliceBetween(bSrc, 'function onDemo(ev) {', '\n// FT127-01 ①'),
    sliceBetween(bSrc, 'function syncWorkspace() {', '\nexport function initBrowser()'),
  ].join('\n');
  // Trim syncWorkspace after workspaceHost = activeHostID(); so we don't need socket connect helpers
  const trimmed = code.slice(0, code.indexOf('workspaceHost = activeHostID();') + 'workspaceHost = activeHostID();'.length) + '\n}';
  const api = vm.runInNewContext(`${trimmed}\n({ onDemo, syncWorkspace, getRec: () => recording, stoppingDemos })`, sandbox);

  // Start recording in w1, then switch to w2 on SAME host-a
  api.onDemo({ active: true, hostID: 'host-a', ws: 'w1', tab: 't1', count: 2 });
  assert.equal(api.getRec()?.ws, 'w1');
  sandbox.app.wsId = 'w2';
  api.syncWorkspace();
  assert.equal(api.getRec(), null, 'same-host workspace switch detaches recording immediately');
  assert.equal(api.stoppingDemos.has('host-a\0w1\0t1'), true, 'recording stashed in stoppingDemos');

  // Late active:true event from inactive workspace w1 must NOT hijack w2's recording state, and must send record:false!
  actions.length = 0;
  api.onDemo({ active: true, hostID: 'host-a', ws: 'w1', tab: 't1', count: 3 });
  assert.equal(api.getRec(), null, 'off-workspace active:true event is rejected');
  assert.deepEqual(JSON.parse(JSON.stringify(actions)), [{ type: 'browser', hostID: 'host-a', op: 'record', ws: 'w1', tab: 't1', on: false }]);

  // Leaving to no-workspace state (app.wsId = null) ALSO rejects & stops late active:true events!
  sandbox.app.wsId = null;
  api.syncWorkspace();
  actions.length = 0;
  api.onDemo({ active: true, hostID: 'host-a', ws: 'w1', tab: 't1', count: 4 });
  assert.equal(api.getRec(), null, 'null-workspace state rejects late active:true event');
  assert.deepEqual(JSON.parse(JSON.stringify(actions)), [{ type: 'browser', hostID: 'host-a', op: 'record', ws: 'w1', tab: 't1', on: false }]);
});

// ---------------- WEB-TFB-03: rich-markdown-model.js atom nodes with code mark ----------------

test('WEB-TFB-03: inline_math and image atoms carrying code mark serialize intact instead of erasing into empty backticks', () => {
  const model = parseRichMarkdown('Hello `code`\n');
  const st = EditorState.create({ doc: model.doc });
  // Simulate inserting inline_math and image with code mark present on the atom node
  const codeMark = richSchema.mark('code');
  const mathAtom = richSchema.node('inline_math', { value: 'x^2 + y^2' }, null, [codeMark]);
  const imgAtom = richSchema.node('image', { src: 'images/plot.png', alt: 'plot.png' }, null, [codeMark]);
  const tr = st.tr.insert(st.doc.firstChild.content.size, mathAtom);
  const outMath = model.serialize(tr.doc);
  assert.match(outMath, /\$x\^2 \+ y\^2\$/, 'inline_math atom is never erased by inlineCode mark');
  assert.doesNotMatch(outMath, /`code`""|````/);

  const trImg = st.tr.insert(st.doc.firstChild.content.size, imgAtom);
  const outImg = model.serialize(trImg.doc);
  assert.match(outImg, /!\[plot\.png\]\(images\/plot\.png\)/, 'image atom is never erased by inlineCode mark');
});

// ---------------- WEB-TFB-04 & WEB-TFB-05: terminals.js pool & non-terminal pane sweeps ----------------

test('WEB-TFB-04 & WEB-TFB-05: showWorkspace/settleWorkspace reclaim deleted unmounted pool panes and dispose replaced non-terminal panes', () => {
  const termSrc = read('js/terminals.js');
  const showStart = termSrc.indexOf('export function showWorkspace(');
  const settleEnd = termSrc.indexOf('  let changed = observations.changed', termSrc.indexOf('function settleWorkspace('));
  // Verify both sweeps in terminals.js source and execute settleWorkspace's core sweeps
  const slice = termSrc.slice(showStart, settleEnd);
  assert.match(slice, /staleInWs = prune && sweepStale && !!app\.wsId/);
  assert.match(slice, /if \(p\.kind !== 'terminal' && !liveNonTermKeys\.has\(key\)\)/);

  // Behavioral check: simulate settleWorkspace's pool sweep + non-terminal sweep + focus-owner capture BEFORE removal
  const disposedTerms = [];
  const disposedNonTerms = [];
  let activeEl = null;
  const makeTermPane = (id, ws, hostID, extra = {}) => ({
    id,
    key: `terminal:${id}`,
    kind: 'terminal',
    ws,
    hostID,
    released: false,
    gone: false,
    el: { remove() {} },
    observeTerminal() {},
    dispose(opts) { disposedTerms.push({ id, closed: opts?.closed }); poolPanes.delete(`${hostID}:${id}`); },
    ...extra,
  });

  const t1 = makeTermPane('t1', 'w1', 'host-a');
  const t2Deleted = makeTermPane('t2-deleted', 'w1', 'host-a'); // pooled from earlier visit, released=false, gone=false!
  const t3OtherWs = makeTermPane('t3-other-ws', 'w2', 'host-a');
  const t4Foreign = makeTermPane('t4-foreign', 'w1', 'host-b');
  const t5Floating = makeTermPane('t5-floating', 'w1', 'host-a', { floating: true });

  const poolPanes = new Map([
    ['host-a:t1', t1],
    ['host-a:t2-deleted', t2Deleted],
    ['host-a:t3-other-ws', t3OtherWs],
    ['host-b:t4-foreign', t4Foreign],
    ['host-a:t5-floating', t5Floating],
  ]);
  const launchFocusBtn = { id: 'launch-cancel' };
  activeEl = launchFocusBtn;
  const launchOrphan = {
    key: 'launch:L1',
    kind: 'launch',
    el: {
      removed: false,
      contains: (x) => !launchOrphan.el.removed && x === launchFocusBtn,
      remove() {
        this.removed = true;
        if (activeEl === launchFocusBtn) activeEl = { id: 'body' }; // DOM resets activeElement on removal!
      },
    },
    dispose() { disposedNonTerms.push('launch:L1'); },
  };
  const survivingFile = {
    key: 'file:/repo/README.md',
    kind: 'file',
    el: { remove() {} },
    dispose() { disposedNonTerms.push('file:/repo/README.md'); },
  };

  // Mount active panes map (t2Deleted was NOT in showPrefetched, launch:L1 WAS mounted before reconcile replaced it with t1)
  const panes = new HostScopedMap();
  setupHosts(); setActiveHost('host-a');
  panes.set('launch:L1', launchOrphan);
  panes.set('file:/repo/README.md', survivingFile);

  const settleStart = termSrc.indexOf('function settleWorkspace(');
  const tidyStart = termSrc.indexOf('function tidyTabs()');
  const tidyEnd = termSrc.indexOf('export function reconcileWorkspace()', tidyStart);
  const tidySlice = termSrc.slice(tidyStart, tidyEnd);
  const settleHead = termSrc.slice(settleStart, settleEnd) + '\n  return { owner, ownerInArea };\n}';

  const app = {
    wsId: 'w1',
    terms: new Map([['t1', { id: 't1', ws: 'w1', hostID: 'host-a' }]]),
    ui: {
      contexts: {
        ctx1: {
          active: 'tab1',
          tabs: [{
            id: 'tab1',
            focus: 'terminal:t1',
            tree: { s: 'h', a: { k: 'terminal', id: 't1' }, b: { k: 'file', id: '/repo/README.md' } },
          }],
        },
      },
    },
  };
  const leafKeys = (t) => (!t ? [] : t.k ? [`${t.k}:${t.id}`] : [...leafKeys(t.a), ...leafKeys(t.b)]);
  const leaves = (t) => (!t ? [] : t.k ? [t] : [...leaves(t.a), ...leaves(t.b)]);
  const focusState = vm.runInNewContext(`${tidySlice}\n${settleHead}\nsettleWorkspace([{ id: 't1', ws: 'w1' }], { save: false, prune: true });`, {
    settling: true,
    settlingIds: new Set(['t1']),
    app,
    panes,
    termCtx: new Map(),
    document: { get activeElement() { return activeEl; } },
    bodyEl: { contains: (x) => launchOrphan.el.contains(x) },
    activeHostID: () => 'host-a',
    sameHostID,
    withHost: (t, h) => ({ ...t, hostID: t.hostID || h }),
    HostScopedMap,
    reconcile: () => {},
    pool: { panes: poolPanes, get: (k) => poolPanes.get(k) },
    poolKey: (id, h) => `${h}:${id}`,
    termKey: (id) => `terminal:${id}`,
    paneKey: (leaf) => `${leaf.k}:${leaf.id}`,
    PANE_TYPES: new Map(),
    dedupeHeads: () => {},
    isFloating: (p) => !!p?.floating,
    applyBroadcast: () => {},
    reconcileBroadcast: () => {},
    leaves,
    leafKeys,
    removeLeaf: (t) => t,
  });

  assert.equal(focusState.owner, launchFocusBtn, 'focus owner captured BEFORE LaunchPane.el.remove() resets activeElement');
  assert.equal(focusState.ownerInArea, true, 'ownerInArea stays true so focusActive() transfers focus to replacement terminal');

  assert.deepEqual(disposedTerms, [{ id: 't2-deleted', closed: true }], 'only deleted w1 terminal on host-a is evicted from TermPool');
  assert.equal(poolPanes.has('host-a:t3-other-ws'), true, 'other workspace pooled pane kept');
  assert.equal(poolPanes.has('host-b:t4-foreign'), true, 'foreign host pooled pane kept');
  assert.equal(poolPanes.has('host-a:t5-floating'), true, 'floating pane kept');
  assert.deepEqual(disposedNonTerms, ['launch:L1'], 'orphaned LaunchPane is disposed and surviving FilePane is kept');
  assert.equal(launchOrphan.el.removed, true);
  assert.equal(panes.has('launch:L1'), false);
  assert.equal(panes.has('file:/repo/README.md'), true);
});

// ---------------- WEB-TFB-06: drop.js WebKit cross-origin loom-file:// onto .dq-composer ----------------

test('WEB-TFB-06: cross-origin WebKit loom-file:// drop onto .dq-composer runs transferDrop instead of leaking raw URI', () => {
  setupHosts(); setActiveHost('host-b');
  const dropSrc = read('js/drop.js');
  const start = dropSrc.indexOf('function targetOf(el) {');
  const end = dropSrc.indexOf('// ---------- insert ----------', start);
  const winListeners = new Map();
  const transferred = [];

  class FakeEl {
    constructor(cls = '', dataset = {}, parent = null) {
      this.cls = cls;
      this.dataset = dataset;
      this.parent = parent;
      this.style = {};
      this.classList = { add() {}, remove() {}, toggle() {} };
      this.firstChild = { textContent: '' };
    }
    closest(sel) {
      for (let cur = this; cur; cur = cur.parent) {
        if (sel === '.pane[data-term]' && cur.dataset?.term) return cur;
        if (sel === '.dq-composer' && cur.cls === 'dq-composer') return cur;
        if (sel === '.chat-composer' && cur.cls === 'chat-composer') return cur;
      }
      return null;
    }
    getBoundingClientRect() { return { left: 0, top: 0, width: 200, height: 100 }; }
  }

  let nativeShell = true;
  vm.runInNewContext(dropSrc.slice(start, end), {
    Element: FakeEl,
    activeHostID: () => 'host-b',
    sameHostID,
    paneOf: (id) => (id === 't-agent' ? { id: 't-agent', kind: 'terminal', hostID: 'host-b', agent: { engine: 'claude' }, label: () => 'Claude' } : null),
    targetName: () => 'Claude',
    cliLabel: (x) => x,
    isRemoteDrag,
    readRemoteDrag,
    hasFiles,
    isVscodeDrag,
    vscodePaths: () => [],
    inNativeShell: () => nativeShell,
    ensureStylesheet: () => {},
    asset: (p) => p,
    h: () => new FakeEl(),
    overlayText: () => 'drop',
    document: { getElementById: () => ({ append() {} }), body: { append() {} } },
    window: { addEventListener: (ev, fn) => winListeners.set(ev, fn) },
    setTimeout: () => 1,
    clearTimeout: () => {},
    toast: () => {},
    captureDropTarget: () => ({ hostID: 'host-b', terminal: 't-agent', valid: () => true }),
    transferDrop: (_dt, t) => transferred.push(t.termId),
    upload: () => {},
    insertPaths: () => {},
    insert: () => {},
  });

  const paneEl = new FakeEl('pane', { term: 't-agent', host: 'host-b' });
  const composerEl = new FakeEl('dq-composer', {}, paneEl);
  const taEl = new FakeEl('textarea', {}, composerEl);

  // 1. Cross-origin WebKit drag carrying ONLY text/uri-list with loom-file://<uuid>/<uuid>
  const loomUri = 'loom-file://11111111-1111-4111-8111-111111111111/22222222-2222-4222-8222-222222222222';
  let prevented = false;
  winListeners.get('dragover')({
    target: taEl,
    dataTransfer: { types: ['text/uri-list'], items: [] },
    preventDefault() { prevented = true; },
  });
  assert.equal(prevented, true, 'dragover on .dq-composer accepts cross-origin native uri-list drag');

  let dropPrevented = false;
  winListeners.get('drop')({
    target: taEl,
    dataTransfer: {
      types: ['text/uri-list'],
      getData: (k) => (k === 'text/uri-list' ? loomUri : ''),
    },
    preventDefault() { dropPrevented = true; },
    stopPropagation() {},
  });
  assert.equal(dropPrevented, true, 'drop prevents default raw URI text insertion');
  assert.deepEqual(transferred, ['t-agent'], 'transferDrop runs for cross-origin loom-file:// drop onto .dq-composer');

  // 2. Ordinary https:// URL dragged onto .dq-composer is NOT intercepted by drop.js
  transferred.length = 0;
  let webDropPrevented = false;
  winListeners.get('drop')({
    target: taEl,
    dataTransfer: {
      types: ['text/uri-list'],
      getData: (k) => (k === 'text/uri-list' ? 'https://example.com/doc' : ''),
    },
    preventDefault() { webDropPrevented = true; },
    stopPropagation() {},
  });
  assert.equal(webDropPrevented, false, 'plain https:// URI drop onto .dq-composer is left untouched');
  assert.equal(transferred.length, 0);
});
