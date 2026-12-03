import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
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

  // Cross-origin image via Plugins.fetch as data-url
  const img = await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/bg.png', responseType: 'data-url' });
  assert.equal(img, 'data:image/png;base64,AA==');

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
  const initTail = section(browser, "  for (const ev of ['context', 'code-visibility', 'terminals-changed'])", '\n  bus.on(\'settings\'');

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
