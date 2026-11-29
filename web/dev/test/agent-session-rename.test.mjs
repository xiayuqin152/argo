// The Agent session tab edits the same title as the main Agent tab. Isolate the
// pane class from the page module so the title/API contract runs under node
// without a browser; DOM entry, IME and redraw coverage is e2e-orca-sidebar.mjs.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import { workspaceKey } from '../../js/host-client.js';

const source = fs.readFileSync(new URL('../../js/agents.js', import.meta.url), 'utf8');
const renameStart = source.indexOf('const agentRenames =');
const start = source.indexOf('class AgentSessionPane {');
const end = source.indexOf("\nregisterPaneType('agent-session'", start);
assert.ok(renameStart >= 0 && renameStart < start, 'shared Agent rename source is isolated');
assert.ok(start >= 0 && end > start, 'AgentSessionPane source is isolated');

function paneWith(card, { reply, host = 'host-a', ws = 'ws-1', request } = {}) {
  const calls = [], events = [], cache = new Map();
  const cacheKey = (hostID, wsID) => `${hostID}\0${wsID}`;
  let focusedHost = host;
  const app = {
    wsId: ws,
    agents: new Map(card ? [['run-1', card]] : []),
    agentsByWs: { bound: (hostID) => ({ get: (wsID) => cache.get(cacheKey(hostID, wsID)) }) },
  };
  cache.set(cacheKey(host, ws), card ? [card] : []);
  const context = {
    app, workspaceKey, document: { hidden: false },
    activeHostID: () => focusedHost,
    hostFocused: (hostID) => hostID === focusedHost,
    apiFor: (hostID) => ({
      renameAgent: async (run, title) => {
        const call = { hostID, run, title };
        calls.push(call);
        if (request) return request(call);
        return reply === undefined ? { title } : reply;
      },
    }),
    bus: { emit: (name, payload) => events.push([name, payload]) },
    sessionName: () => app.agents.get('run-1')?.title || 'Agent',
    isLeader: () => true,
    uiStatus: () => null,
    stClass: () => '',
    stIcon: () => [],
    cliLogo: () => ({}),
    icon: () => ({}),
  };
  vm.runInNewContext(`${source.slice(renameStart, start)}\n${source.slice(start, end)}\nglobalThis.AgentSessionPane = AgentSessionPane;`, context);
  const pane = Object.create(context.AgentSessionPane.prototype);
  pane.run = 'run-1';
  pane.agent = card;
  pane.detail = null;
  pane.nameEl = {};
  pane.viewEl = {};
  pane.logoEl = { replaceChildren: () => {} };
  pane.stEl = { replaceChildren: () => {} };
  pane.el = { isConnected: true, offsetParent: {}, setAttribute: (name, value) => { pane.el[name] = value; } };
  Object.defineProperty(pane, 'headerTitle', { get: () => pane.nameEl.textContent });
  const updateHeader = pane.updateHeader;
  updateHeader.call(pane);
  pane.headers = 0;
  pane.updateHeader = () => { pane.headers++; updateHeader.call(pane); };
  const setShared = (next, { hostID = host, wsID = ws, refreshPane = true } = {}) => {
    cache.set(cacheKey(hostID, wsID), next ? [next] : []);
    if (refreshPane && focusedHost === hostID && app.wsId === wsID) {
      app.agents = new Map(next ? [['run-1', next]] : []);
      pane.agent = next;
      pane.updateHeader();
    }
  };
  return {
    pane, calls, events, app, setShared,
    focusHost: (hostID) => { focusedHost = hostID; },
    eventNames: () => events.map(([name]) => name),
  };
}

const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const inputStart = terminalSource.indexOf('function tabRenameInput(ren, p) {');
const inputEnd = terminalSource.indexOf('\nfunction cancelRename', inputStart);
assert.ok(inputStart >= 0 && inputEnd > inputStart, 'tabRenameInput source is isolated');

