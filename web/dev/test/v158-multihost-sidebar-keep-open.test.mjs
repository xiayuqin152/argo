import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as model from '../../js/sidebar-model.js';
import * as subagents from '../../js/sidebar-subagents-model.js';
import * as states from '../../js/agentstate.js';
import * as times from '../../js/time-text.js';
import * as insight from '../../js/agent-insight-model.js';
import * as taskModel from '../../js/bgtasks-model.js';
import { repoHintFolders, repoHintText } from '../../js/contexts.js';
import { HostScopedMap } from '../../js/host-client.js';
import { cleanProjectLayout, makeCatalog, parseCatalog } from '../../js/hosts-model.js';
import { workspaceLineage, visibleLineage } from '../../js/workspace-lineage-model.js';
import { orderedProjects, pinnedItems } from '../../js/project-layout-model.js';
import { leadBadge, workerCounts } from '../../js/lead-badge-model.js';
import { cliIcon } from '../../js/clis.js';
import { CLI_BRAND_PATHS } from '../../js/cli-brand-icons.js';
import { statusShape } from '../../js/status-words.js';
import { startClock } from '../../js/name-tags.js';
import { cacheSoonText } from '../../js/usage.js';
import { riskyTip } from '../../js/effects-model.js';
import { terminalContinueText } from '../../js/terminal-continue-model.js';
import { earlyEnd, endReason } from '../../js/end-reason-model.js';
import { askText, unmanagedAgents } from '../../js/manual-agents.js';
import { captureFocusTarget, findFocusTarget } from '../../js/focus.js';
import { sparseRoots, sparseLabel, sparseTitle } from '../../js/sparse-model.js';
import { hasDetails, detailsText } from '../../js/workspace-notes-model.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { createDOM } from './support/overlay-dom.mjs';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const stripImports = (src) => src.replace(/^import [^;]*;\n/gm, '').replace(/^export \{[^\n]*\n/gm, '').replace(/^export /gm, '');
const terminalSource = read('terminals.js');
const statusSource = terminalSource.slice(terminalSource.indexOf('const STATUS_CLASS = {'), terminalSource.indexOf('export { statusText }'));
const noop = () => null;

const HOST_A = '11111111-1111-4111-8111-111111111111';
const HOST_B = '22222222-2222-4222-8222-222222222222';

