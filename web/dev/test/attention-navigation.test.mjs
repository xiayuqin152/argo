// Independent reviewer reproductions. Production navigation/refresh/terminal/
// notification functions run in Node VM; HTTP, DOM and layout are local fakes.
// Original review assertions retained; the shared navigation import is production code.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';

const root = process.env.ARGO_NOTIFICATION_REVIEW_ROOT || path.resolve(import.meta.dirname, '../../..');
const { beginNavigation, navigationIntent } = await import(path.join(root, 'web/js/navigation.js'));
const { prepareAgentMembers } = await import(path.join(root, 'web/js/agent-members-model.js'));
const source = (name) => fs.readFileSync(path.join(root, 'web/js', name), 'utf8');
const cut = (text, start, end) => {
  const a = text.indexOf(start), b = text.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `missing source marker: ${start}`);
  return text.slice(a, b).replace(/^export /gm, '');
};
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };
const json = (value, status = 200) => new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });

globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible', hasFocus: () => false };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const { app, stampHost, hostFocused, focusRef, stillFocused } = await import(path.join(root, 'web/js/state.js'));
const { api, apiFor } = await import(path.join(root, 'web/js/api.js'));
const { HostScopedMap, setHostDirectory, setActiveHost, activeHostID, workspaceKey } = await import(path.join(root, 'web/js/host-client.js'));
const { autoResumeNote } = await import(path.join(root, 'web/js/agentstate.js'));
const { keepUnread } = await import(path.join(root, 'web/js/seen-all-model.js'));

const A = 'host-a', B = 'host-b';
const target = { hostID: A, ws: 'source-ws', run: 'source-run', terminal: 'shared-terminal' };
const card = (extra = {}) => ({ ...target, state: 'waiting', profile: 'Codex', engine: 'codex', title: 'Original source', ...extra });
const stopped = (extra = {}) => card({ state: 'error', errorAt: '2026-11-14T00:00:00Z',
  continue: { error: { error: '2026-11-14T00:00:00Z', status: 'stopped', reason: 'Stopped after the resume limit' } }, ...extra });

