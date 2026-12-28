import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as contexts from '../../js/contexts.js';
import * as paletteModel from '../../js/palette-model.js';
import { storageSlot } from '../../js/host-storage.js';

const HOST_A = '00000000-0000-0000-0000-00000000000a';
const HOST_B = '00000000-0000-0000-0000-00000000000b';
const noop = () => {};

function createPaletteFixture({ withFragment = true, withHostDirectory = true, workspaces = [], projects = [], recent = [], recentRows = null } = {}) {
  const listeners = new Map();
  const hosts = new Map([[HOST_A, { id: HOST_A, state: 'online' }]]);
  let hostDirectoryCalls = 0;
  let ulQueryAllCalls = 0;
  let ulAppends = 0;
  let fragmentAppends = 0;

  class Element {
    constructor(tag, props = {}, kids = []) {
      this.tag = tag; this.attrs = {}; this.dataset = {}; this.value = ''; this.children = []; this.listeners = new Map();
      for (const [key, value] of Object.entries(props)) {
        if (value === undefined) continue;
        if (key.startsWith('aria-') || key === 'role' || key === 'id') this.setAttribute(key, value);
        else this[key] = value;
      }
      if (kids.length) this.append(...kids);
    }
    append(...kids) {
      if (this.tag === 'ul') ulAppends++;
      for (const child of kids.flat(Infinity)) {
        if (child == null || child === false) continue;
        if (child.isFragment) {
          fragmentAppends++;
          for (const item of child.children) {
            if (item instanceof Element) item.parentElement = this;
            this.children.push(item);
          }
          continue;
        }
        if (child instanceof Element) child.parentElement = this;
        this.children.push(child);
      }
    }
    replaceChildren(...kids) { this.children = []; this.append(...kids); }
    get textContent() { return this.children.map((c) => c.textContent ?? String(c)).join(''); }
    set textContent(value) { this.children = value === '' ? [] : [value]; }
    setAttribute(name, value) { this.attrs[name] = String(value); }
    getAttribute(name) { return this.attrs[name] ?? null; }
    removeAttribute(name) { delete this.attrs[name]; }
    querySelectorAll(selector) {
      if (this.tag === 'ul') ulQueryAllCalls++;
      return this.children.filter((c) => c instanceof Element).flatMap((c) => [
        ...(selector === 'li[role=option]' && c.tag === 'li' && c.attrs.role === 'option' ? [c] : []),
        ...c.querySelectorAll(selector),
      ]);
    }
    addEventListener(type, fn) { this.listeners.set(type, fn); }
    remove() { if (this.parentElement) this.parentElement.children = this.parentElement.children.filter((c) => c !== this); }
    focus() { document.activeElement = this; }
    scrollIntoView() {}
  }

  const h = (tag, props, ...kids) => props && typeof props === 'object' && !(props instanceof Element) && !Array.isArray(props)
    ? new Element(tag, props, kids) : new Element(tag, {}, [props, ...kids]);

  const overlays = h('div');
  const document = {
    activeElement: null,
    getElementById: (id) => (id === 'overlays' ? overlays : null),
    addEventListener: (name, fn) => {
      if (!listeners.has(name)) listeners.set(name, new Set());
      listeners.get(name).add(fn);
    },
    removeEventListener: (name, fn) => listeners.get(name)?.delete(fn),
  };
  if (withFragment) {
    document.createDocumentFragment = () => ({
      isFragment: true,
      children: [],
      append(...kids) { this.children.push(...kids.flat(Infinity).filter((c) => c != null && c !== false)); },
    });
  }

  const app = { wsId: workspaces[0]?.id || '', ui: { ctx: '' }, workspaces, projects };
  const store = { get: (_k, fallback) => fallback, set: noop };
  const bus = { on: () => noop };
  const hostClient = withHostDirectory
    ? { hostDirectory: () => { hostDirectoryCalls++; return hosts; } }
    : {};

  const sandbox = {
    ...contexts, ...paletteModel, app, document, h, store, bus, hostClient, console,
    activeHostID: () => HOST_A,
    activeSlot: (prefix) => storageSlot(prefix, HOST_A),
    icon: () => '', highlight: (text) => text,
    currentTree: (ws) => contexts.buildTree(ws, { focus: new Set(ws.focus || []) }),
    floatingTerminalState: () => null, recentTerminals: () => recent, recentTerminalRows: () => recentRows || [],
    agentTerminals: () => [], currentTerminalId: () => '',
    matchEntry: () => false, deferRender: () => false,
    createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: noop,
    captureFocusTarget: noop, restoreFocus: noop,
    registerDialog: () => ({ isTop: () => true, remove: noop }),
    allCommands: () => [], runCommand: noop, displayKeyOf: () => '',
    KEYWORDS: {}, whyText: () => '', settingCommands: () => [], newDot: () => null,
    statusEl: () => null, shortcutList: () => [],
  };
  const source = fs.readFileSync(new URL('../../js/palette.js', import.meta.url), 'utf8')
    .replace(/^import .*$/gm, '').replace(/^export /gm, '');
  const api = vm.runInNewContext(`(function(){${source}\nreturn {openPalette,closePalette,addContextProvider};})()`, sandbox);
  const key = (k) => {
    for (const fn of listeners.get('keydown') || []) {
      fn({ key: k, target: document.activeElement, preventDefault: noop, stopPropagation: noop });
    }
  };
  const getOptions = () => {
    const ul = overlays.children[0]?.children[0]?.children[1];
    return ul ? ul.children.filter((c) => c.tag === 'li' && c.attrs.role === 'option') : [];
  };
  return {
    api, key, getOptions,
    stats: () => ({ hostDirectoryCalls, ulQueryAllCalls, ulAppends, fragmentAppends }),
  };
}