function createMultiHostSidebar({ followOnPress = false } = {}) {
  const dom = createDOM();
  Object.defineProperty(dom.Node.prototype, 'attributes', { get() {
    const attrs = new Map(this.attrs);
    for (const [key, value] of Object.entries(this.dataset)) attrs.set('data-' + key.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase()), value);
    return [...attrs].map(([name, value]) => ({ name, value }));
  } });
  dom.Node.prototype.hasAttribute = function(name) { return this.getAttribute(name) !== null; };
  dom.Node.prototype.isEqualNode = function(other) {
    return this.nodeType === other.nodeType && this.tagName === other.tagName && this._text === other._text
      && this.innerHTML === other.innerHTML && this.attributes.length === other.attributes.length
      && this.attributes.every(({ name, value }) => other.getAttribute(name) === value)
      && this.childNodes.length === other.childNodes.length && this.childNodes.every((n, i) => n.isEqualNode(other.childNodes[i]));
  };
  dom.Node.prototype.insertBefore = function(node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    assert.ok(at >= 0);
    this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;

  let activeHost = HOST_A;
  let activeTerm = 'term-a-0';
  const calls = [];
  const menus = [];
  const apiTerminals = new Map([[HOST_A, []], [HOST_B, []]]);
  const syncedBgHosts = [];

  const hostData = {
    [HOST_A]: {
      projects: [
        { id: 'pa-2', hostID: HOST_A, name: 'Alpha Second', path: '/a/p2' },
        { id: 'pa-1', hostID: HOST_A, name: 'Alpha Pinned', path: '/a/p1' },
      ],
      workspaces: [
        { id: 'w0', hostID: HOST_A, projectId: 'pa-1', name: 'Alpha Main', path: '/a/p1/w0', roots: [{ path: '/a/p1/w0' }] },
        { id: 'w1', hostID: HOST_A, projectId: 'pa-2', name: 'Alpha Secondary', path: '/a/p2/w1', roots: [{ path: '/a/p2/w1' }] },
      ],
      projectLayout: {
        groups: [{ id: 'g', name: '', projects: ['pa-1', 'pa-2'] }],
        pinnedProjects: ['pa-1'],
        pinnedWorkspaces: ['w0'],
      },
    },
    [HOST_B]: {
      projects: [
        { id: 'pb-1', hostID: HOST_B, name: 'Beta Project', path: '/b/p1' },
      ],
      workspaces: [
        // Colliding workspace id `w0` on purpose to verify strict host isolation.
        { id: 'w0', hostID: HOST_B, projectId: 'pb-1', name: 'Beta Main', path: '/b/p1/w0', roots: [{ path: '/b/p1/w0' }] },
      ],
      projectLayout: {
        groups: [],
        pinnedProjects: [],
        pinnedWorkspaces: [],
      },
    },
  };

  const catalogs = new Map([
    [HOST_A, { hostID: HOST_A, fetchedAt: 1000, ...hostData[HOST_A] }],
    [HOST_B, { hostID: HOST_B, fetchedAt: 1000, ...hostData[HOST_B] }],
  ]);

  const agentsByWs = new HostScopedMap(() => activeHost);
  agentsByWs.bound(HOST_A).set('w0', [
    {
      run: 'run-a-0', hostID: HOST_A, terminal: 'term-a-0', ws: 'w0',
      title: '修复 | 侧边栏折叠问题', profile: 'claude', engine: 'claude',
      state: 'waiting', unread: true, stateStartedAt: '2026-12-23T00:00:00Z', created: '2026-12-23T00:00:00Z', usage: { model: 'claude-opus-4-6' },
      leader: true,
      members: [{ id: 'm1', name: 'verifier', status: 'working', depth: 1 }],
    },
    {
      run: 'run-a-1', hostID: HOST_A, terminal: 'term-a-1', ws: 'w0',
      title: '巡检 | 内存指标', profile: 'codex', engine: 'codex',
      state: 'working', unread: false, stateStartedAt: '2026-12-23T00:01:00Z', created: '2026-12-23T00:01:00Z', usage: { model: 'gpt-6.1-sol' },
    },
  ]);
  agentsByWs.bound(HOST_A).set('w1', [
    {
      run: 'run-a-2', hostID: HOST_A, terminal: 'term-a-2', ws: 'w1',
      title: '归档 | 日志清理', profile: 'claude', engine: 'claude',
      state: 'done', turns: 1, unread: true, stateStartedAt: '2026-12-23T00:02:00Z', created: '2026-12-23T00:02:00Z', usage: { model: 'claude-sonnet-4-6' },
    },
  ]);
  agentsByWs.bound(HOST_B).set('w0', [
    {
      run: 'run-b-0', hostID: HOST_B, terminal: 'term-b-0', ws: 'w0',
      title: '构建 | 远程服务', profile: 'codex', engine: 'codex',
      state: 'working', unread: false, stateStartedAt: '2026-12-23T00:03:00Z', created: '2026-12-23T00:03:00Z', usage: { model: 'gpt-6.1-sol' },
    },
  ]);

  const app = {
    wsId: 'w0',
    ws: hostData[HOST_A].workspaces[0],
    settings: { sidebarFollowOnPress: followOnPress, workspaceMode: 'terminal' },
    projectLayout: hostData[HOST_A].projectLayout,
    projects: hostData[HOST_A].projects,
    workspaces: hostData[HOST_A].workspaces,
    agentsByWs,
    git: new Map(),
    restorePending: new HostScopedMap(() => activeHost),
    ui: { ctx: 'root:/a/p1/w0', selected: [] },
  };

  const views = [
    { id: HOST_A, name: '本地 Mac', kind: 'local', state: 'online', online: true },
    { id: HOST_B, name: '远程开发机', kind: 'remote', state: 'online', online: true },
  ];

  const switchFocusTo = (targetHost, wsId = 'w0', termId = null) => {
    // Save departing host's catalog including projectLayout, mirroring focusHost in main.js.
    catalogs.set(activeHost, {
      hostID: activeHost,
      fetchedAt: 1000,
      projects: app.projects,
      workspaces: app.workspaces,
      projectLayout: app.projectLayout,
    });
    activeHost = targetHost;
    const next = catalogs.get(targetHost);
    app.projects = [...next.projects];
    app.workspaces = [...next.workspaces];
    app.projectLayout = next.projectLayout;
    app.wsId = wsId;
    app.ws = app.workspaces.find((w) => w.id === wsId) || null;
    activeTerm = termId;
    sandbox.fixture.bus.emit('host', targetHost);
    sandbox.fixture.bus.emit('workspace');
    sandbox.fixture.render();
  };

  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, ...taskModel,
    app, console,
    navigator: { platform: 'MacIntel' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => activeHost); } },
    activeHostID: () => activeHost,
    hostFocused: (id) => id === activeHost,
    sameHostID: (a, b) => a === b,
    isFocusedWs: (ws) => (ws?.hostID || activeHost) === activeHost && ws?.id === app.wsId,
    stampHost: (rows, hostID) => rows.map((r) => ({ ...r, hostID })),
    hostViews: () => views,
    catalogOf: (id) => catalogs.get(id) || null,
    catalogIssue: () => null, authFailed: () => false, stateText: () => '', ageText: () => '',
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget, createImeGuard, bindImeGuard,
    toggleProjectPin: noop, projectPinItems: () => [], workspacePinItems: () => [],
    count: noop, hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: (fn, ms) => { if (!ms || ms <= 50) queueMicrotask(fn); return 1; }, clearTimeout: noop,
    setInterval: () => 1, clearInterval: noop,
    storageSlot: (base, host) => `${base}:${host}`, setRunTags: noop,
    currentTerminalId: () => activeTerm, terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: (...args) => calls.push(['drag', args[2]]),
    showOnPress: (id) => { calls.push(['showOnPress', activeHost, id]); return () => calls.push(['undoPress', id]); },
    workspaceSettling: () => false,
    openTerminal: async (id, opts) => {
      activeTerm = id;
      calls.push(['openTerminal', id, opts?.hostID, opts?.ws]);
      sandbox.fixture.bus.emit('terminal-focus');
      return true;
    },
    focusTerminal: (id) => { activeTerm = id; calls.push(['focusTerminal', id]); return true; },
    focusPaths: (ws) => (ws.roots || []).map((r) => r.path),
    opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop, workspaceStatusLabel: (s) => s,
    planOf: noop, continueChip: noop, scheduledText: noop, scheduledChip: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, bgTasks: () => [], awayTip: noop, shortcutOf: () => '',
    beginNavigation: () => () => true, navigationIntent: () => () => true,
    apiFor: (hostID) => ({
      allTerminals: async () => apiTerminals.get(hostID) || [],
    }),
    syncBackgroundHostAgents: (hostID) => { syncedBgHosts.push(hostID); },
    contextMenu: (_x, _y, items) => menus.push(items),
    answerable: () => false, answerMenuItems: () => [], agentNotifyItems: () => [], agentBudgetItems: () => [],
    interruptItem: noop, restartItem: noop,
    openFocusPicker: noop, repoHintFolders, repoHintText,
    unseenIn: (list) => list, markSeen: async (list) => { calls.push(['markSeen', list.map((c) => `${c.hostID}:${c.run}`)]); return list.length; },
    toastError: (prefix, err) => calls.push(['toastError', prefix, String(err)]),
  };

  const ctx = vm.createContext(sandbox);
  vm.runInContext(stripImports(read('util.js')) + '\n' + stripImports(statusSource) + '\n' + stripImports(read('sidebar.js')) + `
    this.fixture = {
      init: () => {
        const root = h('aside');
        document.body.append(root);
        initSidebar(root, {
          pick: async (wsId, _ctx, hostID) => {
            calls.push(['pick', wsId, hostID || activeHostID()]);
            switchFocusTo(hostID || activeHostID(), wsId, activeTerminalId());
          },
          prefetch: (t) => calls.push(['prefetch', t]),
          prefetchLeave: () => {},
        });
        return root;
      },
      render,
      getRoot: () => el,
      getTree: () => treeEl,
      bus,
      setHostTerminals: (hostID, rows) => agentTerminalCache.bound(hostID).set('all', rows),
    };
  `, Object.assign(ctx, { calls, switchFocusTo, activeTerminalId: () => activeTerm }), { filename: 'v158-multihost-sidebar.fixture.js' });

  const root = sandbox.fixture.init();
  sandbox.fixture.setHostTerminals(HOST_A, [
    { id: 'term-a-0', ws: 'w0', alive: true, agent: { run: 'run-a-0' } },
    { id: 'term-a-1', ws: 'w0', alive: true, agent: { run: 'run-a-1' } },
    { id: 'term-a-cli', ws: 'w0', alive: true, title: '手动 Codex', unmanaged: { engine: 'codex', state: 'working' } },
    { id: 'term-a-2', ws: 'w1', alive: true, agent: { run: 'run-a-2' } },
  ]);
  sandbox.fixture.setHostTerminals(HOST_B, [
    { id: 'term-b-0', ws: 'w0', alive: true, agent: { run: 'run-b-0' } },
  ]);
  sandbox.fixture.render();

  return {
    dom, root, tree: sandbox.fixture.getTree(), app, calls, menus, apiTerminals, syncedBgHosts,
    bus: sandbox.fixture.bus, render: sandbox.fixture.render,
    switchFocusTo,
    cardOf: (hostID, wsId) => sandbox.fixture.getTree().querySelector(`.ws-card[data-ws-card-host="${hostID}"][data-ws-card="${wsId}"]`),
    agentRowsOf: (hostID, wsId) => {
      const card = sandbox.fixture.getTree().querySelector(`.ws-card[data-ws-card-host="${hostID}"][data-ws-card="${wsId}"]`);
      return card ? [...card.querySelectorAll('.agent-row')] : [];
    },
  };
}

