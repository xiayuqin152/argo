import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as M from '../../js/browser-model.js';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const section = (src, start, end) => {
  const i = src.indexOf(start);
  const j = src.indexOf(end, i + start.length);
  assert.ok(i >= 0 && j > i, `missing slice ${start} .. ${end}`);
  return src.slice(i, j);
};

test('shouldFollowActivity prevents tab hijacking when user is interacting or locked on another tab', () => {
  const agentTab = { id: 't1', owner: 'agent:run-1', takeover: false };
  const userTab = { id: 'u1', owner: 'user', takeover: false };
  const takenOver = { id: 't1', owner: 'agent:run-1', takeover: true };

  // Never switch when target is absent or already shown.
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: null }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't1' }), false);

  // Never hijack when user clicked/selected a tab, owns the tab, took over, or interacts with chrome.
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', userLocked: true }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', interactive: true }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: userTab, targetTab: 't2' }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: takenOver, targetTab: 't2' }), false);

  // Throttle rapid passive Agent multi-tab ping-pong within cooldown.
  const now = 10_000;
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', lastSwitchAt: now - 500, now }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', lastSwitchAt: now - M.ACTIVITY_FOLLOW_COOLDOWN_MS, now }), true);

  // An empty pane follows immediately when untouched.
  assert.equal(M.shouldFollowActivity({ currentTab: null, targetTab: 't2', lastSwitchAt: now - 100, now }), true);
});

test('agentBadgeModel prioritizes ask > busy > hidden-with-tabs and hides when pane is already open & idle', () => {
  assert.equal(M.agentBadgeModel({ ask: { tab: 't1' }, busy: true, tabCount: 3, paneOpen: false })?.kind, 'ask');
  assert.equal(M.agentBadgeModel({ busy: true, tabCount: 3, paneOpen: true })?.kind, 'busy');
  const hiddenSingle = M.agentBadgeModel({ tabCount: 1, paneOpen: false });
  assert.equal(hiddenSingle?.kind, 'hidden');
  assert.equal(hiddenSingle?.terminalLabel, '展开浏览器');
  const hiddenMulti = M.agentBadgeModel({ tabCount: 3, paneOpen: false });
  assert.equal(hiddenMulti?.kind, 'hidden');
  assert.equal(hiddenMulti?.terminalLabel, '展开浏览器 (3)');
  assert.equal(hiddenMulti?.label, '浏览器 · 3');
  assert.equal(M.agentBadgeModel({ tabCount: 3, paneOpen: true }), null);
  assert.equal(M.agentBadgeModel({ tabCount: 0, paneOpen: false }), null);

  const tabs = [
    { id: 't1', owner: 'agent:r1' },
    { id: 't2', owner: 'agent:r1' },
    { id: 't3', owner: 'agent:r2' },
    { id: 'u1', owner: 'user' },
  ];
  assert.equal(M.agentTabCount(tabs, 'r1'), 2);
  assert.equal(M.agentTabCount(tabs, 'r2'), 1);
  assert.equal(M.agentTabCount(tabs, 'r3'), 0);
});

test('closePane with keepBrowser skips beforeClose (preserves server tab group) while removing the pane locally', async () => {
  const terminals = read('js/terminals.js');
  const closeSrc = section(terminals, 'async function closePane(', '// FT13-02');
  let beforeCloseCalls = 0, dropped = 0;
  const pane = {
    kind: 'browser',
    key: 'browser:b1',
    id: 'b1',
    hostID: 'h1',
    beforeClose: async () => { beforeCloseCalls++; return true; },
  };
  const env = vm.createContext({
    panes: new Map([[pane.key, pane]]),
    focusRef: () => ({ hostID: 'h1', wsID: 'w1' }),
    stillFocused: () => true,
    asksBeforeClose: () => false,
    dropClosedPane: () => { dropped++; },
    WeakMap,
  });
  vm.runInContext(closeSrc, env);

  await env.closePane(pane.key, { ask: false, keepBrowser: true });
  assert.equal(beforeCloseCalls, 0, 'collapsing a browser pane must not invoke beforeClose / DELETE group');
  assert.equal(dropped, 1, 'collapsed pane must still be dropped from the split tree');

  await env.closePane(pane.key, { ask: false });
  assert.equal(beforeCloseCalls, 1, 'normal closePane still invokes beforeClose');
});

test('loom-dark.js registers privileged native fetch on both DarkReader.setFetchMethod and DarkReader.Plugins.fetch', async () => {
  const glue = fs.readFileSync(new URL('../../../mac/Resources/browser/loom-dark.js', import.meta.url), 'utf8');
  const nativeCalls = [];
  let registeredFetchMethod = null;
  let enabled = false;
  const DarkReader = {
    setFetchMethod(fn) { registeredFetchMethod = fn; },
    enable() { enabled = true; },
    disable() { enabled = false; },
    isEnabled: () => enabled,
  };
  const DarkReaderDetector = {
    stopDarkThemeDetector() {},
    runDarkThemeDetector(cb) { cb(false); },
  };
  const env = vm.createContext({
    URL,
    Response,
    Map,
    Set,
    Array,
    Object,
    Error,
    Promise,
    String,
    location: { protocol: 'https:', hostname: 'wj.example.com', href: 'https://wj.example.com/q/1' },
    document: { documentElement: {}, readyState: 'complete' },
    DarkReader,
    DarkReaderDetector,
    webkit: {
      messageHandlers: {
        argoDarkFetch: {
          async postMessage(payload) {
            nativeCalls.push(payload);
            if (payload.responseType === 'data-url') {
              return { ok: true, status: 200, contentType: 'image/png', dataURL: 'data:image/png;base64,AA==' };
            }
            return { ok: true, status: 200, contentType: 'text/css', text: '.card { background: #fff; }' };
          },
        },
      },
    },
  });
  env.globalThis = env;
  vm.runInContext(glue, env);

  assert.equal(typeof registeredFetchMethod, 'function');
  assert.equal(typeof DarkReader.Plugins?.fetch, 'function');

  // Cross-origin CSS via Plugins.fetch (deduped for concurrent identical requests)
  const [css1, css2] = await Promise.all([
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/app.css', responseType: 'text', mimeType: 'text/css' }),
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/app.css', responseType: 'text', mimeType: 'text/css' }),
  ]);
  assert.equal(css1, '.card { background: #fff; }');
  assert.equal(css2, '.card { background: #fff; }');
  assert.equal(nativeCalls.length, 1, 'concurrent identical CSS fetches are coalesced');

  // Cross-origin image data-url fetches are disabled without invoking native argoDarkFetch
  await assert.rejects(
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/bg.png', responseType: 'data-url' }),
    /image data-url fetch disabled/
  );
  assert.equal(nativeCalls.length, 1, 'disabled data-url fetch must not call native handler');

  // Fallback setFetchMethod also returns a valid Response backed by native handler
  const resp = await registeredFetchMethod('https://cdn.example.com/other.css');
  assert.equal(await resp.text(), '.card { background: #fff; }');
});

