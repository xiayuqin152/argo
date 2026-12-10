import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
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
import { askText, unmanagedAgents } from '../../js/manual-agents.js';
import { captureFocusTarget, findFocusTarget } from '../../js/focus.js';
import { sparseRoots, sparseLabel, sparseTitle } from '../../js/sparse-model.js';
import { hasDetails, detailsText } from '../../js/workspace-notes-model.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { unseenOf, markAllSeen } from '../../js/seen-all-model.js';
import { MAX_EDITOR_TABS, MAX_EDITOR_FRAMES } from '../../js/layout-model.js';
import { appCss, lightCss, darkRoot, lightRoot, tokenTable, reader as tokenReader, mix as colorMix, ratio as contrastRatio } from './contrast-helpers.mjs';
import { createDOM } from './support/overlay-dom.mjs';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const script = (source) => source.replace(/^import [^;]*;\n/gm, '').replace(/^export \{[^\n]*\n/gm, '').replace(/^export /gm, '');
const terminalSource = read('js/terminals.js');
const statusSource = terminalSource.slice(terminalSource.indexOf('const STATUS_CLASS = {'), terminalSource.indexOf('export { statusText }'));
const noop = () => null;

function createSidebarPage({ initialStyle = null, agentsByWs = null, pinnedWorkspaces = [], pinnedProjects = [], hosts = null, projects = null, workspaces = null, markSeenImpl = null } = {}) {
  const dom = createDOM();
  if (initialStyle !== null) dom.storage.setItem(model.SIDEBAR_STYLE_KEY, initialStyle);
  const counts = {}, calls = [], markSeenCalls = [], styleEvents = [];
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

  const now = Date.now();
  const iso = (deltaMs) => new Date(now - deltaMs).toISOString();
  const defaultAgents = new Map([
    ['w0', [
      { run: 'r-work', terminal: 't-work', ws: 'w0', title: '运行中任务', profile: 'claude', engine: 'claude', state: 'working', stateStartedAt: iso(5 * 60e3), created: iso(10 * 60e3), usage: { model: 'claude-sonnet-4-6' } },
      { run: 'r-wait', terminal: 't-wait', ws: 'w0', title: '等你回答任务', profile: 'codex', engine: 'codex', state: 'waiting', stateText: '等你回答', unread: true, stateStartedAt: iso(2 * 60e3), created: iso(9 * 60e3), usage: {} },
    ]],
    ['w1', [
      { run: 'r-unseen', terminal: 't-unseen', ws: 'w1', title: '完成未看任务', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: iso(4 * 60e3), created: iso(8 * 60e3), usage: {} },
      { run: 'r-seen', terminal: 't-seen', ws: 'w1', title: '已看完成任务', profile: 'claude', engine: 'claude', state: 'done', unread: false, stateStartedAt: iso(3 * 3600e3), created: iso(4 * 3600e3), usage: { model: 'claude-opus-4-6' } },
      { run: 'r-err', terminal: 't-err', ws: 'w1', title: '出错任务', profile: 'codex', engine: 'codex', state: 'error', stateText: '上游出错', unread: true, stateStartedAt: iso(1 * 60e3), created: iso(7 * 60e3), usage: {} },
    ]],
  ]);
  const ws0 = { id: 'w0', projectId: 'p0', name: 'Workspace Alpha', path: '/repo/alpha', roots: [] };
  const ws1 = { id: 'w1', projectId: 'p1', name: 'Workspace Beta', path: '/repo/beta', roots: [] };
  const app = {
    wsId: (workspaces || [ws0, ws1])[0]?.id || 'w0',
    ws: (workspaces || [ws0, ws1])[0] || ws0,
    settings: { sidebarFollowOnPress: true },
    projectLayout: { groups: [], pinnedWorkspaces: [...pinnedWorkspaces], pinnedProjects: [...pinnedProjects] },
    projects: projects || [
      { id: 'p0', name: 'Project Alpha', path: '/repo/alpha' },
      { id: 'p1', name: 'Project Beta', path: '/repo/beta' },
    ],
    workspaces: workspaces || [ws0, ws1],
    agentsByWs: agentsByWs || defaultAgents,
    git: new Map(), restorePending: new Map(), ui: { ctx: 'root:/repo/alpha', selected: [] },
  };
  const liveLookup = (run) => {
    for (const list of app.agentsByWs.values()) {
      const found = list.find((x) => x.run === run);
      if (found) return found;
    }
    return null;
  };
  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => 'host'); } },
    activeHostID: () => 'host', hostFocused: () => true, stampHost: (rows) => rows,
    hostViews: () => hosts || [{ id: 'host', name: 'Local', kind: 'local', online: true }],
    catalogOf: () => null, catalogIssue: () => null, authFailed: () => false, stateText: () => '', ageText: () => '',
    ambiguousProjectNames: () => new Set(),
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget, createImeGuard, bindImeGuard,
    unseenIn: (list, opts) => unseenOf(list, liveLookup, Date.now(), opts?.match),
    markSeen: async (list, opts) => {
      markSeenCalls.push(Array.from(list, (c) => c.run));
      if (markSeenImpl) return markSeenImpl(list, opts);
      return markAllSeen(list, {
        live: liveLookup,
        seen: async () => {},
        emit: () => {},
        say: () => {},
        match: opts?.match,
      });
    },
    toggleProjectPin: noop, projectPinItems: () => [],
    count: (key) => { counts[key] = (counts[key] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: () => 1, clearTimeout: noop, setInterval: () => 1, clearInterval: noop,
    storageSlot: (base, host) => `${base}:${host}`, setRunTags: noop,
    currentTerminalId: () => 't-work', terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: (w) => w.id === app.wsId, workspaceSettling: () => false,
    openTerminal: async (id, options) => { calls.push(['open', id, options.ws]); return true; },
    focusPaths: (w) => w.roots.map((r) => r.path), opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop, workspaceStatusLabel: (st) => st,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, awayTip: noop, shortcutOf: () => '',
    externalSessionsGroup: () => dom.document.createElement('details'),
    apiFor: () => ({ allTerminals: async () => [] }),
    openFocusPicker: noop,
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(script(read('js/util.js')) + '\n' + script(statusSource) + '\n' + script(read('js/sidebar.js')) + `
    let sideNode = null;
    this.fixture = {
      init: () => {
        sideNode = h('aside#sidebar');
        document.body.append(sideNode);
        initSidebar(sideNode, { pick: (...args) => calls.push(args) });
      },
      render, bus,
      getRoot: () => sideNode,
      getTree: () => treeEl,
      getSearch: () => searchEl,
      getSidebarStyle, setSidebarStyle, toggleSidebarStyle,
      getStatusFilter, setStatusFilter,
      collapse: (id) => toggleWorkspace(id),
      toggleProj: (id) => toggleProject(id),
      setQuery: (value) => { q = value; searchEl.value = value; render(); },
    };
  `, Object.assign(context, { calls }), { filename: 'sidebar-dual-style.fixture.js' });
  const fixture = sandbox.fixture;
  fixture.bus.on('sidebar-style', (style) => styleEvents.push(style));
  fixture.init();
  fixture.render();
  const reset = () => { created = 0; for (const k of Object.keys(counts)) delete counts[k]; };
  return {
    ...dom, ...fixture, app, counts, calls, markSeenCalls, styleEvents, reset,
    get created() { return created; },
    row: (id) => fixture.getTree().querySelector(`[data-id="agent:${id}"]`),
    card: (ws) => fixture.getTree().querySelector(`[data-ws-card="${ws}"]`),
  };
}

// ---------- 1. Pure model helpers ----------

test('normalizeSidebarStyle defaults to persona and accepts classic / JSON-quoted values', () => {
  assert.equal(model.SIDEBAR_STYLE_KEY, 'argo.sidebar.style');
  assert.equal(model.normalizeSidebarStyle(null), 'persona');
  assert.equal(model.normalizeSidebarStyle(undefined), 'persona');
  assert.equal(model.normalizeSidebarStyle(''), 'persona');
  assert.equal(model.normalizeSidebarStyle('persona'), 'persona');
  assert.equal(model.normalizeSidebarStyle('classic'), 'classic');
  assert.equal(model.normalizeSidebarStyle('"classic"'), 'classic');
  assert.equal(model.normalizeSidebarStyle('unknown-theme'), 'persona');
});

test('matchesStatusFilter and summarizeSidebarCounts stay mutually consistent across all states', () => {
  const now = Date.parse('2026-12-08T12:00:00Z');
  const at = '2026-12-08T11:55:00Z';
  const agentsByWs = new Map([
    ['w0', [
      { run: 'r1', terminal: 't1', ws: 'w0', state: 'working', stateStartedAt: at },
      { run: 'r2', terminal: 't2', ws: 'w0', state: 'done', unread: true, stateStartedAt: at },
      { run: 'r3', terminal: 't3', ws: 'w0', state: 'done', unread: false, stateStartedAt: at },
      { run: 'r4', terminal: 't4', ws: 'w0', state: 'waiting', unread: true, stateStartedAt: at },
      { run: 'r5', terminal: 't5', ws: 'w0', state: 'error', unread: true, stateStartedAt: at },
      { run: 'r6', terminal: 't6', ws: 'w0', state: 'done', unread: true, endsAsking: '需要继续吗？', stateStartedAt: at },
      { run: 'r7', terminal: 't7', ws: 'w0', state: 'done', unread: false, backgroundCommands: 2, stateStartedAt: at },
    ]],
  ]);
  const counts = model.summarizeSidebarCounts([{ id: 'w0' }], agentsByWs, [], now);
  assert.deepEqual(counts, { unseen: 1, working: 2, attention: 3 });

  const rows = model.agentRows('w0', agentsByWs.get('w0'), [], now);
  assert.deepEqual(rows.filter((r) => model.matchesStatusFilter(r, 'unseen')).map((r) => r.run), ['r2']);
  assert.deepEqual(rows.filter((r) => model.matchesStatusFilter(r, 'working')).map((r) => r.run), ['r1', 'r7']);
  assert.deepEqual(rows.filter((r) => model.matchesStatusFilter(r, 'attention')).map((r) => r.run), ['r4', 'r5', 'r6']);
  assert.equal(rows.filter((r) => model.matchesStatusFilter(r, 'all')).length, 7);
});

test('rowTrailingSignal prioritizes urgent word > expiring cache > unseen > interrupted > quiet recency age', () => {
  assert.deepEqual(
    model.rowTrailingSignal({ word: { text: '等你回答', tone: 'waiting' }, cache: '缓存 2 分', indicator: 'unread-done', age: '5m' }),
    { text: '等你回答', tone: 'waiting' },
  );
  assert.deepEqual(
    model.rowTrailingSignal({ word: { text: '上游出错', tone: 'error' }, cache: '缓存 2 分', indicator: 'interrupted', age: '1m' }),
    { text: '上游出错', tone: 'error' },
  );
  assert.deepEqual(
    model.rowTrailingSignal({ word: null, cache: '缓存 3 分', indicator: 'unread-done', age: '5m' }),
    { text: '缓存 3 分', tone: 'cache' },
  );
  assert.deepEqual(
    model.rowTrailingSignal({ word: null, cache: '', indicator: 'unread-done', age: '4m' }),
    { text: '未看', tone: 'unseen' },
  );
  assert.deepEqual(
    model.rowTrailingSignal({ word: null, cache: '', indicator: 'interrupted', age: '12m' }),
    { text: '已中断', tone: 'interrupted' },
  );
  assert.deepEqual(
    model.rowTrailingSignal({ word: null, cache: '', indicator: 'seen', age: '2h' }),
    { text: '2h', tone: 'age' },
  );
  assert.deepEqual(
    model.rowTrailingSignal({ word: null, cache: '', age: '2h' }),
    { text: '2h', tone: 'age' },
  );
  assert.equal(model.rowTrailingSignal({ word: null, cache: '', age: '' }), null);
});

test('personaTrailingMeta distinguishes unread-done, interrupted, background, seen, idle and urgent states', () => {
  const now = Date.parse('2026-12-08T12:00:00Z');
  const ago = (ms) => new Date(now - ms).toISOString();
  const managed = [
    { run: 'r-wait', terminal: 't-wait', ws: 'w0', state: 'waiting', stateText: '等你回答', unread: true, stateStartedAt: ago(2 * 60e3), created: ago(10 * 60e3) },
    { run: 'r-err', terminal: 't-err', ws: 'w0', state: 'error', stateText: '上游出错', unread: true, stateStartedAt: ago(1 * 60e3), created: ago(10 * 60e3) },
    { run: 'r-stuck', terminal: 't-stuck', ws: 'w0', state: 'working', stateStartedAt: ago(20 * 60e3), created: ago(20 * 60e3), stuck: { suspected: true, since: ago(15 * 60e3) }, busy: { tool: 'Bash', since: ago(15 * 60e3) } },
    { run: 'r-unseen', terminal: 't-unseen', ws: 'w0', state: 'done', unread: true, stateStartedAt: ago(4 * 60e3), created: ago(10 * 60e3) },
    { run: 'r-seen', terminal: 't-seen', ws: 'w0', state: 'done', unread: false, stateStartedAt: ago(2 * 3600e3), created: ago(3 * 3600e3) },
    { run: 'r-idle', terminal: 't-idle', ws: 'w0', state: 'idle', created: ago(4 * 86400e3) },
    { run: 'r-int', terminal: 't-int', ws: 'w0', state: 'done', interrupted: true, unread: false, stateStartedAt: ago(12 * 60e3), created: ago(20 * 60e3) },
    { run: 'r-int-bg', terminal: 't-int-bg', ws: 'w0', state: 'done', interrupted: true, backgroundCommands: 2, stateStartedAt: ago(3 * 60e3), created: ago(20 * 60e3) },
    { run: 'r-unseen-bg', terminal: 't-unseen-bg', ws: 'w0', state: 'done', unread: true, backgroundCommands: 1, stateStartedAt: ago(3 * 60e3), created: ago(20 * 60e3) },
    { run: 'r-ask', terminal: 't-ask', ws: 'w0', state: 'done', unread: true, endsAsking: '要继续吗？', stateStartedAt: ago(5 * 60e3), created: ago(10 * 60e3) },
  ];
  const terms = [
    { id: 't-u-unseen', ws: 'w0', alive: true, created: ago(15 * 60e3), unmanaged: { engine: 'claude', state: 'done', unread: true, stateAt: ago(6 * 60e3) } },
    { id: 't-u-int', ws: 'w0', alive: true, created: ago(15 * 60e3), unmanaged: { engine: 'claude', state: 'interrupted', stateAt: ago(7 * 60e3) } },
  ];
  const byTerm = new Map(model.agentRows('w0', managed, terms, now).map((r) => [r.terminalId, r]));

  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-wait'), { now }), { text: '等你回答', tone: 'waiting' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-err'), { now }), { text: '上游出错', tone: 'error' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-stuck'), { now }), { text: '疑似卡住 15 分', tone: 'stuck' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-unseen'), { cache: '缓存 2 分', now }), { text: '缓存 2 分', tone: 'cache' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-unseen'), { now }), { text: '未看', tone: 'unseen' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-u-unseen'), { now }), { text: '未看', tone: 'unseen' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-int'), { now }), { text: '已中断', tone: 'interrupted' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-u-int'), { now }), { text: '已中断', tone: 'interrupted' });
  assert.equal(model.sidebarRowIndicator(byTerm.get('t-int-bg')), 'background');
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-int-bg'), { now }), { text: '3m', tone: 'age' });
  assert.equal(model.sidebarRowIndicator(byTerm.get('t-unseen-bg')), 'background');
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-unseen-bg'), { now }), { text: '3m', tone: 'age' });
  assert.equal(model.sidebarRowIndicator(byTerm.get('t-ask')), 'waiting');
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-ask'), { now }), { text: '5m', tone: 'age' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-seen'), { now }), { text: '2h', tone: 'age' });
  assert.deepEqual(model.personaTrailingMeta(byTerm.get('t-idle'), { now }), { text: '4d', tone: 'age' });
  assert.equal(model.personaTrailingMeta(null, { now }), null);
});

