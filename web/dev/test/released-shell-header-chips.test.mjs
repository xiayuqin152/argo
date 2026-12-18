// UX-14: Managed header chips and fork button hide and become inert when an
// Agent exits to its fallback shell, including on cross-workspace floating panes.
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
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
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
    emit(name, payload) {
      for (const fn of [...(listeners.get(name) || [])]) fn(payload);
    },
  };
}

async function loadChipModules() {
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    firstChild: { get() { return this.childNodes[0] || null; } },
    lastChild: { get() { return this.childNodes[this.childNodes.length - 1] || null; } },
    parentElement: { get() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; } },
  });
  const h = makeH(dom.document);
  const bus = makeBus();
  const paneChips = [];
  const paneActions = [];
  const panesList = [];
  const calls = [];
  let storeReads = 0;

  const storeData = new Map();
  const store = {
    get(k, fallback) { storeReads++; return storeData.has(k) ? storeData.get(k) : fallback; },
    set(k, v) { storeData.set(k, v); },
  };
  const app = {
    wsId: 'ws-1',
    ws: { id: 'ws-1', roots: [] },
    ui: { ctx: 'root:/repo' },
    agents: new Map(),
    agentsByWs: new Map(),
    terms: new Map(),
    profiles: [],
    settings: {},
  };
  const context = vm.createContext({
    document: dom.document,
    window: { localStorage: null },
    Element: dom.Element,
    Node: dom.Node,
    Set, Map, WeakMap, Promise, Date, Math, Object, Array, Number, String, Boolean, JSON,
    encodeURIComponent, setTimeout, clearTimeout,
  });

  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });

  const stubMap = {
    './util.js': { h, icon: (name) => h('svg', { 'data-icon': name }), bus, store, cliLogo: () => h('svg'), cliLabel: (s) => s || 'CLI', isMac: true, modKey: '⌘', asset: (x) => x, ensureStylesheet: noop, debounce: (fn) => fn, stamp: (n) => n },
    './terminals.js': {
      paneChips, paneActions, addPaneMenuItem: () => {},
      allPanes: () => panesList,
      paneOf: (id) => panesList.find((p) => p.id === id) || null,
      contextTerminals: () => [],
      focusedPane: () => null, focusTerminal: noop,
      statusText: () => '',
      adoptTerminal: noop,
      endTerminal: async () => true,
    },
    './profiles-cache.js': { refreshProfiles: async () => [], editProfile: async () => [] },
    './state.js': { app, loadProfiles: async () => [], focusRef: () => ({ hostID: 'h1', wsID: 'ws-1' }), stillFocused: () => true, hostIdentity: () => 'h1' },
    './host-client.js': { activeHostID: () => 'h1', HostScopedSet: class { bound() { return new Set(); } } },
    './host-storage.js': { storageSlot: (k) => k, activeSlot: (k) => k },
    './navigation.js': { beginNavigation: () => () => true },
    './api.js': {
      api: {
        trustNotice: async (run) => { calls.push(['trustNotice', run]); return { path: '/repo', cwd: '/repo', items: [] }; },
        trustNoticeSeen: async () => {},
        agent: async (run) => { calls.push(['agent', run]); return { userTurns: [] }; },
        ledger: async () => null,
      },
      apiFor: () => ({
        trustNotice: async (run) => { calls.push(['trustNotice', run]); return { path: '/repo', cwd: '/repo', items: [] }; },
        trustNoticeSeen: async () => {},
        agent: async (run) => { calls.push(['agent', run]); return { userTurns: [] }; },
        ledger: async () => null,
      }),
    },
    './ui.js': { modal: async () => null, toast: (m) => calls.push(['toast', m]), toastError: (m) => calls.push(['toastError', m]), confirmDialog: async () => false },
    './error-detail.js': { showError: noop },
    './ime.js': { createImeGuard: () => ({ ownsKeyDown: () => false, reset: noop }), bindImeGuard: () => noop },
    './commands.js': { register: noop, run: noop, get: noop, commandSource: noop },
    './agents.js': { openDrawer: noop, drawerExtras: [], drawerSections: [], drawerRelated: [], endedExtras: [], effectiveCwd: () => '/repo', contextOfRun: () => 'root:/repo' },
    './agentbudget-model.js': {
      budgetOf: (card) => card?.budget || null,
      budgetChip: (b) => (b ? { text: b.text, warn: !!b.warn } : null),
      chipTitle: (b) => b?.title || '预算',
    },
    './agentbudget.js': { openBudgetPanel: (arg) => calls.push(['openBudgetPanel', arg.run]) },
    './trust-notice-model.js': {
      trustNoticeText: (n) => (n ? { chip: '信任', full: '目录信任提示详情' } : null),
      groupByFile: () => [], effectText: () => '', ITEM_KIND: {},
    },
    './checkout-notice-model.js': {
      noticeText: (n) => ({ short: n.short, title: n.title, action: n.action || 'dismiss' }),
      currentNotice: (checkout, seen) => (checkout && !seen.has(checkout.id) ? checkout : null),
      rememberSeen: (list, id) => [...list, id],
    },
    './usage.js': {
      formatTokens: String,
      patrolOf: (card) => card?.patrol || null,
      patrolText: (p) => `巡视中 · ${p.n}`,
      PATROL_STOP_TEXT: '停止巡视',
    },
    './delivery.js': { deliver: async (arg) => { calls.push(['deliver', arg.run]); return { ok: true, delivered: true, name: 'A' }; }, draftInsert: noop },
    './quote-model.js': { requirementsQuote: () => ({ quote: '' }) },
    './quote-to.js': { placeQuote: noop },
    './agentrail-model.js': { normalizeUserTurns: (x) => x || [] },
    './compact-recall-model.js': {
      compactionsGrown: (seen, cards) => {
        const out = [];
        for (const c of cards) {
          const n = c.usage?.compactions || 0;
          if (n > (seen.get(c.run) || 0)) { seen.set(c.run, n); out.push({ run: c.run, n }); }
        }
        return out;
      },
      recallItems: () => [], chosenTexts: () => [], loadPins: () => new Map(), setPin: noop,
      recallHint: (n) => `刚压缩过（第 ${n} 次）`,
    },
    './fork-model.js': { groupProfiles: () => [], defaultTarget: () => '', otherTarget: () => '', contextChoices: () => [], slimWorthy: () => false, previewQuery: () => ({}), previewSummary: () => '', handOffOffered: () => false, modeLabel: () => '', forkBody: () => ({}), pushRecent: () => [], forkLabel: () => '', forksOf: () => [], pushAsked: () => [], retryBody: () => ({}), PLACEMENTS: [], CONTEXT_NOTE: '', HANDOFF_CONTEXTS: [] },
    './websearch-model.js': { webSearchHint: () => '' },
    './repo-hint.js': { noRepoToast: noop },
    './caps.js': { hasCap: () => true, CAP: { editor: 'editor' } },
    './sidebar.js': { extendSidebar: noop },
    './manual-agents.js': { deliverableAgents: () => [], targetKey: () => '' },
    './agentstate.js': { sinceOf: () => '' },
    './contexts.js': { contextRoots: () => [], contextLabel: () => ({ name: '' }), contextOf: () => '', contextExists: () => true, parseKey: () => null, editorRoots: () => [] },
    './review-format.js': { agentRepoLabel: () => '', followAnswer: () => null, cleanNote: s => s },
    './link.js': { newAttemptID: () => 'request' },
    './review-send.js': { dispatchNotes: noop },
  };

  const modules = new Map();
  const linker = async (specifier) => {
    if (!modules.has(specifier)) {
      const stub = stubMap[specifier];
      assert.ok(stub, `unexpected import ${specifier}`);
      modules.set(specifier, synth(specifier, stub));
    }
    return modules.get(specifier);
  };

  for (const file of ['fork.js', 'budget-chip.js', 'trust-notice.js', 'checkout-notice.js', 'patrol.js', 'compact-recall.js', 'review.js']) {
    const mod = new SourceTextModule(read(file), { context, identifier: file });
    await mod.link(linker);
    await mod.evaluate();
  }

  return { dom, bus, app, paneChips, paneActions, panesList, calls, getStoreReads: () => storeReads };
}