function page({ showTab = async () => false, attachBackground = async () => false,
  realNavigation = false, readRouter = async () => true, health = async () => true,
  readWorkspaces = async () => true, ready = Promise.resolve(), frames = null } = {}) {
  setHostDirectory([A, B].map((id) => ({ id, kind: 'remote', state: 'online' })));
  setActiveHost(A);
  app.wsId = target.ws;
  app.workspaces = [{ id: target.ws }, { id: 'other-ws' }, { id: 'user-ws' }];
  app.ui = { follow: {} };
  app.profiles = [{ name: 'Codex', engine: 'codex' }];
  for (const host of [A, B]) {
    app.agents.bound(host).clear();
    app.agentsByWs.bound(host).clear();
    app.terms.bound(host).clear();
  }
  const effects = [], warnings = [], notices = [], dialogs = [];
  const panes = new HostScopedMap(), tab = { id: 'tab', focus: null };
  const installPane = (agent) => panes.bound(agent.hostID || activeHostID()).set('terminal:' + agent.terminal, {
    hostID: agent.hostID || activeHostID(), ws: agent.ws, info: { alive: true }, ctx: 'root:/current', el: { isConnected: true },
    term: { textarea: { isConnected: true } }, focusInput() {},
    focus: () => effects.push({ kind: 'focus', hostID: agent.hostID || activeHostID(), ws: agent.ws, run: agent.run, terminal: agent.terminal }),
  });
  installPane(card());
  const userMove = (host, ws, agent = null) => {
    setActiveHost(host);
    app.wsId = ws;
    app.ui = { follow: {} };
    if (agent) {
      installPane(agent);
      app.agents.set(agent.run, agent);
      app.agentsByWs.set(agent.ws, [agent]);
    }
  };
  const refresh = vm.runInNewContext('const workspaceReads = new Map();\n'
    + cut(source('agents.js'), 'export async function refreshWs(', 'async function loadFollowDetail(')
    + cut(source('agents.js'), 'let switchCli = null;', '// ---------- live elapsed time')
    + '\n({ refreshWs, noteAutoResume, setSwitchCli });', {
    app, apiFor, hostFocused, stampHost, HostScopedMap, activeHostID, workspaceKey, AbortController, agentsEtags: new Map(), autoResumeNote, prepareAgentMembers,
    keepUnread: (list) => keepUnread(new Map(), list), catalogOf: () => ({ workspaces: app.workspaces }),
    autoLimitNotified: new HostScopedMap(), SWITCH_CLI_LABEL: '换 CLI 接着做…',
    inspector: null, allPanes: () => [], confirmAgents() {}, scheduleExpiry() {}, updateBadge() {}, bus: { emit() {} },
    toast: (...args) => warnings.push(args), agentNotice: (...args) => notices.push(args),
  });
  const term = vm.runInNewContext(cut(source('terminals.js'), 'export function focusTerminal(', '// N7: a press on a sidebar row')
    + '\n({ focusTerminal, openTerminal, paneOf });', {
    app, beginNavigation, activeHostID, stillFocused, apiFor, sameHostID: (a, b) => a === b,
    document: { activeElement: null },
    panes, termKey: (id) => 'terminal:' + id, isFloating: () => false,
    paneOf: (id, hostID = activeHostID()) => panes.bound(hostID).get('terminal:' + id), workspaceStatus: () => 'ready',
    tabOf: () => tab, cur: () => 'root:/current', bus: { emit() {} },
    activate() {}, renderTab() {}, T: () => ({ active: tab.id }),
    focusNextFrame: (fn, { valid } = {}) => { const apply = () => { if (!valid || valid()) fn(); }; if (frames) frames.push(apply); else apply(); },
    toast: (...args) => warnings.push(args), toastError: (...args) => warnings.push(args),
    adoptTerminal: () => assert.fail('these fixtures keep the requested source pane loaded'),
  });
  const focusAttention = vm.runInNewContext(cut(source('attention.js'), 'export async function focusAttention(', '// 「下一个等你处理的 Agent」') + '\nfocusAttention;');
  const openForkDialog = vm.runInNewContext(cut(source('fork.js'), 'export async function openForkDialog(', '// The fork runs;') + '\nopenForkDialog;', {
    app, beginNavigation, focusRef, stillFocused, apiFor, placedAll: { bound: () => new Set() }, term,
    ensureStylesheet: () => {}, asset: (p) => p,
    cliLabel: (value) => value, toast: (...args) => warnings.push(args),
    forkDialog: async (info) => { dialogs.push({ ...focusRef(), run: info.draftId, title: info.title, mode: info.mode }); return true; },
  });
  const main = source('main.js');
  const globals = {
    app, beginNavigation, navigationIntent, api, apiFor, activeHostID, focusRef, stillFocused, focusAttention, term,
    agents: { ...refresh, openDrawer: (run) => effects.push({ kind: 'drawer', hostID: activeHostID(), ws: app.wsId, run }) },
    switchWorkspace: async (ws) => {
      effects.push({ kind: 'workspace', hostID: activeHostID(), ws });
      if (app.wsId !== ws) app.ui = { follow: {} };
      app.wsId = ws;
    },
    focusHost: async (hostID, { ws, valid = () => true }) => {
      if (!valid()) return false;
      setActiveHost(hostID);
      await globals.switchWorkspace(ws);
      return true;
    },
    cancelUncommittedMove() {}, ready, noteJump() {}, openRaceCompare() {},
    attachBackgroundSession: attachBackground, openSessionView() {}, overview: { openOverview() {} }, openSessions() {},
    browser: { showTab }, openForkDialog, toast: (...args) => warnings.push(args),
  };
  const entry = cut(main, '  attention: (target, intent = beginNavigation()) => ready.then(async () => {', '\n  }),\n}') + '\n  }),';
  const attention = vm.runInNewContext('let userMoved = false;\n'
    + cut(main, 'async function openWorkspace(', '\n// U133 P2:')
    + '\n' + cut(main, 'const attentionIO = {', '\ninstallKeys({')
    + '\n({' + entry + '\n}).attention;', globals);
  const userSwitchWorkspace = vm.runInNewContext('let wsSeq = 0, listRead = null, codeFocusReturn = null;\n'
    + cut(main, 'async function switchWorkspace(', '// Same-workspace switch:') + '\nswitchWorkspace;', {
    app, beginNavigation, activeHostID, HostScopedMap, window: { innerWidth: 1200 },
    sidebar: { revealWorkspace() {} }, closeMenu() {}, closeTabSearch() {}, closeSettingsForNavigation() {},
    term: { workspaceStatus: () => 'ready', leaveWorkspace() {}, workspaceSettling: () => false },
    focusHere() {}, retryWorkspaceTerminals() {}, prefetch: { claim: () => null }, saveUiNow() {},
    rememberWorkspace() {}, rememberFocus() {}, loadUi: () => ({ follow: {}, ctx: 'root:/current' }),
    applyLayout() {}, contextExists: () => true, firstContext: () => 'root:/current', linkUnknown: () => false,
    loadWorkspaceTerminals: async () => true, bus: { emit() {} }, showNoWorkspace() {},
    connectBridge() {}, connectUiEvents() {}, bridgeHandlers: {}, uiHooks: {}, code: { dropOtherWorkspaces() {} },
    initEditorStates() {}, collapseEditorWhenNarrow() {}, switchContext: () => true,
  });
  const userFocusHost = vm.runInNewContext('let moving = 0, moveSeq = 0, committedSeq = 0, userMoved = false;\n'
    + 'let wsSeq = 0, wsListSeq = 0, wsListLoading = false, wsListTimer = 0, termListRetryTimer = 0;\n'
    + 'let deepTerminalFocused = false, watched = null, wantWs = null;\n'
    + 'const cancelUncommittedMove = () => { if (moving && moveSeq > committedSeq) moveSeq++; };\n'
    + 'const moveSuperseded = (seq) => seq !== moveSeq && seq !== committedSeq;\n'
    + cut(main, 'async function focusHost(', '\nlet routerWarnedAt =') + '\nfocusHost;', {
    app, beginNavigation, navigationIntent, activeHostID, setActiveHost, HostScopedMap, clearTimeout,
    pageHostID: () => A, boot: { capabilities: [] },
    readRouter, warnRouterProblem() {}, hostDirectory: () => new Map([[A, {}], [B, {}]]),
    hostView: (id) => ({ id, online: true, capabilities: [] }), saveUiNow() {}, listsRead: new Set(), noteCatalog() {},
    catalogOf: () => ({ projects: [], workspaces: [{ id: target.ws }, { id: 'other-ws' }, { id: 'user-ws' }] }),
    retireEvents() {}, term: { retireHost() {} }, browser: { retireHost() {} },
    agents: { retireHost() {}, syncWorkspaces() { effects.push({ kind: 'sync', hostID: activeHostID() }); } },
    closeMenu() {}, closeTabSearch() {}, closeDialogs() {}, closePalette() {}, closeSettingsForNavigation() {},
    overview: { closeOverview() {} }, bus: { emit() {} }, retireHost() {}, unsubscribeFeed() {},
    connectBridge() {}, connectUiEvents() {}, bridgeHandlers: {}, uiHooks: {},
    loadUi: () => ({ follow: {}, ctx: 'root:/current' }), applyLayout() {},
    store: { get: () => null }, storageSlot: () => 'last', LAYOUT_LAST_WS: 'last',
    switchWorkspace: userSwitchWorkspace, showHostLoading() {}, loadCatalog() {}, setCaps() {},
    loadHostHealth: health, readWorkspaces, sidebar: { render() {} },
  });
  if (realNavigation) {
    globals.switchWorkspace = userSwitchWorkspace;
    globals.focusHost = userFocusHost;
  }
  return { attention, effects, warnings, notices, dialogs, installPane, userMove, userSwitchWorkspace, userFocusHost, term, ...refresh };
}

function stoppedToast(p) {
  const original = stopped();
  app.agents.bound(A).set(original.run, original);
  app.agentsByWs.bound(A).set(original.ws, [original]);
  p.noteAutoResume(original);
  p.noteAutoResume(original);
  assert.equal(p.warnings.length, 1, 'identical errors remain deduplicated');
  assert.equal(p.notices.length, 1);
  return { original, action: p.warnings[0][2].action };
}

