import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/browser-model.js';

// Real pane methods and catalog reconciliation. HTTP and the native bridge
// are deferred/recorded here; no browser, daemon, socket or timer is started.
const source = fs.readFileSync(new URL('../../js/browser.js', import.meta.url), 'utf8');
const section = (start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, start);
  return source.slice(a, b).replace(/^export /gm, '');
};
const noop = () => {};
const copy = value => JSON.parse(JSON.stringify(value));
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};

function fixture() {
  const requests = [], renames = [], messages = [], errors = [], saves = [], panes = new Map();
  panes.bound = () => panes;
  let sequence = 0;
  const env = {
    M, console, workspace: 'w1', workspaceHost: 'host-a', tabs: [], groups: [],
    tabsSig: null, revision: 0, state: { state: 'open' }, host: null, pushed: false,
    app: { wsId: 'w1', hostId: 'host-a', ui: { ctx: 'ctx', browser: {} }, agents: new Map() },
    bpanes: panes, snapshots: new Map(), known: new Set(), activity: new Map(),
    histories: new Map(), zooms: new Map(), loadErrors: new Map(), assistance: new Map(), actionCues: new Map(),
    document: { activeElement: null }, flashAgents: noop,
    nativeFocus: new Map(), problems: new Map(), recording: null, sock: null, expiryTimer: 0, lastMine: null,
    tabById: id => env.tabs.find(tab => tab.id === id) || null,
    apiFor: hostID => ({
      createBrowserGroup: ws => {
        const pending = deferred(); requests.push({ hostID, ws, ...pending }); return pending.promise;
      },
      renameBrowserGroup: async (ws, group, name) => { renames.push({ hostID, ws, group, name }); },
    }),
    nativeBrowser: (op, fields = {}) => { messages.push(copy({ hostID: env.workspaceHost, ws: env.app.wsId, op, ...fields })); return true; },
    toast: (...args) => errors.push(args), toastError: (...args) => errors.push(args),
    saveUiNow: () => saves.push(copy(env.app.ui.browser)),
    isHttpUrl: url => /^https?:\/\//.test(url), openSystem: url => messages.push({ external: url }),
    activeHostID: () => env.app.hostId, activeClient: () => ({}),
    inShell: () => true, shellHas: () => false, SHELL_CAP: {},
    newId: () => `pane-${++sequence}`,
    count: noop, showCatalogWarning: noop, syncTakeoverControl: noop, restoreBorrowedDefaults: noop,
    renderAll: noop, refreshTabs: noop, scheduleFrames: noop, watchMain: noop,
    closeHistoryPopover: noop, stopRecording: noop, resetBrowserControl: noop, closeProblemsPopover: noop,
    clearTimeout: noop, latestTabOf: () => null, agentInfo: () => null,
    BrowserConnection: class { start() {} close() {} }, onBrowserState: noop,
    closePane: key => { const pane = [...panes.values()].find(p => p.key === key); pane?.dispose(); },
  };
  vm.createContext(env);
  vm.runInContext(section('class BrowserPane {', "registerPaneType('browser',") + '\nglobalThis.Pane = BrowserPane;', env);
  vm.runInContext(section('function paneState(', 'function agentInfo(')
    + section('function onTabs(ev)', '\nfunction onHost(')
    + section('export function newBrowserPane(', '// Links `loomd ui url`')
    + section('function syncWorkspace()', 'export function initBrowser()')
    + section('export function retireHost(', 'const renderPanes ='), env);

  // Only DOM construction/rendering is adapted. Every decision under test,
  // including selection, disposal and group assignment, uses the full class.
  env.addPane = leaf => {
    const pane = Object.assign(Object.create(env.Pane.prototype), {
      id: leaf.id, key: `browser:${leaf.id}`, kind: 'browser', hostID: env.app.hostId,
      ws: env.app.wsId, ctx: 'ctx', st: env.app.ui.browser[leaf.id], native: true, disposed: false,
      render: noop, closeSuggestions: noop, sendFrame: noop,
      findUI: { close: noop }, ro: { disconnect: noop }, el: { remove: noop }, addr: { focus: noop },
    });
    panes.set(pane.id, pane);
    return pane;
  };
  const newPane = () => { assert.equal(env.newBrowserPane(), true); return [...panes.values()].at(-1); };
  const directory = (tabs = [], groups = [], active = null) => env.onTabs({
    type: 'tabs', ws: env.workspace, revision: env.revision + 1, tabs, groups, active,
  });
  const scope = (hostID, ws) => { env.app.hostId = hostID; env.app.wsId = ws; env.syncWorkspace(); };
  return { env, requests, renames, messages, errors, saves, panes, newPane, directory, scope };
}

