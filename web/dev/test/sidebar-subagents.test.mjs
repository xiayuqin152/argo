import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { unmanagedAgents } from '../../js/manual-agents.js';
import * as model from '../../js/sidebar-model.js';
import * as subagents from '../../js/sidebar-subagents-model.js';
import * as states from '../../js/agentstate.js';
import * as times from '../../js/time-text.js';
import * as insight from '../../js/agent-insight-model.js';
import { HostScopedMap } from '../../js/host-client.js';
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
import { askText } from '../../js/manual-agents.js';
import { captureFocusTarget, findFocusTarget } from '../../js/focus.js';
import { sparseRoots, sparseLabel, sparseTitle } from '../../js/sparse-model.js';
import { hasDetails, detailsText } from '../../js/workspace-notes-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const {
  projectSubagents, subagentStableKey, subagentAgeSig,
  MAX_VISIBLE_SUBAGENTS, MAX_EXPANDED_DONE,
} = subagents;
const {
  agentRows, agentBusy, agentDisplayStatus, agentDisplayText,
  nextRowTick, sidebarGroupItem,
} = model;

const now = Date.parse('2026-11-20T12:00:00Z');
const ago = (ms) => new Date(now - ms).toISOString();
const ZERO = '0001-01-01T00:00:00Z';

// ---------- 1. Pure projection model ----------

test('projectSubagents: empty or CLI-task-only inputs return null (0 DOM nodes)', () => {
  assert.equal(projectSubagents(null, { now }), null);
  assert.equal(projectSubagents({ run: 'r1', agent: { workflows: [], members: [] } }, { now }), null);
  assert.equal(projectSubagents({
    run: 'r1',
    agent: {
      members: [
        { id: 'task:t1', name: 'CLI task 1', status: 'active', ended: ZERO, task: { id: 't1', state: 'running' } },
        { id: 'task:t2', name: 'CLI task 2', status: 'done', ended: ago(60e3), task: { id: 't2', state: 'done' } },
      ],
    },
  }, { now }), null);
  // Pending-only native member (not active/waiting and not completed) yields null.
  assert.equal(projectSubagents({
    terminalId: 't1',
    members: [{ id: 'p1', name: 'queued', status: 'pending', ended: ZERO }],
  }, { now }), null);
});

test('projectSubagents: active workflows appear first with their subagents, then standalone tree subagents', () => {
  const row = {
    run: 'lead-1',
    terminalId: 'term-1',
    managed: true,
    agent: {
      workflows: [
        { id: 'wf-old', name: 'old-wf', status: 'completed', phases: ['A'], phase: 1, agents: 1, done: 1, started: ago(30 * 60e3) },
        { id: 'wf-1', name: 'pr-review', status: 'running', phases: ['Plan', 'Build', 'Verify'], phase: 2, agents: 4, done: 2, started: ago(5 * 60e3) },
      ],
      members: [
        { id: 'task:hist', name: 'ignore me', status: 'active', ended: ZERO, task: { id: 'hist', state: 'running' } },
        { id: 'w-sub-1', name: 'build-api', status: 'active', workflow: 'wf-1', phase: 'Build', activity: '运行单测', started: ago(3 * 60e3), ended: ZERO },
        { id: 's-parent', name: 'explore', status: 'active', parentId: 'lead-1', depth: 1, started: ago(4 * 60e3), ended: ZERO },
        { id: 's-child', name: 'grep-logs', status: 'waiting', parentId: 's-parent', depth: 2, started: ago(2 * 60e3), ended: ZERO },
      ],
    },
  };
  const view = projectSubagents(row, { now });
  assert.ok(view);
  assert.equal(view.mode, 'active');
  assert.equal(view.summary, null);
  assert.equal(view.workflowCount, 1);
  assert.equal(view.activeCount, 3);
  assert.equal(view.hiddenCount, 0);
  assert.deepEqual(view.items.map((x) => [x.kind, x.label, x.indent, x.status]), [
    ['workflow', 'pr-review', 0, 'working'],
    ['subagent', 'build-api', 0, 'working'],
    ['subagent', 'explore', 0, 'working'],
    ['subagent', 'grep-logs', 1, 'waiting'],
  ]);
  assert.equal(view.items[0].meta, '阶段 2/3 · 2/4 · 5m');
  assert.equal(view.items[1].description, '运行单测');
  assert.equal(view.items[1].meta, 'Build · 3m');
  assert.equal(view.items[3].meta, '2m');
});

