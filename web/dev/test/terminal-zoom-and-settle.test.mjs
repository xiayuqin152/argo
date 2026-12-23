import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import {
  HostScopedMap, activeHostID, resourceKey,
  setActiveHost, setHostDirectory,
} from '../../js/host-client.js';
import { validTerminalList } from '../../js/layout-model.js';
import { revisitList } from '../../js/revisit-model.js';
import { liveZoom } from '../../js/pane-zoom-model.js';

setHostDirectory([
  { id: 'host-a', kind: 'local', state: 'online' },
]);

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const section = (start, end) => {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return source.slice(from, to).replace(/^export /gm, '');
};

test('visiblePanes excludes split siblings hidden behind an active zoom and stays safe when zoomKey is absent', () => {
  const paneHelpers = section('const termPane = (p) =>', '// Panes still without a stream');
  const paneA = { key: 'terminal:a', kind: 'terminal', released: false };
  const paneB = { key: 'terminal:b', kind: 'terminal', released: false };
  const paneC = { key: 'agent-session:s1', kind: 'agent-session', released: false };
  const floatPane = { key: 'terminal:f', kind: 'terminal', released: false };
  let activeZoom = null;

  const { visiblePanes, shownPanes } = vm.runInNewContext(
    `${paneHelpers}\n({ visiblePanes, shownPanes })`,
    {
      activeTab: () => ({ id: 'tab-1' }),
      zoomKey: () => activeZoom,
      tabPanes: () => [paneA, paneB, paneC],
      isFloating: (p) => p === floatPane,
      floating: { pane: floatPane, state: { collapsed: false } },
    },
  );

  // Unzoomed: all split panes + non-collapsed floating pane.
  assert.deepEqual([...visiblePanes()], [paneA, paneB, paneC, floatPane]);
  assert.deepEqual([...shownPanes()], [paneA, paneB, floatPane]);

  // Zoomed on paneA: hidden siblings paneB & paneC are excluded, floating stays visible.
  activeZoom = 'terminal:a';
  assert.deepEqual([...visiblePanes()], [paneA, floatPane]);
  assert.deepEqual([...shownPanes()], [paneA, floatPane]);

  // Zoomed on non-terminal paneC: shownPanes only contains floating terminal.
  activeZoom = 'agent-session:s1';
  assert.deepEqual([...visiblePanes()], [paneC, floatPane]);
  assert.deepEqual([...shownPanes()], [floatPane]);
});