// ---------- 2. Dual-style toggling, persistence, and DOM parity ----------

test('dual-style sidebar defaults to persona, toggles cleanly to classic, persists to localStorage, and preserves DOM contracts', () => {
  const p = createSidebarPage();
  const root = p.getRoot();
  const toggleBtn = root.querySelector('.sb-style-toggle');
  assert.ok(toggleBtn, 'header contains style toggle button');
  assert.equal(p.getSidebarStyle(), 'persona');
  assert.equal(root.dataset.sidebarStyle, 'persona');
  assert.equal(root.dataset.multiHost, 'false');
  assert.equal(toggleBtn.querySelector('.sb-style-label').textContent, 'Persona');
  assert.equal(toggleBtn.getAttribute('aria-pressed'), 'true');
  assert.equal(p.card('w0').querySelector('.ws-agents-toggle span').textContent, '2 个 Agent');

  // Snapshot underlying treeitem DOM contracts in Persona mode.
  const treeContract = () => p.getTree().querySelectorAll('[role="treeitem"]').map((n) => ({
    id: n.dataset.id,
    ws: n.dataset.ws || '',
    kind: n.dataset.kind || '',
    lvl: n.getAttribute('aria-level'),
    selected: n.getAttribute('aria-selected'),
    label: n.getAttribute('aria-label'),
  }));
  const personaContract = treeContract();

  // Click toggle -> Classic mode.
  toggleBtn.click();
  assert.equal(p.getSidebarStyle(), 'classic');
  assert.equal(root.dataset.sidebarStyle, 'classic');
  assert.equal(p.storage.getItem(model.SIDEBAR_STYLE_KEY), 'classic');
  assert.equal(toggleBtn.querySelector('.sb-style-label').textContent, '经典');
  assert.equal(toggleBtn.getAttribute('aria-pressed'), 'false');
  assert.equal(p.card('w0').querySelector('.ws-agents-toggle span').textContent, '2 agents');
  assert.deepEqual(p.styleEvents, ['classic']);

  // Underlying treeitem DOM contracts are 100% identical in Classic and Persona!
  const classicContract = treeContract();
  assert.deepEqual(classicContract, personaContract, 'Persona and Classic expose identical treeitem DOM contracts');

  // Re-opening a fresh sidebar restores persisted 'classic' from localStorage.
  const reloaded = createSidebarPage({ initialStyle: p.storage.getItem(model.SIDEBAR_STYLE_KEY) });
  assert.equal(reloaded.getSidebarStyle(), 'classic');
  assert.equal(reloaded.getRoot().dataset.sidebarStyle, 'classic');

  // Toggle back to Persona via API.
  assert.equal(reloaded.toggleSidebarStyle(), 'persona');
  assert.equal(reloaded.storage.getItem(model.SIDEBAR_STYLE_KEY), 'persona');
  assert.equal(reloaded.getRoot().dataset.sidebarStyle, 'persona');

  // W8 cache stays hot in both modes (0 element allocations on identical re-render).
  for (const mode of ['persona', 'classic']) {
    p.setSidebarStyle(mode);
    p.reset();
    p.render();
    assert.equal(p.created, 0, `${mode}: identical re-render creates 0 DOM nodes`);
    assert.ok((p.counts['patch.sidebarGroupKept'] || 0) >= 2, `${mode}: W8 group cache hits`);
  }
});