function makePane({ id, ws = 'ws-1', run = 'run-1', alive = true, cardData = null }) {
  const updaters = [];
  let headHadAgent = true;
  const pane = {
    id, ws,
    info: { alive, agent: run ? { run, engine: 'claude' } : null },
    get agent() { return this.info.agent; },
    card() { return this.agent ? cardData : null; },
    onHeadUpdate(fn) { if (typeof fn === 'function') updaters.push(fn); },
    syncHead() {
      const on = !!this.agent;
      if (on !== headHadAgent) {
        headHadAgent = on;
        for (const fn of updaters) fn(this);
      }
    },
    updaters,
  };
  return pane;
}

test('UX-14: all 7 managed header controls hide on fallback shell release (including floating panes) and stale clicks do not crash or act', async () => {
  const f = await loadChipModules();
  const card = {
    run: 'run-1',
    budget: { text: '¥12', title: '预算 12 元', warn: true },
    trustNotice: { path: '/repo', items: [] },
    checkout: { id: 'note-1', short: '新提交', title: '共享检出新提交', kind: 'commit' },
    patrol: { n: 2 },
    usage: { compactions: 1 },
  };
  f.app.agents.set('run-1', card);
  f.app.agentsByWs.set('ws-1', [card]);

  // One docked pane in allPanes() and one cross-workspace floating pane NOT in allPanes().
  const docked = makePane({ id: 't-docked', ws: 'ws-1', run: 'run-1', cardData: card });
  const floating = makePane({ id: 't-float', ws: 'ws-other', run: 'run-1', cardData: card });
  f.panesList.push(docked);

  const buildControls = (pane) => ({
    chips: f.paneChips.map((fn) => fn(pane)).filter(Boolean),
    actions: f.paneActions.map((fn) => fn(pane)).filter(Boolean),
  });
  const dCtrl = buildControls(docked);
  const fCtrl = buildControls(floating);

  // Trigger compaction + review-replied + agents update so every single control becomes visible.
  f.bus.emit('agents', { wsID: 'ws-1' });
  f.bus.emit('review-replied', { run: 'run-1', path: '/repo/a.js', line: 3 });
  // Floating pane gets its own update too for compact-recall / review-replied initial state:
  for (const el of dCtrl.chips) assert.equal(el.hidden, false, `docked chip ${el.className} should start visible`);
  for (const el of dCtrl.actions) assert.equal(el.hidden, false, `docked action ${el.className} should start visible`);
  assert.equal(dCtrl.chips.length, 6, '6 managed paneChips modules registered');
  assert.equal(dCtrl.actions.length, 1, 'fork paneAction registered');

  // Release BOTH panes to fallback shell (alive: true, agent: null).
  docked.info.agent = null;
  floating.info.agent = null;
  const readsBefore = f.getStoreReads();
  docked.syncHead();
  floating.syncHead();
  assert.equal(f.getStoreReads(), readsBefore, 'checkout-notice must short-circuit before localStorage when !pane.agent');

  for (const [label, ctrl] of [['docked', dCtrl], ['floating', fCtrl]]) {
    for (const el of [...ctrl.chips, ...ctrl.actions]) {
      assert.equal(el.hidden, true, `${label} ${el.className} must hide on fallback shell release`);
      const buttons = el.tagName === 'BUTTON' ? [el] : el.querySelectorAll('button');
      for (const btn of buttons) {
        const name = btn.getAttribute('aria-label') || btn.getAttribute('title') || btn.textContent;
        assert.ok(name && name.trim().length > 0, `hidden ${label} button ${btn.className} keeps accessible label`);
        // Clicking any stale button must not throw TypeError or trigger actions.
        assert.doesNotThrow(() => f.dom.dispatch(btn, 'click'));
      }
    }
  }
  await Promise.resolve();
  assert.deepEqual(f.calls, [], 'stale clicks on released shell header buttons must perform no action');

  // Defense in depth: terminals-changed also hides controls on docked panes.
  dCtrl.actions[0].hidden = false;
  f.bus.emit('terminals-changed');
  assert.equal(dCtrl.actions[0].hidden, true);
});