test('setZoom unzoom calls bgPump and runs ensureOpen({ refit: false }) + coalesced refit on revealed siblings only', () => {
  const zoomCode = section('const zoomed = new Map();', 'export function togglePaneZoom(');
  const makeEl = () => ({
    hidden: false,
    dataset: {},
    classes: new Set(),
    parentElement: null,
    classList: {
      add(c) { this._owner.classes.add(c); },
      remove(c) { this._owner.classes.delete(c); },
      contains(c) { return this._owner.classes.has(c); },
    },
    contains(target) { return target === this || (this._children || []).includes(target); },
    querySelectorAll() { return []; },
  });
  const bindEl = (el) => { el.classList._owner = el; return el; };

  const tabEl = bindEl(makeEl());
  const makePane = (key) => {
    const el = bindEl(makeEl());
    const calls = [];
    return {
      key,
      ctx: 'root:/repo',
      el,
      calls,
      term: { focus() { calls.push('term.focus'); } },
      ensureOpen(opts) { calls.push(['ensureOpen', opts]); },
      refit(force) { calls.push(['refit', force]); },
    };
  };
  const paneA = makePane('terminal:a');
  const paneB = makePane('terminal:b');
  const paneC = makePane('terminal:c');
  tabEl._children = [paneA.el, paneB.el, paneC.el];

  const tab = {
    id: 'tab-1',
    focus: 'terminal:a',
    tree: { s: 'h', a: { k: 'terminal', id: 'a' }, b: { s: 'v', a: { k: 'terminal', id: 'b' }, b: { k: 'terminal', id: 'c' } } },
  };
  const panes = new Map([[paneA.key, paneA], [paneB.key, paneB], [paneC.key, paneC]]);
  const frames = [];
  let pumps = 0;
  const events = [];

  const sandbox = vm.createContext({
    liveZoom,
    panes,
    isFloating: () => false,
    leafKeys: () => ['terminal:a', 'terminal:b', 'terminal:c'],
    space: () => ({ tabEls: new Map([[tab.id, tabEl]]) }),
    renderTabHeaders() {},
    cur: () => 'root:/repo',
    activeTab: () => tab,
    saveUiNow() {},
    onFocus() {},
    bgPump() { pumps++; },
    requestAnimationFrame(fn) { frames.push(fn); return frames.length; },
    document: { activeElement: paneA.el },
    bus: { emit(name, payload) { events.push({ name, payload }); } },
  });
  vm.runInContext(zoomCode, sandbox);

  // Zoom paneA: no unzoom pump or sibling RAF queued.
  assert.equal(sandbox.setZoom('root:/repo', tab, { key: 'terminal:a', leaves: ['terminal:a', 'terminal:b', 'terminal:c'] }), true);
  assert.equal(pumps, 0);
  assert.equal(frames.length, 0);

  // Unzoom paneA: bgPump runs and RAF restores paneB & paneC without touching paneA.
  assert.equal(sandbox.setZoom('root:/repo', tab, null), true);
  assert.equal(pumps, 1, 'unzoom pumps background connect queue');
  assert.equal(frames.length, 1, 'unzoom schedules one RAF to restore revealed siblings');
  frames.shift()();

  assert.deepEqual(paneA.calls, [], 'already-open formerly zoomed pane gets no duplicate ensureOpen/refit');
  assert.deepEqual(JSON.parse(JSON.stringify(paneB.calls)), [['ensureOpen', { refit: false }], ['refit', null]], 'sibling B restored cleanly');
  assert.deepEqual(JSON.parse(JSON.stringify(paneC.calls)), [['ensureOpen', { refit: false }], ['refit', null]], 'sibling C restored cleanly');

  // Re-zooming before the unzoom RAF runs cancels the stale sibling restore.
  paneB.calls.length = 0;
  paneC.calls.length = 0;
  assert.equal(sandbox.setZoom('root:/repo', tab, { key: 'terminal:a', leaves: ['terminal:a', 'terminal:b', 'terminal:c'] }), true);
  assert.equal(sandbox.setZoom('root:/repo', tab, null), true);
  assert.equal(sandbox.setZoom('root:/repo', tab, { key: 'terminal:a', leaves: ['terminal:a', 'terminal:b', 'terminal:c'] }), true);
  frames.shift()();
  assert.deepEqual(paneB.calls, [], 'stale unzoom RAF skips siblings when re-zoomed');
  assert.deepEqual(paneC.calls, [], 'stale unzoom RAF skips siblings when re-zoomed');
});