for (const move of ['host', 'workspace']) test(`original scout: delayed refresh cannot focus after ${move} collision`, async () => {
  const p = page(), started = deferred(), reading = deferred(), requests = [];
  globalThis.fetch = async (url) => {
    requests.push(String(url));
    if (String(url).includes('?ws=')) { started.resolve(); await reading.promise; return json([card()]); }
    return json(card());
  };
  const navigation = p.attention(target);
  await started.promise;
  if (move === 'host') p.userMove(B, 'other-ws', card({ hostID: B, ws: 'other-ws', run: 'unrelated-run' }));
  else p.userMove(A, 'other-ws', card({ hostID: A, ws: 'other-ws', run: 'unrelated-run' }));
  reading.resolve();
  assert.equal(await navigation, false);
  assert.equal(p.effects.some((e) => e.kind === 'focus' || e.kind === 'drawer'), false);
  assert.ok(requests.every((url) => url.includes('/hosts/' + A + '/')));
});

test('same-scope managed notification still focuses its validated source', async () => {
  const p = page();
  globalThis.fetch = async (url) => json(String(url).includes('?ws=') ? [card()] : card());
  assert.equal(await p.attention(target), true);
  assert.deepEqual(p.effects.filter((e) => e.kind === 'focus').map((e) => [e.hostID, e.ws, e.run, e.terminal]),
    [[A, target.ws, target.run, target.terminal]]);
  assert.equal(p.effects.some((e) => e.kind === 'drawer'), false);
});

test('ABA: newer production workspace switches cancel an old notification after returning to its origin', async () => {
  const p = page(), started = deferred(), reading = deferred();
  globalThis.fetch = async (url) => {
    if (String(url).includes('?ws=')) { started.resolve(); await reading.promise; return json([card()]); }
    return json(card());
  };
  const navigation = p.attention(target);
  await started.promise;
  await p.userSwitchWorkspace('other-ws');
  await p.userSwitchWorkspace(target.ws);
  p.effects.length = 0;
  reading.resolve();
  assert.equal(await navigation, false, 'returning to equal scope values must not revive the old navigation');
  assert.deepEqual(p.effects, []);
});

test('ABA: production host moves cancel an old notification after returning to its origin', async () => {
  const p = page(), started = deferred(), reading = deferred();
  globalThis.fetch = async (url) => {
    if (String(url).includes('?ws=')) { started.resolve(); await reading.promise; return json([card()]); }
    return json(card());
  };
  const navigation = p.attention(target);
  await started.promise;
  await p.userFocusHost(B, { ws: 'other-ws' });
  await p.userFocusHost(A, { ws: target.ws });
  p.effects.length = 0;
  reading.resolve();
  assert.equal(await navigation, false, 'production host A→B→A must not revive the old navigation');
  assert.deepEqual(p.effects, []);
});

test('toast opens its validated A source after a B same-run collision without writes', async () => {
  const p = page(), { original, action } = stoppedToast(p), requests = [];
  p.userMove(B, 'other-ws', stopped({ hostID: B, ws: 'other-ws', title: 'Unrelated on B' }));
  globalThis.fetch = async (url, init) => {
    assert.equal(init.method, 'GET');
    requests.push(String(url));
    return json(String(url).includes('?ws=') ? [original] : original);
  };
  assert.equal(await action.run(), true);
  assert.deepEqual(p.dialogs, [{ hostID: A, wsID: target.ws, run: target.run, title: original.title, mode: 'handoff' }]);
  assert.deepEqual(p.effects.filter((e) => e.kind === 'focus').map((e) => [e.hostID, e.ws, e.run]), [[A, target.ws, target.run]]);
  assert.ok(requests.every((url) => url.includes('/hosts/' + A + '/')));
  assert.equal(p.warnings.length, 1, 'source refresh preserves error deduplication');
});

test('ABA: production workspace switches keep a toast source read cancelled after returning to the origin', async () => {
  const p = page(), { action } = stoppedToast(p), started = deferred(), reading = deferred();
  p.userMove(B, 'other-ws');
  globalThis.fetch = async (url) => {
    started.resolve(); await reading.promise;
    return json(String(url).includes('?ws=') ? [stopped()] : stopped());
  };
  const opening = action.run();
  await started.promise;
  await p.userSwitchWorkspace('user-ws');
  await p.userSwitchWorkspace('other-ws');
  p.effects.length = 0;
  reading.resolve();
  assert.equal(await opening, false);
  assert.deepEqual(p.effects, []);
  assert.deepEqual(p.dialogs, []);
});

for (const change of ['deleted', 'terminal', 'workspace']) test(`toast refuses ${change} source with button feedback`, async () => {
  const p = page(), { action } = stoppedToast(p);
  p.userMove(B, 'other-ws');
  globalThis.fetch = async (_url, init) => {
    assert.equal(init.method, 'GET');
    return change === 'deleted' ? json({ error: '原 Agent 已经删除' }, 404)
      : json(stopped(change === 'terminal' ? { terminal: 'replacement-terminal' } : { ws: 'moved-ws' }));
  };
  assert.equal(await action.run(), false);
  assert.equal(p.effects.some((e) => e.kind === 'focus' || e.kind === 'drawer'), false);
  assert.deepEqual(p.dialogs, []);
  assert.match(p.warnings.at(-1)[0], change === 'deleted' ? /原 Agent 已经删除/ : /已改变/);
});