test('unbound personal browser pane does not steal collapsed Agent run or hide 展开浏览器 badge', () => {
  const browser = read('js/browser.js');
  const agentRunSrc = section(browser, '  agentRun() {', '\n  async hidePane()');
  const badgesSrc = section(browser, 'function badges(sidebar = true)', '\nfunction busyBadge(');
  const extraSrc = section(browser, 'addAgentRowExtra((a) => {', '\nfunction askBadge(');

  const tabs = [
    { id: 't-agent', ws: 'w1', group: 'g-agent', owner: 'agent:run-1', url: 'https://example.com' },
    { id: 't-user', ws: 'w1', group: 'g-user', owner: 'user', url: 'https://example.org' },
  ];
  const groups = [
    { id: 'g-agent', ws: 'w1', session: 'w1/run/run-1', current: 't-agent' },
    { id: 'g-user', ws: 'w1', session: '', current: 't-user' },
  ];
  const makeNode = (tag) => {
    const node = {
      tag, dataset: {}, children: [],
      querySelector(sel) {
        if (sel === '.pane-head') return this.head || null;
        if (sel === '.bw-busy') return this.children.find((c) => c._cls === 'bw-busy') || null;
        if (sel === '.acts') return this.acts || null;
        return null;
      },
      insertBefore(el) { this.children.push(el); el._parent = this; },
      remove() { if (this._parent) this._parent.children = this._parent.children.filter((x) => x !== this); },
    };
    return node;
  };
  const head = makeNode('div');
  const termPane = { kind: 'terminal', key: 'terminal:t1', agent: { run: 'run-1', state: 'working' }, el: { querySelector: (s) => s === '.pane-head' ? head : null } };
  const bpanes = new Map();
  let sidebarRenders = 0, extraRefreshes = 0;
  let registeredExtra = null, registeredOpts = null;
  const env = vm.createContext({
    M, tabs, groups, bpanes, workspace: 'w1',
    activity: new Map(),
    app: { agents: new Map([['run-1', { run: 'run-1', ws: 'w1', state: 'working' }]]) },
    allPanes: () => [termPane],
    findPane: (pred) => [...bpanes.values()].find(pred) || null,
    renderSidebar: () => { sidebarRenders++; },
    refreshAgentExtras: () => { extraRefreshes++; },
    askBadge: (run, tab, label) => ({ _cls: 'bw-busy', kind: 'ask', run, tab, label, dataset: {} }),
    busyBadge: (run, label, opts) => ({ _cls: 'bw-busy', kind: opts?.kind, run, label, dataset: {} }),
    addAgentRowExtra: (fn, opts) => { registeredExtra = fn; registeredOpts = opts; },
  });
  const proto = vm.runInContext(`({${agentRunSrc}})`, env);
  vm.runInContext(badgesSrc + '\n' + extraSrc, env);

  const makeBrowserPane = (st) => Object.assign(Object.create(proto), {
    ws: 'w1', disposed: false, st,
    group() { return groups.find((g) => g.id === this.st.group); },
    cur() { return tabs.find((t) => t.id === this.st.tab) || null; },
    pageTabs() { return M.paneTabs(tabs, this.st.group); },
  });

  // 1. Personal start-page browser (group: null, tab: null) must NOT steal run-1!
  const personalStart = makeBrowserPane({ group: null, tab: null, run: null });
  assert.equal(personalStart.agentRun(), '');
  bpanes.set('b-personal', personalStart);
  env.badges(true);
  assert.equal(head.querySelector('.bw-busy')?.label, '展开浏览器', 'personal start-page pane must not hide collapsed Agent badge');
  assert.equal(sidebarRenders, 1);
  assert.equal(extraRefreshes, 1, 'badges() calls refreshAgentExtras() alongside renderSidebar()');

  // 2. Personal pane viewing a user tab without group still returns ''.
  personalStart.st.tab = 't-user';
  assert.equal(personalStart.agentRun(), '');

  // 3. Unbound pane explicitly viewing an Agent tab returns that tab's run.
  personalStart.st.tab = 't-agent';
  assert.equal(personalStart.agentRun(), 'run-1');

  // 4. Group-bound Agent pane returns run-1 even when viewing another tab in its group.
  personalStart.st.tab = null;
  const boundAgent = makeBrowserPane({ group: 'g-agent', tab: 't-user', run: null });
  assert.equal(boundAgent.agentRun(), 'run-1');

  // 5. addAgentRowExtra registers { nav: true } and guards against cross-workspace agents.
  assert.deepEqual(JSON.parse(JSON.stringify(registeredOpts)), { nav: true });
  assert.equal(registeredExtra({ run: 'run-1', ws: 'w2', state: 'working' }), null, 'other workspace must not borrow active workspace tabs');
  const activeExtra = registeredExtra({ run: 'run-1', ws: 'w1', state: 'working' });
  assert.equal(activeExtra?.label, '展开浏览器');
});

test('scheduleBadges coalesces syncWorkspace, agents, terminals-changed, and context to restore terminal header badges', () => {
  const browser = read('js/browser.js');
  const syncSrc = section(browser, 'const scheduleBadges =', '\nexport function initBrowser()');
  const initTail = section(browser, "  for (const ev of ['context', 'terminals-changed'])", '\n  bus.on(\'settings\'');

  const listeners = new Map();
  const timers = [];
  let badgeCalls = [];
  const env = vm.createContext({
    soon: (fn) => {
      let scheduled = false;
      return () => { if (!scheduled) { scheduled = true; timers.push(() => { scheduled = false; fn(); }); } };
    },
    badges: (sidebar) => badgeCalls.push(sidebar),
    bus: {
      on(ev, fn) { if (!listeners.has(ev)) listeners.set(ev, []); listeners.get(ev).push(fn); },
      emit(ev) { for (const fn of listeners.get(ev) || []) fn(); },
    },
    workspace: null, workspaceHost: null, app: { wsId: 'w1' },
    activeHostID: () => 'host-a', activeClient: () => ({ hostID: 'host-a' }),
    snapshots: new Map([['w1', { tabs: [{ id: 't1', owner: 'agent:r1' }], groups: [], host: null, revision: 1 }]]),
    tabs: [], groups: [], host: null, revision: 0, pushed: false, tabsSig: null,
    known: new Set(), activity: new Map(), lastMine: null, picking: null, expiryTimer: 0, closedWeb: [],
    histories: new Map(), zooms: new Map(), actionCues: new Map(), nativeFocus: new Map(),
    problems: new Map(), bpanes: new Map(), lastPointerPane: null, problemListWanted: null,
    stopRecording() {}, resetBrowserControl() {}, closeHistoryPopover() {}, closeProblemsPopover() {},
    clearTimeout() {}, inShell: () => false, shellHas: () => false, SHELL_CAP: {},
    BrowserConnection: class { start() {} close() {} },
    onEvent() {}, onBrowserState() {}, scheduleFrames() {}, visiblePane: () => true,
    nativeBrowser() {},
  });
  vm.runInContext(syncSrc + '\nfunction wire() {\n' + initTail + '\n}\nwire();', env);

  // syncWorkspace restores cached tabs and schedules badges(false).
  env.syncWorkspace();
  assert.equal(env.tabs.length, 1);
  // Burst of terminals-changed + context + agents coalesces into a single badges(false) call.
  env.bus.emit('terminals-changed');
  env.bus.emit('context');
  env.bus.emit('agents');
  assert.equal(timers.length, 1, 'burst coalesces onto one scheduleBadges timer');
  timers.shift()();
  assert.deepEqual(badgeCalls, [false]);

  // Later swapTerminal (terminals-changed alone) or context switch re-schedules badges(false).
  env.bus.emit('terminals-changed');
  assert.equal(timers.length, 1);
  timers.shift()();
  assert.deepEqual(badgeCalls, [false, false]);

  env.bus.emit('context');
  assert.equal(timers.length, 1);
  timers.shift()();
  assert.deepEqual(badgeCalls, [false, false, false]);
});

