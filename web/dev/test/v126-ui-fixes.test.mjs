import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const read = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [tag, ...classes] = spec.split('.');
    const el = document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const child of arg) if (child) el.append(child); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'checked') el.checked = !!v;
          else if (k === 'style') Object.assign(el.style, v);
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

function makeBus() {
  const listeners = new Map();
  return {
    on(name, fn) {
      let set = listeners.get(name);
      if (!set) listeners.set(name, set = new Set());
      set.add(fn);
      return () => set.delete(fn);
    },
    emit(name, ...args) {
      for (const fn of [...(listeners.get(name) || [])]) fn(...args);
    },
  };
}

test('self-notes isolates notes per host, migrates post-marker legacy key, and prunes only matching host', async () => {
  const { migrateLegacyStorage, storageSlot } = await import('../../js/host-storage.js');
  const map = new Map([
    ['loom.hostScope', '1'],
    ['loom.layout.owner', '22222222-2222-4222-8222-222222222222'],
    ['loom.selfNotes', JSON.stringify({ v: 1, agents: { rA: { text: 'host A note', at: 1 } }, tasks: {} })],
  ]);
  const storage = {
    get length() { return map.size; },
    key: (i) => [...map.keys()][i] ?? null,
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k),
  };
  const res = migrateLegacyStorage(storage, '33333333-3333-4333-8333-333333333333');
  assert.equal(res.done, true);
  assert.equal(map.has('loom.selfNotes'), false, 'unscoped legacy selfNotes removed');
  assert.ok(map.has(storageSlot('loom.selfNotes', '22222222-2222-4222-8222-222222222222')), 'moved to owner host slot');

  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  let currentHost = 'host-a';
  const rawStore = new Map([
    ['loom.selfNotes.host-a', JSON.stringify({ v: 1, agents: { 'run-a': { text: 'keep on A', at: 1 } }, tasks: {} })],
    ['loom.selfNotes.host-b', JSON.stringify({ v: 1, agents: { 'run-b': { text: 'prune on B', at: 2 } }, tasks: {} })],
  ]);
  const localStorage = {
    getItem: (k) => (rawStore.has(k) ? rawStore.get(k) : null),
    setItem: (k, v) => rawStore.set(k, String(v)),
  };
  const store = {
    get: (k, def) => (rawStore.has(k) ? JSON.parse(rawStore.get(k)) : def),
    set: (k, v) => { rawStore.set(k, JSON.stringify(v)); return true; },
    reject: noop,
  };
  const navFns = [];
  const context = vm.createContext({
    document: dom.document, localStorage, window: { addEventListener: noop },
    Set, Map, Promise, Object, Array, String, Boolean, Number, Date, JSON,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './util.js': { h, icon: () => h('svg'), bus, store },
    './host-client.js': { activeHostID: () => currentHost },
    './host-storage.js': { storageSlot: (p, id) => `${p}.${id}` },
    './ui.js': { toast: noop, promptDialog: async () => null },
    './state.js': { app: { workspaces: [] } },
    './sidebar.js': { addAgentRowExtra: (fn) => navFns.push(fn), extendSidebar: noop, renderSoon: noop },
    './self-notes-model.js': await import('../../js/self-notes-model.js'),
  };
  const mod = new SourceTextModule(read('self-notes.js'), { context, identifier: 'self-notes.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  currentHost = 'host-b';
  bus.emit('agent-terminals', [], 'host-b');
  assert.deepEqual(JSON.parse(rawStore.get('loom.selfNotes.host-b')).agents, {}, 'host-b pruned');
  assert.equal(JSON.parse(rawStore.get('loom.selfNotes.host-a')).agents['run-a'].text, 'keep on A', 'host-a note survived host-b terminal poll');
});

test('agentnotify routes floating-pane and sidebar notifications to target host apiFor', async () => {
  const calls = [];
  const remoteCard = { run: 'r-remote', ws: 'ws-r', notify: '' };
  const context = vm.createContext({ Set, Map, Promise, Object, Array, String, Boolean });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const stubMap = {
    './state.js': {
      app: {
        workspaces: [{ id: 'ws-local', notify: '' }],
        agents: new Map(),
        agentsByWs: { bound: (id) => (id === 'host-remote' ? new Map([['ws-r', [remoteCard]]]) : new Map()) },
      },
    },
    './api.js': {
      apiFor: (id) => ({
        setAgentNotify: async (run, level) => { calls.push([id, run, level]); return { notify: level }; },
        setWorkspaceNotify: async () => ({ notify: '' }),
      }),
    },
    './host-client.js': { activeHostID: () => 'host-local', sameHostID: (a, b) => (a || 'self') === (b || 'self') },
    './hosts.js': { catalogOf: (id) => (id === 'host-remote' ? { workspaces: [{ id: 'ws-r', notify: 'needs' }] } : null) },
    './ui.js': { toast: noop, toastError: noop },
    './commands.js': { register: noop },
    './agentnotify-model.js': await import('../../js/agentnotify-model.js'),
  };
  const mod = new SourceTextModule(read('agentnotify.js'), { context, identifier: 'agentnotify.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const items = mod.namespace.agentNotifyItems('r-remote', 'ws-r', { hostID: 'host-remote' });
  const allRow = items.find((it) => it.label?.includes('做完也通知我'));
  assert.ok(allRow, 'menu item rendered');
  allRow.onClick();
  await new Promise((r) => queueMicrotask(r));
  await new Promise((r) => queueMicrotask(r));
  assert.deepEqual(calls, [['host-remote', 'r-remote', 'all']]);
  assert.equal(remoteCard.notify, 'all');
});

test('seen-all emits seen-marked with each marked card hostID and stateStartedAt and restores attention=2 on keepUnread', async () => {
  const { markAllSeen, keepUnread } = await import('../../js/seen-all-model.js');
  const markedEvents = [];
  let undoFn = null;
  const nowTs = Date.now();
  const iso = new Date(nowTs - 1000).toISOString();
  const cardB = { run: 'r-b', hostID: 'host-b', state: 'done', unread: true, attention: 2, stateStartedAt: iso };
  const kept = new Map();
  await markAllSeen([cardB], {
    live: () => null,
    seen: async () => { cardB.attention = 0; },
    emit: noop,
    say: (_msg, _kind, opts) => { undoFn = opts?.action?.run || null; },
    kept: { set: (run, at) => kept.set(run, at) },
    onMarked: (items) => markedEvents.push(items),
    now: () => nowTs,
  });
  assert.deepEqual(markedEvents, [[{ run: 'r-b', hostID: 'host-b', at: iso }]]);
  assert.equal(cardB.attention, 0);
  undoFn?.();
  assert.equal(cardB.unread, true);
  assert.equal(cardB.attention, 2, 'undo restores attention=2');
  const freshFromServer = { run: 'r-b', hostID: 'host-b', state: 'done', unread: false, attention: 0, stateStartedAt: iso };
  keepUnread(kept, [freshFromServer], nowTs);
  assert.equal(freshFromServer.unread, true);
  assert.equal(freshFromServer.attention, 2, 'keepUnread restores attention=2 on server-read done card');
});

test('ui.js pickFolder discards out-of-order browse responses and guards ArrowLeft while current is null', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  dom.document.body.append(h('div.toasts'), h('div', { id: 'overlays' }));
  const pending = new Map();
  const browseCalls = [];
  const context = vm.createContext({
    document: dom.document,
    window: { addEventListener: noop, removeEventListener: noop, innerWidth: 1024, innerHeight: 768 },
    Element: dom.Element, Node: dom.Node,
    Set, Map, WeakMap, Promise, Date, Math, Object, Array, Number, String, Boolean, JSON,
    setTimeout: () => 1, clearTimeout: noop, queueMicrotask, requestAnimationFrame: (fn) => fn(),
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const errors = [];
  const stubMap = {
    './util.js': { h, icon: () => h('svg'), $$: (sel, root = dom.document) => [...root.querySelectorAll(sel)], bus: makeBus(), modKey: 'Ctrl+', asset: (x) => x },
    './api.js': {
      api: {},
      apiFor: () => ({
        browse: (p) => {
          browseCalls.push(p);
          return new Promise((resolve, reject) => pending.set(p, { resolve, reject }));
        },
      }),
      failureDetails: () => [],
    },
    './host-client.js': { activeHostID: () => 'self' },
    './time-text.js': { whenText: () => '' },
    './toast-log.js': await import('../../js/toast-log.js'),
    './ime.js': { createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard: () => noop },
    './focus.js': { focusableElements: () => [], captureFocusTarget: () => null, restoreFocus: noop },
    './error-detail.js': { errorView: () => h('div'), showError: (_el, e) => errors.push(e) },
    './error-model.js': { copyText: noop },
    './disk-banner-model.js': { isDiskCode: () => false },
    './draft.js': { trackFields: noop, drafted: () => null, keepDraft: noop, dropDraft: noop },
    './bridge.js': { inNativeShell: () => false, shellHas: () => false, post: noop, SHELL_CAP: {} },
    './commands.js': { shortcutOf: () => '' },
  };
  const mod = new SourceTextModule(read('ui.js'), { context, identifier: 'ui.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const choicePromise = mod.namespace.pickFolder({ start: '/slow', multi: true });
  const listbox = dom.document.querySelector('.browse-list');
  assert.ok(listbox, 'browse list mounted');
  // Pressing Backspace while current is still null must not throw TypeError
  assert.doesNotThrow(() => dom.dispatch(listbox, 'keydown', { key: 'Backspace' }));

  const input = dom.document.querySelector('.dialog input');
  input.value = '/fast';
  dom.dispatch(input, 'keydown', { key: 'Enter' });
  pending.get('/fast').resolve({ path: '/fast', parent: '/', git: false, entries: [], repos: [{ path: '/fast/r1', name: 'r1' }] });
  await new Promise((r) => queueMicrotask(r));
  await new Promise((r) => queueMicrotask(r));
  const repoBox = dom.document.querySelector('.browse-repo input');
  assert.ok(repoBox, 'repo checkbox rendered without error');
  repoBox.checked = true;
  dom.dispatch(repoBox, 'change');
  // Stale /slow resolves AFTER /fast: must be ignored without clearing checked!
  pending.get('/slow').resolve({ path: '/slow', parent: '/', git: true, entries: [], repos: [] });
  await new Promise((r) => queueMicrotask(r));
  await new Promise((r) => queueMicrotask(r));
  assert.deepEqual(errors, [], 'no render/browse errors');

  const okBtn = dom.document.querySelector('footer .btn.primary');
  dom.dispatch(okBtn, 'click');
  const chosen = await choicePromise;
  assert.deepEqual([...chosen], ['/fast/r1'], 'stale /slow browse response must not clear checked repos or overwrite /fast');
});