class FakeInput {
  constructor() {
    this.listeners = new Map();
    this.dataset = {};
    this.attributes = new Map();
    this.focused = false;
    this.tab = { classList: { remove: () => {} } };
  }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, []);
    this.listeners.get(type).push(fn);
  }
  removeEventListener(type, fn) {
    const list = this.listeners.get(type) || [];
    this.listeners.set(type, list.filter((fn2) => fn2 !== fn));
  }
  dispatch(type, init = {}) {
    const event = {
      type, target: this, currentTarget: this, key: '', keyCode: 0, isComposing: false,
      defaultPrevented: false, propagationStopped: false,
      preventDefault() { this.defaultPrevented = true; },
      stopPropagation() { this.propagationStopped = true; },
      ...init,
    };
    for (const fn of [...(this.listeners.get(type) || [])]) fn(event);
    return event;
  }
  focus() { this.focused = true; }
  blur() { this.focused = false; this.dispatch('blur'); this.dispatch('focusout'); }
  closest(selector) { return selector === '.tab' ? this.tab : null; }
  removeAttribute(name) { this.attributes.delete(name); }
}

function renameInputFixture() {
  const commits = [], timers = [];
  const p = { id: 'run-1@team', kind: 'agent-session', agent: { run: 'run-1' } };
  const ren = { value: 'argo', original: 'argo', composing: false, saving: false, error: null, ime: createImeGuard() };
  const context = {
    renaming: ren,
    createImeGuard, bindImeGuard,
    setTimeout: (fn) => timers.push(fn),
    commitRename: (_p, { refocus }) => { commits.push(refocus); },
    cancelRename: () => {},
    useRenameLatest: () => false,
    h: (_selector, attrs) => {
      const input = new FakeInput();
      input.value = attrs.value;
      input.dataset = { ...attrs.dataset };
      for (const [name, fn] of Object.entries(attrs)) if (name.startsWith('on')) input.addEventListener(name.slice(2), fn);
      return input;
    },
  };
  const input = vm.runInNewContext(`${terminalSource.slice(inputStart, inputEnd)}\ntabRenameInput(renaming, p);`, { ...context, p });
  return {
    input, ren, commits,
    runTimers: () => { for (const fn of timers.splice(0)) fn(); },
  };
}

test('composition blur waits for compositionend and the final input before saving', () => {
  const { input, ren, commits, runTimers } = renameInputFixture();
  input.focus();
  input.dispatch('compositionstart');
  input.value = '中文候';
  input.dispatch('input', { isComposing: true });
  input.blur();
  assert.equal(commits.length, 0, 'the candidate is not saved at the blur boundary');
  assert.equal(ren.saveAfterComposition, true);
  assert.equal(ren.composing, true, 'guard reset on focusout does not erase the edit lifecycle');
  input.value = '中文团队';
  input.dispatch('compositionend', { data: '中文团队' });
  input.dispatch('input', { isComposing: false, data: '中文团队' });
  assert.equal(commits.length, 0);
  runTimers();
  assert.deepEqual(commits, [false]);
  assert.equal(ren.value, '中文团队');
  assert.equal(ren.saveAfterComposition, false);
});

test('a new composition holds the deferred blur save until that composition also ends', () => {
  const { input, commits, runTimers } = renameInputFixture();
  input.dispatch('compositionstart');
  input.blur();
  input.dispatch('compositionend', { data: '第一段' });
  input.dispatch('compositionstart');
  runTimers();
  assert.equal(commits.length, 0, 'the old blur timer cannot save through a new candidate');
  input.dispatch('compositionend', { data: '第二段' });
  input.dispatch('input', { isComposing: false });
  runTimers();
  assert.deepEqual(commits, [false]);
});

test('left click keeps composition focus and the WebKit carry, then Enter confirms normally', () => {
  const { input, commits, runTimers } = renameInputFixture();
  input.focus();
  input.dispatch('compositionstart');
  input.dispatch('keydown', { key: 'Enter', keyCode: 229, isComposing: true });
  const pointer = input.dispatch('pointerdown', { button: 0 });
  input.dispatch('click', { button: 0 });
  assert.equal(pointer.propagationStopped, true);
  assert.equal(pointer.defaultPrevented, false, 'native left-click focus is retained');
  assert.equal(input.focused, true);
  assert.equal(commits.length, 0);
  input.dispatch('compositionend', { data: '中文团队' });
  const redispatch = input.dispatch('keydown', { key: 'Enter', keyCode: 13 });
  assert.equal(redispatch.defaultPrevented, true);
  assert.equal(commits.length, 0);
  runTimers();
  input.dispatch('keydown', { key: 'Enter', keyCode: 13 });
  assert.deepEqual(commits, [true]);
});

