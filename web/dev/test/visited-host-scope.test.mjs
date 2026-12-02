// visited 的 host 隔离：直接执行当前 terminals.js 的状态函数，不替换产品源码。
// 只替换 DOM、连接与 pane 视图，不读取真实用户终端或布局。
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

setHostDirectory([
  { id: 'host-a', kind: 'local', state: 'online' },
  { id: 'host-b', kind: 'local', state: 'online' },
]);

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const section = (start, end) => {
  const from = source.indexOf(start), to = source.indexOf(end, from);
  assert.ok(from >= 0 && to > from, start);
  return source.slice(from, to).replace(/^export /gm, '');
};

function fixture() {
  setActiveHost('host-a');
  const aInfo = { id: 'shared-term', hostID: 'host-a', ws: 'shared', context: 'root:/other', cwd: '/other', alive: true };
  const aOther = { id: 'b2', hostID: 'host-a', ws: 'shared', context: 'root:/repo', cwd: '/repo', alive: true };
  const makePane = (info) => ({
    id: info.id, key: 'terminal:' + info.id, kind: 'terminal', hostID: 'host-a', ws: info.ws, info, released: false, disposed: false,
    observeTerminal(next) { this.info = next; },
    el: { remove() {}, isConnected: false },
    // Mirrors the visible first frame's ensureOpen -> revive -> makeTerm:
    // the LRU-released pane rebuilds and flips released back to false.
    revive() { if (this.released) this.released = false; },
    // Mirrors TerminalPane.dispose, which pool.deletes itself on the real page.
    dispose({ closed = false } = {}) { this.disposed = true; this.closed = closed; pool.delete(resourceKey(this.hostID, 'terminal', this.info.id)); },
  });
  const aPane = makePane(aInfo);
  const aOtherPane = makePane(aOther);
  const pool = {
    panes: new Map([
      [resourceKey('host-a', 'terminal', 'shared-term'), aPane],
      [resourceKey('host-a', 'terminal', 'b2'), aOtherPane],
    ]),
    get(key) { return this.panes.get(key) || null; },
    // Mirrors TermPool.delete; TerminalPane.dispose calls it on the real page.
    delete(key) { this.panes.delete(key); },
  };
  const app = {
    get hostId() { return activeHostID(); },
    wsId: 'shared',
    ws: { id: 'shared', roots: [{ path: '/repo' }, { path: '/other' }] },
    terms: new HostScopedMap(undefined, [['shared-term', aInfo], ['b2', aOther]]),
    ui: { ctx: 'root:/repo', contexts: {} },
  };
  const panes = new HostScopedMap(), termCtx = new HostScopedMap(), spaces = new HostScopedMap();
  const saves = [], events = [];
  const noop = () => {};
  const contextExists = (_ws, ctx) => ctx === 'root:/repo' || ctx === 'root:/other';
  const sandbox = vm.createContext({
    HostScopedMap, activeHostID, resourceKey, validTerminalList, revisitList,
    app, panes, termCtx, pool, spaces,
    bus: { emit: (name, data) => events.push({ name, ...data }) },
    workspaceState: 'ready', settling: false, settlingIds: new Set(),
    contextExists, contextOf: () => 'root:/repo',
    ctxUi(key) { return app.ui.contexts[key] ||= { tabs: [], active: null, lastRoot: null }; },
    pruneMissingBroadcasts() {}, clearWorkspaceView() {}, carryFloatingLayout() {},
    applyBroadcast() {}, reconcileBroadcast() {},
    renderWorkspaceNotice() {}, connectShown() {}, connectNext() {}, bgPump() {},
    renderTabs: noop, renderTab: noop, renderEmpty: noop, focusActive: noop,
    bodyEl: { contains: () => false }, document: { activeElement: null },
    saveUiNow() { saves.push(JSON.parse(JSON.stringify(app.ui))); },
    PANE_TYPES: new Map([['terminal', { create(leaf) {
      const info = app.terms.get(leaf.id);
      return makePane(info);
    } }]]),
  });
  const helpers = [
    'const poolKey =',
    'const termKey =',
    'const withHost =',
    'const paneKey =',
    'const leaves =',
    'const leafKeys =',
  ].map(start => {
    const from = source.indexOf(start), to = source.indexOf('\n', from);
    assert.ok(from >= 0 && to > from, start);
    return source.slice(from, to + 1);
  }).join('\n');
  vm.runInContext(helpers, sandbox);
  vm.runInContext(section('const visited =', '// The current workspace is shown from `visited`'), sandbox);
  vm.runInContext(section('function removeLeaf', '// saved layouts from before pane types'), sandbox);
  vm.runInContext(section('function migrate', 'const tabOf ='), sandbox);
  vm.runInContext(section('export function leaveWorkspace', '// N4: the list for a workspace shown from `visited` arrived.'), sandbox);
  vm.runInContext(section('function tidyTabs', '// Replace the placeholder leaf of launch'), sandbox);
  return {
    app, sandbox, saves, aInfo, events,
    leave() { sandbox.leaveWorkspace('shared'); },
    // Simulate the LRU budget releasing a pane's xterm/socket while the pane
    // itself stays in the pool with its layout slot.
    setReleased(id, released) {
      const key = resourceKey('host-a', 'terminal', id);
      const pane = pool.panes.get(key);
      assert.ok(pane, `pool holds ${id}`);
      pane.released = released;
    },
    poolPane(id) { return pool.panes.get(resourceKey('host-a', 'terminal', id)) || null; },
    useBLayout() {
      setActiveHost('host-b');
      app.terms = new HostScopedMap();
      app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
        active: 'manual-first',
        tabs: [
          { id: 'manual-first', tree: { k: 'terminal', id: 'shared-term' }, focus: 'terminal:shared-term' },
          { id: 'manual-second', tree: { k: 'terminal', id: 'b2' }, focus: 'terminal:b2' },
        ],
      } } };
    },
  };
}

