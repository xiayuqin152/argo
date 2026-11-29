// UI regression: production task producer, sidebar renderer and browser feed
// consumers over the existing DOM/event fixtures. No browser, daemon or state.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as B from '../../js/bgtasks-model.js';
import * as M from '../../js/browser-model.js';
import { HostError } from '../../js/host-client.js';
import { createDOM } from './support/overlay-dom.mjs';
import { pageEvents } from './events-harness.mjs';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const section = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section: ${start}`);
  return source.slice(a, b).replace(/^export /gm, '');
};
const noop = () => {};
const flush = () => new Promise(resolve => setImmediate(resolve));
const task = (id, extra = {}) => ({ id, name: id, cli: 'codex', state: 'running', created: new Date().toISOString(), ...extra });
// The server caps a flat list before the sidebar filters Lead-owned rows.
const ledPage = () => ({ tasks: Array.from({ length: 200 }, (_, i) => task(`worker-${i}`, { run: 'lead', parentTaskId: 'parent', depth: 1 })), more: 7 });

function sidebarFixture(data = ledPage(), open = true) {
  const dom = createDOM(), app = { hostId: 'self', wsId: 'w1' };
  const listeners = new Map(), reads = [], errors = [], pages = new Map([['self/w1', data]]);
  const bus = {
    on(name, fn) { if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(fn); },
    emit(name) { for (const fn of listeners.get(name) || []) fn(); },
  };
  const context = vm.createContext({ ...dom, app, bus, ...B, console,
    store: { get: () => open ? ['w1'] : [], set: noop }, setInterval: noop,
    apiFor: host => ({ tasks: async ws => { reads.push([host, ws]); return { data: pages.get(`${host}/${ws}`) || { tasks: [], more: 0 }, etag: '' }; } }),
    toast: noop, toastError: (...args) => errors.push(args), addPane: noop, revealPane: noop, allPanes: () => [],
    statusEl: () => dom.document.createElement('span'), cliLogo: () => dom.document.createElement('span'),
    icon: () => dom.document.createElement('span'), stamp: node => node, navSeq: 0, isMac: true,
  });
  const util = read('util.js');
  vm.runInContext(section(util, 'export function h(', '// put(')
    + section(util, 'function listen(', '\nconst OPAQUE')
    + read('bgtasks.js').replace(/^import [^;]+;\n/gm, '').replace(/^export /gm, ''), context);
  const tree = dom.document.createElement('div'); dom.document.body.append(tree);
  // Production sidebar no longer renders background tasks. The full renderer
  // contract lives in check-team-tree-dom; this tree only checks browser events
  // never recreate the removed section.
  const render = () => tree.replaceChildren();
  const refresh = vm.runInContext('refreshBgTasks', context);
  let initialized = false;
  return { ...dom, context, app, pages, reads, errors, tree, render,
    tasksFor: ws => vm.runInContext(`bgTasks(${JSON.stringify(ws)})`, context),
    async refresh() { if (initialized) await refresh(); else { initialized = true; context.initBgTasks(); await flush(); } },
    async setData(value) { pages.set(`${app.hostId}/${app.wsId}`, value); await this.refresh(); },
    scope(host, ws) { app.hostId = host; app.wsId = ws; bus.emit('host'); bus.emit('workspace'); },
  };
}

function assertNoSidebarTasks(f) {
  assert.equal(f.tree.querySelectorAll('.bgtasks-row, .bgtask-row, .bgteam-row, .bgtasks-more').length, 0);
  assert.doesNotMatch(f.tree.textContent, /没有 Lead 的后台任务|另有 \d+ 个任务未显示/);
}

async function browserFixture(data) {
  const sidebar = sidebarFixture(data); await sidebar.refresh();
  const { document } = sidebar;
  const feed = pageEvents([{ file: 'browser-client.js', names: ['BrowserConnection'] }], { globals: { HostError } });
  const sent = [], closed = [], bpanes = new Map();
  const context = vm.createContext({ h: sidebar.context.h, M, console, document, bpanes, tabs: [], groups: [], tabsSig: null,
    workspace: 'w1', workspaceHost: 'self', ws: 'w1', hostID: 'self',
    app: { wsId: 'w1', settings: { browserAutoOpen: false }, agents: new Map() },
    state: { state: 'idle' }, host: null, revision: 0, pushed: false, catalogWarning: null,
    known: new Set(), histories: new Map(), zooms: new Map(), loadErrors: new Map(), assistance: new Map(), snapshots: new Map(),
    activity: new Map(), openedClaims: new Set(), recording: null,
    showCatalogWarning: noop, syncTakeoverControl: noop, restoreBorrowedDefaults: noop, saveUiNow: noop,
    scheduleFrames: noop, refreshTabs: noop, flashAgents: noop, count: noop, noteBrowserControl: noop, armExpiry: noop,
    renderSidebar: sidebar.render, allPanes: () => [], BrowserConnection: feed.BrowserConnection,
    activeClient: () => ({ hostID: 'self' }), mine: () => true,
    nativeBrowser: (op, fields) => { sent.push({ op, ...fields }); return true; },
    isHttpUrl: url => /^https?:\/\//.test(url), toast: noop, toastError: (...args) => sidebar.errors.push(args),
    manualReconnect: noop, reasonText: () => '', REASON_TEXT: {},
    closePane: key => { closed.push(key); bpanes.delete(key); },
  });
  const browser = read('browser.js');
  const method = (start, end) => vm.runInContext(`({${section(browser, start, end)}})`, context);
  vm.runInContext(section(browser, 'const renderPanes =', '\nconst findPane =')
    + section(browser, 'let observedAutoBrowsers =', 'function syncWorkspace()')
    + section(browser, 'function onTabs(ev)', '\n// B-12:')
    + section(browser, 'function onActivity(m)', '\n// The tab the shell opened')
    + section(browser, 'function badges(sidebar = true)', '\nfunction busyBadge('), context);
  const pane = { key: 'browser:fixture', ws: 'w1', hostID: 'self', native: true, started: false, st: { tab: null, group: null },
    connectionState: document.createElement('div'), addr: document.createElement('input'), addrDrop: { hidden: true },
    findUI: { close: noop }, closeSuggestions: noop, clearLoadError: noop, disposed: false,
    group: () => context.groups.find(g => g.id === pane.st.group),
    pageTabs: () => M.paneTabs(context.tabs, pane.st.group), cur: () => context.tabs.find(t => t.id === pane.st.tab),
    ensureGroup: async () => pane.st.group,
    render() { this.renderConnection(); },
    ...method('  renderConnection() {', '\n  renderDownloads()'),
    ...method('  startPage() {', '\n  async go('),
    ...method('  async go(text) {', '\n  nav(what,'),
    ...method('  closeTab(t) {', '\n  async reorder('),
  };
  context.tabById = id => context.tabs.find(t => t.id === id);
  bpanes.set(pane.key, pane); document.body.append(pane.connectionState, pane.addr);
  // The shipped subscription callback renders state changes and retries.
  vm.runInContext(section(browser, '  sock = new BrowserConnection(', '\n}\nexport function initBrowser()'), context);
  feed.sock().up();
  const directory = (tabs = [], groups = [], extra = {}) => feed.frame('browser', 'w1', {
    type: 'tabs', ws: 'w1', revision: context.revision + 1, tabs, groups,
    host: { connected: true, ready: true, available: true }, ...extra,
  });
  const activity = () => feed.frame('browser', 'w1', { type: 'browserActivity', ws: 'w1', run: 'worker', op: 'open' });
  return { ...sidebar, feed, context, pane, sent, closed, directory, activity,
    close() { context.sock.close(); },
  };
}

test('count-only task data remains available without a sidebar group', async () => {
  const f = sidebarFixture(); await f.refresh();
  const g = B.taskGroups(ledPage().tasks, Date.now(), 7);
  assert.equal(g.total, 7); assert.equal(g.hidden, 7); assert.deepEqual(g.groups, []);
  f.render();
  assertNoSidebarTasks(f);
});

test('empty, expired and collapsed task data never creates sidebar rows', async () => {
  const f = sidebarFixture({ tasks: [], more: 0 }); await f.refresh(); f.render();
  assertNoSidebarTasks(f);
  await f.setData({ tasks: [task('old', { state: 'done', finished: '2020-01-01T00:00:00Z' })], more: 2 }); f.render();
  assertNoSidebarTasks(f);
  const collapsed = sidebarFixture(ledPage(), false); await collapsed.refresh(); collapsed.render();
  assertNoSidebarTasks(collapsed);
});

test('named and nested Lead task data is preserved without rendering it in the sidebar', async () => {
  const records = [task('named', { team: 'build' }), task('plain'), task('child', { run: 'lead', team: 'hidden', depth: 2 })];
  const grouped = B.taskGroups(records, Date.now(), 0);
  assert.deepEqual(grouped.groups.map(group => group.label), ['build', '未分组']);
  const f = sidebarFixture({ tasks: records, more: 0 });
  await f.refresh(); f.render();
  assertNoSidebarTasks(f);
  await f.setData({ tasks: [task('plain')], more: 0 }); f.render();
  assertNoSidebarTasks(f);
});

test('task groups can disappear after worker completion or a new snapshot without stopping the browser feed', async t => {
  for (const tasks of [ledPage().tasks, [task('finished', { state: 'done', finished: '2020-01-01T00:00:00Z' })], []]) await t.test(`visible groups removed: ${tasks.length} source rows`, async () => {
    const f = await browserFixture({ tasks: [task('standalone', { team: 'build' })], more: 7 });
    try {
      f.directory(); f.activity();
      assertNoSidebarTasks(f);
      await f.setData({ tasks, more: 7 }); f.directory(); f.activity();
      assert.equal(f.context.sock.blocked, false);
      assert.equal(f.context.state.state, 'open');
      assertNoSidebarTasks(f);
    } finally { f.close(); }
  });
});

test('empty browser directories, page creation, last-page close and group removal stay usable', async () => {
  const f = await browserFixture(ledPage());
  try {
    f.directory(); f.activity();
    assert.equal(f.context.sock.blocked, false);
    assert.equal(f.pane.st.tab, null);
    const group = { id: 'b1', ws: 'w1', session: 'w1/session/native-session' };
    f.directory([], [group]); f.activity();
    assert.equal(f.context.groups.length, 1); assert.equal(f.context.tabs.length, 0);
    f.pane.st.group = group.id;
    assert.equal(await f.pane.go('example.com/first'), true);
    assert.deepEqual(f.sent.at(-1), { op: 'open', url: 'https://example.com/first', group: 'b1' });
    const page = { id: 't1', ws: 'w1', group: 'b1', owner: 'session:native-session', url: 'https://example.com/first' };
    f.directory([page], [{ ...group, current: 't1' }]); f.activity();
    assert.equal(f.pane.st.tab, 't1');
    assert.equal(await f.pane.go('https://example.com/next'), true);
    assert.deepEqual(f.sent.at(-1), { op: 'navigate', tab: 't1', url: 'https://example.com/next' });
    f.pane.startPage();
    assert.equal(f.pane.st.tab, null);
    assert.equal(await f.pane.go('https://example.com/second'), true);
    assert.deepEqual(f.sent.at(-1), { op: 'open', url: 'https://example.com/second', group: 'b1' });
    f.directory([page, { ...page, id: 'second' }], [{ ...group, current: 'second' }]);
    assert.equal(f.pane.st.tab, 'second');
    f.pane.closeTab(f.pane.cur());
    assert.deepEqual(f.sent.at(-1), { op: 'close', tab: 'second' });
    f.directory([page], [{ ...group, current: 't1' }]);
    assert.equal(f.pane.st.tab, 't1');
    f.pane.closeTab(f.pane.cur());
    assert.deepEqual(f.sent.at(-1), { op: 'close', tab: 't1' });
    f.directory([], [group]); f.activity();
    assert.equal(f.pane.st.tab, null); assert.equal(f.pane.st.group, 'b1');
    assert.equal(await f.pane.go('https://example.com/reopen'), true);
    assert.equal(f.sent.at(-1).op, 'open');
    f.directory([{ ...page, id: 't2' }], [{ ...group, current: 't2' }]);
    assert.equal(f.pane.st.tab, 't2');
    f.directory([], []); f.activity();
    assert.equal(f.pane.serverClosed, true);
    assert.deepEqual(f.closed, ['browser:fixture']);
    assert.equal(f.context.sock.blocked, false);
    assert.equal(f.errors.length, 0);
  } finally { f.close(); }
});

test('a stopped feed retries to a fresh directory, clears its error and accepts later changes', async () => {
  const f = await browserFixture(ledPage());
  try {
    f.directory();
    f.feed.frame('browser', 'w1', { type: 'tabs', ws: 'other', tabs: [] });
    assert.equal(f.context.sock.blocked, true);
    assert.match(f.pane.connectionState.textContent, /浏览器目录已停止更新/);
    const n = f.feed.subscribes().length;
    f.pane.connectionState.querySelector('button').click();
    assert.equal(f.context.sock.blocked, false);
    assert.equal(f.feed.subscribes().length, n + 1);
    f.directory(); f.activity();
    assert.equal(f.context.state.state, 'open');
    assert.equal(f.pane.connectionState.hidden, true);
    assert.doesNotMatch(f.pane.connectionState.textContent, /已停止更新|不匹配/);
    f.directory([{ id: 'after-retry', ws: 'w1', url: 'https://example.com' }]); f.activity();
    assert.equal(f.context.tabs[0].id, 'after-retry');
    f.directory(); f.activity();
    assert.equal(f.context.tabs.length, 0);
    assert.equal(f.context.sock.blocked, false);
  } finally { f.close(); }
});

test('reconnecting the event transport reapplies empty and later populated directories', async () => {
  const f = await browserFixture(ledPage());
  try {
    f.directory(); f.activity();
    f.feed.sock().down('retry', '连接中断');
    assert.match(f.pane.connectionState.textContent, /正在重连/);
    f.feed.sock().up(); f.directory(); f.activity();
    assert.equal(f.context.state.state, 'open');
    assert.equal(f.pane.connectionState.hidden, true);
    f.directory([{ id: 'reconnected', ws: 'w1' }]); f.activity();
    assert.equal(f.context.tabs[0].id, 'reconnected');
    assert.equal(f.context.sock.blocked, false);
  } finally { f.close(); }
});

test('task data remains isolated across hosts and workspaces without sidebar rows', async () => {
  const f = sidebarFixture(); await f.refresh(); f.render();
  assertNoSidebarTasks(f);
  f.pages.set('remote/w1', { tasks: [task('remote', { team: 'remote-team' })], more: 0 });
  f.scope('remote', 'w1'); f.render();
  assertNoSidebarTasks(f);
  await flush(); await flush(); f.render();
  assert.deepEqual(f.tasksFor('w1').map(t => t.id), ['remote']);
  assertNoSidebarTasks(f);
  f.scope('remote', 'w2'); await flush(); await flush(); f.render();
  assert.deepEqual(f.tasksFor('w2'), []);
  assertNoSidebarTasks(f);
  f.scope('self', 'w1'); await flush(); await flush(); f.render();
  assert.equal(f.tasksFor('w1').length, 200);
  assertNoSidebarTasks(f);
  assert.deepEqual(f.reads, [['self', 'w1'], ['remote', 'w1'], ['remote', 'w2'], ['self', 'w1']]);
});