test('projectSubagents: caps visible active subagents at MAX_VISIBLE_SUBAGENTS=5 with one overflow item', () => {
  assert.equal(MAX_VISIBLE_SUBAGENTS, 5);
  const members = Array.from({ length: 12 }, (_, i) => ({
    id: `sub-${i}`, name: `worker-${i}`, status: 'active', started: ago((i + 1) * 60e3), ended: ZERO,
  }));
  // Mix in 50 CLI task history cards — must be ignored completely.
  for (let i = 0; i < 50; i++) {
    members.push({ id: `task:h-${i}`, name: `history-${i}`, status: 'done', task: { id: `h-${i}`, state: 'done' } });
  }
  const view = projectSubagents({ terminalId: 't1', members }, { now });
  assert.equal(view.mode, 'active');
  assert.equal(view.activeCount, 12);
  assert.equal(view.hiddenCount, 7);
  assert.equal(view.items.length, 6);
  assert.deepEqual(view.items.slice(0, 5).map((x) => x.label), ['worker-0', 'worker-1', 'worker-2', 'worker-3', 'worker-4']);
  assert.equal(view.items[5].kind, 'overflow');
  assert.equal(view.items[5].label, '+7 更多运行中');
});

test('projectSubagents: supports depth indentation fallback and protects against cyclic parentId', () => {
  const members = [
    { id: 'a', name: 'cycle-a', status: 'active', parentId: 'b', ended: ZERO },
    { id: 'b', name: 'cycle-b', status: 'active', parentId: 'a', ended: ZERO },
    { id: 'deep', name: 'grandchild', status: 'active', parentId: 'missing', depth: 3, ended: ZERO },
  ];
  const view = projectSubagents({ terminalId: 't1', members }, { now });
  assert.equal(view.items.length, 3);
  assert.equal(view.items.find((x) => x.id === 'deep').indent, 2);
});