// ---------- 3. Zero literal 'unknown' & signal-first trailing slot ----------

test('empty model renders zero literal "unknown" in both Persona and Classic, while trailing slot surfaces urgent word or recency age', () => {
  const p = createSidebarPage();
  for (const mode of ['persona', 'classic']) {
    p.setSidebarStyle(mode);
    const waitRow = p.row('t-wait');
    const unseenRow = p.row('t-unseen');
    const workRow = p.row('t-work');
    const errRow = p.row('t-err');
    const seenRow = p.row('t-seen');

    // Rows without a reported model have NO .agent-model and NO literal 'unknown'.
    assert.equal(waitRow.querySelector('.agent-model'), null, `${mode}: empty model omits .agent-model`);
    assert.equal(unseenRow.querySelector('.agent-model'), null);
    assert.equal(waitRow.textContent.includes('unknown'), false, `${mode}: no literal "unknown"`);
    assert.equal(unseenRow.textContent.includes('unknown'), false);

    // Rows with a reported model still show shortened alias with exact title.
    assert.equal(workRow.querySelector('.agent-model').textContent, 'sonnet 4.6');
    assert.equal(workRow.querySelector('.agent-model').getAttribute('title'), 'claude-sonnet-4-6');
    assert.equal(workRow.classList.contains('is-working'), true);

    // Trailing signal slot carries urgent word > unseen > interrupted > age.
    assert.equal(waitRow.querySelector('.agent-trailing').dataset.tone, 'waiting');
    assert.equal(waitRow.querySelector('.agent-trailing').textContent, '等你回答');
    assert.equal(errRow.querySelector('.agent-trailing').dataset.tone, 'error');
    assert.equal(errRow.querySelector('.agent-trailing').textContent, '上游出错');
    assert.equal(unseenRow.classList.contains('is-unread-done'), true);
    assert.equal(unseenRow.querySelector('.agent-trailing').dataset.tone, 'unseen');
    assert.equal(unseenRow.querySelector('.agent-trailing').textContent, '未看');
    assert.match(unseenRow.querySelector('.agent-trailing').getAttribute('title'), /^未看 · 4m$/);
    assert.match(unseenRow.getAttribute('title'), /状态已持续 4m/);
    assert.equal(seenRow.classList.contains('is-unread-done'), false);
    assert.equal(seenRow.querySelector('.agent-trailing').dataset.tone, 'age');
    assert.equal(seenRow.querySelector('.agent-trailing').textContent, '3h');
  }
});