test('sync contextProviders batch into one paint and mark() updates aria-selected in O(1)', async () => {
  const ws = {
    id: 'ws-1', name: 'Main', projectId: 'p1', focus: ['/repo/a'],
    roots: [{ path: '/repo/a', name: 'repo-a', repo: 'repo-a', kind: 'main', git: { branch: 'main' } }],
    tasks: [],
  };
  const f = createPaletteFixture({ workspaces: [ws], projects: [{ id: 'p1', name: 'Proj' }] });
  let resolveAsync;
  f.api.addContextProvider(() => [
    { id: 'sync-1', aria: 'Sync One', render: () => 'Sync One', run: noop },
    { id: 'sync-2', aria: 'Sync Two', render: () => 'Sync Two', run: noop },
  ]);
  f.api.addContextProvider(() => [
    { id: 'sync-3', aria: 'Sync Three', render: () => 'Sync Three', run: noop },
  ]);
  f.api.addContextProvider(() => new Promise((r) => { resolveAsync = r; }));

  f.api.openPalette('contexts', '');
  const afterOpen = f.stats();
  assert.equal(afterOpen.ulAppends, 1, 'base rows and all sync providers commit in a single ul.append');
  assert.equal(afterOpen.fragmentAppends, 1, 'DocumentFragment batches DOM insertions');
  assert.equal(afterOpen.ulQueryAllCalls, 0, 'mark() must not querySelectorAll on ul');

  const opts = f.getOptions();
  assert.equal(opts.length, 4);
  assert.equal(opts[0].getAttribute('aria-selected'), 'true');
  assert.equal(opts[1].getAttribute('aria-selected'), 'false');

  f.key('ArrowDown');
  assert.equal(opts[0].getAttribute('aria-selected'), 'false');
  assert.equal(opts[1].getAttribute('aria-selected'), 'true');
  assert.equal(f.stats().ulQueryAllCalls, 0, 'ArrowDown mark() stays O(1) without querySelectorAll');

  resolveAsync([{ id: 'async-1', aria: 'Async One', render: () => 'Async One', run: noop }]);
  await Promise.resolve();
  await Promise.resolve();
  assert.equal(f.getOptions().length, 5);
  assert.equal(f.stats().ulAppends, 2);
  f.api.closePalette();
});

