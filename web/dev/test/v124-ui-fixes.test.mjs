import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const read = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [tag, ...classes] = spec.split('.');
    const el = document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const child of arg) if (child) el.append(child); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'style') Object.assign(el.style, v);
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

function makeBus() {
  const listeners = new Map();
  return {
    on(name, fn) {
      let set = listeners.get(name);
      if (!set) listeners.set(name, set = new Set());
      set.add(fn);
      return () => set.delete(fn);
    },
    emit(name, ...args) {
      for (const fn of [...(listeners.get(name) || [])]) fn(...args);
    },
  };
}

test('ui.js toast keeps both action and open callbacks distinct when both are supplied', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const region = h('div.toasts');
  dom.document.body.append(region);
  const context = vm.createContext({
    document: dom.document,
    window: { addEventListener: noop, removeEventListener: noop, innerWidth: 1024, innerHeight: 768 },
    Element: dom.Element,
    Node: dom.Node,
    Set, Map, WeakMap, Promise, Date, Math, Object, Array, Number, String, Boolean, JSON,
    setTimeout: () => 1, clearTimeout: noop, queueMicrotask, requestAnimationFrame: (fn) => fn(),
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, icon: () => h('svg'), $$: () => [], bus: makeBus(), modKey: 'Ctrl+', asset: (x) => x },
    './api.js': { api: {}, apiFor: () => ({}), failureDetails: () => [] },
    './host-client.js': { activeHostID: () => 'self' },
    './time-text.js': { whenText: () => '' },
    './toast-log.js': await import('../../js/toast-log.js'),
    './ime.js': { createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: () => noop },
    './focus.js': { focusableElements: () => [], captureFocusTarget: () => null, restoreFocus: noop },
    './error-detail.js': { errorView: () => h('div'), showError: noop },
    './error-model.js': { copyText: noop },
    './disk-banner-model.js': { isDiskCode: () => false },
    './draft.js': { trackFields: noop, drafted: () => null, keepDraft: noop, dropDraft: noop },
    './bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    './commands.js': { shortcutOf: () => '' },
  };
  const mod = new SourceTextModule(read('ui.js'), { context, identifier: 'ui.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  let handed = 0;
  let opened = 0;
  mod.namespace.toast('审阅完成', '', {
    action: { label: '交给 coder', run: () => { handed++; } },
    open: () => { opened++; },
  });
  const toastEl = region.querySelector('.toast');
  assert.ok(toastEl, 'toast rendered');
  // Clicking the toast body invokes open(), NOT action.run()
  dom.dispatch(toastEl, 'click');
  assert.equal(opened, 1, 'clicking toast body must run open callback');
  assert.equal(handed, 0, 'clicking toast body must not invoke action callback');

  // Render a second toast and click its action button: runs action.run(), NOT open()
  mod.namespace.toast('审阅完成 2', '', {
    action: { label: '交给 coder', run: () => { handed++; } },
    open: () => { opened++; },
  });
  const toasts = region.querySelectorAll('.toast');
  const second = toasts[toasts.length - 1];
  const actBtn = second.querySelector('.toast-action');
  assert.ok(actBtn, 'action button rendered');
  dom.dispatch(actBtn, 'click');
  assert.equal(handed, 1, 'clicking action button runs action callback');
  assert.equal(opened, 1, 'clicking action button does not run open callback');
});

test('tool-drift isolates cached tool drift per host and binds restartBetweenTurns to that host', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  let currentHost = 'host-a';
  const calls = [];
  const driftByHost = {
    'host-a': { agents: [{ run: 'r-a', title: 'Alpha', engine: 'claude', terminal: 't-1', state: 'idle', tools: [{ name: 'browser', registered: false }] }] },
    'host-b': { agents: [] },
  };
  const context = vm.createContext({
    document: dom.document,
    window: { addEventListener: noop, removeEventListener: noop },
    Set, Map, WeakMap, Promise, Object, Array, String, Boolean, Number,
    setTimeout: () => 1, clearTimeout: noop, queueMicrotask,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, bus },
    './api.js': {
      apiFor: (id) => ({
        toolDrift: async () => {
          calls.push(['toolDrift', id]);
          return driftByHost[id] || { items: [] };
        },
      }),
    },
    './host-client.js': { activeHostID: () => currentHost },
    './state.js': { hostFocused: (id) => id === currentHost },
    './ui.js': { toast: noop },
    './interrupt.js': { cardOf: () => ({ run: 'r-a', title: 'Alpha', engine: 'claude', terminal: 't-1', state: 'idle' }), titleOf: (c) => c?.title || 'Agent' },
    './restart.js': { restartBetweenTurns: async (card) => { calls.push(['restart', card.hostID, card.run]); return { res: {} }; } },
    './tool-drift-model.js': await import('../../js/tool-drift-model.js'),
  };
  const mod = new SourceTextModule(read('tool-drift.js'), { context, identifier: 'tool-drift.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const rowA = mod.namespace.toolDriftRow('browser', { fetch: true, hostID: 'host-a' });
  dom.document.body.append(rowA);
  await new Promise((r) => queueMicrotask(r));
  await new Promise((r) => queueMicrotask(r));
  assert.equal(rowA.hidden, false, 'host-a shows tool drift');
  dom.dispatch(rowA.querySelector('.drift-toggle'), 'click');
  dom.dispatch(rowA.querySelector('.drift-restart'), 'click');
  await new Promise((r) => queueMicrotask(r));
  assert.deepEqual(calls.find((c) => c[0] === 'restart'), ['restart', 'host-a', 'r-a']);

  currentHost = 'host-b';
  bus.emit('host');
  const rowB = mod.namespace.toolDriftRow('browser', { fetch: false, hostID: 'host-b' });
  dom.document.body.append(rowB);
  assert.equal(rowB.hidden, true, 'host-b does not inherit host-a cached tool drift');
});

test('agentbudget openBudgetPanel registers in dialog stack, saves via target host apiFor, and closes on host switch', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const overlays = h('div', { id: 'overlays' });
  dom.document.body.append(overlays);
  const bus = makeBus();
  const dialogStack = [];
  const apiCalls = [];
  const context = vm.createContext({
    document: dom.document,
    window: { addEventListener: noop, removeEventListener: noop, innerWidth: 1200, innerHeight: 800 },
    innerWidth: 1200, innerHeight: 800,
    Element: dom.Element, Node: dom.Node,
    Set, Map, WeakMap, Promise, Object, Array, String, Boolean, Number, Math, JSON,
    queueMicrotask,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, icon: () => h('svg'), bus, cliLabel: () => 'Claude', store: { get: () => ({}), set: noop } },
    './ui.js': {
      toast: noop,
      menuOpen: () => false,
      registerDialog: (entry) => {
        dialogStack.push(entry);
        return {
          isTop: () => dialogStack[dialogStack.length - 1] === entry,
          remove: () => { const i = dialogStack.indexOf(entry); if (i >= 0) dialogStack.splice(i, 1); },
        };
      },
    },
    './api.js': {
      apiFor: (hostID) => ({
        setAgentBudget: async (run, budget) => { apiCalls.push([hostID, run, budget]); },
      }),
    },
    './host-client.js': { activeHostID: () => 'host-local' },
    './ime.js': { createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: () => noop },
    './state.js': { app: { wsId: 'ws-1', agents: new Map(), agentsByWs: new Map() } },
    './agentbudget-model.js': await import('../../js/agentbudget-model.js'),
  };
  const mod = new SourceTextModule(read('agentbudget.js'), { context, identifier: 'agentbudget.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const pop = mod.namespace.openBudgetPanel({ run: 'run-remote', hostID: 'host-remote', ws: 'ws-remote', initial: { minutes: 15 } });
  assert.equal(dialogStack.length, 1, 'registered in dialog stack');
  assert.ok(pop.isConnected, 'popover mounted');

  const saveBtn = [...pop.querySelectorAll('button')].find((b) => b.textContent === '保存');
  dom.dispatch(saveBtn, 'click');
  await new Promise((r) => queueMicrotask(r));
  await new Promise((r) => queueMicrotask(r));
  assert.equal(apiCalls.length, 1);
  assert.equal(apiCalls[0][0], 'host-remote', 'saved against floating pane target host, not activeHostID');
  assert.equal(apiCalls[0][1], 'run-remote');
  assert.equal(dialogStack.length, 0, 'unregistered from dialog stack on close');

  const pop2 = mod.namespace.openBudgetPanel({ run: 'run-remote', hostID: 'host-remote' });
  assert.ok(pop2.isConnected);
  bus.emit('host');
  assert.equal(pop2.isConnected, false, 'closes when switching host');
});

test('quote-to placeQuote routes cross-host chat chip directly and switches workspace for cross-host raw terminal', async () => {
  const dom = createDOM();
  const bus = makeBus();
  const events = [];
  bus.on('open-in-workspace', (p) => events.push(p));
  const panes = new Map();
  const grants = [];
  const context = vm.createContext({
    document: dom.document,
    Set, Map, Promise, Object, Array, String, Boolean,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { bus },
    './host-client.js': { activeHostID: () => 'host-a' },
    './state.js': { app: { hostId: 'host-a', wsId: 'ws-a', ui: { ctx: 'root:/a' }, agents: new Map() } },
    './ui.js': { contextMenu: noop, toast: noop },
    './agent-name.js': { displayName: (r) => r },
    './terminals.js': {
      contextTerminals: () => [],
      allPanes: () => [],
      paneOf: (id, hostID) => panes.get(`${hostID}:${id}`) || null,
    },
    './code-context.js': { addQuote: () => true },
    './browser-page-grant.js': { grantPageTo: (p, tab, ws, host) => grants.push([p.id, host]) },
    './manual-agents.js': { targetKey: () => '' },
    './quote-model.js': { quoteTargetOrder: (x) => x, workspaceTerminals: (x) => x },
  };
  const mod = new SourceTextModule(read('quote-to.js'), { context, identifier: 'quote-to.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const chips = [];
  panes.set('host-b:t-chat', {
    id: 't-chat', hostID: 'host-b', ws: 'ws-b', agent: { run: 'r-b' },
    label: () => 'Remote Claude',
    chat: { active: true, addQuoteChip: (q) => { chips.push(q); return true; } },
  });
  const okChat = await mod.namespace.placeQuote('t-chat', { text: 'hello', tab: 'tab1', ws: 'ws-b' }, 'host-b');
  assert.equal(okChat, true);
  assert.equal(chips.length, 1);
  assert.deepEqual(grants, [['t-chat', 'host-b']]);

  panes.set('host-b:t-pty', {
    id: 't-pty', hostID: 'host-b', ws: 'ws-b', ctx: 'root:/b', agent: { run: 'r-b2' },
    label: () => 'Remote PTY',
    chat: { active: false },
  });
  const okPty = await mod.namespace.placeQuote('t-pty', { text: 'world' }, 'host-b');
  assert.equal(okPty, true);
  assert.equal(events.length, 1);
  assert.equal(events[0].hostID, 'host-b');
  assert.equal(events[0].ws, 'ws-b');
});

test('compact-recall observeAgents paints cross-host floating pane via paneOf on agents-host', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  const paneChips = [];
  const floatingMap = new Map();
  const cardB = { run: 'run-b', terminal: 't-float-b', usage: { compactions: 1 } };
  const byHostWs = new Map([['host-b', new Map([['ws-b', [cardB]]])]]);
  const context = vm.createContext({
    document: dom.document,
    window: { localStorage: null },
    Set, Map, WeakMap, Promise, Object, Array, String, Boolean, Number, encodeURIComponent,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, icon: () => h('svg'), bus },
    './state.js': {
      app: {
        wsId: 'ws-a', settings: {},
        agents: new Map(),
        agentsByWs: { bound: (id) => byHostWs.get(id) || new Map() },
      },
      hostIdentity: () => 'host-a',
    },
    './api.js': { apiFor: () => ({}) },
    './host-client.js': { activeHostID: () => 'host-a' },
    './ui.js': { modal: async () => null, toast: noop, toastError: noop },
    './terminals.js': {
      paneChips, addPaneMenuItem: noop,
      allPanes: () => [],
      paneOf: (id, hostID) => floatingMap.get(`${hostID}:${id}`) || null,
    },
    './quote-model.js': { requirementsQuote: () => ({ quote: '' }) },
    './quote-to.js': { placeQuote: noop },
    './agentrail-model.js': { normalizeUserTurns: () => [] },
    './compact-recall-model.js': await import('../../js/compact-recall-model.js'),
  };
  const mod = new SourceTextModule(read('compact-recall.js'), { context, identifier: 'compact-recall.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const fp = { id: 't-float-b', hostID: 'host-b', ws: 'ws-b', agent: { run: 'run-b' }, onHeadUpdate: noop };
  floatingMap.set('host-b:t-float-b', fp);
  const chip = paneChips[0](fp);
  assert.equal(chip.hidden, true);
  bus.emit('agents-host', { hostID: 'host-b' }); // baseline = 1
  assert.equal(chip.hidden, true);
  cardB.usage.compactions = 2;
  bus.emit('agents-host', { hostID: 'host-b' }); // grew 1 -> 2
  assert.equal(chip.hidden, false, 'cross-host floating pane recall chip becomes visible on agents-host');
});

test('interrupt currentCard stamps fp.hostID when falling back to raw fp.card() on cross-host floating pane', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  const context = vm.createContext({
    document: dom.document,
    Set, Map, Promise, Object, Array, String, Boolean, Number,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, icon: () => h('svg'), bus, cliLogo: () => h('svg'), cliLabel: () => 'Claude' },
    './time-text.js': { whenText: () => '' },
    './api.js': { apiFor: () => ({ interruptAgent: async () => {} }) },
    './host-client.js': { activeHostID: () => 'host-a', normHostID: (x) => x || 'self', sameHostID: (a, b) => (a || 'self') === (b || 'self') },
    './state.js': {
      app: { agents: new Map(), agentsByWs: { bound: () => new Map() } },
      focusRef: () => ({ hostID: 'host-a', wsID: 'ws-a' }),
      stillFocused: () => true,
      hostFocused: () => true,
    },
    './hosts.js': { catalogOf: () => [] },
    './ui.js': { modal: async () => null, toast: noop },
    './terminals.js': {
      focusedPane: () => ({
        id: 't-float-b', hostID: 'host-b', agent: { run: 'r-b', engine: 'claude', state: 'working' },
        card: () => ({ run: 'r-b', engine: 'claude', state: 'working' }),
      }),
      allPanes: () => [], visiblePane: () => false,
    },
    './commands.js': { register: noop },
    './interrupt-model.js': await import('../../js/interrupt-model.js'),
  };
  const mod = new SourceTextModule(read('interrupt.js'), { context, identifier: 'interrupt.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const card = mod.namespace.currentCard();
  assert.equal(card?.hostID, 'host-b', 'currentCard stamps floating pane hostID onto fallback card');
});

