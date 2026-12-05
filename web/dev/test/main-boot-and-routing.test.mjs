// Focused regression tests for cross-1 (provisional warm-boot snapshot
// reconciliation & editor defaults), cross-6 (multi-host routing isolation in
// indexPoller, WsPrefetch, and launches.js), and WTC-02 (edge-triggered
// code-visibility).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { contextExists, contextOf, editorOpensByDefault, editorDefaultRoot, editorRoots, editorUsesAllRoots } from '../../js/contexts.js';
import { WsPrefetch, visibleTerminals } from '../../js/wsprefetch-model.js';
import { createVisiblePoller } from '../../js/polling.js';
import { HostScopedMap } from '../../js/host-client.js';
import { logLines, launchPhase, waitStart, clockText, planLaunches } from '../../js/launches-model.js';

const jsDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../js');
const mainSource = fs.readFileSync(path.join(jsDir, 'main.js'), 'utf8');
const termSource = fs.readFileSync(path.join(jsDir, 'terminals.js'), 'utf8');
const stateSource = fs.readFileSync(path.join(jsDir, 'state.js'), 'utf8');
const launchesSource = fs.readFileSync(path.join(jsDir, 'launches.js'), 'utf8');

function slice(src, start, end) {
  const a = src.indexOf(start);
  const b = src.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `missing slice ${start} .. ${end}`);
  return src.slice(a, b);
}

test('cross-1: provisional reconcile({ prune: false }) preserves newly added task splits until live workspaces arrive and editor defaults wait for root.git', () => {
  const reconcileSrc = slice(termSource, 'function reconcile(list) {', '// Replace the placeholder leaf');
  const ensureEditorSrc = slice(stateSource, 'export function ensureEditorTabs(', 'export const layoutBlockStatus').replace(/^export /, '');

  // Stale bootSnap workspace misses task:feat-new AND omits root.git.
  const staleWs = { id: 'w1', path: '/repo', roots: [{ path: '/repo', name: 'repo', repo: 'repo', kind: 'repo' }], tasks: [] };
  const liveWs = {
    id: 'w1', path: '/repo',
    roots: [
      { path: '/repo', name: 'repo', repo: 'repo', kind: 'repo', git: { branch: 'main' } },
      { path: '/wt/feat-new', name: 'repo', repo: 'repo', kind: 'worktree', worktree: 'feat-new', git: { branch: 'feat-new' } },
    ],
    tasks: [{ name: 'feat-new', roots: ['/wt/feat-new'], retired: false }],
  };
  const savedSplit = { d: 'h', r: 0.5, a: { k: 'terminal', id: 't-new-1' }, b: { k: 'terminal', id: 't-new-2' } };
  const app = {
    hostId: 'self', wsId: 'w1', ws: staleWs,
    ui: {
      ctx: 'root:/repo',
      codeHidden: false,
      editorTabs: null,
      contexts: {
        'root:/repo': { tabs: [{ id: 'tab-main', tree: { k: 'terminal', id: 't-main' }, focus: 'terminal:t-main' }], active: 'tab-main' },
        'task:feat-new': { tabs: [{ id: 'tab-split', tree: structuredClone(savedSplit), focus: 'terminal:t-new-1' }], active: 'tab-split' },
      },
    },
  };
  const termCtx = new Map();
  let prunes = 0;
  const leafKeys = (n) => (!n ? [] : n.k ? [`${n.k}:${n.id}`] : [...leafKeys(n.a), ...leafKeys(n.b)]);
  const removeLeaf = (n, k) => (!n ? null : n.k ? (`${n.k}:${n.id}` === k ? null : n) : (() => {
    const a = removeLeaf(n.a, k), b = removeLeaf(n.b, k);
    return a && b ? { ...n, a, b } : a || b;
  })());
  const ctx = vm.createContext({
    app, termCtx, contextExists, contextOf, leafKeys, removeLeaf,
    migrate: (t) => t,
    termKey: (id) => 'terminal:' + id,
    ctxUi: (k) => (app.ui.contexts[k] ||= { tabs: [], active: null }),
    replaceLeaf: (t) => t,
    pruneMissingBroadcasts() {},
    bus: { emit(ev) { if (ev === 'terminal-layout-prune') prunes++; } },
    editorOpensByDefault, editorDefaultRoot, editorRoots, editorUsesAllRoots,
    newEditorTabID: () => 'ed-1',
  });
  const { reconcile, ensureEditorTabs } = vm.runInNewContext(`${reconcileSrc}\n${ensureEditorSrc}\n({ reconcile, ensureEditorTabs })`, ctx);

  // 1. Live /api/terminals resolves BEFORE /api/workspaces while workspace metadata is still stale.
  const liveTerms = [
    { id: 't-main', ws: 'w1', context: 'root:/repo', cwd: '/repo', alive: true },
    { id: 't-new-1', ws: 'w1', context: 'task:feat-new', cwd: '/wt/feat-new', alive: true },
    { id: 't-new-2', ws: 'w1', context: 'task:feat-new', cwd: '/wt/feat-new', alive: true },
  ];
  reconcile(liveTerms, { prune: false });

  assert.equal(prunes, 0, 'provisional reconcile must not prune saved leaves');
  assert.deepEqual(app.ui.contexts['task:feat-new'].tabs[0].tree, savedSplit, 'saved split in new task survives');
  assert.equal(app.ui.contexts['root:/repo'].tabs.length, 1, 'new-task terminals must not leak into fallback root context');

  // 2. Authoritative live /api/workspaces lands -> authoritative reconcile + ensureEditorTabs.
  app.ws = liveWs;
  reconcile(liveTerms, { prune: true });
  assert.deepEqual(app.ui.contexts['task:feat-new'].tabs[0].tree, savedSplit, 'authoritative reconcile keeps task:feat-new split intact');

  // Editor defaults evaluated on liveWs (with root.git) keep codeHidden: false and create default editor tab.
  ensureEditorTabs(liveWs, 'root:/repo');
  assert.equal(app.ui.codeHidden, false, 'Git repo keeps editor open by default');
  assert.equal(app.ui.editorTabs.tabs.length, 1);
});