test('lazy hostDirectory lookup works when workspaces is empty and workspaceLabel avoids foreign-host collisions', () => {
  // Empty workspaces: hostDirectory is absent and must never be called.
  const empty = createPaletteFixture({ withFragment: false, withHostDirectory: false, workspaces: [], projects: [] });
  empty.api.openPalette('contexts', '');
  assert.equal(empty.stats().hostDirectoryCalls, 0);
  empty.api.closePalette();

  // Duplicate workspace names + duplicate project names + foreign-host workspace with same id.
  const localWs = { id: 'dup', name: 'Shared', projectId: 'p1', hostID: HOST_A, focus: [], roots: [], tasks: [] };
  const localWs2 = { id: 'dup2', name: 'Shared', projectId: 'p2', hostID: HOST_A, focus: [], roots: [], tasks: [] };
  const foreignWs = { id: 'dup', name: 'Shared', projectId: 'p-remote', hostID: HOST_B, focus: [], roots: [], tasks: [] };
  const f = createPaletteFixture({
    withFragment: false,
    workspaces: [localWs, localWs2, foreignWs],
    projects: [{ id: 'p1', name: 'SameProj', hostID: HOST_A }, { id: 'p2', name: 'SameProj', hostID: HOST_A }],
  });
  let labels;
  f.api.addContextProvider(({ workspaceLabel }) => {
    labels = [workspaceLabel(localWs), workspaceLabel(localWs2), workspaceLabel(foreignWs), workspaceLabel(localWs)];
    return [];
  });
  f.api.openPalette('contexts', '');
  assert.deepEqual(labels, [
    'Shared · SameProj (p1)',
    'Shared · SameProj (p2)',
    'Shared · p-remote',
    'Shared · SameProj (p1)',
  ]);
  f.api.closePalette();
});

