import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { switchTimings } from '../../js/terminal-switch-timing.js';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/overlay-dom.mjs';
import { HostScopedMap as ProductionHostScopedMap, resourceKey } from '../../js/host-client.js';

// Keep the normal node --test entry point, as the existing overlay VM tests do.
if (typeof vm.SourceTextModule !== 'function') {
  test('composer lifecycle production modules', () => {
    const { NODE_TEST_CONTEXT, ...env } = process.env;
    execFileSync(process.execPath, ['--jitless', '--experimental-vm-modules', '--test-concurrency=1', '--test', fileURLToPath(import.meta.url)], { env, timeout: 15000, stdio: 'inherit' });
  });
} else {
const flush = () => new Promise(resolve => setImmediate(resolve));
const wait = ms => new Promise(resolve => setTimeout(resolve, ms));
const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const select = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b).replaceAll('export ', '');
};

function field(value = 'secret') {
  const classes = new Set(), listeners = new Map();
  return {
    value, textContent: value, isConnected: true, classes, listeners,
    selectionStart: 0, selectionEnd: 0,
    classList: {
      remove(name) { classes.delete(name); },
      toggle(name, on) { if (on) classes.add(name); else classes.delete(name); },
    },
    addEventListener(name, fn) { listeners.set(name, fn); },
    removeEventListener(name, fn) { if (listeners.get(name) === fn) listeners.delete(name); },
    setSelectionRange(start, end) { this.selectionStart = start; this.selectionEnd = end; },
    focus() {},
  };
}

function helperHarness() {
  const observers = [], api = { calls: 0, redactSpans: null };
  api.redactSpans = async () => { api.calls++; return { spans: [[[0, 6]]] }; };
  class Observer {
    constructor(callback) { this.callback = callback; this.disconnected = false; observers.push(this); }
    observe(target, options) { this.target = target; this.options = options; }
    disconnect() { this.disconnected = true; }
  }
  const context = {
    api, MutationObserver: Observer, presenting: () => true, RETRY_MS: [1000, 2000],
    setTimeout, clearTimeout, console,
  };
  const source = select(read('termmask.js'), 'const fields = new Set();', "if (typeof window !== 'undefined')");
  vm.runInNewContext(source + '\nthis.maskField = maskField; this.fields = fields;', context);
  return { ...context, observers, api };
}

test('active masking and input survive; cleanup is idempotent and silences old deliveries', async () => {
  const h = helperHarness(), el = field();
  const stop = h.maskField(el), observer = h.observers[0], input = el.listeners.get('input');
  await flush();
  assert.equal(el.value, 'secret');
  assert.ok(el.classes.has('mask-secret'));
  input();
  await wait(270); await flush();
  assert.equal(h.api.calls, 2, 'ordinary input still checks the active field');
  assert.equal(el.value, 'secret');
  stop(); stop();
  assert.equal(observer.disconnected, true);
  assert.equal(el.listeners.has('input'), false);
  assert.equal(h.fields.size, 0);
  const calls = h.api.calls;
  observer.callback(); input();
  await wait(300);
  assert.equal(h.api.calls, calls, 'stopped observer/input cannot start another redact');
  assert.equal(el.value, 'secret', 'cleanup never rewrites field content');
});

test('cleanup invalidates an already pending redact answer', async () => {
  const h = helperHarness(), el = field();
  let answer;
  h.api.redactSpans = () => new Promise(resolve => { answer = () => resolve({ spans: [[[0, 6]]] }); });
  const stop = h.maskField(el);
  stop();
  answer(); await flush();
  assert.equal(el.classes.has('mask-secret'), false);
  assert.equal(el.value, 'secret');
});

class ScopedMap extends Map {
  bound(hostID) { assert.equal(hostID, 'host-a'); return this; }
}