test('同工作区和终端 ID 的跨 host 切换不得改写并保存目标布局', () => {
  const f = fixture();
  f.leave(); // host-a 离开 shared；moveToHost 的 retireHost 保留来源 host 的 parked pane。
  f.useBLayout();
  const before = JSON.stringify(f.app.ui);
  const shown = f.sandbox.showVisited('shared');
  assert.equal(shown, false, 'host-b 没有自己的 visited 缓存，应等待 host-b 的权威终端列表');
  assert.equal(JSON.stringify(f.app.ui), before, '等待 host-b 列表时不得改写 host-b 的手动顺序和当前 tab');
  assert.equal(f.saves.length, 0, '不得把其它 host 的重建结果保存到本 host');
  assert.deepEqual(f.events, [], '等待目标 host 列表时不得启动布局重建');
});

test('同 host 权威列表保留手动顺序和选中项，已关 tab 不复活且活跃终端不丢失', () => {
  const f = fixture();
  f.aInfo.context = 'root:/repo';
  f.aInfo.cwd = '/repo';
  f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
    active: 'manual-first',
    tabs: [
      { id: 'manual-second', tree: { k: 'terminal', id: 'b2' }, focus: 'terminal:b2' },
      { id: 'manual-closed', tree: { k: 'terminal', id: 'old-closed' }, focus: 'terminal:old-closed' },
      { id: 'manual-first', tree: { k: 'terminal', id: 'shared-term' }, focus: 'terminal:shared-term' },
    ],
  } } };
  const extra = { id: 'extra-live', hostID: 'host-a', ws: 'shared', context: 'root:/repo', cwd: '/repo', alive: true };
  assert.equal(f.sandbox.showWorkspace([f.aInfo, f.app.terms.get('b2'), extra]), true);
  const context = f.app.ui.contexts['root:/repo'];
  assert.deepEqual(context.tabs.map(tab => tab.id), ['manual-second', 'manual-first', 'tab-extra-live']);
  assert.equal(context.active, 'manual-first');
  assert.equal(context.tabs.some(tab => tab.id === 'manual-closed'), false);
  assert.deepEqual([...f.app.terms.keys()].sort(), ['b2', 'extra-live', 'shared-term']);
  assert.equal(f.sandbox.panes.get('terminal:shared-term').info, f.app.terms.get('shared-term'), '保留的 pane 接收本 host 的新元数据');
  assert.deepEqual(f.events, [
    { name: 'terminal-layout-reconcile', phase: 'before', hostID: 'host-a', wsID: 'shared' },
    { name: 'terminal-layout-prune' },
    { name: 'terminal-layout-reconcile', phase: 'after', hostID: 'host-a', wsID: 'shared' },
  ]);
});