test('WPBV-07: agent/terminal event bursts coalesce to 1 recent-slice update, avoid extra provider/recentTerminalRows calls, and validate on choose()', async () => {
  const listeners = new Map();
  const busHandlers = new Map();
  const hosts = new Map([[HOST_A, { id: HOST_A, state: 'online' }]]);
  let scrollCalls = 0;
  let ulAppends = 0;
  let recentRowsCalls = 0;
  let providerCalls = 0;
  let picked = [];
  let liveTermAlive = true;

  class Element {
    constructor(tag, props = {}, kids = []) {
      this.tag = tag; this.attrs = {}; this.dataset = {}; this.value = ''; this.children = []; this.listeners = new Map();
      for (const [key, value] of Object.entries(props)) {
        if (value === undefined) continue;
        if (key.startsWith('aria-') || key === 'role' || key === 'id') this.setAttribute(key, value);
        else this[key] = value;
      }
      if (kids.length) this.append(...kids);
    }
    append(...kids) {
      if (this.tag === 'ul') ulAppends++;
      for (const child of kids.flat(Infinity)) {
        if (child == null || child === false) continue;
        if (child.isFragment) {
          for (const item of child.children) { if (item instanceof Element) item.parentElement = this; this.children.push(item); }
          continue;
        }
        if (child instanceof Element) child.parentElement = this;
        this.children.push(child);
      }
    }
    get textContent() { return this.children.map((c) => c.textContent ?? String(c)).join(''); }
    set textContent(value) { this.children = value === '' ? [] : [value]; }
    setAttribute(name, value) { this.attrs[name] = String(value); }
    getAttribute(name) { return this.attrs[name] ?? null; }
    removeAttribute(name) { delete this.attrs[name]; }
    addEventListener(type, fn) { this.listeners.set(type, fn); }
    remove() { if (this.parentElement) this.parentElement.children = this.parentElement.children.filter((c) => c !== this); }
    focus() { document.activeElement = this; }
    scrollIntoView() { scrollCalls++; }
  }
  const h = (tag, props, ...kids) => props && typeof props === 'object' && !(props instanceof Element) && !Array.isArray(props)
    ? new Element(tag, props, kids) : new Element(tag, {}, [props, ...kids]);
  const overlays = h('div');
  const document = {
    activeElement: null,
    getElementById: (id) => (id === 'overlays' ? overlays : null),
    createDocumentFragment: () => ({ isFragment: true, children: [], append(...k) { this.children.push(...k.flat(Infinity).filter((c) => c != null && c !== false)); } }),
    addEventListener: (name, fn) => { if (!listeners.has(name)) listeners.set(name, new Set()); listeners.get(name).add(fn); },
    removeEventListener: (name, fn) => listeners.get(name)?.delete(fn),
  };
  const ws = {
    id: 'ws-1', name: 'Main', projectId: 'p1', hostID: HOST_A, focus: ['/repo/a'],
    roots: [{ path: '/repo/a', name: 'repo-a', repo: 'repo-a', kind: 'main', git: { branch: 'main' } }],
    tasks: [],
  };
  const app = { wsId: 'ws-1', ui: { ctx: '' }, workspaces: [ws], projects: [{ id: 'p1', name: 'Proj', hostID: HOST_A }], agentsByWs: new Map() };
  const bus = {
    on: (ev, fn) => {
      if (!busHandlers.has(ev)) busHandlers.set(ev, new Set());
      busHandlers.get(ev).add(fn);
      return () => busHandlers.get(ev)?.delete(fn);
    },
    emit: (ev) => { for (const fn of busHandlers.get(ev) || []) fn(); },
  };
  let termTitle = 'Build #1';
  const makeRecent = () => [
    { terminal: 't1', ws: 'ws-1', hostID: HOST_A, context: 'root:/repo/a', title: termTitle, kind: 'terminal', group: 'Main', stateText: '' },
    { terminal: 't2', ws: 'ws-1', hostID: HOST_A, context: 'root:/repo/a', title: 'Agent #2', kind: 'agent', group: 'Main', stateText: '' },
    { terminal: 't3', ws: 'ws-1', hostID: HOST_A, context: 'root:/repo/a', title: 'Shell #3', kind: 'terminal', group: 'Main', stateText: '' },
  ];
  const rafQueue = [];
  const sandbox = {
    ...contexts, ...paletteModel, app, document, h, bus, console,
    store: { get: (_k, fb) => fb, set: noop },
    hostClient: { hostDirectory: () => hosts },
    activeHostID: () => HOST_A,
    activeSlot: (prefix) => storageSlot(prefix, HOST_A),
    icon: () => '', highlight: (text) => text,
    currentTree: (w) => contexts.buildTree(w, { focus: new Set(w.focus || []) }),
    floatingTerminalState: () => null,
    recentTerminals: () => [{ hostID: HOST_A, id: 't1', ws: 'ws-1' }, { hostID: HOST_A, id: 't2', ws: 'ws-1' }, { hostID: HOST_A, id: 't3', ws: 'ws-1' }],
    recentTerminalRows: ({ recent }) => {
      recentRowsCalls++;
      if (!liveTermAlive) return [];
      const all = makeRecent();
      return recent.length === 1 ? all.filter((r) => r.terminal === recent[0].id) : all;
    },
    agentTerminals: () => (liveTermAlive ? [{ id: 't1' }, { id: 't2' }, { id: 't3' }] : []),
    currentTerminalId: () => '',
    matchEntry: () => false, deferRender: () => false,
    createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: noop,
    captureFocusTarget: noop, restoreFocus: noop,
    registerDialog: () => ({ isTop: () => true, remove: noop }),
    allCommands: () => [], runCommand: noop, displayKeyOf: () => '',
    KEYWORDS: {}, whyText: () => '', settingCommands: () => [], newDot: () => null,
    statusEl: () => null, shortcutList: () => [],
    requestAnimationFrame: (fn) => { rafQueue.push(fn); return rafQueue.length; },
    cancelAnimationFrame: (id) => { rafQueue[id - 1] = null; },
  };
  const source = fs.readFileSync(new URL('../../js/palette.js', import.meta.url), 'utf8')
    .replace(/^import .*$/gm, '').replace(/^export /gm, '');
  const api = vm.runInNewContext(`(function(){${source}\nreturn {openPalette,closePalette,addContextProvider,setPicker};})()`, sandbox);
  api.setPicker((wsId, ctx, opts) => picked.push({ wsId, ctx, opts }));
  api.addContextProvider(async () => {
    providerCalls++;
    return [{ id: 'extra-1', aria: 'Extra', render: () => 'Extra', run: noop }];
  });

  api.openPalette('contexts', '');
  await Promise.resolve();
  await Promise.resolve();
  // (b) recentTerminalRows is called ONCE (not 1 + 3 = 4 times) on openPalette('contexts', '').
  assert.equal(recentRowsCalls, 1, 'initial open calls recentTerminalRows once, not per recent row');
  assert.equal(providerCalls, 1);
  assert.equal(scrollCalls, 0, 'initial paint does not force scrollIntoView layout');

  // (a) A burst of 10 agent/terminal events triggers 1 coalesced recent-section update and 0 extra contextProvider calls.
  const appendsBefore = ulAppends;
  termTitle = 'Build #2';
  for (let i = 0; i < 10; i++) {
    bus.emit(i % 2 === 0 ? 'agents' : 'terminal-title');
  }
  assert.equal(rafQueue.filter(Boolean).length, 1, '10 events schedule 1 coalesced rAF');
  assert.equal(ulAppends, appendsBefore, 'no synchronous repaint during event burst');
  for (const fn of rafQueue.splice(0)) if (fn) fn();
  assert.equal(ulAppends, appendsBefore + 1, 'burst flushes in 1 repaint');
  assert.equal(providerCalls, 1, 'recent-section refresh does not re-run contextProviders');
  assert.equal(recentRowsCalls, 2, 'coalesced refresh calls recentTerminalRows once');
  assert.equal(scrollCalls, 0, 'background refresh does not trigger scrollIntoView');

  // Keyboard ArrowDown DOES call scrollIntoView.
  const key = (k) => { for (const fn of listeners.get('keydown') || []) fn({ key: k, target: document.activeElement, preventDefault: noop, stopPropagation: noop }); };
  key('ArrowDown');
  assert.equal(scrollCalls, 1, 'keyboard navigation scrolls selection into view');

  // (c) choose() still runs full workspaceWhy() live freshness validation when terminal dies.
  liveTermAlive = false;
  key('Enter'); // selected item is recent:t1
  assert.equal(picked.length, 0, 'dead terminal is blocked on choose() by live workspaceWhy() check');
  assert.ok(overlays.children[0]?.children[0]?.children[2].textContent.includes('终端已关闭'));

  api.closePalette();
});

