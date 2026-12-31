import { beginNavigation } from '../../js/navigation.js';
import { prepareAgentMembers } from '../../js/agent-members-model.js';
// Adapted from the independent notifications-scope-next scout's correctness
// counterexamples. Execute the production entry, refresh consumer and terminal
// opener; HTTP and layout effects stay local to this process.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import path from 'node:path';

globalThis.window = { addEventListener() {} };
globalThis.document = { addEventListener() {}, visibilityState: 'visible', hasFocus: () => false };
globalThis.localStorage = { getItem: () => null, setItem() {}, removeItem() {} };
const { app, stampHost, hostFocused, focusRef, stillFocused } = await import('../../js/state.js');
const { api, apiFor } = await import('../../js/api.js');
const { HostScopedMap, setHostDirectory, setActiveHost, activeHostID, workspaceKey } = await import('../../js/host-client.js');
const { autoResumeNote } = await import('../../js/agentstate.js');
const { keepUnread } = await import('../../js/seen-all-model.js');

const source = (name) => fs.readFileSync(process.env.ARGO_NOTIFICATION_SOURCE_ROOT
  ? path.join(process.env.ARGO_NOTIFICATION_SOURCE_ROOT, 'web/js', name)
  : new URL(`../../js/${name}`, import.meta.url), 'utf8');
const cut = (text, start, end) => {
  const a = text.indexOf(start), b = text.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, start);
  return text.slice(a, b).replace(/^export /gm, '');
};
const deferred = () => { let resolve; const promise = new Promise((r) => { resolve = r; }); return { promise, resolve }; };
const json = (v, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });
const A = 'host-a', B = 'host-b';
const target = { hostID: A, ws: 'source-ws', run: 'source-run', terminal: 'shared-terminal' };
const card = (extra = {}) => ({ ...target, state: 'waiting', profile: 'Codex', engine: 'codex', ...extra });

function page({ beforeHostOpen = async () => {}, afterHostOpen = async () => {} } = {}) {
  setHostDirectory([A, B].map((id) => ({ id, kind: 'remote', state: 'online' })));
  setActiveHost(A);
  app.wsId = target.ws;
  app.workspaces = [{ id: target.ws }, { id: 'other-ws' }];
  app.ui = { follow: {} };
  for (const host of [A, B]) {
    app.agents.bound(host).clear();
    app.agentsByWs.bound(host).clear();
    app.terms.bound(host).clear();
  }
  const effects = [], warnings = [], notices = [], dialogs = [];
  const panes = new Map(), tab = { id: 'tab', focus: null };
  const installPane = (agent) => panes.set('terminal:' + agent.terminal, {
    hostID: agent.hostID, ws: agent.ws, info: { alive: true }, ctx: 'root:/current', el: { isConnected: true },
    term: { textarea: { isConnected: true } }, focusInput() {},
    focus: () => effects.push({ kind: 'focus', ...agent }),
  });
  installPane(card());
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
    paneOf: (id) => panes.get('terminal:' + id), workspaceStatus: () => 'ready',
    tabOf: () => tab, cur: () => 'root:/current', bus: { emit() {} },
    activate() {}, renderTab() {}, T: () => ({ active: tab.id }),
    focusNextFrame: (fn, { valid }) => { if (valid()) fn(); },
    toast: (...args) => warnings.push(args), toastError: (...args) => warnings.push(args),
    adoptTerminal: () => assert.fail('tests keep the requested pane loaded'),
  });
  const focusAttention = vm.runInNewContext(cut(source('attention.js'), 'export async function focusAttention(', '// 「下一个等你处理的 Agent」') + '\nfocusAttention;');
  const openForkDialog = vm.runInNewContext(cut(source('fork.js'), 'export async function openForkDialog(', '// The fork runs;') + '\nopenForkDialog;', {
    app, beginNavigation, focusRef, stillFocused, apiFor, placedAll: { bound: () => new Set() }, term,
    ensureStylesheet: () => {}, asset: (p) => p,
    cliLabel: (v) => v, toast: (...args) => warnings.push(args),
    forkDialog: async (info) => { dialogs.push({ ...focusRef(), run: info.draftId, title: info.title, mode: info.mode }); return true; },
  });
  const main = source('main.js');
  const globals = {
    app, beginNavigation, api, apiFor, activeHostID, focusRef, stillFocused, focusAttention, term,
    agents: { ...refresh, openDrawer: (run) => effects.push({ kind: 'drawer', hostID: activeHostID(), ws: app.wsId, run }) },
    switchWorkspace: async (ws) => {
      effects.push({ kind: 'workspace', hostID: activeHostID(), ws }); app.wsId = ws;
      if (ws === target.ws) installPane(card());
    },
    focusHost: async (hostID, { ws, valid = () => true }) => {
      await beforeHostOpen();
      if (!valid()) return false;
      setActiveHost(hostID); await globals.switchWorkspace(ws); await afterHostOpen(); return true;
    },
    cancelUncommittedMove() {},
    ready: Promise.resolve(), noteJump() {}, openRaceCompare() {}, attachBackgroundSession() {},
    openSessionView() {}, overview: { openOverview() {} }, openSessions() {}, browser: { showTab() {} },
    openForkDialog, toast: (...args) => warnings.push(args),
  };
  const entry = cut(main, '  attention: (target, intent = beginNavigation()) => ready.then(async () => {', '\n  }),\n}') + '\n  }),';
  const attention = vm.runInNewContext(cut(main, 'async function openWorkspace(', '\n// U133 P2:')
    + '\n' + cut(main, 'const attentionIO = {', '\ninstallKeys({')
    + '\n({' + entry + '\n}).attention;', globals);
  // In r19 registration lived in fork.js; the fix routes it from main.js.
  vm.runInNewContext(cut(source('fork.js'), '// FT21-02:', '// UD-09 「用同样的上下文重试」'), { setSwitchCli: refresh.setSwitchCli, openForkDialog });
  return { attention, effects, warnings, notices, dialogs, installPane, openForkDialog, ...refresh };
}

