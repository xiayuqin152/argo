// Stage 2 unit tests: API/event plumbing, Issue 6 (>30m unread/seen),
// Issue 1 (unmanaged/dynamic Terminal AgentRail & floating panes), and images.js file.url support.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import vm from 'node:vm';
import { SOURCE_LABELS, sourceLabel } from '../../js/delivery-model.js';
import { isUnread, UNREAD_FOR, acknowledgeWaiting } from '../../js/agentstate.js';
import { HostScopedMap } from '../../js/host-client.js';
import { createDOM } from './support/overlay-dom.mjs';

const jsPath = (file) => new URL(`../../js/${file}`, import.meta.url).pathname;
const readJs = (file) => fs.readFile(jsPath(file), 'utf8');
const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(setImmediate); };

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };

test('apiFor(hostID).terminalUserTurns supports session query, conditional ETag 200/304, and remote routing', async (t) => {
  const { apiFor } = await import('../../js/api.js');
  const { setHostDirectory, setActiveHost, SELF_HOST } = await import('../../js/host-client.js');
  const REMOTE = '00000000-0000-4000-8000-0000000000aa';
  setHostDirectory([{ id: REMOTE, name: 'Remote', kind: 'remote', state: 'online', capabilities: [] }]);
  const seenRequests = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    seenRequests.push({ url: String(url), ifNoneMatch: init?.headers?.['If-None-Match'] || '' });
    if (init?.headers?.['If-None-Match'] === '"etag-1"') {
      return new Response(null, { status: 304, headers: { ETag: '"etag-1"' } });
    }
    return new Response(JSON.stringify({ size: 512, userTurns: [{ id: 'u1:1', nativeId: 'u1', offset: 0, text: 'hello' }] }), {
      status: 200,
      headers: { 'Content-Type': 'application/json', ETag: '"etag-1"' },
    });
  });
  try {
    const plain = await apiFor(SELF_HOST).terminalUserTurns('term-1', { session: 's1' });
    assert.equal(seenRequests.at(-1).url, '/api/terminals/term-1/user-turns?session=s1');
    assert.equal(plain.userTurns[0].nativeId, 'u1');

    const first = await apiFor(REMOTE).terminalUserTurns('term-2', {}, { conditional: { etag: '' } });
    assert.equal(seenRequests.at(-1).url, `/api/hosts/${REMOTE}/terminals/term-2/user-turns`);
    assert.equal(first.notModified, false);
    assert.equal(first.etag, '"etag-1"');
    assert.equal(first.data.userTurns.length, 1);

    const cached = first.data;
    const second = await apiFor(REMOTE).terminalUserTurns('term-2', {}, { conditional: { etag: first.etag, data: cached } });
    assert.equal(seenRequests.at(-1).ifNoneMatch, '"etag-1"');
    assert.equal(second.notModified, true);
    assert.equal(second.data, cached);
  } finally {
    setActiveHost(SELF_HOST);
  }
});

test('delivery-model SOURCE_LABELS and delivery.js composerHasFocus / setChatDelivery wiring', async () => {
  assert.equal(SOURCE_LABELS.chat, '聊天');
  assert.equal(sourceLabel('chat'), '聊天');

  const deliverySrc = await readJs('delivery.js');
  assert.match(deliverySrc, /setChatDelivery\(deliver,\s*\{\s*openQueue,\s*setQueued,\s*resumeRun\s*\}\)/);
  const focusMatch = deliverySrc.match(/export const composerHasFocus = ([^;]+);/);
  assert.ok(focusMatch, 'composerHasFocus must be exported');
  const mkFocus = (selectorMatched) => vm.runInNewContext(`(${focusMatch[1]})()`, {
    document: { activeElement: { matches: (sel) => sel.split(',').map((s) => s.trim()).includes(selectorMatched) } },
  });
  assert.equal(mkFocus('textarea.dq-input'), true);
  assert.equal(mkFocus('textarea.chat-input'), true);
  assert.equal(mkFocus('textarea.other'), false);
});