test('browser notification cannot reveal a same-id tab after its scope changes while showTab waits', async () => {
  const started = deferred();
  let timer, currentTab = null;
  const effects = [];
  const browserPane = {
    key: 'B-browser', st: { run: 'unrelated-run' }, cur: () => currentTab, frame: () => ({ visible: true }),
    show: (id) => effects.push({ kind: 'show', hostID: activeHostID(), ws: app.wsId, id }),
  };
  const showTab = vm.runInNewContext(cut(source('browser.js'), 'export async function showTab(', 'export function newBrowserPane') + '\nshowTab;', {
    Date: { now: () => 0 }, setTimeout: (fn) => { timer = fn; started.resolve(); },
    beginNavigation, activeHostID, stillFocused, tabById: () => currentTab, app, groups: [], workspace: target.ws,
    paneOf: () => null, undismiss() {},
    findPane: (predicate) => currentTab && predicate(browserPane) ? browserPane : null,
    revealPane: (key) => effects.push({ kind: 'reveal', hostID: activeHostID(), ws: app.wsId, key }),
    addSessionBrowser: () => assert.fail('the visible colliding pane should be reused'),
  });
  const p = page({ showTab });
  globalThis.fetch = async (url) => json(String(url).includes('?ws=') ? [card()] : card());
  const navigation = p.attention({ ...target, tab: 'shared-tab' });
  await started.promise;
  p.userMove(B, 'other-ws');
  currentTab = { id: 'shared-tab', group: null };
  timer();
  await navigation.catch(() => {});
  assert.deepEqual(effects.filter((e) => e.hostID === B), [], 'the old showTab must not reveal B after the user moved');
});

test('background notification cannot adopt and focus on another host with the same workspace id', async () => {
  const started = deferred(), reading = deferred(), effects = [];
  let requestHost = null;
  const attachBackground = vm.runInNewContext(cut(source('background.js'), 'export async function attachBackgroundSession(', '// FT149-01') + '\nattachBackgroundSession;', {
    app, beginNavigation, stillFocused, activeHostID, defaultSize: () => ({}),
    apiFor: (hostID) => ({ attachBackground: async () => {
      requestHost = hostID; started.resolve(); await reading.promise;
      return { id: 'background-terminal', ws: target.ws, alive: true };
    } }),
    adoptTerminal: () => effects.push({ kind: 'adopt', requestHost, hostID: activeHostID(), ws: app.wsId }),
    focusTerminal: () => effects.push({ kind: 'focus', requestHost, hostID: activeHostID(), ws: app.wsId }),
  });
  const p = page({ attachBackground });
  const navigation = p.attention({ ...target, run: 'background:["Claude Code","job-1"]', terminal: 'background-terminal' });
  await started.promise;
  p.userMove(B, target.ws);
  reading.resolve();
  await navigation.catch(() => {});
  assert.equal(requestHost, A);
  assert.deepEqual(effects, [], 'the A reply must not adopt/focus in B merely because workspace ids match');
});

for (const change of ['deleted', 'terminal']) test(`fork profiles wait revalidates a ${change} source before constructing the dialog`, async () => {
  setHostDirectory([A, B].map((id) => ({ id, kind: 'remote', state: 'online' })));
  setActiveHost(A);
  app.wsId = target.ws;
  app.ui = { follow: {} };
  app.profiles = [];
  const original = stopped(), started = deferred(), profiles = deferred(), warnings = [];
  app.agentsByWs.bound(A).set(target.ws, [original]);
  const forkSource = source('fork.js');
  const dialogPrefix = cut(forkSource, 'let open = false;', '  const recent =')
    + '\n  return { reachedDialogBody: true, src };\n}\n';
  const openForkDialog = vm.runInNewContext(cut(forkSource, 'export async function openForkDialog(', '// The fork runs;')
    + '\n' + dialogPrefix + '\nopenForkDialog;', {
    app, beginNavigation, focusRef, stillFocused, placedAll: { bound: () => new Set() }, term: { paneOf: () => null },
    ensureStylesheet: () => {}, asset: (p) => p,
    cliLabel: (value) => value, toast: (...args) => warnings.push(args),
    apiFor: () => ({ profiles: async () => { started.resolve(); await profiles.promise; return [{ name: 'Codex', engine: 'codex' }]; } }),
  });
  const opening = openForkDialog(target.run, { mode: 'handoff', target });
  await started.promise;
  app.agentsByWs.bound(A).set(target.ws, change === 'deleted' ? [] : [stopped({ terminal: 'replacement-terminal' })]);
  profiles.resolve();
  const result = await opening;
  assert.equal(result, false, 'a changed source must stop before the real dialog body');
  assert.equal(warnings.length > 0, true);
});

// Exercise the unchanged production host/workspace navigation as the entry's
// own navigation too, including a committed move's required final work.
for (const entry of ['notification', 'toast']) test(`${entry} keeps its own intent through real cross-host navigation`, async () => {
  const p = page({ realNavigation: true });
  const original = stopped();
  let action;
  if (entry === 'toast') ({ action } = stoppedToast(p));
  p.userMove(B, 'other-ws');
  globalThis.fetch = async url => json(String(url).includes('?ws=') ? [original] : original);
  assert.equal(await (action ? action.run() : p.attention(target)), true);
  assert.equal(activeHostID(), A);
  assert.equal(app.wsId, target.ws);
  assert.deepEqual(p.effects.filter(e => e.kind === 'focus').map(e => [e.hostID, e.ws, e.run]), [[A, target.ws, target.run]]);
  assert.equal(p.effects.filter(e => e.kind === 'sync').length, 1);
  assert.equal(p.dialogs.length, entry === 'toast' ? 1 : 0);
});

test('native notification pending before ready is cancelled by a later production navigation', async () => {
  const ready = deferred(), p = page({ realNavigation: true, ready: ready.promise });
  globalThis.fetch = () => assert.fail('cancelled entry must not issue a source GET');
  const pending = p.attention(target);
  await p.userSwitchWorkspace(target.ws);
  ready.resolve();
  assert.equal(await pending, false);
  assert.deepEqual(p.effects, []);
});

test('router wait plus workspace ABA never commits an old native notification host move', async () => {
  const started = deferred(), router = deferred();
  const p = page({ realNavigation: true, readRouter: async () => { started.resolve(); await router.promise; return true; } });
  p.userMove(B, 'other-ws');
  globalThis.fetch = () => assert.fail('uncommitted cancelled move must not read the source');
  const pending = p.attention(target);
  await started.promise;
  await p.userSwitchWorkspace('user-ws');
  await p.userSwitchWorkspace('other-ws');
  router.resolve();
  assert.equal(await pending, false);
  assert.equal(activeHostID(), B);
  assert.deepEqual(p.effects, []);
});

