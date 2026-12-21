import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/browser-model.js';
import { removeEven } from '../../js/split-model.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const section = (source, start, end) => {
  const first = source.indexOf(start), last = source.indexOf(end, first);
  assert.ok(first >= 0 && last > first, start);
  return source.slice(first, last);
};
const browser = read('browser.js'), terminals = read('terminals.js');
const noop = () => {};
const keys = tree => !tree ? [] : tree.k ? [`${tree.k}:${tree.id}`] : [...keys(tree.a), ...keys(tree.b)];

function fixture({ split = false } = {}) {
  const group = { id: 'b1', ws: 'w1', session: 'w1/session/worker-1', current: 't1' };
  const page = { id: 't1', ws: 'w1', group: 'b1', owner: 'session:worker-1', url: 'https://example.test/' };
  const terminal = { id: 'keep', key: 'terminal:keep', ctx: 'ctx', kind: 'terminal' };
  const layout = { active: 'user-tab', tabs: [{ id: 'user-tab', tree: { k: 'terminal', id: 'keep' }, focus: terminal.key }] };
  const panes = new Map([[terminal.key, terminal]]), bpanes = new Map();
  bpanes.bound = () => bpanes;
  const frames = [], dismissals = [], events = [], requests = [], renders = [];
  const state = new Map();
  let next = 0, methods;
  const env = {
    M, console, panes, bpanes, workspace: 'w1', workspaceHost: 'host1',
    tabs: [], groups: [], tabsSig: null, revision: 0, host: null, state: { state: 'open' },
    app: { wsId: 'w1', ui: { ctx: 'ctx', browser: {} }, settings: { browserAutoOpen: true }, agents: new Map(), terms: new Map([[terminal.id, terminal]]) },
    histories: new Map(), zooms: new Map(), loadErrors: new Map(), assistance: new Map(), snapshots: new Map(), known: new Set(),
    activity: new Map(), noteBrowserControl: noop, armExpiry: noop, badges: noop, activityDismissed: () => false,
    recording: null, nativeFocus: new Map(), spaces: new Map(), termCtx: new Map(),
    broadcasts: new Set(), broadcastMeta: new Map(), broadcastWs: new Map(),
    document: { activeElement: null }, sock: { protocolError: message => assert.fail(message) },
    showCatalogWarning: noop, syncTakeoverControl: noop, restoreBorrowedDefaults: noop, count: noop,
    saveUiNow: noop, renderAll: noop, stopRecording: noop, closeHistoryPopover: noop, watchMain: noop, scheduleFrames: noop, flashAgents: noop,
    findPane: predicate => [...bpanes.values()].find(predicate), agentInfo: () => null,
    latestTabOf: () => null, newId: () => `auto-${++next}`, paneOf: () => split ? terminal : null,
    paneState: id => env.app.ui.browser[id] ||= {},
    tabById: id => env.tabs.find(tab => tab.id === id),
    focusRef: () => ({ hostID: 'host1', wsID: 'w1' }), stillFocused: () => true,
    asksBeforeClose: () => false, forgetTerminal: noop, removeEven, leafKeys: keys,
    cur: () => 'ctx', ctxUi: () => layout, tabOf: (ctx, key) => layout.tabs.find(tab => keys(tab.tree).includes(key)),
    focusActive: () => true, focusEmpty: noop, reconcileBroadcast: noop,
    renderContext: (...args) => renders.push(args), bus: { emit: (...args) => events.push(args) },
    dismiss: value => dismissals.push(value),
    apiFor: () => { requests.push('unexpected API'); throw new Error('no remote close allowed'); },
    addPane(leaf, options) {
      const st = env.app.ui.browser[leaf.id];
      const pane = { retain: methods.retain, canCloseEmpty: methods.canCloseEmpty, dispose: methods.dispose,
        id: leaf.id, key: `browser:${leaf.id}`, kind: 'browser', ctx: 'ctx', hostID: 'host1', ws: 'w1', st,
        disposed: false, started: false, renderConnection: noop,
        group: () => env.groups.find(value => value.id === st.group), pageTabs: () => M.paneTabs(env.tabs, st.group),
        findUI: { close: noop }, closeSuggestions: noop, cancelReloadHold: noop,
        ro: { disconnect() { pane.observerDisconnected = true; } },
        el: { remove() { pane.elementRemoved = true; } },
        sendFrame: force => frames.push({ id: pane.id, force, visible: !pane.disposed }),
        beforeClose: async () => { requests.push('beforeClose'); return false; },
      };
      panes.set(pane.key, pane); bpanes.set(pane.id, pane); state.set(pane.id, st);
      if (options.nextTo) layout.tabs[0].tree = { d: 'h', r: 0.5, a: layout.tabs[0].tree, b: leaf };
      else layout.tabs.push({ id: `tab-${leaf.id}`, tree: leaf, focus: pane.key });
      return pane;
    },
  };
  vm.createContext(env);
  vm.runInContext(section(browser, 'let observedAutoBrowsers =', 'function syncWorkspace()'), env);
  methods = vm.runInContext(`(class {${section(browser, '  retain() {', '  label() {')}${section(browser, '  dispose({ closed =', '\n}\nregisterPaneType(')}}).prototype`, env);
  vm.runInContext(section(terminals, 'async function closePane(', '// FT13-02')
    + section(terminals, 'function dropClosedPane(', '// FT16-02')
    + section(browser, 'function onActivity(m)', '// The tab the shell opened')
    + section(browser, 'function onTabs(ev)', '\n// B-12:')
    + section(browser, 'function addSessionBrowser(', 'export function openAgentTab('), env);
  vm.runInContext(section(browser, 'function applyTakeover(m)', 'const newId ='), env);
  const directory = (pages = [page], groups = [group]) => env.onTabs({ tabs: pages, groups, revision: env.revision + 1 });
  const activity = { group: group.id, session: group.session, tab: page.id, op: 'open' };
  directory();
  return { env, group, page, terminal, layout, panes, bpanes, frames, dismissals, events, requests, renders, state, directory,
    open(value = activity) { env.autoOpen(value); return [...bpanes.values()].at(-1); },
  };
}