test('catalog snapshots preserve per-host projectLayout across host switches and reloads', () => {
  const layout = {
    groups: [{ id: 'g1', name: 'Core', projects: ['p2', 'p1', ''] }],
    pinnedProjects: ['p2', null],
    pinnedWorkspaces: ['w9', ''],
  };
  assert.deepEqual(cleanProjectLayout(layout), {
    groups: [{ id: 'g1', name: 'Core', projects: ['p2', 'p1'] }],
    pinnedProjects: ['p2'],
    pinnedWorkspaces: ['w9'],
  });
  const snap = makeCatalog(HOST_A, [{ id: 'p1', name: 'One' }, { id: 'p2', name: 'Two' }], [{ id: 'w9', roots: [] }], 12345, layout);
  const parsed = parseCatalog(JSON.parse(JSON.stringify(snap)), HOST_A);
  assert.deepEqual(parsed.projectLayout, {
    groups: [{ id: 'g1', name: 'Core', projects: ['p2', 'p1'] }],
    pinnedProjects: ['p2'],
    pinnedWorkspaces: ['w9'],
  });
  const legacy = makeCatalog(HOST_A, [{ id: 'p1', name: 'One' }], [{ id: 'w9', roots: [] }], 12345);
  assert.equal('projectLayout' in parseCatalog(JSON.parse(JSON.stringify(legacy)), HOST_A), false);
});