test('after host commit, workspace ABA cancels the old notification while host cleanup still completes', async () => {
  const started = deferred(), health = deferred();
  const p = page({ realNavigation: true, health: async () => { started.resolve(); await health.promise; return true; } });
  p.userMove(B, 'other-ws');
  globalThis.fetch = () => assert.fail('cancelled entry must stop before reading an Agent');
  const pending = p.attention(target);
  await started.promise;
  assert.equal(activeHostID(), A);
  assert.equal(app.wsId, target.ws);
  await p.userSwitchWorkspace('user-ws');
  await p.userSwitchWorkspace(target.ws);
  health.resolve();
  assert.equal(await pending, false);
  assert.deepEqual(p.effects, [{ kind: 'sync', hostID: A }]);
});

for (const entry of ['notification', 'toast']) test(`a same-scope terminal choice permanently cancels a pending ${entry}`, async () => {
  const p = page(), started = deferred(), reading = deferred();
  const { action } = stoppedToast(p);
  globalThis.fetch = async url => { started.resolve(); await reading.promise; return json(String(url).includes('?ws=') ? [stopped()] : stopped()); };
  const pending = entry === 'toast' ? action.run() : p.attention(target);
  await started.promise;
  assert.equal(p.term.focusTerminal(target.terminal), true);
  p.effects.length = 0;
  reading.resolve();
  assert.equal(await pending, false);
  assert.deepEqual(p.effects, []);
  assert.deepEqual(p.dialogs, []);
});

test('a second notification wins over the first even with identical scope values', async () => {
  const p = page(), started = deferred(), reading = deferred();
  const newer = card({ run: 'new-run', terminal: 'new-terminal' });
  p.installPane(newer);
  globalThis.fetch = async url => {
    if (String(url).endsWith('/' + target.run + '?images=0')) { started.resolve(); await reading.promise; return json(card()); }
    return json(String(url).includes('?ws=') ? [card(), newer] : newer);
  };
  const old = p.attention(target);
  await started.promise;
  assert.equal(await p.attention(newer), true);
  reading.resolve();
  assert.equal(await old, false);
  assert.deepEqual(p.effects.filter(e => e.kind === 'focus').map(e => e.run), ['new-run']);
});

test('toast source GET remains cancelled after real host A to B to A navigation', async () => {
  const p = page(), { action } = stoppedToast(p), started = deferred(), reading = deferred();
  globalThis.fetch = async url => { started.resolve(); await reading.promise; return json(String(url).includes('?ws=') ? [stopped()] : stopped()); };
  const pending = action.run();
  await started.promise;
  await p.userFocusHost(B, { ws: 'other-ws' });
  await p.userFocusHost(A, { ws: target.ws });
  p.effects.length = 0;
  reading.resolve();
  assert.equal(await pending, false);
  assert.deepEqual(p.effects, []);
  assert.deepEqual(p.dialogs, []);
});

test('a deferred terminal focus frame stays cancelled after a workspace round trip', async () => {
  const frames = [], p = page({ frames });
  globalThis.fetch = async url => json(String(url).includes('?ws=') ? [card()] : card());
  assert.equal(await p.attention(target), true);
  assert.equal(frames.length, 1);
  await p.userSwitchWorkspace('other-ws');
  await p.userSwitchWorkspace(target.ws);
  p.effects.length = 0;
  frames.forEach(fn => fn());
  assert.deepEqual(p.effects, []);
});

function browserWait() {
  const started = deferred(), effects = [];
  let timer, tab = null;
  const pane = { key: 'browser', st: { run: target.run }, cur: () => tab, frame: () => ({ visible: true }),
    show: id => effects.push(['show', activeHostID(), app.wsId, id]) };
  const showTab = vm.runInNewContext(cut(source('browser.js'), 'export async function showTab(', 'export function newBrowserPane') + '\nshowTab;', {
    beginNavigation, activeHostID, stillFocused, app, Date: { now: () => 0 },
    setTimeout: fn => { timer = fn; started.resolve(); }, tabById: () => tab, groups: [], workspace: target.ws,
    paneOf: () => null, undismiss: () => effects.push(['undismiss']),
    findPane: predicate => tab && predicate(pane) ? pane : null,
    revealPane: (key, opts) => { assert.equal(opts.valid(), true); effects.push(['reveal', activeHostID(), app.wsId, key]); },
    addSessionBrowser: () => assert.fail('a visible pane already exists'),
  });
  return { showTab, started: started.promise, effects, finish() { tab = { id: 'tab', group: null }; timer(); } };
}
for (const change of ['none', 'workspace ABA', 'host ABA', 'same-scope terminal']) test(`direct showTab wait handles ${change} before any pane side effect`, async () => {
  const p = page(), b = browserWait();
  const pending = b.showTab('tab', { run: target.run });
  await b.started;
  if (change === 'workspace ABA') { await p.userSwitchWorkspace('other-ws'); await p.userSwitchWorkspace(target.ws); }
  if (change === 'host ABA') { await p.userFocusHost(B, { ws: target.ws }); await p.userFocusHost(A, { ws: target.ws }); }
  if (change === 'same-scope terminal') p.term.focusTerminal(target.terminal);
  b.finish();
  assert.equal(await pending, change === 'none');
  assert.deepEqual(b.effects, change === 'none' ? [['undismiss'], ['show', A, target.ws, 'tab'], ['reveal', A, target.ws, 'browser']] : []);
});