test('last page close removes only its automatic top-level container and persisted state', () => {
  const f = fixture(), pane = f.open();
  assert.equal(f.layout.tabs.length, 2);
  assert.deepEqual(JSON.parse(JSON.stringify(pane.st.autoBrowser)), { hostID: 'host1', ws: 'w1', group: 'b1', session: f.group.session });
  f.directory([], [f.group]);
  assert.equal(f.env.groups.length, 1);
  assert.equal(f.bpanes.size, 0); assert.equal(f.panes.has(pane.key), false);
  assert.equal(f.layout.tabs.length, 1); assert.equal(f.layout.active, 'user-tab');
  assert.equal(f.panes.get(f.terminal.key), f.terminal);
  assert.equal(pane.disposed, true); assert.equal(pane.elementRemoved, true); assert.equal(pane.observerDisconnected, true);
  assert.equal(f.env.app.ui.browser[pane.id], undefined);
  assert.deepEqual(f.frames, [{ id: pane.id, force: true, visible: false }]);
  assert.deepEqual(f.requests, []); assert.deepEqual(f.dismissals, []);
  f.directory([], [f.group]);
  assert.equal(f.frames.length, 1);
  f.open({ group: 'b1', tab: 't1', op: 'close' });
  assert.equal(f.bpanes.size, 0);
});

test('automatic split retirement preserves terminal, top-level tab and focus', () => {
  const f = fixture({ split: true }), pane = f.open();
  f.directory([], [f.group]);
  assert.equal(pane.disposed, true); assert.equal(f.layout.tabs.length, 1);
  assert.deepEqual(f.layout.tabs[0].tree, { k: 'terminal', id: 'keep' });
  assert.equal(f.layout.tabs[0].focus, f.terminal.key);
  assert.equal(f.layout.active, 'user-tab'); assert.deepEqual(f.requests, []);
});