for (const move of ['host', 'workspace']) test(`notification refresh cannot focus after a ${move} switch with a colliding terminal`, async () => {
  const p = page(), started = deferred(), reading = deferred(), requests = [];
  globalThis.fetch = async (url) => {
    requests.push(String(url));
    if (String(url).includes('?ws=')) { started.resolve(); await reading.promise; return json([card()]); }
    return json(card());
  };
  const navigation = p.attention(target);
  await started.promise;
  if (move === 'host') setActiveHost(B);
  app.wsId = 'other-ws';
  p.installPane(card({ hostID: activeHostID(), ws: app.wsId, run: 'unrelated-run' }));
  reading.resolve();
  assert.equal(await navigation, false);
  assert.equal(p.effects.some((e) => e.kind === 'focus' || e.kind === 'drawer'), false);
  assert.equal(app.wsId, 'other-ws');
  assert.equal(app.agentsByWs.bound(A).get(target.ws)[0].run, target.run);
  assert.ok(requests.every((url) => url.includes('/hosts/' + A + '/')));
});

test('a delayed initial Agent read cannot switch the workspace after the user moved', async () => {
  const p = page(), started = deferred(), reading = deferred();
  globalThis.fetch = async () => { started.resolve(); await reading.promise; return json(card()); };
  const navigation = p.attention(target);
  await started.promise;
  app.wsId = 'other-ws';
  reading.resolve();
  assert.equal(await navigation, false);
  assert.deepEqual(p.effects, []);
});

test('same-scope notification refresh focuses only its validated terminal', async () => {
  const p = page();
  globalThis.fetch = async (url) => json(String(url).includes('?ws=') ? [card()] : card());
  assert.equal(await p.attention(target), true);
  assert.deepEqual(p.effects.filter((e) => e.kind === 'focus').map((e) => [e.hostID, e.ws, e.run, e.terminal]), [[A, target.ws, target.run, target.terminal]]);
  assert.equal(p.effects.some((e) => e.kind === 'drawer'), false);
});