function ownerHarness() {
  const h = helperHarness(), composers = new ScopedMap(), events = new Map();
  const bus = {
    on(name, fn) { (events.get(name) || events.set(name, []).get(name)).push(fn); },
    emit(name, payload) { for (const fn of events.get(name) || []) fn(payload); },
  };
  const pane = {
    id: 'term', hostID: 'host-a', ws: 'ws', agent: { run: 'run' },
    el: { append(node) { node.isConnected = true; } }, refit() {}, focus() {},
  };
  const document = { activeElement: null, contains: node => node.isConnected };
  const composer = () => {
    const ta = field('draft'), lastText = field('sent');
    const el = { isConnected: false, remove() { this.isConnected = false; } };
    const stops = [h.maskField(ta), h.maskField(lastText)];
    return {
      el, ta, lastText, run: 'run', ws: 'ws', compact: true,
      draftOwner: { terminal: pane.id, hostID: pane.hostID, run: pane.agent.run, ws: pane.ws, key: 'loom.drafts:host-a' },
      unmask: () => { for (const stop of stops) stop(); },
      keepDraft: { cancel() {} }, grow() {}, sync() {}, checkSteer() {}, restored() {},
      insertText() {}, addImages() {}, resume: { typed() {} },
    };
  };
  const saved = [];
  const context = {
    composers, bus, document, composer, paneOf: () => pane, console,
    draftOf: () => null, restoredThisPage: new Set(), pinnedCodeContexts: () => [],
    addQuote() {}, renderImages() {}, renderCodeContexts() {}, toast() {},
    saveDraft: (...args) => saved.push(args),
  };
  const source = read('delivery.js');
  const code = select(source, 'export function toggleComposer', '// A reference made elsewhere')
    + select(source, 'function closeComposer', '// TerminalPane.dispose')
    + select(source, "bus.on('terminal-disposed'", 'function composer');
  vm.runInNewContext(code + '\nthis.toggle = toggleComposer; this.close = closeComposer;', context);
  return { h, composers, bus, context, saved };
}

test('real close/rebind/dispose owner paths release old fields and preserve current content', async () => {
  const f = ownerHarness(), { h } = f;
  assert.equal(f.context.toggle('term', true, { focus: false }), true);
  const first = f.composers.get('term'), firstObservers = h.observers.slice(0, 2);
  await flush();
  assert.ok(first.ta.classes.has('mask-secret'));
  first.el.isConnected = false;
  assert.equal(f.context.toggle('term', true, { focus: false }), true);
  const second = f.composers.get('term'), secondObservers = h.observers.slice(2, 4);
  assert.ok(firstObservers.every(observer => observer.disconnected));
  assert.equal(second.ta.value, 'draft', 'rebind carries the current text');
  assert.equal(h.observers.length, 4, 'two fields per composer, no duplicate registration on the new node');
  await flush();
  assert.ok(second.ta.classes.has('mask-secret'));
  f.context.close('term', { refocus: false });
  assert.ok(secondObservers.every(observer => observer.disconnected));
  assert.equal(f.composers.has('term'), false);
  assert.equal(second.ta.value, 'draft');
  assert.deepEqual(f.saved, [['term', 'draft', 0, { terminal: 'term', hostID: 'host-a', run: 'run', ws: 'ws', key: 'loom.drafts:host-a' }]]);

  f.context.toggle('term', true, { focus: false });
  const third = f.composers.get('term'), thirdObservers = h.observers.slice(4, 6);
  f.bus.emit('terminal-disposed', { hostID: 'host-a', id: 'term' });
  assert.ok(thirdObservers.every(observer => observer.disconnected));
  assert.equal(f.composers.get('term'), third, 'dispose releases masking without deleting drafts/map state');
  const calls = h.api.calls;
  for (const observer of [...firstObservers, ...secondObservers, ...thirdObservers]) observer.callback();
  await wait(300);
  assert.equal(h.api.calls, calls, 'old owner generations cannot trigger more work');
  assert.equal(third.ta.value, 'draft');
});