test('switching from Machine A to Machine B keeps Machine A workspaces, sessions, subagents, pins, and project order expanded', () => {
  const h = createMultiHostSidebar({ followOnPress: false });

  // Before switching: Machine A has 3 rows in w0 (2 managed + 1 unmanaged CLI) + subagent sublist, and 1 row in w1.
  assert.equal(h.agentRowsOf(HOST_A, 'w0').length, 3);
  assert.equal(h.agentRowsOf(HOST_A, 'w1').length, 1);
  assert.equal(h.agentRowsOf(HOST_B, 'w0').length, 1);
  assert.ok(h.cardOf(HOST_A, 'w0').querySelector('.agent-sublist'), 'Machine A leader subagent list is expanded');

  // Switch focus from Machine A to Machine B (colliding workspace id `w0`!).
  h.switchFocusTo(HOST_B, 'w0', 'term-b-0');

  // Machine A MUST keep every workspace expanded with all session rows, subagent sublist, disclosure button, activity badge, and pins!
  const rowsA0 = h.agentRowsOf(HOST_A, 'w0');
  const rowsA1 = h.agentRowsOf(HOST_A, 'w1');
  assert.deepEqual(rowsA0.map((r) => r.dataset.id), ['agent:term-a-cli', 'agent:term-a-0', 'agent:term-a-1'],
    'Machine A w0 keeps all 3 session rows expanded after switching to Machine B');
  assert.ok(rowsA0.every((r) => r.dataset.host === HOST_A), 'multi-host agent rows carry their owning dataset.host');
  assert.deepEqual(rowsA1.map((r) => r.dataset.id), ['agent:term-a-2'],
    'Machine A w1 keeps its session row expanded after switching to Machine B');
  assert.ok(h.cardOf(HOST_A, 'w0').querySelector('.agent-sublist'),
    'Machine A subagent sublist remains visible while Machine B is focused');
  const wsRowA0 = h.cardOf(HOST_A, 'w0').querySelector('.ws-row');
  assert.equal(wsRowA0.getAttribute('aria-expanded'), 'true', 'Machine A w0 stays aria-expanded=true');
  assert.ok(wsRowA0.querySelector('.needs-you')?.textContent.includes('1 等你回答'),
    'Machine A w0 retains live waiting badge while Machine B is focused');
  assert.ok(h.cardOf(HOST_A, 'w0').querySelector('.ws-agents-toggle'),
    'Machine A w0 retains its session disclosure count toggle');

  // Machine A's pinned workspace section and project custom order (`pa-1` pinned before `pa-2`) also stay intact.
  assert.ok(h.tree.querySelector(`[data-id="pinned-ws:${HOST_A}:w0"]`), 'Machine A pinned workspace row stays visible');
  const projIdsA = [...h.tree.querySelectorAll(`.project-row[data-host="${HOST_A}"]`)].map((r) => r.dataset.id);
  assert.deepEqual(projIdsA, [`project:${HOST_A}:pa-1`, `project:${HOST_A}:pa-2`], 'Machine A pinned project order stays intact');

  // Triage filter counts reflect all hosts visible in the sidebar (Machine A + Machine B).
  const countText = (f) => h.root.querySelector(`.sb-agent-filter[data-filter="${f}"] .sb-agent-filter-count`)?.textContent;
  assert.equal(countText('attention'), '1');
  assert.equal(countText('working'), '3'); // run-a-1 + term-a-cli + run-b-0
  assert.equal(countText('unseen'), '1');  // run-a-2
  assert.equal(countText('pinned'), '2');  // pa-1 + w0 on Machine A
});