test('同 host 的 visited 快速恢复仍然生效', () => {
  const f = fixture();
  f.leave();
  assert.equal(f.sandbox.showVisited('shared'), true);
  assert.equal(f.app.terms.get('shared-term').hostID, 'host-a');
  assert.deepEqual(f.events, [
    { name: 'terminal-layout-reconcile', phase: 'before', hostID: 'host-a', wsID: 'shared' },
    { name: 'terminal-layout-reconcile', phase: 'after', hostID: 'host-a', wsID: 'shared' },
  ]);
});

test('LRU 释放了成员面板的 xterm 时，LD 大团队 revisit 仍立即出首帧而不是回退 loading', () => {
  const f = fixture();
  f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
    active: 'split-tab',
    tabs: [
      // A split the LRU budget partially released: b2 keeps its pane slot.
      { id: 'split-tab', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'shared-term' }, b: { k: 'terminal', id: 'b2' } }, focus: 'terminal:shared-term' },
    ],
  } } };
  f.setReleased('b2', true);
  assert.equal(f.poolPane('b2')?.released, true);
  f.leave();
  // Before the fix a single released layout pane forced the loading state.
  assert.equal(f.sandbox.showVisited('shared'), true, 'released 但仍在池中的面板参与首帧，不回退 loading');
  // Both layout terminals are mounted; the released one keeps its slot and
  // revives on demand rather than being dropped from the layout.
  assert.equal(f.sandbox.panes.has('terminal:b2'), true);
  assert.equal(f.sandbox.panes.get('terminal:b2').released, true, '首帧不强行重建，恢复延迟到 ensureOpen');
});

test('面板已从池中彻底消失时仍保持 loading，等待权威列表', () => {
  const f = fixture();
  f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
    active: 'split-tab',
    tabs: [
      { id: 'split-tab', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'shared-term' }, b: { k: 'terminal', id: 'b2' } }, focus: 'terminal:shared-term' },
    ],
  } } };
  // b2 leaves the pool entirely (closed elsewhere / host retired).
  f.sandbox.pool.panes.delete(resourceKey('host-a', 'terminal', 'b2'));
  f.leave();
  assert.equal(f.sandbox.showVisited('shared'), false, '池里完全没有的终端不能靠猜测补首帧');
});

test('离屏期间服务端删除了 released 终端：revisit 暂挂后权威列表对账会清池，再次 revisit 不重挂', () => {
  const f = fixture();
  f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
    active: 'split-tab',
    tabs: [
      { id: 'split-tab', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'shared-term' }, b: { k: 'terminal', id: 'b2' } }, focus: 'terminal:shared-term' },
    ],
  } } };
  // LRU released b2 (no socket to learn about a remote delete) but kept its slot.
  f.setReleased('b2', true);
  f.leave();
  // The first frame is allowed: locally the pane is still present. This is the
  // window where a server-gone terminal could be wrongly remounted/revived.
  assert.equal(f.sandbox.showVisited('shared'), true);
  assert.equal(f.sandbox.panes.has('terminal:b2'), true, 'revisit 暂挂保留了 released 槽位');

  // Another client / background approval deleted b2 while the workspace was
  // off-screen. The authoritative list now answers without it. showWorkspace
  // routes to settleWorkspace while the revisit read is in flight.
  assert.equal(f.sandbox.showWorkspace([f.aInfo]), true);

  // The authoritative reconciliation must reclaim the stale pane from the pool,
  // not just drop it from the view map, so a later revisit cannot revive it.
  assert.equal(f.poolPane('b2'), null, '已删终端的 released 面板必须从池中清理');
  assert.equal(f.sandbox.panes.has('terminal:b2'), false, '视图映射同步移除');

  // A second revisit after the correction only knows the surviving terminal.
  f.leave();
  assert.equal(f.sandbox.showVisited('shared'), true);
  assert.equal(f.poolPane('b2'), null, '再次 revisit 不得重挂服务端已删除的终端');
  assert.equal(f.poolPane('shared-term')?.released, false, '存活终端的 live 面板不受影响');
});