test('live sibling pages keep the container and later opens get a fresh owned container', () => {
  const f = fixture(), pane = f.open();
  f.directory([{ ...f.page, id: 't2' }], [{ ...f.group, current: 't2' }]);
  assert.equal(pane.disposed, false); assert.equal(pane.st.tab, 't2');
  f.directory([], [f.group]);
  assert.equal(pane.disposed, true);
  f.directory([{ ...f.page, id: 't3' }], [{ ...f.group, current: 't3' }]);
  const next = f.open({ group: 'b1', session: f.group.session, tab: 't3', op: 'open' });
  assert.notEqual(next.id, pane.id); assert.equal(next.st.tab, 't3');
  assert.equal(f.layout.tabs.length, 2);
  f.directory([], [f.group]);
  assert.equal(f.layout.tabs.length, 1); assert.deepEqual(f.requests, []);
});

test('user, restored unknown, detached, named, recording and closing containers are retained', async t => {
  const protections = {
    user: pane => pane.retain(),
    unknown: pane => { delete pane.st.autoBrowser; },
    detached: pane => { pane.st.detached = true; },
    name: pane => { pane.st.name = 'my browser'; },
    groupName: (pane, f) => { f.group.name = 'my group'; },
    recording: (pane, f) => { f.env.recording = { pane: pane.key }; },
    closing: pane => { pane.groupCloseRequest = {}; },
  };
  for (const [name, protect] of Object.entries(protections)) await t.test(name, () => {
    const f = fixture(), pane = f.open(); protect(pane, f);
    f.directory([], [f.group]);
    assert.equal(pane.disposed, false); assert.equal(f.layout.tabs.length, 2); assert.deepEqual(f.requests, []);
  });
});

test('user native takeover or user pages permanently relinquish automatic ownership', async t => {
  for (const delta of [{ takeover: true }, { owner: 'user' }]) await t.test(JSON.stringify(delta), () => {
    const f = fixture(), pane = f.open();
    f.directory([{ ...f.page, ...delta }]);
    assert.equal(pane.st.autoBrowser, undefined);
    f.directory([], [f.group]);
    assert.equal(pane.disposed, false); assert.equal(f.layout.tabs.length, 2);
  });
});

test('owner host, workspace, group and session must match before retirement', async t => {
  for (const key of ['hostID', 'ws', 'group', 'session']) await t.test(key, () => {
    const f = fixture(), pane = f.open(); pane.st.autoBrowser[key] = 'other';
    f.directory([], [f.group]);
    assert.equal(pane.disposed, false); assert.deepEqual(f.requests, []);
  });
});

test('late close/activity cannot allocate a blank container or affect another caller group', () => {
  const f = fixture();
  assert.equal(f.open({ group: 'b1', tab: 't1', op: 'close' }), undefined);
  assert.equal(f.open({ group: 'other-group', tab: 't1', op: 'open' }), undefined);
  f.directory([], [f.group]);
  assert.equal(f.open(), undefined);
  assert.equal(f.layout.tabs.length, 1); assert.deepEqual(f.requests, []);
});