test('projectSubagents: collapsed summary when 0 active and >=1 completed/failed; expands up to 8 recent items', () => {
  assert.equal(MAX_EXPANDED_DONE, 8);
  const doneMembers = Array.from({ length: 11 }, (_, i) => ({
    id: `done-${i}`,
    name: `task-${i}`,
    status: i === 10 ? 'error' : 'complete',
    started: ago((20 - i) * 60e3),
    ended: ago((15 - i) * 60e3),
  }));
  const collapsed = projectSubagents({ terminalId: 't-done', members: doneMembers }, { now, expanded: false });
  assert.equal(collapsed.mode, 'summary');
  assert.equal(collapsed.expanded, false);
  assert.equal(collapsed.items.length, 0);
  assert.equal(collapsed.summary.label, '11 个子 Agent 已完成（1 出错）');
  assert.equal(collapsed.summary.status, 'error');

  const expanded = projectSubagents({ terminalId: 't-done', members: doneMembers }, { now, expanded: true });
  assert.equal(expanded.mode, 'summary');
  assert.equal(expanded.expanded, true);
  assert.equal(expanded.items.length, 8);
  // Most recent first (done-10 ended 5m ago, done-9 ended 6m ago, ...)
  assert.equal(expanded.items[0].id, 'done-10');
  assert.equal(expanded.items[0].status, 'error');
  assert.equal(expanded.items[7].id, 'done-3');

  // Completed workflow summary label
  const wfSummary = projectSubagents({
    terminalId: 't-wf',
    workflows: [{ id: 'wf-done', name: 'release', status: 'completed', phases: ['A', 'B'], phase: 2, agents: 4, done: 4, started: ago(10 * 60e3) }],
    members: [],
  }, { now, expanded: false });
  assert.equal(wfSummary.mode, 'summary');
  assert.equal(wfSummary.summary.label, '工作流已完成 · 4/4');
  assert.equal(wfSummary.summary.status, 'done');

  // Completed workflow with failed agents surfaces failure count
  const wfPartialFail = projectSubagents({
    terminalId: 't-wf-fail',
    workflows: [{ id: 'wf-pf', name: 'deploy', status: 'completed', phases: ['A'], phase: 1, agents: 4, done: 3, failed: 1, started: ago(10 * 60e3) }],
    members: [],
  }, { now, expanded: false });
  assert.equal(wfPartialFail.summary.label, '工作流已完成 · 3/4（1 出错）');
  assert.equal(wfPartialFail.summary.status, 'error');

  // Stopped workflow uses canonical 已停止
  const wfStopped = projectSubagents({
    terminalId: 't-wf-stop',
    workflows: [{ id: 'wf-st', name: 'cancel', status: 'killed', agents: 3, done: 1, failed: 0, started: ago(10 * 60e3) }],
    members: [],
  }, { now, expanded: false });
  assert.equal(wfStopped.summary.label, '工作流已停止 · 1/3');
  assert.equal(wfStopped.summary.status, 'done');

  // Multiple done workflows use canonical status words (never 已结束) and surface failures
  const multiWfDone = projectSubagents({
    terminalId: 't-wf-multi',
    workflows: [
      { id: 'wf-a', name: 'a', status: 'completed', agents: 2, done: 2, failed: 0, started: ago(20 * 60e3) },
      { id: 'wf-b', name: 'b', status: 'completed', agents: 2, done: 2, failed: 0, started: ago(10 * 60e3) },
    ],
    members: [],
  }, { now, expanded: false });
  assert.equal(multiWfDone.summary.label, '2 个工作流已完成');
  assert.equal(multiWfDone.summary.status, 'done');

  const multiWfPartialFail = projectSubagents({
    terminalId: 't-wf-multi-fail',
    workflows: [
      { id: 'wf-a', name: 'a', status: 'completed', agents: 2, done: 2, failed: 0, started: ago(20 * 60e3) },
      { id: 'wf-b', name: 'b', status: 'completed', agents: 2, done: 1, failed: 1, started: ago(10 * 60e3) },
    ],
    members: [],
  }, { now, expanded: false });
  assert.equal(multiWfPartialFail.summary.label, '2 个工作流已完成（1 出错）');
  assert.equal(multiWfPartialFail.summary.status, 'error');

  const multiWfStopped = projectSubagents({
    terminalId: 't-wf-multi-stop',
    workflows: [
      { id: 'wf-a', name: 'a', status: 'stopped', agents: 2, done: 1, failed: 0, started: ago(20 * 60e3) },
      { id: 'wf-b', name: 'b', status: 'killed', agents: 2, done: 0, failed: 0, started: ago(10 * 60e3) },
    ],
    members: [],
  }, { now, expanded: false });
  assert.equal(multiWfStopped.summary.label, '2 个工作流已停止');
  assert.equal(multiWfStopped.summary.status, 'done');

  // Expanded interrupted subagent uses canonical 已中断 from status-words.js
  const interruptedExpanded = projectSubagents({
    terminalId: 't-int',
    members: [{ id: 'i1', name: 'worker-int', status: 'interrupted', started: ago(5 * 60e3), ended: ago(60e3) }],
  }, { now, expanded: true });
  assert.equal(interruptedExpanded.items[0].status, 'interrupted');
  assert.match(interruptedExpanded.items[0].title, /已中断/);
  assert.match(interruptedExpanded.items[0].ariaLabel, /已中断/);

  // Pure completed subagents (no errors)
  const cleanSummary = projectSubagents({
    terminalId: 't-clean',
    members: [
      { id: 'c1', name: 'one', status: 'complete', ended: ago(60e3) },
      { id: 'c2', name: 'two', status: 'complete', ended: ago(30e3) },
      { id: 'c3', name: 'three', status: 'complete', ended: ago(10e3) },
    ],
  }, { now, expanded: false });
  assert.equal(cleanSummary.summary.label, '3 个子 Agent 已完成');
  assert.equal(cleanSummary.summary.status, 'done');
});