// Real composer + Terminal.dispose/dropClosedPane; only platform I/O is stubbed.
async function permanentCloseHarness() {
  const dom = createDOM();
  const { document, window, Node, dispatch, storage } = dom;
  document.head = document.createElement('head'); document.prepend(document.head);
  window.localStorage = window.sessionStorage = storage;
  window.loomNative = { presentation: true };
  const observers = new Set(), timers = new Map(), calls = [];
  let now = 0, serial = 0;
  const flush = async () => { for (let i = 0; i < 8; i++) await Promise.resolve(); };
  const setTimer = (fn, ms = 0) => { const id = ++serial; timers.set(id, { fn, at: now + ms }); return id; };
  const clearTimer = id => timers.delete(id);
  async function tick(ms) {
    const end = now + ms;
    for (let count = 0; count < 100; count++) {
      const next = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at)[0];
      if (!next) { now = end; await flush(); return; }
      now = next[1].at; timers.delete(next[0]); next[1].fn(); await flush();
    }
    throw new Error('unbounded fixture timer loop');
  }
  class Observer {
    constructor(callback) { this.callback = callback; this.records = []; this.target = null; this.disconnects = 0; observers.add(this); }
    observe(target, options) { this.target = target; this.options = options; }
    disconnect() { this.target = null; this.records = []; this.disconnects++; }
    takeRecords() { const r = this.records; this.records = []; return r; }
  }
  function mutation(target) {
    for (const o of observers) {
      if (!o.target || !(o.target === target || o.options.subtree && o.target.contains(target))) continue;
      o.records.push({ type: 'childList', target });
      if (o.queued) continue;
      o.queued = true;
      queueMicrotask(() => { o.queued = false; const records = o.takeRecords(); if (records.length) o.callback(records, o); });
    }
  }
  const append = Node.prototype.append;
  Node.prototype.append = function (...nodes) { append.apply(this, nodes); mutation(this); };
  const remove = Node.prototype.remove;
  Node.prototype.remove = function () { const p = this.parentNode; remove.call(this); if (p) mutation(p); };
  function h(sel, attrs, ...kids) {
    const m = sel.match(/^([a-z0-9-]+)?((?:[.#][\w-]+)*)$/i), el = document.createElement(m?.[1] || 'div');
    // overlay-dom gives every element a value; real span/div elements have no
    // value IDL property, so maskField correctly reads their textContent.
    if (!['INPUT', 'TEXTAREA', 'SELECT', 'BUTTON', 'OPTION'].includes(el.tagName)) delete el.value;
    for (const part of (m?.[2] || '').match(/[.#][\w-]+/g) || []) part[0] === '.' ? el.classList.add(part.slice(1)) : el.id = part.slice(1);
    if (attrs && (typeof attrs !== 'object' || attrs instanceof Node || Array.isArray(attrs))) { kids.unshift(attrs); attrs = null; }
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k === 'style') Object.assign(el.style, v);
      else el.setAttribute(k, v === true ? '' : v);
    }
    for (const k of kids.flat(Infinity)) if (k != null && k !== false) el.append(k);
    return el;
  }
  const noop = () => {};
  const errors = [], references = new Map();
  const handlers = new Map();
  const bus = { on(type, fn) { const list = handlers.get(type) || []; list.push(fn); handlers.set(type, list); return () => handlers.set(type, list.filter(f => f !== fn)); }, emit(type, ...args) { for (const f of [...handlers.get(type) || []]) f(...args); } };
  let hostID = 'host-a';
  class HostScopedMap extends ProductionHostScopedMap {
    constructor(host = () => hostID, ...rest) { super(host, ...rest); }
  }
  const p = { id: 'terminal-a', hostID, ws: 'ws-a', key: 'terminal:terminal-a', agent: { run: 'run-a', engine: 'codex', profile: 'codex' }, info: { cwd: '/offline', alive: true }, el: h('div.pane'), label: () => 'Agent', refit: noop, focus: noop };
  document.body.append(p.el);
  const app = { wsId: 'ws-a', ui: { ctx: 'ctx-a' }, terms: new Map([[p.id, p.info]]), agents: new Map([[p.agent.run, {}]]) };
  const api = { redactSpans(texts) {
    calls.push([...texts]);
    return Promise.resolve({ spans: texts.map(t => t.includes('secret') ? [[0, t.length]] : []) });
  } };
  const debounce = (fn, ms) => { let timer = 0; const go = (...args) => { clearTimer(timer); timer = setTimer(() => { timer = 0; fn(...args); }, ms); }; go.cancel = () => { clearTimer(timer); timer = 0; }; return go; };
  const model = {
    discussKey: () => 'offline-discuss', loadDiscuss: () => new Set(), loadImages: () => new Map(),
    composerPlaceholder: () => 'message', answerTarget: () => null, interjectActions: () => ({ show: false, now: {}, interrupt: {} }),
    textSize: text => ({ bytes: text.length, lines: text.split('\n').length }), sizeLabel: () => '',
    atQuery: () => null, slashQuery: () => null, slashOf: () => null,
  };
  const vals = {
    h, bus, app, api, apiFor: () => api, hostIdentity: () => hostID === 'self' ? 'page-daemon' : hostID, activeHostID: () => hostID, HostScopedMap,
    paneOf: (id, host = hostID) => paneIndex.bound(host).get('terminal:' + id), allPanes: () => [...paneIndex.values()],
    icon: () => h('span'), cliLabel: x => x, cliLogo: () => h('span'), isMac: true,
    debounce, soon: fn => debounce(fn, 16), asset: x => x, setTime: noop,
    toastError: (prefix, error) => errors.push({ prefix, error }),
    drawerExtras: [], paneChips: [], pinnedCodeContexts: id => references.get(hostID + ':' + id) || [], codeContextFor: () => null, wakeupPlaceholder: () => '', coldSend: () => null,
    resumePasteBar: () => ({ el: h('div'), typed: noop }), createImeGuard: () => ({ ownsKeyDown: () => false }),
    slashTable: async () => [], displayName: () => 'Agent', shortcutOf: () => '',
  };
  const context = vm.createContext({ console, window, document, Node, navigator: { platform: 'MacIntel' }, MutationObserver: Observer, setTimeout: setTimer, clearTimeout: clearTimer, cancelAnimationFrame: clearTimer, queueMicrotask, TextEncoder, URL });
  const paneIndex = new HostScopedMap(); paneIndex.set(p.key, p);
  Object.assign(context, { switchTimings, bus, fontGesture: null, floating: null, resizeGate: { dragEnded: noop }, leaveImage: noop, leavePath: noop, closeTerminalSearch: noop, closeTermHints: noop,
    panes: paneIndex, pool: { delete: noop }, poolKey: (id, host) => resourceKey(host, 'terminal', id), forgetTerm: noop, termBatch: { drop: noop } });
  const terminalSource = read('terminals.js');
  const disposeStart = terminalSource.indexOf('  dispose({ closed = false } = {}) {');
  assert.notEqual(disposeStart, -1, 'production Terminal disposal method exists');
  const disposeEnd = terminalSource.indexOf('\n}', disposeStart);
  const actualDispose = vm.runInContext('({' + terminalSource.slice(disposeStart, disposeEnd) + '\n}).dispose', context);
  const modules = new Map();
  const importNames = new Map();
  const deliverySource = read('delivery.js');
  for (const m of deliverySource.matchAll(/import\s+\{([^}]+)\}\s+from\s+['"]([^'"]+)['"]/g)) {
    const names = m[1].split(',').map(n => n.trim().split(/\s+as\s+/)[0]);
    importNames.set(m[2], [...new Set([...(importNames.get(m[2]) || []), ...names])]);
  }
  function stub(id) {
    const names = id === './delivery-model.js' ? Object.keys(model) : importNames.get(id) || ['api'];
    return new vm.SyntheticModule(names, function () { for (const n of names) this.setExport(n, id === './delivery-model.js' ? model[n] : Object.hasOwn(vals, n) ? vals[n] : noop); }, { context, identifier: id });
  }
  async function load(id) {
    if (modules.has(id)) return modules.get(id);
    const actual = id === '../vendor/xterm/deferred-reflow.mjs' || ['delivery.js', 'termmask.js', 'termmask-model.js', 'redact.js'].includes(id.replace('./', ''));
    let module;
    if (!actual) module = stub(id);
    else {
      let source = read(id);
      if (id === './delivery.js') source += '\nexport { composers as __reviewComposers, closeComposer as __reviewClose, render as __reviewRender, draftsNow as __draftsNow };';
      if (id === './termmask.js') source += '\nexport { fields as __reviewFields };';
      module = new vm.SourceTextModule(source, { context, identifier: id });
    }
    modules.set(id, module);
    await module.link(spec => load(spec));
    return module;
  }
  // Use the real bounded draft model, with unrelated UI helpers stubbed.
  const draftCode = select(read('delivery-model.js'), 'export const DRAFTS_KEY', '// ---------- 「稍后发送」');
  Object.assign(model, vm.runInNewContext(draftCode + '\n({draftKey, loadDrafts, setDraft})', { TextEncoder }));
  const delivery = await load('./delivery.js'); await delivery.evaluate();
  const d = delivery.namespace, mask = modules.get('./termmask.js').namespace;
  const snapshot = () => ({ fields: mask.__reviewFields.size, connectedObservers: [...observers].filter(o => o.target).length, redactCalls: calls.length });

  Object.assign(context, { app, tabOf: () => null, spaces: new Map(), termCtx: new Map(), ctxUi: () => ({ tabs: [] }), forgetTerminal: noop,
    saveUiNow: noop, renderContext: noop, cur: () => 'other-context', focusActive: noop, focusEmpty: noop });
  const dropClosed = vm.runInContext('(() => {' + select(terminalSource, 'function dropClosedPane(', '// FT16-02:') + '; return dropClosedPane; })()', context);
  function open(pane, text, caret = text.length) {
    Object.assign(pane, { kind: 'terminal', ctx: 'ctx-a', cancelGeometryInput: noop, inputHold: { drop: noop }, endPointerDrag: noop,
      cancelCwdObservation: noop, dropWebgl: noop, dispose: actualDispose });
    paneIndex.bound(pane.hostID).set(pane.key, pane); app.terms.set(pane.id, pane.info);
    document.body.append(pane.el);
    assert.equal(d.toggleComposer(pane.id, true, { focus: false }), true);
    const c = d.__reviewComposers.bound(pane.hostID).get(pane.id);
    c.ta.value = text; c.ta.setSelectionRange(caret, caret); dispatch(c.ta, 'input');
    return c;
  }
  // The existing multi-send add-on releases its bus roots on terminals-changed
  // once the composer is detached. Exercise its actual registration/teardown.
  function registerMultisend(c) {
    const source = select(read('multisend.js'), '  const repaint = () => {', '  place(refNote);');
    vm.runInNewContext(source, { ta: c.ta, chip: c.el, document, bus, paintChip: noop, menu: null });
  }
  const clonePane = (id = p.id, host = hostID, run = p.agent.run) => ({ ...p, id, hostID: host, key: 'terminal:' + id, agent: { ...p.agent, run }, el: h('div.pane') });
  return { d, p, open, clonePane, dropClosed, tick, snapshot, mask, model, storage, references, errors, calls, handlers,
    document, window, dispatch, paneIndex, app, registerMultisend, setHost: host => { hostID = host; } };
}

test('real permanent close saves the newest text/caret before releasing composer, masks and add-on roots', async () => {
  const f = await permanentCloseHarness();
  const c = f.open(f.p, 'secret initial', 6);
  await f.tick(250);
  assert.ok(c.ta.classList.contains('mask-secret'), 'live masking still works');
  c.ta.value = 'secret newest draft'; c.ta.setSelectionRange(9, 9); f.dispatch(c.ta, 'input');
  f.references.set('host-a:' + f.p.id, [{ text: 'quoted code', quote: { label: 'original ref', title: 'title' } }]);
  const counts = () => ['agents', 'terminals-changed'].map(name => f.handlers.get(name).length);
  const before = counts(); f.registerMultisend(c);
  assert.deepEqual(counts(), before.map(n => n + 1));
  const key = 'loom.drafts:host-a';
  assert.equal(f.storage.getItem(key), null, 'the one-second draft timer has not fired');
  const setItem = f.storage.setItem.bind(f.storage);
  let writes = 0;
  f.storage.setItem = (k, v) => {
    if (k === key) {
      writes++;
      assert.equal(f.d.__reviewComposers.get(f.p.id), c, 'owner still exists at persistence');
      assert.equal(f.paneIndex.get(f.p.key), f.p);
      assert.equal(c.el.isConnected, true);
      assert.equal(f.mask.__reviewFields.size, 2);
    }
    setItem(k, v);
  };
  f.dropClosed(f.p, f.p.key);
  const stored = JSON.parse(f.storage.getItem(key))['run-a'];
  assert.equal(stored.text, 'secret newest draft');
  assert.equal(stored.caret, 9); assert.equal(stored.ws, 'ws-a');
  assert.deepEqual(stored.refs, [{ label: 'original ref', title: 'title', text: 'quoted code' }]);
  assert.equal(f.paneIndex.size, 0); assert.equal(f.app.terms.size, 0);
  assert.equal(f.d.__reviewComposers.size, 0); assert.equal(c.el.parentNode, null);
  assert.equal(f.snapshot().fields, 0); assert.equal(f.snapshot().connectedObservers, 0);
  assert.deepEqual(counts(), before, 'existing multi-send listeners release their composer references');
  const redactCalls = f.calls.length;
  f.p.dispose({ closed: true }); await f.tick(1500);
  assert.equal(writes, 1, 'cancelled keepDraft and repeated disposal do not write again');
  assert.equal(f.calls.length, redactCalls, 'disposed masks start no more work');
  assert.deepEqual(f.errors, []);
});

test('temporary disposal and parking preserve same-id text/caret reuse and live masking', async () => {
  const f = await permanentCloseHarness();
  const first = f.open(f.p, 'secret temporary draft', 7);
  f.p.dispose();
  assert.equal(f.d.__reviewComposers.get(f.p.id), first);
  assert.equal(f.storage.getItem('loom.drafts:host-a'), null);
  assert.equal(f.snapshot().fields, 0);
  const next = f.clonePane();
  f.paneIndex.set(next.key, next); f.document.body.append(next.el);
  f.d.toggleComposer(next.id, true, { focus: false });
  const rebound = f.d.__reviewComposers.get(next.id);
  assert.notEqual(rebound, first);
  assert.equal(rebound.ta.value, 'secret temporary draft'); assert.equal(rebound.ta.selectionStart, 7);
  assert.equal(f.snapshot().fields, 2); assert.equal(f.snapshot().connectedObservers, 2);
  next.el.remove(); f.document.body.append(next.el); f.d.__reviewRender();
  assert.equal(f.d.__reviewComposers.get(next.id), rebound, 'parking reuses the connected composer');
  f.dispatch(rebound.ta, 'input'); await f.tick(250);
  assert.ok(rebound.ta.classList.contains('mask-secret'));
  f.dropClosed(next, next.key);
  assert.equal(f.d.__reviewComposers.size, 0);
  assert.equal(JSON.parse(f.storage.getItem('loom.drafts:host-a'))['run-a'].caret, 7);
});

test('background permanent close uses captured self-host identity and leaves same-id current-host drafts intact', async () => {
  const f = await permanentCloseHarness();
  f.setHost('self');
  const a = f.clonePane('same-terminal', 'self', 'same-run');
  const aBox = f.d.__draftsNow(), refs = [{ label: 'A ref', text: 'host A code' }];
  f.model.setDraft(aBox.map, f.storage, aBox.key, 'same-run', { text: 'old A', caret: 2, refs, ws: 'ws-a' });
  const ca = f.open(a, 'A newest', 3);
  f.setHost('host-b');
  const b = f.clonePane(a.id, 'host-b', 'same-run');
  const cb = f.open(b, 'secret B newest', 4);
  f.references.set('host-b:' + b.id, [{ text: 'B ref must stay B', quote: { label: 'B ref' } }]);
  const bBox = f.d.__draftsNow();
  f.model.setDraft(bBox.map, f.storage, bBox.key, 'same-run', { text: 'B stored', caret: 1, refs: [], ws: 'ws-b' });
  const bStored = f.storage.getItem(bBox.key);
  f.model.setDraft(bBox.map, null, bBox.key, 'same-run', { text: 'B memory', caret: 5, refs: [], ws: 'ws-b' });
  a.dispose({ closed: true });
  const storedA = JSON.parse(f.storage.getItem('loom.drafts:page-daemon'))['same-run'];
  assert.equal(storedA.text, 'A newest'); assert.equal(storedA.caret, 3); assert.equal(storedA.ws, 'ws-a');
  assert.deepEqual(storedA.refs, refs, 'foreign close never reads active-host references');
  assert.equal(f.storage.getItem('loom.drafts:self'), null, 'self uses the captured page-host storage identity');
  assert.equal(f.d.__reviewComposers.bound('self').has(a.id), false); assert.equal(ca.el.parentNode, null);
  assert.equal(f.d.__reviewComposers.get(b.id), cb); assert.equal(cb.ta.value, 'secret B newest');
  assert.equal(f.d.__draftsNow(), bBox, 'current in-memory draft cache is not replaced');
  assert.equal(bBox.map.get('same-run').text, 'B memory'); assert.equal(f.storage.getItem(bBox.key), bStored);
  a.dispose({ closed: true });
  await f.tick(250); assert.ok(cb.ta.classList.contains('mask-secret'));
  cb.ta.value = ''; cb.ta.setSelectionRange(0, 0);
  f.references.delete('host-b:' + b.id);
  f.dropClosed(b, b.key);
  assert.equal(JSON.parse(f.storage.getItem(bBox.key))['same-run'], undefined, 'an explicitly emptied draft is removed only on its own host');
  assert.equal(JSON.parse(f.storage.getItem('loom.drafts:page-daemon'))['same-run'].text, 'A newest');
});

test('storage refusal and the existing size bound report errors while retaining the only latest text', async () => {
  const f = await permanentCloseHarness();
  const box = f.d.__draftsNow();
  f.model.setDraft(box.map, f.storage, box.key, 'run-a', { text: 'previous saved', caret: 1, refs: [], ws: 'ws-a' });
  const old = f.storage.getItem(box.key);
  const c = f.open(f.p, 'latest before quota failure', 8);
  const setItem = f.storage.setItem.bind(f.storage), quota = new Error('QuotaExceededError: offline fixture');
  f.storage.setItem = () => { throw quota; };
  f.dropClosed(f.p, f.p.key);
  assert.equal(f.errors.length, 1); assert.equal(f.errors[0].error, quota);
  assert.match(f.errors[0].prefix, /草稿未保存/);
  assert.equal(f.d.__reviewComposers.get(f.p.id), c, 'failed persistence cannot release the only latest text');
  assert.equal(c.ta.value, 'latest before quota failure'); assert.equal(c.ta.selectionStart, 8);
  assert.equal(f.storage.getItem(box.key), old); assert.equal(box.map.get('run-a').text, c.ta.value);
  assert.equal(f.snapshot().fields, 0); assert.equal(f.snapshot().connectedObservers, 0);
  await f.tick(1500); assert.equal(f.errors.length, 1, 'pending save was cancelled, with no hidden retry');
  f.storage.setItem = setItem;
  f.p.dispose({ closed: true });
  assert.equal(f.d.__reviewComposers.size, 0);
  assert.equal(JSON.parse(f.storage.getItem(box.key))['run-a'].text, c.ta.value);
  const largePane = f.clonePane('large', 'host-a', 'large-run');
  const large = f.open(largePane, 'x'.repeat(21 << 10), 20);
  f.dropClosed(largePane, largePane.key);
  assert.equal(f.errors.length, 2); assert.match(f.errors[1].error.message, /20 KiB/);
  assert.equal(f.d.__reviewComposers.get(largePane.id), large);
  assert.equal(large.ta.value.length, 21 << 10, 'the existing bound is not bypassed or silently truncated');
});

test('parked composer retains maskField registration across presentation OFF->ON and masks on remount and edits', async () => {
  const f = await permanentCloseHarness();
  f.window.loomNative.presentation = false;
  const c = f.open(f.p, 'secret parked draft', 6);
  await f.tick(10);
  assert.equal(f.snapshot().fields, 2);
  assert.equal(f.snapshot().connectedObservers, 0);
  assert.equal(c.ta.classList.contains('mask-secret'), false);

  // Park the pane (detach DOM while keeping composer alive, as on workspace/host switch).
  f.p.el.remove();
  assert.equal(c.ta.isConnected, false);

  // Toggle Presentation Mode OFF -> ON while parked.
  f.window.loomNative.presentation = true;
  f.dispatch(f.window, 'loom:native', { detail: { type: 'presentation' } });
  await f.tick(10);
  assert.equal(f.snapshot().fields, 2, 'detached parked fields stay registered');
  assert.equal(f.snapshot().connectedObservers, 2, 'observers attach while parked on OFF->ON');
  assert.equal(c.ta.classList.contains('mask-secret'), true, 'parked secret is already masked before remount');

  // Remount and edit: subsequent edits keep being checked and masked.
  f.document.body.append(f.p.el);
  assert.equal(c.ta.isConnected, true);
  c.ta.value = 'clean text';
  f.dispatch(c.ta, 'input');
  await f.tick(260);
  assert.equal(c.ta.classList.contains('mask-secret'), false);
  c.ta.value = 'another secret after remount';
  f.dispatch(c.ta, 'input');
  await f.tick(260);
  assert.equal(c.ta.classList.contains('mask-secret'), true, 'subsequent edits remain masked after remount');

  // Explicit close still unregisters cleanly.
  f.dropClosed(f.p, f.p.key);
  assert.equal(f.snapshot().fields, 0);
  assert.equal(f.snapshot().connectedObservers, 0);
});

test('parked composer retains maskField registration across presentation ON->OFF, removes .mask-secret, and disconnects observers', async () => {
  const f = await permanentCloseHarness();
  f.window.loomNative.presentation = true;
  const c = f.open(f.p, 'secret while presenting', 6);
  await f.tick(260);
  assert.equal(f.snapshot().fields, 2);
  assert.equal(f.snapshot().connectedObservers, 2);
  assert.equal(c.ta.classList.contains('mask-secret'), true);

  // Park the pane while presentation mode is ON.
  f.p.el.remove();
  assert.equal(c.ta.isConnected, false);

  // Toggle Presentation Mode ON -> OFF while parked.
  f.window.loomNative.presentation = false;
  f.dispatch(f.window, 'loom:native', { detail: { type: 'presentation' } });
  await f.tick(10);
  assert.equal(f.snapshot().fields, 2, 'detached parked fields remain registered for future toggles');
  assert.equal(f.snapshot().connectedObservers, 0, 'observers disconnect when presentation turns OFF while parked');
  assert.equal(c.ta.classList.contains('mask-secret'), false, '.mask-secret is removed even while parked');

  // Toggling back ON later still masks the parked composer.
  f.window.loomNative.presentation = true;
  f.dispatch(f.window, 'loom:native', { detail: { type: 'presentation' } });
  await f.tick(10);
  assert.equal(f.snapshot().connectedObservers, 2);
  assert.equal(c.ta.classList.contains('mask-secret'), true);

  f.dropClosed(f.p, f.p.key);
  assert.equal(f.snapshot().fields, 0);
  assert.equal(f.snapshot().connectedObservers, 0);
});
}
