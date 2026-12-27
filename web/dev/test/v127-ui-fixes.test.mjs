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

test('config-transfer.js surfaces error toast on Host A -> Host B -> Host A round trip after dialog disposal', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  const bus = makeBus();
  let currentHost = 'host-a';
  let pendingImport = null;
  const toasts = [];
  const dialogs = [];
  let pickedFile = null;

  const origCreate = dom.document.createElement.bind(dom.document);
  dom.document.createElement = (tag) => {
    const el = origCreate(tag);
    if (tag === 'input') {
      el.click = () => {
        if ((el.type === 'file' || el.getAttribute?.('type') === 'file') && pickedFile) {
          el.files = [pickedFile];
          dom.dispatch(el, 'change');
        }
      };
    }
    return el;
  };

  const context = vm.createContext({
    document: dom.document,
    Blob, URL: { createObjectURL: () => 'blob:x', revokeObjectURL: noop },
    Set, Map, Promise, Object, Array, String, Boolean, Number, Date, JSON,
    setTimeout: () => 1, clearTimeout: noop,
  });
  const synth = (specifier, exportsObj) => new SyntheticModule(Object.keys(exportsObj), function () {
    for (const [k, v] of Object.entries(exportsObj)) this.setExport(k, v);
  }, { context, identifier: specifier });
  const M = await import('../../js/config-transfer-model.js');
  const stubMap = {
    './time-text.js': { fullText: String },
    './util.js': { h, store: { get: () => [], set: () => true, unreadable: () => false }, asset: String, ensureStylesheet: noop, bus },
    './state.js': { app: { settings: { termFont: 14 } }, saveSettings: noop },
    './api.js': {
      apiFor: () => ({
        health: async () => ({ host: 'HostA' }),
        configPreview: async () => ({ sections: [{ id: 'roles', label: '角色', token: 't1', items: [{ key: 'coder', label: 'coder', status: 'new' }] }] }),
        configImport: () => new Promise((resolve, reject) => { pendingImport = { resolve, reject }; }),
      }),
    },
    './host-client.js': { activeHostID: () => currentHost },
    './host-storage.js': { storageSlot: (p, id) => `${p}.${id}` },
    './ui.js': {
      modal: (options) => new Promise((resolve) => {
        const ctl = { box: h('div'), background: false, close: (v) => { resolve(v); options.onDispose?.(v); } };
        options.init?.(ctl);
        dialogs.push({ ...options, ctl });
        dom.document.body.append(options.body);
      }),
      toast: (msg, kind) => toasts.push([msg, kind]),
      toastError: noop,
    },
    './bridge.js': { inNativeShell: () => false, post: () => false, shellHas: () => false, shellUpgradeToast: () => '', SHELL_CAP: {} },
    './config-transfer-model.js': M,
    './settings.js': { closeSettings: noop, openSettings: noop, settingsOpen: () => false },
  };
  const mod = new SourceTextModule(read('config-transfer.js'), { context, identifier: 'config-transfer.js' });
  await mod.link(async (spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const fileDoc = M.buildFile({ page: { settings: { termFont: 16 }, agentRecent: [] }, machines: [{ name: 'HostA', host: 'HostA', sections: { roles: {} } }], now: new Date(0) });
  pickedFile = { name: 'cfg.json', text: async () => JSON.stringify(fileDoc) };
  const footer = mod.namespace.configTransferFooter();
  const importBtn = [...footer.querySelectorAll('button')].find((b) => b.textContent === '导入配置…');
  dom.dispatch(importBtn, 'click');
  for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r));
  assert.equal(dialogs.length, 1);

  const primary = dialogs[0].buttons.find((b) => b.primary);
  const clickPromise = primary.onClick(dialogs[0].ctl);
  await new Promise((r) => setImmediate(r));
  assert.ok(pendingImport, 'configImport in flight');

  // Switch Host A -> Host B (disposing the dialog via offHost) -> Host A while configImport is still in flight
  currentHost = 'host-b';
  bus.emit('host', 'host-b');
  currentHost = 'host-a';
  bus.emit('host', 'host-a');

  // Reject with 409 config_changed
  pendingImport.reject(Object.assign(new Error('配置已变化'), { status: 409, body: { code: 'config_changed' } }));
  const ret = await clickPromise;
  assert.equal(ret, true);
  assert.equal(toasts.length, 1, 'must emit explicit error toast instead of silently swallowing into disposed dialog');
  assert.match(toasts[0][0], /配置导入未完成：配置已变化/);
  assert.equal(toasts[0][1], 'err');
});