const other = { id: 'other-tab', ws: 'w1', group: 'other-group', owner: 'user', url: 'https://other.example/' };
const otherGroup = { id: 'other-group', ws: 'w1', current: other.id };
const created = { id: 'created-group', ws: 'w1' };

test('a new empty pane never borrows the workspace active tab for address navigation', async () => {
  const f = fixture(), pane = f.newPane();
  f.directory([other], [otherGroup], other.id);
  const selected = pane.st.tab;
  const opening = pane.go('https://new.example/');
  f.requests[0]?.resolve(created);
  assert.equal(await opening, true);
  console.log('NEW_PANE', JSON.stringify({ selected, messages: f.messages }));
  assert.equal(selected, null, 'new pane must keep its explicit empty selection');
  assert.equal(f.requests.length, 1);
  assert.deepEqual(f.messages, [{ hostID: 'host-a', ws: 'w1', op: 'open', url: 'https://new.example/', group: created.id }]);
});

test('two address submissions share group creation and only the newest opens', async () => {
  const f = fixture(), pane = f.newPane();
  const first = pane.go('https://old.example/'), second = pane.go('https://new.example/');
  assert.equal(f.requests.length, 1);
  f.requests[0].resolve(created);
  const results = await Promise.all([first, second]);
  console.log('SHARED_GROUP', JSON.stringify({ results, messages: f.messages }));
  assert.deepEqual(results, [false, true]);
  assert.equal(f.messages.length, 1);
  assert.equal(f.messages[0].url, 'https://new.example/');
});

test('selecting an existing page retires a pending group receipt and open', async () => {
  const f = fixture(), pane = f.newPane();
  f.directory([other], [otherGroup]);
  const opening = pane.go('https://old.example/');
  pane.show(other.id);
  const saves = f.saves.length;
  f.requests[0].resolve(created);
  const opened = await opening;
  console.log('SELECTED_PAGE', JSON.stringify({ opened, selection: pane.st, messages: f.messages }));
  assert.equal(opened, false);
  assert.equal(pane.st.group, otherGroup.id);
  assert.equal(pane.st.tab, other.id);
  assert.equal(f.saves.length, saves, 'stale creation cannot persist over the selected page');
  assert.deepEqual(f.messages.map(m => m.op), ['activate']);
});

test('a user selection before the first pane catalog survives stale group current', async () => {
  const f = fixture(), second = { ...other, id: 'second-tab' };
  const group = { ...otherGroup, current: second.id };
  f.directory([other, second], [group], second.id);
  const pane = f.newPane();
  assert.equal(pane.started, undefined);
  const opening = pane.go('https://old.example/');
  assert.equal(await pane.userShow(other.id), true);
  assert.equal(pane.st.tab, other.id);
  // Group creation publishes before its receipt, while native activate(A)
  // may still be pending and the group's directory current still names B.
  f.directory([other, second], [group, created], second.id);
  assert.equal(pane.st.tab, other.id, 'explicit user selection must survive the new pane first catalog');
  f.requests[0].resolve(created);
  assert.equal(await opening, false);
  f.directory([other, second], [{ ...group, current: other.id }, created], other.id);
  assert.equal(pane.st.tab, other.id);
  assert.equal(pane.st.group, group.id);
  assert.deepEqual(f.messages.map(m => [m.op, m.tab]), [['activate', other.id]]);
  assert.equal(await pane.go('https://selected.example/'), true);
  assert.deepEqual(f.messages.at(-1), { hostID: 'host-a', ws: 'w1', op: 'navigate', tab: other.id, url: 'https://selected.example/' });
  assert.equal(f.requests.length, 1);
  assert.deepEqual(f.errors, []);
});