// ---------- 2. manual-agents & sidebar-model integration ----------

test('unmanagedAgents and agentRows forward workflows, members, backgroundCommands and promote status/text', () => {
  const wf = { id: 'wf-u1', name: 'ci-check', status: 'running', phases: ['Lint', 'Test'], phase: 1, agents: 3, done: 1, started: ago(2 * 60e3) };
  const sub = { id: 'sub-u1', name: 'lint-worker', status: 'active', started: ago(90e3), ended: ZERO, updated: ago(5e3) };
  const term = {
    id: 'tu1', ws: 'w1', alive: true, title: 'manual claude', created: ago(10 * 60e3),
    unmanaged: {
      engine: 'claude', state: 'done', stateText: '已完成', stateAt: ago(3 * 60e3),
      backgroundCommands: 2, workflows: [wf], members: [sub],
    },
  };
  const [u] = unmanagedAgents(new Map([['tu1', term]]), [], 'w1');
  assert.equal(u.backgroundCommands, 2);
  assert.deepEqual(u.workflows, [wf]);
  assert.deepEqual(u.members, [sub]);
  assert.equal(agentDisplayStatus(u), 'working');
  assert.equal(agentBusy(u), true);
  assert.equal(agentDisplayText(u, now), '工作流 ci-check · 阶段 1/2 Lint · 1/3');

  const [row] = agentRows('w1', [], [term], now);
  assert.equal(row.managed, false);
  assert.equal(row.status, 'working');
  assert.equal(row.stateText, '工作流 ci-check · 阶段 1/2 Lint · 1/3');
  assert.equal(row.backgroundCommands, 2);
  assert.deepEqual(row.workflows, [wf]);
  assert.deepEqual(row.members, [sub]);
  assert.equal(row.attention, 1);

  // Managed card with done lead + running workflow promotes to working & shows concise workflow text.
  const managedCard = {
    run: 'r-wf', terminal: 'tm1', ws: 'w1', title: 'Lead', state: 'done', stateText: '已完成',
    stateStartedAt: ago(4 * 60e3), created: ago(10 * 60e3), workflows: [wf], members: [],
  };
  assert.equal(agentDisplayStatus(managedCard), 'working');
  assert.equal(agentDisplayText(managedCard, now), '工作流 ci-check · 阶段 1/2 Lint · 1/3');
  // Waiting / error still take priority over a running workflow.
  assert.equal(agentDisplayStatus({ ...managedCard, state: 'waiting' }), 'waiting');
  assert.equal(agentDisplayStatus({ ...managedCard, state: 'error' }), 'error');
});

test('nextRowTick includes active workflow & active subagent start timestamps (minute-granularity)', () => {
  const managedRow = agentRows('w1', [{
    run: 'r1', terminal: 't1', ws: 'w1', title: 'A', state: 'done', stateStartedAt: ago(2 * 3600e3),
    workflows: [{ id: 'w1', name: 'wf', status: 'running', started: ago(90e3) }],
    members: [],
  }], [], now)[0];
  // Row age is 2h (hourly tick in 1h), but workflow age is 90s -> next minute tick in 30s!
  assert.equal(nextRowTick([managedRow], now), now + 30e3);

  const unmanagedRow = agentRows('w1', [], [{
    id: 'tu1', ws: 'w1', alive: true, created: ago(3 * 3600e3),
    unmanaged: {
      engine: 'codex', state: 'done', stateAt: ago(2 * 3600e3),
      members: [
        { id: 's1', name: 'sub', status: 'active', started: ago(45e3), ended: ZERO },
        { id: 's2', name: 'done-sub', status: 'complete', started: ago(10e3), ended: ago(5e3) },
      ],
    },
  }], now)[0];
  // Active subagent started 45s ago -> next minute boundary in 15s (not per-second!).
  assert.equal(nextRowTick([unmanagedRow], now), now + 15e3);
});