test('clicking a session row on non-focused Machine A selects cleanly and jumps straight to Machine A terminal', async () => {
  const h = createMultiHostSidebar({ followOnPress: false });
  h.switchFocusTo(HOST_B, 'w0', 'term-b-0');
  h.calls.length = 0;

  // Hovering/dragging a non-focused host's agent row must NOT prefetch or drag into Machine B's layout.
  const targetRowA = h.agentRowsOf(HOST_A, 'w0').find((r) => r.dataset.id === 'agent:term-a-1');
  h.dom.dispatch(targetRowA, 'pointerover', { pointerType: 'mouse' });
  h.dom.dispatch(targetRowA, 'pointerdown', { pointerType: 'mouse', button: 0 });
  assert.equal(h.calls.some((c) => c[0] === 'prefetch' || c[0] === 'drag' || c[0] === 'showOnPress'), false,
    'non-focused host row must not prefetch, drag, or preview on the active host');

  // Single click with sidebarFollowOnPress=false selects Machine A's row and unselects Machine B's row (sole aria-selected=true).
  h.dom.dispatch(targetRowA, 'click', { detail: 1 });
  const selectedRows = [...h.tree.querySelectorAll('.t-row')].filter((r) => r.getAttribute('aria-selected') === 'true');
  assert.equal(selectedRows.length, 1);
  assert.equal(selectedRows[0].dataset.host, HOST_A);
  assert.equal(selectedRows[0].dataset.id, 'agent:term-a-1');
  assert.equal(h.calls.length, 0, 'detail=1 with sidebarFollowOnPress=false only selects without switching host');

  // Double click opens Machine A's workspace and focuses `term-a-1` directly.
  const rowAfterSelect = h.agentRowsOf(HOST_A, 'w0').find((r) => r.dataset.id === 'agent:term-a-1');
  h.dom.dispatch(rowAfterSelect, 'click', { detail: 2 });
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(JSON.parse(JSON.stringify(h.calls)), [
    ['pick', 'w0', HOST_A],
    ['openTerminal', 'term-a-1', HOST_A, 'w0'],
  ]);
  // And now Machine B remains expanded while Machine A is focused again!
  assert.deepEqual(h.agentRowsOf(HOST_B, 'w0').map((r) => r.dataset.id), ['agent:term-b-0']);
});