test('explicitly reselecting a saved tab before the first catalog overrides cold restoration', async () => {
  const f = fixture(), second = { ...other, id: 'second-tab' };
  const group = { ...otherGroup, current: second.id };
  f.directory([other, second], [group], second.id);
  const pane = f.newPane();
  pane.st.tab = other.id; pane.st.group = group.id;
  assert.equal(await pane.userShow(other.id), true);
  f.directory([other, second], [group], second.id);
  assert.equal(pane.st.tab, other.id);
  assert.deepEqual(f.requests, []);
  assert.deepEqual(f.messages.map(m => [m.op, m.tab]), [['activate', other.id]]);
});

test('choosing the start page cancels an old open even though tab remains null', async () => {
  const f = fixture(), pane = f.newPane();
  const opening = pane.go('https://old.example/');
  pane.startPage();
  f.requests[0].resolve(created);
  assert.equal(await opening, false);
  assert.equal(pane.st.group, null);
  assert.deepEqual(f.messages, []);
});

test('disposing a pane retires its late group receipt as well as native dispatch', async () => {
  const f = fixture(), pane = f.newPane();
  const opening = pane.go('https://old.example/');
  pane.dispose();
  const saves = f.saves.length;
  f.requests[0].resolve(created);
  assert.equal(await opening, false);
  assert.equal(pane.st.group, null);
  assert.equal(f.saves.length, saves);
  assert.deepEqual(f.messages, []);
});

test('workspace sync retires a request even if its pane instance is retained across the round trip', async () => {
  const f = fixture(), pane = f.newPane();
  const opening = pane.go('https://old.example/');
  f.scope('host-a', 'w2'); f.scope('host-a', 'w1');
  f.requests[0].resolve(created);
  assert.equal(await opening, false);
  assert.equal(pane.st.group, null);
  assert.deepEqual(f.messages, []);
});

test('host retirement cannot write late metadata into the newly active host', async () => {
  const f = fixture(), pane = f.newPane();
  const opening = pane.go('https://old.example/');
  f.env.retireHost('host-a'); f.scope('host-b', 'w1');
  const saves = f.saves.length;
  f.requests[0].resolve(created);
  assert.equal(await opening, false);
  assert.equal(pane.st.group, null);
  assert.equal(f.saves.length, saves);
  assert.deepEqual(f.messages, []);
});

test('restoration still selects a saved tab or the saved group current page', () => {
  for (const tab of [other.id, null]) {
    const f = fixture(), pane = f.newPane();
    pane.st.tab = tab; pane.st.group = otherGroup.id;
    f.directory([other], [otherGroup], 'unrelated');
    assert.equal(pane.st.tab, other.id);
    assert.deepEqual(f.requests, []); assert.deepEqual(f.messages, []);
  }
});

test('multi-page cold restoration keeps group current priority for saved tab, group and run', () => {
  for (const mode of ['saved-tab', 'saved-group', 'saved-run']) {
    const f = fixture(), pane = f.newPane();
    const second = { ...other, id: 'second-tab' };
    const group = { ...otherGroup, current: second.id };
    let pages = [other, second];
    if (mode === 'saved-tab') pane.st.tab = other.id;
    if (mode === 'saved-group') pane.st.group = group.id;
    if (mode === 'saved-run') {
      pane.st.run = 'worker';
      Object.assign(group, { session: 'w1/run/worker', terminal: 'term-worker' });
      pages = pages.map(page => ({ ...page, owner: 'agent:worker' }));
    }
    assert.equal(pane.started, undefined);
    f.directory(pages, [group], 'unrelated');
    assert.equal(pane.st.tab, second.id, mode);
    assert.equal(pane.st.group, group.id, mode);
    if (mode === 'saved-run') assert.equal(pane.st.terminal, 'term-worker');
    assert.deepEqual(f.requests, []); assert.deepEqual(f.messages, []);
  }
});

