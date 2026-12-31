// Regression tests for r42:
// - Option 1 Web UI: run-scoped releasedRun, agent-attached -> agent-released -> re-agent-attached,
//   lazy paneChips/paneActions mount, direct run1 -> run2 swaps, AgentChat unmanaged -> managed migration,
//   and host-owned autoManageCLI setting.
// - Bug B35: fastForwardLocalMain switch inside .set-row (search, decoration, palette toggle).
// - Bug B36: failed optimistic write to unconfirmed host setting rolls back without persisting to localStorage,
//   and unread numeric inputs allow explicit re-submission of the cached fallback value.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import {
  El, all, settings, app, bus, control, emit, sw, number, saved, settle,
  openPage, closePage, holdNextRead, switchHost, disk, writes, finish,
} from './support/settings-fixture.mjs';
import { hostState, sourceOf } from '../../js/host-settings.js';
import { hostDirectory, setHostDirectory } from '../../js/host-client.js';
import { DEFAULT_SETTINGS } from '../../js/state.js';

const JS_DIR = fileURLToPath(new URL('../../js', import.meta.url));

function installSelectors() {
  const query = El.prototype.querySelector;
  const queries = El.prototype.querySelectorAll;
  const closest = El.prototype.closest;
  const matches = El.prototype.matches;
  const normalize = El.prototype.normalize;
  const replaceWith = El.prototype.replaceWith;
  const setAttr = El.prototype.setAttribute;
  const getRects = El.prototype.getClientRects;
  const TextProto = Object.getPrototypeOf(document.createTextNode(''));
  const textData = Object.getOwnPropertyDescriptor(TextProto, 'data');
  const textReplaceWith = TextProto.replaceWith;
  const docQuery = document.querySelector;

  El.prototype.setAttribute = function (k, v) {
    setAttr.call(this, k, v);
    if (k === 'value') this.value = String(v);
  };
  El.prototype.getClientRects = function () {
    return this.classList.contains('set-miss') ? [] : [{ width: 10, height: 10 }];
  };

  const doReplaceWith = function (...nodes) {
    const p = this.parentNode;
    if (!p) return;
    const idx = p.childNodes.indexOf(this);
    if (idx < 0) return;
    p.childNodes.splice(idx, 1);
    this.parentNode = null;
    const flat = [];
    for (const raw of nodes) {
      const n = typeof raw === 'string' ? document.createTextNode(raw) : raw;
      if (n.tagName === '#FRAGMENT') flat.push(...n.childNodes);
      else flat.push(n);
    }
    for (let i = 0; i < flat.length; i++) {
      flat[i].parentNode = p;
      p.childNodes.splice(idx + i, 0, flat[i]);
    }
  };
  if (!textData) {
    Object.defineProperty(TextProto, 'data', {
      get() { return this.textContent; },
      set(v) { this.textContent = String(v); },
      configurable: true,
    });
  }
  TextProto.replaceWith = doReplaceWith;
  El.prototype.replaceWith = doReplaceWith;
  El.prototype.normalize = function () {
    const out = [];
    for (const c of this.childNodes) {
      if (c.nodeType === 3 && out.length && out[out.length - 1].nodeType === 3) {
        out[out.length - 1].textContent += c.textContent;
      } else out.push(c);
    }
    this.childNodes = out;
  };

  const matchSimple = (el, sel) => {
    if (!el || el.nodeType !== 1) return false;
    const s = sel.trim();
    if (!s) return false;
    if (s === '[data-key]') return !!el.dataset.key;
    if (s === '[data-key]:not(.set-reset)') return !!el.dataset.key && !el.classList.contains('set-reset');
    if (s === '[role="switch"][data-key]') return el.getAttribute('role') === 'switch' && !!el.dataset.key;
    if (s === '.settings-panel:not([hidden])') return el.classList.contains('settings-panel') && !el.hidden;
    if (s === '[role="radiogroup"][aria-label]') return el.getAttribute('role') === 'radiogroup' && el.hasAttribute('aria-label');
    if (s === '[role="group"][aria-label]') return el.getAttribute('role') === 'group' && el.hasAttribute('aria-label');
    if (s === 'mark.set-hit') return el.tagName === 'MARK' && el.classList.contains('set-hit');
    if (s.startsWith('#')) return (el.id || el.getAttribute('id')) === s.slice(1);
    if (s.startsWith('.')) return s.slice(1).split('.').every((c) => el.classList.contains(c));
    if (s.startsWith('[data-key="') && s.endsWith('"]')) return el.dataset.key === s.slice(11, -2);
    if (s === '[tabindex="0"]') return el.getAttribute('tabindex') === '0';
    return el.tagName.toLowerCase() === s.toLowerCase();
  };
  const matchOne = (el, selector) => {
    for (const group of selector.split(',')) {
      const parts = group.trim().split(/\s+/);
      if (!matchSimple(el, parts[parts.length - 1])) continue;
      let cur = el.parentElement;
      let ok = true;
      for (let i = parts.length - 2; i >= 0; i--) {
        while (cur && !matchSimple(cur, parts[i])) cur = cur.parentElement;
        if (!cur) { ok = false; break; }
        cur = cur.parentElement;
      }
      if (ok) return true;
    }
    return false;
  };

  El.prototype.matches = function (selector) { return matchOne(this, selector); };
  El.prototype.closest = function (selector) {
    for (let p = this; p; p = p.parentElement) if (matchOne(p, selector)) return p;
    return null;
  };
  El.prototype.querySelectorAll = function (selector) {
    return all(this).filter((n) => n !== this && matchOne(n, selector));
  };
  El.prototype.querySelector = function (selector) {
    return this.querySelectorAll(selector)[0] || null;
  };
  document.querySelector = (selector) => document.body.querySelector(selector);

  return {
    restore() {
      El.prototype.querySelector = query;
      El.prototype.querySelectorAll = queries;
      El.prototype.closest = closest;
      El.prototype.matches = matches;
      El.prototype.normalize = normalize;
      El.prototype.replaceWith = replaceWith;
      El.prototype.setAttribute = setAttr;
      El.prototype.getClientRects = getRects;
      if (!textData) delete TextProto.data;
      TextProto.replaceWith = textReplaceWith;
      document.querySelector = docQuery;
    },
  };
}