test('right-click focus loss defers a composing blur save until the candidate settles', () => {
  const { input, ren, commits, runTimers } = renameInputFixture();
  input.focus();
  input.dispatch('compositionstart');
  input.value = '右键候选';
  input.dispatch('input', { isComposing: true });
  const pointer = input.dispatch('pointerdown', { button: 2 });
  assert.equal(pointer.propagationStopped, true);
  assert.equal(pointer.defaultPrevented, false, 'the tab context menu remains available');
  input.blur(); // the menu takes focus before WebKit finishes the candidate
  assert.equal(commits.length, 0);
  assert.equal(ren.saveAfterComposition, true);
  input.dispatch('compositionend', { data: '右键候选' });
  input.dispatch('input', { isComposing: false });
  runTimers();
  assert.deepEqual(commits, [false]);
});

test('an ordinary left-click outside still saves on blur without composition', () => {
  const { input, ren, commits } = renameInputFixture();
  input.focus();
  input.value = '普通编辑';
  input.dispatch('input');
  input.blur();
  assert.equal(ren.composing, false);
  assert.deepEqual(commits, [false]);
});

test('team tab rename starts with the manual Agent title, not its view prefix or name tag', () => {
  const card = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  const { pane } = paneWith(card);
  assert.equal(pane.renameTitle(), 'argo');
});

test('team tab rename writes the Agent API and updates the shared card and header', async () => {
  const card = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  const { pane, calls, eventNames } = paneWith(card);
  await pane.rename('中文团队');
  assert.deepEqual(calls, [{ hostID: 'host-a', run: 'run-1', title: '中文团队' }]);
  assert.equal(card.title, '中文团队', 'the main Agent tab reads this same card');
  assert.equal(pane.agent, card);
  assert.equal(pane.headerTitle, '中文团队');
  assert.equal(pane.headers, 1);
  assert.deepEqual(eventNames(), ['agents-changed']);
});

test('a delayed rename merges into the current shared card after refreshWs replaces it', async () => {
  const old = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  let release;
  const { pane, setShared } = paneWith(old, { request: () => new Promise((resolve) => { release = resolve; }) });
  const pending = pane.rename('中文团队');
  const current = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1', state: 'working' };
  setShared(current); // the production feed replaces both the cache and app.agents
  release({ title: '中文团队' });
  await pending;
  assert.equal(current.title, '中文团队');
  assert.equal(old.title, 'argo', 'the detached pre-refresh card is not mutated');
  assert.equal(pane.agent, current);
  assert.equal(pane.renameTitle(), '中文团队');
  assert.equal(pane.headerTitle, '中文团队');
});

test('a delayed background-host reply updates only its own host cache', async () => {
  const old = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  const other = { run: 'run-1', title: '其他宿主', hostID: 'host-b', ws: 'ws-2' };
  let release;
  const { pane, app, setShared, focusHost, events } = paneWith(old, { request: () => new Promise((resolve) => { release = resolve; }) });
  const pending = pane.rename('原宿主中文名');
  const current = { ...old };
  setShared(current, { refreshPane: false });
  focusHost('host-b');
  app.wsId = 'ws-2';
  app.agents = new Map([['run-1', other]]);
  release({ title: '原宿主中文名' });
  await pending;
  assert.equal(current.title, '原宿主中文名');
  assert.equal(other.title, '其他宿主');
  assert.equal(pane.agent, old, 'the hidden old-host pane is not rebound to foreground state');
  assert.equal(pane.headerTitle, 'argo');
  assert.equal(events.length, 1);
  assert.equal(events[0][0], 'agents-host');
  assert.equal(events[0][1].hostID, 'host-a');
  assert.equal(events[0][1].wsID, 'ws-1');
});