for (const when of ['initial', 'refresh']) for (const change of ['deleted', 'terminal']) test(`${change} target is refused at ${when} validation`, async () => {
  const p = page();
  const replacement = change === 'deleted' ? null : card({ terminal: 'replacement-terminal' });
  globalThis.fetch = async (url) => {
    if (String(url).includes('?ws=')) return json(replacement ? [replacement] : []);
    return when === 'initial' ? json(replacement || { error: 'Agent 已删除' }, replacement ? 200 : 404) : json(card());
  };
  await assert.rejects(p.attention(target), /已删除|已改变|已经不在/);
  assert.equal(p.effects.some((e) => e.kind === 'focus' || e.kind === 'drawer'), false);
  if (when === 'initial') assert.deepEqual(p.effects, []);
});

const stopped = (extra = {}) => card({ state: 'error', title: 'Original source', errorAt: '2026-11-14T00:00:00Z',
  continue: { error: { error: '2026-11-14T00:00:00Z', status: 'stopped', reason: 'Stopped after the resume limit' } }, ...extra });
function stoppedToast(p) {
  const original = stopped();
  app.agents.bound(A).set(original.run, original);
  app.agentsByWs.bound(A).set(original.ws, [original]);
  p.noteAutoResume(original);
  p.noteAutoResume(original);
  assert.equal(p.warnings.length, 1, 'the same error produces one toast');
  assert.equal(p.notices.length, 1);
  return { original, action: p.warnings[0][2].action };
}

for (const move of ['same-scope', 'workspace', 'host', 'host-collision']) test(`stopped-resume toast opens its source after ${move}`, async () => {
  const p = page(), { original, action } = stoppedToast(p), requests = [];
  if (move !== 'same-scope') {
    app.agents.clear();
    app.wsId = 'other-ws';
    if (move.startsWith('host')) setActiveHost(B);
    if (move === 'host-collision') {
      const unrelated = stopped({ hostID: B, ws: app.wsId, title: 'Unrelated on B' });
      app.agents.set(unrelated.run, unrelated);
      p.installPane(unrelated);
    }
  }
  assert.ok(app.agentsByWs.bound(A).get(target.ws).includes(original), 'the source still exists outside the focused scope');
  globalThis.fetch = async (url, init) => {
    assert.equal(init.method, 'GET', 'opening a toast never submits handoff, resume, retry or input');
    requests.push(String(url));
    return json(String(url).includes('?ws=') ? [original] : original);
  };
  assert.equal(await action.run(), true);
  assert.deepEqual(p.dialogs, [{ hostID: A, wsID: target.ws, run: target.run, title: original.title, mode: 'handoff' }]);
  assert.deepEqual(p.effects.filter((e) => e.kind === 'focus').map((e) => [e.hostID, e.ws, e.run, e.terminal]), [[A, target.ws, target.run, target.terminal]]);
  assert.ok(requests.every((url) => url.includes('/hosts/' + A + '/')));
  assert.equal(p.warnings.length, 1, 'refreshing the source preserves error deduplication');
});

test('a background workspace feed creates a toast that opens its still-existing source', async () => {
  const p = page(), original = stopped();
  app.wsId = 'other-ws';
  globalThis.fetch = async (url, init) => {
    assert.equal(init.method, 'GET');
    return json(String(url).includes('?ws=') ? [original] : original);
  };
  assert.equal(await p.refreshWs(target.ws, undefined, A), true);
  const action = p.warnings[0][2].action;
  assert.equal(app.agents.has(target.run), false, 'the current workspace has no source run');
  assert.equal(await action.run(), true);
  assert.equal(p.dialogs[0].wsID, target.ws);
  assert.equal(p.dialogs[0].title, original.title);
});

for (const change of ['deleted', 'terminal', 'workspace']) test(`a toast refuses a ${change} source before navigation`, async () => {
  const p = page(), { action } = stoppedToast(p);
  setActiveHost(B); app.wsId = 'other-ws';
  app.agents.set(target.run, stopped({ hostID: B, ws: app.wsId, title: 'Unrelated on B' }));
  globalThis.fetch = async (_url, init) => {
    assert.equal(init.method, 'GET');
    return change === 'deleted' ? json({ error: '原 Agent 已经删除' }, 404)
      : json(stopped(change === 'terminal' ? { terminal: 'replacement-terminal' } : { ws: 'moved-ws' }));
  };
  assert.equal(await action.run(), false);
  assert.deepEqual(p.effects, []);
  assert.deepEqual(p.dialogs, []);
  assert.equal(activeHostID(), B);
  assert.match(p.warnings.at(-1)[0], change === 'deleted' ? /原 Agent 已经删除/ : /已改变/);
});

