import * as taskModel from '../../js/bgtasks-model.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as model from '../../js/sidebar-model.js';
import * as subagents from '../../js/sidebar-subagents-model.js';
import * as states from '../../js/agentstate.js';
import * as times from '../../js/time-text.js';
import * as insight from '../../js/agent-insight-model.js';
import { repoHintFolders, repoHintText } from '../../js/contexts.js';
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
import { askText, unmanagedAgents } from '../../js/manual-agents.js';
import { captureFocusTarget, findFocusTarget } from '../../js/focus.js';
import { sparseRoots, sparseLabel, sparseTitle } from '../../js/sparse-model.js';
import { hasDetails, detailsText } from '../../js/workspace-notes-model.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { createDOM } from './support/overlay-dom.mjs';
import { unseenOf, markAllSeen } from '../../js/seen-all-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const script = source => source.replace(/^import [^;]*;\n/gm, '').replace(/^export \{[^\n]*\n/gm, '').replace(/^export /gm, '');
const terminalSource = read('terminals.js');
const statusSource = terminalSource.slice(terminalSource.indexOf('const STATUS_CLASS = {'), terminalSource.indexOf('export { statusText }'));
const noop = () => null;

// The existing DOM fixture and complete production util/sidebar scripts run in
// one isolated page. Only platform APIs and unrelated views are substituted.
function page({ workspaces = 4, sessions = 6, hosts = null, catalogs = null, deps = {} } = {}) {
  const dom = createDOM(), counts = {}, timers = new Map(), calls = [], removed = [];
  let nextTimer = 0, created = 0, lineageCalls = 0;
  // patchChildren needs DOM equality, attributes and sibling insertion; the
  // overlay fixture's original consumers only needed append/remove/focus.
  Object.defineProperty(dom.Node.prototype, 'attributes', { get() {
    const attrs = new Map(this.attrs);
    for (const [key, value] of Object.entries(this.dataset)) attrs.set('data-' + key.replace(/[A-Z]/g, c => '-' + c.toLowerCase()), value);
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
    this.childNodes.splice(at, 0, node); node.parentNode = this;
    return node;
  };
  const remove = dom.Node.prototype.remove;
  dom.Node.prototype.remove = function() { if (this.isConnected) removed.push(this); return remove.call(this); };
  const createElement = dom.document.createElement;
  dom.document.createElement = tag => { created++; return createElement(tag); };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;
  const app = {
    wsId: 'w0', settings: { sidebarFollowOnPress: true }, projectLayout: { groups: [], pinnedWorkspaces: [] },
    projects: [{ id: 'p', name: 'Project', path: '/repo' }], workspaces: [], agentsByWs: new Map(),
    git: new Map(), restorePending: new Map(), ui: { ctx: 'root:/repo', selected: [] },
  };
  for (let w = 0; w < workspaces; w++) {
    const ws = { id: `w${w}`, projectId: 'p', name: `Workspace ${w}`, path: `/repo/w${w}`, roots: [] };
    app.workspaces.push(ws);
    app.agentsByWs.set(ws.id, Array.from({ length: sessions }, (_, s) => ({
      run: `run-${w}-${s}`, terminal: `term-${w}-${s}`, ws: ws.id, title: `Session ${s}`, profile: 'codex', engine: 'codex',
      state: 'working', created: '2026-11-01T00:00:00Z', usage: { model: 'gpt-6.1-sol' },
    })));
  }
  app.ws = app.workspaces[0];
  const sandbox = { ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => sandbox.activeHostID()); } },
    activeHostID: () => 'host', hostFocused: id => sandbox.activeHostID() === id, stampHost: rows => rows,
    hostViews: () => hosts || [{ id: 'host', name: 'Local', kind: 'local', online: true }],
    catalogOf: id => catalogs?.get(id) || null,
    catalogIssue: () => null, authFailed: () => false, stateText: () => '', ageText: () => '',
    workspaceLineage: (list) => { lineageCalls++; return workspaceLineage(list); },
    visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget,
    createImeGuard, bindImeGuard,
    toggleProjectPin: (proj) => { calls.push(['pin-project', proj.id]); },
    projectPinItems: (proj) => [{ label: '置顶项目', onClick: () => calls.push(['menu-pin-project', proj.id]) }],
    count: key => { counts[key] = (counts[key] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: (fn, ms) => { const id = ++nextTimer; timers.set(id, { fn, ms }); return id; }, clearTimeout: id => timers.delete(id),
    setInterval: (fn, ms) => { const id = ++nextTimer; timers.set(id, { fn, ms }); return id; }, clearInterval: id => timers.delete(id),
    storageSlot: (base, host) => `${base}:${host}`, setRunTags: noop,
    currentTerminalId: () => 'term-0-0', terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: ws => ws.id === app.wsId, workspaceSettling: () => false,
    openTerminal: async (id, options) => { calls.push(['open', id, options.ws]); return true; },
    focusPaths: ws => ws.roots.map(root => root.path), opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: ws => (ws.status ? dom.document.createElement('span') : null),
    workspaceStatusLabel: st => st,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, bgTasks: () => [], ...taskModel, awayTip: noop, shortcutOf: () => '',
    apiFor: () => ({ allTerminals: async () => [] }),
    openFocusPicker: noop, repoHintFolders, repoHintText, ...deps,
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(script(read('util.js')) + '\n' + script(statusSource) + '\n' + script(read('sidebar.js')) + `
    this.fixture = {
      init: () => { const node = h('aside'); document.body.append(node); initSidebar(node, { pick: (...args) => calls.push(args) }); },
      render, getTree: () => treeEl, getSearch: () => searchEl, bus,
      addAgentRowExtra, refreshAgentExtras, refreshRepoHints, chooseProjectRepos, renameWorkspace,
      collapse: id => toggleWorkspace(id), toggleProj: id => toggleProject(id), setQuery: value => { q = value; render(); },
      terminals: (rows, hostID = activeHostID()) => agentTerminalCache.bound(hostID).set('all', rows),
    };
  `, Object.assign(context, { calls }), { filename: 'sidebar-render.fixture.js' });
  const fixture = sandbox.fixture;
  fixture.init();
  fixture.render();
  const reset = () => { created = 0; lineageCalls = 0; removed.length = 0; for (const key of Object.keys(counts)) delete counts[key]; };
  return { ...dom, ...fixture, app, counts, calls, timers, removed, reset,
    get created() { return created; },
    get lineageCalls() { return lineageCalls; },
    row: terminal => fixture.getTree().querySelector(`[data-id="agent:${terminal}"]`),
    card: ws => fixture.getTree().querySelector(`[data-ws-card="${ws}"]`),
  };
}

test('one fresh agent index per host serves counts, mark seen and workspace rows', () => {
  const snapshots = [];
  const p = page({ workspaces: 1, sessions: 1, deps: {
    sidebarAgentIndex(...args) {
      const result = model.sidebarAgentIndex(...args);
      snapshots.push(result);
      return result;
    },
  } });
  snapshots.length = 0;
  const agent = p.app.agentsByWs.get('w0')[0];
  Object.assign(agent, { state: 'done', unread: true, stateStartedAt: '2026-12-08T11:55:00Z' });
  p.render();
  assert.equal(snapshots.length, 1);
  assert.deepEqual(snapshots[0].unseenCards, [agent]);
  agent.unread = false;
  p.render();
  assert.equal(snapshots.length, 2);
  assert.equal(snapshots[1].counts.unseen, 0);
  assert.deepEqual(snapshots[1].unseenCards, []);
});

test('mark seen keeps a background terminal fallback bound to its own host before summaries arrive', async () => {
  const requests = [], snapshots = [];
  const p = page({ workspaces: 1, sessions: 1,
    hosts: [
      { id: 'host', name: 'Local', kind: 'local', online: true },
      { id: 'remote-b', name: 'Remote', kind: 'remote', online: true },
    ],
    catalogs: new Map([['remote-b', {
      projects: [{ id: 'p', name: 'Remote Project', path: '/remote', hostID: 'remote-b' }],
      workspaces: [{ id: 'w0', name: 'Remote Workspace', projectId: 'p', path: '/remote/w0', roots: [], hostID: 'remote-b' }],
    }]]),
    deps: {
      sidebarAgentIndex(...args) {
        const index = model.sidebarAgentIndex(...args);
        snapshots.push(index);
        return index;
      },
      unseenIn: (cards, opts) => unseenOf(cards, (_run, card) => card, Date.now(), opts?.match),
      markSeen: (cards, opts) => markAllSeen(cards, {
        live: (_run, card) => card,
        seen: async (run, card) => { requests.push([card.hostID || 'host', run]); },
        emit: noop, say: noop, match: opts?.match,
        onMarked: items => p.bus.emit('seen-marked', { items }),
      }),
    },
  });
  await Promise.resolve();
  const local = p.app.agentsByWs.get('w0')[0];
  const at = new Date(Date.now() - 60e3).toISOString();
  Object.assign(local, { state: 'done', unread: true, stateStartedAt: at, reply: 'Local reply' });
  // The real terminal response stamps its outer record; embedded Agent
  // metadata has no hostID, and may share both run and terminal IDs.
  const remote = { id: local.terminal, ws: 'w0', hostID: 'remote-b', alive: true,
    agent: { run: local.run, title: 'Remote session', state: 'done', unread: true,
      stateStartedAt: at, reply: 'Remote reply' } };
  p.terminals([remote], 'remote-b');
  snapshots.length = 0;
  p.render();
  assert.equal(snapshots.length, 2, 'each host builds exactly one shared render index');
  assert.equal(snapshots.reduce((n, index) => n + index.counts.unseen, 0), 2);
  const remoteRow = p.getTree().querySelector('[data-ws-card-host="remote-b"] .agent-row');
  assert.match(remoteRow.getAttribute('title'), /Remote reply/);
  assert.doesNotMatch(remoteRow.getAttribute('title'), /Local reply/);
  assert.equal(p.document.body.querySelector('.sb-agent-seen-count').textContent, '2 个完成未看');
  p.document.body.querySelector('.sb-agent-seen-btn').click();
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(requests, [['host', local.run], ['remote-b', local.run]]);
  assert.equal(local.unread, false);
  assert.equal(remote.agent.unread, false, 'seen-marked updates the background terminal cache');
  p.render();
  assert.equal(p.document.body.querySelector('[data-filter="unseen"] .sb-agent-filter-count').textContent, '');
  assert.equal(p.document.body.querySelector('.sb-agent-seen-bar').hidden, true);
});

test('one session update builds only its workspace, preserving unrelated rows and listeners', () => {
  const costs = [];
  for (const workspaces of [4, 32]) {
    const p = page({ workspaces });
    const unrelated = p.row('term-1-2'), indicator = unrelated.querySelector('.st');
    unrelated.focus();
    const listeners = unrelated.listeners.get('click').length;
    p.reset();
    p.app.agentsByWs.get('w0')[0].state = 'waiting';
    p.render();
    costs.push({ created: p.created, detached: p.removed.length, swapped: p.counts['patch.swapped'] || 0, moved: p.counts['patch.moved'] || 0 });
    assert.equal(p.row('term-1-2'), unrelated);
    assert.equal(p.document.activeElement, unrelated);
    assert.equal(unrelated.querySelector('.st'), indicator);
    assert.equal(unrelated.listeners.get('click').length, listeners);
    assert.match(unrelated.getAttribute('aria-label'), /codex/i);
    assert.match(p.row('term-0-0').getAttribute('aria-label'), /等你回答/);
  }
  console.log('sidebar one-session element allocations:', JSON.stringify(costs));
  assert.deepEqual(costs[1], costs[0], 'one session update must not allocate DOM for unrelated workspaces');
});

test('one session update does not rebuild its unchanged sibling sessions', () => {
  const costs = [];
  for (const sessions of [6, 192]) {
    const p = page({ workspaces: 1, sessions });
    const sibling = p.row('term-0-1');
    sibling.focus(); p.reset();
    p.app.agentsByWs.get('w0')[0].state = 'waiting';
    p.render(); costs.push({ created: p.created, detached: p.removed.length, swapped: p.counts['patch.swapped'] || 0, moved: p.counts['patch.moved'] || 0 });
    assert.equal(p.row('term-0-1'), sibling);
    assert.equal(p.removed.includes(sibling), false, 'unchanged sessions must stay attached during construction and patching');
    assert.equal(p.document.activeElement, sibling);
  }
  console.log('sidebar sibling-session element allocations:', JSON.stringify(costs));
  assert.deepEqual(costs[1], costs[0], 'one session update must not allocate DOM for unchanged sibling sessions');
});

test('identical snapshots allocate no rows and collapse survives unrelated session updates', () => {
  const p = page();
  p.collapse('w1');
  const toggle = p.card('w1').querySelector('.ws-agents-toggle');
  toggle.focus();
  p.reset(); p.render();
  assert.equal(p.created, 0);
  p.app.agentsByWs.get('w0')[0].state = 'waiting';
  p.render();
  assert.equal(p.card('w1').querySelector('.ws-agents-toggle'), toggle);
  assert.equal(p.document.activeElement, toggle);
  assert.equal(toggle.getAttribute('aria-expanded'), 'false');
  assert.equal(p.row('term-1-0'), null);
  p.setQuery('Session 2');
  assert.equal(p.getTree().querySelectorAll('.agent-row').length, 4, 'search reveals matching sessions in collapsed workspaces');
  p.setQuery('');
  assert.equal(p.row('term-1-2'), null, 'clearing search restores the saved collapse');
});

test('same-titled session replacement retains exact run, terminal, workspace and CLI identity', async () => {
  const p = page();
  const first = p.row('term-0-0'), unrelated = p.row('term-1-0');
  first.focus();
  p.app.agentsByWs.get('w0')[0] = { ...p.app.agentsByWs.get('w0')[0], run: 'replacement', engine: 'claude', profile: 'claude' };
  p.render();
  const replaced = p.row('term-0-0');
  assert.notEqual(replaced, first);
  assert.equal(p.row('term-1-0'), unrelated);
  assert.match(replaced.getAttribute('aria-label'), /claude/i);
  assert.equal(p.document.activeElement, replaced);
  assert.equal(replaced.dataset.ws, 'w0');
  assert.deepEqual(JSON.parse(replaced._sig), [['w0', 'term-0-0', '', 'replacement']]);
  assert.equal(replaced.listeners.get('click').length, 1);
  replaced.click();
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(p.calls.map(args => Array.from(args).slice(0, 3)), [['w0', null, undefined], ['open', 'term-0-0', 'w0']]);
});

test('consecutive observations keep a single listener and prune removed workspace nodes', () => {
  const p = page(), stable = p.row('term-0-1');
  const listeners = [...p.bus.m].map(([name, handlers]) => [name, handlers.size]);
  for (let i = 0; i < 12; i++) {
    p.app.agentsByWs.set('w0', p.app.agentsByWs.get('w0').map((a, j) => ({ ...a, state: j === 0 && i % 2 === 0 ? 'waiting' : 'working', updated: `tick-${i}` })));
    p.render();
    assert.equal(p.row('term-0-1'), stable);
    assert.equal(stable.listeners.get('click').length, 1);
    assert.deepEqual([...p.bus.m].map(([name, handlers]) => [name, handlers.size]), listeners);
    p.reset(); p.render();
    assert.equal(p.created, 0, 'the next identical observation keeps the whole project');
  }
  const ws = p.app.workspaces.pop(), removed = p.card(ws.id);
  p.render();
  assert.equal(removed.isConnected, false);
  assert.equal(p.card(ws.id), null);
  p.app.workspaces.push(ws);
  p.render();
  assert.notEqual(p.card(ws.id), removed);
  assert.equal(p.row('term-3-0').listeners.get('click').length, 1);
});

test('new sessions, workspace details and sparse metadata invalidate only their card', () => {
  const p = page(), stable = p.row('term-1-0');
  p.collapse('w0');
  p.app.agentsByWs.get('w0').push({ ...p.app.agentsByWs.get('w0')[0], run: 'new-run', terminal: 'new-term', created: new Date().toISOString() });
  p.render();
  assert.ok(p.row('new-term'), 'a newly started session reveals the collapsed current workspace');
  p.app.workspaces[0].details = { notes: true, links: 2 };
  p.app.workspaces[0].roots = [{ path: '/repo' }];
  p.render();
  assert.match(p.card('w0').querySelector('.ws-detail-mark').getAttribute('title'), /有备注，2 个链接/);
  p.app.git.set('/repo', { sparse: ['src', 'docs'] });
  p.render();
  assert.equal(p.card('w0').querySelector('.ws-sparse').textContent, '部分检出：src、docs');
  assert.equal(p.row('term-1-0'), stable);
});

test('manual CLI observations preserve exact terminal identity and update their accessible CLI name', async () => {
  const p = page({ workspaces: 2, sessions: 0 });
  await Promise.resolve(); // finish the initial terminal-list observation
  const rows = [0, 1].map(w => ({ id: `manual-${w}`, ws: `w${w}`, alive: true, title: 'Same title',
    unmanaged: { engine: 'codex', state: 'working' } }));
  p.terminals(rows); p.render();
  const sibling = p.row('manual-1');
  rows[0].unmanaged = { engine: 'claude', state: 'waiting' };
  p.terminals(rows); p.render();
  const changed = p.row('manual-0');
  assert.equal(p.row('manual-1'), sibling);
  assert.match(changed.getAttribute('aria-label'), /claude/i);
  assert.match(changed.getAttribute('aria-label'), /手动启动/);
  changed.click();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(p.calls.at(-1)[1], 'manual-0');
  assert.equal(p.calls.at(-1)[2], 'w0');
});

test('a temporary press cannot leave a cached selection on the wrong session', () => {
  const p = page();
  p.dispatch(p.row('term-0-1'), 'pointerdown', { pointerType: 'mouse', button: 0 });
  assert.equal(p.row('term-0-1').getAttribute('aria-selected'), 'true');
  p.render();
  assert.equal(p.row('term-0-0').getAttribute('aria-selected'), 'true');
  assert.equal(p.row('term-0-1').getAttribute('aria-selected'), 'false');
});

test('volatile agent updates hit the W8 project cache while refreshing scheduleWordTick stuck timers', () => {
  const p = page({ workspaces: 2, sessions: 2 });
  const a0 = p.app.agentsByWs.get('w0')[0];
  a0.stateStartedAt = new Date(Date.now() - 2 * 60e3).toISOString();
  p.render();
  p.reset();
  p.timers.clear();
  // Change only volatile fields + start an open tool call nearing the stuck threshold (9m 50s ago).
  const since = new Date(Date.now() - (9 * 60e3 + 50e3)).toISOString();
  p.app.agentsByWs.set('w0', p.app.agentsByWs.get('w0').map((a, i) => (
    i === 0 ? { ...a, updated: new Date().toISOString(), activity: '运行单测', usage: { ...a.usage, in: 54321 }, busy: { tool: 'Bash', since } } : a
  )));
  p.render();
  assert.equal(p.created, 0, 'volatile telemetry must not rebuild DOM');
  assert.equal(p.counts['patch.sidebarGroupKept'], 1, 'W8 project group cache hits');
  const delays = [...p.timers.values()].map((t) => t.ms);
  assert.ok(delays.some((ms) => ms > 0 && ms <= 15000), `expected stuck timer <= 15s from fresh items on W8 hit, got ${JSON.stringify(delays)}`);
});

test('workspace and project sigs stay valid JSON and orphan unmanaged terminals count toward activity', () => {
  const p = page({ workspaces: 2, sessions: 0 });
  const card = p.card('w0');
  const wsRow = card.querySelector('.ws-row');
  const projRow = p.getTree().querySelector('.project-row');
  for (const node of [card, wsRow, projRow]) {
    assert.doesNotThrow(() => JSON.parse(node._sig), 'DOM _sig must stay valid JSON');
  }
  // An unmanaged terminal without ws (!t.ws) still contributes to workspace activity.
  p.terminals([{ id: 'orphan-1', ws: '', alive: true, unmanaged: { engine: 'codex', state: 'waiting', unread: true } }]);
  p.render();
  assert.match(p.card('w0').querySelector('.ws-row').getAttribute('aria-label'), /1 等你回答/);
});

test('scrolled-to-bottom sidebar does not jump back up when an off-screen focused row is replaced', () => {
  const p = page({ workspaces: 6, sessions: 3 });
  const tree = p.getTree();
  tree.clientHeight = 200;
  tree.scrollHeight = 900;
  tree.scrollTop = 700; // scrolled all the way to the bottom
  const topRow = p.row('term-0-0');
  const focusOpts = [];
  const origFocus = topRow.constructor.prototype.focus;
  topRow.constructor.prototype.focus = function (opts) {
    focusOpts.push(opts);
    // Simulate real browser behavior: bare focus() without preventScroll scrolls back to top (0).
    if (!opts?.preventScroll && tree.contains(this)) tree.scrollTop = 0;
    return origFocus.call(this, opts);
  };
  try {
    topRow.focus({ preventScroll: true });
    focusOpts.length = 0;
    // Simulate transient scrollHeight clamp during DOM replacement while replacing the focused top row.
    p.app.agentsByWs.get('w0')[0] = { ...p.app.agentsByWs.get('w0')[0], run: 'run-0-0-next', state: 'waiting' };
    tree.scrollTop = 640; // simulate browser clamping scrollTop if height dipped mid-patch, starting from 700 before render
    tree.scrollTop = 700;
    p.render();
    assert.equal(tree.scrollTop, 700, 'scrollTop stays pinned at bottom after background re-render');
    assert.ok(focusOpts.length >= 1 && focusOpts.every((o) => o?.preventScroll === true),
      `passive focus restore must pass preventScroll:true, got ${JSON.stringify(focusOpts)}`);
  } finally {
    topRow.constructor.prototype.focus = origFocus;
  }
});

test('pinned projects render at top with pin indicator, quick toggle button and collapsed fast-path cache', () => {
  const p = page({ workspaces: 2, sessions: 2 });
  p.app.projects = [
    { id: 'p', name: 'Alpha', path: '/alpha' },
    { id: 'p2', name: 'Beta', path: '/beta' },
    { id: 'p3', name: 'Gamma', path: '/gamma' },
  ];
  p.app.workspaces.push({ id: 'w-beta', projectId: 'p2', name: 'Beta WS', path: '/beta/w', roots: [] });
  p.app.workspaces.push({ id: 'w-gamma', projectId: 'p3', name: 'Gamma WS', path: '/gamma/w', roots: [] });
  p.app.projectLayout = { groups: [], pinnedProjects: ['p3'], pinnedWorkspaces: [] };
  p.render();
  const projRows = p.getTree().querySelectorAll('.project-row');
  assert.deepEqual(projRows.map((r) => r.dataset.id), ['project:p3', 'project:p', 'project:p2']);
  assert.ok(projRows[0].classList.contains('is-pinned'));
  assert.ok(projRows[0].querySelector('.project-pin'));
  assert.equal(projRows[1].querySelector('.project-pin'), null);
  projRows[1].querySelector('.project-pin-btn').click();
  assert.deepEqual(p.calls.at(-1), ['pin-project', 'p']);

  // Collapse p2 and verify repeated renders hit collapsed fast-path with 0 element creations.
  p.toggleProj('p2');
  p.reset();
  p.render();
  assert.equal(p.created, 0);
  assert.ok((p.counts['patch.sidebarGroupKept'] || 0) >= 3);
});

test('sidebar filter input guards CJK IME composition keys from hijacking focus or clearing query', () => {
  const p = page({ workspaces: 2, sessions: 1 });
  const search = p.getSearch();
  search.focus();
  search.value = '测试';
  p.dispatch(search, 'input');
  p.dispatch(search, 'compositionstart');
  const enterEv = p.dispatch(search, 'keydown', { key: 'Enter', isComposing: true, keyCode: 229 });
  assert.equal(enterEv.defaultPrevented, false);
  assert.equal(p.calls.length, 0, 'IME Enter must not click first row');
  const escEv = p.dispatch(search, 'keydown', { key: 'Escape', isComposing: true, keyCode: 229 });
  assert.equal(escEv.defaultPrevented, false);
  assert.equal(search.value, '测试', 'IME Escape must not wipe filter input');
  p.dispatch(search, 'compositionend');
});

test('cachedWorkspaceLineage validates object identity and isolates pinned and multi-host slots', () => {
  // 1. Replacing a workspace object with the same id/parentId/projectId updates both pinned and project rows.
  const p = page({ workspaces: 2, sessions: 0 });
  p.app.projectLayout.pinnedWorkspaces = ['w0'];
  p.render();
  assert.match(p.card('w0').querySelector('.ws-row').getAttribute('aria-label'), /Workspace 0/);
  assert.match(p.getTree().querySelector('.pinned-ws-row').getAttribute('aria-label'), /Workspace 0/);

  // Repeated render with identical object references hits both pinned and project lineage caches.
  p.reset();
  p.render();
  assert.equal(p.lineageCalls, 0, 'unchanged workspace objects reuse cached lineage for both pinned and projects');

  // Replace app.workspaces[0] with a fresh object keeping the same id/parentId/projectId.
  const prev = p.app.workspaces[0];
  p.app.workspaces = [
    { ...prev, name: 'Renamed WS', status: 'review', details: { notes: true, links: 1 }, roots: [{ path: '/repo/new' }] },
    p.app.workspaces[1],
  ];
  p.app.ws = p.app.workspaces[0];
  p.render();
  const wsRow = p.card('w0').querySelector('.ws-row');
  const pinnedRow = p.getTree().querySelector('.pinned-ws-row');
  assert.match(wsRow.getAttribute('aria-label'), /Renamed WS/, 'project row reflects replacement workspace name');
  assert.match(wsRow.getAttribute('aria-label'), /review/, 'project row reflects replacement workspace status');
  assert.ok(p.card('w0').querySelector('.ws-detail-mark'), 'project row reflects replacement workspace details');
  assert.match(pinnedRow.getAttribute('aria-label'), /Renamed WS/, 'pinned row reflects replacement workspace name');
  assert.match(pinnedRow.getAttribute('aria-label'), /review/, 'pinned row reflects replacement workspace status');

  // 2. Multi-host render: two hosts with identical workspace id/parentId/projectId never collide in lineage cache.
  const catalogs = new Map([
    ['remote-b', {
      projects: [{ id: 'p', name: 'Remote Project', path: '/remote' }],
      workspaces: [{ id: 'w0', projectId: 'p', parentId: '', name: 'Remote Host B WS', path: '/remote/w0', roots: [] }],
    }],
  ]);
  const multi = page({
    workspaces: 1, sessions: 0,
    hosts: [
      { id: 'host', name: 'Host A', kind: 'local', online: true },
      { id: 'remote-b', name: 'Host B', kind: 'remote', online: true },
    ],
    catalogs,
  });
  multi.app.workspaces = [{ id: 'w0', projectId: 'p', parentId: '', name: 'Local Host A WS', path: '/local/w0', roots: [] }];
  multi.app.ws = multi.app.workspaces[0];
  multi.render();
  const hostACard = multi.getTree().querySelector('[data-ws-card-host="host"][data-ws-card="w0"]');
  const hostBCard = multi.getTree().querySelector('[data-ws-card-host="remote-b"][data-ws-card="w0"]');
  assert.ok(hostACard && hostBCard);
  assert.match(hostACard.querySelector('.ws-row').getAttribute('aria-label'), /Local Host A WS/);
  assert.match(hostBCard.querySelector('.ws-row').getAttribute('aria-label'), /Remote Host B WS/);
  // Unchanged multi-host re-render hits both host slots without cross-host thrashing.
  multi.reset();
  multi.render();
  assert.equal(multi.lineageCalls, 0, 'multi-host lineage caches stay warm across both hosts');
});

test('navExtras passes workspace id into callbacks, appends badge nodes to sidebar agent rows, and invalidates row cache on changes', () => {
  const p = page({ workspaces: 2, sessions: 2 });
  // Remove explicit a.ws from one agent so ws.id fallback is also exercised.
  delete p.app.agentsByWs.get('w0')[0].ws;
  const seenWs = [];
  let activeBadge = '展开浏览器';
  p.addAgentRowExtra((a) => {
    seenWs.push([a.run, a.ws]);
    if (a.ws !== 'w0' || a.run !== 'run-0-0' || !activeBadge) return null;
    const btn = p.document.createElement('button');
    btn.classList.add('bw-busy');
    btn.textContent = activeBadge;
    return { node: btn, label: activeBadge };
  }, { nav: true });

  p.render();
  const row0 = p.row('term-0-0');
  const row1 = p.row('term-1-0');
  assert.ok(seenWs.some(([run, ws]) => run === 'run-0-0' && ws === 'w0'), 'navExtras receives fallback ws.id');
  assert.ok(seenWs.some(([run, ws]) => run === 'run-1-0' && ws === 'w1'), 'navExtras receives workspace id for other workspaces');
  const badge = row0.querySelector('.bw-busy');
  assert.ok(badge, 'agentRowEl appends navExtras badge DOM node');
  assert.equal(badge.textContent, '展开浏览器');
  assert.equal(row1.querySelector('.bw-busy'), null, 'workspace guard prevents leaking badge to other workspaces');

  // Changing the navExtra label invalidates cache and updates the row DOM.
  activeBadge = '正在用浏览器';
  p.render();
  assert.equal(p.row('term-0-0').querySelector('.bw-busy')?.textContent, '正在用浏览器');

  // Clearing the navExtra removes the badge DOM node.
  activeBadge = '';
  p.render();
  assert.equal(p.row('term-0-0').querySelector('.bw-busy'), null);

  // refreshAgentExtras emits agent-extras for open activity lists.
  let extraEvents = 0;
  p.bus.on('agent-extras', () => { extraEvents++; });
  p.refreshAgentExtras();
  assert.equal(extraEvents, 1);
});

test('navExtras runs on unmanaged terminal rows, renders badges, and invalidates row cache on changes', () => {
  const p = page({ workspaces: 1, sessions: 1 });
  p.terminals([
    {
      id: 'term-u1', ws: 'w0', alive: true, title: 'manual session', created: '2026-11-02T00:00:00Z',
      unmanaged: { engine: 'claude', name: 'Claude Code', state: 'working', stateText: '未托管 · 运行中', title: 'manual session' },
    },
  ]);
  const seen = [];
  let badgeText = '浏览器 · 2';
  let badgeLabel = '展开浏览器 (2)';
  p.addAgentRowExtra((a) => {
    seen.push({ run: a.run, terminal: a.terminal, unmanaged: a.unmanaged, ws: a.ws });
    if (a.run || a.terminal !== 'term-u1' || !badgeText) return null;
    const btn = p.document.createElement('button');
    btn.classList.add('bw-busy');
    btn.textContent = badgeText;
    return { node: btn, label: badgeLabel };
  }, { nav: true });

  p.render();
  assert.ok(seen.some((s) => s.run === '' && s.terminal === 'term-u1' && s.unmanaged === true && s.ws === 'w0'), 'navExtras receives unmanaged terminal descriptor');
  const row = p.row('term-u1');
  assert.ok(row, 'unmanaged row is rendered');
  assert.equal(row.querySelector('.bw-busy')?.textContent, '浏览器 · 2');

  badgeText = '浏览器';
  badgeLabel = '正在用浏览器';
  p.render();
  assert.equal(p.row('term-u1').querySelector('.bw-busy')?.textContent, '浏览器');

  badgeText = '';
  badgeLabel = '';
  p.render();
  assert.equal(p.row('term-u1').querySelector('.bw-busy'), null);
});

test('100% cache-hit render skips querySelectorAll(.t-row) and hidden collapsed descendants while preserving mutations, navExtras, justStarted, and word ticks', () => {
  // Set up parent w0 with collapsed child w1 (which has 3 sessions) and sibling w2.
  const p = page({ workspaces: 3, sessions: 3 });
  p.app.workspaces[1].parentId = 'w0';
  p.app.workspaces[2].parentId = '';
  p.render();

  // Spy on querySelectorAll('.t-row') across all nodes in tree.
  let tRowScans = 0;
  const origQSA = p.Node.prototype.querySelectorAll;
  p.Node.prototype.querySelectorAll = function (sel) {
    if (sel === '.t-row') tRowScans++;
    return origQSA.call(this, sel);
  };
  const extraSeenWs = [];
  p.addAgentRowExtra((a) => { extraSeenWs.push([a.ws, a.run]); return null; }, { nav: true });

  try {
    // 1. 100% cache-hit render skips querySelectorAll('.t-row') and preserves roving tabIndex.
    const row0 = p.row('term-0-0');
    row0.focus();
    p.render(); // warm tabStopRow after adding navExtra
    tRowScans = 0;
    p.reset();
    p.render();
    assert.equal(p.created, 0);
    assert.equal(tRowScans, 0, '100% cache-hit render skips querySelectorAll(.t-row)');
    assert.equal(row0.tabIndex, 0, 'roving tab stop stays on focused row');

    // 2. Collapsing parent w0 skips navExtras on w0 (collapsed) and skips hidden descendant w1 completely!
    p.collapse('w0');
    assert.equal(p.card('w1'), null, 'child w1 is hidden under collapsed parent w0');
    extraSeenWs.length = 0;
    tRowScans = 0;
    p.reset();
    p.render();
    assert.equal(tRowScans, 0, 'unchanged render with collapsed parent skips querySelectorAll(.t-row)');
    assert.equal(extraSeenWs.some(([ws]) => ws === 'w0'), false, 'collapsed workspace skips navExtras when !agentOpen');
    assert.equal(extraSeenWs.some(([ws]) => ws === 'w1'), false, 'hidden collapsed-parent descendant skips agentItems/navExtras');
    assert.equal(extraSeenWs.some(([ws]) => ws === 'w2'), true, 'visible expanded workspace still runs navExtras');

    // 3. Hidden descendant w1 transitioning to waiting STILL updates project summary badge (all-member summary in headKey).
    p.app.agentsByWs.get('w1')[0].state = 'waiting';
    p.render();
    assert.match(p.getTree().querySelector('.project-row').getAttribute('aria-label'), /1 等你回答/, 'hidden descendant activity updates project summary');

    // 4. justStarted on collapsed current workspace w0 auto-expands w0 AND reveals its child w1!
    p.app.agentsByWs.get('w0').push({
      ...p.app.agentsByWs.get('w0')[0],
      run: 'run-0-fresh', terminal: 'term-0-fresh', created: new Date().toISOString(),
    });
    p.render();
    assert.ok(p.row('term-0-fresh'), 'justStarted auto-expands collapsed current workspace');
    assert.ok(p.card('w1'), 'auto-expanding parent w0 also re-computes visibleLineage to reveal child w1');

    // 5. In-place card mutation still invalidates and scheduleWordTick still arms exact timer on cache hit.
    p.timers.clear();
    const a2 = p.app.agentsByWs.get('w2')[0];
    a2.stateStartedAt = new Date(Date.now() - 2 * 60e3).toISOString();
    a2.busy = { tool: 'Bash', since: new Date(Date.now() - (9 * 60e3 + 50e3)).toISOString() };
    p.render();
    p.reset();
    p.timers.clear();
    p.render();
    assert.equal(p.created, 0);
    const delays = [...p.timers.values()].map((t) => t.ms);
    assert.ok(delays.some((ms) => ms > 0 && ms <= 15000), `word tick remains armed on 100% cache hit, got ${JSON.stringify(delays)}`);
  } finally {
    p.Node.prototype.querySelectorAll = origQSA;
  }
});

test('multi-host toggleWorkspace collapses remote parent workspace independently without affecting focused host colliding ID', () => {
  const catalogs = new Map([
    ['remote-b', {
      projects: [{ id: 'p', name: 'Remote Project', path: '/remote' }],
      workspaces: [
        { id: 'w0', projectId: 'p', parentId: '', name: 'Remote Parent', path: '/remote/w0', roots: [] },
        { id: 'w1', projectId: 'p', parentId: 'w0', name: 'Remote Child', path: '/remote/w1', roots: [] },
      ],
    }],
  ]);
  const multi = page({
    workspaces: 2, sessions: 1,
    hosts: [
      { id: 'host', name: 'Local Host', kind: 'local', online: true },
      { id: 'remote-b', name: 'Remote Host', kind: 'remote', online: true },
    ],
    catalogs,
  });
  multi.app.workspaces[1].parentId = 'w0';
  multi.render();

  const localChild = () => multi.getTree().querySelector('[data-ws-card-host="host"][data-ws-card="w1"]');
  const remoteChild = () => multi.getTree().querySelector('[data-ws-card-host="remote-b"][data-ws-card="w1"]');
  const remoteParentRow = () => multi.getTree().querySelector('[data-ws-card-host="remote-b"][data-ws-card="w0"] .ws-row');
  const localParentRow = () => multi.getTree().querySelector('[data-ws-card-host="host"][data-ws-card="w0"] .ws-row');

  assert.ok(localChild() && remoteChild(), 'both local and remote child workspaces initially visible');
  assert.equal(remoteParentRow().getAttribute('aria-expanded'), 'true');
  assert.equal(localParentRow().getAttribute('aria-expanded'), 'true');

  // Toggle remote host's parent workspace w0 via its wired row._toggle(): ONLY remote-b collapses!
  remoteParentRow()._toggle();
  assert.equal(remoteChild(), null, 'remote child hidden after toggling remote parent w0');
  assert.ok(localChild(), 'local child with colliding parent ID w0 stays expanded');
  assert.equal(remoteParentRow().getAttribute('aria-expanded'), 'false');
  assert.equal(localParentRow().getAttribute('aria-expanded'), 'true');
  assert.deepEqual(JSON.parse(multi.storage.getItem('loom.sidebar.workspaces.collapsed:remote-b')), ['w0']);
  assert.equal(multi.storage.getItem('loom.sidebar.workspaces.collapsed:host'), null, 'focused host collapsed storage untouched');

  // Expanding remote parent w0 restores remote child.
  remoteParentRow()._toggle();
  assert.ok(remoteChild(), 'remote child restored after second toggle');
  assert.deepEqual(JSON.parse(multi.storage.getItem('loom.sidebar.workspaces.collapsed:remote-b')), []);
});

test('self-notes.js caches parsed notes by raw localStorage string and invalidates on save and storage events', () => {
  const selfNotesSrc = read('self-notes.js');
  const modelSrc = read('self-notes-model.js');
  let raw = JSON.stringify({ v: 1, agents: { 'r1': { text: 'remember me', at: 1 } }, tasks: {} });
  let parseCount = 0;
  let storageHandler = null;
  const navFns = [];
  const localStorage = {
    getItem: (k) => (k === 'loom.selfNotes' ? raw : null),
    setItem: (k, v) => { if (k === 'loom.selfNotes') raw = v; },
  };
  const store = {
    get: (k, def) => {
      const s = localStorage.getItem(k);
      if (s == null) return def;
      parseCount++;
      return JSON.parse(s);
    },
    set: (k, v) => { localStorage.setItem(k, JSON.stringify(v)); return true; },
    reject() {},
  };
  const ctx = vm.createContext({
    localStorage,
    store,
    window: { addEventListener: (ev, fn) => { if (ev === 'storage') storageHandler = fn; } },
    h: (_sel, attrs) => ({ attrs }),
    icon: () => null,
    bus: { on() {}, emit() {} },
    toast() {},
    promptDialog: async () => null,
    app: { workspaces: [] },
    addAgentRowExtra: (fn) => navFns.push(fn),
    extendSidebar() {},
    renderSoon() {},
  });
  vm.runInContext(
    script(modelSrc).replace('function readNotes(', 'function readStored(') + '\n'
    + script(selfNotesSrc)
    + '\nthis.__save = save; this.__readNotes = readNotes;',
    ctx,
  );
  assert.equal(navFns.length, 1);
  // 100 repeated navExtra reads with unchanged localStorage raw string perform only 1 JSON.parse.
  for (let i = 0; i < 100; i++) {
    const res = navFns[0]({ run: 'r1', title: 'Agent' });
    assert.equal(res?.label, '留言：remember me');
  }
  assert.equal(parseCount, 1, '100 reads against unchanged raw localStorage string parse only once');

  // save() invalidates cache so next read sees the new note immediately.
  ctx.__save({ v: 1, agents: { r1: { text: 'updated note', at: 2 } }, tasks: {} });
  assert.equal(navFns[0]({ run: 'r1', title: 'Agent' })?.label, '留言：updated note');
  assert.equal(parseCount, 2);
  // Subsequent reads hit cache again.
  for (let i = 0; i < 20; i++) assert.equal(navFns[0]({ run: 'r1', title: 'Agent' })?.label, '留言：updated note');
  assert.equal(parseCount, 2);

  // External tab change + storage event invalidates cache and picks up the new note.
  raw = JSON.stringify({ v: 1, agents: { r1: { text: 'from other tab', at: 3 } }, tasks: {} });
  storageHandler({ key: 'loom.selfNotes' });
  assert.equal(navFns[0]({ run: 'r1', title: 'Agent' })?.label, '留言：from other tab');
  assert.equal(parseCount, 3);
});

test('delayed repository hints and dismissals belong to the originating host', async () => {
  let host = 'local';
  const local = Promise.withResolvers();
  const p = page({ workspaces: 1, deps: {
    activeHostID: () => host,
    hostViews: () => [{ id: host, name: host, online: true }],
    apiFor: id => ({ browse: () => id === 'local' ? local.promise : { repos: [{ path: '/repo/other' }] } }),
  } });
  p.app.projects[0].roots = [{ path: '/repo', kind: 'folder' }];
  const pending = p.refreshRepoHints();
  host = 'other';
  await p.refreshRepoHints();
  local.resolve({ repos: [{ path: '/repo/local' }] });
  await pending;
  const hint = () => p.getTree().querySelector('.project-repo-hint');
  p.render();
  assert.equal(hint().getAttribute('title'), '/repo/other');
  hint().querySelectorAll('button').at(-1).click();
  assert.equal(hint(), null);
  host = 'local';
  p.render();
  assert.equal(hint().getAttribute('title'), '/repo/local');
  host = 'other';
  p.render();
  assert.equal(hint(), null);
});

test('a host change during folder selection cannot mix either the write or the existing focus paths', async () => {
  let host = 'original';
  const picker = Promise.withResolvers(), calls = [];
  const p = page({ workspaces: 1, deps: {
    activeHostID: () => host,
    hostViews: () => [{ id: host, name: host, online: true }],
    pickFolder: ({ hostID }) => { calls.push(['pick', hostID]); return picker.promise; },
    apiFor: id => ({
      addProjectRoots: async (pid, paths) => { calls.push(['add', id, pid, ...paths]); return { selectedRoots: paths }; },
      workspaces: async () => [{ id: 'w0', projectId: 'p', roots: [{ path: '/repo' }, { path: '/original' }] }],
      updateWorkspace: async (ws, { focus }) => calls.push(['focus', id, ws, ...focus]),
    }),
    toast: noop, toastError: (_msg, err) => { throw err; },
  } });
  const pending = p.chooseProjectRepos({ id: 'p', name: 'same', roots: [{ path: '/repo', kind: 'folder' }] });
  host = 'other';
  p.app.workspaces[0].roots = [{ path: '/repo' }, { path: '/foreign' }];
  picker.resolve(['/repo/new']);
  await pending;
  assert.deepEqual(calls, [['pick', 'original'], ['add', 'original', 'p', '/repo/new'],
    ['focus', 'original', 'w0', '/repo', '/original', '/repo/new']]);
});

function assertSingleLineRow(row, mode = '') {
  assert.equal(row.querySelector('.agent-main'), null, `${mode}: no multi-line wrapper`);
  assert.equal(row.querySelector('.agent-hint'), null, `${mode}: no hint line`);
  assert.equal(row.querySelector('.agent-preview'), null, `${mode}: no preview line`);
  const title = row.querySelector(':scope > .agent-title');
  assert.ok(title, `${mode}: title is a direct child of the agent row`);
  return title;
}

test('both sidebar styles keep summaries in the tooltip and accessible name only', () => {
  const now = Date.now();
  const p = page({ workspaces: 1, sessions: 1 });
  const card = p.app.agentsByWs.get('w0')[0];
  const long = '第一行\n  第二行 ' + '已完成修复与验证。'.repeat(40);
  Object.assign(card, {
    title: '我的自定义名称', latestTitle: '修复 | 账单链路', profile: 'claude', engine: 'claude',
    state: 'done', unread: true, unreadReplies: 2, reply: long,
    stateStartedAt: new Date(now - 5 * 60e3).toISOString(), created: new Date(now - 10 * 60e3).toISOString(),
  });
  for (const mode of ['terminal', 'session']) {
    p.app.settings.workspaceMode = mode;
    p.render();
    const row = p.row('term-0-0');
    assert.ok(row, mode);
    const titleNode = assertSingleLineRow(row, mode);
    assert.match(titleNode.textContent, /我的自定义名称/, mode);
    assert.doesNotMatch(row.textContent, /第一行|账单链路|条新回复|等了 5 分钟/, mode);
    for (const attr of ['title', 'aria-label']) {
      const text = row.getAttribute(attr);
      assert.match(text, /我的自定义名称/, mode);
      assert.match(text, /最近任务：修复 \| 账单链路/, mode);
      assert.match(text, /第一行 第二行 (已完成修复与验证。){8}/, mode);
      assert.match(text, /2 条新回复 · 等了 5 分钟/, mode);
    }
    assert.equal(card.unread, true, 'preview never marks the card seen');
    assert.equal(card.waitingIDs, undefined);
  }
});

test('cached rows refresh tooltip activity and unread counts without marking replies seen', () => {
  const p = page({ workspaces: 1, sessions: 1 });
  const card = p.app.agentsByWs.get('w0')[0];
  Object.assign(card, { state: 'working', unread: true, createdAt: undefined, created: '2026-11-01T00:00:00Z' });
  delete card.reply; delete card.said; delete card.activity; delete card.latestTitle; delete card.unreadReplies;
  p.render();
  let row = p.row('term-0-0');
  assertSingleLineRow(row);
  assert.ok(!row.getAttribute('title').includes('undefined'));
  assert.ok(!row.getAttribute('title').includes('最近任务：'));
  assert.ok(!row.getAttribute('title').includes('新回复'));
  assert.ok(!row.getAttribute('aria-label').includes('undefined'));

  p.reset();
  card.activity = '读取账单文件';
  p.render();
  row = p.row('term-0-0');
  assert.equal(p.created, 0, 'activity preview updates in place');
  assert.equal(p.counts['patch.sidebarGroupKept'], 1);
  assert.ok(row.getAttribute('title').includes('读取账单文件'));
  assert.ok(row.getAttribute('aria-label').includes('读取账单文件'));
  assert.ok(!row.textContent.includes('读取账单文件'), 'activity stays out of row text');
  assert.equal(card.unread, true, 'activity refresh never clears unread');

  // Focus/seen: the reply + unread reply count arrives, then reading clears the
  // unread cue; the row never mutates the card itself.
  const doneAt = new Date(Date.now() - 2 * 60e3).toISOString();
  Object.assign(card, { state: 'done', unread: true, unreadReplies: 2, reply: '本轮回复摘要', latestTitle: '修复 | 账单链路', stateStartedAt: doneAt });
  p.render();
  row = p.row('term-0-0');
  assertSingleLineRow(row);
  assert.ok(row.getAttribute('title').includes('本轮回复摘要'));
  assert.ok(row.getAttribute('title').includes('最近任务：修复 | 账单链路'));
  assert.ok(row.getAttribute('title').includes('2 条新回复 · 等了 2 分钟'));
  assert.ok(row.getAttribute('aria-label').includes('2 条新回复 · 等了 2 分钟'));
  assert.ok(!row.textContent.includes('本轮回复摘要'));
  Object.assign(card, { unread: false });
  delete card.unreadReplies;
  p.render();
  row = p.row('term-0-0');
  assert.ok(row.getAttribute('title').includes('本轮回复摘要'));
  assert.ok(row.getAttribute('title').includes('最近任务：修复 | 账单链路'));
  assert.ok(!row.getAttribute('title').includes('条新回复'));
  assert.ok(!row.getAttribute('title').includes('等了 2 分钟'));
  assert.ok(!row.getAttribute('aria-label').includes('条新回复'));
  assert.equal(card.unread, false);
});

test('workspace rename keeps live tooltips and closed sessions leave the row index', () => {
  const p = page({ workspaces: 1, sessions: 2, deps: { CSS: { escape: String } } });
  p.Node.prototype.select = noop;
  const sessions = p.app.agentsByWs.get('w0');
  const row = p.row('term-0-0');
  sessions[0].activity = '检查新版本';
  sessions.pop();
  p.renameWorkspace(p.app.ws);
  assert.ok(p.getTree().querySelector('.ws-rename'));
  assert.equal(p.row('term-0-0'), row);
  assert.match(row.getAttribute('title'), /检查新版本/);
  assert.doesNotMatch(row.textContent, /检查新版本/);
  assert.equal(p.row('term-0-1'), null);
  assert.deepEqual([...p.card('w0')._agentRows.values()], [row]);
});

test('same-id card from another host never leaks its preview into this host sidebar', () => {
  const p = page({ workspaces: 1, sessions: 1 });
  const card = p.app.agentsByWs.get('w0')[0];
  Object.assign(card, {
    hostID: 'remote-b', state: 'done', unread: true, unreadReplies: 2,
    reply: '其他主机的秘密回复', latestTitle: '其他主机任务', created: '2026-11-01T00:00:00Z',
  });
  p.render();
  const row = p.row('term-0-0');
  assertSingleLineRow(row);
  assert.ok(row.getAttribute('title').includes('Session 0'));
  assert.match(row.getAttribute('title'), /codex/i);
  assert.ok(row.getAttribute('title').includes('gpt-6.1-sol'));
  assert.ok(!row.getAttribute('title').includes('其他主机的秘密回复'));
  assert.ok(!row.getAttribute('title').includes('其他主机任务'));
  assert.ok(!row.getAttribute('title').includes('条新回复'));
  assert.ok(!row.getAttribute('aria-label').includes('其他主机的秘密回复'));
  assert.ok(!row.getAttribute('aria-label').includes('其他主机任务'));
  assert.ok(!row.textContent.includes('其他主机的秘密回复'));
});

test('sidebar search finds trusted latest tasks, refreshes rotated hits, and keeps no-query refreshes in place', () => {
  const p = page({ workspaces: 1, sessions: 2 });
  const [a, b] = p.app.agentsByWs.get('w0');
  Object.assign(a, { title: '自定义 A', latestTitle: '修复 | 账单链路…', state: 'done', reply: '秘密回复词' });
  Object.assign(b, { title: '自定义 B', latestTitle: 'Feature | Export Billing', state: 'done' });
  p.render();

  p.setQuery(' 账单链路 ');
  const rowA = p.row('term-0-0');
  assert.ok(rowA);
  assert.equal(p.row('term-0-1'), null);
  const title = assertSingleLineRow(rowA);
  assert.match(title.textContent, /自定义 A/);
  assert.match(rowA.getAttribute('title'), /最近任务：修复 \| 账单链路/);
  assert.match(rowA.getAttribute('aria-label'), /最近任务：修复 \| 账单链路/);
  assert.ok(!rowA.textContent.includes('账单链路'), 'latest task stays in the tooltip only');

  p.setQuery('秘密回复');
  assert.equal(p.row('term-0-0'), null, 'reply text does not match');
  p.setQuery('  export billing ');
  assert.equal(p.row('term-0-0'), null);
  assert.ok(p.row('term-0-1'), 'English latest task matches case-insensitively');

  // Same query, same session set and same hit count, but the hit moves to
  // another session: the cached workspace must not keep the old row.
  p.setQuery('账单链路');
  assert.ok(p.row('term-0-0'));
  assert.equal(p.row('term-0-1'), null);
  a.latestTitle = '另一个任务';
  b.latestTitle = '修复 | 账单链路';
  p.reset();
  p.setQuery('账单链路');
  assert.equal(p.row('term-0-0'), null);
  const rotated = p.row('term-0-1');
  assert.ok(rotated, 'rotated latest-task hit is drawn');
  assert.match(assertSingleLineRow(rotated).textContent, /自定义 B/);

  // Ordinary no-query activity/latest-task refreshes still update in place.
  p.setQuery('');
  const kept = p.row('term-0-0');
  assert.ok(kept);
  p.reset();
  a.activity = '读取账单文件';
  a.latestTitle = '新任务';
  p.render();
  assert.equal(p.created, 0, 'no-query activity refresh allocates no rows');
  assert.equal(p.row('term-0-0'), kept);
  assert.match(kept.getAttribute('title'), /最近任务：新任务/);
});

test('sidebar search never matches a same-id latest task from another host', () => {
  const p = page({ workspaces: 1, sessions: 1 });
  const card = p.app.agentsByWs.get('w0')[0];
  Object.assign(card, { title: '本机会话', hostID: 'remote-b', latestTitle: '其他主机的最近任务' });
  p.render();
  p.setQuery('其他主机');
  assert.equal(p.row('term-0-0'), null);
  p.setQuery('本机');
  assert.ok(p.row('term-0-0'), 'ordinary title matching still works');
  assert.ok(!p.row('term-0-0').getAttribute('title').includes('其他主机'));

  // Before the summary arrives the terminal itself owns the host stamp.
  p.terminals([{ id: 'early', ws: 'w0', alive: true, hostID: 'remote-b',
    agent: { run: 'embedded', title: '等待摘要', latestTitle: '其他主机的最近任务' } }]);
  p.setQuery('其他主机');
  assert.equal(p.row('early'), null);
});
