import * as taskModel from '../../js/bgtasks-model.js';
// Regression tests for R38 Slice W2 bugs:
// #48 W8 sidebar groups cache invalidation on pressSelect for remote hosts & cross-project children
// #49 agentTerminalCache in-place mutation validator invalidation & 304 race recovery
// #50 seen-all.js { match } forwarding for Persona sidebar >30m unread-done cards
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { resolve } from 'node:path';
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
import { createDOM } from './support/overlay-dom.mjs';

const noop = () => {};
const readJs = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const stripEsm = (src) => src.replace(/^import [^;]*;\n/gm, '').replace(/^export \{[^\n]*\n/gm, '').replace(/^export /gm, '');

test('#48: pressSelect invalidates W8 groups cache for remote host rows and cross-project child workspaces', () => {
  const dom = createDOM();
  const counts = {};
  Object.defineProperty(dom.Node.prototype, 'attributes', {
    get() {
      const attrs = new Map(this.attrs);
      for (const [k, v] of Object.entries(this.dataset)) attrs.set('data-' + k.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase()), v);
      return [...attrs].map(([name, value]) => ({ name, value }));
    },
  });
  dom.Node.prototype.hasAttribute = function (n) { return this.getAttribute(n) !== null; };
  dom.Node.prototype.isEqualNode = function (o) {
    return this.nodeType === o.nodeType && this.tagName === o.tagName && this._text === o._text
      && this.innerHTML === o.innerHTML && this.attributes.length === o.attributes.length
      && this.attributes.every(({ name, value }) => o.getAttribute(name) === value)
      && this.childNodes.length === o.childNodes.length && this.childNodes.every((n, i) => n.isEqualNode(o.childNodes[i]));
  };
  dom.Node.prototype.insertBefore = function (node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;

  const app = {
    wsId: 'ws-root',
    settings: { sidebarFollowOnPress: false },
    projectLayout: { groups: [], pinnedWorkspaces: [] },
    projects: [
      { id: 'p-root', name: 'RootProj', path: '/root' },
      { id: 'p-child', name: 'ChildProj', path: '/child' },
      { id: 'p-other', name: 'OtherProj', path: '/other' },
    ],
    workspaces: [
      { id: 'ws-root', projectId: 'p-root', name: 'Root WS', path: '/root/w', roots: [] },
      // Cross-project child workspace: projectId is p-child, parentId is ws-root (cached under host-local|p-root!).
      { id: 'ws-xchild', projectId: 'p-child', parentId: 'ws-root', name: 'Cross Child WS', path: '/child/w', roots: [] },
      { id: 'ws-other', projectId: 'p-other', name: 'Other WS', path: '/other/w', roots: [] },
    ],
    agentsByWs: new Map(),
    git: new Map(),
    restorePending: new Map(),
    ui: { ctx: 'root:/root', selected: [] },
  };
  app.ws = app.workspaces[0];

  const remoteCatalog = {
    projects: [{ id: 'p-rem', name: 'RemoteProj', path: '/rem' }],
    workspaces: [{ id: 'ws-rem', projectId: 'p-rem', name: 'Remote WS', path: '/rem/w', roots: [] }],
  };
  const termSrc = readJs('terminals.js');
  const statusSrc = termSrc.slice(termSrc.indexOf('const STATUS_CLASS = {'), termSrc.indexOf('export { statusText }'));

  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => 'host-local'); } },
    activeHostID: () => 'host-local',
    hostFocused: (id) => id === 'host-local',
    stampHost: (r) => r,
    hostViews: () => [
      { id: 'host-local', name: 'Local', kind: 'local', online: true },
      { id: 'host-remote', name: 'Remote', kind: 'remote', online: true },
    ],
    catalogOf: (id) => (id === 'host-remote' ? remoteCatalog : null),
    catalogIssue: () => null, authFailed: () => false, stateText: () => '', ageText: () => '',
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget, createImeGuard, bindImeGuard,
    toggleProjectPin: noop, projectPinItems: () => [],
    count: (k) => { counts[k] = (counts[k] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: () => 1, clearTimeout: noop, setInterval: () => 1, clearInterval: noop,
    storageSlot: (b, h) => `${b}:${h}`, setRunTags: noop,
    currentTerminalId: () => null, terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: (w) => w.id === app.wsId, workspaceSettling: () => false,
    openTerminal: async () => true, focusPaths: (w) => w.roots.map((r) => r.path),
    opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop, workspaceStatusLabel: (s) => s,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, bgTasks: () => [], ...taskModel, awayTip: noop, shortcutOf: () => '',
    externalSessionsGroup: () => dom.document.createElement('details'),
    apiFor: () => ({ allTerminals: async () => [] }),
    openFocusPicker: noop, unseenIn: () => [], markSeen: async () => 0,
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(
    stripEsm(readJs('util.js')) + '\n' + stripEsm(statusSrc) + '\n' + stripEsm(readJs('sidebar.js')) + `
      this.api = {
        init: () => { const n = h('aside'); document.body.append(n); initSidebar(n, { pick: () => {} }); },
        render, getTree: () => treeEl,
      };
    `,
    context,
    { filename: 'r38-sidebar-w8.fixture.js' },
  );
  sandbox.api.init();
  sandbox.api.render();

  const tree = sandbox.api.getTree();
  const findWsRow = (wsID) => tree.querySelector(`.ws-card[data-ws-card="${wsID}"] .ws-row`);

  // Case 1: Remote host workspace row pressed, click fails/no-ops (hooks.pick doesn't switch), next render must revert aria-selected.
  const remoteRow = findWsRow('ws-rem');
  const rootRow = findWsRow('ws-root');
  assert.equal(rootRow.getAttribute('aria-selected'), 'true');
  assert.equal(remoteRow.getAttribute('aria-selected'), 'false');

  dom.dispatch(remoteRow, 'pointerdown', { pointerType: 'mouse', button: 0 });
  assert.equal(remoteRow.getAttribute('aria-selected'), 'true', 'pressSelect highlights remote row');
  // Simulate release click clearing `pressed` while hooks.pick cancels/fails.
  dom.dispatch(remoteRow, 'click', { detail: 1 });
  for (const k of Object.keys(counts)) delete counts[k];
  sandbox.api.render();
  assert.equal(findWsRow('ws-rem').getAttribute('aria-selected'), 'false', 'remote row does not keep stale aria-selected');
  assert.equal(findWsRow('ws-root').getAttribute('aria-selected'), 'true', 'actual active row restores aria-selected');
  assert.ok((counts['patch.sidebarGroupKept'] || 0) >= 1, 'unrelated project groups still hit W8 cache');

  // Case 2: Cross-project child workspace row (ws.projectId='p-child', cached in W8 under host-local|p-root).
  const xchildRow = findWsRow('ws-xchild');
  assert.ok(xchildRow, 'cross-project child workspace rendered under root project');
  dom.dispatch(xchildRow, 'pointerdown', { pointerType: 'mouse', button: 0 });
  assert.equal(xchildRow.getAttribute('aria-selected'), 'true');
  dom.dispatch(xchildRow, 'click', { detail: 1 });
  sandbox.api.render();
  assert.equal(findWsRow('ws-xchild').getAttribute('aria-selected'), 'false', 'cross-project child does not keep stale aria-selected');
  assert.equal(findWsRow('ws-root').getAttribute('aria-selected'), 'true');
});