for (const change of ['none', 'workspace ABA', 'host ABA', 'same-scope terminal']) test(`direct background attach handles ${change} and retains the requested server session`, async () => {
  const p = page(), started = deferred(), reply = deferred(), effects = [], requests = [];
  const serverSessions = new Set();
  const attach = vm.runInNewContext(cut(source('background.js'), 'export async function attachBackgroundSession(', '// FT149-01') + '\nattachBackgroundSession;', {
    app, beginNavigation, activeHostID, stillFocused, defaultSize: () => ({}),
    apiFor: hostID => ({ attachBackground: async body => {
      requests.push([hostID, body.ws, body.id]); serverSessions.add(body.id); started.resolve(); await reply.promise;
      return { id: 'attached', ws: target.ws, alive: true };
    }, deleteTerminal: () => assert.fail('navigation cancellation never deletes a server session') }),
    adoptTerminal: info => effects.push(['adopt', info.hostID, activeHostID(), info.ws]),
    focusTerminal: (id, opts) => { assert.equal(opts.intent(), true); assert.equal(opts.valid(), true); effects.push(['focus', activeHostID(), app.wsId, id]); },
  });
  const pending = attach({ ws: target.ws, profile: 'Claude Code', id: 'job' });
  await started.promise;
  if (change === 'workspace ABA') { await p.userSwitchWorkspace('other-ws'); await p.userSwitchWorkspace(target.ws); }
  if (change === 'host ABA') { await p.userFocusHost(B, { ws: target.ws }); await p.userFocusHost(A, { ws: target.ws }); }
  if (change === 'same-scope terminal') p.term.focusTerminal(target.terminal);
  reply.resolve();
  assert.equal(await pending, change === 'none');
  assert.deepEqual(requests, [[A, target.ws, 'job']]);
  assert.equal(serverSessions.has('job'), true);
  assert.deepEqual(effects, change === 'none' ? [['adopt', A, A, target.ws], ['focus', A, target.ws, 'attached']] : []);
});

for (const change of ['none', 'workspace ABA', 'host ABA', 'workspace replaced', 'deleted', 'terminal replaced']) test(`fork profiles barrier handles ${change} before constructing a modal`, async () => {
  const p = page(), started = deferred(), profiles = deferred(), warnings = [];
  app.profiles = [];
  app.agentsByWs.bound(A).set(target.ws, [stopped()]);
  const forkSource = source('fork.js');
  const prefix = cut(forkSource, 'let open = false;', '  const recent =') + '\n return { reachedDialogBody: true, src };\n}\n';
  const open = vm.runInNewContext(cut(forkSource, 'export async function openForkDialog(', '// The fork runs;') + '\n' + prefix + '\nopenForkDialog;', {
    app, beginNavigation, focusRef, stillFocused, placedAll: { bound: () => new Set() }, term: { paneOf: () => null },
    ensureStylesheet: () => {}, asset: (p) => p,
    cliLabel: value => value, toast: (...args) => warnings.push(args),
    apiFor: hostID => ({ profiles: async () => { assert.equal(hostID, A); started.resolve(); await profiles.promise; return [{ name: 'Codex', engine: 'codex' }]; } }),
  });
  const pending = open(target.run, { mode: 'handoff', target });
  await started.promise;
  if (change === 'workspace ABA') { await p.userSwitchWorkspace('other-ws'); await p.userSwitchWorkspace(target.ws); }
  if (change === 'host ABA') { await p.userFocusHost(B, { ws: target.ws }); await p.userFocusHost(A, { ws: target.ws }); }
  if (change === 'workspace replaced') app.agentsByWs.bound(A).set(target.ws, [stopped({ ws: 'moved' })]);
  if (change === 'deleted') app.agentsByWs.bound(A).set(target.ws, []);
  if (change === 'terminal replaced') app.agentsByWs.bound(A).set(target.ws, [stopped({ terminal: 'new' })]);
  const newerProfiles = [{ name: 'New host catalog', engine: 'claude' }];
  if (change.endsWith('ABA')) app.profiles = newerProfiles;
  profiles.resolve();
  const result = await pending;
  if (change === 'none') { assert.equal(result.reachedDialogBody, true); assert.equal(result.src.draftId, target.run); }
  else assert.equal(result, false);
  if (change === 'deleted') assert.match(warnings.at(-1)[0], /已经不在/);
  if (change.endsWith('replaced')) assert.match(warnings.at(-1)[0], /工作区或终端已改变/);
  if (change.endsWith('ABA')) assert.equal(app.profiles, newerProfiles, 'cancelled profiles must not overwrite a newer host catalog');
});

test('boot workspace restoration preserves a native notification received before ready', async () => {
  const ready = deferred(), p = page({ realNavigation: true, ready: ready.promise });
  globalThis.fetch = async url => json(String(url).includes('?ws=') ? [card()] : card());
  const pending = p.attention(target);
  // Execute boot's actual switch call, with only its loaded workspace supplied.
  const bootOpening = cut(source('main.js'), '  const opening = switchWorkspace(first?', '\n  if (bootDown)') + '\nopening;';
  await vm.runInNewContext(bootOpening, { first: { id: 'other-ws' }, switchWorkspace: p.userSwitchWorkspace, navigationIntent });
  ready.resolve();
  assert.equal(await pending, true);
  assert.deepEqual(p.effects.filter(e => e.kind === 'focus').map(e => [e.hostID, e.ws, e.run]), [[A, target.ws, target.run]]);
});

for (const moved of [false, true]) test(`cold workspace catalog ${moved ? 'refuses a newer navigation' : 'preserves its originating intent'}`, async () => {
  const p = page(), started = deferred(), reading = deferred(), intent = beginNavigation();
  const synced = [];
  app.wsId = null;
  const readWorkspaces = vm.runInNewContext(`let wsListLoading = false, wsListTimer = 0, wsListSeq = 0, wsListPermanentStop = false;
    let wantWs = { hostID: '${A}', wsID: '${target.ws}', ctx: null, intent };
    const listsRead = new Set();\n`
    + cut(source('main.js'), 'async function readWorkspaces(', '// The focused host\'s lists') + '\nreadWorkspaces;', {
    app, intent, beginNavigation, navigationIntent, activeHostID, clearTimeout, stampHost,
    agents: { syncWorkspaces: () => synced.push(activeHostID()) },
    wsListCycle: { reset() {} }, linkUnknown: () => false, applyLayout() {}, noteCatalog() {}, bus: { emit() {} },
    sidebar: { setLoadError() {} }, document: { documentElement: { dataset: { ready: '1' } } },
    pageHostID: () => B, store: { get: () => null }, storageSlot: () => 'last', LAYOUT_LAST_WS: 'last',
    switchWorkspace: p.userSwitchWorkspace, settleNoWorkspace() {},
    classifyListError: e => { throw e; },
    apiFor: hostID => ({ workspaces: async () => { assert.equal(hostID, A); started.resolve(); await reading.promise; return [{ id: target.ws }]; },
      projects: async () => [], projectLayout: async () => ({ groups: [], pinnedWorkspaces: [] }) }),
  });
  const pending = readWorkspaces({ manual: true });
  await started.promise;
  if (moved) { await p.userSwitchWorkspace('other-ws'); await p.userSwitchWorkspace(null); }
  reading.resolve();
  assert.equal(await pending, true);
  assert.deepEqual(synced, [A], 'the successful catalog read resubscribes its owning host once');
  assert.equal(app.wsId, moved ? null : target.ws);
  assert.equal(intent(), !moved);
});