function loadTerminalPaneFixture({ initialAgent = null, unmanaged = undefined } = {}) {
  const source = fs.readFileSync(path.join(JS_DIR, 'terminals.js'), 'utf8');
  const start = source.indexOf('class TerminalPane {');
  const end = source.indexOf("registerPaneType('terminal'", start);
  assert.ok(start >= 0 && end > start, 'TerminalPane class bounds found');
  const paneClassSource = source.slice(start, end);

  const events = [];
  const clearedPrefs = [];
  const railEvents = [];
  const chatLifecycleCalls = [];
  let tabRenders = 0;
  let broadcastApplied = 0;
  let broadcastReconciled = 0;
  let updates = 0;
  let aborted = 0;
  let holdDropped = 0;
  let socketHandlers = null;

  const paneChips = [];
  const paneActions = [];
  const panes = new Map();
  const appState = { wsId: 'ws-1', terms: new Map() };
  const fakeTab = { id: 'tab-1' };

  class MiniEl {
    constructor(tag = 'div', name = '') {
      this.nodeType = 1;
      this.tagName = tag.toUpperCase();
      this.name = name;
      this.childNodes = [];
      this.dataset = {};
      this.hidden = false;
      this.title = '';
      this.textContent = '';
      this.attrs = {};
      this.classList = { toggle() {} };
    }
    insertBefore(node, before) {
      if (node.parentNode) node.parentNode.removeChild(node);
      node.parentNode = this;
      const idx = before ? this.childNodes.indexOf(before) : -1;
      if (idx >= 0) this.childNodes.splice(idx, 0, node);
      else this.childNodes.push(node);
      return node;
    }
    appendChild(node) { return this.insertBefore(node, null); }
    removeChild(node) {
      this.childNodes = this.childNodes.filter((n) => n !== node);
      node.parentNode = null;
      return node;
    }
    setAttribute(k, v) { this.attrs[k] = String(v); }
    getAttribute(k) { return this.attrs[k] ?? null; }
  }
  class MiniComment {
    constructor(data) { this.nodeType = 8; this.data = data; this.parentNode = null; }
  }

  class FakeLiveSocket {
    constructor(_pathFn, opts) {
      socketHandlers = opts;
      this.open = true;
      this.generation = 1;
    }
    close() { this.open = false; }
  }
  class FakeAgentChat {
    static clearStoredPreference(p) { clearedPrefs.push({ hostID: p.hostID, ws: p.ws, id: p.id }); }
  }
  class FakeAgentRail {
    constructor(p) { this.p = p; railEvents.push({ op: 'new', run: p.agent?.run || '' }); }
    syncSource() { railEvents.push({ op: 'sync', run: this.p.agent?.run || '' }); }
    dispose() { railEvents.push({ op: 'dispose', run: this.p.agent?.run || '' }); }
  }

  const sandbox = {
    LiveSocket: FakeLiveSocket,
    AgentChat: FakeAgentChat,
    AgentRail: FakeAgentRail,
    paneChips,
    paneActions,
    clientFor: () => ({}),
    terminalIoPath: (id) => `/api/terminals/${id}/io`,
    termStat: () => ({ msgs: 0, bytes: 0 }),
    hostFocused: () => true,
    isFloating: () => false,
    floating: { paint() {} },
    app: appState,
    panes,
    termCtx: { bound: () => new Map([['term-1', 'root:/repo']]) },
    unmanagedSignature: (u) => JSON.stringify(u || null),
    remoteSignature: (r) => JSON.stringify(r || null),
    renderTabs: () => { tabRenders++; },
    tabOf: () => fakeTab,
    applyBroadcast: () => { broadcastApplied++; },
    reconcileBroadcast: () => { broadcastReconciled++; },
    bus: { emit: (name, data) => events.push({ name, data }) },
    hasRunTasks: () => false, permissionMark: () => null,
    usageHead: () => ({ known: false }),
    usageMetrics: () => ({ model: '' }),
    cacheChip: () => null,
    hasCap: () => false,
    CAP: { editor: 'editor' },
    interruptChip: () => {},
    setText: (el, text) => { el.textContent = text; },
    usagePop: null,
    usagePane: null,
  };
  const Pane = vm.runInNewContext(paneClassSource + '\nTerminalPane', sandbox);

  // Register plugins before creating pane:
  // 0: agent chip A, 1: non-agent chip (like tile.js), 2: agent chip B, action 0: agent action (like fork.js)
  const pluginStats = { chipA: 0, tile: 0, chipB: 0, actionFork: 0, headPaints: [] };
  const chipANode = new MiniEl('span', 'chip-a');
  const tileNode = new MiniEl('button', 'tile-leave');
  const chipBNode = new MiniEl('span', 'chip-b');
  const forkNode = new MiniEl('button', 'fork-btn');

  paneChips.push((pane) => {
    if (!pane.agent) return null;
    pluginStats.chipA++;
    const paint = () => {
      chipANode.hidden = !pane.agent;
      chipANode.dataset.run = pane.agent?.run || '';
      pluginStats.headPaints.push(['chipA', pane.agent?.run || '']);
    };
    pane.onHeadUpdate(paint);
    paint();
    return chipANode;
  });
  paneChips.push((pane) => {
    if (pane.kind !== 'terminal') return null;
    pluginStats.tile++;
    return tileNode;
  });
  paneChips.push((pane) => {
    if (!pane.agent) return null;
    pluginStats.chipB++;
    const paint = () => {
      chipBNode.hidden = !pane.agent;
      chipBNode.dataset.run = pane.agent?.run || '';
      pluginStats.headPaints.push(['chipB', pane.agent?.run || '']);
    };
    pane.onHeadUpdate(paint);
    paint();
    return chipBNode;
  });
  paneActions.push((pane) => {
    if (!pane.agent) return null;
    pluginStats.actionFork++;
    const paint = () => {
      forkNode.hidden = !pane.agent;
      forkNode.dataset.run = pane.agent?.run || '';
      pluginStats.headPaints.push(['fork', pane.agent?.run || '']);
    };
    pane.onHeadUpdate(paint);
    paint();
    return forkNode;
  });

  const head = new MiniEl('div', 'head');
  const stopChip = new MiniEl('span', 'stop-chip');
  const chipAnchor = new MiniComment('pane-chips');
  const cacheEl = new MiniEl('span', 'cache');
  const actsEl = new MiniEl('div', 'acts');
  head.appendChild(stopChip);
  head.appendChild(chipAnchor);
  head.appendChild(cacheEl);
  head.appendChild(actsEl);

  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    kind: 'terminal',
    id: 'term-1',
    hostID: 'host-a',
    ws: 'ws-1',
    key: 'terminal:term-1',
    released: false,
    term: {},
    info: {
      id: 'term-1',
      ws: 'ws-1',
      alive: true,
      pinned: false,
      title: 'zsh',
      command: ['/bin/zsh', '-l'],
      agent: initialAgent || undefined,
      unmanaged,
    },
    head,
    _chipAnchor: chipAnchor,
    cacheEl,
    _actsEl: actsEl,
    _headUpdaters: [],
    _headAgentRun: initialAgent ? (initialAgent.run || '__agent__') : '',
    _mountedChips: new Map(),
    _mountedActions: new Map(),
    permEl: new MiniEl('span', 'perm'),
    modelEl: new MiniEl('span', 'model'),
    usageEl: new MiniEl('button', 'usage'),
    changeBtn: new MiniEl('button', 'change'),
    checkEl: new MiniEl('button', 'check'),
    moreBtn: new MiniEl('button', 'more'),
    membersBtn: new MiniEl('button', 'members'),
    stopChip,
    refreshing: { abort() { aborted++; } },
    inputHold: { drop() { holdDropped++; } },
    rail: null,
    chat: {
      active: true,
      updateCalls: 0,
      update() { this.updateCalls++; },
      onLifecycleChange() { chatLifecycleCalls.push(p.agent?.run || ''); },
    },
    card() { return null; },
    usageOf() { return null; },
    renderCheck() {},
    label() { return this.info.title; },
    applySetupSummary() {},
    update() {
      updates++;
      this.chat?.update?.();
      this.updateAgentInfo();
    },
  });
  p.mountPanePlugins();
  panes.set(p.key, p);
  appState.terms.set(p.id, p.info);
  p.connect();
  assert.ok(socketHandlers?.onText, 'connect registers onText handler');

  return {
    p,
    app: appState,
    events,
    clearedPrefs,
    railEvents,
    chatLifecycleCalls,
    pluginStats,
    nodes: { head, chipANode, tileNode, chipBNode, chipAnchor, cacheEl, actsEl, forkNode },
    sendText: (msg) => socketHandlers.onText(msg),
    counts: () => ({ tabRenders, broadcastApplied, broadcastReconciled, updates, aborted, holdDropped }),
  };
}