// ---------- R14: unpress() invalidates W8 caches and triggers renderSoon() after intervening render ----------

test('R14: unpress() invalidates row/card/group W8 caches and reconciles via renderSoon() when a render occurred during press', () => {
  const dom = createDOM();
  const counts = {};
  const scheduled = [];
  let nextTimer = 0;
  Object.defineProperty(dom.Node.prototype, 'attributes', {
    get() {
      const attrs = new Map(this.attrs);
      for (const [k, v] of Object.entries(this.dataset)) attrs.set('data-' + k.replace(/[A-Z]/g, (c) => '-' + c.toLowerCase()), v);
      return [...attrs].map(([name, value]) => ({ name, value }));
    },
  });
  dom.Node.prototype.hasAttribute = function (n) { return this.getAttribute(n) !== null; };
  dom.Node.prototype.isEqualNode = function (o) {
    return this.nodeType === o.nodeType && this.tagName === o.tagName && this._text === o._text
      && this.innerHTML === o.innerHTML && this.attributes.length === o.attributes.length
      && this.attributes.every(({ name, value }) => o.getAttribute(name) === value)
      && this.childNodes.length === o.childNodes.length && this.childNodes.every((n, i) => n.isEqualNode(o.childNodes[i]));
  };
  dom.Node.prototype.insertBefore = function (node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.hidden = false;

  const app = {
    wsId: 'ws-1',
    settings: { sidebarFollowOnPress: false },
    projectLayout: { groups: [], pinnedWorkspaces: [] },
    projects: [
      { id: 'p-1', name: 'Proj1', path: '/p1' },
      { id: 'p-2', name: 'Proj2', path: '/p2' },
      { id: 'p-3', name: 'Proj3', path: '/p3' },
    ],
    workspaces: [
      { id: 'ws-1', projectId: 'p-1', name: 'WS 1', path: '/p1/w', roots: [] },
      { id: 'ws-2', projectId: 'p-2', name: 'WS 2', path: '/p2/w', roots: [] },
      { id: 'ws-3', projectId: 'p-3', name: 'WS 3', path: '/p3/w', roots: [] },
    ],
    agentsByWs: new Map(),
    git: new Map(),
    restorePending: new Map(),
    ui: { ctx: 'root:/p1', selected: [] },
  };
  app.ws = app.workspaces[0];

  const termSrc = readJs('terminals.js');
  const statusSrc = termSrc.slice(termSrc.indexOf('const STATUS_CLASS = {'), termSrc.indexOf('export { statusText }'));
  const sandbox = {
    ...dom, ...model, ...subagents, ...states, ...times, ...insight, app, console,
    navigator: { platform: 'Linux' }, localStorage: dom.storage,
    HostScopedMap: class extends HostScopedMap { constructor() { super(() => 'host-local'); } },
    activeHostID: () => 'host-local',
    hostFocused: (id) => id === 'host-local',
    stampHost: (r) => r,
    hostViews: () => [{ id: 'host-local', name: 'Local', kind: 'local', online: true }],
    catalogOf: () => null, catalogIssue: () => null, authFailed: () => false,
    stateText: () => '', ageText: () => '',
    workspaceLineage, visibleLineage, orderedProjects, pinnedItems, leadBadge, workerCounts,
    cliIcon, CLI_BRAND_PATHS, statusShape, startClock, cacheSoonText, riskyTip, terminalContinueText, earlyEnd, endReason,
    askText, unmanagedAgents, captureFocusTarget, findFocusTarget, createImeGuard, bindImeGuard,
    toggleProjectPin: noop, projectPinItems: () => [],
    count: (k) => { counts[k] = (counts[k] || 0) + 1; },
    hydratePageState: noop, mirrorWrite: noop, deferRender: () => false,
    setTimeout: (fn) => { const id = ++nextTimer; scheduled.push({ id, fn }); return id; },
    clearTimeout: (id) => { const i = scheduled.findIndex((t) => t.id === id); if (i >= 0) scheduled.splice(i, 1); },
    setInterval: () => 1, clearInterval: noop,
    storageSlot: (b, h) => `${b}:${h}`, setRunTags: noop,
    currentTerminalId: () => null, terminalFocusPending: () => false, sshDrops: () => [],
    rowDragEnded: () => false, startRowDrag: noop, showOnPress: noop,
    sameHostID: (a, b) => a === b, isFocusedWs: (w) => w.id === app.wsId, workspaceSettling: () => false,
    openTerminal: async () => true, focusPaths: (w) => w.roots.map((r) => r.path),
    opsOf: () => [], sparseRoots, sparseLabel, sparseTitle,
    hasDetails, detailsText, workspaceStatusMark: noop, workspaceStatusLabel: (s) => s,
    planOf: noop, continueChip: noop, scheduledText: noop,
    initWorkspaceLineage: noop, initBgTasks: noop, bgTasks: () => [], ...taskModel, awayTip: noop, shortcutOf: () => '',
    externalSessionsGroup: () => dom.document.createElement('details'),
    apiFor: () => ({ allTerminals: async () => [] }),
    openFocusPicker: noop, unseenIn: () => [], markSeen: async () => 0,
  };
  const context = vm.createContext(sandbox);
  vm.runInContext(
    stripEsm(readJs('util.js')) + '\n' + stripEsm(statusSrc) + '\n' + stripEsm(readJs('sidebar.js')) + `
      this.api = {
        init: () => { const n = h('aside'); document.body.append(n); initSidebar(n, { pick: () => {} }); },
        render, getTree: () => treeEl,
      };
    `,
    context,
    { filename: 'r38-sidebar-r14.fixture.js' },
  );
  sandbox.api.init();
  sandbox.api.render();

  const tree = sandbox.api.getTree();
  const rowOf = (id) => tree.querySelector(`.ws-card[data-ws-card="${id}"] .ws-row`);
  const flushSoon = () => { while (scheduled.length) scheduled.shift().fn(); };

  // Scenario 1: >600ms long press — render() runs while pressed after model switched ws-1 -> ws-3, then pointercancel fires.
  const r1 = rowOf('ws-1');
  const r2 = rowOf('ws-2');
  dom.dispatch(r2, 'pointerdown', { pointerType: 'mouse', button: 0 });
  dom.dispatch(r2, 'focusin', {});
  assert.equal(r1.getAttribute('aria-selected'), 'false');
  assert.equal(r2.getAttribute('aria-selected'), 'true');
  // Model changes to ws-3 and an intervening render() runs (re-populating W8 caches while keeping connected r1 in place).
  app.wsId = 'ws-3';
  app.ws = app.workspaces[2];
  sandbox.api.render();
  assert.equal(rowOf('ws-1'), r1, 'r1 stayed connected across intervening render');
  assert.equal(r1.getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-3').getAttribute('aria-selected'), 'true');
  scheduled.length = 0;

  // pointercancel triggers unpress(): mutates r1 back, invalidates W8 caches, and schedules renderSoon()!
  dom.dispatch(dom.document, 'pointercancel', {});
  assert.ok(scheduled.length > 0, 'unpress() schedules renderSoon() when an intervening render occurred');
  flushSoon();
  assert.equal(rowOf('ws-1').getAttribute('aria-selected'), 'false', 'duplicate aria-selected on ws-1 reconciled immediately');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-3').getAttribute('aria-selected'), 'true');

  // Scenario 2: Model switched to the pressed row (ws-3 -> ws-2) before intervening render, then pointercancel fires.
  const r2b = rowOf('ws-2');
  dom.dispatch(r2b, 'pointerdown', { pointerType: 'mouse', button: 0 });
  dom.dispatch(r2b, 'focusin', {});
  app.wsId = 'ws-2';
  app.ws = app.workspaces[1];
  sandbox.api.render();
  scheduled.length = 0;
  dom.dispatch(dom.document, 'pointercancel', {});
  assert.ok(scheduled.length > 0, 'unpress() schedules renderSoon() to repair inverted selection');
  flushSoon();
  assert.equal(rowOf('ws-1').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'true', 'active ws-2 selection restored after unpress()');
  assert.equal(rowOf('ws-3').getAttribute('aria-selected'), 'false');

  // Scenario 3: Normal press + cancel with NO intervening render does NOT schedule an extra renderSoon().
  const r1b = rowOf('ws-1');
  dom.dispatch(r1b, 'pointerdown', { pointerType: 'mouse', button: 0 });
  dom.dispatch(r1b, 'focusin', {});
  scheduled.length = 0;
  dom.dispatch(dom.document, 'pointercancel', {});
  assert.equal(scheduled.length, 0, 'no redundant renderSoon() when no render ran during press');
  assert.equal(rowOf('ws-1').getAttribute('aria-selected'), 'false');
  assert.equal(rowOf('ws-2').getAttribute('aria-selected'), 'true');
});

// ---------- Bug #49: agentTerminalCache validator invalidation & 304 race ----------

test('#49: in-place mutations clear _etag/_json and refreshAgentTerminals recovers from in-flight 304', async () => {
  const sidebarSrc = readJs('sidebar.js');
  const listenersStart = sidebarSrc.indexOf("  bus.on('terminal-title'");
  const listenersEnd = sidebarSrc.indexOf('  setInterval(', listenersStart);
  const refreshStart = sidebarSrc.indexOf('export async function refreshAgentTerminals()');
  const refreshEnd = sidebarSrc.indexOf('export function currentTree', refreshStart);
  assert.ok(listenersStart > 0 && listenersEnd > listenersStart);
  assert.ok(refreshStart > 0 && refreshEnd > refreshStart);

  const host = 'host-1';
  const listeners = new Map();
  const emitted = [];
  const sentEtags = [];
  const cache = new HostScopedMap(() => host);
  let renders = 0;
  let responder;

  const sandbox = {
    document: { hidden: false },
    activeHostID: () => host,
    hostFocused: () => true,
    treeEl: {},
    renderSoon: () => { renders++; },
    stampHost: (rows) => rows,
    agentTerminalCache: cache,
    acknowledgeWaiting: states.acknowledgeWaiting,
    bus: {
      on: (ev, fn) => listeners.set(ev, fn),
      emit: (ev, ...args) => emitted.push([ev, ...args]),
    },
    apiFor: () => ({
      allTerminals: async (opts) => {
        sentEtags.push(opts?.conditional?.etag || '');
        return responder(opts);
      },
    }),
  };
  vm.runInNewContext(
    `'use strict';\nlet terminalSeq=0, terminalRead=null, terminalMissed=false;\n(() => {\n${sidebarSrc.slice(listenersStart, listenersEnd)}\n})();\n`
    + sidebarSrc.slice(refreshStart, refreshEnd).replace('export ', '')
    + '\nthis.refreshAgentTerminals = refreshAgentTerminals;',
    sandbox,
  );

  const serverRow = () => ([
    { id: 't1', title: 'Server Title', agent: { run: 'r1', state: 'done', stateStartedAt: '2026-11-01T00:00:00Z', unread: true } },
    { id: 't2', title: 'CLI', unmanaged: { engine: 'claude', state: 'done', unread: true } },
  ]);

  // 1. Initial 200 OK caches _etag and configurable _json.
  responder = async () => ({ notModified: false, etag: '"e1"', data: serverRow() });
  await sandbox.refreshAgentTerminals();
  assert.equal(cache.get('all')._etag, '"e1"');
  assert.equal(typeof cache.get('all')._json, 'string');

  // 2. Optimistic agent-seen mutates in place and clears both _etag and _json without throwing in strict mode.
  listeners.get('agent-seen')({ hostID: host, run: 'r1', state: 'done', stateStartedAt: '2026-11-01T00:00:00Z' });
  assert.equal(cache.get('all')[0].agent.unread, false);
  assert.equal(cache.get('all')._etag, undefined);
  assert.equal(cache.get('all')._json, undefined);

  // 3. Next refresh sends empty etag (no 304) and reconciles back to server's unread: true (POST /seen failed).
  sentEtags.length = 0;
  responder = async () => ({ notModified: false, etag: '"e1"', data: serverRow() });
  await sandbox.refreshAgentTerminals();
  assert.deepEqual(sentEtags, [''], 'invalidated cache does not send stale If-None-Match');
  assert.equal(cache.get('all')[0].agent.unread, true, 'server snapshot reconciles failed optimistic seen');

  // 4. terminal-title and terminal-seen also clear _etag and _json.
  listeners.get('terminal-title')({ hostID: host, id: 't1', title: 'Local Title' });
  assert.equal(cache.get('all')._etag, undefined);
  assert.equal(cache.get('all')._json, undefined);
  await sandbox.refreshAgentTerminals();
  assert.equal(cache.get('all')[0].title, 'Server Title', 'reconciles title against server');

  listeners.get('terminal-seen')({ hostID: host, id: 't2', waitingIDs: [] });
  assert.equal(cache.get('all')[1].unmanaged.unread, false);
  assert.equal(cache.get('all')._etag, undefined);
  assert.equal(cache.get('all')._json, undefined);
  await sandbox.refreshAgentTerminals();
  assert.equal(cache.get('all')[1].unmanaged.unread, true, 'reconciles unmanaged seen against server');

  // 5. In-flight 304 race: agent-seen mutates cache while conditional GET ("e1") is in flight.
  sentEtags.length = 0;
  let resolveFirst;
  let calls = 0;
  responder = () => {
    calls++;
    if (calls === 1) return new Promise((r) => { resolveFirst = r; });
    return Promise.resolve({ notModified: false, etag: '"e1"', data: serverRow() });
  };
  const inflight = sandbox.refreshAgentTerminals();
  // Mutate while GET #1 (sent with "e1") is in flight.
  listeners.get('agent-seen')({ hostID: host, run: 'r1', state: 'done', stateStartedAt: '2026-11-01T00:00:00Z' });
  assert.equal(cache.get('all')[0].agent.unread, false);
  // Server answers 304 Not Modified to GET #1 -> must immediately issue unconditional recovery GET #2!
  resolveFirst({ notModified: true, etag: '"e1"' });
  await inflight;
  assert.deepEqual(sentEtags, ['"e1"', ''], 'in-flight 304 triggers immediate unconditional recovery read');
  assert.equal(cache.get('all')[0].agent.unread, true, 'recovery read restores authoritative server state');
  assert.ok(renders > 0);
});

// ---------- Bug #50: seen-all.js { match } forwarding ----------

test('#50: seen-all.js unseenIn and markSeen forward optional { match } predicate while keeping default 30m cutoff', async () => {
  const host = 'host-a';
  const oldAt = new Date(Date.now() - 120 * 60e3).toISOString();
  const oldCard = { run: 'r-old', state: 'done', unread: true, stateStartedAt: oldAt, hostID: host };
  const seenCalls = [];
  const agentsByWs = new HostScopedMap(() => host);
  agentsByWs.set('w1', [oldCard]);
  const agents = new HostScopedMap(() => host);

  const ctx = vm.createContext({ console, Date, Map, Set, Object, Array, Promise });
  const base = fileURLToPath(new URL('../../js', import.meta.url));
  const cache = new Map();
  const synth = (spec, exports) => new vm.SyntheticModule(Object.keys(exports), function () {
    for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
  }, { context: ctx, identifier: spec });
  const stubs = {
    './state.js': { app: { agentsByWs, agents } },
    './api.js': { apiFor: () => ({ agentSeen: async (run) => { seenCalls.push(run); } }) },
    './host-client.js': { activeHostID: () => host, HostScopedMap, sameHostID: (a, b) => a === b },
    './util.js': { bus: { on: noop, emit: noop } },
    './ui.js': { toast: noop },
  };
  const resolveMod = (spec, ref) => {
    if (stubs[spec]) {
      if (!cache.has(spec)) cache.set(spec, synth(spec, stubs[spec]));
      return cache.get(spec);
    }
    const file = resolve(ref ? resolve(new URL(ref).pathname, '..') : base, spec);
    const id = pathToFileURL(file).href;
    if (cache.has(id)) return cache.get(id);
    const mod = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context: ctx, identifier: id });
    cache.set(id, mod);
    return mod;
  };
  const load = async (spec) => {
    const mod = resolveMod(spec, null);
    if (mod.status === 'unlinked') await mod.link((s, r) => resolveMod(s, r.identifier));
    if (mod.status === 'linked') await mod.evaluate();
    return mod.namespace;
  };

  const seenAll = await load('./seen-all.js');
  // Without match: default 30m cutoff excludes 120m-old card.
  assert.deepEqual(seenAll.unseenIn([oldCard]), []);
  assert.equal(await seenAll.markSeen([oldCard]), 0);
  assert.deepEqual(seenCalls, []);

  // With custom match predicate: includes and marks 120m-old card.
  const match = (a) => !!a && a.state === 'done' && a.unread === true;
  assert.deepEqual(seenAll.unseenIn([oldCard], { match }), [oldCard]);
  assert.equal(await seenAll.markSeen([oldCard], { match }), 1);
  assert.deepEqual(seenCalls, ['r-old']);
  assert.equal(oldCard.unread, false);
});