test('onTabs resolves userLockedTab="" cleanly and agentMenu + start-page recent clicks route through userShow', async () => {
  const browser = read('js/browser.js');
  const onTabsSrc = section(browser, 'function onTabs(ev)', '\nfunction onHost(');
  const agentMenuSrc = section(browser, '  agentMenu() {', '\n  pageMenu()');
  const startRecentSlice = section(browser, "if (nextView.kind === 'start')", "} else if (nextView.kind === 'web')");

  const bpanes = new Map();
  const env = vm.createContext({
    M, bpanes, tabs: [], groups: [], tabsSig: null, workspace: 'w1',
    known: new Set(), histories: new Map(), zooms: new Map(), loadErrors: new Map(),
    assistance: new Map(), snapshots: new Map(), activity: new Map(), pushed: false, revision: 0, host: null,
    catalogWarning: null, sock: { protocolError: (msg) => { throw new Error(msg); } },
    document: { activeElement: null },
    showCatalogWarning() {}, syncTakeoverControl() {}, restoreBorrowedDefaults() {},
    saveUiNow() {}, renderAll() {}, flashAgents() {}, badges() {}, scheduleFrames() {}, count() {},
    closePane() {}, latestTabOf: () => null, agentInfo: () => null,
    tabById: (id) => env.tabs.find((t) => t.id === id) || null,
  });
  vm.runInContext(onTabsSrc, env);

  const pane = {
    ws: 'w1', key: 'browser:b1', started: true,
    st: { group: null, tab: null, run: null },
    userLockedTab: '',
    group() { return env.groups.find((g) => g.id === this.st.group) || null; },
    pageTabs() { return M.paneTabs(env.tabs, this.st.group); },
    findUI: { close() {} }, closeSuggestions() {},
  };
  bpanes.set('b1', pane);

  // 1. While staying on start page (tab === null), userLockedTab remains "".
  env.onTabs({ type: 'tabs', ws: 'w1', revision: 1, tabs: [], groups: [] });
  assert.equal(pane.userLockedTab, '');

  // 2. Navigating from start page into a newly opened user-owned tab promotes "" -> tab id.
  pane.st.group = 'g1';
  env.onTabs({
    type: 'tabs', ws: 'w1', revision: 2,
    tabs: [{ id: 't-user', ws: 'w1', group: 'g1', owner: 'user', url: 'https://example.com' }],
    groups: [{ id: 'g1', ws: 'w1', current: 't-user' }],
  });
  assert.equal(pane.st.tab, 't-user');
  assert.equal(pane.userLockedTab, 't-user', '"" promotes to the opened user tab id');

  // 3. Closing that user tab clears userLockedTab to null so Agent following is not deadlocked.
  env.onTabs({
    type: 'tabs', ws: 'w1', revision: 3,
    tabs: [{ id: 't-agent-1', ws: 'w1', group: 'g1', owner: 'agent:r1', url: 'https://example.org' }],
    groups: [{ id: 'g1', ws: 'w1', current: 't-agent-1' }],
  });
  assert.equal(pane.st.tab, 't-agent-1');
  assert.equal(pane.userLockedTab, null, 'closing user tab clears lock');

  // 4. If userLockedTab was "" and onTabs lands directly on an Agent tab, clear to null.
  pane.st.tab = null;
  pane.userLockedTab = '';
  env.onTabs({
    type: 'tabs', ws: 'w1', revision: 4,
    tabs: [{ id: 't-agent-2', ws: 'w1', group: 'g1', owner: 'agent:r1', url: 'https://example.net' }],
    groups: [{ id: 'g1', ws: 'w1', current: 't-agent-2' }],
  });
  assert.equal(pane.st.tab, 't-agent-2');
  assert.equal(pane.userLockedTab, null, 'landing on Agent tab clears "" lock instead of deadlocking following');

  // 5. agentMenu() routes clicks through this.userShow(...) and focuses view only when allowed.
  let menuItems = null;
  const userShowCalls = [];
  let focusCalls = 0;
  let allowShow = true;
  const menuEnv = vm.createContext({
    M, tabs: [{ id: 't-agent-2', ws: 'w1', group: 'g1', owner: 'agent:r1', url: 'https://example.net', title: 'Agent Page' }],
    activity: new Map(), sleeping: new Set(),
    agentName: () => 'Agent 1', agentLogo: () => null, takenOver: () => false,
    contextMenu: (_x, _y, items) => { menuItems = items; },
  });
  const menuProto = vm.runInContext(`({${agentMenuSrc}})`, menuEnv);
  const menuPane = Object.assign(Object.create(menuProto), {
    st: { tab: null },
    agentBtn: { getBoundingClientRect: () => ({ left: 0, bottom: 0 }) },
    view: { focus: () => { focusCalls++; } },
    userShow: async (id) => { userShowCalls.push(id); return allowShow; },
  });
  menuPane.agentMenu();
  const tabItem = menuItems.find((it) => it.title === 'https://example.net');
  assert.ok(tabItem);
  tabItem.onClick();
  await new Promise(setImmediate);
  assert.deepEqual(userShowCalls, ['t-agent-2']);
  assert.equal(focusCalls, 1);

  allowShow = false;
  tabItem.onClick();
  await new Promise(setImmediate);
  assert.deepEqual(userShowCalls, ['t-agent-2', 't-agent-2']);
  assert.equal(focusCalls, 1, 'cancelled userShow must not steal view focus');

  // 6. Start-page recent-tab click routes through this.userShow(x.id).
  assert.match(startRecentSlice, /onclick:\s*\(\)\s*=>\s*void this\.userShow\(x\.id\)/);
});

test('browser-model parses terminal/session owners, counts terminal tabs, and follows unmanaged/session activity', () => {
  assert.equal(M.ownerTerminal('terminal:t-manual'), 't-manual');
  assert.equal(M.ownerTerminal('terminal:'), null);
  assert.equal(M.ownerTerminal('agent:run-1'), null);
  assert.equal(M.ownerTerminal('user'), null);

  assert.equal(M.ownerSession('session:ext-1'), 'ext-1');
  assert.equal(M.ownerSession('session:42:start'), '42:start');
  assert.equal(M.ownerSession('session:'), null);
  assert.equal(M.ownerSession('terminal:t1'), null);

  assert.deepEqual(M.sessionOwner('w1/run/r1'), { kind: 'run', id: 'r1' });
  assert.deepEqual(M.sessionOwner('w1/terminal/t-manual'), { kind: 'terminal', id: 't-manual' });
  assert.deepEqual(M.sessionOwner('w1/session/ext-1'), { kind: 'session', id: 'ext-1' });
  assert.equal(M.sessionOwner('w1/user'), null);
  assert.equal(M.sessionOwner(''), null);

  const groups = [
    { id: 'g-manual', ws: 'w1', session: 'w1/terminal/t-manual', terminal: 't-manual' },
    { id: 'g-sess-only', ws: 'w1', session: 'w1/terminal/t-cli', terminal: '' },
    { id: 'g-user', ws: 'w1', session: '', terminal: '' },
  ];
  const tabs = [
    { id: 't147', group: 'g-manual', owner: 'terminal:t-manual' },
    { id: 't148', group: 'g-manual', owner: 'terminal:t-manual' },
    { id: 't149', group: 'g-manual', owner: 'user' }, // user tab inside terminal's group still belongs to that group
    { id: 't150', group: 'g-sess-only', owner: 'user' },
    { id: 't151', group: 'g-user', owner: 'user' },
    { id: 't152', group: '', owner: 'terminal:t-solo' },
  ];
  assert.equal(M.terminalTabCount(tabs, 't-manual', groups), 3);
  assert.equal(M.terminalTabCount(tabs, 't-cli', groups), 1);
  assert.equal(M.terminalTabCount(tabs, 't-solo', groups), 1);
  assert.equal(M.terminalTabCount(tabs, 't-none', groups), 0);

  // shouldFollowActivity allows unmanaged terminal and external session tabs, never user tabs.
  const now = 20_000;
  assert.equal(M.shouldFollowActivity({ currentTab: { id: 't147', owner: 'terminal:t-manual', takeover: false }, targetTab: 't148', lastSwitchAt: now - M.ACTIVITY_FOLLOW_COOLDOWN_MS, now }), true);
  assert.equal(M.shouldFollowActivity({ currentTab: { id: 't147', owner: 'terminal:t-manual', takeover: true }, targetTab: 't148', now }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: { id: 't1', owner: 'session:ext-1', takeover: false }, targetTab: 't2', now }), true);
  assert.equal(M.shouldFollowActivity({ currentTab: { id: 'u1', owner: 'user', takeover: false }, targetTab: 't148', now }), false);
});