test('emptyContextState invalidates on workspace-lists, workspace-updated, hosts, and link events while query is empty', () => {
  const listeners = new Map();
  const busHandlers = new Map();
  const hosts = new Map([[HOST_A, { id: HOST_A, state: 'online' }]]);

  class Element {
    constructor(tag, props = {}, kids = []) {
      this.tag = tag; this.attrs = {}; this.dataset = {}; this.value = ''; this.children = []; this.listeners = new Map();
      for (const [key, value] of Object.entries(props)) {
        if (value === undefined) continue;
        if (key.startsWith('aria-') || key === 'role' || key === 'id') this.setAttribute(key, value);
        else this[key] = value;
      }
      if (kids.length) this.append(...kids);
    }
    append(...kids) {
      for (const child of kids.flat(Infinity)) {
        if (child == null || child === false) continue;
        if (child.isFragment) {
          for (const item of child.children) { if (item instanceof Element) item.parentElement = this; this.children.push(item); }
          continue;
        }
        if (child instanceof Element) child.parentElement = this;
        this.children.push(child);
      }
    }
    get textContent() { return this.children.map((c) => c.textContent ?? String(c)).join(''); }
    set textContent(value) { this.children = value === '' ? [] : [value]; }
    setAttribute(name, value) { this.attrs[name] = String(value); }
    getAttribute(name) { return this.attrs[name] ?? null; }
    removeAttribute(name) { delete this.attrs[name]; }
    addEventListener(type, fn) { this.listeners.set(type, fn); }
    remove() { if (this.parentElement) this.parentElement.children = this.parentElement.children.filter((c) => c !== this); }
    focus() { document.activeElement = this; }
    scrollIntoView() {}
  }
  const h = (tag, props, ...kids) => props && typeof props === 'object' && !(props instanceof Element) && !Array.isArray(props)
    ? new Element(tag, props, kids) : new Element(tag, {}, [props, ...kids]);
  const overlays = h('div');
  const document = {
    activeElement: null,
    getElementById: (id) => (id === 'overlays' ? overlays : null),
    createDocumentFragment: () => ({ isFragment: true, children: [], append(...k) { this.children.push(...k.flat(Infinity).filter((c) => c != null && c !== false)); } }),
    addEventListener: (name, fn) => { if (!listeners.has(name)) listeners.set(name, new Set()); listeners.get(name).add(fn); },
    removeEventListener: (name, fn) => listeners.get(name)?.delete(fn),
  };
  const ws0 = {
    id: 'ws-0', name: 'Anchor', projectId: 'p1', hostID: HOST_A, focus: ['/repo/0'],
    roots: [{ path: '/repo/0', name: 'repo-0', repo: 'repo-0', kind: 'main', git: { branch: 'main' } }],
    tasks: [],
  };
  const ws1 = {
    id: 'ws-1', name: 'Main', projectId: 'p1', hostID: HOST_A, focus: ['/repo/a'],
    roots: [{ path: '/repo/a', name: 'repo-a', repo: 'repo-a', kind: 'main', git: { branch: 'main' } }],
    tasks: [],
  };
  const ws2 = {
    id: 'ws-2', name: 'NewWS', projectId: 'p1', hostID: HOST_A, focus: ['/repo/b'],
    roots: [{ path: '/repo/b', name: 'repo-b', repo: 'repo-b', kind: 'main', git: { branch: 'main' } }],
    tasks: [],
  };
  const app = { wsId: 'ws-0', ui: { ctx: '' }, workspaces: [ws0, ws1], projects: [{ id: 'p1', name: 'Proj', hostID: HOST_A }], agentsByWs: new Map() };
  const bus = {
    on: (ev, fn) => {
      if (!busHandlers.has(ev)) busHandlers.set(ev, new Set());
      busHandlers.get(ev).add(fn);
      return () => busHandlers.get(ev)?.delete(fn);
    },
    emit: (ev) => { for (const fn of busHandlers.get(ev) || []) fn(); },
  };
  let recentList = [
    { terminal: 't1', ws: 'ws-1', hostID: HOST_A, context: 'root:/repo/a', title: 'Main Term', kind: 'terminal', group: 'Main', stateText: '' },
  ];
  const rafQueue = [];
  const flushRaf = () => { for (const fn of rafQueue.splice(0)) if (fn) fn(); };
  const sandbox = {
    ...contexts, ...paletteModel, app, document, h, bus, console,
    store: { get: (_k, fb) => fb, set: noop },
    hostClient: { hostDirectory: () => hosts },
    activeHostID: () => HOST_A,
    activeSlot: (prefix) => storageSlot(prefix, HOST_A),
    icon: () => '', highlight: (text) => text,
    currentTree: (w) => contexts.buildTree(w, { focus: new Set(w.focus || []) }),
    floatingTerminalState: () => null,
    recentTerminals: () => recentList.map((r) => ({ hostID: r.hostID, id: r.terminal, ws: r.ws })),
    recentTerminalRows: ({ recent }) => (recent.length === 1 ? recentList.filter((r) => r.terminal === recent[0].id) : recentList),
    agentTerminals: () => recentList.map((r) => ({ id: r.terminal })),
    currentTerminalId: () => '',
    matchEntry: () => false, deferRender: () => false,
    createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: noop,
    captureFocusTarget: noop, restoreFocus: noop,
    registerDialog: () => ({ isTop: () => true, remove: noop }),
    allCommands: () => [], runCommand: noop, displayKeyOf: () => '',
    KEYWORDS: {}, whyText: () => '', settingCommands: () => [], newDot: () => null,
    statusEl: () => null, shortcutList: () => [],
    requestAnimationFrame: (fn) => { rafQueue.push(fn); return rafQueue.length; },
    cancelAnimationFrame: (id) => { rafQueue[id - 1] = null; },
  };
  const source = fs.readFileSync(new URL('../../js/palette.js', import.meta.url), 'utf8')
    .replace(/^import .*$/gm, '').replace(/^export /gm, '');
  const api = vm.runInNewContext(`(function(){${source}\nreturn {openPalette,closePalette,addContextProvider};})()`, sandbox);
  api.addContextProvider(() => [{ id: 'extra-no-check', aria: 'NoCheck', render: () => 'NoCheck', run: noop }]);
  const key = (k) => { for (const fn of listeners.get('keydown') || []) fn({ key: k, target: document.activeElement, preventDefault: noop, stopPropagation: noop }); };
  const getOptions = () => {
    const ul = overlays.children[0]?.children[0]?.children[1];
    return ul ? ul.children.filter((c) => c.tag === 'li' && c.attrs.role === 'option') : [];
  };
  const optionFor = (label) => getOptions().find((li) => (li.getAttribute('aria-label') || '').includes(label));

  api.openPalette('contexts', '');
  assert.equal(optionFor('Main Term').getAttribute('aria-disabled'), null);

  // 1. Add ws-2 via workspace-lists while palette query is empty; recent terminal in ws-2 must NOT be falsely disabled.
  app.workspaces = [ws0, ws1, ws2];
  bus.emit('workspace-lists');
  recentList = [
    ...recentList,
    { terminal: 't2', ws: 'ws-2', hostID: HOST_A, context: 'root:/repo/b', title: 'NewWS Term', kind: 'terminal', group: 'NewWS', stateText: '' },
  ];
  bus.emit('terminals-changed');
  flushRaf();
  assert.ok(optionFor('NewWS Term'), 'recent terminal in newly added workspace renders');
  assert.equal(optionFor('NewWS Term').getAttribute('aria-disabled'), null, 'recent terminal in newly added workspace is enabled');

  // 2. Delete ws-2 via workspace-lists; flushRecentRefresh must disable its recent row.
  app.workspaces = [ws0, ws1];
  bus.emit('workspace-lists');
  bus.emit('agents');
  flushRaf();
  assert.equal(optionFor('NewWS Term').getAttribute('aria-disabled'), 'true', 'deleted workspace disables its recent row');

  // 3. workspace-updated removes root from ws-1 (while ws-0 remains selected); flushRecentRefresh disables t1.
  recentList = [recentList[0]];
  app.workspaces = [ws0, { ...ws1, focus: [], roots: [] }];
  bus.emit('workspace-updated');
  bus.emit('agents');
  flushRaf();
  assert.equal(optionFor('Main Term').getAttribute('aria-disabled'), 'true', 'workspace-updated invalidates stale roots in emptyContextState');

  // Restore ws-1 cleanly before testing hosts/link offline transition.
  app.workspaces = [ws0, ws1];
  bus.emit('workspace-lists');
  bus.emit('agents');
  flushRaf();
  assert.equal(optionFor('Main Term').getAttribute('aria-disabled'), null);

  // Move selection to the non-check provider row so flushRecentRefresh runs through the emptyContextState rebuild path.
  const opts = getOptions();
  for (let i = 0; i < opts.length; i++) key('ArrowDown');
  assert.equal(optionFor('NoCheck').getAttribute('aria-selected'), 'true');

  // 4. Host goes offline via hosts event; flushRecentRefresh must drop stale memoized hostWhy === ''.
  hosts.set(HOST_A, { id: HOST_A, state: 'offline' });
  bus.emit('hosts');
  bus.emit('terminal-title');
  flushRaf();
  assert.equal(optionFor('Main Term').getAttribute('aria-disabled'), 'true', 'hosts offline disables recent rows');

  // 5. Host returns online via link event; flushRecentRefresh must drop stale memoized offline hostWhy.
  hosts.set(HOST_A, { id: HOST_A, state: 'online' });
  bus.emit('link');
  bus.emit('terminal-title');
  flushRaf();
  assert.equal(optionFor('Main Term').getAttribute('aria-disabled'), null, 'link online re-enables recent rows');

  api.closePalette();
});