test('UX-14: dead managed Agent (alive=false, agent!=null) keeps its fork/budget/review controls visible', async () => {
  const f = await loadChipModules();
  const card = {
    run: 'run-dead',
    budget: { text: '¥5', title: '预算 5 元', warn: false },
  };
  f.app.agents.set('run-dead', card);
  f.app.agentsByWs.set('ws-1', [card]);
  const deadManaged = makePane({ id: 't-dead', ws: 'ws-1', run: 'run-dead', alive: false, cardData: card });
  f.panesList.push(deadManaged);
  const chips = f.paneChips.map((fn) => fn(deadManaged)).filter(Boolean);
  const actions = f.paneActions.map((fn) => fn(deadManaged)).filter(Boolean);
  f.bus.emit('agents', { wsID: 'ws-1' });
  f.bus.emit('review-replied', { run: 'run-dead', path: '/repo/b.js', line: 1 });
  assert.equal(actions[0].hidden, false, 'dead managed Agent keeps fork button');
  const budget = chips.find((c) => c.classList.contains('pane-budget'));
  const replied = chips.find((c) => c.classList.contains('rv-replied'));
  assert.equal(budget.hidden, false, 'dead managed Agent keeps budget chip');
  assert.equal(replied.hidden, false, 'dead managed Agent keeps review-replied chip');
});