test('a toast freezes source values and a later error still gets a new toast', async () => {
  const p = page(), { original, action } = stoppedToast(p), saved = { ...original };
  Object.assign(original, { hostID: B, ws: 'other-ws', run: 'mutated', terminal: 'mutated' });
  globalThis.fetch = async (url) => json(String(url).includes('?ws=') ? [saved] : saved);
  assert.equal(await action.run(), true);
  assert.equal(p.dialogs[0].run, target.run);
  const later = stopped({ errorAt: '2026-11-14T00:00:01Z',
    continue: { error: { ...saved.continue.error, error: '2026-11-14T00:00:01Z' } } });
  p.noteAutoResume(later);
  p.noteAutoResume(later);
  assert.equal(p.warnings.length, 2);
});

test('a toast source read completing after another scope choice is cancelled', async () => {
  const p = page(), { action } = stoppedToast(p), started = deferred(), reading = deferred();
  setActiveHost(B); app.wsId = 'other-ws';
  globalThis.fetch = async () => { started.resolve(); await reading.promise; return json(stopped()); };
  const opening = action.run();
  await started.promise;
  app.wsId = 'new-user-choice';
  reading.resolve();
  assert.equal(await opening, false);
  assert.deepEqual(p.effects, []);
  assert.deepEqual(p.dialogs, []);
});

test('the fork opener checks the scoped source cache and never substitutes a current same-run card', async () => {
  const p = page();
  app.agentsByWs.bound(A).set(target.ws, [stopped()]);
  // A validated source is sufficient even when the current-run map has no row.
  assert.equal(await p.openForkDialog(target.run, { mode: 'handoff', target }), true);
  setActiveHost(B); app.wsId = target.ws;
  app.agents.set(target.run, stopped({ hostID: B, title: 'Unrelated on B' }));
  assert.equal(await p.openForkDialog(target.run, { mode: 'handoff', target }), false);
  setActiveHost(A);
  app.agentsByWs.bound(A).set(target.ws, [stopped({ terminal: 'replacement-terminal' })]);
  assert.equal(await p.openForkDialog(target.run, { mode: 'handoff', target }), false);
  app.agentsByWs.bound(A).delete(target.ws);
  assert.equal(await p.openForkDialog(target.run, { mode: 'handoff', target }), false);
  assert.equal(p.dialogs.length, 1);
});

test('a workspace choice during the cross-host router read cancels the pending toast move', async () => {
  const started = deferred(), reading = deferred(), origin = { hostID: B, wsID: 'other-ws' };
  setActiveHost(B); app.wsId = origin.wsID;
  const navigation = vm.runInNewContext('let moving = 0, moveSeq = 0, userMoved = false;\n'
    + cut(source('main.js'), 'async function focusHost(', '\nlet routerWarnedAt =')
    + '\nfocusHost;', { beginNavigation, activeHostID, readRouter: async () => { started.resolve(); await reading.promise; return true; } });
  const opening = navigation(A, { ws: target.ws, valid: () => stillFocused(origin) });
  await started.promise;
  app.wsId = 'new-user-choice';
  reading.resolve();
  assert.equal(await opening, false);
  assert.equal(activeHostID(), B);
  assert.equal(app.wsId, 'new-user-choice');
});

for (const stage of ['before', 'after']) test(`native notification navigation cancels a workspace choice made ${stage} host commit`, async () => {
  const started = deferred(), reading = deferred();
  const wait = async () => { started.resolve(); await reading.promise; };
  const p = page(stage === 'before' ? { beforeHostOpen: wait } : { afterHostOpen: wait });
  globalThis.fetch = () => assert.fail('the cancelled navigation must not start a source read');
  const opening = p.attention({ ...target, hostID: B });
  await started.promise;
  app.wsId = 'new-user-choice';
  reading.resolve();
  assert.equal(await opening, false);
  assert.equal(app.wsId, 'new-user-choice');
  assert.deepEqual(p.dialogs, []);
  assert.equal(p.effects.some((e) => e.kind === 'focus' || e.kind === 'drawer'), false);
});