test('sidebarGroupItem and subagentStableKey stay stable across updated ticks and invalidate on state changes', () => {
  const makeTerm = (updated, status = 'active') => ({
    id: 'tu1', ws: 'w1', alive: true, created: ago(5 * 60e3),
    unmanaged: {
      engine: 'claude', state: 'done', stateAt: ago(2 * 60e3),
      members: [{ id: 's1', name: 'worker', status, started: ago(60e3), ended: ZERO, updated }],
    },
  });
  const [r1] = agentRows('w1', [], [makeTerm(ago(10e3))], now);
  const [r2] = agentRows('w1', [], [makeTerm(ago(1e3))], now);
  const [r3] = agentRows('w1', [], [makeTerm(ago(1e3), 'waiting')], now);
  assert.equal(JSON.stringify(sidebarGroupItem(r1)), JSON.stringify(sidebarGroupItem(r2)), 'unstable m.updated must not invalidate W8 cache');
  assert.notEqual(JSON.stringify(sidebarGroupItem(r1)), JSON.stringify(sidebarGroupItem(r3)), 'status change must invalidate W8 cache');
  assert.equal(subagentStableKey([], [{ id: 'task:x', status: 'active', task: { id: 'x' } }]), '');
  assert.equal(subagentAgeSig({ run: 'plain', agent: { workflows: [], members: [] } }, false, now), null);
});