test('agents.js forwards terminal-state event with hostID and marks >30m unread done cards seen on open', async () => {
  const [agentsSrc, feedSrc, utilSrc, hostSrc, stateModelSrc] = await Promise.all([
    readJs('agents.js'), readJs('agents-feed.js'), readJs('util.js'), readJs('host-client.js'), readJs('agentstate.js'),
  ]);
  const allSources = [agentsSrc, feedSrc, utilSrc, stateModelSrc].join('\n');
  const A = 'host-a';
  const seenCalls = [];
  const feeds = new Map();
  const dom = createDOM();
  const context = vm.createContext({
    console,
    navigator: { platform: 'Linux', userAgent: 'Node' },
    window: { loomNative: { hostID: A }, addEventListener() {} },
    Node: dom.Node, document: Object.assign(dom.document, { visibilityState: 'visible', hidden: false, hasFocus: () => true }),
    setTimeout, clearTimeout, setInterval: () => 0, clearInterval() {},
  });
  const noop = () => {};
  const stateSource = `
    import { HostScopedMap, activeHostID } from './host-client.js';
    export const app = globalThis.__app = {
      workspaces: [{ id: 'w1' }], wsId: 'w1', settings: {},
      agentsByWs: new HostScopedMap(), agents: new HostScopedMap(), terms: new HostScopedMap(), ui: { follow: {}, ctx: 'root:/r' },
    };
    export const saveUiNow = () => {};
    export const saveSettings = () => {};
    export const hostFocused = (hostID) => hostID === activeHostID();
    export const stampHost = (list, hostID) => list.map((a) => ({ ...a, hostID }));
  `;
  const special = {
    './agent-members-model.js': { prepareAgentMembers: noop },
    './overview-model.js': { attentionCounts: () => ({ waiting: 0, error: 0 }) },
    './bridge.js': { setBadge: noop, publishVisibleAgents: noop, publishNotifySettings: noop, queryNotifySettings: noop, agentNotice: noop },
    './notify-bridge-model.js': { createVisibleReporter: () => noop, createNotifySettingsSync: () => ({ start: noop, changed: noop, reply: noop }) },
    './events.js': {
      subscribeFeed: (_src, _ws, _params, h) => {
        const sub = { h, open: () => h.onState?.('open'), data: (m) => h.onData?.(m) };
        feeds.set(h.client?.hostID || 'default', sub);
        return sub;
      },
      unsubscribeFeed: noop,
    },
    './api.js': { apiFor: () => ({ agents: async () => ({ notModified: false, etag: '', data: [] }) }) },
    './terminals.js': { allPanes: () => [], paneOf: () => null },
    './agent-seen.js': { markAgentSeen: (card, hostID) => seenCalls.push({ run: card.run, hostID }) },
    './seen-all.js': { keepUnread: (list) => list },
    './hosts.js': { catalogOf: () => ({ workspaces: context.__app.workspaces }) },
    './usage.js': { nextCacheChange: () => null, nextColdSend: () => null, nextPatrolChange: () => null, isStuck: () => false },
    './fuzzy.js': { fuzzy: noop },
    './navigation.js': { beginNavigation: () => () => true, navigationIntent: () => () => true },
    './contexts.js': { agentContext: () => 'root:/r', agentCwd: () => '/r' },
  };
  function names(specifier) {
    const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    const out = new Set();
    for (const m of allSources.matchAll(new RegExp(`import\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))) {
      for (const name of m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)) out.add(name);
    }
    return [...out];
  }
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './agents.js') mod = new vm.SourceTextModule(agentsSrc, { context, identifier: jsPath('agents.js') });
    else if (specifier === './agents-feed.js') mod = new vm.SourceTextModule(feedSrc, { context, identifier: jsPath('agents-feed.js') });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: jsPath('util.js') });
    else if (specifier === './host-client.js') mod = new vm.SourceTextModule(hostSrc, { context, identifier: jsPath('host-client.js') });
    else if (specifier === './agentstate.js') mod = new vm.SourceTextModule(stateModelSrc, { context, identifier: jsPath('agentstate.js') });
    else if (specifier === './state.js') mod = new vm.SourceTextModule(stateSource, { context, identifier: 'state-double.js' });
    else {
      const exports = {};
      for (const name of names(specifier)) exports[name] = noop;
      Object.assign(exports, special[specifier] || {});
      mod = new vm.SyntheticModule(Object.keys(exports), function () {
        for (const [k, v] of Object.entries(exports)) this.setExport(k, v);
      }, { context, identifier: specifier });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const agentsMod = await load('./agents.js');
  await agentsMod.evaluate();
  const { bus } = modules.get('./util.js').namespace;
  const terminalStateEvents = [];
  let terminalsChangedCount = 0;
  bus.on('terminal-state', (m) => terminalStateEvents.push(m));
  bus.on('terminals-changed', () => { terminalsChangedCount++; });

  agentsMod.namespace.syncWorkspaces();
  const sub = feeds.get(A);
  sub.open();
  await flush();
  sub.data({ ws: 'w1', terminal: 't-unmanaged', terminalState: true });
  assert.deepEqual(JSON.parse(JSON.stringify(terminalStateEvents)), [{ ws: 'w1', terminal: 't-unmanaged', terminalState: true, hostID: A }]);
  assert.equal(terminalsChangedCount, 1);

  // >30 min old unread done card: isUnread is false, but opening session marks it seen.
  const oldDone = { run: 'r-old', ws: 'w1', hostID: A, state: 'done', unread: true, stateStartedAt: new Date(Date.now() - UNREAD_FOR - 60_000).toISOString() };
  assert.equal(isUnread(oldDone), false);
  context.__app.agents.set('r-old', oldDone);
  agentsMod.namespace.openDrawer('r-old', { intent: () => true });
  assert.deepEqual(seenCalls, [{ run: 'r-old', hostID: A }]);
});

test('Issue 6: >30m unread done pane is seen via unread(), agent-seen/terminal-seen update sidebar cache', async () => {
  const termSrc = await readJs('terminals.js');
  const seenSrc = (await readJs('agent-seen.js')).replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sidebarSrc = await readJs('sidebar.js');

  // 1. TerminalPane.prototype.unread() returns true for >30m unread done card, false for working.
  const unreadMatch = termSrc.match(/  unread\(\) \{[\s\S]*?\n  \}/);
  assert.ok(unreadMatch);
  const Pane = vm.runInNewContext(`class P {\n${unreadMatch[0]}\n}; P`, { isUnread });
  const oldAt = new Date(Date.now() - UNREAD_FOR - 120_000).toISOString();
  const oldDone = { run: 'r1', state: 'done', unread: true, stateStartedAt: oldAt };
  assert.equal(isUnread(oldDone), false, 'agentstate.isUnread keeps 30m cutoff');
  const pane = Object.assign(new Pane(), { agent: { run: 'r1' }, info: {}, card: () => oldDone });
  assert.equal(pane.unread(), true, 'pane.unread stays true while card.unread === true and state !== working');
  pane.card = () => ({ ...oldDone, state: 'working' });
  assert.equal(pane.unread(), false);

  // 2. markAgentSeen emits state/stateStartedAt/errorAt; markTerminalSeen clears unmanaged done unread.
  const emitted = [];
  const host = 'H1';
  const app = { agents: new HostScopedMap(() => host), agentsByWs: new HostScopedMap(() => host), terms: new Map() };
  const doneCard = { run: 'r1', state: 'done', unread: true, stateStartedAt: oldAt };
  const umInfo = { id: 't-um', unmanaged: { engine: 'claude', state: 'done', unread: true } };
  app.agents.set('r1', doneCard);
  app.terms.set('t-um', umInfo);
  const seenFns = vm.runInNewContext(`${seenSrc}\n({ markAgentSeen, markTerminalSeen })`, {
    app, acknowledgeWaiting, activeHostID: () => host,
    waitingSeenReceipt: () => () => {},
    bus: { emit: (ev, payload) => emitted.push([ev, payload]) },
    apiFor: () => ({ agentSeen: async () => ({}), terminalSeen: async () => ({}) }),
  });
  await seenFns.markAgentSeen(doneCard, host);
  const agentSeenEvt = emitted.find(([ev]) => ev === 'agent-seen')[1];
  assert.equal(agentSeenEvt.state, 'done');
  assert.equal(agentSeenEvt.stateStartedAt, oldAt);

  await seenFns.markTerminalSeen(umInfo, host);
  assert.equal(umInfo.unmanaged.unread, false, 'markTerminalSeen clears unmanaged done unread');
  const termSeenEvt = emitted.find(([ev]) => ev === 'terminal-seen')[1];

  // 3. Sidebar listeners apply agent-seen (identity-checked) and terminal-seen to agentTerminalCache.
  const listenerStart = sidebarSrc.indexOf("  bus.on('terminal-seen'");
  const listenerEnd = sidebarSrc.indexOf("  setInterval(", listenerStart);
  assert.ok(listenerStart > 0 && listenerEnd > listenerStart);
  const listeners = new Map();
  let renders = 0;
  const agentTerminalCache = new HostScopedMap(() => host);
  const cachedDone = { id: 't1', agent: { run: 'r1', state: 'done', stateStartedAt: oldAt, unread: true } };
  const cachedNewer = { id: 't2', agent: { run: 'r1', state: 'done', stateStartedAt: new Date().toISOString(), unread: true } };
  const cachedUm = { id: 't-um', unmanaged: { engine: 'claude', state: 'done', unread: true } };
  const cachedUmWork = { id: 't-um-work', unmanaged: { engine: 'claude', state: 'working', unread: true } };
  agentTerminalCache.set('all', [cachedDone, cachedNewer, cachedUm, cachedUmWork]);
  vm.runInNewContext(`(() => {\n${sidebarSrc.slice(listenerStart, listenerEnd)}\n})()`, {
    bus: { on: (ev, fn) => listeners.set(ev, fn) },
    agentTerminalCache, acknowledgeWaiting,
    hostFocused: () => true,
    renderSoon: () => { renders++; },
  });
  listeners.get('agent-seen')(agentSeenEvt);
  assert.equal(cachedDone.agent.unread, false, 'matching done turn cleared in sidebar cache');
  assert.equal(cachedNewer.agent.unread, true, 'newer turn with different stateStartedAt preserved');
  listeners.get('terminal-seen')(termSeenEvt);
  assert.equal(cachedUm.unmanaged.unread, false);
  listeners.get('terminal-seen')({ hostID: host, id: 't-um-work', waitingIDs: [] });
  assert.equal(cachedUmWork.unmanaged.unread, true, 'working unmanaged terminal not cleared');
  assert.equal(renders, 3);
});

test('Issue 6 & 1: terminals.js syncRail lifecycle, focusAgentRail delegation, activate & refreshAgentState markSeen', async () => {
  const termSrc = await readJs('terminals.js');

  // Verify syncRail dynamic lifecycle in VM.
  const syncMatch = termSrc.match(/  syncRail\(\) \{[\s\S]*?\n  \}/);
  assert.ok(syncMatch);
  let created = 0, disposed = 0, synced = 0;
  class FakeRail {
    constructor(p) { this.p = p; created++; }
    dispose() { disposed++; }
    syncSource() { synced++; }
  }
  const Pane = vm.runInNewContext(`class P {\n${syncMatch[0]}\n}; P`, { AgentRail: FakeRail });
  const p = Object.assign(new Pane(), {
    released: false, exited: false, agent: null, rail: null,
    info: { alive: true, unmanaged: null },
  });
  p.syncRail();
  assert.equal(p.rail, null);
  // Plain shell starts unmanaged Claude -> creates rail.
  p.info.unmanaged = { engine: 'claude', session: { id: 's1' } };
  p.syncRail();
  assert.ok(p.rail instanceof FakeRail);
  assert.equal(created, 1);
  // Update while still unmanaged -> calls syncSource.
  p.info.unmanaged = { engine: 'claude', session: { id: 's2' } };
  p.syncRail();
  assert.equal(synced, 1);
  // Unmanaged CLI exits back to shell -> disposes rail.
  p.info.unmanaged = undefined;
  p.syncRail();
  assert.equal(p.rail, null);
  assert.equal(disposed, 1);
  // Exited terminal with stale unmanaged does not create rail.
  p.exited = true;
  p.info.unmanaged = { engine: 'codex' };
  p.syncRail();
  assert.equal(p.rail, null);
  assert.equal(created, 1);

  // Verify focusAgentRail delegates to chat.rail when chat.active is true.
  const regStart = termSrc.indexOf("  register('focusAgentRail'");
  const regEnd = termSrc.indexOf("  });", regStart) + 5;
  assert.ok(regStart > 0 && regEnd > regStart);
  let cmd = null, focused = '';
  let curPane = {
    chat: { active: true, rail: { el: { dataset: { state: 'available' }, focus() { focused = 'chat'; } }, shown: [0] } },
    rail: { el: { dataset: { state: 'available' }, focus() { focused = 'term'; } }, shown: [0] },
  };
  vm.runInNewContext(termSrc.slice(regStart, regEnd), {
    register: (_id, def) => { cmd = def; },
    focusedPane: () => curPane,
  });
  assert.equal(cmd.enabled(), true);
  assert.equal(cmd.run(), true);
  assert.equal(focused, 'chat');
  curPane.chat.active = false;
  assert.equal(cmd.run(), true);
  assert.equal(focused, 'term');

  // Verify activate() marks unread pane seen & refreshAgentState() marks visible chat-active pane seen with loose focus.
  const actStart = termSrc.indexOf('function activate(tabId) {');
  const actEnd = termSrc.indexOf('// ---------- deferred focus ownership', actStart);
  const seenLog = [];
  const pChat = { key: 'terminal:t1', chat: { active: true }, unread: () => true, update() {}, ensureOpen() {}, refit() {} };
  const panes = new Map([[pChat.key, pChat]]);
  const tab = { id: 'tab1', tree: { k: 'terminal', id: 't1' }, focus: pChat.key };
  const activate = vm.runInNewContext(`${termSrc.slice(actStart, actEnd)}\nactivate`, {
    T: () => ({ tabs: [tab], active: 'tab0' }),
    cur: () => 'ctx1',
    pendingNewTab: null,
    noteTabSwitch() {},
    space: () => ({ tabEls: new Map([['tab1', { hidden: false }]]) }),
    saveUiNow() {}, renderTabs() {}, bgPump() {}, refitRevealedTab() {},
    document: { hidden: false, hasFocus: () => true },
    panes,
    leafKeys: () => [pChat.key],
    markSeen: (pane) => seenLog.push(pane.key),
    requestAnimationFrame: () => 0,
  });
  activate('tab1');
  assert.deepEqual(seenLog, ['terminal:t1']);

  const refStart = termSrc.indexOf('export function refreshAgentState() {');
  const refEnd = termSrc.indexOf('export function visiblePane(', refStart);
  seenLog.length = 0;
  const refreshAgentState = vm.runInNewContext(`${termSrc.slice(refStart, refEnd).replace('export ', '')}\nrefreshAgentState`, {
    visiblePane: () => true,
    cur: () => 'ctx1',
    panes,
    renderTabs() {},
    document: { hidden: false, hasFocus: () => true, activeElement: { closest: () => null } },
    activeTab: () => tab,
    leafKeys: () => [pChat.key],
    markSeen: (pane) => seenLog.push(pane.key),
  });
  refreshAgentState();
  assert.deepEqual(seenLog, ['terminal:t1']);
});

test('Issue 1: AgentRail supports unmanaged terminalUserTurns, terminal-state, waiting, syncSource, floating panes, and unmanaged draftTurn', async () => {
  const [railSrc, modelSrc, utilSrc, deliveryModelSrc] = await Promise.all([
    readJs('agentrail.js'), readJs('agentrail-model.js'), readJs('util.js'), readJs('delivery-model.js'),
  ]);
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    firstChild: { get() { return this.childNodes[0] || null; } },
    lastChild: { get() { return this.childNodes[this.childNodes.length - 1] || null; } },
    nextSibling: { get() { const p = this.parentNode; if (!p) return null; const i = p.childNodes.indexOf(this); return i >= 0 ? (p.childNodes[i + 1] || null) : null; } },
    nodeValue: { get() { return this._text; }, set(v) { this._text = String(v); } },
    attributes: { get() { return [...this.attrs.entries()].map(([name, value]) => ({ name, localName: name, namespaceURI: null, value })); } },
  });
  dom.Node.prototype.getAttributeNS = function (_ns, name) { return this.getAttribute(name); };
  dom.Node.prototype.setAttributeNS = function (_ns, name, value) { this.setAttribute(name, value); };
  dom.Node.prototype.removeAttributeNS = function (_ns, name) { this.removeAttribute(name); };
  dom.Node.prototype.hasAttributeNS = function (_ns, name) { return this.attrs.has(name); };
  dom.Node.prototype.insertBefore = function (node, ref) {
    if (node.parentNode) node.remove();
    node.parentNode = this;
    const idx = ref ? this.childNodes.indexOf(ref) : -1;
    if (idx < 0) this.childNodes.push(node);
    else this.childNodes.splice(idx, 0, node);
    return node;
  };
  dom.Node.prototype.removeChild = function (node) {
    const idx = this.childNodes.indexOf(node);
    if (idx >= 0) { this.childNodes.splice(idx, 1); node.parentNode = null; }
    return node;
  };
  dom.Node.prototype.hasAttribute = function (name) { return this.attrs.has(name); };
  globalThis.document = dom.document;
  const context = vm.createContext({
    console,
    document: dom.document,
    Node: dom.Node,
    Element: dom.Element,
    window: { addEventListener() {} },
    navigator: { platform: 'Linux', userAgent: 'Node' },
    setTimeout, clearTimeout,
    AbortController,
    requestAnimationFrame: (cb) => setTimeout(cb, 0),
  });
  const userTurnCalls = [];
  const quickCalls = [];
  let nextResponse = { notModified: false, etag: '"e1"', data: { userTurns: [{ id: 'u1:1', nativeId: 'u1', offset: 0, text: 'first prompt' }] } };
  const appState = { wsId: 'ws-1' };
  const fakeApi = {
    agent: async () => { throw new Error('unmanaged rail must not call api.agent'); },
    terminalUserTurns: async (id, q, opts) => {
      userTurnCalls.push({ id, q, etag: opts.conditional?.etag });
      if (typeof nextResponse === 'function') return nextResponse(id, q, opts);
      if (!nextResponse.data || nextResponse.data.waiting) return nextResponse;
      return { ...nextResponse, data: {
        identity: { engine: 'claude', session: q.session ?? pane.info.unmanaged.session.id }, ...nextResponse.data,
      } };
    },
    terminalQuick: async (id, data, submit, opts) => {
      quickCalls.push({ id, data, submit, target: opts?.target });
      return { ok: true };
    },
  };
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './agentrail.js') mod = new vm.SourceTextModule(railSrc, { context, identifier: jsPath('agentrail.js') });
    else if (specifier === './agentrail-model.js') mod = new vm.SourceTextModule(modelSrc, { context, identifier: jsPath('agentrail-model.js') });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: jsPath('util.js') });
    else if (specifier === './delivery-model.js') mod = new vm.SourceTextModule(deliveryModelSrc, { context, identifier: jsPath('delivery-model.js') });
    else if (specifier === './state.js') mod = new vm.SyntheticModule(['app'], function () { this.setExport('app', appState); }, { context });
    else if (specifier === './api.js') mod = new vm.SyntheticModule(['apiFor'], function () { this.setExport('apiFor', () => fakeApi); }, { context });
    else if (specifier === './host-client.js') mod = new vm.SyntheticModule(['activeHostID'], function () { this.setExport('activeHostID', () => 'host-1'); }, { context });
    else if (specifier === './clipboard.js') mod = new vm.SyntheticModule(['copyText'], function () { this.setExport('copyText', () => {}); }, { context });
    else if (specifier === './commands.js') mod = new vm.SyntheticModule(['shortcutOf'], function () { this.setExport('shortcutOf', () => ''); }, { context });
    else if (specifier === './perf.js') mod = new vm.SyntheticModule(['count'], function () { this.setExport('count', () => {}); }, { context });
    else if (specifier === './linkage.js') mod = new vm.SyntheticModule(['bracketed'], function () { this.setExport('bracketed', (s) => `\x1b[200~${s}\x1b[201~`); }, { context });
    else if (specifier === './drop-format.js') mod = new vm.SyntheticModule(['fmtBytes', 'mention'], function () { this.setExport('fmtBytes', () => ''); this.setExport('mention', (p) => p); }, { context });
    else if (specifier === './usage.js') mod = new vm.SyntheticModule(['dayClock'], function () { this.setExport('dayClock', () => ''); }, { context });
    else if (specifier === './clip-model.js') mod = new vm.SyntheticModule(['PASTE_IMAGE_TYPES'], function () { this.setExport('PASTE_IMAGE_TYPES', []); }, { context });
    else {
      const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const all = [railSrc, modelSrc, utilSrc, deliveryModelSrc].join('\n');
      const names = [...new Set([...all.matchAll(new RegExp(`(?:import|export)\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))]
        .flatMap((m) => m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)))];
      mod = new vm.SyntheticModule(names, function () { for (const n of names) this.setExport(n, () => ''); }, { context });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const railMod = await load('./agentrail.js');
  await railMod.evaluate();
  const { AgentRail } = railMod.namespace;
  const { bus } = modules.get('./util.js').namespace;

  const paneEl = dom.document.createElement('div');
  const hostEl = dom.document.createElement('div');
  hostEl.clientHeight = 400;
  paneEl.clientWidth = 500;
  paneEl.append(hostEl);
  dom.document.body.append(paneEl);

  let focused = 0;
  const pane = {
    id: 'term-u1', ws: 'ws-1', hostID: 'host-1', agent: null, floating: false,
    el: paneEl, host: hostEl, chat: null,
    info: { unmanaged: { engine: 'claude', state: 'done', session: { id: 'sess-1' } } },
    focus() { focused++; },
  };
  const rail = new AgentRail(pane);
  await flush();
  assert.equal(userTurnCalls.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(userTurnCalls[0])), { id: 'term-u1', q: { session: 'sess-1' }, etag: '' });
  assert.equal(rail.turns.length, 1);
  assert.equal(rail.el.dataset.state, 'available');

  // Preview disables 「放进输入框」 when unmanaged session has no verified identity.
  rail.renderPreview(0);
  const btns = [...rail.preview.querySelectorAll('button.agent-rail-act')];
  const draftBtn = btns.find((b) => b.textContent === '放进输入框');
  assert.equal(draftBtn.disabled, true);
  assert.ok((draftBtn.getAttribute('title') || '').length > 0);

  // With valid unmanaged session identity, draftTurn pastes bracketed text via terminalQuick without submit.
  const identity = { engine: 'claude', session: 'sess-1', pid: 1234, start: '999', started: '2026-12-06T00:00:00Z' };
  pane.info.unmanaged.session.identity = identity;
  rail.renderPreview(0);
  const draftBtn2 = [...rail.preview.querySelectorAll('button.agent-rail-act')].find((b) => b.textContent === '放进输入框');
  assert.equal(draftBtn2.disabled, false);
  await rail.draftTurn('line1\nline2');
  assert.equal(quickCalls.length, 1);
  assert.equal(quickCalls[0].submit, false);
  assert.equal(quickCalls[0].data, '\x1b[200~line1\nline2\x1b[201~');
  assert.deepEqual(JSON.parse(JSON.stringify(quickCalls[0].target)), identity);
  assert.equal(focused, 1);

  // Floating pane stays visible even when app.wsId moves to another workspace.
  pane.floating = true;
  appState.wsId = 'ws-other';
  bus.emit('workspace');
  assert.equal(rail.visible, true);

  // waiting response clears turns and keeps turnsStale = true without spinning.
  nextResponse = { notModified: false, etag: '', data: { waiting: '等待记录', userTurns: [] } };
  await rail.loadTurns();
  assert.equal(rail.turns.length, 0);
  assert.equal(rail.turnsStale, true);
  assert.equal(rail.loadTimer, null);

  // syncSource detects session switch, clears cache, and schedules fresh load.
  nextResponse = { notModified: false, etag: '"e2"', data: { userTurns: [{ id: 'u2:1', nativeId: 'u2', offset: 0, text: 'new session' }] } };
  pane.info.unmanaged.session = { id: 'sess-2' };
  rail.syncSource();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(userTurnCalls.at(-1).q.session, 'sess-2');
  assert.equal(userTurnCalls.at(-1).etag, '', 'session change clears previous ETag');
  assert.equal(rail.turns[0]?.nativeId, 'u2');

  // Superseded responses may settle even when the signal was aborted.
  for (const changed of [true, false]) {
    let finish;
    nextResponse = () => new Promise((resolve, reject) => {
      finish = () => changed ? reject({ status: 409 }) : resolve({ notModified: false, etag: '"old"', data: { userTurns: [] } });
    });
    const pending = rail.loadTurns();
    pane.info.unmanaged.session = { id: changed ? 'sess-3' : 'sess-4' };
    nextResponse = { notModified: false, etag: '"fresh"', data: { userTurns: [{ nativeId: 'current', text: 'current' }] } };
    rail.syncSource();
    await new Promise((r) => setTimeout(r, 20));
    finish();
    await pending;
    nextResponse = { notModified: true, etag: '"fresh"' };
    await rail.loadTurns();
    assert.equal(userTurnCalls.at(-1).etag, '"fresh"');
    assert.equal(rail.turns[0]?.text, 'current');
    assert.equal(rail.turnsStale, false);
  }

  nextResponse = () => { throw { status: 409, code: 'session_changed' }; };
  await rail.loadTurns();
  assert.equal(rail.turns.length, 0);
  assert.equal(rail.el.hidden, true);
  assert.equal(rail.loadTimer, null);

  // terminal-state event for matching terminal marks stale and refreshes.
  nextResponse = { notModified: false, etag: '"e3"', data: { userTurns: [{ id: 'u2:1', nativeId: 'u2', offset: 0, text: 'new session' }, { id: 'u3:1', nativeId: 'u3', offset: 128, text: 'second' }] } };
  bus.emit('terminal-state', { ws: 'ws-1', terminal: 'term-u1', hostID: 'host-1', terminalState: true });
  assert.equal(rail.turnsStale, true);
  rail.dispose();
});