test('cross-6: indexPoller and WsPrefetch isolate host routing and cancel synchronously on host switch', async () => {
  const busListeners = new Map();
  const bus = {
    on(ev, fn) { (busListeners.get(ev) || busListeners.set(ev, []).get(ev)).push(fn); },
    emit(ev, payload) { for (const fn of busListeners.get(ev) || []) fn(payload); },
  };
  let host = 'host-a';
  const app = { wsId: 'w-a', ws: { id: 'w-a', roots: [{ path: '/a' }] }, workspaces: [{ id: 'w-a', roots: [{ path: '/a' }] }, { id: 'w-a2', roots: [{ path: '/a2' }] }], ui: { ctx: 'root:/a' }, git: new Map() };
  const calls = [];
  const openedSockets = [];
  let resolvePrefetchList;
  const apiFor = (h) => ({
    indexStatus: async (wsID, roots) => { calls.push({ kind: 'index', host: h, wsID, roots }); return []; },
    terminals: (ws) => {
      calls.push({ kind: 'prefetch-terminals', host: h, ws });
      return new Promise((r) => { resolvePrefetchList = r; });
    },
    gitStatus: async (wsID, roots) => { calls.push({ kind: 'git', host: h, wsID, roots }); return {}; },
  });
  const prefetchSrc = slice(mainSource, 'let prefetchHost = null;', 'document.addEventListener(\'visibilitychange\'');
  const indexSrc = slice(mainSource, 'let indexSeq = 0, indexNext = null, indexRead = null;', '// ---------- linkage (v1.5) ----------');
  const sandbox = {
    app, bus, apiFor, WsPrefetch, visibleTerminals, createVisiblePoller,
    activeHostID: () => host,
    hostFocused: (h) => h === host,
    focusRef: () => ({ hostID: host, wsID: app.wsId }),
    stillFocused: (ref) => !!ref && ref.hostID === host && ref.wsID === app.wsId,
    client: (h) => ({ hostID: h }),
    openEarly: (p, c) => { const s = { path: p, hostID: c.hostID, closed: false, close() { this.closed = true; } }; openedSockets.push(s); return s; },
    terminalIoPath: (id) => `/api/terminals/${id}/io`,
    document: { hidden: false, visibilityState: 'visible' },
    linkUnknown: () => false,
    loadUi: () => ({ ctx: 'root:/a2', contexts: {} }),
    contextExists: () => true,
    firstContext: () => 'root:/a2',
    contextRoots: () => ['/a'],
    term: { hasPane: () => false },
    bootSettled: () => true,
    afterFirstTerminalPaint: (fn) => Promise.resolve().then(fn),
    bindPageVisibility() {},
    pendingWatchGit: new Set(['/a']),
    pendingWatchIndexCtx: 'root:/a',
    bootTerminals: { hostID: 'host-a', id: 'w-a' },
    bootProvisional: { hostID: 'host-a', wsId: 'w-a' },
    closeBootEarly() {},
    abortActiveGitReads() {},
    setTimeout, clearTimeout,
  };
  const mod = vm.runInNewContext(`${prefetchSrc}\n${indexSrc}\n({ prefetch, indexPoller, refreshIndex, getIndexNext: () => indexNext, getPendingGitSize: () => pendingWatchGit.size })`, sandbox);

  // 1. Start index polling on Host A.
  await mod.refreshIndex('root:/a');
  assert.deepEqual(calls[0], { kind: 'index', host: 'host-a', wsID: 'w-a', roots: ['/a'] });

  // 2. Start WsPrefetch on Host A, then switch to Host B BEFORE fetchList resolves.
  mod.prefetch.start({ key: 'ws:w-a2', ws: 'w-a2' });
  assert.equal(calls.at(-1).host, 'host-a');

  host = 'host-b';
  app.wsId = 'w-b';
  bus.emit('host', 'host-b');

  assert.equal(mod.getIndexNext(), null, 'host switch clears indexNext');
  assert.equal(mod.getPendingGitSize(), 0, 'host switch clears pendingWatchGit');
  assert.equal(mod.indexPoller.scheduled, false, 'indexPoller paused on host switch');

  // Late Host A prefetch resolution must NOT open any socket on Host B.
  resolvePrefetchList([{ id: 't-from-a', context: 'root:/a2' }]);
  await new Promise((r) => setImmediate(r));
  assert.equal(openedSockets.length, 0, 'late Host A prefetch must open zero sockets after switching to Host B');
});