// ---------- 3. Sidebar DOM rendering, W8 caching, click & keyboard ----------

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const script = (source) => source.replace(/^import [^;]*;\n/gm, '').replace(/^export \{[^\n]*\n/gm, '').replace(/^export /gm, '');
const terminalSource = read('terminals.js');
const statusSource = terminalSource.slice(terminalSource.indexOf('const STATUS_CLASS = {'), terminalSource.indexOf('export { statusText }'));
const noop = () => null;

function sidebarFixture({ managed = [], terminals = [] } = {}) {
  const dom = createDOM(), counts = {}, calls = [], events = [];
  let created = 0;
  Object.defineProperty(dom.Node.prototype, 'attributes', { get() {
    const attrs = new Map(this.attrs);
    for (const [key, value] of Object.entries(this.dataset)) attrs.set('data-' + key.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase()), value);
    return [...attrs].map(([name, value]) => ({ name, value }));
  } });
  dom.Node.prototype.hasAttribute = function (name) { return this.getAttribute(name) !== null; };
  dom.Node.prototype.isEqualNode = function (other) {
    return this.nodeType === other.nodeType && this.tagName === other.tagName && this._text === other._text
      && this.innerHTML === other.innerHTML && this.attributes.length === other.attributes.length
      && this.attributes.every(({ name, value }) => other.getAttribute(name) === value)
      && this.childNodes.length === other.childNodes.length && this.childNodes.every((n, i) => n.isEqualNode(other.childNodes[i]));
  };
  dom.Node.prototype.insertBefore = function (node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    assert.ok(at >= 0);
    this.childNodes.splice(at, 0, node); node.parentNode = this;
    return node;
  };
  const createElement = dom.document.createElement;
  dom.document.createElement = (tag) => { created++; return createElement(tag); };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;

  const ws = { id: 'w0', hostID: 'host', projectId: 'p', name: 'Workspace 0', path: '/repo/w0', roots: [] };
  const app = {
    wsId: 'w0', ws, settings: { sidebarFollowOnPress: true },
    projectLayout: { groups: [], pinnedWorkspaces: [] },
    projects: [{ id: 'p', name: 'Project', path: '/repo' }],
    workspaces: [ws],
    agentsByWs: new Map([['w0', managed]]),
    git: new Map(), restorePending: new Map(), ui: { ctx: 'root:/repo', selected: [] },
  };
  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => 'host'); } },
    activeHostID: () => 'host', hostFocused: () => true, stampHost: (rows) => rows,
    hostViews: () => [{ id: 'host', name: 'Local', kind: 'local', online: true }],
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText,
    earlyEnd, endReason, askText, unmanagedAgents, captureFocusTarget, findFocusTarget,
    count: (key) => { counts[key] = (counts[key] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: () => 1, clearTimeout: noop, setInterval: () => 1, clearInterval: noop,
    storageSlot: (base, host) => `${base}:${host}`, setRunTags: noop,
    currentTerminalId: () => '', terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: (w) => w.id === app.wsId, workspaceSettling: () => false,
    beginNavigation: () => () => true,
    openTerminal: async (id, options) => { calls.push(['openTerminal', id, options.ws]); return true; },
    focusPaths: (w) => w.roots.map((r) => r.path), opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, awayTip: noop, shortcutOf: () => '',
    externalSessionsGroup: () => dom.document.createElement('details'),
    apiFor: () => ({ allTerminals: async () => terminals }),
    openFocusPicker: noop, toastError: (msg, e) => { throw new Error(`${msg} ${e}`); },
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(script(read('util.js')) + '\n' + script(statusSource) + '\n' + script(read('sidebar.js')) + `
    this.fixture = {
      init: () => {
        const node = h('aside');
        document.body.append(node);
        agentTerminalCache.set('all', ${JSON.stringify(terminals)});
        initSidebar(node, { pick: async (...args) => calls.push(['pick', ...args]) });
      },
      render, getTree: () => treeEl, bus,
      setTerminals: (rows) => agentTerminalCache.set('all', rows),
    };
  `, Object.assign(context, { calls }), { filename: 'sidebar-subagents.fixture.js' });
  const fixture = sandbox.fixture;
  fixture.bus.on('agent-session-view', (payload) => events.push(payload));
  fixture.init();
  fixture.render();
  return {
    ...dom, ...fixture, app, counts, calls, events,
    reset() { created = 0; for (const k of Object.keys(counts)) delete counts[k]; },
    get created() { return created; },
    row: (id) => fixture.getTree().querySelector(`[data-id="agent:${id}"]`),
    sublist: (id) => fixture.getTree().querySelector(`[data-sublist-for="${id}"]`),
  };
}

test('sidebar renders independently cached sublists, background icon on unmanaged rows, click & keyboard semantics', async () => {
  const wf = { id: 'wf-1', name: 'build-flow', status: 'running', phases: ['Plan', 'Code'], phase: 2, agents: 3, done: 1, started: ago(3 * 60e3) };
  const managed = [
    {
      run: 'run-lead', terminal: 't-lead', ws: 'w0', title: 'Managed Lead', leader: true,
      profile: 'claude', engine: 'claude', state: 'done', stateText: '已完成',
      created: ago(20 * 60e3), stateStartedAt: ago(5 * 60e3),
      workflows: [wf],
      members: [
        { id: 'm1', name: 'coder-1', status: 'active', workflow: 'wf-1', phase: 'Code', activity: '写测试', started: ago(2 * 60e3), ended: ZERO },
        { id: 'm2', name: 'reviewer-1', status: 'active', started: ago(60e3), ended: ZERO },
        { id: 'm3', name: 'extra-1', status: 'active', started: ago(60e3), ended: ZERO },
        { id: 'm4', name: 'extra-2', status: 'active', started: ago(60e3), ended: ZERO },
        { id: 'm5', name: 'extra-3', status: 'active', started: ago(60e3), ended: ZERO },
        { id: 'm6', name: 'extra-4', status: 'active', started: ago(60e3), ended: ZERO },
      ],
    },
    {
      run: 'run-done', terminal: 't-done', ws: 'w0', title: 'Managed Done', leader: false,
      profile: 'codex', engine: 'codex', state: 'done', stateText: '已完成',
      created: ago(15 * 60e3), stateStartedAt: ago(2 * 60e3),
      members: Array.from({ length: 10 }, (_, i) => ({
        id: `d-${i}`, name: `finished-${i}`, status: 'complete', started: ago(10 * 60e3), ended: ago((10 - i) * 60e3),
      })),
    },
  ];
  const terminals = [
    {
      id: 't-unmanaged-bg', ws: 'w0', alive: true, title: 'manual bg', created: ago(12 * 60e3),
      unmanaged: { engine: 'claude', state: 'done', stateText: '已完成', stateAt: ago(60e3), backgroundCommands: 3 },
    },
    {
      id: 't-unmanaged-sub', ws: 'w0', alive: true, title: 'manual sub', created: ago(10 * 60e3),
      unmanaged: {
        engine: 'codex', state: 'done', stateText: '已完成', stateAt: ago(60e3),
        members: [{ id: 'u-sub-1', name: 'u-worker', status: 'active', started: ago(60e3), ended: ZERO }],
      },
    },
  ];

  const p = sidebarFixture({ managed, terminals });

  // 1. Guardrails: agent-row has NO aria-expanded and NO has-children
  const leadRow = p.row('t-lead');
  const doneRow = p.row('t-done');
  assert.equal(leadRow.getAttribute('aria-expanded'), null);
  assert.equal(leadRow.classList.contains('has-children'), false);
  assert.equal(doneRow.getAttribute('aria-expanded'), null);

  // 2. Unmanaged done row with backgroundCommands > 0 shows background clock icon
  const bgRow = p.row('t-unmanaged-bg');
  assert.ok(bgRow.querySelector('.st.sm.complete svg'), 'background icon renders clock glyph inside .st.sm.complete');
  assert.match(bgRow.getAttribute('title'), /后台 3 个命令/);
  assert.equal(p.sublist('t-unmanaged-bg'), null, 'no subagents/workflows -> 0 sublist DOM');

  // 3. Unmanaged active subagent promotes row & renders sublist
  const uSubRow = p.row('t-unmanaged-sub');
  assert.ok(uSubRow.querySelector('.st.sm.active'), 'unmanaged row with active subagent spins');
  assert.match(uSubRow.getAttribute('title'), /u-worker/);
  const uSublist = p.sublist('t-unmanaged-sub');
  assert.ok(uSublist);
  assert.equal(uSublist.querySelectorAll('.subagent-row').length, 1);

  // 4. Managed active workflow + 6 subagents -> workflow header + 5 subagent buttons + 1 overflow button
  const leadSublist = p.sublist('t-lead');
  assert.ok(leadSublist);
  const leadBtns = leadSublist.querySelectorAll('button');
  assert.equal(leadBtns.length, 7);
  assert.equal(leadBtns[0].dataset.subKind, 'workflow');
  assert.equal(leadBtns[1].dataset.subKind, 'subagent');
  assert.equal(leadBtns[1].dataset.memberId, 'm1');
  assert.equal(leadBtns[6].dataset.subKind, 'overflow');
  assert.equal(leadBtns[6].textContent, '+1 更多运行中');

  // 5. W8 caching: updating sibling session does NOT reallocate unrelated sublist DOM!
  const beforeLeadSublist = p.sublist('t-lead');
  const beforeUnmanagedSublist = p.sublist('t-unmanaged-sub');
  p.reset();
  p.app.agentsByWs.get('w0')[1].state = 'waiting';
  p.render();
  assert.equal(p.sublist('t-lead'), beforeLeadSublist, 'unchanged managed sublist keeps exact mounted DOM');
  assert.equal(p.sublist('t-unmanaged-sub'), beforeUnmanagedSublist, 'unchanged unmanaged sublist keeps exact mounted DOM');
  assert.ok(p.counts['patch.sidebarSublistKept'] >= 2);
  p.app.agentsByWs.get('w0')[1].state = 'done';
  p.render();

  // 5b. Renaming an agent invalidates its sublist _sidebarKey and updates aria-label
  assert.equal(p.sublist('t-lead').getAttribute('aria-label'), 'Managed Lead 子 Agent 与工作流');
  p.app.agentsByWs.get('w0')[0].title = 'Renamed Lead';
  p.render();
  assert.equal(p.sublist('t-lead').getAttribute('aria-label'), 'Renamed Lead 子 Agent 与工作流');
  p.app.agentsByWs.get('w0')[0].title = 'Managed Lead';
  p.render();

  // 6. Click semantics:
  // 6a. Managed subagent -> openTeam with memberId
  p.events.length = 0; p.calls.length = 0;
  p.sublist('t-lead').querySelector('[data-member-id="m1"]').click();
  await new Promise((r) => setImmediate(r));
  assert.equal(p.events.length, 1);
  assert.equal(p.events[0].run, 'run-lead');
  assert.equal(p.events[0].view, 'team');
  assert.equal(p.events[0].member, 'm1');

  // 6b. Managed workflow header & overflow -> openTeam with member: null
  p.events.length = 0;
  p.sublist('t-lead').querySelector('[data-sub-kind="workflow"]').click();
  await new Promise((r) => setImmediate(r));
  assert.equal(p.events.length, 1);
  assert.equal(p.events[0].member, null);

  p.events.length = 0;
  p.sublist('t-lead').querySelector('[data-sub-kind="overflow"]').click();
  await new Promise((r) => setImmediate(r));
  assert.equal(p.events.length, 1);
  assert.equal(p.events[0].member, null);

  // 6c. Unmanaged subagent -> focuses parent terminal (openTerminal), no agent-session-view
  p.events.length = 0; p.calls.length = 0;
  p.sublist('t-unmanaged-sub').querySelector('.subagent-row').click();
  await new Promise((r) => setImmediate(r));
  assert.equal(p.events.length, 0);
  assert.ok(p.calls.some(([kind, id]) => kind === 'openTerminal' && id === 't-unmanaged-sub'));

  // 6d. Completed summary pill toggles collapse/expand (max 8 items)
  const doneSublist = p.sublist('t-done');
  const summaryBtn = doneSublist.querySelector('.subagent-summary');
  assert.ok(summaryBtn);
  assert.equal(summaryBtn.getAttribute('aria-expanded'), 'false');
  assert.equal(doneSublist.querySelectorAll('.subagent-row').length, 0);
  summaryBtn.click();
  const expandedSublist = p.sublist('t-done');
  assert.equal(expandedSublist.querySelector('.subagent-summary').getAttribute('aria-expanded'), 'true');
  assert.equal(expandedSublist.querySelectorAll('.subagent-row').length, 8);
  expandedSublist.querySelector('.subagent-summary').click();
  assert.equal(p.sublist('t-done').querySelector('.subagent-summary').getAttribute('aria-expanded'), 'false');
  assert.equal(p.sublist('t-done').querySelectorAll('.subagent-row').length, 0);

  // 7. Keyboard navigation:
  // 7a. Lead row ArrowRight -> .agent-team-entry (preserved!), then ArrowRight -> first sublist button
  const curLeadRow = p.row('t-lead');
  const teamBtn = curLeadRow.querySelector('.agent-team-entry');
  curLeadRow.focus();
  p.dispatch(curLeadRow, 'keydown', { key: 'ArrowRight' });
  assert.equal(p.document.activeElement, teamBtn, 'Lead ArrowRight still reaches .agent-team-entry');
  p.dispatch(teamBtn, 'keydown', { key: 'ArrowRight' });
  const firstLeadSubBtn = p.sublist('t-lead').querySelector('button');
  assert.equal(p.document.activeElement, firstLeadSubBtn, 'ArrowRight from team button enters sublist');
  p.dispatch(firstLeadSubBtn, 'keydown', { key: 'ArrowDown' });
  assert.equal(p.document.activeElement, p.sublist('t-lead').querySelectorAll('button')[1]);
  p.dispatch(p.document.activeElement, 'keydown', { key: 'Escape' });
  assert.equal(p.document.activeElement, curLeadRow, 'Escape inside sublist returns focus to parent agent-row');

  // 7b. Non-leader row with sublist: ArrowRight -> first button in sublist; ArrowLeft -> parent row
  const curDoneRow = p.row('t-done');
  curDoneRow.focus();
  p.dispatch(curDoneRow, 'keydown', { key: 'ArrowRight' });
  const doneSummaryBtn = p.sublist('t-done').querySelector('button');
  assert.equal(p.document.activeElement, doneSummaryBtn, 'non-leader ArrowRight enters sublist');
  p.dispatch(doneSummaryBtn, 'keydown', { key: 'ArrowLeft' });
  assert.equal(p.document.activeElement, curDoneRow, 'ArrowLeft inside sublist returns focus to parent agent-row');
});