test('UX-14: TerminalPane.onHeadUpdate fires only on !!this.agent transition and dispose clears _headUpdaters', () => {
  const source = read('terminals.js');
  const start = source.indexOf('class TerminalPane {');
  const end = source.indexOf("registerPaneType('terminal'", start);
  assert.ok(start >= 0 && end > start);
  const noopFn = () => {};
  const sandbox = {
    hasRunTasks: () => false, permissionMark: () => null, usageHead: () => ({ known: false }), usageMetrics: () => ({ model: '' }),
    cacheChip: () => null, hasCap: () => false, CAP: { editor: 'editor' },
    interruptChip: noopFn, setText: noopFn, usagePop: null, usagePane: null,
    switchTimings: { forget: noopFn }, bus: { emit: noopFn }, cancelAnimationFrame: noopFn,
    fontGesture: null, resizeGate: { dragEnded: noopFn }, floating: null,
    clearTimeout: noopFn, checkPanes: new Set(), leaveImage: noopFn, leavePath: noopFn,
    closeTerminalSearch: noopFn, closeTermHints: noopFn,
    panes: { bound: () => new Map() }, pool: { delete: noopFn }, poolKey: String,
    forgetTerm: noopFn, termBatch: { drop: noopFn },
  };
  const Pane = vm.runInNewContext(source.slice(start, end) + '\nTerminalPane', sandbox);
  const p = Object.create(Pane.prototype);
  const elStub = () => ({ hidden: false, title: '', textContent: '', dataset: {}, classList: { toggle: noopFn }, setAttribute: noopFn });
  Object.assign(p, {
    id: 'p1', hostID: 'h1', key: 'terminal:p1', info: { alive: true, agent: { run: 'r1' } },
    _headUpdaters: [], _headHadAgent: true,
    permEl: elStub(), modelEl: elStub(), usageEl: elStub(), cacheEl: elStub(),
    changeBtn: elStub(), moreBtn: elStub(), membersBtn: elStub(), stopChip: elStub(),
    card: () => null, usageOf: () => null, renderCheck: noopFn,
    cancelGeometryInput: noopFn, inputHold: { drop: noopFn }, endPointerDrag: noopFn,
    cancelCwdObservation: noopFn, dropWebgl: noopFn, el: { remove: noopFn },
  });
  let fired = 0;
  p.onHeadUpdate(() => { fired++; });
  // Same agent state -> zero calls.
  p.updateAgentInfo();
  p.updateAgentInfo();
  assert.equal(fired, 0, 'no transition must not fire _headUpdaters');
  // Transition agent -> fallback shell -> fires once.
  p.info.agent = null;
  p.updateAgentInfo();
  assert.equal(fired, 1);
  // Steady fallback shell -> zero additional calls.
  p.updateAgentInfo();
  assert.equal(fired, 1);
  // Dispose clears _headUpdaters.
  p.dispose();
  assert.equal(p._headUpdaters.length, 0);
});