test('r42: dynamic agent-attached -> agent-released -> re-agent-attached cycles cleanly with lazy plugin mounting and run-scoped releasedRun', () => {
  const f = loadTerminalPaneFixture({
    unmanaged: { engine: 'claude', name: 'claude', state: 'working' },
  });

  // Before promotion: only the non-agent tile chip mounted; agent plugins stayed unmounted.
  assert.equal(f.pluginStats.tile, 1);
  assert.equal(f.pluginStats.chipA, 0);
  assert.equal(f.pluginStats.chipB, 0);
  assert.equal(f.pluginStats.actionFork, 0);
  assert.deepEqual(f.nodes.head.childNodes.map((n) => n.name || n.data), ['stop-chip', 'tile-leave', 'pane-chips', 'cache', 'acts']);
  assert.equal(f.nodes.actsEl.childNodes.length, 0);

  // 1. Promote plain terminal to run-1 via WS agent-attached.
  f.p.wsTitle = { title: 'stale-osc', at: Date.now() };
  f.sendText({
    type: 'agent-attached',
    id: 'term-1',
    run: 'run-1',
    agent: { run: 'run-1', profile: 'claude', engine: 'claude' },
    title: 'Claude Code',
    pinned: false,
  });

  assert.equal(f.p.releasedRun, null);
  assert.equal(f.p.agentReleased, false);
  assert.equal(f.p.wsTitle, null);
  assert.equal(f.p.refreshing, null);
  assert.deepEqual(f.p.agent, { run: 'run-1', profile: 'claude', engine: 'claude' });
  assert.equal(f.p.info.unmanaged, undefined, 'unmanaged state cleared on promote');
  assert.equal(f.p.info.title, 'Claude Code');
  assert.equal(f.p.info.pinned, false);
  assert.equal(f.app.terms.get('term-1').agent.run, 'run-1');

  // Lazy-mounted plugins appear in exact registration order before chipAnchor/cacheEl, with actions inside actsEl.
  assert.equal(f.pluginStats.chipA, 1);
  assert.equal(f.pluginStats.chipB, 1);
  assert.equal(f.pluginStats.actionFork, 1);
  assert.deepEqual(
    f.nodes.head.childNodes.map((n) => n.name || n.data),
    ['stop-chip', 'chip-a', 'tile-leave', 'chip-b', 'pane-chips', 'cache', 'acts'],
    'lazy-mounted chips preserve registration order around pre-mounted non-agent chip',
  );
  assert.deepEqual(f.nodes.actsEl.childNodes.map((n) => n.name), ['fork-btn']);
  assert.equal(f.nodes.chipANode.hidden, false);
  assert.equal(f.nodes.chipANode.dataset.run, 'run-1');
  assert.equal(f.nodes.forkNode.hidden, false);
  assert.equal(f.nodes.forkNode.dataset.run, 'run-1');
  assert.equal(f.p.chat.updateCalls, 1);
  assert.deepEqual(f.chatLifecycleCalls, ['run-1']);
  assert.deepEqual(f.events, [{ name: 'terminals-changed', data: undefined }]);
  assert.equal(f.counts().tabRenders, 1);
  assert.equal(f.counts().broadcastApplied, 1);
  assert.equal(f.counts().broadcastReconciled, 1);

  // 2. Demote back to plain shell via WS agent-released.
  f.sendText({
    type: 'agent-released',
    id: 'term-1',
    run: 'run-1',
    title: 'zsh',
    pinned: false,
    command: ['/bin/zsh', '-l'],
  });
  assert.equal(f.p.releasedRun, 'run-1');
  assert.equal(f.p.agentReleased, true);
  assert.equal(f.p.agent, null);
  assert.equal(f.p.info.title, 'zsh');
  assert.equal(f.nodes.chipANode.hidden, true, 'head updater hides agent chip on demote');
  assert.equal(f.nodes.chipBNode.hidden, true);
  assert.equal(f.nodes.forkNode.hidden, true, 'head updater hides agent action on demote');
  assert.equal(f.clearedPrefs.length, 1);

  // 3. Stale HTTP snapshot for released run-1 is ignored.
  const updatesAfterRelease = f.counts().updates;
  f.p.observeTerminal({
    id: 'term-1',
    ws: 'ws-1',
    alive: true,
    pinned: false,
    title: 'Claude Code',
    agent: { run: 'run-1', profile: 'claude', engine: 'claude' },
  });
  assert.equal(f.p.agent, null, 'stale snapshot for released run-1 must be dropped');
  assert.equal(f.counts().updates, updatesAfterRelease);

  // 4. Re-promote the SAME terminal to a NEW run-2 via WS agent-attached!
  f.sendText({
    type: 'agent-attached',
    id: 'term-1',
    run: 'run-2',
    agent: { run: 'run-2', profile: 'codex', engine: 'codex' },
    title: 'Codex',
    pinned: false,
  });
  assert.equal(f.p.releasedRun, null, 're-promotion clears run-scoped latch');
  assert.equal(f.p.agentReleased, false);
  assert.deepEqual(f.p.agent, { run: 'run-2', profile: 'codex', engine: 'codex' });
  assert.equal(f.p.info.title, 'Codex');
  // Plugins are reused (never double-mounted) and repainted for run-2!
  assert.equal(f.pluginStats.chipA, 1, 'chipA factory is never called twice');
  assert.equal(f.pluginStats.chipB, 1, 'chipB factory is never called twice');
  assert.equal(f.pluginStats.actionFork, 1, 'fork action factory is never called twice');
  assert.equal(f.nodes.chipANode.hidden, false);
  assert.equal(f.nodes.chipANode.dataset.run, 'run-2');
  assert.equal(f.nodes.chipBNode.dataset.run, 'run-2');
  assert.equal(f.nodes.forkNode.hidden, false);
  assert.equal(f.nodes.forkNode.dataset.run, 'run-2');
  assert.equal(f.chatLifecycleCalls[f.chatLifecycleCalls.length - 1], 'run-2');

  // 5. Release run-2, then verify observeTerminal with a NEW run-3 promotes cleanly (not blocked by old latch!).
  f.sendText({
    type: 'agent-released',
    id: 'term-1',
    run: 'run-2',
    title: 'zsh',
    pinned: false,
    command: ['/bin/zsh', '-l'],
  });
  assert.equal(f.p.releasedRun, 'run-2');

  f.p.observeTerminal({
    id: 'term-1',
    ws: 'ws-1',
    alive: true,
    pinned: false,
    title: 'Claude Code #3',
    agent: { run: 'run-3', profile: 'claude', engine: 'claude' },
  });
  assert.equal(f.p.releasedRun, null);
  assert.equal(f.p.agent?.run, 'run-3');
  assert.equal(f.nodes.chipANode.dataset.run, 'run-3');
  assert.equal(f.chatLifecycleCalls[f.chatLifecycleCalls.length - 1], 'run-3');

  // 6. Direct run-3 -> run-4 swap via observeTerminal updates plugins, chat lifecycle, and tabs.
  const tabsBeforeSwap = f.counts().tabRenders;
  f.p.observeTerminal({
    id: 'term-1',
    ws: 'ws-1',
    alive: true,
    pinned: false,
    title: 'Codex #4',
    agent: { run: 'run-4', profile: 'codex', engine: 'codex' },
  });
  assert.equal(f.p.agent?.run, 'run-4');
  assert.equal(f.nodes.chipANode.dataset.run, 'run-4');
  assert.equal(f.nodes.forkNode.dataset.run, 'run-4');
  assert.equal(f.chatLifecycleCalls[f.chatLifecycleCalls.length - 1], 'run-4');
  assert.equal(f.counts().tabRenders, tabsBeforeSwap + 1, 'direct run swap re-renders tabs');
});