test('a retired automatic container is not revived by a late activity, but a real new page reopens it', () => {
  const f = fixture();
  const pane = f.open();
  assert.equal(f.bpanes.size, 1);
  // Last page closes: the owned automatic container retires and its tab goes.
  f.directory([], [f.group]);
  assert.equal(pane.disposed, true);
  assert.equal(f.bpanes.size, 0);
  assert.equal(f.layout.tabs.length, 1);
  // A late browserActivity whose tab is no longer in the catalog must not
  // allocate a blank container (the close→activity recreate loop).
  assert.equal(f.open({ group: f.group.id, tab: 'stale-tab', op: 'open' }), undefined);
  assert.equal(f.open({ group: f.group.id, tab: 't1', op: 'open' }), undefined);
  assert.equal(f.bpanes.size, 0);
  assert.equal(f.layout.tabs.length, 1);
  // Self-heal stays intact: a real new page plus its own activity opens a
  // fresh owned container beside the terminal again.
  const page2 = { id: 't2', ws: 'w1', group: 'b1', owner: 'session:worker-1', url: 'https://example.test/2' };
  f.directory([page2], [f.group]);
  const next = f.open({ group: f.group.id, session: f.group.session, tab: 't2', op: 'open' });
  assert.ok(next && next.id !== pane.id);
  assert.equal(f.bpanes.size, 1);
  assert.equal(f.layout.tabs.length, 2);
  // And that fresh container retires again once its page closes.
  f.directory([], [f.group]);
  assert.equal(next.disposed, true);
  assert.equal(f.bpanes.size, 0);
});

test('empty-browser local close rejects populated, user-owned and non-browser panes', async () => {
  const f = fixture(), pane = f.open();
  await f.env.closePane(pane.key, { ask: false, emptyBrowser: true });
  assert.equal(pane.disposed, false);
  pane.retain(); f.directory([], [f.group]);
  await f.env.closePane(pane.key, { ask: false, emptyBrowser: true });
  await f.env.closePane(f.terminal.key, { ask: false, emptyBrowser: true });
  assert.equal(pane.disposed, false); assert.equal(f.panes.get(f.terminal.key), f.terminal);
  assert.deepEqual(f.requests, []);
});

test('takeover events retain the container even when hand-back precedes the next catalog', () => {
  const f = fixture(), pane = f.open();
  f.env.applyTakeover({ tab: 't1', active: true });
  f.env.applyTakeover({ tab: 't1', active: false });
  assert.equal(pane.st.autoBrowser, undefined);
  f.directory([], [f.group]);
  assert.equal(pane.disposed, false); assert.deepEqual(f.requests, []);
});

test('trusted shell interaction keeps ownership while synthetic focus does not claim it', () => {
  const f = fixture(), pane = f.open(), handlers = new Map();
  pane.el.addEventListener = (name, handler, capture) => { assert.equal(capture, true); handlers.set(name, handler); };
  const binding = section(browser, "    for (const type of ['pointerdown'", "    this.el.addEventListener('focusin'");
  vm.runInContext(`(function () {${binding}})`, f.env).call(pane);
  handlers.get('pointerdown')({ isTrusted: false });
  assert.ok(pane.st.autoBrowser);
  handlers.get('keydown')({ isTrusted: true });
  assert.equal(pane.st.autoBrowser, undefined);
  f.directory([], [f.group]);
  assert.equal(pane.disposed, false);
});

test('a restored ownership marker cannot prove uninterrupted observation', () => {
  const f = fixture(), pane = f.open();
  pane.st.autoBrowser = JSON.parse(JSON.stringify(pane.st.autoBrowser));
  f.env.onTabs({ tabs: [], revision: f.env.revision + 1 });
  assert.equal(pane.disposed, false);
  f.directory([], [f.group]);
  assert.equal(pane.disposed, false);
});

test('connection loss retains existing containers but new online containers still retire', async t => {
  for (const state of ['connecting', 'retry', 'stopped', 'closed', 'idle']) await t.test(state, () => {
    const f = fixture(), pane = f.open();
    f.env.onBrowserState({ state });
    f.env.onBrowserState({ state: 'open' });
    f.directory([], [f.group]);
    assert.equal(pane.disposed, false);
    assert.deepEqual(f.requests, []);
    f.directory([{ ...f.page, id: 't2', group: 'b2' }], [f.group, { ...f.group, id: 'b2' }]);
    const next = f.open({ group: 'b2', session: f.group.session, tab: 't2', op: 'open' });
    f.directory([], [f.group, { ...f.group, id: 'b2' }]);
    assert.equal(next.disposed, true);
    assert.equal(pane.disposed, false);
  });
});