test('unmanaged terminal browser shows collapse button, collapses cleanly, renders badges, and reopens beside terminal', async () => {
  const browser = read('js/browser.js');
  const dismissSrc = section(browser, 'function dismissKeys(', '\nconst shownWarnings =');
  const paneMethodsSrc = section(browser, '  agentRun() {', '\n  update() {');
  const pageMenuSrc = section(browser, '  pageMenu() {', '\n  // The pill\'s menu');
  const helpersSrc = section(browser, 'function latestTabOf(run)', '\nfunction flashAgents(');
  const openTermSrc = section(browser, 'export function openTerminalTab(', '\nfunction badges(sidebar = true)').replace(/^export /, '');
  const badgesSrc = section(browser, 'function badges(sidebar = true)', '\nfunction busyBadge(');
  const extraSrc = section(browser, 'addAgentRowExtra((a) => {', '\nfunction askBadge(');

  const tabs = [
    { id: 't147', ws: 'w1', group: 'g-manual', owner: 'terminal:t-manual', url: 'https://example.test/a', title: 'Page A' },
    { id: 't148', ws: 'w1', group: 'g-manual', owner: 'terminal:t-manual', url: 'https://example.test/b', title: 'Page B' },
    { id: 'u1', ws: 'w1', group: 'g-user', owner: 'user', url: 'https://example.org', title: 'User Page' },
    { id: 's1', ws: 'w1', group: 'g-ext', owner: 'session:ext-1', url: 'https://example.net', title: 'Ext Page' },
  ];
  const groups = [
    { id: 'g-manual', ws: 'w1', session: 'w1/terminal/t-manual', terminal: 't-manual', current: 't148' },
    { id: 'g-user', ws: 'w1', session: '', terminal: '', current: 'u1' },
    { id: 'g-ext', ws: 'w1', session: 'w1/session/ext-1', terminal: '', current: 's1' },
  ];

  const makeNode = (tag) => ({
    tag, dataset: {}, children: [],
    querySelector(sel) {
      if (sel === '.bw-busy') return this.children.find((c) => c._cls === 'bw-busy') || null;
      if (sel === '.acts') return this.acts || null;
      return null;
    },
    insertBefore(el) { this.children.push(el); el._parent = this; },
    remove() { if (this._parent) this._parent.children = this._parent.children.filter((x) => x !== this); },
  });

  const head = makeNode('div');
  const unmanagedTerm = {
    kind: 'terminal', id: 't-manual', key: 'terminal:t-manual', ctx: 'ctx-1',
    agent: null,
    info: { unmanaged: { engine: 'claude', state: 'working', title: 'Resume this session' } },
    label: () => 'Resume this session',
    el: { querySelector: (s) => (s === '.pane-head' ? head : null) },
  };
  const bpanes = new Map();
  const dismissed = new Set();
  const closeCalls = [];
  const addedPanes = [];
  const revealed = [];
  const paneStates = {};
  let nextPaneSeq = 0;
  let beforeCloseCalls = 0;
  let sidebarRenders = 0, extraRefreshes = 0;
  let registeredExtra = null;
  let lastPageMenuItems = null;
  const tabMembership = new Map(); // paneKey -> leafKeys[]

  const env = vm.createContext({
    M, tabs, groups, bpanes, dismissed, workspace: 'w1',
    activity: new Map(),
    app: { wsId: 'w1', ui: { ctx: 'ctx-1', browser: paneStates }, agents: new Map(), settings: {} },
    allPanes: () => [unmanagedTerm],
    paneOf: (id) => (id === 't-manual' ? unmanagedTerm : null),
    findPane: (pred) => [...bpanes.values()].find(pred) || null,
    tabById: (id) => tabs.find((t) => t.id === id) || null,
    tabOfPane: (key) => (tabMembership.has(key) ? { tree: tabMembership.get(key) } : null),
    leafKeysOf: (tab) => (Array.isArray(tab?.tree) ? tab.tree : []),
    paneState: (id) => (paneStates[id] ||= { tab: null, run: null }),
    newId: () => `b-${++nextPaneSeq}`,
    addSessionBrowser: (leaf, tp) => {
      const st = paneStates[leaf.id];
      const np = makeBrowserPane(leaf.id, st);
      bpanes.set(leaf.id, np);
      addedPanes.push({ leaf, tp, st: { ...st } });
      return np;
    },
    revealPane: (key, opts) => revealed.push({ key, opts }),
    closePane: async (key, opts) => {
      closeCalls.push({ key, opts });
      const p = [...bpanes.values()].find((x) => x.key === key);
      if (!opts?.keepBrowser) await p?.beforeClose?.();
      if (p) { p.disposed = true; bpanes.delete(p.id); }
    },
    renderSidebar: () => { sidebarRenders++; },
    refreshAgentExtras: () => { extraRefreshes++; },
    askBadge: (run, tab, label, opts) => ({
      _cls: 'bw-busy', kind: 'ask', run, tab, label, terminal: opts?.terminal || '', dataset: {},
      remove() { if (this._parent) this._parent.children = this._parent.children.filter((x) => x !== this); },
    }),
    busyBadge: (run, label, opts) => ({
      _cls: 'bw-busy', kind: opts?.kind, run, label, iconOnly: opts?.iconOnly, terminal: opts?.terminal || '', dataset: {},
      remove() { if (this._parent) this._parent.children = this._parent.children.filter((x) => x !== this); },
      click() { if (opts?.terminal) env.openTerminalTab(opts.terminal); },
    }),
    addAgentRowExtra: (fn) => { registeredExtra = fn; },
    shellHas: () => false, SHELL_CAP: {},
    browserDarkExceptionItem: () => ({}),
    contextMenu: (_x, _y, items) => { lastPageMenuItems = items; },
    toast: () => {}, shellUpgradeToast: () => '',
  });
  vm.runInContext(dismissSrc + '\n' + helpersSrc + '\n' + openTermSrc + '\n' + badgesSrc + '\n' + extraSrc, env);
  const proto = vm.runInContext(`(class {${paneMethodsSrc}\n${pageMenuSrc}}).prototype`, env);

  const makeBrowserPane = (id, st) => Object.assign(Object.create(proto), {
    id, key: `browser:${id}`, ws: 'w1', disposed: false, st,
    hideBtn: { hidden: true, title: '' },
    pageMenuBtn: { getBoundingClientRect: () => ({ left: 0, bottom: 0 }) },
    pageActions: [],
    leaveRecording: async () => true,
    beforeClose: async () => { beforeCloseCalls++; return true; },
    group() { return groups.find((g) => g.id === this.st.group) || null; },
    cur() { return tabs.find((t) => t.id === this.st.tab) || null; },
    pageTabs() { return M.paneTabs(tabs, this.st.group); },
    show(tabId) { this.st.tab = tabId; },
  });

  // 1. Unmanaged terminal browser pane (solo or split) has hideBtn visible and 收起浏览器 in pageMenu.
  const manualPane = makeBrowserPane('b-manual', { group: 'g-manual', tab: 't148', run: null });
  tabMembership.set(manualPane.key, [manualPane.key]); // even when solo!
  assert.equal(manualPane.agentRun(), '');
  assert.equal(manualPane.agentTerminal(), 't-manual');
  assert.equal(manualPane.canCollapse(), true);
  manualPane.syncHideBtn();
  assert.equal(manualPane.hideBtn.hidden, false, 'unmanaged terminal browser must show collapse button');

  manualPane.pageMenu();
  assert.ok(lastPageMenuItems.some((it) => it.label === '收起浏览器'), 'pageMenu offers 收起浏览器 for unmanaged terminal');

  // While open and idle, no hidden badge on terminal header or sidebar.
  bpanes.set(manualPane.id, manualPane);
  env.badges(true);
  assert.equal(head.querySelector('.bw-busy'), null);
  assert.equal(registeredExtra({ run: '', terminal: 't-manual', unmanaged: true, ws: 'w1' }), null);

  // 2. hidePane() collapses without beforeClose and dismisses group/session/terminal.
  assert.equal(await manualPane.hidePane(), true);
  assert.equal(beforeCloseCalls, 0, 'hidePane must not call beforeClose / destroy server tabs');
  assert.deepEqual(JSON.parse(JSON.stringify(closeCalls)), [{ key: 'browser:b-manual', opts: { ask: false, keepBrowser: true } }]);
  assert.equal(dismissed.has('group:g-manual'), true);
  assert.equal(dismissed.has('session:w1/terminal/t-manual'), true);
  assert.equal(dismissed.has('terminal:t-manual'), true);
  assert.equal(env.activityDismissed({ group: 'g-manual', session: 'w1/terminal/t-manual', terminal: 't-manual' }), true);

  // 3. Collapsed unmanaged terminal gets 展开浏览器 (2) in .pane-head and a named globe button in its sidebar row.
  const termBadge = head.querySelector('.bw-busy');
  assert.ok(termBadge, 'collapsed unmanaged terminal shows expand badge in .pane-head');
  assert.equal(termBadge.label, '展开浏览器 (2)');
  assert.equal(termBadge.terminal, 't-manual');

  const rowBadge = registeredExtra({ run: '', terminal: 't-manual', unmanaged: true, ws: 'w1' });
  assert.ok(rowBadge, 'collapsed unmanaged terminal shows badge on sidebar row');
  assert.equal(rowBadge.node.iconOnly, true);
  assert.equal(rowBadge.node.label, '展开浏览器 (2)');
  assert.equal(rowBadge.label, '展开浏览器 (2)');
  assert.equal(registeredExtra({ run: '', terminal: 't-manual', unmanaged: true, ws: 'w2' }), null, 'other workspace must not borrow badge');

  // An unbound personal start-page pane must not hide the unmanaged terminal's collapsed badge.
  const personalStart = makeBrowserPane('b-start', { group: null, tab: null, run: null });
  tabMembership.set(personalStart.key, [personalStart.key, unmanagedTerm.key]);
  assert.equal(personalStart.agentTerminal(), '');
  assert.equal(personalStart.canCollapse(), false, 'empty start-page pane is not collapsible');
  personalStart.syncHideBtn();
  assert.equal(personalStart.hideBtn.hidden, true);
  bpanes.set(personalStart.id, personalStart);
  env.badges(true);
  assert.equal(head.querySelector('.bw-busy')?.label, '展开浏览器 (2)');
  bpanes.delete(personalStart.id);

  // 4. Live activity for unmanaged terminal switches badge to 正在用浏览器.
  env.activity.set('w1/terminal/t-manual', M.activityFrom({ type: 'browserActivity', terminal: 't-manual', session: 'w1/terminal/t-manual', group: 'g-manual', tab: 't147', op: 'eval' }));
  env.badges(true);
  assert.equal(head.querySelector('.bw-busy')?.label, '正在用浏览器');
  assert.equal(registeredExtra({ run: '', terminal: 't-manual', unmanaged: true, ws: 'w1' })?.node.label, '正在用浏览器');
  env.activity.clear();
  env.badges(true);
  assert.equal(head.querySelector('.bw-busy')?.label, '展开浏览器 (2)');

  // 5. Clicking the expand badge calls openTerminalTab('t-manual'), undismissing and reopening beside t-manual.
  head.querySelector('.bw-busy').click();
  assert.equal(dismissed.has('group:g-manual'), false, 'openTerminalTab undismisses group');
  assert.equal(dismissed.has('terminal:t-manual'), false, 'openTerminalTab undismisses terminal');
  assert.equal(addedPanes.length, 1);
  assert.equal(addedPanes[0].tp, unmanagedTerm, 'reopens right beside the unmanaged terminal');
  assert.equal(addedPanes[0].st.group, 'g-manual');
  assert.equal(addedPanes[0].st.terminal, 't-manual');
  assert.equal(addedPanes[0].st.tab, 't148');
  assert.equal(revealed.length, 1);
  assert.equal(head.querySelector('.bw-busy'), null, 'reopened pane clears 展开浏览器 badge');

  // 6. Split personal browser with open user tab is collapsible; solo personal browser is not.
  const personalTab = makeBrowserPane('b-user', { group: 'g-user', tab: 'u1', run: null });
  tabMembership.set(personalTab.key, [unmanagedTerm.key, personalTab.key]); // split ×2
  assert.equal(personalTab.isSoloPane(), false);
  assert.equal(personalTab.canCollapse(), true, 'split personal browser with open tab can collapse');
  personalTab.syncHideBtn();
  assert.equal(personalTab.hideBtn.hidden, false);

  tabMembership.set(personalTab.key, [personalTab.key]); // solo tab
  assert.equal(personalTab.isSoloPane(), true);
  assert.equal(personalTab.canCollapse(), false, 'solo personal browser does not show redundant collapse button');
  personalTab.syncHideBtn();
  assert.equal(personalTab.hideBtn.hidden, true);

  // 7. External session browser (w1/session/ext-1) can always collapse even when solo.
  const extPane = makeBrowserPane('b-ext', { group: 'g-ext', tab: 's1', run: null });
  tabMembership.set(extPane.key, [extPane.key]);
  assert.equal(extPane.agentRun(), '');
  assert.equal(extPane.agentTerminal(), '');
  assert.equal(extPane.externalSession(), 'ext-1');
  assert.equal(extPane.canCollapse(), true);
  extPane.syncHideBtn();
  assert.equal(extPane.hideBtn.hidden, false);

  assert.ok(sidebarRenders > 0 && extraRefreshes > 0);
});