test('Option C DOM renders .is-unread-done and unseen/interrupted pills, preserves quiet a11y nodes, and invalidates W8 cache on state transitions', () => {
  const now = Date.now();
  const iso = (d) => new Date(now - d).toISOString();
  const agents = new Map([
    ['w0', [
      { run: 'r-work', terminal: 't-work', ws: 'w0', title: '运行中任务', profile: 'claude', engine: 'claude', state: 'working', stateStartedAt: iso(5 * 60e3), created: iso(20 * 60e3), usage: {} },
      { run: 'r-unseen', terminal: 't-unseen', ws: 'w0', title: '完成未看任务', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: iso(4 * 60e3), created: iso(19 * 60e3), usage: {} },
      { run: 'r-seen', terminal: 't-seen', ws: 'w0', title: '已看历史任务', profile: 'claude', engine: 'claude', state: 'done', unread: false, stateStartedAt: iso(2 * 3600e3), created: iso(18 * 60e3), usage: {} },
      { run: 'r-idle', terminal: 't-idle', ws: 'w0', title: '空闲历史任务', profile: 'codex', engine: 'codex', state: 'idle', created: iso(4 * 86400e3), usage: {} },
      { run: 'r-int', terminal: 't-int', ws: 'w0', title: '手动打断任务', profile: 'codex', engine: 'codex', state: 'done', interrupted: true, stateStartedAt: iso(12 * 60e3), created: iso(17 * 60e3), usage: {} },
      { run: 'r-int-bg', terminal: 't-int-bg', ws: 'w0', title: '打断但后台仍在跑', profile: 'claude', engine: 'claude', state: 'done', interrupted: true, backgroundCommands: 2, stateStartedAt: iso(3 * 60e3), created: iso(16 * 60e3), usage: {} },
    ]],
  ]);
  const p = createSidebarPage({
    agentsByWs: agents,
    projects: [{ id: 'p0', name: 'Project Alpha', path: '/repo/alpha' }],
    workspaces: [{ id: 'w0', projectId: 'p0', name: 'Workspace Alpha', path: '/repo/alpha', roots: [] }],
  });

  // Unread-done row: .is-unread-done + filled check + 「未看」 pill with age tooltip.
  const unseenRow = p.row('t-unseen');
  assert.equal(unseenRow.classList.contains('is-unread-done'), true);
  assert.ok(unseenRow.querySelector(':scope > .st.complete.unread-done'));
  assert.equal(unseenRow.querySelector('.agent-trailing').dataset.tone, 'unseen');
  assert.equal(unseenRow.querySelector('.agent-trailing').textContent, '未看');
  assert.equal(unseenRow.querySelector('.agent-trailing').getAttribute('title'), '未看 · 4m');
  assert.match(unseenRow.getAttribute('title'), /状态已持续 4m/);

  // Interrupted row (no background commands): pause icon + 「已中断」 pill with age tooltip.
  const intRow = p.row('t-int');
  assert.equal(intRow.classList.contains('is-unread-done'), false);
  assert.ok(intRow.querySelector(':scope > .st.interrupted'));
  assert.equal(intRow.querySelector('.agent-trailing').dataset.tone, 'interrupted');
  assert.equal(intRow.querySelector('.agent-trailing').textContent, '已中断');
  assert.equal(intRow.querySelector('.agent-trailing').getAttribute('title'), '已中断 · 12m');

  // Interrupted row with active background commands stays 'background' (clock + age, NOT '已中断').
  const intBgRow = p.row('t-int-bg');
  assert.ok(intBgRow.querySelector(':scope > .st.complete'));
  assert.equal(intBgRow.querySelector('.agent-trailing').dataset.tone, 'age');
  assert.equal(intBgRow.querySelector('.agent-trailing').textContent, '3m');

  // Quiet rows preserve exact indicator DOM nodes & a11y attributes (Persona renders .st.seen as a bare mint checkmark by hiding only its outer circle, and hides .st.idle visually via opacity: 0).
  for (const [termId, cls] of [['t-seen', 'seen'], ['t-idle', 'idle']]) {
    const r = p.row(termId);
    const st = r.querySelector(`:scope > .st.${cls}`);
    assert.ok(st, `${termId} preserves .st.${cls} DOM node`);
    assert.equal(st.getAttribute('role'), 'img');
    assert.ok(st.getAttribute('aria-label'), `${termId} preserves status aria-label`);
    assert.equal(r.classList.contains('is-unread-done'), false);
    assert.equal(r.querySelector('.agent-trailing').dataset.tone, 'age');
  }

  // Selected + unread-done: single-click with sidebarFollowOnPress=false selects the row while keeping .is-unread-done and 「未看」 pill.
  p.app.settings.sidebarFollowOnPress = false;
  p.dispatch(p.row('t-unseen'), 'click', { detail: 1 });
  const selectedUnseenRow = p.row('t-unseen');
  assert.equal(selectedUnseenRow.getAttribute('aria-selected'), 'true');
  assert.equal(selectedUnseenRow.classList.contains('is-unread-done'), true);
  assert.ok(selectedUnseenRow.querySelector(':scope > .st.complete.unread-done'));
  assert.equal(selectedUnseenRow.querySelector('.agent-trailing').dataset.tone, 'unseen');
  assert.equal(selectedUnseenRow.querySelector('.agent-trailing').textContent, '未看');

  // Transition 1: unread-done -> seen while selected invalidates W8 cache immediately and clears .is-unread-done & 「未看」 pill.
  const list = p.app.agentsByWs.get('w0');
  list.find((a) => a.run === 'r-unseen').unread = false;
  p.render();
  const nowSeenRow = p.row('t-unseen');
  assert.equal(nowSeenRow.getAttribute('aria-selected'), 'true');
  assert.equal(nowSeenRow.classList.contains('is-unread-done'), false);
  assert.ok(nowSeenRow.querySelector(':scope > .st.seen'));
  assert.equal(nowSeenRow.querySelector('.agent-trailing').dataset.tone, 'age');
  assert.equal(nowSeenRow.querySelector('.agent-trailing').textContent, '4m');

  // Transition 2: working -> interrupted invalidates W8 cache immediately and shows 「已中断」 pill.
  const workCard = list.find((a) => a.run === 'r-work');
  workCard.state = 'done';
  workCard.interrupted = true;
  p.render();
  const nowIntRow = p.row('t-work');
  assert.ok(nowIntRow.querySelector(':scope > .st.interrupted'));
  assert.equal(nowIntRow.querySelector('.agent-trailing').dataset.tone, 'interrupted');
  assert.equal(nowIntRow.querySelector('.agent-trailing').textContent, '已中断');

  // Transition 3: background commands finish on interrupted row -> flips from age to 「已中断」 pill.
  list.find((a) => a.run === 'r-int-bg').backgroundCommands = 0;
  p.render();
  const nowIntBgRow = p.row('t-int-bg');
  assert.ok(nowIntBgRow.querySelector(':scope > .st.interrupted'));
  assert.equal(nowIntBgRow.querySelector('.agent-trailing').dataset.tone, 'interrupted');
  assert.equal(nowIntBgRow.querySelector('.agent-trailing').textContent, '已中断');

  // Workspace row wsStatus reflects unread-done only when an agent has indicator === 'unread-done' (not background).
  const wsPage = createSidebarPage({
    agentsByWs: new Map([['w0', [
      { run: 'r-u', terminal: 't-u', ws: 'w0', title: '完成未看', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: iso(4 * 60e3), created: iso(10 * 60e3), usage: {} },
      { run: 'r-bg', terminal: 't-bg', ws: 'w0', title: '后台命令中', profile: 'claude', engine: 'claude', state: 'done', unread: true, backgroundCommands: 1, stateStartedAt: iso(3 * 60e3), created: iso(9 * 60e3), usage: {} },
    ]]]),
    projects: [{ id: 'p0', name: 'Project Alpha', path: '/repo/alpha' }],
    workspaces: [{ id: 'w0', projectId: 'p0', name: 'Workspace Alpha', path: '/repo/alpha', roots: [] }],
  });
  assert.ok(wsPage.card('w0').querySelector('.ws-row').querySelector(':scope > .st.complete.unread-done'));
  wsPage.app.agentsByWs.get('w0').find((a) => a.run === 'r-u').unread = false;
  wsPage.render();
  assert.ok(wsPage.card('w0').querySelector('.ws-row').querySelector(':scope > .st.seen'), 'ws-row drops unread-done when only background-command done agent remains unread');

  // CSS rules: Persona uses obsidian --persona-sidebar surface, bare mint seen checks (hiding outer circle, keeping idle hidden via opacity: 0), crisp non-grey titles/logos, opaque matching .ws-row hover/selected surfaces, lifted interrupted glyph, .is-unread-done highlight (including selected + Lead badge), and unseen/interrupted pills.
  const css = read('css/app.css');
  const cssNoComments = css.replace(/\/\*[\s\S]*?\*\//g, '');
  const lightSheet = read('css/theme-light.css');
  assert.match(css, /--persona-sidebar:\s*var\(--card\);/);
  assert.match(lightSheet, /--persona-sidebar:\s*var\(--worktree-sidebar\);/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\]\s*\{[^}]*background:\s*var\(--persona-sidebar\);[^}]*--sidebar-row-surface:\s*var\(--persona-sidebar\);/);
  assert.match(css, /\.st\.seen\s*\{\s*color:\s*color-mix\(in srgb, var\(--agent-done\) 22%, var\(--muted-foreground\)\);/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row\.ws-row > \.st\.seen,\s*\n#sidebar\[data-sidebar-style="persona"\] \.t-row\.agent-row > \.st\.seen\s*\{\s*color:\s*color-mix\(in srgb, var\(--agent-done\) 56%, var\(--muted-foreground\)\);\s*\}/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row > \.st\.seen svg circle\s*\{\s*display:\s*none;\s*\}/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row > \.st\.seen svg path\s*\{[^}]*transform-box:\s*fill-box;[^}]*transform-origin:\s*center;[^}]*transform:\s*scale\(1\.45\)/);
  assert.match(cssNoComments, /(?:^|\})\s*#sidebar\[data-sidebar-style="persona"\] \.t-row\.agent-row > \.st\.idle\s*\{\s*opacity:\s*0;\s*\}/);
  assert.doesNotMatch(cssNoComments, /\.st\.seen[^{]*\{[^}]*opacity:\s*0(?:\.0+)?\s*[;}]/, '.st.seen must stay visible (bare mint check, never opacity: 0)');
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.ws-card \.ws-row\[aria-selected="true"\]\s*\{[^}]*--sidebar-row-surface:\s*color-mix\(in srgb, var\(--foreground\) 9%, var\(--persona-sidebar\)\);[^}]*background:\s*var\(--sidebar-row-surface\);/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row\.ws-row\[aria-selected="true"\] \.nm\s*\{\s*color:\s*var\(--foreground\);\s*\}/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row\.agent-row > \.logo\s*\{\s*color:\s*color-mix\(in srgb, var\(--foreground\) 84%, transparent\);\s*\}/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row\.agent-row > \.st\.interrupted\s*\{\s*color:\s*var\(--sidebar-current-muted\);\s*\}/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.ws-card > \.t-row\.agent-row\.is-unread-done\s*\{[^}]*box-shadow:\s*inset 2\.5px 0 0 var\(--agent-done\)/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.ws-card > \.t-row\.agent-row\.is-unread-done \.agent-team-entry:not\(:hover\):not\(:focus-visible\)\s*\{\s*color:\s*var\(--sidebar-current-muted\);\s*\}/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.ws-card > \.t-row\.agent-row\.is-unread-done\[aria-selected="true"\][\s\S]*?box-shadow:\s*inset 2\.5px 0 0 var\(--agent-done\)/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row\.agent-row \.agent-trailing\[data-tone="unseen"\]\s*\{[^}]*color:\s*var\(--agent-done\)/);
  assert.match(css, /#sidebar\[data-sidebar-style="persona"\] \.t-row\.agent-row \.agent-trailing\[data-tone="interrupted"\]\s*\{[^}]*color:\s*var\(--sidebar-current-muted\)/);
});

// ---------- 4. Quick status filters & transient expansion ----------

