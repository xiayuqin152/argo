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

test('launches.js sequences refreshLaunches so stale GET /api/launches cannot drop a newer launch-pending placeholder', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  const dropped = [];
  const added = [];
  const shownLeaves = new Set();
  const pendingGets = [];
  const { HostScopedMap } = await import('../../js/host-client.js');

  const context = vm.createContext({
    document: dom.document,
    AbortController,
    Set, Map, Promise, Object, Array, String, Boolean, Number, Date,
    setInterval: () => 1, clearInterval: noop,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const signals = [];
  const stubMap = {
    './util.js': { h, bus, basename: (p) => p, cliLogo: () => h('svg'), debounce: (fn) => fn },
    './api.js': {
      ApiError: class ApiError extends Error {},
      apiFor: () => ({
        launches: (_ws, opts) => {
          signals.push(opts?.signal || null);
          return new Promise((resolve, reject) => {
            opts?.signal?.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
            pendingGets.push(resolve);
          });
        },
      }),
    },
    './host-client.js': { activeHostID: () => 'host-a', HostScopedMap },
    './state.js': {
      app: {
        wsId: 'ws-1', ws: { id: 'ws-1', roots: [] },
        ui: { ctx: 'root:/repo', contexts: { 'root:/repo': { tabs: [{ tree: { k: 'launch:L1' } }] } } },
      },
      hostFocused: () => true,
    },
    './terminals.js': {
      registerPaneType: noop,
      addPane: (leaf) => { added.push(leaf.id); shownLeaves.add(leaf.id); return leaf; },
      addPaneColumn: () => null,
      closePane: noop, notePaneFocus: noop, revealPane: noop,
      launchStarted: () => false,
      dropLaunch: (id) => dropped.push(id),
      watchSetup: () => noop,
      statusEl: () => h('span'),
      workspaceStatus: () => 'ready',
      leafKeysOf: () => [...shownLeaves].map((id) => 'launch:' + id),
    },
    './pane-close.js': { createPaneCloseButton: () => h('button') },
    './contexts.js': { contextExists: () => true, contextOf: () => 'root:/repo' },
    './ui.js': { toast: noop },
    './launches-model.js': await import('../../js/launches-model.js'),
  };
  const mod = new SourceTextModule(read('launches.js'), { context, identifier: 'launches.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  // 1. Start initial refreshLaunches before any launch exists (Request #1 in flight with AbortSignal)
  const req1 = mod.namespace.refreshLaunches('ws-1', 'host-a');
  assert.equal(pendingGets.length, 1);
  assert.ok(signals[0], 'refreshLaunches passes AbortSignal so api.js bypasses dedupeRead');
  assert.equal(signals[0].aborted, false);

  // 2. While Request #1 is in flight, a new pending launch L1 arrives via launch-pending and triggers launches-changed
  bus.emit('launch-pending', { launch: { id: 'L1', ws: 'ws-1', cwd: '/repo', profile: 'Claude', state: 'waiting' }, ctx: 'root:/repo', hostID: 'host-a' });
  assert.equal(signals[0].aborted, true, 'launch-pending aborts stale in-flight GET');
  bus.emit('launches-changed', { ws: 'ws-1', hostID: 'host-a' });
  assert.equal(pendingGets.length, 2, 'follow-up refresh issues a fresh GET instead of sharing aborted Request #1');
  assert.deepEqual(added, ['L1']);

  // 3. Stale Request #1 resolves with [] and Request #2 resolves with [L1]
  pendingGets[0]([]);
  await req1;
  pendingGets[1]([{ id: 'L1', ws: 'ws-1', cwd: '/repo', profile: 'Claude', state: 'waiting' }]);
  await new Promise((r) => setImmediate(r));
  assert.deepEqual(dropped, [], 'stale empty launches response must not drop live launch-pending placeholder');
});

test('file-view.js routes Markdown preview and WYSIWYG external links via openSystem(url, this.file.hostID)', () => {
  const src = read('file-view.js');
  assert.doesNotMatch(src, /\bopenExternal\b/, 'file-view.js must not call raw openExternal directly');
  assert.match(src, /onExternal:\s*\(href\)\s*=>\s*openSystem\(href,\s*this\.file\.hostID\)/);
  assert.match(src, /openSystem\(dest,\s*this\.file\.hostID\)/);
});

test('main.js boot restore retires pageHostID events and emits host transition', () => {
  const src = read('main.js');
  const start = src.indexOf('if (restore) {');
  const block = src.slice(start, start + 500);
  assert.match(block, /retireEvents\(pageHostID\(\)\)/);
  assert.match(block, /setActiveHost\(restore\.hostID\)/);
  assert.match(block, /bus\.emit\('host',\s*restore\.hostID\)/);
});