test('settleWorkspace instantiates missing non-terminal leaves and removes orphan s.tabEls from pre-mutated contexts', () => {
  setActiveHost('host-a');
  const termInfo = { id: 't1', hostID: 'host-a', ws: 'ws1', context: 'root:/repo', cwd: '/repo', alive: true };
  const makeTermPane = (info) => ({
    id: info.id, key: 'terminal:' + info.id, kind: 'terminal', hostID: 'host-a', ws: info.ws, info,
    released: false, disposed: false,
    observeTerminal(next) { this.info = next; },
    el: { remove() {}, isConnected: true },
    dispose() { this.disposed = true; },
  });
  const tPane = makeTermPane(termInfo);
  const pool = {
    panes: new Map([[resourceKey('host-a', 'terminal', 't1'), tPane]]),
    get(key) { return this.panes.get(key) || null; },
    delete(key) { this.panes.delete(key); },
  };
  const app = {
    get hostId() { return activeHostID(); },
    wsId: 'ws1',
    ws: { id: 'ws1', roots: [{ path: '/repo' }] },
    terms: new HostScopedMap(undefined, [['t1', termInfo]]),
    ui: {
      ctx: 'root:/repo',
      contexts: {
        'root:/repo': {
          active: 'tab-live',
          // Pre-mutated: tab-orphan was already removed from app.ui.contexts before settleWorkspace runs,
          // while tab-live gained new non-terminal agent-session & transcript leaves plus an unknown leaf.
          tabs: [{
            id: 'tab-live',
            focus: 'terminal:t1',
            tree: {
              s: 'h',
              a: { k: 'terminal', id: 't1' },
              b: {
                s: 'v',
                a: { k: 'agent-session', id: 'sess-1' },
                b: { s: 'h', a: { k: 'transcript', id: 'tr-1' }, b: { k: 'unknown-kind', id: 'bad-1' } },
              },
            },
          }],
        },
      },
    },
  };
  const panes = new HostScopedMap();
  panes.set('terminal:t1', tPane);
  const termCtx = new HostScopedMap();
  const spaces = new HostScopedMap();
  const created = [];
  const rendered = [];
  let orphanRemoved = false;
  const liveEl = { hidden: false, remove() {}, contains: (node) => node === tPane.el };
  const orphanEl = { hidden: false, remove() { orphanRemoved = true; }, contains: () => false };
  spaces.set('root:/repo', { tabEls: new Map([['tab-live', liveEl], ['tab-orphan', orphanEl]]) });

  const sandbox = vm.createContext({
    HostScopedMap, activeHostID, resourceKey, validTerminalList, revisitList,
    app, panes, termCtx, pool, spaces,
    bus: { emit() {} },
    workspaceState: 'ready', settling: true, settlingIds: new Set(['t1']),
    contextExists: (_ws, ctx) => ctx === 'root:/repo',
    contextOf: () => 'root:/repo',
    ctxUi(key) { return app.ui.contexts[key] ||= { tabs: [], active: null, lastRoot: null }; },
    pruneMissingBroadcasts() {}, clearWorkspaceView() {}, carryFloatingLayout() {},
    applyBroadcast() {}, reconcileBroadcast() {},
    renderWorkspaceNotice() {}, connectShown() {}, connectNext() {}, bgPump() {},
    renderTabs() {}, renderEmpty() {}, focusActive() {},
    syncPaneCloseButtons() {}, syncTermBodyRail() {}, isFloating: () => false,
    renderTab(ctx, tab) {
      const keys = [...sandbox._leafKeys(tab.tree)];
      rendered.push({ ctx, id: tab.id, keys });
      // Every surviving leaf in tab.tree must already exist in panes so buildNode never renders 窗格不可用.
      for (const k of keys) {
        assert.ok(panes.has(k), `pane ${k} must be instantiated before renderTab`);
      }
    },
    bodyEl: { contains: () => false }, document: { activeElement: null },
    saveUiNow() {},
    PANE_TYPES: new Map([
      ['terminal', { create(leaf) { return makeTermPane(app.terms.get(leaf.id)); } }],
      ['agent-session', { create(leaf, ctx) { const p = { key: `agent-session:${leaf.id}`, kind: 'agent-session', ctx, el: { remove() {} } }; created.push(p.key); return p; } }],
      ['transcript', { create(leaf, ctx) { const p = { key: `transcript:${leaf.id}`, kind: 'transcript', ctx, el: { remove() {} } }; created.push(p.key); return p; } }],
    ]),
  });
  const helpers = [
    'const poolKey =',
    'const termKey =',
    'const withHost =',
    'const paneKey =',
    'const leaves =',
    'const leafKeys =',
  ].map((start) => {
    const from = source.indexOf(start), to = source.indexOf('\n', from);
    assert.ok(from >= 0 && to > from, start);
    return source.slice(from, to + 1);
  }).join('\n');
  vm.runInContext(helpers + '\nthis._leafKeys = leafKeys;', sandbox);
  vm.runInContext(section('const visited =', '// The current workspace is shown from `visited`'), sandbox);
  vm.runInContext(section('function removeLeaf', '// saved layouts from before pane types'), sandbox);
  vm.runInContext(section('function migrate', 'const tabOf ='), sandbox);
  vm.runInContext(section('function tidyTabs', '// Replace the placeholder leaf of launch'), sandbox);

  assert.equal(sandbox.settleWorkspace([termInfo], { save: false, prune: true }), true);
  assert.deepEqual(created, ['agent-session:sess-1', 'transcript:tr-1'], 'missing non-terminal leaves instantiated');
  assert.equal(panes.has('agent-session:sess-1'), true);
  assert.equal(panes.has('transcript:tr-1'), true);
  assert.equal(orphanRemoved, true, 'orphan tab DOM node removed even when pre-mutated out of app.ui.contexts');
  assert.equal(spaces.get('root:/repo').tabEls.has('tab-orphan'), false, 'orphan tab ID deleted from s.tabEls');
  assert.deepEqual(rendered, [{ ctx: 'root:/repo', id: 'tab-live', keys: ['terminal:t1', 'agent-session:sess-1', 'transcript:tr-1'] }]);
});