test('explicit pane focus retains a container before its last page closes', () => {
  const f = fixture(), pane = f.open();
  f.env.notePaneFocus = noop;
  pane.findUI.state = { open: false };
  pane.addr = { focus: noop }; pane.cur = () => f.env.tabById(pane.st.tab);
  const focus = vm.runInContext(`(class {${section(browser, '  focus() {', '  // The page and the native page view')}}).prototype.focus`, f.env);
  focus.call(pane);
  assert.equal(pane.st.autoBrowser, undefined);
  f.directory([], [f.group]);
  assert.equal(pane.disposed, false);
});

test('real broker takeover frames missed during transport loss or reload preserve the container', async t => {
  const wire = name => JSON.parse(fs.readFileSync(new URL(`fixtures/browser-takeover/${name}.json`, import.meta.url), 'utf8'));
  assert.equal(wire('taken_active').tabs[0].takeover, true);
  assert.equal(wire('taken_released').tabs[0].takeover, false);
  assert.deepEqual(wire('taken_empty').tabs, []);
  for (const recovery of ['transport', 'reload', 'online']) await t.test(recovery, () => {
    const f = fixture();
    let connection;
    if (recovery === 'transport') {
      f.env.subscribeFeed = () => ({}); f.env.unsubscribeFeed = noop;
      const source = read('browser-client.js');
      const Connection = vm.runInContext(source.slice(source.indexOf('export class BrowserConnection')).replace('export class', '(class') + ')', f.env);
      connection = new Connection({ ws: 'w1', client: {}, onState: f.env.onBrowserState, onMessage: f.env.onTabs });
      connection.start();
      connection.transport('open');
    }
    f.env.onTabs(wire('taken_before'));
    const pane = f.open({ group: 'b1', session: 'w1/run/r1', tab: 't1', op: 'open' });
    if (recovery === 'reload') pane.st.autoBrowser = JSON.parse(JSON.stringify(pane.st.autoBrowser));
    if (recovery === 'transport') {
      connection.transport('retry');
      connection.transport('open');
      connection.message({ ...wire('taken_empty'), type: 'tabs', ws: 'w1' });
      connection.close();
      assert.equal(connection.live, false);
    } else f.env.onTabs(wire('taken_empty'));
    assert.equal(pane.disposed, recovery === 'online');
    assert.deepEqual(f.requests, []);
  });
});

test('the first browser activity opens beside the Agent after the catalog arrives, once', () => {
  const f = fixture({ split: true });
  f.directory([], []);
  const open = { type: 'browserActivity', terminal: f.terminal.id, tab: f.page.id, group: f.group.id, op: 'open' };
  f.env.onActivity(open);
  assert.equal(f.bpanes.size, 0);
  f.directory();
  assert.equal(f.bpanes.size, 1);
  assert.equal(f.layout.tabs.length, 1);
  assert.equal(f.layout.tabs[0].tree.b.k, 'browser');
  f.directory();
  assert.equal(f.bpanes.size, 1);
});

for (const reason of ['closed', 'dismissed', 'disabled', 'expired']) {
  test('no late browser popup when the pending page was ' + reason, () => {
    const f = fixture({ split: true });
    f.directory([], []);
    const open = { type: 'browserActivity', terminal: f.terminal.id, tab: f.page.id, group: f.group.id, op: 'open' };
    f.env.onActivity(open);
    if (reason === 'closed') f.env.onActivity({ ...open, op: 'close' });
    if (reason === 'dismissed') f.env.activityDismissed = () => true;
    if (reason === 'disabled') f.env.app.settings.browserAutoOpen = false;
    if (reason === 'expired') f.env.activity.get(f.terminal.id).seen = 0;
    f.directory();
    assert.equal(f.bpanes.size, 0);
  });
}