test('recent Agent rows render the one-line preview/meta with a longer hover title and keep plain rows compact', () => {
  const ws = { id: 'w1', name: 'Main', projectId: 'p1', hostID: HOST_A, focus: [], roots: [], tasks: [] };
  const preview = {
    kind: 'reply', text: '本轮回复摘要…', full: '本轮回复摘要的完整更长内容', hint: '修复 | 账单链路',
    hintFull: '修复 | 账单链路', unreadReplies: 2, wait: '等了 5 分钟', meta: '2 条新回复 · 等了 5 分钟',
  };
  const rows = [
    { hostID: HOST_A, ws: 'w1', group: 'Main', terminal: 't1', context: null, kind: 'agent', title: '自定义会话',
      pos: [], run: 'r1', status: 'done', stateText: '已完成', cwd: '/repo', preview },
    { hostID: HOST_A, ws: 'w1', group: 'Main', terminal: 't2', context: null, kind: 'terminal', title: '普通终端',
      pos: [], run: '', status: null, stateText: '', cwd: '/repo' },
  ];
  const f = createPaletteFixture({
    workspaces: [ws], projects: [{ id: 'p1', name: 'Proj', hostID: HOST_A }],
    recent: rows.map((r) => ({ hostID: r.hostID, id: r.terminal, ws: r.ws })), recentRows: rows,
  });
  f.api.openPalette('contexts', '');
  const opts = f.getOptions();
  const agent = opts.find((li) => (li.getAttribute('aria-label') || '').includes('自定义会话'));
  assert.ok(agent, 'recent agent row renders');
  const walk = (n) => [n, ...(n.children || []).flatMap((c) => (c && typeof c === 'object' ? walk(c) : []))];
  const tags = walk(agent).map((n) => n.tag);
  assert.ok(tags.includes('span.p-preview'), 'preview line present');
  assert.match(agent.textContent, /本轮回复摘要…/);
  assert.match(agent.textContent, /2 条新回复 · 等了 5 分钟/);
  const aria = agent.getAttribute('aria-label');
  assert.match(aria, /本轮回复摘要的完整更长内容/);
  assert.match(aria, /最近任务 修复 \| 账单链路/);
  const plain = opts.find((li) => (li.getAttribute('aria-label') || '').includes('普通终端'));
  assert.ok(plain);
  assert.ok(!walk(plain).some((n) => n.tag === 'span.p-preview'), 'old/plain rows do not reserve a blank preview line');
  f.api.closePalette();
});