test('floating the zoomed pane exits zoom cleanly, skips focusing floating pane, refits siblings, and exitPaneZoom recovers stale .zoomed DOM', () => {
  const zoomCode = section('const zoomed = new Map();', 'export const canZoomPane =');
  const layoutStart = source.indexOf('    layoutChanged: () => {');
  const layoutEnd = source.indexOf('\n    search:', layoutStart);
  assert.ok(layoutStart > 0 && layoutEnd > layoutStart, 'layoutChanged callback found');
  const layoutExpr = `({ ${source.slice(layoutStart, layoutEnd)} }).layoutChanged`;

  const makeEl = () => {
    const el = {
      hidden: false,
      dataset: {},
      classes: new Set(),
      parentElement: null,
      _children: [],
      classList: {
        add(c) { el.classes.add(c); },
        remove(c) { el.classes.delete(c); },
        contains(c) { return el.classes.has(c); },
      },
      contains(target) {
        if (target === el) return true;
        return el._children.some((c) => c === target || c.contains?.(target));
      },
      querySelectorAll(sel) {
        if (sel !== '.zoom-on') return [];
        return el._children.filter((c) => c.classes.has('zoom-on'));
      },
    };
    return el;
  };

  const tabEl = makeEl();
  const makePane = (id) => {
    const key = `terminal:${id}`;
    const childWrap = makeEl();
    childWrap.classList.add('split-child');
    childWrap.parentElement = tabEl;
    const el = makeEl();
    el.parentElement = childWrap;
    childWrap._children = [el];
    const calls = [];
    return {
      id,
      key,
      hostID: 'host-a',
      ws: 'ws-1',
      ctx: 'root:/repo',
      el,
      childWrap,
      calls,
      term: { focus() { calls.push('term.focus'); } },
      ensureOpen(opts) { calls.push(['ensureOpen', opts]); },
      refit(force) { calls.push(['refit', force]); },
    };
  };

  const paneA = makePane('a');
  const paneB = makePane('b');
  const paneC = makePane('c');
  tabEl._children = [paneA.childWrap, paneB.childWrap, paneC.childWrap];

  const tab = {
    id: 'tab-1',
    focus: paneA.key,
    tree: { d: 'h', a: { k: 'terminal', id: 'a' }, b: { d: 'v', a: { k: 'terminal', id: 'b' }, b: { k: 'terminal', id: 'c' } } },
  };
  const panes = new Map([[paneA.key, paneA], [paneB.key, paneB], [paneC.key, paneC]]);
  const spaces = new Map([['root:/repo', { tabEls: new Map([[tab.id, tabEl]]) }]]);
  const frames = [];
  const events = [];
  const order = [];
  let pumps = 0;
  let floating = { pane: null };

  const sandbox = vm.createContext({
    liveZoom,
    toggledZoom: () => null,
    ZOOM_NOT_SPLIT: '',
    toast() {},
    focusedPane: () => paneA,
    panes,
    spaces,
    termCtx: new Map(),
    app: { wsId: 'ws-1' },
    activeHostID: () => 'host-a',
    tabOf: (_ctx, key) => (['terminal:a', 'terminal:b', 'terminal:c'].includes(key) ? tab : null),
    floating,
    isFloating: (p) => !!p && floating.pane === p,
    leafKeys: () => [paneA.key, paneB.key, paneC.key],
    space: (ctx) => spaces.get(ctx),
    renderTabHeaders() { order.push('renderTabHeaders'); },
    syncPaneCloseButtons() { order.push('syncPaneCloseButtons'); },
    cur: () => 'root:/repo',
    activeTab: () => tab,
    saveUiNow() {},
    onFocus(k) { order.push(`onFocus:${k}`); },
    bgPump() { pumps++; },
    requestAnimationFrame(fn) { frames.push(fn); return frames.length; },
    document: { activeElement: null },
    bus: { emit(name, payload) { events.push({ name, payload }); order.push(`emit:${name}:${payload?.key}`); } },
  });
  vm.runInContext(`${zoomCode}\nthis.zoomedPane = zoomedPane; this.layoutChanged = ${layoutExpr};`, sandbox);

  // 1. Zoom paneA, then float paneA (simulating FloatingTerminal moving paneA.el out of tabEl).
  assert.equal(sandbox.setZoom('root:/repo', tab, { key: paneA.key, leaves: [paneA.key, paneB.key, paneC.key] }), true);
  assert.equal(tabEl.classList.contains('zoomed'), true);
  assert.equal(tabEl.dataset.zoom, paneA.key);
  assert.equal(paneA.childWrap.classList.contains('zoom-on'), true);
  paneA.calls.length = 0;
  order.length = 0;
  events.length = 0;

  // FloatingTerminal attaches paneA to floating and detaches paneA.el from tabEl before layoutChanged().
  floating.pane = paneA;
  paneA.childWrap._children = [];
  sandbox.layoutChanged();

  assert.equal(tabEl.classList.contains('zoomed'), false, 'floating zoomed pane clears .zoomed');
  assert.equal(tabEl.dataset.zoom, undefined, 'floating zoomed pane clears dataset.zoom');
  assert.equal(paneA.childWrap.classList.contains('zoom-on'), false, '.zoom-on cleared');
  assert.equal(paneA.calls.includes('term.focus'), false, 'setZoom must not focus floating pane');
  assert.equal(pumps, 1, 'unzoom triggers bgPump');
  assert.deepEqual(JSON.parse(JSON.stringify(events.at(-1))), { name: 'pane-zoom', payload: { tab: 'tab-1', key: null } });
  assert.ok(order.indexOf('emit:pane-zoom:null') < order.indexOf('syncPaneCloseButtons'), 'zoom exits before syncPaneCloseButtons');
  assert.equal(frames.length, 1);
  frames.shift()();
  assert.deepEqual(JSON.parse(JSON.stringify(paneB.calls)), [['ensureOpen', { refit: false }], ['refit', null]]);
  assert.deepEqual(JSON.parse(JSON.stringify(paneC.calls)), [['ensureOpen', { refit: false }], ['refit', null]]);

  // 2. Return paneA, zoom paneA again, then float NON-zoomed sibling paneB: zoom stays active!
  floating.pane = null;
  paneA.childWrap._children = [paneA.el];
  paneA.calls.length = 0; paneB.calls.length = 0; paneC.calls.length = 0;
  assert.equal(sandbox.setZoom('root:/repo', tab, { key: paneA.key, leaves: [paneA.key, paneB.key, paneC.key] }), true);
  floating.pane = paneB;
  paneB.childWrap._children = [];
  sandbox.layoutChanged();
  assert.equal(tabEl.classList.contains('zoomed'), true, 'floating a non-zoomed sibling keeps zoom active');
  assert.equal(sandbox.zoomedPane(tab), paneA.key);

  // When unzooming paneA while paneB is still floating, sibling restore rAF skips floating paneB and restores paneC.
  assert.equal(sandbox.exitPaneZoom(tab), true);
  assert.equal(frames.length, 1);
  frames.shift()();
  assert.deepEqual(paneB.calls, [], 'floating sibling is skipped by unzoom sibling restore');
  assert.deepEqual(JSON.parse(JSON.stringify(paneC.calls)), [['ensureOpen', { refit: false }], ['refit', null]]);

  // 3. Stale .zoomed DOM recovery: if zoomed map entry was dropped while .zoomed stayed on DOM, exitPaneZoom recovers.
  floating.pane = null;
  paneB.childWrap._children = [paneB.el];
  paneB.calls.length = 0; paneC.calls.length = 0;
  assert.equal(sandbox.setZoom('root:/repo', tab, { key: paneA.key, leaves: [paneA.key, paneB.key, paneC.key] }), true);
  // Simulate zoomKey deleting map entry while DOM stayed stuck in .zoomed.
  floating.pane = paneA;
  assert.equal(sandbox.zoomedPane(tab), null);
  assert.equal(tabEl.classList.contains('zoomed'), true);
  events.length = 0;
  assert.equal(sandbox.exitPaneZoom(tab), true, 'exitPaneZoom recovers stale .zoomed DOM even when zoomKey is null');
  assert.equal(tabEl.classList.contains('zoomed'), false);
  assert.equal(tabEl.dataset.zoom, undefined);
  assert.deepEqual(JSON.parse(JSON.stringify(events.at(-1))), { name: 'pane-zoom', payload: { tab: 'tab-1', key: null } });
  frames.shift()();
  assert.deepEqual(JSON.parse(JSON.stringify(paneB.calls)), [['ensureOpen', { refit: false }], ['refit', null]]);
  assert.deepEqual(JSON.parse(JSON.stringify(paneC.calls)), [['ensureOpen', { refit: false }], ['refit', null]]);
});