test('images.js viewImage supports /api/ and blob: file.url with leafUrl and rejects unsafe schemes', async () => {
  const imagesSrc = await readJs('images.js');
  const dom = createDOM();
  let openedModal = null;
  const context = vm.createContext({
    console,
    document: dom.document,
    Node: dom.Node,
    Element: dom.Element,
    window: { addEventListener() {}, innerWidth: 1000, innerHeight: 800 },
    navigator: {},
    setTimeout, clearTimeout,
  });
  const utilSrc = await readJs('util.js');
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './images.js') mod = new vm.SourceTextModule(imagesSrc, { context, identifier: jsPath('images.js') });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: jsPath('util.js') });
    else if (specifier === './artifact-native.js') mod = new vm.SyntheticModule(['nativeArtifact'], function () { this.setExport('nativeArtifact', async () => {}); }, { context });
    else if (specifier === './state.js') mod = new vm.SyntheticModule(['app'], function () { this.setExport('app', { wsId: 'w1', ui: { ctx: 'c1' }, home: '/h', ws: null }); }, { context });
    else if (specifier === './ui.js') mod = new vm.SyntheticModule(['modal', 'toastError'], function () {
      this.setExport('modal', async (opts) => { openedModal = opts; });
      this.setExport('toastError', () => {});
    }, { context });
    else if (specifier === './bridge.js') mod = new vm.SyntheticModule(['post', 'inNativeShell'], function () {
      this.setExport('post', () => {});
      this.setExport('inNativeShell', () => false);
    }, { context });
    else if (specifier === './images-model.js') mod = new vm.SyntheticModule(['isImage', 'previewKind', 'fileURL', 'inlineURL', 'referencedFiles', 'zoomTo'], function () {
      this.setExport('isImage', () => true);
      this.setExport('previewKind', () => 'image');
      this.setExport('fileURL', () => '/api/image?fallback=1');
      this.setExport('inlineURL', () => null);
      this.setExport('referencedFiles', () => []);
      this.setExport('zoomTo', (z) => z);
    }, { context });
    else if (specifier === './host-client.js') mod = new vm.SyntheticModule(['activeHostID', 'absoluteURL', 'clientFor'], function () {
      this.setExport('activeHostID', () => 'self');
      this.setExport('absoluteURL', (p) => 'http://127.0.0.1' + p);
      this.setExport('clientFor', () => ({ leafPath: (p) => p }));
    }, { context });
    else if (specifier === './page-key.js') mod = new vm.SyntheticModule(['mediaURL', 'mediaKey', 'pageKey', 'ensureMediaKey', 'retryImageWithMediaKey'], function () {
      this.setExport('mediaURL', (u) => u);
      this.setExport('mediaKey', () => '');
      this.setExport('pageKey', () => '');
      this.setExport('ensureMediaKey', async () => false);
      this.setExport('retryImageWithMediaKey', (img, _u, onFail) => img?.addEventListener?.('error', () => onFail?.(), { once: true }));
    }, { context });
    else if (specifier === './navigation.js') mod = new vm.SyntheticModule(['navigationIntent'], function () { this.setExport('navigationIntent', () => () => true); }, { context });
    else if (specifier === './contexts.js') mod = new vm.SyntheticModule(['agentContext'], function () { this.setExport('agentContext', () => 'c1'); }, { context });
    else if (specifier === './data-preview.js') mod = new vm.SyntheticModule(['openDataPreview'], function () { this.setExport('openDataPreview', async () => {}); }, { context });
    else {
      const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const all = [imagesSrc, utilSrc].join('\n');
      const names = [...new Set([...all.matchAll(new RegExp(`(?:import|export)\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))]
        .flatMap((m) => m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)))];
      mod = new vm.SyntheticModule(names, function () { for (const n of names) this.setExport(n, () => ''); }, { context });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const mod = await load('./images.js');
  await mod.evaluate();
  const { viewImage } = mod.namespace;

  // Safe /api/ url takes precedence over file.path and uses file.name as modal title.
  await viewImage({ url: '/api/terminals/t1/chat/image?offset=0&item=u1:0&index=0', path: '/tmp/shot.png', name: 'my-shot.png' });
  assert.equal(openedModal.title, 'my-shot.png');
  assert.equal(openedModal.body.querySelector('img').getAttribute('src'), '/api/terminals/t1/chat/image?offset=0&item=u1:0&index=0');

  // Safe blob: url works for composer previews.
  await viewImage({ url: 'blob:http://127.0.0.1/abc', name: 'preview.png' });
  assert.equal(openedModal.title, 'preview.png');
  assert.equal(openedModal.body.querySelector('img').getAttribute('src'), 'blob:http://127.0.0.1/abc');

  // Unsafe schemes are rejected.
  await assert.rejects(viewImage({ url: 'javascript:alert(1)' }), /无效的图片/);
  await assert.rejects(viewImage({ url: 'https://evil.example/a.png' }), /无效的图片/);
});

test('AgentRail armHint during syncing/null term shows hint on TermFlow.ready(), and reveal rAF cancels on jumpTo/step-bottom/dispose', async () => {
  const [railSrc, modelSrc, utilSrc, deliveryModelSrc, termSrc] = await Promise.all([
    readJs('agentrail.js'), readJs('agentrail-model.js'), readJs('util.js'), readJs('delivery-model.js'), readJs('terminals.js'),
  ]);
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    firstChild: { get() { return this.childNodes[0] || null; } },
    lastChild: { get() { return this.childNodes[this.childNodes.length - 1] || null; } },
    nextSibling: { get() { const p = this.parentNode; if (!p) return null; const i = p.childNodes.indexOf(this); return i >= 0 ? (p.childNodes[i + 1] || null) : null; } },
    nodeValue: { get() { return this._text; }, set(v) { this._text = String(v); } },
    attributes: { get() { return [...this.attrs.entries()].map(([name, value]) => ({ name, localName: name, namespaceURI: null, value })); } },
  });
  dom.Node.prototype.getAttributeNS = function (_ns, name) { return this.getAttribute(name); };
  dom.Node.prototype.setAttributeNS = function (_ns, name, value) { this.setAttribute(name, value); };
  dom.Node.prototype.removeAttributeNS = function (_ns, name) { this.removeAttribute(name); };
  dom.Node.prototype.hasAttributeNS = function (_ns, name) { return this.attrs.has(name); };
  dom.Node.prototype.insertBefore = function (node, ref) {
    if (node.parentNode) node.remove();
    node.parentNode = this;
    const idx = ref ? this.childNodes.indexOf(ref) : -1;
    if (idx < 0) this.childNodes.push(node);
    else this.childNodes.splice(idx, 0, node);
    return node;
  };
  dom.Node.prototype.removeChild = function (node) {
    const idx = this.childNodes.indexOf(node);
    if (idx >= 0) { this.childNodes.splice(idx, 1); node.parentNode = null; }
    return node;
  };
  dom.Node.prototype.hasAttribute = function (name) { return this.attrs.has(name); };

  const timers = new Map();
  let timerSeq = 0;
  const rafs = new Map();
  let rafSeq = 0;
  const cancelledRafs = [];
  const context = vm.createContext({
    console,
    document: dom.document,
    Node: dom.Node,
    Element: dom.Element,
    window: { addEventListener() {} },
    navigator: { platform: 'Linux', userAgent: 'Node' },
    setTimeout: (fn, ms) => { const id = ++timerSeq; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
    AbortController,
    requestAnimationFrame: (cb) => { const id = ++rafSeq; rafs.set(id, cb); return id; },
    cancelAnimationFrame: (id) => { cancelledRafs.push(id); rafs.delete(id); },
  });
  const userTurnCalls = [];
  const fakeApi = {
    agent: async () => { throw new Error('managed rail must not read full agent detail'); },
    terminalUserTurns: async (id, q, opts) => {
      userTurnCalls.push({ id, q, etag: opts.conditional?.etag });
      return {
        notModified: false, etag: '"e1"',
        data: { identity: { run: 'run-1', engine: 'claude', session: 's1' }, userTurns: [
          { id: 'u1:1', nativeId: 'u1', offset: 0, text: 'first prompt' },
          { id: 'u2:1', nativeId: 'u2', offset: 120, text: 'second prompt' },
        ] },
      };
    },
  };
  const modules = new Map();
  async function load(specifier) {
    if (modules.has(specifier)) return modules.get(specifier);
    let mod;
    if (specifier === './agentrail.js') mod = new vm.SourceTextModule(railSrc, { context, identifier: jsPath('agentrail.js') });
    else if (specifier === './agentrail-model.js') mod = new vm.SourceTextModule(modelSrc, { context, identifier: jsPath('agentrail-model.js') });
    else if (specifier === './util.js') mod = new vm.SourceTextModule(utilSrc, { context, identifier: jsPath('util.js') });
    else if (specifier === './delivery-model.js') mod = new vm.SourceTextModule(deliveryModelSrc, { context, identifier: jsPath('delivery-model.js') });
    else if (specifier === './state.js') mod = new vm.SyntheticModule(['app'], function () { this.setExport('app', { wsId: 'ws-1' }); }, { context });
    else if (specifier === './api.js') mod = new vm.SyntheticModule(['apiFor'], function () { this.setExport('apiFor', () => fakeApi); }, { context });
    else if (specifier === './host-client.js') mod = new vm.SyntheticModule(['activeHostID'], function () { this.setExport('activeHostID', () => 'host-1'); }, { context });
    else if (specifier === './clipboard.js') mod = new vm.SyntheticModule(['copyText'], function () { this.setExport('copyText', () => {}); }, { context });
    else if (specifier === './commands.js') mod = new vm.SyntheticModule(['shortcutOf'], function () { this.setExport('shortcutOf', () => '⌘↑'); }, { context });
    else if (specifier === './perf.js') mod = new vm.SyntheticModule(['count'], function () { this.setExport('count', () => {}); }, { context });
    else if (specifier === './linkage.js') mod = new vm.SyntheticModule(['bracketed'], function () { this.setExport('bracketed', (s) => s); }, { context });
    else if (specifier === './drop-format.js') mod = new vm.SyntheticModule(['fmtBytes', 'mention'], function () { this.setExport('fmtBytes', () => ''); this.setExport('mention', (p) => p); }, { context });
    else if (specifier === './usage.js') mod = new vm.SyntheticModule(['dayClock'], function () { this.setExport('dayClock', () => ''); }, { context });
    else if (specifier === './clip-model.js') mod = new vm.SyntheticModule(['PASTE_IMAGE_TYPES'], function () { this.setExport('PASTE_IMAGE_TYPES', []); }, { context });
    else {
      const escaped = specifier.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
      const all = [railSrc, modelSrc, utilSrc, deliveryModelSrc].join('\n');
      const names = [...new Set([...all.matchAll(new RegExp(`(?:import|export)\\s+\\{([^}]+)\\}\\s+from\\s+'${escaped}'`, 'g'))]
        .flatMap((m) => m[1].split(',').map((n) => n.trim().split(/\s+as\s+/)[0]).filter(Boolean)))];
      mod = new vm.SyntheticModule(names, function () { for (const n of names) this.setExport(n, () => ''); }, { context });
    }
    modules.set(specifier, mod);
    if (mod instanceof vm.SourceTextModule) await mod.link(load);
    return mod;
  }
  const railMod = await load('./agentrail.js');
  await railMod.evaluate();
  const { AgentRail } = railMod.namespace;

  const paneEl = dom.document.createElement('div');
  const hostEl = dom.document.createElement('div');
  hostEl.clientHeight = 400;
  paneEl.clientWidth = 500;
  paneEl.append(hostEl);
  dom.document.body.append(paneEl);

  const pane = {
    id: 'term-a1', ws: 'ws-1', hostID: 'host-1', agent: { run: 'run-1' },
    floating: false, syncing: true, term: null, released: false,
    el: paneEl, host: hostEl, chat: null, info: {},
    sock: { open: true },
    inputGeometry: () => ({}),
    refit() {}, sendViewerReady() {}, showResync() {}, focus() {},
  };
  const rail = new AgentRail(pane);
  pane.rail = rail;
  await flush();
  assert.equal(rail.turns.length, 2);
  assert.equal(userTurnCalls.length, 1);
  assert.deepEqual(JSON.parse(JSON.stringify(userTurnCalls[0])), { id: 'term-a1', q: {}, etag: '' });

  // 1. armHint while syncing=true and term=null must not attach hooks or arm timer yet.
  rail.armHint();
  assert.ok(rail.hintUntil > 0);
  assert.equal(rail.termHooks.length, 0);
  assert.equal(rail.hintCheck, 0);

  // Create live term with two user prompts above viewport (rows 5 & 15; viewport at baseY=30..39).
  const scrollLog = [];
  const dataListeners = [];
  const lines = Array.from({ length: 40 }, (_, i) =>
    i === 5 ? '❯ first prompt' : i === 15 ? '❯ second prompt' : `output line ${i}`);
  let stickViewport = false;
  const buf = {
    type: 'normal', length: lines.length, baseY: 30, viewportY: 30, cursorY: 9,
    getLine: (i) => ({ isWrapped: false, translateToString: () => lines[i] }),
  };
  const term = {
    cols: 80, rows: 10,
    buffer: { active: buf, onBufferChange: () => ({ dispose() {} }) },
    onWriteParsed: () => ({ dispose() {} }),
    onScroll: () => ({ dispose() {} }),
    onData: (fn) => { dataListeners.push(fn); return { dispose() {} }; },
    onResize: () => ({ dispose() {} }),
    scrollToLine(y) { scrollLog.push(['line', y]); if (!stickViewport) buf.viewportY = y; },
    scrollToBottom() { scrollLog.push(['bottom']); buf.viewportY = buf.baseY; },
    scrollToTop() { scrollLog.push(['top']); buf.viewportY = 0; },
    registerMarker: () => ({ dispose() {} }),
    registerDecoration: () => ({ onRender() {}, dispose() {} }),
  };
  pane.term = term;

  // Replay DA/DSR onData before ready() cannot cancel the armed hint because hooks are not attached while syncing.
  for (const fn of dataListeners) fn('\x1b[?1;2c');
  assert.ok(rail.hintUntil > 0);

  // Execute the production TermFlow.ready() callback from terminals.js.
  const readyStart = termSrc.indexOf('      ready: () => {');
  const readyEnd = termSrc.indexOf('    });\n    this.parsedVersion =', readyStart);
  assert.ok(readyStart > 0 && readyEnd > readyStart, 'TermFlow.ready section found');
  const readyFn = vm.runInNewContext(`(function () { return ({ ${termSrc.slice(readyStart, readyEnd)} }).ready; })`, { bgPump() {}, term }).call(pane);
  readyFn();

  assert.equal(pane.syncing, false);
  assert.equal(rail.termRef, term, 'ready() attaches term hooks via scheduleHintCheck()');
  assert.ok(rail.hintCheck !== 0, 'ready() schedules hintCheck timer');

  // Fire the 250ms hintCheck timer -> hint button appears!
  const hintTimer = timers.get(rail.hintCheck);
  timers.delete(rail.hintCheck);
  hintTimer.fn();
  assert.ok(rail.hintEl && rail.hintEl.hidden === false, 'read-from-start hint shown after replay ready()');

  // hideHint cancels any pending hintCheck timer cleanly.
  rail.armHint();
  assert.ok(rail.hintCheck !== 0);
  const armedId = rail.hintCheck;
  rail.hideHint();
  assert.equal(rail.hintCheck, 0);
  assert.equal(timers.has(armedId), false, 'hideHint clears pending hintCheck timer');

  // 2. Rapid jumpTo -> jumpTo cancels stale reveal rAF so old target cannot fight new target.
  stickViewport = true;
  buf.viewportY = 30;
  scrollLog.length = 0;
  cancelledRafs.length = 0;
  rail.jumpTo(5);
  const firstRaf = rail.revealRaf;
  assert.ok(firstRaf > 0);
  rail.jumpTo(15);
  assert.ok(cancelledRafs.includes(firstRaf), 'second jumpTo cancels first reveal rAF');
  assert.equal(rafs.size, 1);
  // Drain current reveal rAF once: only row 15 is retried, never row 5.
  const [, cb15] = [...rafs][0];
  rafs.clear();
  cb15();
  assert.deepEqual(scrollLog, [['line', 5], ['line', 15], ['line', 15]]);

  // 3. step(+1) hitting bottom cancels pending reveal rAF so viewport is not pulled back up.
  stickViewport = false;
  buf.viewportY = 15;
  scrollLog.length = 0;
  assert.equal(rail.step(1), true);
  assert.equal(rail.revealRaf, 0, 'step(+1) to bottom cancels reveal rAF');
  assert.equal(rafs.size, 0);
  assert.equal(buf.viewportY, 30);

  // 4. dispose() cancels pending reveal rAF and ignores any already-captured callback.
  stickViewport = true;
  rail.jumpTo(5);
  const capturedCb = [...rafs.values()][0];
  const dispRaf = rail.revealRaf;
  scrollLog.length = 0;
  rail.dispose();
  assert.ok(cancelledRafs.includes(dispRaf), 'dispose cancels reveal rAF');
  assert.equal(rail.revealRaf, 0);
  capturedCb();
  assert.deepEqual(scrollLog, [], 'stale reveal callback is a no-op after dispose');
});