test('background host events (agents-host, hosts-catalog hydration, context menu) keep non-focused Machine A live', async () => {
  const h = createMultiHostSidebar({ followOnPress: true });
  h.switchFocusTo(HOST_B, 'w0', 'term-b-0');

  // Simulate a new managed session appearing on Machine A in the background via keep-awake's `agents-host` event.
  h.app.agentsByWs.bound(HOST_A).get('w1').push({
    run: 'run-a-3', hostID: HOST_A, terminal: 'term-a-3', ws: 'w1',
    title: '新增 | 后台会话', profile: 'codex', engine: 'codex',
    state: 'working', unread: false, stateStartedAt: '2026-12-23T00:05:00Z', created: '2026-12-23T00:05:00Z', usage: { model: 'gpt-6.1-sol' },
  });
  h.bus.emit('agents-host', { hostID: HOST_A, wsID: 'w1' });
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(h.agentRowsOf(HOST_A, 'w1').map((r) => r.dataset.id), ['agent:term-a-2', 'agent:term-a-3'],
    'background agents-host event updates non-focused Machine A rows immediately');

  // Context menu on non-focused Machine A's session row switches to Machine A with hostID before opening session info.
  h.calls.length = 0;
  h.menus.length = 0;
  const rowA = h.agentRowsOf(HOST_A, 'w1').find((r) => r.dataset.id === 'agent:term-a-3');
  h.dom.dispatch(rowA, 'contextmenu', { clientX: 10, clientY: 20 });
  assert.equal(h.menus.length, 1);
  const infoItem = h.menus[0].find((it) => it?.label === '查看会话信息');
  assert.ok(infoItem);
  await infoItem.onClick();
  assert.deepEqual(JSON.parse(JSON.stringify(h.calls[0])), ['pick', 'w1', HOST_A], 'context menu switches to Machine A with explicit hostID');

  // Emitting hosts-catalog for non-focused HOST_B triggers background agent hydration.
  h.syncedBgHosts.length = 0;
  h.bus.emit('hosts-catalog', HOST_B);
  assert.deepEqual(h.syncedBgHosts, [HOST_B]);
});