test('cross-6: launches.js scopes records per host, binds apiFor(hostID), and ignores stale cross-host replies', async () => {
  const listeners = new Map();
  const bus = {
    on(ev, fn) { (listeners.get(ev) || listeners.set(ev, []).get(ev)).push(fn); },
    emit(ev, payload) { for (const fn of listeners.get(ev) || []) fn(payload); },
  };
  let host = 'host-a';
  const app = { wsId: 'w1', ws: { id: 'w1', roots: [{ path: '/r' }] }, ui: { ctx: 'root:/r', contexts: {} } };
  const apiCalls = [];
  const addedPanes = [];
  let resolveA;
  const apiFor = (h) => ({
    launches: (ws) => {
      apiCalls.push({ host: h, ws });
      return new Promise((r) => { resolveA = r; });
    },
  });
  const context = vm.createContext({ setTimeout, clearTimeout, setInterval, clearInterval, Date, console });
  const mod = new vm.SourceTextModule(launchesSource, { context, identifier: path.join(jsDir, 'launches.js') });
  await mod.link(async (spec) => {
    const stubs = {
      './util.js': { h: () => ({}), bus, basename: (p) => p, cliLogo: () => ({}), debounce: (fn) => fn },
      './api.js': { apiFor, ApiError: class extends Error {} },
      './host-client.js': { activeHostID: () => host, HostScopedMap },
      './state.js': { app, hostFocused: (h) => h === host },
      './terminals.js': {
        registerPaneType() {}, addPane: (leaf) => { addedPanes.push({ host, leaf }); return {}; },
        addPaneColumn: () => null, closePane() {}, notePaneFocus() {}, revealPane() {},
        launchStarted: () => false, dropLaunch() {}, watchSetup: () => () => {},
        statusEl: () => ({}), workspaceStatus: () => 'ready', leafKeysOf: () => [],
      },
      './pane-close.js': { createPaneCloseButton: () => ({}) },
      './contexts.js': { contextExists: () => true, contextOf: () => 'root:/r' },
      './ui.js': { toast() {} },
      './launches-model.js': { logLines, launchPhase, waitStart, clockText, planLaunches },
    }[spec];
    assert.ok(stubs, 'unexpected import ' + spec);
    return new vm.SyntheticModule(Object.keys(stubs), function () {
      for (const [k, v] of Object.entries(stubs)) this.setExport(k, v);
    }, { context });
  });
  await mod.evaluate();

  // Start refreshLaunches on Host A, switch to Host B before it answers.
  const pending = mod.namespace.refreshLaunches('w1');
  assert.deepEqual(apiCalls, [{ host: 'host-a', ws: 'w1' }]);
  host = 'host-b';
  bus.emit('host', 'host-b');
  resolveA([{ id: 'l-a1', ws: 'w1', state: 'waiting', profile: 'Claude', cwd: '/r' }]);
  await pending;
  assert.equal(addedPanes.length, 0, 'Host A launch reply arriving after switch to Host B must not place a pane on Host B');
});

test('WTC-02: emitCodeVisibility in main.js fires code-visibility only on boolean transitions', () => {
  const src = slice(mainSource, 'let lastCodeVisible = null;', 'function applyLayout() {');
  const emitted = [];
  const emitCodeVisibility = vm.runInNewContext(`${src}\nemitCodeVisibility`, {
    bus: { emit: (ev, val) => emitted.push([ev, val]) },
  });
  emitCodeVisibility(true);
  emitCodeVisibility(true);
  emitCodeVisibility(true);
  emitCodeVisibility(false);
  emitCodeVisibility(false);
  emitCodeVisibility(true);
  assert.deepEqual(emitted, [
    ['code-visibility', true],
    ['code-visibility', false],
    ['code-visibility', true],
  ]);
});