test('已 revive 的已删僵尸面板（released=false）在权威对账后也必须从池释放', () => {
  const f = fixture();
  f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
    active: 'split-tab',
    tabs: [
      { id: 'split-tab', tree: { d: 'h', r: 0.5, a: { k: 'terminal', id: 'shared-term' }, b: { k: 'terminal', id: 'b2' } }, focus: 'terminal:shared-term' },
    ],
  } } };
  // LRU released b2 off-screen while another client deleted it server-side.
  f.setReleased('b2', true);
  f.leave();

  // 1) showVisited mounts the retained pane for the first frame.
  assert.equal(f.sandbox.showVisited('shared'), true);
  const zombie = f.poolPane('b2');
  assert.equal(zombie.released, true);
  assert.equal(f.sandbox.panes.has('terminal:b2'), true);

  // 2) The visible first frame runs rAF ensureOpen -> revive -> makeTerm,
  //    which rebuilds the xterm and flips released back to false. This is the
  //    exact window the released-only sweep could not reach.
  zombie.revive();
  assert.equal(zombie.released, false, 'revive 后面板已不是 released 状态');

  // 3) The new socket hits 4004 gone: the page only marks the terminal dead
  //    and shows the banner; it does NOT dispose the pane.
  zombie.info.alive = false;
  assert.equal(f.poolPane('b2') === zombie, true, 'gone 只置 alive=false，面板仍在池中');
  assert.equal(zombie.disposed, false);

  // 4) The authoritative GET /api/terminals answer arrives without b2.
  assert.equal(f.sandbox.showWorkspace([f.aInfo]), true);

  // The revived-but-server-gone zombie must be reclaimed from the pool even
  // though released is now false, and removed from the view map.
  assert.equal(f.poolPane('b2'), null, '已 revive僵尸面板必须从池彻底释放');
  assert.equal(zombie.disposed, true);
  assert.equal(zombie.closed, true, '服务端确认删除按永久关闭处置');
  assert.equal(f.sandbox.panes.has('terminal:b2'), false);

  // A later revisit can never remount it; the survivor stays live.
  f.leave();
  assert.equal(f.sandbox.showVisited('shared'), true);
  assert.equal(f.poolPane('b2'), null);
  assert.equal(f.poolPane('shared-term')?.released, false);
});