function contextNavigation(p) {
  const switchContext = vm.runInNewContext(cut(source('main.js'), 'function switchContext(', '\nfunction cycleContext(') + '\nswitchContext;', {
    app, beginNavigation, closeSettingsForNavigation() {}, contextExists: () => true, focusHere() {},
    performance, saveUiNow() {}, touchMru() {}, term: { showContext() {} }, code: { show() {} }, sidebar: { render() {} },
    contextLabel: () => ({ name: 'Source' }), setTitle() {}, bus: { emit() {} },
    watchContext() {}, refreshIndex() {}, window: {},
  });
  return switchContext;
}

test('a same-workspace context round trip cancels a pending notification', async () => {
  const p = page(), changeContext = contextNavigation(p), started = deferred(), reading = deferred();
  app.ui.ctx = 'root:/current';
  globalThis.fetch = async url => { started.resolve(); await reading.promise; return json(String(url).includes('?ws=') ? [card()] : card()); };
  const pending = p.attention(target);
  await started.promise;
  changeContext('root:/other');
  changeContext('root:/current');
  reading.resolve();
  assert.equal(await pending, false);
  assert.deepEqual(p.effects, []);
});

test('owned context changes and passive redraws keep the originating navigation alive', async () => {
  const p = page(), changeContext = contextNavigation(p), intent = beginNavigation();
  app.ui.ctx = 'root:/current';
  assert.equal(changeContext('root:/other', { intent }), true);
  assert.equal(intent(), true);
  assert.equal(changeContext('root:/other', { force: true, passive: true }), true);
  assert.equal(intent(), true);
  assert.equal(p.term.focusTerminal(target.terminal, { intent }), true);
  assert.equal(intent(), true);
});

test('real user input cancels pending focus while programmatic input keeps its own intent', () => {
  const handlers = new Map();
  vm.runInNewContext('let userMoved = false;\n' + cut(source('main.js'), "for (const ev of ['pointerdown', 'keydown'])", '// Capabilities and home directory'), {
    beginNavigation, window: { addEventListener: (type, handler) => handlers.set(type, handler) },
  });
  for (const type of ['pointerdown', 'keydown']) {
    const intent = beginNavigation();
    handlers.get(type)({ isTrusted: false });
    assert.equal(intent(), true);
    handlers.get(type)({ isTrusted: true });
    assert.equal(intent(), false);
    beginNavigation();
    assert.equal(intent(), false, 'a later interaction never revives the old check');
  }
});

test('UX-35: cycleContext passes { focus: true } to switchContext and invokes focusHere, returning false for < 2 contexts', () => {
  let focused = 0;
  let order = [{ key: 'root:/a' }, { key: 'root:/b' }, { key: 'root:/c' }];
  const localApp = { wsId: 'ws', ws: { name: 'W' }, ui: { ctx: 'root:/a', moreOpen: false, collapsed: [] } };
  const calls = [];
  const code = cut(source('main.js'), 'function switchContext(', '\n// git: the "watch" feed');
  const { cycleContext } = vm.runInNewContext(`${code}\n({ cycleContext });`, {
    app: localApp, beginNavigation, closeSettingsForNavigation() {}, contextExists: () => true,
    focusHere() { focused++; }, performance, saveUiNow() {}, touchMru() {},
    term: { showContext(ctx) { calls.push(ctx); } }, code: { show() {} },
    sidebar: { currentTree: () => ({}), render() {} },
    visibleOrder: () => order,
    contextLabel: (_ws, ctx) => ({ name: ctx }), setTitle() {}, bus: { emit() {} },
    watchContext() {}, refreshIndex() {}, window: {},
  });
  assert.equal(cycleContext(1), true);
  assert.equal(localApp.ui.ctx, 'root:/b');
  assert.equal(focused, 1, 'cycleContext(1) must focus the new context');

  assert.equal(cycleContext(-1), true);
  assert.equal(localApp.ui.ctx, 'root:/a');
  assert.equal(focused, 2, 'cycleContext(-1) must focus the previous context');

  assert.equal(cycleContext(-1), true);
  assert.equal(localApp.ui.ctx, 'root:/c');
  assert.equal(focused, 3, 'wrapping backward must focus the wrapped context');

  order = [{ key: 'root:/c' }];
  assert.equal(cycleContext(1), false, '< 2 contexts returns false');
  assert.equal(focused, 3);
});

test('BUG-04/05/22: redundant same-host focusHost without ws preserves in-flight attention/jump navigation', async () => {
  const started = deferred(), reading = deferred();
  const p = page({ realNavigation: true });
  globalThis.fetch = async (url) => {
    if (String(url).includes('?ws=')) { started.resolve(); await reading.promise; return json([card()]); }
    return json(card());
  };
  const nav = p.attention(target);
  await started.promise;
  // Redundant focusHost on the already-active host with no ws (e.g. closed-window shell replay)
  // must NOT bump navigationSeq and cancel the in-flight attention navigation.
  assert.equal(await p.userFocusHost(A), true);
  reading.resolve();
  assert.equal(await nav, true);
  assert.deepEqual(p.effects.filter((e) => e.kind === 'focus').map((e) => [e.hostID, e.ws, e.run]), [[A, target.ws, target.run]]);

  // Explicit workspace switch on the same host STILL bumps navigationSeq and cancels an in-flight attention.
  const started2 = deferred(), reading2 = deferred();
  p.effects.length = 0;
  globalThis.fetch = async (url) => {
    if (String(url).includes('?ws=')) { started2.resolve(); await reading2.promise; return json([card()]); }
    return json(card());
  };
  const nav2 = p.attention(target);
  await started2.promise;
  assert.equal(await p.userFocusHost(A, { ws: 'other-ws' }), true);
  reading2.resolve();
  assert.equal(await nav2, false);
  assert.equal(p.effects.some((e) => e.kind === 'focus'), false);
});