test('a current group failure is reported and a later submission can retry', async () => {
  const f = fixture(), pane = f.newPane();
  const failed = pane.go('https://new.example/');
  f.requests[0].reject(new Error('offline group failure'));
  assert.equal(await failed, false); assert.equal(f.errors.length, 1);
  const retry = pane.go('https://new.example/');
  f.requests[1].resolve(created);
  assert.equal(await retry, true); assert.equal(f.messages.length, 1);
});

test('an old group completion cannot clear a newer shared group request', async () => {
  const f = fixture(), pane = f.newPane();
  const old = pane.go('https://old.example/');
  pane.startPage();
  const next = pane.go('https://next.example/');
  assert.equal(f.requests.length, 2);
  f.requests[0].resolve(created);
  assert.equal(await old, false);
  const latest = pane.go('https://latest.example/');
  assert.equal(f.requests.length, 2, 'latest input must still share the newer pending creation');
  f.requests[1].resolve({ id: 'newer-group', ws: 'w1' });
  assert.deepEqual(await Promise.all([next, latest]), [false, true]);
  assert.equal(pane.st.group, 'newer-group');
  assert.deepEqual(f.messages, [{ hostID: 'host-a', ws: 'w1', op: 'open', url: 'https://latest.example/', group: 'newer-group' }]);
});

test('a retired group error does not report failure for the selected page', async () => {
  const f = fixture(), pane = f.newPane();
  f.directory([other], [otherGroup]);
  const old = pane.go('https://old.example/');
  pane.show(other.id);
  f.requests[0].reject(new Error('old group failed'));
  assert.equal(await old, false);
  assert.deepEqual(f.errors, []);
  assert.equal(await pane.go('https://selected.example/'), true);
  assert.deepEqual(f.messages.at(-1), { hostID: 'host-a', ws: 'w1', op: 'navigate', tab: other.id, url: 'https://selected.example/' });
});

test('a group catalog published before the HTTP receipt cannot select another page', async () => {
  const f = fixture(), pane = f.newPane();
  const opening = pane.go('https://new.example/');
  // Hub.createGroup publishes before writing the HTTP response.
  f.directory([other], [otherGroup, created], other.id);
  assert.equal(pane.st.tab, null);
  f.requests[0].resolve(created);
  assert.equal(await opening, true);
  const owned = { ...other, id: 'new-tab', group: created.id, url: 'https://new.example/' };
  f.directory([other, owned], [otherGroup, { ...created, current: owned.id }], owned.id);
  assert.equal(pane.st.tab, owned.id); assert.equal(pane.st.group, created.id);
  assert.deepEqual(f.messages.map(m => m.op), ['open']);
});

test('pane requests are independent, and a plain Web open needs no native group', async () => {
  const f = fixture(), a = f.newPane(), b = f.newPane();
  const first = a.go('https://one.example/'), second = b.go('https://two.example/');
  f.requests[1].resolve({ id: 'group-two', ws: 'w1' });
  f.requests[0].resolve({ id: 'group-one', ws: 'w1' });
  assert.deepEqual(await Promise.all([first, second]), [true, true]);
  assert.equal(a.st.group, 'group-one'); assert.equal(b.st.group, 'group-two');
  const web = f.newPane(); web.native = false;
  assert.equal(await web.go('https://external.example/'), true);
  assert.equal(f.requests.length, 2);
  assert.deepEqual(f.messages.at(-1), { external: 'https://external.example/' });
});

test('rename consumes only a live group creation result', async () => {
  for (const dispose of [false, true]) {
    const f = fixture(), pane = f.newPane();
    const renaming = pane.rename('My browser');
    if (dispose) pane.dispose();
    f.requests[0].resolve(created);
    await renaming;
    assert.deepEqual(f.renames, dispose ? [] : [{ hostID: 'host-a', ws: 'w1', group: created.id, name: 'My browser' }]);
    assert.equal(pane.st.name, dispose ? undefined : 'My browser');
  }
});
