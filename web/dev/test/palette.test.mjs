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

function createPaletteFixture({ withFragment = true, withHostDirectory = true, workspaces = [], projects = [] } = {}) {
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
    floatingTerminalState: () => null, recentTerminals: () => [], recentTerminalRows: () => [],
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