test('BUG-04/05/22: window.loom.jump switches host under one intent and routes background/debate/tab via focusAttention', async () => {
  const main = source('main.js');
  const shownTabs = [], attachedBg = [];
  const p = page({
    realNavigation: true,
    showTab: async (tab, run, opts) => { shownTabs.push({ tab, run, hostID: opts.hostID, ws: opts.ws }); return true; },
    attachBackground: async (body, opts) => { attachedBg.push({ ...body, hostID: opts.hostID }); return true; },
  });
  const jumpEntry = cut(main, '  jump: (target, intent = beginNavigation()) => ready.then(() => jumpTo(target, { intent })),', '\n  // FT62-04:');
  const jumpCode = cut(main, 'async function jumpTo(', '\nbrowser.initBrowser();');
  const openAgentCards = [];
  const jumpSandbox = {
    app, beginNavigation, navigationIntent, api, apiFor, activeHostID, focusRef, stillFocused,
    focusAttention: vm.runInNewContext(cut(source('attention.js'), 'export async function focusAttention(', '// 「下一个等你处理的 Agent」') + '\nfocusAttention;'),
    term: p.term,
    agents: { refreshWs: p.refreshWs, setSwitchCli() {}, openDrawer: (run) => p.effects.push({ kind: 'drawer', hostID: activeHostID(), ws: app.wsId, run }) },
    switchWorkspace: p.userSwitchWorkspace,
    focusHost: p.userFocusHost,
    cancelUncommittedMove() {},
    ready: Promise.resolve(),
    noteJump() {},
    openRaceCompare() {},
    attachBackgroundSession: async (body, opts) => { attachedBg.push({ ...body, hostID: opts.hostID }); return true; },
    openSessionView() {},
    overview: { openOverview() {}, closeOverview() {} },
    openSessions() {},
    browser: { showTab: async (tab, opts) => { shownTabs.push({ tab, run: opts.run, hostID: opts.hostID, ws: opts.ws }); return true; } },
    openForkDialog() {},
    toast: (...args) => p.warnings.push(args),
    EMPTY_ATTENTION: '没有等你处理的 Agent',
    cardOf: (t) => (app.agentsByWs.get(t.ws) || []).find((a) => a.run === t.run && a.terminal === t.terminal) || null,
    openAgentCard: async (c, stale, intent) => {
      if (stale() || !intent()) return false;
      openAgentCards.push({ hostID: activeHostID(), ws: c.ws, run: c.run, terminal: c.terminal });
      return true;
    },
  };
  const jump = vm.runInNewContext('let userMoved = false, answerWatch = null;\n'
    + cut(main, 'async function openWorkspace(', '\n// U133 P2:')
    + '\n' + cut(main, 'const attentionIO = {', '\ninstallKeys({')
    + '\n' + jumpCode
    + '\n({' + jumpEntry + '\n}).jump;', jumpSandbox);

  // 1. Cross-host normal jump from B to A under a single intent.
  p.userMove(B, 'other-ws');
  const remoteCard = card({ hostID: A, ws: target.ws, run: target.run, terminal: target.terminal });
  globalThis.fetch = async (url) => json(String(url).includes('?ws=') ? [remoteCard] : remoteCard);
  assert.equal(await jump({ hostID: A, ws: target.ws, run: target.run, terminal: target.terminal }), true);
  assert.equal(activeHostID(), A);
  assert.equal(app.wsId, target.ws);
  assert.deepEqual(openAgentCards, [{ hostID: A, ws: target.ws, run: target.run, terminal: target.terminal }]);

  // 2. Cross-host background: jump routes through focusAttention -> attachBackground.
  p.userMove(B, 'other-ws');
  assert.equal(await jump({ hostID: A, ws: target.ws, run: 'background:["Claude Code","bg-7"]', terminal: 'bg-t' }), true);
  assert.equal(activeHostID(), A);
  assert.deepEqual(attachedBg, [{ ws: target.ws, profile: 'Claude Code', id: 'bg-7', hostID: A }]);

  // 3. Cross-host debate: jump routes through focusAttention without calling io.agent.
  p.userMove(B, 'other-ws');
  p.effects.length = 0;
  globalThis.fetch = () => assert.fail('debate jump must not query /api/agents');
  assert.equal(await jump({ hostID: A, ws: target.ws, run: 'debate:deb-9', terminal: target.terminal }), true);
  assert.equal(activeHostID(), A);
  assert.deepEqual(p.effects.filter((e) => e.kind === 'focus').map((e) => [e.hostID, e.ws, e.terminal]), [[A, target.ws, target.terminal]]);

  // 4. Cross-host target.tab jump routes through focusAttention -> browser.showTab.
  p.userMove(B, 'other-ws');
  globalThis.fetch = async (url) => json(String(url).includes('?ws=') ? [remoteCard] : remoteCard);
  assert.equal(await jump({ hostID: A, ws: target.ws, run: target.run, terminal: target.terminal, tab: 'tab-42' }), true);
  assert.equal(activeHostID(), A);
  assert.deepEqual(shownTabs, [{ tab: 'tab-42', run: target.run, hostID: A, ws: target.ws }]);

  // 5. Pending jump before ready is cancelled if user navigates first.
  const delayedReady = deferred();
  jumpSandbox.ready = delayedReady.promise;
  const pendingJump = jump({ hostID: B, ws: 'other-ws', run: 'debate:deb-10', terminal: 't-x' });
  await p.userSwitchWorkspace('other-ws');
  delayedReady.resolve();
  assert.equal(await pendingJump, false);
});