test('BrowserPane.render keeps hideBtn visible in both single-tab compact bar and multi-tab head and lights unmanaged activity dot', () => {
  const dom = createDOM();
  const util = read('js/util.js');
  const browser = read('js/browser.js');
  const hSrc = section(util, 'export function h(', '// put(').replace(/^export /gm, '');
  const listenSrc = section(util, 'function listen(', '\nconst OPAQUE');
  const renderSrc = section(browser, '  render() {', '\n  // The Mac owns the page');
  const paneMethodsSrc = section(browser, '  agentRun() {', '\n  update() {');

  const tabs = [
    { id: 't147', ws: 'w1', group: 'g-manual', owner: 'terminal:t-manual', url: 'https://example.test/a', title: 'Page A', loading: false, canGoBack: false, canGoForward: false },
  ];
  const groups = [
    { id: 'g-manual', ws: 'w1', session: 'w1/terminal/t-manual', terminal: 't-manual', current: 't147' },
  ];

  // Minimal DOM helpers needed by render() + patchChildren
  Object.defineProperty(dom.Node.prototype, 'parentElement', { get() { return this.parentNode || null; } });
  dom.Node.prototype.insertBefore = function(node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.activeElement = null;

  const activity = new Map();
  const env = vm.createContext({
    ...dom, M, tabs, groups, activity, workspace: 'w1',
    app: { wsId: 'w1', settings: {} },
    sleeping: new Set(), histories: new Map(), zooms: new Map(), loadErrors: new Map(),
    pendingDemos: new Map(), recording: null, picking: null, host: null, pushed: true, isMac: true,
    deferRender: () => false, count: () => {}, scheduleFrames: () => {},
    stamp: (el) => el, patchChildren: (parent, nodes) => parent.replaceChildren(...nodes),
    inert: (nodes) => nodes, sameViewState: () => true,
    icon: (name) => dom.document.createElement('span'),
    globe: () => dom.document.createElement('span'),
    favicon: () => dom.document.createElement('span'),
    tabOfPane: () => ({ tree: ['terminal:t-manual', 'browser:b-manual'] }),
    leafKeysOf: (tab) => tab.tree,
  });
  vm.runInContext(hSrc + '\n' + listenSrc, env);
  const proto = vm.runInContext(`(class {${paneMethodsSrc}\n${renderSrc}}).prototype`, env);

  const mkBtn = (tag = 'button') => dom.document.createElement(tag);
  const pane = Object.assign(Object.create(proto), {
    id: 'b-manual', key: 'browser:b-manual', ws: 'w1', disposed: false, native: true,
    st: { group: 'g-manual', tab: 't147', run: null },
    singleMode: false, layoutSeeded: true, lastUrl: null, viewState: { kind: 'native' },
    tabsEl: dom.document.createElement('div'),
    newBtn: mkBtn(), headFill: dom.document.createElement('span'),
    agentBtn: mkBtn(), hideBtn: mkBtn(), closeBtn: mkBtn(),
    singleActs: dom.document.createElement('div'),
    head: dom.document.createElement('div'),
    bar: dom.document.createElement('div'),
    backBtn: mkBtn(), fwdBtn: mkBtn(), reloadBtn: mkBtn(),
    addr: dom.document.createElement('input'), extBtn: mkBtn(), inspectBtn: mkBtn(),
    recordBtn: mkBtn(), demoStepsBtn: mkBtn(), pickBtn: mkBtn(), pickMenuBtn: mkBtn(),
    zoomBtn: mkBtn(), pageMenuBtn: mkBtn(), controlBtn: mkBtn(), historyBtn: mkBtn(),
    view: dom.document.createElement('div'),
    el: dom.document.createElement('div'),
    findUI: { resetResult() {} },
    applyCloseFocus() {}, renderAssistance() {}, renderAgentBar() {},
    renderConnection() {}, renderDownloads() {}, renderProblems() {}, renderNetHint() {},
    label: () => 'Page A',
    group() { return groups.find((g) => g.id === this.st.group) || null; },
    cur() { return tabs.find((t) => t.id === this.st.tab) || null; },
    pageTabs() { return M.paneTabs(tabs, this.st.group); },
  });
  pane.head.append(pane.tabsEl, pane.newBtn, pane.headFill, pane.agentBtn, pane.hideBtn, pane.closeBtn);

  // 1. Single-tab unmanaged browser: compact bar holds hideBtn and it is visible.
  pane.render();
  assert.equal(pane.singleMode, true);
  assert.equal(pane.head.hidden, true);
  assert.equal(pane.hideBtn.parentElement, pane.singleActs, 'single-tab mode places hideBtn in compact bar');
  assert.equal(pane.hideBtn.hidden, false, 'hideBtn is visible in single-tab compact bar for unmanaged terminal');

  // 2. Second tab added: switches to multi-tab .bw-head, hideBtn moves to .bw-head and stays visible,
  // and background unmanaged activity lights up .bw-act dot on the other tab.
  tabs.push({ id: 't148', ws: 'w1', group: 'g-manual', owner: 'terminal:t-manual', url: 'https://example.test/b', title: 'Page B', loading: false, canGoBack: false, canGoForward: false });
  activity.set('w1/terminal/t-manual', M.activityFrom({ type: 'browserActivity', terminal: 't-manual', session: 'w1/terminal/t-manual', group: 'g-manual', tab: 't148', op: 'eval' }));
  pane.render();
  assert.equal(pane.singleMode, false);
  assert.equal(pane.head.hidden, false);
  assert.equal(pane.hideBtn.parentElement, pane.head, 'multi-tab mode places hideBtn in .bw-head');
  assert.equal(pane.hideBtn.hidden, false, 'hideBtn is visible in multi-tab .bw-head for unmanaged terminal');
  const tab148El = [...pane.tabsEl.children].find((el) => el.dataset.tab === 't148');
  assert.ok(tab148El?.querySelector('.bw-act'), 'unmanaged terminal activity lights up .bw-act dot on background tab');
});

test('applyToolbarForWidth hides optional pageActions using scaled plan.narrow for compact single-tab bars', () => {
  const browser = read('js/browser.js');
  const applySrc = section(browser, '  applyToolbarForWidth(barWidth) {', '\n  commitFrame(');
  const histories = new Map([['t1', [{ seq: 1, op: 'click', ok: true }]]]);
  const env = vm.createContext({
    M, histories, recording: null, host: { available: true },
  });
  const proto = vm.runInContext(`({${applySrc}})`, env);
  const mkBtn = () => ({ hidden: false, textContent: '' });
  const pageActionEl = mkBtn();
  const pane = Object.assign(Object.create(proto), {
    ws: 'w1', native: true, singleMode: true,
    cur: () => ({ id: 't1' }),
    renderProblems: () => null,
    controlBtn: mkBtn(), inspectBtn: mkBtn(), pickBtn: mkBtn(), pickMenuBtn: mkBtn(),
    recordBtn: mkBtn(), backBtn: mkBtn(), fwdBtn: mkBtn(), extBtn: mkBtn(),
    problemsBtn: mkBtn(), demoLibBtn: mkBtn(),
    pageActions: [{ action: { visible: () => true }, el: pageActionEl }],
  });

  // At 520px with singleMode + history, barWidth >= M.NARROW_BAR (460) yet plan.narrow is true.
  pane.applyToolbarForWidth(520);
  assert.equal(pane.controlBtn.textContent, '停止');
  assert.equal(pageActionEl.hidden, true, 'pageAction hides under scaled plan.narrow');
  assert.equal(pane.inspectBtn.hidden, true);
  assert.equal(pane.pickBtn.hidden, true);

  // At 620px, wide toolbar restores pageAction and full control label.
  pane.applyToolbarForWidth(620);
  assert.equal(pane.controlBtn.textContent, '停止 Agent');
  assert.equal(pageActionEl.hidden, false);
  assert.equal(pane.inspectBtn.hidden, false);
  assert.equal(pane.pickBtn.hidden, false);
});

test('plain solo terminal toggles headless off when collapsed browser badge appears and restores headless on reopen', async () => {
  const { paneHeadState } = await import('../../js/panehead-model.js');
  const terminals = read('js/terminals.js');
  const browser = read('js/browser.js');
  const dedupeSrc = section(terminals, 'function dedupeHeads(tab)', '\n// 小 ×');
  const badgesSrc = section(browser, 'function badges(sidebar = true)', '\nfunction busyBadge(');

  const dom = createDOM();
  dom.Node.prototype.insertBefore = function(node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  const head = dom.document.createElement('div');
  head.classList.add('pane-head');
  const acts = dom.document.createElement('div');
  acts.classList.add('acts');
  head.append(acts);
  const el = dom.document.createElement('div');
  el.classList.add('pane', 'pane-term', 'headless');
  el.append(head);

  const mkHidden = (hidden = true, text = '') => {
    const n = dom.document.createElement('span');
    n.hidden = hidden;
    n.textContent = text;
    return n;
  };
  const plainTerm = {
    kind: 'terminal', id: 't-bash', key: 'terminal:t-bash',
    agent: null, info: {},
    el, head,
    nameEl: mkHidden(false, 'bash'),
    dirEl: mkHidden(false, '~/svc-api'),
    st: mkHidden(true), tagEl: mkHidden(true), permEl: mkHidden(true),
    remoteEl: mkHidden(true), usageEl: mkHidden(true), checkEl: mkHidden(true),
    changeBtn: mkHidden(true), membersBtn: mkHidden(true), bcastBtn: mkHidden(true),
    gitOpEl: mkHidden(true),
    label: () => 'bash',
  };
  const tab = { tree: { k: 'terminal', id: 't-bash' }, focus: plainTerm.key };
  const panes = new Map([[plainTerm.key, plainTerm]]);
  const bpanes = new Map();
  let headRefreshes = 0;

  const termEnv = vm.createContext({
    paneHeadState, panes,
    leafKeys: () => [plainTerm.key],
    renderTabs: () => {},
  });
  vm.runInContext(dedupeSrc, termEnv);

  const tabs = [
    { id: 't1', ws: 'w1', group: 'g1', owner: 'terminal:t-bash' },
    { id: 't2', ws: 'w1', group: 'g1', owner: 'terminal:t-bash' },
  ];
  const groups = [{ id: 'g1', ws: 'w1', session: 'w1/terminal/t-bash', terminal: 't-bash', current: 't2' }];

  const browserEnv = vm.createContext({
    M, tabs, groups, bpanes, workspace: 'w1',
    activity: new Map(),
    app: { agents: new Map() },
    allPanes: () => [plainTerm],
    renderSidebar: () => {},
    refreshAgentExtras: () => {},
    refreshPaneHead: (key) => {
      if (key === plainTerm.key) { headRefreshes++; termEnv.dedupeHeads(tab); }
    },
    askBadge: () => { const b = dom.document.createElement('button'); b.classList.add('bw-busy', 'ask'); return b; },
    busyBadge: (_run, label) => {
      const b = dom.document.createElement('button');
      b.classList.add('bw-busy', 'idle');
      b.textContent = label;
      return b;
    },
  });
  vm.runInContext(badgesSrc, browserEnv);

  // Initially collapsed: badge inserted, refreshPaneHead invoked, headless removed.
  browserEnv.badges(false);
  assert.equal(headRefreshes, 1);
  assert.equal(head.querySelector('.bw-busy')?.textContent, '展开浏览器 (2)');
  assert.equal(el.classList.contains('headless'), false, 'solo plain terminal drops headless while expand badge is shown');

  // Repeated unchanged badges() call is a no-op.
  browserEnv.badges(false);
  assert.equal(headRefreshes, 1, 'unchanged badge must not churn refreshPaneHead');

  // Browser pane reopens beside t-bash: badge removed, refreshPaneHead restores headless.
  bpanes.set('b1', {
    ws: 'w1', disposed: false, st: { group: 'g1', terminal: 't-bash' },
    agentRun: () => '', agentTerminal: () => 't-bash',
  });
  browserEnv.badges(false);
  assert.equal(headRefreshes, 2);
  assert.equal(head.querySelector('.bw-busy'), null);
  assert.equal(el.classList.contains('headless'), true, 'solo plain terminal returns to headless once browser reopens');
});

test('dedupeHeads counts all tab leaves so plain terminal split beside browser/file pane keeps its header', async () => {
  const { paneHeadState } = await import('../../js/panehead-model.js');
  const terminals = read('js/terminals.js');
  const dedupeSrc = section(terminals, 'function dedupeHeads(tab)', '\n// 小 ×');
  const dom = createDOM();
  const mkHidden = (hidden = true, text = '') => {
    const n = dom.document.createElement('span');
    n.hidden = hidden;
    n.textContent = text;
    return n;
  };
  const head = dom.document.createElement('div');
  head.classList.add('pane-head');
  const el = dom.document.createElement('div');
  el.classList.add('pane', 'pane-term');
  el.append(head);
  const plainTerm = {
    kind: 'terminal', id: 't-bash', key: 'terminal:t-bash',
    el, head,
    nameEl: mkHidden(false, 'bash'),
    dirEl: mkHidden(false, '~/repo'),
    st: mkHidden(true), tagEl: mkHidden(true), permEl: mkHidden(true),
    remoteEl: mkHidden(true), usageEl: mkHidden(true), checkEl: mkHidden(true),
    changeBtn: mkHidden(true), membersBtn: mkHidden(true), bcastBtn: mkHidden(true),
    gitOpEl: mkHidden(true),
    label: () => 'bash',
  };
  const browserPane = { kind: 'browser', key: 'browser:b1', label: () => 'Browser' };
  const panes = new Map([[plainTerm.key, plainTerm], [browserPane.key, browserPane]]);
  let leaves = ['terminal:t-bash', 'browser:b1'];
  const termEnv = vm.createContext({
    paneHeadState, panes,
    leafKeys: () => leaves,
    renderTabs: () => {},
  });
  vm.runInContext(dedupeSrc, termEnv);

  // Mixed-kind split: 1 terminal + 1 browser -> paneCount = 2 -> header stays visible (headless = false).
  termEnv.dedupeHeads({ tree: {}, focus: plainTerm.key });
  assert.equal(el.classList.contains('headless'), false, 'mixed split must keep terminal header visible');

  // Solo terminal tab: paneCount = 1 -> plain shell collapses redundant header (headless = true).
  leaves = ['terminal:t-bash'];
  termEnv.dedupeHeads({ tree: {}, focus: plainTerm.key });
  assert.equal(el.classList.contains('headless'), true, 'solo plain terminal stays headless');
});

test('r29-8: BrowserPane constructor scopes initial singleMode by st.group to match initial render()', () => {
  const dom = createDOM();
  const util = read('js/util.js');
  const browser = read('js/browser.js');
  const hSrc = section(util, 'export function h(', '// put(').replace(/^export /gm, '');
  const listenSrc = section(util, 'function listen(', '\nconst OPAQUE');
  const ctorSrc = section(browser, 'class BrowserPane {', '\n  retain() {');
  const paneMethodsSrc = section(browser, '  agentRun() {', '\n  update() {');
  const renderSrc = section(browser, '  render() {', '\n  // The Mac owns the page');

  Object.defineProperty(dom.Node.prototype, 'parentElement', { get() { return this.parentNode || null; } });
  dom.Node.prototype.insertBefore = function(node, cursor) {
    if (node === cursor) return node;
    node.remove();
    const at = cursor ? this.childNodes.indexOf(cursor) : this.childNodes.length;
    this.childNodes.splice(at < 0 ? this.childNodes.length : at, 0, node);
    node.parentNode = this;
    return node;
  };
  dom.document.createElementNS = (_ns, tag) => dom.document.createElement(tag);
  dom.document.activeElement = null;

  const mkPane = ({ st, tabs, groups }) => {
    const bpanes = new Map();
    const env = vm.createContext({
      ...dom, M, tabs, groups, bpanes, workspace: 'w1',
      app: { wsId: 'w1', settings: {}, ui: { browser: { p1: st } } },
      activeHostID: () => 'host-a',
      inShell: () => true,
      paneState: () => st,
      tabById: (id) => tabs.find((t) => t.id === id) || null,
      icon: () => dom.document.createElement('span'),
      globe: () => dom.document.createElement('span'),
      favicon: () => dom.document.createElement('span'),
      createPaneCloseButton: () => dom.document.createElement('button'),
      closePane: () => {},
      pageActions: [],
      isMac: true,
      createImeGuard: () => ({ composing: false }),
      bindImeGuard: () => {},
      ensureKeyboardTabWatch: () => {},
      keyboardTabFocus: false,
      keyboardTabFocusTimer: 0,
      clearTimeout, setTimeout,
      BrowserFindBar: class { constructor() { this.state = { open: false }; } resetResult() {} },
      ResizeObserver: class { observe() {} disconnect() {} },
      notePaneFocus: () => {},
      watchMain: () => {},
      showCatalogWarning: () => {},
      openSettings: () => {},
      activity: new Map(),
      sleeping: new Set(), histories: new Map(), zooms: new Map(), loadErrors: new Map(),
      pendingDemos: new Map(), recording: null, picking: null, host: null, pushed: true,
      deferRender: () => false, count: () => {}, scheduleFrames: () => {},
      stamp: (el) => el, patchChildren: (parent, nodes) => parent.replaceChildren(...nodes),
      inert: (nodes) => nodes, sameViewState: () => true,
      tabOfPane: () => null, leafKeysOf: () => [],
    });
    vm.runInContext(hSrc + '\n' + listenSrc, env);
    const Klass = vm.runInContext(`(${ctorSrc}\n${paneMethodsSrc}\n  applyCloseFocus() {}\n  renderAssistance() {}\n  renderAgentBar() {}\n  renderConnection() {}\n  renderDownloads() {}\n  renderProblems() {}\n  renderNetHint() {}\n  label() { return 'Browser'; }\n${renderSrc}\n})`, env);
    return new Klass({ id: 'p1' }, 'ctx-1');
  };

  // 1. Reopened 1-tab agent group: must start in singleMode (head hidden, bw-single) even though owner is agent!
  const agentTabs = [
    { id: 't-ag', ws: 'w1', group: 'g-agent', owner: 'agent:r1', url: 'https://example.test/ag', title: 'Ag' },
    { id: 't-other1', ws: 'w1', group: 'g-other', owner: 'user', url: 'https://example.test/o1', title: 'O1' },
    { id: 't-other2', ws: 'w1', group: 'g-other', owner: 'user', url: 'https://example.test/o2', title: 'O2' },
  ];
  const agentGroups = [
    { id: 'g-agent', ws: 'w1', session: 'w1/run/r1', current: 't-ag' },
    { id: 'g-other', ws: 'w1', current: 't-other1' },
  ];
  const pAgent = mkPane({ st: { group: 'g-agent', tab: 't-ag', run: 'r1' }, tabs: agentTabs, groups: agentGroups });
  assert.equal(pAgent.singleMode, true, '1-tab agent group starts in singleMode');
  assert.equal(pAgent.head.hidden, true);
  assert.equal(pAgent.bar.classList.contains('bw-single'), true);
  assert.equal(pAgent.layoutSeeded, true);

  // 2. 1-tab terminal group alongside other tabs in catalog -> singleMode true.
  const termTabs = [
    { id: 't-tm', ws: 'w1', group: 'g-term', owner: 'terminal:tm1', url: 'https://example.test/tm', title: 'Tm' },
    { id: 't-ag', ws: 'w1', group: 'g-agent', owner: 'agent:r1', url: 'https://example.test/ag', title: 'Ag' },
    { id: 't-u', ws: 'w1', group: 'g-user', owner: 'user', url: 'https://example.test/u', title: 'U' },
  ];
  const pTerm = mkPane({ st: { group: 'g-term', tab: 't-tm' }, tabs: termTabs, groups: [{ id: 'g-term', ws: 'w1', terminal: 'tm1', current: 't-tm' }] });
  assert.equal(pTerm.singleMode, true, '1-tab terminal group ignores tabs in other groups');
  assert.equal(pTerm.head.hidden, true);
  assert.equal(pTerm.bar.classList.contains('bw-single'), true);

  // 3. 2-tab group -> multi-tab layout (singleMode false).
  const twoTabs = [
    { id: 't1', ws: 'w1', group: 'g-two', owner: 'agent:r1', url: 'https://example.test/1', title: '1' },
    { id: 't2', ws: 'w1', group: 'g-two', owner: 'agent:r1', url: 'https://example.test/2', title: '2' },
  ];
  const pTwo = mkPane({ st: { group: 'g-two', tab: 't1' }, tabs: twoTabs, groups: [{ id: 'g-two', ws: 'w1', current: 't1' }] });
  assert.equal(pTwo.singleMode, false, '2-tab group starts in multi-tab layout');
  assert.equal(pTwo.head.hidden, false);
  assert.equal(pTwo.bar.classList.contains('bw-single'), false);

  // 4. Unbound null-group start page: empty catalog -> singleMode true; catalog with agent tab -> singleMode false.
  const pEmpty = mkPane({ st: { group: null, tab: null }, tabs: [], groups: [] });
  assert.equal(pEmpty.singleMode, true, 'unbound null-group empty start page starts in singleMode');
  assert.equal(pEmpty.head.hidden, true);

  const pUnboundWithAgent = mkPane({
    st: { group: null, tab: null },
    tabs: [{ id: 't-ag', ws: 'w1', group: 'g-agent', owner: 'agent:r1', url: 'https://example.test/ag', title: 'Ag' }],
    groups: [{ id: 'g-agent', ws: 'w1', current: 't-ag' }],
  });
  assert.equal(pUnboundWithAgent.singleMode, false, 'unbound null-group with agent tabs uses multi-tab head');
  assert.equal(pUnboundWithAgent.head.hidden, false);
});