test('quick status filters narrow tree with live counts, transiently expand collapsed workspaces, and reset on re-click / Esc / classic switch', () => {
  const p = createSidebarPage({ pinnedWorkspaces: ['w1'] });
  const root = p.getRoot();
  const filterBar = root.querySelector('.sb-agent-filters');
  assert.equal(filterBar.hidden, false);

  // Collapse w1 before filtering to verify transient expansion leaves persisted collapse untouched.
  p.collapse('w1');
  assert.equal(p.row('t-unseen'), null);
  assert.deepEqual(JSON.parse(p.storage.getItem('loom.sidebar.workspaces.collapsed:host')), ['w1']);

  const pill = (id) => filterBar.querySelector(`[data-filter="${id}"]`);
  assert.equal(pill('unseen').querySelector('.sb-agent-filter-count').textContent, '1');
  assert.equal(pill('working').querySelector('.sb-agent-filter-count').textContent, '1');
  assert.equal(pill('attention').querySelector('.sb-agent-filter-count').textContent, '2');
  assert.equal(pill('pinned').querySelector('.sb-agent-filter-count').textContent, '1');

  // Click 'unseen': transiently expands collapsed w1 and shows only t-unseen.
  pill('unseen').click();
  assert.equal(p.getStatusFilter(), 'unseen');
  assert.equal(pill('unseen').getAttribute('aria-pressed'), 'true');
  assert.deepEqual(p.getTree().querySelectorAll('.agent-row').map((r) => r.dataset.id), ['agent:t-unseen']);
  assert.deepEqual(JSON.parse(p.storage.getItem('loom.sidebar.workspaces.collapsed:host')), ['w1'], 'persisted collapse state unchanged');

  // W8 cache still hits under active status filter.
  p.reset();
  p.render();
  assert.equal(p.created, 0, 'identical filtered render allocates 0 nodes');
  assert.ok((p.counts['patch.sidebarGroupKept'] || 0) >= 1);

  // Click 'attention': shows waiting (w0) and error (w1) across both workspaces.
  pill('attention').click();
  assert.deepEqual(p.getTree().querySelectorAll('.agent-row').map((r) => r.dataset.id), ['agent:t-wait', 'agent:t-err']);

  // Click 'pinned': shows only pinned workspace w1 (and no duplicate pinned jump header).
  pill('pinned').click();
  assert.equal(p.getTree().querySelector('.pinned-head'), null);
  assert.deepEqual(p.getTree().querySelectorAll('.ws-card').map((c) => c.dataset.wsCard), ['w1']);

  // Re-clicking active pill resets to 'all' and restores w1's persisted collapse.
  pill('pinned').click();
  assert.equal(p.getStatusFilter(), 'all');
  assert.equal(p.row('t-unseen'), null, 'saved collapse restored when filter resets');

  // Esc in search resets active status filter.
  pill('working').click();
  assert.equal(p.getStatusFilter(), 'working');
  p.dispatch(p.getSearch(), 'keydown', { key: 'Escape' });
  assert.equal(p.getStatusFilter(), 'all');

  // Switching to Classic resets active filter so Classic never hides rows behind hidden pills.
  pill('working').click();
  assert.equal(p.getStatusFilter(), 'working');
  p.setSidebarStyle('classic');
  assert.equal(p.getStatusFilter(), 'all');
  assert.equal(filterBar.hidden, true);
});

// ---------- 5. One-click 「全部标为已看」 ----------

test('Persona mark-all-seen bar calls markSeen on unseen-done cards only and hides once cleared', async () => {
  const p = createSidebarPage();
  const root = p.getRoot();
  const seenBar = root.querySelector('.sb-agent-seen-bar');
  const seenBtn = root.querySelector('.sb-agent-seen-btn');
  const seenCount = root.querySelector('.sb-agent-seen-count');

  assert.equal(seenBar.hidden, false);
  assert.equal(seenCount.textContent, '1 个完成未看');

  // Classic hides the bar.
  p.setSidebarStyle('classic');
  assert.equal(seenBar.hidden, true);
  p.setSidebarStyle('persona');
  assert.equal(seenBar.hidden, false);

  // Clicking 「全部标为已看」 marks ONLY r-unseen (never r-wait, r-err, or r-work).
  assert.equal(p.row('t-unseen').classList.contains('is-unread-done'), true);
  assert.equal(p.row('t-unseen').querySelector('.agent-trailing').dataset.tone, 'unseen');
  seenBtn.click();
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(p.markSeenCalls, [['r-unseen']]);
  p.render();
  assert.equal(seenBar.hidden, true, 'bar hides once all unseen-done cards are cleared');
  assert.equal(p.row('t-unseen').classList.contains('is-unread-done'), false);
  assert.equal(p.row('t-unseen').querySelector('.agent-trailing').dataset.tone, 'age');
  assert.equal(p.row('t-unseen').querySelector('.agent-trailing').textContent, '4m');
});

test('Persona 完成未看 count and 全部标为已看 stay in sync for managed done-unread agents older than 30 minutes', async () => {
  const iso = (ms) => new Date(Date.now() - ms).toISOString();
  const oldAt = iso(95 * 60e3);
  const recentAt = iso(5 * 60e3);
  const p = createSidebarPage({
    agentsByWs: new Map([
      ['w0', [
        { run: 'r-old', terminal: 't-old', ws: 'w0', title: '95分钟前完成', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: oldAt, created: iso(110 * 60e3), usage: {} },
        { run: 'r-recent', terminal: 't-recent', ws: 'w0', title: '5分钟前完成', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: recentAt, created: iso(20 * 60e3), usage: {} },
        { run: 'r-ask', terminal: 't-ask', ws: 'w0', title: '问句结尾', profile: 'claude', engine: 'claude', state: 'done', unread: true, endsAsking: '需要我继续吗？', stateStartedAt: oldAt, created: iso(100 * 60e3), usage: {} },
        { run: 'r-bg', terminal: 't-bg', ws: 'w0', title: '后台任务', profile: 'claude', engine: 'claude', state: 'done', unread: true, backgroundCommands: 1, stateStartedAt: oldAt, created: iso(99 * 60e3), usage: {} },
      ]],
    ]),
  });
  const root = p.getRoot();
  const unseenPillCount = root.querySelector('.sb-agent-filter[data-filter="unseen"] .sb-agent-filter-count');
  const seenBar = root.querySelector('.sb-agent-seen-bar');
  const seenBtn = root.querySelector('.sb-agent-seen-btn');
  const seenCount = root.querySelector('.sb-agent-seen-count');

  assert.equal(unseenPillCount.textContent, '2', 'filter pill counts both recent and >30m done-unread cards');
  assert.equal(seenBar.hidden, false, 'seen bar stays visible when >30m done-unread cards exist');
  assert.equal(seenCount.textContent, '2 个完成未看', 'seen bar count matches 完成未看 filter pill');

  seenBtn.click();
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(p.markSeenCalls, [['r-old', 'r-recent']]);
  p.render();
  assert.equal(seenBar.hidden, true, 'bar hides once both old and recent cards are marked seen');
  assert.equal(p.app.agentsByWs.get('w0').find((a) => a.run === 'r-old').unread, false, '>30m done-unread card is cleared');
  assert.equal(p.app.agentsByWs.get('w0').find((a) => a.run === 'r-recent').unread, false);
  assert.equal(p.app.agentsByWs.get('w0').find((a) => a.run === 'r-ask').unread, true, 'asking card untouched');
  assert.equal(p.app.agentsByWs.get('w0').find((a) => a.run === 'r-bg').unread, true, 'background-command card untouched');
  assert.equal(p.row('t-old').classList.contains('is-unread-done'), false);
});

// ---------- 6. Command palette, Part A relaxations & Part C chrome/tokens ----------