test('a reply for a closed member does not resurrect its card or repaint a disposed pane', async () => {
  const old = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  let release;
  const { pane, app, setShared, eventNames } = paneWith(old, { request: () => new Promise((resolve) => { release = resolve; }) });
  const pending = pane.rename('关闭后的名字');
  setShared(null);
  pane.disposed = true;
  const headers = pane.headers;
  release({ title: '关闭后的名字' });
  await pending;
  assert.equal(app.agents.size, 0);
  assert.equal(old.title, 'argo');
  assert.equal(pane.headers, headers);
  assert.deepEqual(eventNames(), []);
});

test('a late reply never overwrites a newer manual title from another surface', async () => {
  const old = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  let release;
  const { pane, setShared, eventNames } = paneWith(old, { request: () => new Promise((resolve) => { release = resolve; }) });
  const pending = pane.rename('旧请求名');
  const current = { ...old, title: '更新的手动名' };
  setShared(current);
  release({ title: '旧请求名' });
  await pending;
  assert.equal(current.title, '更新的手动名');
  assert.equal(pane.agent, current);
  assert.equal(pane.renameTitle(), '更新的手动名');
  assert.equal(pane.headerTitle, '更新的手动名');
  assert.deepEqual(eventNames(), []);
});

test('two tab renames cannot merge their replies out of order', async () => {
  const card = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  const releases = new Map();
  const { pane, eventNames } = paneWith(card, { request: ({ title }) => new Promise((resolve) => { releases.set(title, resolve); }) });
  const first = pane.rename('第一个请求');
  const second = pane.rename('第二个请求');
  releases.get('第二个请求')({ title: '第二个请求' });
  await second;
  releases.get('第一个请求')({ title: '第一个请求' });
  await first;
  assert.equal(card.title, '第二个请求');
  assert.equal(pane.renameTitle(), '第二个请求');
  assert.equal(pane.headerTitle, '第二个请求');
  assert.deepEqual(eventNames(), ['agents-changed']);
});

test('clearing the title uses the server-resolved automatic name and the owning host', async () => {
  const card = { run: 'run-1', title: 'argo', ws: 'ws-1' };
  const { pane, calls } = paneWith(card, { reply: { title: '修复 | 登录失败' }, host: 'host-active' });
  await pane.rename('');
  assert.deepEqual(calls, [{ hostID: 'host-active', run: 'run-1', title: '' }]);
  assert.equal(card.title, '修复 | 登录失败');
});

test('a vanished Agent fails before issuing a rename', async () => {
  const { pane, calls, eventNames } = paneWith(null);
  await assert.rejects(() => pane.rename('中文团队'), /这个 Agent 已经不在了/);
  assert.equal(calls.length, 0);
  assert.equal(eventNames().length, 0);
});

// Integration: the candidate's team tab shows 「团队 · 名称」 (lead-badge-model
// labelParts) while rename edits only the stored title, from every entry.
test('team tab keeps the 「团队 · 」 prefix while rename starts from and writes the bare title', async () => {
  const card = { run: 'run-1', title: 'argo', hostID: 'host-a', ws: 'ws-1' };
  const { pane } = paneWith(card);
  assert.equal(pane.label(), '团队 · argo');
  assert.equal(pane.renameTitle(), 'argo');
  const renameStart = terminalSource.indexOf('const renameTitle = (p) =>');
  const beginEnd = terminalSource.indexOf('\nfunction tabRenameInput(ren, p) {', renameStart);
  assert.ok(renameStart >= 0 && beginEnd > renameStart, 'beginRename source is isolated');
  const sandbox = { renaming: null, renderTabs: () => {}, createImeGuard, tabsEl: null,
    canRename: (p) => typeof p.rename === 'function', CSS: { escape: String } };
  vm.runInNewContext(`${terminalSource.slice(renameStart, beginEnd)}\nglobalThis.begin = beginRename;`, sandbox);
  pane.id = 'run-1@team';
  pane.key = 'agent-session:run-1@team';
  assert.equal(sandbox.begin(pane), true);
  assert.equal(sandbox.renaming.value, 'argo', 'the input starts with the bare manual title');
  assert.equal(sandbox.renaming.original, 'argo');
  await pane.rename('中文团队');
  assert.equal(pane.label(), '团队 · 中文团队');
  assert.equal(pane.el['aria-label'], '团队 · 中文团队');
  assert.equal(pane.renameTitle(), '中文团队');
  assert.doesNotMatch(pane.renameTitle(), /团队 · |· 团队/);
});