test('K18: stale HTTP terminal snapshots never clobber WS agent-attached or resurrect released run1 over run2', async () => {
  const f = loadTerminalPaneFixture();

  // 1. Plain shell -> WS agent-attached(run-1).
  f.sendText({
    type: 'agent-attached',
    id: 'term-1',
    run: 'run-1',
    agent: { run: 'run-1', profile: 'claude', engine: 'claude' },
    title: 'Claude Code',
    pinned: false,
  });
  assert.equal(f.p.agent?.run, 'run-1');
  assert.equal(typeof f.p.agentEventAt, 'number');

  // Pre-attach HTTP poll (startedAt <= agentEventAt) returning plain shell must be dropped
  // and must restore app.terms (as in showWorkspace/settleWorkspace) without clearing chat pref or hold.
  const stalePlain = { id: 'term-1', ws: 'ws-1', alive: true, pinned: false, title: 'zsh' };
  f.app.terms.set('term-1', stalePlain);
  const preBatch = { runs: [], dirtyTabs: false, dirtyBroadcastTabs: undefined, dirtyDedupeTabs: null, changed: false, startedAt: f.p.agentEventAt - 50 };
  const updatesBefore = f.counts().updates;
  f.p.observeTerminal(stalePlain, preBatch);
  assert.equal(preBatch.runs.length, 0, 'stale pre-attach snapshot queues no observation');
  assert.equal(f.p.agent?.run, 'run-1', 'live WS-attached run-1 stays intact');
  assert.equal(f.app.terms.get('term-1').agent?.run, 'run-1', 'app.terms restored to live run-1');
  assert.equal(f.clearedPrefs.length, 0, 'chat preference not cleared by rejected snapshot');
  assert.equal(f.counts().holdDropped, 0, 'inputHold not dropped by rejected snapshot');
  assert.equal(f.counts().updates, updatesBefore);

  // Un-timestamped plain-shell snapshot while WS socket is open on the same generation is also dropped (liveWsStrip).
  f.p.observeTerminal({ id: 'term-1', ws: 'ws-1', alive: true, pinned: false, title: 'zsh' });
  assert.equal(f.p.agent?.run, 'run-1', 'un-timestamped snapshot cannot strip live WS-attached agent');
  assert.equal(f.clearedPrefs.length, 0);

  // 2. run-1 -> WS agent-released(run-1) -> WS agent-attached(run-2).
  f.sendText({
    type: 'agent-released',
    id: 'term-1',
    run: 'run-1',
    title: 'zsh',
    pinned: false,
    command: ['/bin/zsh', '-l'],
  });
  f.sendText({
    type: 'agent-attached',
    id: 'term-1',
    run: 'run-2',
    agent: { run: 'run-2', profile: 'codex', engine: 'codex' },
    title: 'Codex',
    pinned: false,
  });
  assert.equal(f.p.agent?.run, 'run-2');

  // Stale HTTP snapshot carrying dead run-1 (without startedAt and with stale startedAt) must never resurrect run-1.
  const staleRun1 = { id: 'term-1', ws: 'ws-1', alive: true, pinned: false, title: 'Claude Code', agent: { run: 'run-1', profile: 'claude', engine: 'claude' } };
  f.app.terms.set('term-1', staleRun1);
  f.p.observeTerminal(staleRun1);
  assert.equal(f.p.agent?.run, 'run-2', 'un-timestamped dead run-1 cannot overwrite live run-2');
  assert.equal(f.app.terms.get('term-1').agent?.run, 'run-2');

  const staleRun1Batch = { runs: [], startedAt: f.p.agentEventAt - 10 };
  f.p.observeTerminal(staleRun1, staleRun1Batch);
  assert.equal(staleRun1Batch.runs.length, 0);
  assert.equal(f.p.agent?.run, 'run-2', 'pre-transition run-1 snapshot cannot overwrite live run-2');

  // 3. A newer post-attach HTTP snapshot (startedAt > agentEventAt) with agent: undefined IS accepted.
  const postBatch = { runs: [], dirtyTabs: false, dirtyBroadcastTabs: undefined, dirtyDedupeTabs: null, changed: false, startedAt: f.p.agentEventAt + 50 };
  f.p.observeTerminal({ id: 'term-1', ws: 'ws-1', alive: true, pinned: false, title: 'zsh' }, postBatch);
  assert.equal(postBatch.runs.length, 1);
  for (const run of postBatch.runs) run();
  assert.equal(f.p.agent, null, 'authoritative post-attach snapshot demotes cleanly');

  // 4. sidebar.js refreshAgentTerminals stamps non-enumerable _startedAt before allTerminals() fetch
  // and terminals.js bus.on('agent-terminals') forwards list?._startedAt to batch.startedAt.
  const sidebarSrc = fs.readFileSync(path.join(JS_DIR, 'sidebar.js'), 'utf8');
  const fnStart = sidebarSrc.indexOf('export async function refreshAgentTerminals() {');
  const fnEnd = sidebarSrc.indexOf('\nexport function currentTree(', fnStart);
  assert.ok(fnStart >= 0 && fnEnd > fnStart);
  let now = 5000;
  let resolveFetch;
  const emitted = [];
  const cacheMap = new Map();
  const sidebarCtx = {
    document: { hidden: false },
    terminalMissed: new Set(),
    terminalReads: new Map(), AbortController,
    activeHostID: () => 'host-a',
    agentTerminalCache: { bound: () => cacheMap },
    apiFor: () => ({
      allTerminals: () => new Promise((r) => { resolveFetch = r; }),
    }),
    stampHost: (list, hostID) => list.map((x) => ({ ...x, hostID })),
    bus: { emit: (ev, data, hostID) => emitted.push({ ev, data, hostID }) },
    hostFocused: () => true,
    treeEl: null,
    renderSoon: () => {},
    Date: { now: () => now },
  };
  const refreshFn = vm.runInNewContext(
    sidebarSrc.slice(fnStart, fnEnd).replace(/^export /, '') + '\nrefreshAgentTerminals',
    sidebarCtx,
  );
  const pRefresh = refreshFn();
  now = 5750; // advance clock while request is in flight
  resolveFetch({ notModified: false, etag: 'e1', data: [{ id: 'term-1', ws: 'ws-1' }] });
  await pRefresh;
  assert.equal(emitted.length, 1);
  assert.equal(emitted[0].ev, 'agent-terminals');
  assert.equal(emitted[0].data._startedAt, 5000, 'startedAt captured BEFORE allTerminals() request');
  assert.equal(Object.prototype.propertyIsEnumerable.call(emitted[0].data, '_startedAt'), false, '_startedAt is non-enumerable');
  assert.equal(JSON.stringify(emitted[0].data), JSON.stringify([{ id: 'term-1', ws: 'ws-1', hostID: 'host-a' }]));

  // Verify terminals.js wires list?._startedAt into batch and defers clearStoredPreference after old.observeTerminal.
  const termSrc = fs.readFileSync(path.join(JS_DIR, 'terminals.js'), 'utf8');
  assert.match(termSrc, /bus\.on\('agent-terminals',[\s\S]{0,220}startedAt:\s*list\?\._startedAt/);
  for (const fnName of ['export function showWorkspace(', 'function settleWorkspace(']) {
    const s = termSrc.indexOf(fnName);
    const e = termSrc.indexOf('for (const observed of observations.runs)', s);
    assert.ok(s >= 0 && e > s, `${fnName} bounds found`);
    const body = termSrc.slice(s, e);
    const oldIdx = body.indexOf('old.observeTerminal(t, observations)');
    const clearIdx = body.indexOf('AgentChat.clearStoredPreference?.(t)');
    assert.ok(oldIdx > 0 && clearIdx > oldIdx, `${fnName} only clears stored pref for new panes after old.observeTerminal`);
  }
});

test('r42: AgentChat migrates chat:unmanaged:<engine> preference to chat:run:<run> across in-place promotion without closing Chat', () => {
  const source = fs.readFileSync(path.join(JS_DIR, 'agent-chat.js'), 'utf8');
  const start = source.indexOf('export class AgentChat {');
  assert.ok(start >= 0);
  const classSrc = source.slice(start).replace(/^export class AgentChat/, 'class AgentChat');

  const values = new Map();
  const storage = {
    getItem: (k) => (values.has(k) ? values.get(k) : null),
    setItem: (k, v) => values.set(k, String(v)),
    removeItem: (k) => values.delete(k),
  };
  const sandbox = {
    store: storage,
    chatScope: (pane) => `loom.chat:${pane.hostID}:${pane.ws}:${pane.id}`,
    activeHostID: () => 'host-a',
    document: { hidden: false },
  };
  const AgentChat = vm.runInNewContext(classSrc + '\nAgentChat', sandbox);

  const pane = {
    hostID: 'host-a',
    ws: 'ws-1',
    id: 'term-1',
    info: { alive: true, unmanaged: { engine: 'claude', name: 'claude' } },
    get agent() { return this.info.agent || null; },
  };

  const setActiveCalls = [];
  const invalidated = [];
  const chat = Object.create(AgentChat.prototype);
  Object.assign(chat, {
    p: pane,
    scope: 'loom.chat:host-a:ws-1:term-1',
    active: true,
    preferred: true,
    storedPref: 'chat:unmanaged:claude',
    toggle: { hidden: false },
    emptyTitle: { textContent: '' },
    items: new Map(),
    identity: { engine: 'claude', session: 'sess-1', run: '' },
    lifecycle: { alive: true, exited: false, released: false, awaitingViewer: false, exitCode: null },
    renderLifecycleBanner() {},
    renderBackgroundStatus() {},
    renderQuestion() {},
    renderApprovals() {},
    currentCard() { return null; },
    canPoll() { return false; },
    invalidateSession(reason) { invalidated.push(reason); this.identity = null; },
    setActive(active) { setActiveCalls.push(active); this.active = active; },
  });
  storage.setItem(chat.scope, 'chat:unmanaged:claude');

  // Promote unmanaged claude -> managed run-1 (same engine): preference migrates and Chat stays active!
  pane.info.agent = { run: 'run-1', engine: 'claude', profile: 'claude' };
  pane.info.unmanaged = undefined;
  chat.update();

  assert.equal(storage.getItem(chat.scope), 'chat:run:run-1', 'preference migrated to managed run token');
  assert.equal(chat.storedPref, 'chat:run:run-1');
  assert.equal(chat.preferred, true);
  assert.equal(chat.active, true, 'Chat stays open across unmanaged -> managed upgrade');
  assert.deepEqual(setActiveCalls, [], 'setActive(false) must not run on unmanaged -> managed migration');
  assert.deepEqual(invalidated, ['session'], 'syncRun invalidates old unmanaged identity');

  // Direct swap run-1 (stale released lifecycle) -> run-2 clears released lifecycle and closes Chat on unrelated run token.
  chat.identity = { engine: 'claude', session: 'sess-1', run: 'run-1' };
  chat.lifecycle = { alive: false, exited: true, released: true, awaitingViewer: false, exitCode: 0 };
  pane.info.agent = { run: 'run-2', engine: 'claude', profile: 'claude' };
  chat.update();
  assert.equal(chat.lifecycle.released, false, 'direct swap to live run-2 clears stale released lifecycle');
  assert.equal(chat.lifecycle.alive, true);
  assert.equal(chat.active, false, 'switching from run-1 to unrelated run-2 closes old Chat preference');
  assert.equal(storage.getItem(chat.scope), null);
});

test('K19: AgentChat.syncRun clears lifecycle.released after new agent-attached even when identity is null (bound or fresh Codex)', () => {
  const source = fs.readFileSync(path.join(JS_DIR, 'agent-chat.js'), 'utf8');
  const start = source.indexOf('export class AgentChat {');
  assert.ok(start >= 0);
  const classSrc = source.slice(start).replace(/^export class AgentChat/, 'class AgentChat');

  const storage = {
    getItem: () => null,
    setItem: () => {},
    removeItem: () => {},
  };
  const sandbox = {
    store: storage,
    chatScope: (pane) => `loom.chat:${pane.hostID}:${pane.ws}:${pane.id}`,
    activeHostID: () => 'host-a',
    document: { hidden: false },
  };
  const AgentChat = vm.runInNewContext(classSrc + '\nAgentChat', sandbox);

  const makeChat = (pane) => {
    const invalidated = [];
    const chat = Object.create(AgentChat.prototype);
    Object.assign(chat, {
      p: pane,
      scope: 'loom.chat:host-a:ws-1:term-1',
      active: true,
      preferred: false,
      storedPref: null,
      toggle: { hidden: false },
      emptyTitle: { textContent: '' },
      input: { disabled: false },
      items: new Map(),
      identity: null,
      lastIdentity: null,
      lifecycle: { alive: true, exited: false, released: false, awaitingViewer: false, exitCode: null },
      renderLifecycleBanner() {},
      renderBackgroundStatus() {},
      renderQuestion() {},
      renderApprovals() {},
      updateComposer() {},
      currentCard() { return null; },
      canPoll() { return false; },
      invalidateSession(reason) { invalidated.push(reason); this.identity = null; },
      setActive(active) { this.active = active; },
    });
    return { chat, invalidated };
  };

  // Case 1: Bound session run-1 -> waiting/released page sets identity=null, lastIdentity=prev, lifecycle.released=true.
  {
    const pane = {
      hostID: 'host-a', ws: 'ws-1', id: 'term-1',
      info: { alive: true, agent: { run: 'run-1', engine: 'claude', profile: 'claude' } },
      get agent() { return this.info.agent || null; },
    };
    const { chat, invalidated } = makeChat(pane);
    chat.identity = { engine: 'claude', session: 'sess-1', run: 'run-1' };
    chat.applyLifecycle({ waiting: '原 Agent 已退出', alive: false, exited: true, released: true, exitCode: 0 });
    chat.lastIdentity = chat.identity;
    chat.identity = null;
    assert.equal(chat.lifecycle.released, true);
    assert.equal(chat.lifecycle.releasedRun, 'run-1');

    // Still holding dead run-1 -> syncRun() must NOT prematurely clear released.
    chat.syncRun();
    assert.equal(chat.lifecycle.released, true, 'released stays latched while pane still holds dead run-1');
    assert.deepEqual(invalidated, []);

    // New run-2 attaches directly (without intervening plain-shell update) -> update() + onLifecycleChange().
    pane.info.agent = { run: 'run-2', engine: 'claude', profile: 'claude' };
    chat.update();
    chat.onLifecycleChange();
    assert.equal(chat.lifecycle.released, false, 'run-2 attach clears lifecycle.released even when identity was null');
    assert.equal(chat.lifecycle.alive, true);
    assert.equal(chat.lifecycle.exited, false);
    assert.equal(chat.isDead(), false);
    assert.equal(chat.lastIdentity, null, 'stale lastIdentity from run-1 is cleared');
    assert.deepEqual(invalidated, ['session'], 'stale session state is invalidated for run-2');
  }

  // Case 2: Fresh unbound Codex (both identity and lastIdentity are null) -> released -> codex-2 attaches.
  {
    const pane = {
      hostID: 'host-a', ws: 'ws-1', id: 'term-1',
      info: { alive: true, agent: { run: 'codex-1', engine: 'codex', profile: 'codex' } },
      get agent() { return this.info.agent || null; },
    };
    const { chat, invalidated } = makeChat(pane);
    chat.applyLifecycle({ waiting: '原 Agent 已退出', alive: false, exited: true, released: true });
    assert.equal(chat.lifecycle.released, true);
    assert.equal(chat.lifecycle.releasedRun, 'codex-1', 'releasedRun recorded from pane.agent.run when identity/lastIdentity are null');

    // While dead codex-1 is still on pane, syncRun() does not clear released.
    chat.syncRun();
    assert.equal(chat.lifecycle.released, true);
    assert.deepEqual(invalidated, []);

    // New codex-2 attaches -> update() + onLifecycleChange() restores live lifecycle cleanly.
    pane.info.agent = { run: 'codex-2', engine: 'codex', profile: 'codex' };
    chat.update();
    chat.onLifecycleChange();
    assert.equal(chat.lifecycle.released, false, 'fresh Codex re-attach clears lifecycle.released');
    assert.equal(chat.lifecycle.alive, true);
    assert.equal(chat.isDead(), false);
    assert.deepEqual(invalidated, ['session']);
  }
});

test('B35: fastForwardLocalMain switch stays inside .set-row so search, decoration, and palette toggle all work', async () => {
  const dom = installSelectors();
  let host;
  try {
    host = await openPage('workspace');
    const panel = host.querySelector('#settings-panel-workspace');
    assert.ok(panel, 'workspace settings panel exists');

    const ffSwitch = control(host, 'fastForwardLocalMain');
    const row = ffSwitch.closest('.set-row');
    assert.ok(row, 'fastForwardLocalMain switch must be nested inside .set-row');
    const lbl = row.querySelector('.lbl');
    assert.ok(lbl, '.set-row contains .lbl');
    assert.ok(lbl.querySelector('.set-scope'), 'small.set-scope stays inside div.lbl');
    assert.equal(row.querySelector('[data-key]:not(.set-reset)'), ffSwitch, 'decorate() finds fastForwardLocalMain inside .set-row');

    // 1. Settings search for '快进' must keep the .set-row AND its switch visible (not .set-miss).
    const query = host.querySelector('.settings-search');
    query.value = '快进';
    emit(query, 'keydown', { key: 'Enter' });
    assert.equal(row.classList.contains('set-miss'), false, 'matching .set-row is visible in search results');
    assert.equal(ffSwitch.classList.contains('set-miss'), false, 'fastForwardLocalMain switch is not hidden by prune()');
    assert.ok(row.contains(ffSwitch));
    query.value = '';
    emit(query, 'input', { isComposing: false });

    // 2. Row decoration renders .set-changed and .set-reset when non-default, and .set-read-err on read error.
    app.settings.fastForwardLocalMain = true;
    bus.emit('host-settings');
    const updatedRow = control(host, 'fastForwardLocalMain').closest('.set-row');
    assert.ok(updatedRow.querySelector('.set-changed'), 'changed badge renders on fastForwardLocalMain row');
    assert.ok(updatedRow.querySelector('.set-reset'), 'reset button renders on fastForwardLocalMain row');

    hostState().errors.fastForwardLocalMain = 'git settings offline';
    bus.emit('host-settings');
    const errSwitch = control(host, 'fastForwardLocalMain');
    const errRow = errSwitch.closest('.set-row');
    assert.ok(errRow.querySelector('.set-read-err'), 'read error renders on fastForwardLocalMain row');
    assert.equal(errSwitch.getAttribute('aria-describedby'), 'set-read-err-fastForwardLocalMain');
    delete hostState().errors.fastForwardLocalMain;
    app.settings.fastForwardLocalMain = false;
    bus.emit('host-settings');

    // 3. Command palette indexes fastForwardLocalMain as a live switch command (with switchKey).
    const cmd = settings.settingCommands().find((c) => c.title.includes('创建时安全快进本地默认分支'));
    assert.ok(cmd, 'palette lists fastForwardLocalMain');
    assert.match(cmd.title, /· 关$/, 'palette exposes inline on/off switch state');
    assert.match(cmd.keywords, /fast-forward|快进/, 'SETTINGS_INDEX keywords attach to the row');
  } finally {
    if (host) await closePage(host);
    dom.restore();
  }
});

test('B36: failed optimistic write to unconfirmed host setting rolls back cleanly without persisting rejected value to localStorage', async () => {
  const dom = installSelectors();
  let host;
  try {
    host = await openPage('browser');

    // Case 1: unconfirmed switch write fails on an unvisited host (GET held, PUT 500).
    // Verify localStorage is NEVER poisoned while in flight or after rejection, and rolls back to pre-write fallback.
    const holdContinue = holdNextRead('continue', 'other');
    await switchHost(host, 'other');
    assert.equal(app.settings.continuePlan, false, 'pre-write cached fallback on switch to unvisited host');
    assert.equal(saved().continuePlan, false);

    sw(host, 'continuePlan');
    assert.equal(writes.length, 1);
    assert.deepEqual(writes[0].body, { plan: true });
    assert.equal(app.settings.continuePlan, true, 'optimistic UI shows true while in flight');
    assert.equal(saved().continuePlan, false, 'unconfirmed optimistic write must NOT persist to localStorage while pending');

    await finish(0, 500);
    assert.equal(app.settings.continuePlan, false, 'failed unconfirmed switch write rolls back app.settings to fallback');
    assert.equal(saved().continuePlan, false, 'localStorage retains pre-write fallback after failure');
    assert.ok(hostState('other').errors.continuePlan, 'unread error is recorded on failure');
    const swEl = control(host, 'continuePlan');
    assert.equal(swEl.getAttribute('aria-checked'), 'mixed');
    assert.equal(swEl.dataset.cached, 'off', 'cached indicator shows pre-write fallback, not rejected value');
    holdContinue.release(500);
    await settle();

    // Case 2: two overlapping unconfirmed numeric writes (3 -> 7 -> 9) both fail on a fresh unvisited host -> rolls back to original fallback 3.
    await switchHost(host, 'self');
    const freshHost = 'unconfirmed-numeric';
    disk[freshHost] = { ...disk.other };
    setHostDirectory([...hostDirectory().list(), { id: freshHost, name: 'C', kind: 'remote', state: 'online' }]);
    const holdBrowser = holdNextRead('browser', freshHost);
    const holdCheckpoint = holdNextRead('checkpoint', freshHost);
    await switchHost(host, freshHost, false);
    settings.openSettings('browser');
    await settle();
    assert.equal(app.settings.browserAgentTabLimit, 3);
    assert.equal(saved().browserAgentTabLimit, 3);

    const baseWrites = writes.length;
    number(host, 'browserAgentTabLimit', 7);
    assert.equal(app.settings.browserAgentTabLimit, 7);
    assert.equal(saved().browserAgentTabLimit, 3, 'first unconfirmed numeric write not saved to localStorage');

    number(host, 'browserAgentTabLimit', 9);
    assert.equal(app.settings.browserAgentTabLimit, 9);
    assert.equal(saved().browserAgentTabLimit, 3, 'second unconfirmed numeric write not saved to localStorage');

    await finish(baseWrites, 500);
    assert.equal(app.settings.browserAgentTabLimit, 9, 'first failure leaves newer pending intent intact');
    assert.equal(saved().browserAgentTabLimit, 3, 'still unconfirmed and pending -> not persisted');

    await finish(baseWrites + 1, 500);
    assert.equal(app.settings.browserAgentTabLimit, 3, 'all failures roll back to original pre-write fallback 3 (not 7)');
    assert.equal(saved().browserAgentTabLimit, 3, 'localStorage remains at fallback 3');
    assert.equal(control(host, 'browserAgentTabLimit').getAttribute('value'), '3');
    assert.ok(hostState(freshHost).errors.browserAgentTabLimit, 'unread error stays set');

    // Case 3: while unread error is set, explicitly submitting the fallback value (3) DOES send a PUT,
    // while invalid NaN input does NOT send a PUT.
    const beforeNaN = writes.length;
    const tabInput = control(host, 'browserAgentTabLimit');
    tabInput.value = '';
    tabInput.valueAsNumber = Number.NaN;
    emit(tabInput, 'change');
    assert.equal(writes.length, beforeNaN, 'NaN numeric input does not trigger a PUT while unread');

    number(host, 'browserAgentTabLimit', 3);
    assert.equal(writes.length, beforeNaN + 1, 'explicit finite resubmit matching cached fallback dispatches PUT while unread');
    assert.deepEqual(writes[beforeNaN].body, { agentTabLimit: 3 });
    await finish(beforeNaN, 200);
    assert.equal(app.settings.browserAgentTabLimit, 3);
    assert.equal(saved().browserAgentTabLimit, 3);
    assert.equal(hostState(freshHost).errors.browserAgentTabLimit, undefined, 'successful PUT confirms field and clears unread error');

    // Case 4: checkpointKeep unconfirmed write failure + unread resubmit of fallback value.
    settings.openSettings('automation');
    await settle();
    const ckStart = writes.length;
    number(host, 'checkpointKeep', 55);
    assert.equal(app.settings.checkpointKeep, 55);
    assert.equal(saved().checkpointKeep, 30, 'unconfirmed checkpointKeep write not saved to localStorage');
    await finish(ckStart, 500);
    assert.equal(app.settings.checkpointKeep, 30, 'failed unconfirmed checkpointKeep rolls back to fallback 30');
    assert.equal(saved().checkpointKeep, 30);
    assert.ok(hostState(freshHost).errors.checkpointKeep);
    number(host, 'checkpointKeep', 30);
    assert.equal(writes.length, ckStart + 2, 'unread checkpointKeep allows explicit resubmit of fallback value 30');
    assert.deepEqual(writes[ckStart + 1].body, { keep: 30 });
    await finish(ckStart + 1, 200);
    assert.equal(hostState(freshHost).errors.checkpointKeep, undefined);

    holdBrowser.release(500);
    holdCheckpoint.release(500);
    await settle();
  } finally {
    if (host) await closePage(host);
    dom.restore();
  }
});

test('r42: autoManageCLI host-owned setting defaults to true, renders in Agent settings, syncs via /api/agents/auto-manage/settings, and rolls back on PUT failure', async () => {
  const dom = installSelectors();
  assert.equal(DEFAULT_SETTINGS.autoManageCLI, true, 'DEFAULT_SETTINGS.autoManageCLI defaults to true');
  const src = sourceOf('autoManageCLI');
  assert.ok(src && src.fields.autoManageCLI === 'enabled', 'host-settings registers autoManageCLI -> enabled');

  const origFetch = globalThis.fetch;
  let host;
  try {
    host = await openPage('agent');
    let serverEnabled = true;
    let failNextPut = false;
    const calls = [];
    const fixtureFetch = globalThis.fetch;
    globalThis.fetch = async (url, init = {}) => {
      const p = new URL(url, 'http://fixture.invalid').pathname;
      if (p === '/api/agents/auto-manage/settings') {
        calls.push({ method: init.method || 'GET', body: init.body ? JSON.parse(init.body) : null });
        if (init.method === 'PUT') {
          if (failNextPut) {
            failNextPut = false;
            return { ok: false, status: 500, headers: new Map(), text: async () => JSON.stringify({ error: 'save refused' }), json: async () => ({ error: 'save refused' }) };
          }
          const body = JSON.parse(init.body);
          serverEnabled = body.enabled;
        }
        const data = { enabled: serverEnabled, defaults: { enabled: true } };
        return { ok: true, status: 200, headers: new Map(), text: async () => JSON.stringify(data), json: async () => data };
      }
      return fixtureFetch(url, init);
    };

    // Reopen agent category so syncHost reads our mocked auto-manage endpoint.
    settings.closeSettings({ focus: false });
    settings.openSettings('agent');
    await settle();

    const toggleEl = control(host, 'autoManageCLI');
    const row = toggleEl.closest('.set-row');
    assert.ok(row, 'autoManageCLI switch is inside .set-row');
    assert.ok(row.querySelector('.lbl .set-scope'), 'autoManageCLI row shows scope note inside .lbl');
    assert.equal(app.settings.autoManageCLI, true);
    assert.equal(toggleEl.getAttribute('aria-checked'), 'true');

    // Command palette lists autoManageCLI as a live switch.
    const cmd = settings.settingCommands().find((c) => c.title.includes('终端手敲 Claude / Codex 时自动托管'));
    assert.ok(cmd, 'palette lists autoManageCLI');
    assert.match(cmd.title, /· 开$/);

    // Toggle off -> PUT { enabled: false }.
    sw(host, 'autoManageCLI');
    await settle();
    assert.equal(serverEnabled, false);
    assert.equal(app.settings.autoManageCLI, false);
    assert.equal(saved().autoManageCLI, false);
    assert.equal(control(host, 'autoManageCLI').getAttribute('aria-checked'), 'false');
    assert.ok(calls.some((c) => c.method === 'PUT' && c.body?.enabled === false));

    // Toggle back on with server refusal -> rolls back to confirmed false.
    failNextPut = true;
    sw(host, 'autoManageCLI');
    await settle();
    assert.equal(app.settings.autoManageCLI, false, 'confirmed false rolls back when PUT fails');
    assert.equal(saved().autoManageCLI, false);
    assert.equal(control(host, 'autoManageCLI').getAttribute('aria-checked'), 'false');
  } finally {
    globalThis.fetch = origFetch;
    if (host) await closePage(host);
    dom.restore();
  }
});