test('权威对账保留读取期间本地新创建的终端，不误清其他存活面板', () => {
  const f = fixture();
  f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
    active: 't1',
    tabs: [
      { id: 't1', tree: { k: 'terminal', id: 'shared-term' }, focus: 'terminal:shared-term' },
      { id: 't2', tree: { k: 'terminal', id: 'b2' }, focus: 'terminal:b2' },
    ],
  } } };
  f.leave();
  assert.equal(f.sandbox.showVisited('shared'), true);
  // A terminal created locally while the authoritative read is in flight.
  const localInfo = { id: 'local-new', hostID: 'host-a', ws: 'shared', context: 'root:/repo', cwd: '/repo', alive: true };
  f.app.terms.set('local-new', localInfo);
  const localPane = f.sandbox.PANE_TYPES.get('terminal').create({ k: 'terminal', id: 'local-new' });
  f.sandbox.panes.set('terminal:local-new', localPane);
  f.sandbox.pool.panes.set(resourceKey('host-a', 'terminal', 'local-new'), localPane);
  // The authoritative list keeps both original terminals (nothing deleted).
  assert.equal(f.sandbox.showWorkspace([f.aInfo, f.app.terms.get('b2')]), true);
  // The locally opened terminal is not a settling id and not in the list, but
  // settle's `valid` rule explicitly keeps what the page did during the read,
  // so it must not be reclaimed.
  assert.equal(f.poolPane('local-new')?.disposed, false, '读取期本地新终端受 valid 规则保护，不被回收');
  assert.equal(f.poolPane('shared-term')?.disposed, false, '存活面板不被回收');
  assert.equal(f.poolPane('b2')?.disposed, false, '存活面板不被回收');
});

test('UX-36: settleWorkspace redraws newly revealed fallback tab, skips unchanged visible active tab, and honors pendingNewTab', () => {
  const setup = ({ active = 't1', hideFallback = true, pendingNewTab = null } = {}) => {
    const f = fixture();
    f.aInfo.context = 'root:/repo'; f.aInfo.cwd = '/repo';
    f.app.ui = { ctx: 'root:/repo', contexts: { 'root:/repo': {
      active,
      tabs: [
        { id: 't1', tree: { k: 'terminal', id: 'shared-term' }, focus: 'terminal:shared-term' },
        { id: 't2', tree: { k: 'terminal', id: 'b2' }, focus: 'terminal:b2' },
      ],
    } } };
    const rendered = [];
    const el1 = { hidden: active !== 't1', remove() {}, contains: (el) => el === f.poolPane('shared-term')?.el };
    const el2 = { hidden: hideFallback, remove() {}, contains: (el) => el === f.poolPane('b2')?.el };
    f.sandbox.spaces.set('root:/repo', { tabEls: new Map([['t1', el1], ['t2', el2]]) });
    f.sandbox.renderTab = (ctx, tab) => rendered.push({ ctx, id: tab.id });
    f.sandbox.syncPaneCloseButtons = () => {};
    f.sandbox.syncTermBodyRail = () => {};
    f.sandbox.isFloating = () => false;
    f.sandbox.pendingNewTab = pendingNewTab;
    f.leave();
    assert.equal(f.sandbox.showVisited('shared'), true);
    return { f, rendered, el1, el2 };
  };

  // 1. Active tab t1 exited on server -> fallback t2 becomes active and must call renderTab + unhide.
  {
    const { f, rendered, el2 } = setup();
    assert.equal(f.sandbox.showWorkspace([f.app.terms.get('b2')]), true);
    assert.equal(f.app.ui.contexts['root:/repo'].active, 't2');
    assert.deepEqual(rendered, [{ ctx: 'root:/repo', id: 't2' }], 'fallback tab must invoke renderTab to ensureOpen');
    assert.equal(el2.hidden, false, 'fallback tab is unhidden');
  }

  // 2. Unchanged visible active tab skips renderTab.
  {
    const { f, rendered, el1, el2 } = setup();
    assert.equal(f.sandbox.showWorkspace([f.aInfo, f.app.terms.get('b2')]), true);
    assert.deepEqual(rendered, [], 'unchanged visible active tab must skip renderTab');
    assert.equal(el1.hidden, false);
    assert.equal(el2.hidden, true);
  }

  // 3. pendingNewTab selected for ctx keeps fallback hidden and skips renderTab on fallback.
  {
    const { f, rendered, el2 } = setup({ pendingNewTab: { selected: true, ctx: 'root:/repo' } });
    assert.equal(f.sandbox.showWorkspace([f.app.terms.get('b2')]), true);
    assert.deepEqual(rendered, [], 'pendingNewTab suppresses fallback reveal redraw');
    assert.equal(el2.hidden, true, 'fallback tab stays hidden while inline new-tab is selected');
  }
});
