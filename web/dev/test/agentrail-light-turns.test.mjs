// Focused regressions for the terminal (xterm) user-turn rail and quote
// fallback reading the light /user-turns sidecar for managed and manual CLIs:
// no full Agent detail request, identity checks (host/terminal/run/session/
// source), /clear + 409 + waiting + late results, ETag/304, revision dedupe,
// auto-input labels, duplicate prompt handling and unmanaged compatibility.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as railModel from '../../js/agentrail-model.js';
import * as quoteModel from '../../js/quote-model.js';

const jsPath = (file) => new URL(`../../js/${file}`, import.meta.url).pathname;
const readJs = (file) => fs.readFile(jsPath(file), 'utf8');
const flush = async () => { for (let i = 0; i < 8; i++) await new Promise(setImmediate); };
const json = (v) => JSON.parse(JSON.stringify(v));

async function railHarness() {
  const [railSrc, modelSrc, utilSrc, deliveryModelSrc] = await Promise.all([
    readJs('agentrail.js'), readJs('agentrail-model.js'), readJs('util.js'), readJs('delivery-model.js'),
  ]);
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    firstChild: { get() { return this.childNodes[0] || null; } },
    lastChild: { get() { return this.childNodes[this.childNodes.length - 1] || null; } },
    nextSibling: { get() { const p = this.parentNode; if (!p) return null; const i = p.childNodes.indexOf(this); return i >= 0 ? (p.childNodes[i + 1] || null) : null; } },
    nodeValue: { get() { return this._text; }, set(v) { this._text = String(v); } },
    attributes: { get() { return [...this.attrs.entries()].map(([name, value]) => ({ name, localName: name, namespaceURI: null, value })); } },
  });
  dom.Node.prototype.getAttributeNS = function (_ns, name) { return this.getAttribute(name); };
  dom.Node.prototype.setAttributeNS = function (_ns, name, value) { this.setAttribute(name, value); };
  dom.Node.prototype.removeAttributeNS = function (_ns, name) { this.removeAttribute(name); };
  dom.Node.prototype.hasAttributeNS = function (_ns, name) { return this.attrs.has(name); };
  dom.Node.prototype.insertBefore = function (node, ref) {
    if (node.parentNode) node.remove();
    node.parentNode = this;
    const idx = ref ? this.childNodes.indexOf(ref) : -1;
    if (idx < 0) this.childNodes.push(node);
    else this.childNodes.splice(idx, 0, node);
    return node;
  };
  dom.Node.prototype.removeChild = function (node) {
    const idx = this.childNodes.indexOf(node);
    if (idx >= 0) { this.childNodes.splice(idx, 1); node.parentNode = null; }
    return node;
  };
  dom.Node.prototype.hasAttribute = function (name) { return this.attrs.has(name); };

  const timers = new Map();
  let timerSeq = 0;
  const rafs = new Map();
  let rafSeq = 0;
  const context = vm.createContext({
    console,
    document: dom.document,
    Node: dom.Node,
    Element: dom.Element,
    window: { addEventListener() {} },
    navigator: { platform: 'Linux', userAgent: 'Node' },
    setTimeout: (fn, ms) => { const id = ++timerSeq; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    AbortController,
    requestAnimationFrame: (cb) => { const id = ++rafSeq; rafs.set(id, cb); return id; },
    cancelAnimationFrame: (id) => { rafs.delete(id); },
  });

  const calls = [];
  const agentCalls = [];
  let nextResponse = { notModified: false, etag: '"e0"', data: { userTurns: [] } };
  const appState = { wsId: 'ws-1' };
  const fakeApi = {
    agent: async (...args) => { agentCalls.push(args); throw new Error('managed rail must not read full agent detail'); },
    terminalUserTurns: async (id, q, opts) => {
      calls.push({ id, q: json(q), etag: opts?.conditional?.etag });
      const reply = typeof nextResponse === 'function' ? nextResponse(id, q, opts) : nextResponse;
      return reply;
    },
  };
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './agentrail.js') mod = new vm.SourceTextModule(railSrc, { context, identifier: jsPath('agentrail.js') });
    else if (specifier === './agentrail-model.js') mod = new vm.SourceTextModule(modelSrc, { context, identifier: jsPath('agentrail-model.js') });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: jsPath('util.js') });
    else if (specifier === './delivery-model.js') mod = new vm.SourceTextModule(deliveryModelSrc, { context, identifier: jsPath('delivery-model.js') });
    else if (specifier === './state.js') mod = new vm.SyntheticModule(['app'], function () { this.setExport('app', appState); }, { context });
    else if (specifier === './api.js') mod = new vm.SyntheticModule(['apiFor'], function () { this.setExport('apiFor', () => fakeApi); }, { context });
    else if (specifier === './host-client.js') mod = new vm.SyntheticModule(['activeHostID'], function () { this.setExport('activeHostID', () => 'host-1'); }, { context });
    else if (specifier === './clipboard.js') mod = new vm.SyntheticModule(['copyText'], function () { this.setExport('copyText', () => {}); }, { context });
    else if (specifier === './commands.js') mod = new vm.SyntheticModule(['shortcutOf'], function () { this.setExport('shortcutOf', () => ''); }, { context });
    else if (specifier === './perf.js') mod = new vm.SyntheticModule(['count'], function () { this.setExport('count', () => {}); }, { context });
    else {
      const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const all = [railSrc, modelSrc, utilSrc, deliveryModelSrc].join('\n');
      const names = [...new Set([...all.matchAll(new RegExp(`(?:import|export)\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))]
        .flatMap((m) => m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)))];
      mod = new vm.SyntheticModule(names, function () { for (const n of names) this.setExport(n, () => ''); }, { context });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const railMod = await load('./agentrail.js');
  await railMod.evaluate();
  const { AgentRail } = railMod.namespace;
  const { bus } = modules.get('./util.js').namespace;

  const makePane = (extra = {}) => {
    const paneEl = dom.document.createElement('div');
    const hostEl = dom.document.createElement('div');
    hostEl.clientHeight = 400;
    paneEl.clientWidth = 500;
    paneEl.append(hostEl);
    dom.document.body.append(paneEl);
    return {
      id: 'term-m', ws: 'ws-1', hostID: 'host-1', floating: false,
      agent: { run: 'run-1', engine: 'claude', session: 'sess-1', source: 'src-1' },
      info: { alive: true },
      el: paneEl, host: hostEl, chat: null, focus() {},
      ...extra,
    };
  };
  return {
    AgentRail, bus, makePane, calls, agentCalls,
    setResponse(fn) { nextResponse = fn; },
    runTimers() {
      for (const [id, t] of [...timers.entries()]) {
        timers.delete(id);
        t.fn();
      }
    },
    timerCount: () => timers.size,
  };
}

test('managed AgentRail uses light user-turns only: labels, dedupe, ETag/304, revision dedupe', async () => {
  const h = await railHarness();
  h.setResponse({
    notModified: false, etag: '"e1"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [
        { nativeId: 'u1', text: 'hello' },
        { nativeId: 'u1', text: 'hello' },
        { nativeId: 'u2', text: 'hello' },
        { nativeId: 'u3', text: '继续', by: 'argo', reason: 'error_resume', error: 'upstream 503' },
      ],
    },
  });
  const pane = h.makePane();
  const rail = new h.AgentRail(pane);
  await flush();
  assert.equal(h.agentCalls.length, 0, 'managed rail never requests full Agent detail');
  assert.deepEqual(h.calls[0], { id: 'term-m', q: { session: 'sess-1' }, etag: '' });
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['u1', 'u2', 'u3']);
  assert.equal(rail.turns[1].text, 'hello', 'identical prompt text keeps its own native id');
  assert.equal(rail.turns[2].by, 'argo');
  assert.equal(railModel.autoLabel(rail.turns[2]), 'Argo 自动续跑 · 因 503');

  h.setResponse({
    notModified: false, etag: '"e2"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'u1', text: 'hello' }, { nativeId: 'u2', text: 'hello' }, { nativeId: 'u4', text: 'updated' }],
    },
  });
  rail.turnsStale = true;
  await rail.loadTurns();
  assert.deepEqual(h.calls[1], { id: 'term-m', q: { session: 'sess-1' }, etag: '"e1"' });
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['u1', 'u2', 'u4']);
  assert.equal(rail.etag, '"e2"');

  h.setResponse({ notModified: true, etag: '"e2"' });
  await rail.loadTurns();
  assert.deepEqual(h.calls[2], { id: 'term-m', q: { session: 'sess-1' }, etag: '"e2"' });
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['u1', 'u2', 'u4'], '304 keeps rendered turns');
  assert.equal(rail.turnsStale, false);

  // A revision event loads once and is committed even though /user-turns
  // omits "revision"; the same revision later is deduplicated.
  h.setResponse({
    notModified: false, etag: '"e3"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'u1', text: 'hello' }, { nativeId: 'u5', text: 'fresh' }],
    },
  });
  rail.onAgentEvent({ ws: 'ws-1', run: 'run-1', hostID: 'host-1', revision: 'rev-7' });
  assert.equal(rail.turnsStale, true);
  h.runTimers();
  await flush();
  assert.equal(h.calls.at(-1).etag, '"e2"');
  assert.ok(rail.turns.some((t) => t.nativeId === 'u5'));
  assert.equal(rail.turnsRev, 'rev-7');
  assert.equal(rail.pendingEventRev, '');
  const settled = h.calls.length;
  rail.onAgentEvent({ ws: 'ws-1', run: 'run-1', hostID: 'host-1', revision: 'rev-7' });
  assert.equal(rail.turnsStale, false, 'same revision is ignored');
  assert.equal(h.timerCount(), 0);
  rail.onAgentEvent({ ws: 'ws-1', run: 'run-1', hostID: 'host-other', revision: 'rev-8' });
  assert.equal(rail.turnsStale, false, 'another host event is ignored');
  h.runTimers();
  await flush();
  assert.equal(h.calls.length, settled);
  assert.equal(h.agentCalls.length, 0);
  rail.dispose();
});

test('managed AgentRail recovers from /clear 409, clears on waiting, and rejects mismatched identity', async () => {
  const h = await railHarness();
  const base = {
    identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
    source: 'src-1',
  };
  h.setResponse({ notModified: false, etag: '"e1"', data: { ...base, userTurns: [{ nativeId: 'old', text: 'before clear' }] } });
  const pane = h.makePane();
  const rail = new h.AgentRail(pane);
  await flush();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['old']);

  // 409 session_changed forgets the stale session and does one light retry
  // without it, learning the new session/source from the reply.
  let step = 0;
  h.setResponse(async () => {
    step++;
    if (step === 1) throw { status: 409, code: 'session_changed' };
    return {
      notModified: false, etag: '"n1"',
      data: {
        identity: { run: 'run-1', engine: 'claude', session: 'sess-2' },
        source: 'src-2',
        userTurns: [{ nativeId: 'new', text: 'after clear' }],
      },
    };
  });
  rail.turnsStale = true;
  await rail.loadTurns();
  assert.deepEqual(h.calls.slice(-2), [
    { id: 'term-m', q: { session: 'sess-1' }, etag: '"e1"' },
    { id: 'term-m', q: {}, etag: '' },
  ]);
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['new'], 'old session turns are never kept');
  assert.equal(rail.turnsStale, false);
  assert.equal(rail.etag, '"n1"');

  // The terminal view may still report the old session; that must not undo
  // the identity proven by the reply.
  rail.syncSource();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['new']);
  h.setResponse({
    notModified: false, etag: '"n2"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-2' },
      source: 'src-2',
      userTurns: [{ nativeId: 'new', text: 'after clear' }, { nativeId: 'n2', text: 'next' }],
    },
  });
  await rail.loadTurns();
  assert.deepEqual(h.calls.at(-1), { id: 'term-m', q: { session: 'sess-2' }, etag: '"n1"' });
  assert.ok(rail.turns.some((t) => t.nativeId === 'n2'));

  // waiting clears rendered turns and stays dirty without spinning.
  h.setResponse({ notModified: false, etag: '', data: { waiting: '正在等待当前 CLI 的原生会话记录', userTurns: [] } });
  const callsBeforeWait = h.calls.length;
  rail.turnsStale = true;
  await rail.loadTurns();
  assert.equal(rail.turns.length, 0);
  assert.equal(rail.turnsStale, true);
  assert.equal(rail.el.hidden, true);
  assert.equal(h.timerCount(), 0);
  assert.equal(h.calls.length, callsBeforeWait + 1, 'waiting does not spin');

  // Restore a turn, then reject a terminal reuse (another run) response.
  h.setResponse({
    notModified: false, etag: '"e5"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-2' },
      source: 'src-2',
      userTurns: [{ nativeId: 'keep', text: 'current' }],
    },
  });
  await rail.loadTurns();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['keep']);

  let reuseStep = 0;
  h.setResponse(async () => {
    reuseStep++;
    return {
      notModified: false, etag: `"bad${reuseStep}"`,
      data: {
        identity: { run: 'run-2', engine: 'claude', session: 'sess-2' },
        source: 'src-2',
        userTurns: [{ nativeId: 'leak', text: 'other run' }],
      },
    };
  });
  rail.turnsStale = true;
  await rail.loadTurns();
  assert.equal(rail.turns.length, 0, 'a response for another run is never applied');
  assert.equal(rail.turnsStale, true);
  assert.equal(rail.etag, '');
  rail.dispose();
});

test('managed AgentRail discards late replies when the pane host/terminal/run/session/source changes', async () => {
  const h = await railHarness();
  h.setResponse({
    notModified: false, etag: '"e1"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'old', text: 'old turn' }],
    },
  });
  const pane = h.makePane();
  const rail = new h.AgentRail(pane);
  await flush();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['old']);

  let release;
  const pendingReply = new Promise((resolve) => { release = resolve; });
  h.setResponse(() => pendingReply);
  rail.turnsStale = true;
  const pending = rail.loadTurns();
  // The pane's native session/source changes while the old reply is in flight.
  pane.agent = { run: 'run-1', engine: 'claude', session: 'sess-3', source: 'src-3' };
  h.setResponse({
    notModified: false, etag: '"e3"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-3' },
      source: 'src-3',
      userTurns: [{ nativeId: 'fresh', text: 'new session' }],
    },
  });
  release({
    notModified: false, etag: '"stale"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'late', text: 'late old turn' }],
    },
  });
  await pending;
  await flush();
  assert.equal(rail.turns.some((t) => t.nativeId === 'late'), false, 'late old-session reply is not applied');
  assert.equal(rail.turns.length, 0, 'old turns were cleared on the identity change');
  h.runTimers();
  await flush();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['fresh']);
  assert.deepEqual(h.calls.at(-1), { id: 'term-m', q: { session: 'sess-3' }, etag: '' });

  // Reused terminal id: a reply for the old terminal never lands, and the
  // reload uses the new terminal id.
  let release2;
  const pendingReply2 = new Promise((resolve) => { release2 = resolve; });
  h.setResponse(() => pendingReply2);
  rail.turnsStale = true;
  const pending2 = rail.loadTurns();
  pane.id = 'term-new';
  h.setResponse({
    notModified: false, etag: '"tn1"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-3' },
      source: 'src-3',
      userTurns: [{ nativeId: 'new-term', text: 'new terminal' }],
    },
  });
  release2({
    notModified: false, etag: '"old-term"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-3' },
      source: 'src-3',
      userTurns: [{ nativeId: 'old-term', text: 'old terminal' }],
    },
  });
  await pending2;
  await flush();
  assert.equal(rail.turns.some((t) => t.nativeId === 'old-term'), false);
  assert.equal(rail.turns.length, 0);
  h.runTimers();
  await flush();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['new-term']);
  assert.deepEqual(h.calls.at(-1), { id: 'term-new', q: { session: 'sess-3' }, etag: '' });
  assert.equal(h.agentCalls.length, 0);
  rail.dispose();
});

test('unmanaged AgentRail still reads light user turns and keeps its session/source identity', async () => {
  const h = await railHarness();
  let response = {
    notModified: false, etag: '"u1"',
    data: {
      identity: { engine: 'codex', session: 'us1' },
      source: 'usrc1',
      userTurns: [{ nativeId: 'm1', text: 'manual prompt' }],
    },
  };
  h.setResponse(() => response);
  const pane = h.makePane({
    id: 'term-u', agent: null,
    info: { alive: true, unmanaged: { engine: 'codex', state: 'done', session: { id: 'us1', source: 'usrc1' } } },
  });
  const rail = new h.AgentRail(pane);
  await flush();
  assert.deepEqual(h.calls[0], { id: 'term-u', q: { session: 'us1' }, etag: '' });
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['m1']);

  // Session switch through 409 works for manual CLIs too.
  let step = 0;
  h.setResponse(async () => {
    step++;
    if (step === 1) throw { status: 409, code: 'session_changed' };
    response = {
      notModified: false, etag: '"u2"',
      data: {
        identity: { engine: 'codex', session: 'us2' },
        source: 'usrc2',
        userTurns: [{ nativeId: 'm2', text: 'resumed prompt' }],
      },
    };
    return response;
  });
  rail.turnsStale = true;
  await rail.loadTurns();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['m2']);
  assert.deepEqual(h.calls.slice(-2), [
    { id: 'term-u', q: { session: 'us1' }, etag: '"u1"' },
    { id: 'term-u', q: {}, etag: '' },
  ]);
  response = {
    notModified: false, etag: '"u3"',
    data: {
      identity: { engine: 'codex', session: 'us2' },
      source: 'usrc2',
      userTurns: [{ nativeId: 'm2', text: 'resumed prompt' }, { nativeId: 'm3', text: 'next' }],
    },
  };
  await rail.loadTurns();
  assert.deepEqual(h.calls.at(-1), { id: 'term-u', q: { session: 'us2' }, etag: '"u2"' });
  rail.dispose();
});

test('visibility toggling aborts in-flight rail reads and re-shows with the same identity and ETag', async () => {
  const h = await railHarness();
  h.setResponse({
    notModified: false, etag: '"v1"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'u1', text: 'first' }],
    },
  });
  const pane = h.makePane();
  const rail = new h.AgentRail(pane);
  await flush();
  assert.equal(rail.visible, true);
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['u1']);

  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  h.setResponse(() => gate);
  rail.turnsStale = true;
  const pending = rail.loadTurns();
  await flush();
  rail.intersecting = false;
  rail.applyVisible();
  assert.equal(rail.visible, false);
  assert.equal(rail.turnsStale, true);
  release({
    notModified: false, etag: '"late"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'late', text: 'hidden reply' }],
    },
  });
  await pending;
  await flush();
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['u1'], 'aborted hidden reply is discarded');

  h.setResponse({
    notModified: false, etag: '"v2"',
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 'u1', text: 'first' }, { nativeId: 'u2', text: 'second' }],
    },
  });
  rail.intersecting = true;
  rail.applyVisible();
  await flush();
  assert.equal(rail.visible, true);
  assert.deepEqual(h.calls.at(-1), { id: 'term-m', q: { session: 'sess-1' }, etag: '"v1"' });
  assert.deepEqual([...rail.turns].map((t) => t.nativeId), ['u1', 'u2']);
  rail.dispose();
});

test('quote turnFor falls back to light user-turns for managed/manual panes and enforces identity guards', async () => {
  const quoteSrc = (await readJs('quote.js')).replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const calls = [];
  const agentCalls = [];
  let curHost = 'host-a';
  const api = {
    agent: async (...args) => { agentCalls.push(args); throw new Error('turnFor must not read full agent detail'); },
    terminalUserTurns: async (id, q) => {
      calls.push({ host: curHost, id, q: json(q) });
      return typeof nextReply === 'function' ? nextReply(id, q) : nextReply;
    },
  };
  let nextReply = { data: { userTurns: [] } };
  const env = {
    cliLabel: (p) => p || 'Claude',
    apiFor: () => api,
    app: { ui: { ctx: 'ctx-a' } },
    activeHostID: () => curHost,
    focusRef: () => ({ hostID: curHost, wsID: 'ws-a' }),
    stillFocused: () => true,
    navigationIntent: () => () => true,
    toast() {}, toastError() {},
    register() {}, shortcutOf: () => '',
    focusedPane: () => null, paneOf: () => null,
    terminalMenuExtras: [], pathMenuExtras: [],
    addQuote: () => true, codeReferenceTarget: () => null,
    logicalLines: railModel.logicalLines,
    locateTurns: railModel.locateTurns,
    normalizeUserTurns: railModel.normalizeUserTurns,
    turnReadSource: railModel.turnReadSource,
    sameTurnSource: railModel.sameTurnSource,
    turnReadQuery: railModel.turnReadQuery,
    turnResponseMatches: railModel.turnResponseMatches,
    terminalQuote: quoteModel.terminalQuote,
    turnOf: quoteModel.turnOf,
    pathQuote: quoteModel.pathQuote,
    readRange: async () => ({ text: '', lines: [] }),
    lines: () => [],
    peekWindow: (ls) => ({ lines: ls }),
    chooseQuoteTarget: () => [],
  };
  vm.runInNewContext(`${quoteSrc}\nglobalThis.exports = { turnFor, quoteSelection };`, env);
  const { turnFor } = env.exports;

  const lines = ['❯ hello', 'assistant reply'].map((text) => ({ isWrapped: false, translateToString: () => text }));
  const buffer = { type: 'normal', length: lines.length, baseY: 0, cursorY: 1, getLine: (i) => lines[i] };
  const term = { buffer: { active: buffer } };
  const at = '2026-12-28T10:00:00Z';
  const managed = () => ({
    id: 'term-m', hostID: 'host-a', ws: 'ws-a', released: false, term,
    agent: { run: 'run-1', engine: 'claude', session: 'sess-1', source: 'src-1' },
    info: { alive: true },
  });

  // 1. Rail not loaded: read the light sidecar, not the full Agent detail.
  nextReply = {
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 't1', text: 'hello', at }],
    },
  };
  assert.deepEqual(await turnFor(managed(), term, buffer, 1), { n: 1, at });
  assert.deepEqual(calls.at(-1), { host: 'host-a', id: 'term-m', q: { session: 'sess-1' } });
  assert.equal(agentCalls.length, 0);

  // 2. Rail already loaded: no network at all.
  const loaded = managed();
  loaded.rail = { turnsLoaded: true, turns: [{ nativeId: 'r1', text: 'hello', at: '' }] };
  const callsBefore = calls.length;
  assert.deepEqual(await turnFor(loaded, term, buffer, 1), { n: 1, at: '' });
  assert.equal(calls.length, callsBefore);

  // 3. waiting / 409 / wrong identity all give no turn attribution.
  nextReply = { data: { waiting: '等待会话记录', userTurns: [] } };
  assert.equal(await turnFor(managed(), term, buffer, 1), null);
  assert.equal(calls.at(-1).id, 'term-m');
  nextReply = async () => { throw { status: 409, code: 'session_changed' }; };
  assert.equal(await turnFor(managed(), term, buffer, 1), null);
  nextReply = {
    data: {
      identity: { run: 'run-other', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 't1', text: 'hello', at }],
    },
  };
  assert.equal(await turnFor(managed(), term, buffer, 1), null, 'another run is rejected');

  // 4. A late reply after the session changed is rejected.
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  nextReply = () => gate;
  const p = managed();
  const pending = turnFor(p, term, buffer, 1);
  p.agent = { run: 'run-1', engine: 'claude', session: 'sess-2', source: 'src-1' };
  release({
    data: {
      identity: { run: 'run-1', engine: 'claude', session: 'sess-1' },
      source: 'src-1',
      userTurns: [{ nativeId: 't1', text: 'hello', at }],
    },
  });
  assert.equal(await pending, null, 'late reply for the old session is rejected');

  // 5. Manual CLI panes use the same light reader with their own identity.
  nextReply = {
    data: {
      identity: { engine: 'codex', session: 'us1' },
      source: 'usrc1',
      userTurns: [{ nativeId: 'm1', text: 'hello', at }],
    },
  };
  const manual = {
    id: 'term-u', hostID: 'host-a', ws: 'ws-a', released: false, term, agent: null,
    info: { alive: true, unmanaged: { engine: 'codex', session: { id: 'us1', source: 'usrc1' } } },
  };
  assert.deepEqual(await turnFor(manual, term, buffer, 1), { n: 1, at });
  assert.deepEqual(calls.at(-1), { host: 'host-a', id: 'term-u', q: { session: 'us1' } });

  // 6. A plain shell has no turn source and makes no request.
  const plain = { id: 'shell', hostID: 'host-a', ws: 'ws-a', released: false, term, agent: null, info: { alive: true } };
  const shellCalls = calls.length;
  assert.equal(await turnFor(plain, term, buffer, 1), null);
  assert.equal(calls.length, shellCalls);
  assert.equal(agentCalls.length, 0);
});

test('turn response must identify the run, native session and expected source', () => {
  const src = railModel.turnReadSource({ agent: { run: 'r', engine: 'claude', session: 's', source: 'a' } });
  const identity = { run: 'r', engine: 'claude', session: 's' };
  assert.equal(railModel.turnResponseMatches(src, {}), false);
  assert.equal(railModel.turnResponseMatches(src, { identity }), false);
  assert.equal(railModel.turnResponseMatches(src, { identity, source: 'a' }), true);
});