test('command palette registers toggleSidebarStyle and Part A/C caps & tokens match spec', () => {
  const mainSrc = read('js/main.js');
  assert.match(mainSrc, /C\('toggleSidebarStyle',\s*'切换侧边栏风格（Persona \/ 经典）'/);

  // Part A caps (backed by performance-model.js default high profile)
  assert.equal(MAX_EDITOR_TABS, 32);
  assert.equal(MAX_EDITOR_FRAMES, 24);
  const quickOpenSrc = read('js/quick-open.js');
  assert.match(quickOpenSrc, /export const LIST_TTL = performanceProfile\(DEFAULT_PERFORMANCE_MODE\)\.quickOpen\.listTtlMs;/);
  assert.match(quickOpenSrc, /export const CACHE_MAX = performanceProfile\(DEFAULT_PERFORMANCE_MODE\)\.quickOpen\.cacheMax;/);

  // Part A WebGL pressure handler: profile-driven via webglPressureBudget
  assert.match(terminalSource, /webglPool\.setMax\(webglPressureBudget\(level,\s*\{\s*mode,\s*shown\s*\}\)\);/);
  const chatCss = read('css/agent-chat.css');
  assert.match(chatCss, /\.agent-chat\s*\{[^}]*background:\s*var\(--chat-surface\);/);
  assert.match(chatCss, /\.chat-dock\s*\{[^}]*background:\s*var\(--chat-surface\);/);

  // Part C: redundant trailing .bell removed from Agent tabs carrying .st, kept only for plain-shell EX1-06 tabs (!st)
  assert.doesNotMatch(terminalSource, /isUnread \? icon\('bell', 'bell'\)/);
  assert.match(terminalSource, /isUnread && !st \? icon\('bell', 'bell'\) : null/);
  const appCss = read('css/app.css');
  const lightCss = read('css/theme-light.css');
  assert.match(appCss, /--chat-surface:\s*var\(--background\);/);
  assert.match(lightCss, /--chat-surface:\s*var\(--pane\);/);
  assert.match(appCss, /--pane-head-h:\s*32px;/);
  assert.match(appCss, /\.tab \+ \.tab:not\(\[aria-selected="true"\]\):not\(:hover\)::after/);
  // OR-008 color roles: stuck trailing badge uses --agent-working, cache uses --status-warn
  assert.match(appCss, /\.agent-trailing\[data-tone="stuck"\]\s*\{\s*color:\s*var\(--agent-working\)/);
  assert.match(appCss, /\.agent-trailing\[data-tone="cache"\]\s*\{\s*color:\s*var\(--status-warn\)/);
});

// ---------- 7. Adversarial regression tests (review audit) ----------

test('Persona pinned filter ignores stale layout IDs and preserves pinned projects with 0 workspaces', () => {
  const p = createSidebarPage({
    projects: [
      { id: 'p-empty', name: 'Empty Pinned Project', path: '/repo/empty' },
      { id: 'p-other', name: 'Unpinned Project', path: '/repo/other' },
    ],
    workspaces: [
      { id: 'w-other', projectId: 'p-other', name: 'Workspace Other', path: '/repo/other/w', roots: [] },
    ],
    agentsByWs: new Map(),
    pinnedProjects: ['p-empty', 'p-deleted-stale', 'p-empty'],
    pinnedWorkspaces: ['w-deleted-stale'],
  });
  const filterBar = p.getRoot().querySelector('.sb-agent-filters');
  const pinnedPill = filterBar.querySelector('[data-filter="pinned"]');
  assert.equal(filterBar.hidden, false);
  assert.equal(pinnedPill.querySelector('.sb-agent-filter-count').textContent, '1', 'stale and duplicate pinned IDs do not inflate count');

  pinnedPill.click();
  assert.equal(p.getStatusFilter(), 'pinned');
  const projectRows = p.getTree().querySelectorAll('.project-row').map((r) => r.dataset.id);
  assert.deepEqual(projectRows, ['project:p-empty'], 'pinned empty project stays visible under 已固定 filter');
});

test('filter bar Esc key, Classic setStatusFilter guard, and cross-tab storage sync work consistently', () => {
  const p = createSidebarPage();
  const root = p.getRoot();
  const filterBar = root.querySelector('.sb-agent-filters');
  const workingBtn = filterBar.querySelector('[data-filter="working"]');

  // Pressing Esc right after clicking a filter pill resets to all (matching button tooltip).
  workingBtn.click();
  assert.equal(p.getStatusFilter(), 'working');
  p.dispatch(workingBtn, 'keydown', { key: 'Escape' });
  assert.equal(p.getStatusFilter(), 'all');

  // setStatusFilter in Classic refuses to arm a hidden filter.
  p.setSidebarStyle('classic');
  assert.equal(p.setStatusFilter('unseen'), 'all');
  assert.equal(p.getStatusFilter(), 'all');

  // Cross-tab storage event (including localStorage.clear() key === null) syncs style & emits bus event.
  p.styleEvents.length = 0;
  p.storage.removeItem(model.SIDEBAR_STYLE_KEY); // cleared -> defaults to persona
  p.dispatch(p.window, 'storage', { key: null });
  assert.equal(p.getSidebarStyle(), 'persona');
  assert.deepEqual(p.styleEvents, ['persona']);

  p.setStatusFilter('working');
  p.storage.setItem(model.SIDEBAR_STYLE_KEY, 'classic');
  p.dispatch(p.window, 'storage', { key: model.SIDEBAR_STYLE_KEY });
  assert.equal(p.getSidebarStyle(), 'classic');
  assert.equal(p.getStatusFilter(), 'all', 'cross-tab switch to Classic clears status filter');
  assert.deepEqual(p.styleEvents, ['persona', 'classic']);
});

test('Persona mark-all-seen excludes non-sidebar/background cards and guards against rapid double-click', async () => {
  const now = Date.now();
  const iso = (d) => new Date(now - d).toISOString();
  let releaseMark;
  const markPromise = new Promise((resolve) => { releaseMark = resolve; });
  const agents = new Map([
    ['w0', [
      { run: 'r-real', terminal: 't-real', ws: 'w0', title: '可见完成未看', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: iso(2 * 60e3), created: iso(5 * 60e3) },
      { run: 'r-bg', terminal: 't-bg', ws: 'w0', title: '有后台命令', profile: 'claude', engine: 'claude', state: 'done', unread: true, backgroundCommands: 2, stateStartedAt: iso(2 * 60e3), created: iso(5 * 60e3) },
      { run: 'r-noterm', terminal: '', ws: 'w0', title: '无终端历史卡片', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: iso(2 * 60e3), created: iso(5 * 60e3) },
    ]],
    ['w-deleted', [
      { run: 'r-orphan', terminal: 't-orphan', ws: 'w-deleted', title: '已删工作区卡片', profile: 'claude', engine: 'claude', state: 'done', unread: true, stateStartedAt: iso(2 * 60e3), created: iso(5 * 60e3) },
    ]],
  ]);
  const p = createSidebarPage({
    agentsByWs: agents,
    markSeenImpl: async (list) => {
      await markPromise;
      for (const c of list) c.unread = false;
      return list.length;
    },
  });
  const root = p.getRoot();
  const seenBtn = root.querySelector('.sb-agent-seen-btn');
  const seenCount = root.querySelector('.sb-agent-seen-count');
  assert.equal(seenCount.textContent, '1 个完成未看', 'only sidebar unread-done card is counted');

  // Double-click while markSeen is in flight invokes markSeen once and disables button.
  seenBtn.click();
  assert.equal(seenBtn.disabled, true);
  seenBtn.click();
  assert.deepEqual(p.markSeenCalls, [['r-real']], 're-entrant second click ignored');
  releaseMark();
  await new Promise((r) => setImmediate(r));
  assert.equal(seenBtn.disabled, false);
});

test('Persona sidebar CSS meets WCAG AA contrast (>= 4.5:1 text, >= 3:1 focus ring & glyphs) in dark, light, and high-contrast themes', () => {
  const dark = tokenReader(darkRoot);
  const light = tokenReader(lightRoot, dark);
  const darkHcBlock = appCss.match(/@media\s*\(prefers-contrast:\s*more\)\s*\{\s*:root\s*\{([^}]*)\}/)?.[1] || '';
  const lightHcBlock = lightCss.match(/@media\s*\(prefers-contrast:\s*more\)\s*\{\s*:root\[data-theme='light'\]\s*\{([^}]*)\}/)?.[1] || '';
  const darkHc = tokenReader(darkHcBlock, dark);
  const lightHc = tokenReader(lightHcBlock, light);
  const darkTable = tokenTable(darkRoot);
  const lightTable = new Map([...darkTable, ...tokenTable(lightRoot)]);
  const resolveToken = (table, tok, name) => {
    const alias = table.get(name)?.match(/^var\(--([\w-]+)\)$/);
    return alias ? resolveToken(table, tok, alias[1]) : tok(name);
  };

  for (const [mode, tok, table] of [
    ['dark', dark, darkTable],
    ['dark+HC', darkHc, darkTable],
    ['light', light, lightTable],
    ['light+HC', lightHc, lightTable],
  ]) {
    const classicSb = tok('worktree-sidebar');
    const card = tok('card');
    const pane = tok('pane');
    const sb = resolveToken(table, tok, 'persona-sidebar');
    const fg = tok('foreground');
    const mf = tok('muted-foreground');
    const scm = tok('sidebar-current-muted');
    const ring = tok('ring');
    const isLight = mode.startsWith('light');
    const cardBase = isLight ? pane : colorMix(fg, 0.02, sb);
    const cardAct = isLight ? pane : colorMix(fg, 0.05, sb);
    const wsRowHov = isLight ? colorMix(fg, 0.04, pane) : colorMix(fg, 0.07, sb);
    const wsRowSel = isLight ? colorMix(fg, 0.07, pane) : colorMix(fg, 0.09, sb);
    const rowHov = isLight ? colorMix(fg, 0.04, pane) : colorMix(fg, 0.06, cardAct);
    const rowSel = isLight ? colorMix(fg, 0.07, pane) : colorMix(fg, 0.10, cardAct);
    const rowSelInact = isLight ? colorMix(fg, 0.07, pane) : colorMix(fg, 0.10, cardBase);
    const hostPillAct = colorMix(fg, 0.06, cardAct);
    const navBg = isLight ? pane : colorMix(fg, 0.04, sb);
    const unseenRowInact = colorMix(tok('agent-done'), 0.10, cardBase);
    const unseenRow = colorMix(tok('agent-done'), 0.10, cardAct);
    const unseenRowHov = colorMix(tok('agent-done'), 0.14, cardAct);
    const unseenRowSel = colorMix(tok('agent-done'), 0.16, cardAct);
    const unseenPillBg = colorMix(tok('agent-done'), 0.14, card);
    const interruptedPillBg = colorMix(fg, 0.07, card);
    const classicCardAct = colorMix(fg, 0.10, classicSb);
    const classicRowHov = colorMix(tok('accent'), 0.18, classicCardAct);
    const classicRowSel = colorMix(tok('accent'), 0.70, classicCardAct);
    const pillPress = isLight ? colorMix(fg, 0.08, pane) : colorMix(fg, 0.08, sb);
    const seenBg = colorMix(tok('agent-done'), 0.10, sb);
    const mintSeen = colorMix(tok('agent-done'), 0.56, mf);
    const mintSeenActive = colorMix(tok('agent-done'), 0.72, mf);

    const textPairs = [
      ['nav item on nav bg', colorMix(fg, 0.78, navBg), navBg],
      ['filter chip on sb', colorMix(fg, 0.72, sb), sb],
      ['project title on sb', colorMix(fg, 0.80, sb), sb],
      ['workspace title on base card', colorMix(fg, 0.94, cardBase), cardBase],
      ['workspace title on selected ws-row', fg, wsRowSel],
      ['host pill on active card', mf, hostPillAct],
      ['seen agent title on base card', colorMix(fg, 0.86, cardBase), cardBase],
      ['seen agent title on active card', colorMix(fg, 0.86, cardAct), cardAct],
      ['working agent title on active card', colorMix(fg, 0.95, cardAct), cardAct],
      ['working agent title-tail on active card', colorMix(fg, 0.72, cardAct), cardAct],
      ['idle agent title on active card', colorMix(fg, 0.76, cardAct), cardAct],
      ['title-tail on sb', mf, sb],
      ['title-tail on active card', mf, cardAct],
      ['trailing age on sb', mf, sb],
      ['trailing age on active card', mf, cardAct],
      ['trailing age on hover row', scm, rowHov],
      ['trailing age on selected row', scm, rowSel],
      ['trailing stuck (agent-working) on selected row', tok('agent-working'), rowSel],
      ['trailing cache (status-warn) on selected row', tok('status-warn'), rowSel],
      ['trailing waiting badge on selected row', tok('agent-question-text'), colorMix(tok('agent-question'), 0.14, rowSel)],
      ['trailing error badge on selected row', tok('agent-error-text'), colorMix(tok('agent-error'), 0.14, rowSel)],
      ['trailing unseen pill on opaque pill bg', tok('agent-done'), unseenPillBg],
      ['trailing interrupted pill on opaque pill bg', scm, interruptedPillBg],
      ['unseen row title on inactive card', fg, unseenRowInact],
      ['unseen row title on unseen row', fg, unseenRow],
      ['unseen row title on unseen hover row', fg, unseenRowHov],
      ['unseen row title on unseen selected row', fg, unseenRowSel],
      ['unseen row title-tail on unseen row', colorMix(fg, 0.75, unseenRow), unseenRow],
      ['unseen row title-tail on unseen selected row', colorMix(fg, 0.75, unseenRowSel), unseenRowSel],
      ['unseen row title-field/team-entry on unseen row', scm, unseenRow],
      ['unseen row title-field/team-entry on unseen hover row', scm, unseenRowHov],
      ['unseen row title-field/team-entry on unseen selected row', scm, unseenRowSel],
      ['filter unseen count on sb', tok('agent-done'), sb],
      ['filter pressed count (inherited fg)', fg, pillPress],
      ['seen-all button on seen bar', tok('agent-done'), seenBg],
      ['seen-all count on seen bar', mf, seenBg],
    ];
    for (const [label, a, b] of textPairs) {
      const r = contrastRatio(a, b);
      assert.ok(r >= 4.5, `${mode} ${label}: ${r.toFixed(2)} < 4.5`);
    }
    const nonTextPairs = [
      ['focus ring on active card', ring, cardAct],
      ['focus ring on hovered ws-row', ring, wsRowHov],
      ['focus ring on selected ws-row', ring, wsRowSel],
      ['focus ring on selected row', ring, rowSel],
      ['focus ring on inactive selected row', ring, rowSelInact],
      ['focus ring on pressed pill', ring, pillPress],
      ['focus ring on unseen row', ring, unseenRow],
      ['focus ring on unseen hover row', ring, unseenRowHov],
      ['focus ring on unseen selected row', ring, unseenRowSel],
      ['unread-done check & rail on unseen selected row', tok('agent-done'), unseenRowSel],
      ['unread-done filled check inner cutout on active card', cardAct, tok('agent-done')],
      ['unread-done filled check inner cutout on selected ws-row', wsRowSel, tok('agent-done')],
      ['waiting glyph on selected row', tok('agent-question'), rowSel],
      ['waiting glyph on selected ws-row', tok('agent-question'), wsRowSel],
      ['error glyph on selected row', tok('agent-error'), rowSel],
      ['working spinner on selected row', tok('agent-working'), rowSel],
      ['persona codex logo on active card', colorMix(fg, 0.84, cardAct), cardAct],
      ['persona codex logo on selected row', colorMix(fg, 0.84, rowSel), rowSel],
      ['persona mint seen check on base card', mintSeen, cardBase],
      ['persona mint seen check on active card', mintSeen, cardAct],
      ['persona mint seen check on hover row', mintSeenActive, rowHov],
      ['persona mint seen check on selected row', mintSeenActive, rowSel],
      ['persona interrupted pause glyph on active card', scm, cardAct],
      ['persona interrupted pause glyph on selected row', fg, rowSel],
      ['classic seen check on sb', colorMix(tok('agent-done'), 0.22, mf), classicSb],
      ['classic seen check on active card', colorMix(tok('agent-done'), 0.22, mf), classicCardAct],
      ['classic seen check on hover row', colorMix(tok('agent-done'), 0.34, scm), classicRowHov],
      ['classic seen check on selected row', colorMix(tok('agent-done'), 0.34, scm), classicRowSel],
    ];
    if (mode.startsWith('light')) {
      nonTextPairs.push(['light ws-row idle dot on selected ws-row', tok('agent-idle'), wsRowSel]);
    }
    for (const [label, a, b] of nonTextPairs) {
      const r = contrastRatio(a, b);
      assert.ok(r >= 3.0, `${mode} ${label}: ${r.toFixed(2)} < 3.0`);
    }
  }
});

test('vscode unloadIdle backs off on un-evictable dirty overflow instead of spinning at 0ms', async () => {
  const vscodeSrc = read('js/vscode.js');
  const start = vscodeSrc.indexOf('async function unloadIdle()');
  const end = vscodeSrc.indexOf('function markHidden(f)');
  assert.ok(start > 0 && end > start);
  const timers = [];
  const frames = new Map();
  for (let i = 0; i < 18; i++) {
    frames.set(`h|w|t${i}`, { url: `http://x/${i}`, iframe: { src: `http://x/${i}` }, wrap: { hidden: i !== 0 }, hiddenAt: i === 0 ? null : 1000 + i });
  }
  let dirtyCalls = 0;
  const ctx = vm.createContext({
    frames, shown: 'h|w|t0', closing: new Set(), reviews: new Set(), cleanUnloaded: new Set(),
    shownAt: new Map(), unloadPolicy: { idleMs: Infinity, maxHidden: 16 }, unloadTimer: 0, unloading: false,
    isLive: (f) => !!f.url && f.iframe.src !== 'about:blank',
    unloadView: () => [...frames].map(([key, f]) => ({ key, live: true, shown: key === 'h|w|t0', review: false, hiddenAt: f.hiddenAt ?? Infinity, lastShown: 0 })),
    frameDirty: async () => { dirtyCalls++; return true; }, // all dirty -> 0 evictable
    planUnload: async () => [],
    nextUnloadAt: () => Infinity,
    evict: () => { throw new Error('must not evict dirty frame'); },
    setTimeout: (fn, ms) => { timers.push({ fn, ms }); return timers.length; },
    clearTimeout: () => {},
  });
  vm.runInContext(vscodeSrc.slice(start, end) + '\nthis.run = { unloadIdle, scheduleUnload };', ctx);
  ctx.run.scheduleUnload();
  assert.equal(timers.length, 1);
  assert.equal(timers[0].ms, 0, 'initial overflow check schedules immediately');
  await ctx.run.unloadIdle();
  assert.equal(timers.length, 2);
  assert.ok(timers[1].ms >= 59000, `dirty overflow must back off instead of 0ms spin (got ${timers[1].ms}ms)`);
});

test('vscode ensureFrame exits silently without toast or orphan iframe if workspace switches during makeRoom(false)', async () => {
  const vscodeSrc = read('js/vscode.js');
  const start = vscodeSrc.indexOf('async function ensureFrame(');
  const end = vscodeSrc.indexOf('function frameOpenError(');
  assert.ok(start > 0 && end > start);
  const frames = new Map([['h|w0|existing', { url: 'http://x/0' }]]);
  const toasts = [];
  let appended = 0;
  const tab = { id: 't-new', title: 'New', context: 'root:/a', roots: ['/a'] };
  const app = { wsId: 'w0', workspaces: [{ id: 'w0', roots: [{ path: '/a' }] }], ui: { codeHidden: false } };
  const ctx = vm.createContext({
    MAX_EDITOR_TABS: 32, MAX_EDITOR_FRAMES: 1,
    frames, shown: null, app,
    hasEditor: () => true, activeHostID: () => 'h', apiFor: () => ({}), clientFor: () => ({ leaf: true }),
    allowed: () => true, frameKey: (h, w, t) => `${h}|${w}|${t.id}`,
    state: () => ({ tabs: [tab] }),
    makeRoom: async () => { app.wsId = 'w1'; return false; }, // workspace switched while awaiting room
    toast: (msg, kind) => toasts.push({ msg, kind }),
    bodyEl: { append: () => { appended++; } },
    h: () => ({ style: {} }),
  });
  vm.runInContext(vscodeSrc.slice(start, end) + '\nthis.ensureFrame = ensureFrame;', ctx);
  const res = await ctx.ensureFrame(tab, 'w0');
  assert.equal(res, null);
  assert.deepEqual(toasts, [], 'no false frame-cap toast after workspace switch');
  assert.equal(appended, 0, 'no orphan iframe mounted after workspace switch');
  assert.equal(frames.size, 1);
});

test('Persona sidebar CSS enforces monotonic 14px-per-level visual-tree alignment across depths D = 0, 1, 2', () => {
  const css = read('css/app.css');
  const rule = (selector) => {
    const escaped = selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const m = css.match(new RegExp(`^${escaped}\\s*\\{([^}]*)\\}`, 'm'));
    assert.ok(m, `missing CSS rule: ${selector}`);
    return m[1];
  };
  const evalCalc = (expr, vars) => {
    const substituted = expr.replace(/var\((--[a-z-]+),\s*([^)]+)\)/g, (_m, name, fb) => String(vars[name] ?? Number(fb)));
    const cleaned = substituted.replace(/^calc\((.*)\)$/, '$1').replace(/px/g, '');
    return vm.runInNewContext(`(${cleaned})`);
  };
  const prop = (body, name) => {
    const m = body.match(new RegExp(`(?:^|;)\\s*${name}\\s*:\\s*([^;]+)`));
    assert.ok(m, `missing property ${name} in: ${body}`);
    return m[1].trim();
  };
  const fourthOrLeft = (shorthand) => {
    // Handles 4-value shorthand (top right bottom left) with calc(...) containing spaces.
    const parts = [];
    let cur = '', depth = 0;
    for (const ch of shorthand) {
      if (ch === '(') depth++;
      else if (ch === ')') depth--;
      if (ch === ' ' && depth === 0) { if (cur) { parts.push(cur); cur = ''; } }
      else cur += ch;
    }
    if (cur) parts.push(cur);
    return parts.length === 4 ? parts[3] : (parts.length === 3 || parts.length === 2) ? parts[1] : parts[0];
  };

  const P = '#sidebar[data-sidebar-style="persona"]';
  const sbTree = rule(`${P} .sb-tree`);
  const wsCard = rule(`${P} .ws-card`);
  const wsCardActive = rule(`${P} .ws-card[data-active="true"]`);
  const projectRow = rule(`${P} .t-row.project-row`);
  const projectTw = rule(`${P} .t-row.project-row > .tw`);
  const wsRow = rule(`${P} .t-row.ws-row`);
  const wsTw = rule(`${P} .t-row.ws-row > .tw`);
  const wsNoChildrenTw = rule(`${P} .t-row.ws-row:not(.has-children) > .tw`);
  const pinnedWsRow = rule(`${P} .t-row.ws-row.pinned-ws-row`);
  const pinnedWsTw = rule(`${P} .t-row.ws-row.pinned-ws-row > .tw`);
  const wsMeta = rule(`${P} .ws-card > .ws-meta`);
  const agentRow = rule(`${P} .ws-card > .t-row.agent-row`);
  const sshDropsRow = rule(`${P} .ws-card > .t-row.ssh-drops-row`);
  const sshDropsTw = rule(`${P} .ws-card > .t-row.ssh-drops-row > .tw`);
  const agentSublist = rule(`${P} .ws-card > .agent-sublist`);

  // Structural invariants: .ws-card uses border: 0 + inset box-shadow so cardOrigin stays 12px; .ws-row > .tw is out of flex flow, hidden without .has-children, and .ssh-drops-row > .tw is hidden.
  assert.equal(prop(wsCard, 'border'), '0');
  assert.doesNotMatch(wsCardActive, /(?:^|;)\s*border(?:-(?:left|inline(?:-start)?))?(?:-(?:width|style))?\s*:/);
  assert.match(prop(wsCard, 'box-shadow'), /^inset 0 0 0 1px\b/);
  assert.match(prop(wsCardActive, 'box-shadow'), /^inset 0 0 0 1px\b/);
  assert.equal(prop(wsTw, 'position'), 'absolute');
  assert.equal(prop(wsNoChildrenTw, 'display'), 'none');
  assert.equal(prop(sshDropsTw, 'display'), 'none');
  assert.equal(prop(wsRow, 'border'), '0');
  assert.equal(prop(agentRow, 'border'), '0');
  assert.equal(prop(sshDropsRow, 'border'), '0');

  const sbTreePadL = evalCalc(fourthOrLeft(prop(sbTree, 'padding')), {});
  const wsCardPadL = evalCalc(fourthOrLeft(prop(wsCard, 'padding')), {});
  assert.equal(sbTreePadL, 8);
  assert.equal(wsCardPadL, 4);
  const cardOrigin = sbTreePadL + wsCardPadL; // 12px from #sidebar left edge

  // Level 0 Project: .project-ico and hover .tw align pixel-for-pixel at 15px (8 + 1 border + 6 pad).
  const projPadL = evalCalc(fourthOrLeft(prop(projectRow, 'padding')), { '--lvl': 0 });
  const projTwL = evalCalc(prop(projectTw, 'left'), { '--lvl': 0 });
  const projIconAbs = sbTreePadL + 1 + projPadL;
  const projTwAbs = sbTreePadL + 1 + projTwL;
  assert.equal(projIconAbs, 15);
  assert.equal(projTwAbs, projIconAbs, 'Project hover chevron aligns pixel-for-pixel with folder icon');

  const agentPadL = evalCalc(fourthOrLeft(prop(agentRow, 'padding')), {});
  const sshPadL = evalCalc(fourthOrLeft(prop(sshDropsRow, 'padding')), {});
  assert.equal(agentPadL, 6);
  assert.equal(sshPadL, 6);

  for (const depth of [0, 1, 2]) {
    const lvl = depth + 1;
    const vars = { '--lvl': lvl, '--lineage-depth': depth };
    const wsPadL = evalCalc(fourthOrLeft(prop(wsRow, 'padding')), vars);
    const wsTwRel = evalCalc(prop(wsTw, 'left'), vars);
    const pinnedPadL = evalCalc(prop(pinnedWsRow, 'padding-left'), vars);
    const pinnedTwRel = evalCalc(prop(pinnedWsTw, 'left'), vars);
    const wsMetaML = evalCalc(fourthOrLeft(prop(wsMeta, 'margin')), vars);
    const agentML = evalCalc(fourthOrLeft(prop(agentRow, 'margin')), vars);
    const sshML = evalCalc(fourthOrLeft(prop(sshDropsRow, 'margin')), vars);
    const sublistML = evalCalc(prop(agentSublist, 'margin-left'), vars);

    const wsCheckAbs = cardOrigin + wsPadL;
    const wsTwAbs = cardOrigin + wsTwRel;
    const pinnedCheckAbs = sbTreePadL + pinnedPadL;
    const pinnedTwAbs = sbTreePadL + pinnedTwRel;
    const wsMetaAbs = cardOrigin + wsMetaML;
    const agentBoxAbs = cardOrigin + agentML;
    const agentCheckAbs = agentBoxAbs + agentPadL;
    const sshBoxAbs = cardOrigin + sshML;
    const sublistRailAbs = cardOrigin + sublistML;

    assert.equal(wsCheckAbs, 29 + depth * 14, `D=${depth} .ws-row check column`);
    assert.equal(pinnedCheckAbs, wsCheckAbs, `D=${depth} .pinned-ws-row matches .ws-row check column`);
    assert.ok(wsTwRel >= 0 && pinnedTwRel >= 0, `D=${depth} zero negative .tw coordinates`);
    assert.equal(wsTwAbs, 13 + depth * 14, `D=${depth} .ws-row.has-children > .tw gutter`);
    assert.equal(pinnedTwAbs, wsTwAbs, `D=${depth} .pinned-ws-row > .tw matches .ws-row > .tw`);
    assert.equal(wsMetaAbs, wsCheckAbs + 14, `D=${depth} .ws-meta is +14px right of its .ws-row`);
    assert.equal(agentCheckAbs, wsMetaAbs, `D=${depth} .agent-row .st.sm shares exact vertical rail with .ws-meta`);
    assert.equal(sshBoxAbs, agentBoxAbs, `D=${depth} .ssh-drops-row aligns with .agent-row`);
    assert.equal(sublistRailAbs, agentCheckAbs + 5, `D=${depth} .agent-sublist rail centered on 10px .agent-row .st.sm`);
    assert.ok(projIconAbs < wsCheckAbs && wsCheckAbs < agentCheckAbs && agentCheckAbs < sublistRailAbs, `D=${depth} strictly monotonic visual tree`);
  }
  // Level 2 child workspace check shares the exact vertical rail of Level 1 .ws-meta & .agent-row .st.sm (43px).
  assert.equal(cardOrigin + evalCalc(fourthOrLeft(prop(wsRow, 'padding')), { '--lvl': 2 }), cardOrigin + evalCalc(fourthOrLeft(prop(wsMeta, 'margin')), { '--lineage-depth': 0 }));
});
