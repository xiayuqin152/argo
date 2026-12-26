// Regression tests for R42 verified Web core fixes: B33, B34, B37, B38, B39, B40.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import {
  canonicalSpec, specFromEvent, findConflicts, planReassign,
} from '../../js/shortcuts-model.js';
import { pageEvents } from './events-harness.mjs';

const JS_DIR = fileURLToPath(new URL('../../js', import.meta.url));

function deferred() {
  let resolve, reject;
  const promise = new Promise((r, j) => { resolve = r; reject = j; });
  return { promise, resolve, reject };
}

const flush = async (n = 20) => { for (let i = 0; i < n; i++) await Promise.resolve(); };
const plain = (v) => JSON.parse(JSON.stringify(v));

function makeBus() {
  const map = new Map();
  return {
    on(name, fn) {
      if (!map.has(name)) map.set(name, new Set());
      const set = map.get(name);
      set.add(fn);
      return () => set.delete(fn);
    },
    off(name, fn) { map.get(name)?.delete(fn); },
    emit(name, ...args) {
      for (const fn of [...(map.get(name) || [])]) fn(...args);
    },
    count(name) { return map.get(name)?.size || 0; },
  };
}

async function loadModule(entryFile, { stubs = {}, globals = {} } = {}) {
  const context = vm.createContext({
    console, Map, Set, Date, Array, Object, Promise, Error, JSON, URLSearchParams,
    setTimeout, clearTimeout, AbortController,
    ...globals,
  });
  const cache = new Map();
  function link(specifier, owner) {
    if (Object.hasOwn(stubs, specifier)) {
      if (!cache.has(specifier)) {
        const vals = stubs[specifier];
        cache.set(specifier, new vm.SyntheticModule(Object.keys(vals), function () {
          for (const [k, v] of Object.entries(vals)) this.setExport(k, v);
        }, { context, identifier: specifier }));
      }
      return cache.get(specifier);
    }
    const file = path.resolve(path.dirname(owner.identifier), specifier);
    if (!cache.has(file)) {
      cache.set(file, new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file }));
    }
    return cache.get(file);
  }
  const abs = path.join(JS_DIR, entryFile);
  const mod = new vm.SourceTextModule(fs.readFileSync(abs, 'utf8'), { context, identifier: abs });
  await mod.link(link);
  await mod.evaluate();
  return { ns: mod.namespace, cache, context };
}

function makeFakeDom() {
  const flatten = (items) => items.flat(Infinity).filter((x) => x !== null && x !== undefined && x !== false);
  const findNode = (root, predicate) => {
    if (!root || typeof root !== 'object') return null;
    if (predicate(root)) return root;
    for (const child of root.children || []) {
      const hit = findNode(child, predicate);
      if (hit) return hit;
    }
    return null;
  };
  const h = (sel, attrs, ...kids) => {
    if (!attrs || typeof attrs !== 'object' || Array.isArray(attrs) || attrs.sel) { kids.unshift(attrs); attrs = {}; }
    const node = {
      sel, attrs: {}, dataset: {}, children: flatten(kids), connected: true,
      get isConnected() { return this.connected && (!this.parent || this.parent.isConnected); },
      set isConnected(value) { this.connected = value; },
      append(...next) {
        for (const child of flatten(next)) {
          if (child && typeof child === 'object') { child.parent = this; child.isConnected = true; }
          this.children.push(child);
        }
      },
      replaceChildren(...next) {
        for (const child of this.children) if (child && typeof child === 'object') { child.parent = null; child.isConnected = false; }
        this.children = [];
        this.append(...next);
      },
      remove() {
        if (this.parent) this.parent.children = this.parent.children.filter((c) => c !== this);
        this.parent = null;
        this.isConnected = false;
      },
      contains(target) { return !!findNode(this, (c) => c === target); },
      focus() {},
      querySelector(selector) {
        if (selector === 'button.primary') return findNode(this, (n) => typeof n.sel === 'string' && n.sel.includes('primary'));
        return null;
      },
    };
    for (const [k, v] of Object.entries(attrs || {})) {
      if (k === 'dataset') Object.assign(node.dataset, v);
      else if (k.startsWith('on') && typeof v === 'function') node[k] = v;
      else if (k === 'disabled') node.disabled = v;
      else node.attrs[k] = v;
    }
    for (const child of node.children) if (child && typeof child === 'object') child.parent = node;
    return node;
  };
  return { h, findNode };
}

// ---------- B33: custom-shortcuts.js ----------

test('B33: applyStoredShortcuts and unrelated edits preserve dynamically hidden and lazy command overrides', async () => {
  const { h, findNode } = makeFakeDom();
  const bus = makeBus();
  const categories = [];
  const toasts = [];
  let saves = 0;
  let hasEditorCap = false;
  const app = {
    settings: {
      customShortcuts: {
        toggleCode: 'Mod+Shift+K',
        lazyFeature: 'Mod+Alt+L',
        badEntry: 'Shift+P',
      },
    },
  };
  const winListeners = new Map();
  const window = {
    addEventListener(type, fn) {
      if (!winListeners.has(type)) winListeners.set(type, []);
      winListeners.get(type).push(fn);
    },
    removeEventListener(type, fn) {
      winListeners.set(type, (winListeners.get(type) || []).filter((x) => x !== fn));
    },
  };
  let box = h('div', {});
  const row = (id) => findNode(box, (n) => n.dataset?.cmdRow === id);
  const button = (root, text) => findNode(root, (n) => typeof n.onclick === 'function' && n.children.includes(text));
  const document = {
    querySelector(sel) {
      const m = sel.match(/^\[data-cmd-row="([^"]+)"\]$/);
      return m ? row(m[1]) : null;
    },
  };
  const uiStack1 = [];
  const stubs = {
    './util.js': { h, isMac: true, bus, asset: (p) => p, ensureStylesheet: () => null },
    './state.js': { app, saveSettings: () => { saves++; } },
    './settings.js': { settingsCategories: categories, settingsOpen: () => true },
    './bridge.js': { inNativeShell: () => false, shellHas: () => false, post: () => {}, SHELL_CAP: { shortcutOverrides: 'shortcut.overrides' } },
    './ui.js': {
      dialogOpen: () => uiStack1.length > 0,
      menuOpen: () => false,
      registerDialog: (d) => { uiStack1.push(d); return { isTop: () => uiStack1.at(-1) === d, remove: () => { const i = uiStack1.indexOf(d); if (i >= 0) uiStack1.splice(i, 1); } }; },
      consumeDialogShortcut: (id, ev) => { const top = uiStack1.at(-1); if (!top) return false; top.onShortcut?.(id, ev); return true; },
      toast: (...a) => toasts.push(a),
    },
    './ime.js': { isImeOwned: () => false },
  };
  const loaded = await loadModule('custom-shortcuts.js', {
    stubs,
    globals: { window, document, MutationObserver: class { observe() {} disconnect() {} } },
  });
  const commands = loaded.cache.get(path.join(JS_DIR, 'commands.js')).namespace;
  const runs = [];
  commands.register('toggleCode', { title: '显示/隐藏编辑器', key: 'Mod+B', hidden: () => !hasEditorCap, run: () => runs.push('toggleCode') });
  commands.register('visibleCmd', { title: '可见命令', key: 'Mod+Shift+A', run: () => runs.push('visibleCmd') });
  commands.installKeys();

  loaded.ns.applyStoredShortcuts();
  assert.deepEqual(app.settings.customShortcuts, { toggleCode: 'Mod+Shift+K', lazyFeature: 'Mod+Alt+L' }, 'keeps hidden and lazy overrides while stripping invalid spec');
  assert.equal(saves, 1, 'wrote once only to strip the malformed entry');

  // Re-running applyStoredShortcuts on clean data does not rewrite storage.
  loaded.ns.applyStoredShortcuts();
  assert.equal(saves, 1);

  // Render settings while toggleCode is still hidden: resetAllBtn stays enabled.
  categories.find((c) => c.id === 'shortcuts').render(box);
  assert.equal(row('toggleCode'), null, 'hidden command stays hidden in settings UI');
  const resetAllBtn = button(box, '恢复全部默认');
  assert.equal(resetAllBtn.disabled, false, 'resetAll stays enabled when hidden overrides exist');

  // Unrelated edit (clearOne / resetOne) on visibleCmd preserves toggleCode and lazyFeature.
  button(row('visibleCmd'), '清除').onclick();
  assert.equal(app.settings.customShortcuts.toggleCode, 'Mod+Shift+K');
  assert.equal(app.settings.customShortcuts.lazyFeature, 'Mod+Alt+L');
  assert.equal(app.settings.customShortcuts.visibleCmd, null);

  button(row('visibleCmd'), '恢复默认').onclick();
  assert.deepEqual(app.settings.customShortcuts, { toggleCode: 'Mod+Shift+K', lazyFeature: 'Mod+Alt+L' });

  // Late registration of lazyFeature inherits its preserved override.
  commands.register('lazyFeature', { title: '延迟功能', key: 'Mod+Shift+Z', run: () => runs.push('lazyFeature') });
  assert.deepEqual(plain(commands.get('lazyFeature').keys.map((k) => k.spec)), ['Mod+Alt+L']);
  // And toggleCode keeps its saved override when CAP.editor becomes available.
  hasEditorCap = true;
  assert.deepEqual(plain(commands.get('toggleCode').keys.map((k) => k.spec)), ['Mod+Shift+K']);
});

test('B33: rebinding a visible command to hidden focusTab2 key prompts conflict and yields cleanly', async () => {
  const { h, findNode } = makeFakeDom();
  const bus = makeBus();
  const categories = [];
  const app = { settings: { customShortcuts: {} } };
  const winListeners = new Map();
  const window = {
    addEventListener(type, fn) {
      if (!winListeners.has(type)) winListeners.set(type, []);
      winListeners.get(type).push(fn);
    },
    removeEventListener(type, fn) {
      winListeners.set(type, (winListeners.get(type) || []).filter((x) => x !== fn));
    },
  };
  const box = h('div', {});
  const row = (id) => findNode(box, (n) => n.dataset?.cmdRow === id);
  const button = (root, text) => findNode(root, (n) => typeof n.onclick === 'function' && n.children.includes(text));
  const document = {
    querySelector(sel) {
      const m = sel.match(/^\[data-cmd-row="([^"]+)"\]$/);
      return m ? row(m[1]) : null;
    },
  };
  const uiStack2 = [];
  const stubs = {
    './util.js': { h, isMac: true, bus, asset: (p) => p, ensureStylesheet: () => null },
    './state.js': { app, saveSettings: () => {} },
    './settings.js': { settingsCategories: categories, settingsOpen: () => true },
    './bridge.js': { inNativeShell: () => false, shellHas: () => false, post: () => {}, SHELL_CAP: { shortcutOverrides: 'shortcut.overrides' } },
    './ui.js': {
      dialogOpen: () => uiStack2.length > 0,
      menuOpen: () => false,
      registerDialog: (d) => { uiStack2.push(d); return { isTop: () => uiStack2.at(-1) === d, remove: () => { const i = uiStack2.indexOf(d); if (i >= 0) uiStack2.splice(i, 1); } }; },
      consumeDialogShortcut: (id, ev) => { const top = uiStack2.at(-1); if (!top) return false; top.onShortcut?.(id, ev); return true; },
      toast: () => {},
    },
    './ime.js': { isImeOwned: () => false },
  };
  const loaded = await loadModule('custom-shortcuts.js', {
    stubs,
    globals: { window, document, MutationObserver: class { observe() {} disconnect() {} } },
  });
  const commands = loaded.cache.get(path.join(JS_DIR, 'commands.js')).namespace;
  const runs = [];
  commands.register('focusTab2', { title: '切到第 2 个终端标签', key: 'Mod+2', hidden: true, run: () => runs.push('focusTab2') });
  commands.register('alpha', { title: 'Alpha', key: 'Mod+Shift+B', run: () => runs.push('alpha') });
  commands.installKeys();

  categories.find((c) => c.id === 'shortcuts').render(box);
  const dispatch = (type, code, mods = {}) => {
    const ev = {
      type, key: code, code, metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, repeat: false,
      target: { closest: () => null }, preventDefault() {}, stopPropagation() {}, ...mods,
    };
    for (const fn of [...(winListeners.get(type) || [])]) fn(ev);
  };

  // Capture Mod+2 on alpha -> must show conflict popup naming focusTab2.
  button(row('alpha'), '改键').onclick({ currentTarget: { focus() {} } });
  dispatch('keydown', 'Digit2', { metaKey: true });
  dispatch('keyup', 'Digit2', { metaKey: true });
  const pop = findNode(row('alpha'), (n) => n.sel === 'div.menu.sc-conflict-pop');
  assert.ok(pop, 'conflict popup shown against hidden focusTab2');
  assert.ok(findNode(pop, (n) => n.children?.includes(' 当前由「切到第 2 个终端标签」使用')), 'conflict names focusTab2');
  assert.equal(app.settings.customShortcuts.alpha, undefined, 'not persisted before confirmation');

  // Confirm replacement: focusTab2 yields Mod+2 (null) and alpha owns Mod+2 exclusively.
  button(pop, '替换为「Alpha」').onclick();
  assert.equal(app.settings.customShortcuts.alpha, 'Mod+2');
  assert.equal(app.settings.customShortcuts.focusTab2, null);

  dispatch('keydown', 'Digit2', { metaKey: true });
  assert.deepEqual(runs, ['alpha'], 'Mod+2 now dispatches exclusively to alpha');
});

// ---------- B34: shortcuts-model.js ----------

test('B34: non-Mac canonicalSpec, specFromEvent, findConflicts, planReassign and commands.js dispatch stay aligned', async () => {
  const ev = (code, mods = {}) => ({ code, metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, ...mods });
  // Non-Mac Ctrl+Alt emits Mod+Ctrl; Meta is rejected.
  assert.equal(specFromEvent(ev('KeyK', { ctrlKey: true, altKey: true }), false), 'Mod+Ctrl+K');
  assert.equal(specFromEvent(ev('KeyF', { ctrlKey: true, altKey: true, shiftKey: true }), false), 'Mod+Ctrl+Shift+F');
  assert.equal(specFromEvent(ev('KeyP', { metaKey: true }), false), null);
  assert.equal(specFromEvent(ev('KeyP', { metaKey: true, altKey: true }), false), null);
  assert.equal(specFromEvent(ev('KeyP', { altKey: true }), false), 'Alt+P');

  // Non-Mac canonicalSpec aligns Mod+Ctrl, Mod+Alt, Ctrl+Alt and Mod vs Ctrl; Mac keeps distinct.
  assert.equal(canonicalSpec('Mod+Ctrl+K', false), 'ctrl+alt+k');
  assert.equal(canonicalSpec('Mod+Alt+K', false), 'ctrl+alt+k');
  assert.equal(canonicalSpec('Ctrl+Alt+K', false), 'ctrl+alt+k');
  assert.equal(canonicalSpec('Mod+P', false), 'ctrl+p');
  assert.equal(canonicalSpec('Ctrl+P', false), 'ctrl+p');
  assert.equal(canonicalSpec('Mod+Ctrl+K', true), 'mod+ctrl+k');
  assert.equal(canonicalSpec('Mod+Alt+K', true), 'mod+alt+k');
  assert.equal(canonicalSpec('Mod+Alt+K'), 'mod+alt+k', '1-arg default stays Mac-compatible');

  const commands = [
    { id: 'switchContext', defaultSpecs: ['Mod+K', 'Mod+Ctrl+K'] },
    { id: 'nextAttention', defaultSpecs: ['Mod+Ctrl+J'] },
    { id: 'broadcast', defaultSpecs: ['Mod+Alt+I'] },
    { id: 'target', defaultSpecs: [] },
  ];
  const titles = new Map(commands.map((c) => [c.id, c.id]));

  // Pre-existing/synced Mod+Alt+J override conflicts with Mod+Ctrl+J on non-Mac.
  const c1 = findConflicts(commands, new Map([['target', 'Mod+Alt+J']]), false);
  assert.deepEqual(c1.get('ctrl+alt+j'), ['nextAttention', 'target']);

  // Capturing Ctrl+Alt+J on non-Mac detects conflict with nextAttention (Mod+Ctrl+J).
  const capturedJ = specFromEvent(ev('KeyJ', { ctrlKey: true, altKey: true }), false);
  const p1 = planReassign(commands, new Map(), 'target', capturedJ, false, titles);
  assert.deepEqual(p1.conflicts, [{ id: 'nextAttention', title: 'nextAttention' }]);
  assert.equal(p1.next.get('nextAttention'), null);

  // Capturing Ctrl+Alt+I on non-Mac detects conflict with broadcast (Mod+Alt+I).
  const capturedI = specFromEvent(ev('KeyI', { ctrlKey: true, altKey: true }), false);
  const p2 = planReassign(commands, new Map(), 'target', capturedI, false, titles);
  assert.deepEqual(p2.conflicts, [{ id: 'broadcast', title: 'broadcast' }]);
  assert.equal(p2.next.get('broadcast'), null);

  // Binding plain Mod+J on non-Mac checks its generated Mod+Ctrl+J alias against nextAttention.
  const p3 = planReassign(commands, new Map(), 'target', 'Mod+J', false, titles);
  assert.deepEqual(p3.conflicts, [{ id: 'nextAttention', title: 'nextAttention' }]);
  assert.equal(p3.next.get('nextAttention'), null);

  // K20: non-Mac planReassign expands surviving specs so Ctrl+Alt+K / Mod+Ctrl+K / Mod+Alt+K
  // fully clears conflicts against a plain Mod+K command (findConflicts stays empty), while
  // keeping any non-conflicting secondary spec.
  for (const spec of ['Mod+Ctrl+K', 'Ctrl+Alt+K', 'Mod+Alt+K']) {
    const cmds = [{ id: 'plainMod', defaultSpecs: ['Mod+K'] }, { id: 'custom', defaultSpecs: [] }];
    const p = planReassign(cmds, new Map(), 'custom', spec, false);
    assert.deepEqual(p.conflicts, [{ id: 'plainMod', title: 'plainMod' }], `${spec} conflicts with plainMod`);
    assert.equal(p.next.get('plainMod'), null, `${spec} clears plainMod completely instead of leaving conflicting Mod+K`);
    assert.equal(findConflicts(cmds, p.next, false).size, 0, `${spec} leaves zero conflicts`);
  }
  {
    const cmds = [{ id: 'multi', defaultSpecs: ['Mod+K', 'Alt+L'] }, { id: 'custom', defaultSpecs: [] }];
    const p = planReassign(cmds, new Map(), 'custom', 'Mod+Ctrl+K', false);
    assert.deepEqual(p.conflicts, [{ id: 'multi', title: 'multi' }]);
    assert.equal(p.next.get('multi'), 'Alt+L', 'non-conflicting secondary spec survives');
    assert.equal(findConflicts(cmds, p.next, false).size, 0);
  }

  // End-to-end non-Mac dispatch with real commands.js:
  // 1) After planReassign yields plainMod to null, Ctrl+Alt+K fires custom and Ctrl+K no longer fires plainMod.
  // 2) Direct override of custom to Ctrl+Alt+K without clearing plainMod still suppresses plainMod's terminal alias.
  const winListeners = new Map();
  const window = {
    addEventListener(type, fn) {
      if (!winListeners.has(type)) winListeners.set(type, []);
      winListeners.get(type).push(fn);
    },
  };
  const loaded = await loadModule('commands.js', {
    stubs: {
      './util.js': { isMac: false },
      './ui.js': { dialogOpen: () => false, menuOpen: () => false, consumeDialogShortcut: () => false },
      './ime.js': { isImeOwned: () => false },
    },
    globals: { window },
  });
  const cmdMod = loaded.ns;
  const ran = [];
  cmdMod.register('plainMod', { title: 'Plain', key: 'Mod+K', run: () => ran.push('plainMod') });
  cmdMod.register('custom', { title: 'Custom', run: () => ran.push('custom') });
  cmdMod.installKeys();

  const capturedK = specFromEvent(ev('KeyK', { ctrlKey: true, altKey: true }), false);
  const plainAndCustom = [{ id: 'plainMod', defaultSpecs: ['Mod+K'] }, { id: 'custom', defaultSpecs: [] }];
  const plan = planReassign(plainAndCustom, new Map(), 'custom', capturedK, false);
  assert.deepEqual(plan.conflicts, [{ id: 'plainMod', title: 'plainMod' }]);
  assert.equal(plan.next.get('plainMod'), null);
  assert.equal(findConflicts(plainAndCustom, plan.next, false).size, 0);
  cmdMod.setOverrides(plan.next);

  const press = (code, mods) => {
    const e = { code, metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, target: { closest: () => null }, preventDefault() {}, stopPropagation() {}, ...mods };
    for (const fn of winListeners.get('keydown') || []) fn(e);
  };
  press('KeyK', { ctrlKey: true, altKey: true });
  assert.deepEqual(ran, ['custom'], 'Ctrl+Alt+K dispatches exclusively to custom, not hijacked by plainMod');
  press('KeyK', { ctrlKey: true });
  assert.deepEqual(ran, ['custom'], 'Ctrl+K no longer fires plainMod after planReassign yields it to null');

  ran.length = 0;
  cmdMod.setOverrides(new Map([['custom', capturedK]]));
  press('KeyK', { ctrlKey: true, altKey: true });
  assert.deepEqual(ran, ['custom'], 'commands.js suppresses plainMod terminal alias when custom directly owns Ctrl+Alt+K');
  press('KeyK', { ctrlKey: true });
  assert.deepEqual(ran, ['custom', 'plainMod'], 'Ctrl+K still dispatches to plainMod when plainMod is not yielded');
});

// ---------- B37: agent-insight.js ----------

test('B37: restartKeepSession binds apiFor(hostID), guards cross-host races, and preserves surviving shell panes', async () => {
  let activeHost = 'host-a';
  let activeWs = 'ws-1';
  const bus = makeBus();
  const app = {
    get wsId() { return activeWs; },
    agentsByWs: new Map([['ws-1', [{ run: 'r1', ws: 'ws-1', terminal: 't1', title: 'Alpha', hostID: 'host-a' }]]]),
  };
  const calls = [];
  const toasts = [];
  const swapped = [];
  const adopted = [];
  const banners = [];
  let confirmCalls = 0;
  let confirmResult = () => Promise.resolve(true);
  let agentReq = () => Promise.resolve({ id: 'r1', resumable: true });
  let profilesReq = () => Promise.resolve([]);
  let restartReq = () => Promise.resolve({ old: 't1', terminal: { id: 't2', ws: 'ws-1' } });
  let paneMock = { id: 't1', agent: { run: 'r1' }, showBanner: (msg) => banners.push(msg) };
  let swapReturn = true;
  let agentsChanged = 0;
  bus.on('agents-changed', () => { agentsChanged++; });

  const loaded = await loadModule('agent-insight.js', {
    stubs: {
      './util.js': { h: () => ({}), icon: () => ({}), bus },
      './api.js': {
        apiFor: (hostID) => ({
          agent: (run) => { calls.push(['agent', hostID, run]); return agentReq(hostID, run); },
          profiles: () => { calls.push(['profiles', hostID]); return profilesReq(hostID); },
          restartAgent: (run, body) => { calls.push(['restart', hostID, run, body]); return restartReq(hostID, run, body); },
        }),
      },
      './state.js': {
        app,
        focusRef: () => ({ hostID: activeHost, wsID: activeWs }),
        stillFocused: (ref) => ref.hostID === activeHost && ref.wsID === activeWs,
      },
      './ui.js': {
        toast: (...a) => toasts.push(['toast', ...a]),
        confirmDialog: () => { confirmCalls++; return confirmResult(); },
        toastError: (...a) => toasts.push(['err', ...a]),
      },
      './clipboard.js': { copyText: async () => true },
      './session-markdown.js': { renderMarkdown: () => null },
      './agents.js': { sessionNotices: [], memberResults: [], memberExtras: [], memberOrder: [], memberGroups: [], saidNode: () => null, foldText: () => null },
      './terminals.js': {
        paneOf: (id, hostID) => { calls.push(['paneOf', hostID, id]); return paneMock; },
        focusTerminal: () => true,
        swapTerminal: (oldId, info) => { swapped.push([oldId, info]); return swapReturn; },
        adoptTerminal: (info, opts) => { adopted.push([info, opts]); },
        defaultSize: () => ({ cols: 80, rows: 24 }),
      },
      './delivery.js': { draftInsert: () => true },
      './time-text.js': { whenText: () => '' },
      './restart.js': { restartAgent: () => {} },
      './agent-insight-model.js': {
        HOOK_FAILURE_TEXT: 'hookfail', RESTART_LABEL: '重启',
        hookFailureTitle: () => '', restartBlock: () => '', foldResult: () => ({ text: '', hidden: 0 }),
        resultQuote: () => '', workflowLine: () => ({}), runningWorkflows: () => [],
        orderWorkflowMembers: (r) => r, workflowGroup: () => null,
      },
    },
  });
  const { restartKeepSession } = loaded.ns;

  // Case 1: Host switch during Promise.all([agent, profiles]) -> no confirmDialog, no restartAgent on host-b.
  const d1 = deferred();
  agentReq = () => d1.promise;
  const p1 = restartKeepSession('r1');
  activeHost = 'host-b';
  d1.resolve({ id: 'r1' });
  assert.equal(await p1, false);
  assert.equal(confirmCalls, 0, 'confirmDialog must not open on host-b');
  assert.deepEqual(calls.filter((c) => c[0] === 'restart'), []);

  // Case 2: Host switch while restartAgent is in flight -> calls host-a, never swaps/adopts/toasts on host-b.
  activeHost = 'host-a';
  calls.length = 0; toasts.length = 0; swapped.length = 0; adopted.length = 0; banners.length = 0; agentsChanged = 0;
  agentReq = () => Promise.resolve({ id: 'r1' });
  const d2 = deferred();
  restartReq = () => d2.promise;
  const p2 = restartKeepSession('r1');
  await flush();
  assert.deepEqual(calls.find((c) => c[0] === 'restart')?.slice(0, 3), ['restart', 'host-a', 'r1']);
  activeHost = 'host-b';
  d2.resolve({ old: 't1', terminal: { id: 't2', ws: 'ws-1' } });
  assert.equal(await p2, true);
  assert.deepEqual(swapped, [], 'must not swap foreign terminal on host-b');
  assert.deepEqual(adopted, [], 'must not adopt host-a terminal into host-b');
  assert.equal(agentsChanged, 0, 'must not emit agents-changed on host-b');
  assert.deepEqual(toasts, [], 'must not show success toast on host-b');
  assert.equal(banners.at(-1), null, 'clears banner after focus leaves');

  // Case 3: Surviving shell pane (result.old empty) -> does not call swapTerminal; adopts new terminal with hostID stamped.
  activeHost = 'host-a';
  calls.length = 0; toasts.length = 0; swapped.length = 0; adopted.length = 0; banners.length = 0;
  restartReq = () => Promise.resolve({ old: '', terminal: { id: 't3', ws: 'ws-1' } });
  assert.equal(await restartKeepSession('r1'), true);
  assert.deepEqual(swapped, [], 'must not destroy surviving shell pane when result.old is empty');
  assert.equal(adopted.length, 1);
  assert.deepEqual(plain(adopted[0][0]), { id: 't3', ws: 'ws-1', hostID: 'host-a' });
  assert.equal(banners.at(-1), null, 'clears banner when not swapped');

  // Case 4: Host switch while restartAgent rejects -> clears banner silently with zero error toast on host-b.
  activeHost = 'host-a';
  calls.length = 0; toasts.length = 0; banners.length = 0;
  const d3 = deferred();
  restartReq = () => d3.promise;
  const p3 = restartKeepSession('r1');
  await flush();
  activeHost = 'host-b';
  d3.reject(new Error('host-a restart failed'));
  assert.equal(await p3, false);
  assert.deepEqual(toasts, [], 'must not toast host-a failure on host-b');
  assert.equal(banners.at(-1), null, 'clears banner on failure');

  // Case 5: Foreign card whose hostID !== activeHost is rejected immediately.
  activeHost = 'host-b';
  calls.length = 0;
  assert.equal(await restartKeepSession('r1'), false);
  assert.deepEqual(calls, []);
});

// ---------- B38: hosts.js ----------

test('B38: stale in-flight loadCatalog is cancelled on reconnect, manual retry, and host focus without poisoning state', async () => {
  let activeHost = 'self';
  const bus = makeBus();
  const winListeners = new Map();
  let timerSeq = 0;
  const timers = new Map();
  const storage = new Map();
  const projectCalls = [];
  const signals = [];
  let catalogRequests = [];

  const loaded = await loadModule('hosts.js', {
    stubs: {
      './util.js': { bus, store: { get: (k, d) => (storage.has(k) ? storage.get(k) : d), set: (k, v) => storage.set(k, v) } },
      './api.js': {
        apiFor: (hostID) => ({
          projects: (opts) => {
            const d = deferred();
            projectCalls.push({ hostID, opts, d });
            if (opts?.signal) signals.push(opts.signal);
            catalogRequests.push({ hostID, d });
            return d.promise;
          },
          workspaces: () => Promise.resolve([]),
        }),
      },
      './bridge.js': { post: () => true, inNativeShell: () => true },
      './host-client.js': {
        activeHostID: () => activeHost,
        pageHostID: () => 'self',
        discoverHosts: async () => [
          { id: 'self', name: '本地', kind: 'local', state: 'online' },
          { id: 'remote-1', name: '远程一', kind: 'remote', state: 'online' },
        ],
        HostDirectory: class { constructor(list) { this._list = list || []; } list() { return this._list; } },
        setHostDirectory: () => {},
      },
      './host-storage.js': { storageSlot: (k, id) => `${k}.${id}` },
      './link.js': { setHostGate: () => {} },
      './host-auth.js': { markAuthFailed: () => {} },
      './native-layout.js': { forgetHostStorage: () => {} },
    },
    globals: {
      window: {
        loomNative: {},
        addEventListener(ev, fn) {
          if (!winListeners.has(ev)) winListeners.set(ev, []);
          winListeners.get(ev).push(fn);
        },
      },
      document: { visibilityState: 'visible', addEventListener() {} },
      localStorage: { removeItem: (k) => storage.delete(k) },
      setTimeout: (fn, ms) => { const id = ++timerSeq; timers.set(id, { fn, ms }); return id; },
      clearTimeout: (id) => { timers.delete(id); },
      setInterval: () => 1,
      clearInterval: () => {},
    },
  });
  const hosts = loaded.ns;
  const native = (detail) => { for (const fn of winListeners.get('loom:native') || []) fn({ detail }); };

  await hosts.initHosts({ router: true });
  assert.equal(projectCalls.length, 1, 'initial online remote-1 starts loadCatalog #1');
  const req1 = projectCalls[0];

  // Scenario 1: remote-1 drops offline, then comes back online while req1 is still hung.
  native({
    type: 'hosts',
    hosts: [
      { id: 'self', name: '本地', kind: 'local', state: 'online' },
      { id: 'remote-1', name: '远程一', kind: 'remote', state: 'offline' },
    ],
  });
  assert.equal(signals[0].aborted, true, 'going offline aborts in-flight catalog load');
  native({
    type: 'hosts',
    hosts: [
      { id: 'self', name: '本地', kind: 'local', state: 'online' },
      { id: 'remote-1', name: '远程一', kind: 'remote', state: 'online' },
    ],
  });
  assert.equal(projectCalls.length, 2, 'post-reconnect loadCatalog #2 is NOT blocked by stale hung req1');
  const req2 = projectCalls[1];

  // Stale req1 finally rejects -> must NOT write stale issue or schedule retry timer.
  req1.d.reject(new Error('half-dead tunnel timeout'));
  await flush();
  assert.equal(hosts.catalogIssue('remote-1'), null, 'stale rejection does not poison newly online host');

  // Scenario 2: Manual retryCatalog while req2 is hung aborts req2 and starts req3 immediately.
  const retryPromise = hosts.retryCatalog('remote-1');
  assert.equal(signals[1].aborted, true, 'manual retry aborts stalled req2');
  assert.equal(projectCalls.length, 3, 'manual retry starts req3 immediately');
  const req3 = projectCalls[2];
  req2.d.reject(new Error('stalled req2'));
  await flush();
  assert.equal(hosts.catalogIssue('remote-1'), null, 'superseded req2 rejection ignored');
  req3.d.resolve([{ id: 'p1', name: 'Repo' }]);
  assert.equal(await retryPromise, true);
  assert.equal(hosts.catalogOf('remote-1').projects.length, 1);

  // Scenario 3: Focusing remote-1 cancels an in-flight background loadCatalog and ignores its late rejection.
  const bgLoad = hosts.loadCatalog('remote-1');
  assert.equal(projectCalls.length, 4);
  const req4 = projectCalls[3];
  activeHost = 'remote-1';
  bus.emit('host', 'remote-1');
  assert.equal(signals[3].aborted, true, 'focusing host aborts background catalog load');
  req4.d.reject(new Error('late background failure'));
  assert.equal(await bgLoad, false);
  assert.equal(hosts.catalogIssue('remote-1'), null, 'late rejection after focus never poisons focused host');
});

test('K17: createApi().projects({ signal }) and workspaces({ signal }) forward AbortSignal and bypass dedupeRead', async () => {
  const { createApi } = await import('../../js/api.js');
  for (const [method, expectedPath] of [['projects', '/api/projects'], ['workspaces', '/api/workspaces']]) {
    const calls = [];
    const api = createApi({
      hostID: `k17-${method}-host`,
      fetch(reqPath, init) {
        const d = deferred();
        const rec = { reqPath, signal: init.signal, d };
        calls.push(rec);
        init.signal?.addEventListener('abort', () => {
          d.reject(Object.assign(new Error('Aborted'), { name: 'AbortError' }));
        });
        return d.promise;
      },
    });
    const okJson = (payload) => ({
      ok: true,
      status: 200,
      headers: new Map(),
      text: async () => JSON.stringify(payload),
    });

    const ctl1 = new AbortController();
    const p1 = api[method]({ signal: ctl1.signal });
    assert.equal(calls.length, 1);
    assert.equal(calls[0].reqPath, expectedPath);
    assert.equal(calls[0].signal.aborted, false);

    // Retry with a second AbortController issues a fresh fetch rather than sharing p1 via dedupeRead.
    const ctl2 = new AbortController();
    const p2 = api[method]({ signal: ctl2.signal });
    assert.equal(calls.length, 2, `${method}: signal retry bypasses dedupeRead`);

    // Subsequent no-signal read (e.g. main.js host focus) ALSO issues a fresh fetch (p1 did not poison dedupeRead).
    const p3 = api[method]();
    assert.equal(calls.length, 3, `${method}: no-signal read is not poisoned by in-flight signalled fetch`);

    // Aborting ctl1 aborts underlying fetch #1 immediately without affecting #2 or #3.
    ctl1.abort();
    assert.equal(calls[0].signal.aborted, true, `${method}: AbortSignal propagated to hostClient.fetch`);
    assert.equal(calls[1].signal.aborted, false);
    assert.equal(calls[2].signal.aborted, false);
    await assert.rejects(p1, { name: 'AbortError' });

    calls[1].d.resolve(okJson([{ id: 'retry' }]));
    calls[2].d.resolve(okJson([{ id: 'focused' }]));
    assert.deepEqual(await p2, [{ id: 'retry' }]);
    assert.deepEqual(await p3, [{ id: 'focused' }]);
  }
});

// ---------- B39: events.js ----------

test('B39: sendFeed/feedIsOpen honor per-feed error states; background unsubscribe and retired bus exports do not leak', () => {
  let focused = 'host-a';
  const host = (ref) => (typeof ref === 'string' ? { hostID: ref } : ref);
  const bus = makeBus();
  const win = makeBus();
  const p = pageEvents([], {
    globals: {
      bus,
      window: { addEventListener: win.on, removeEventListener: win.off },
      activeClient: () => host(focused),
      activeHostID: () => focused,
      clientFor: host,
    },
  });

  // Part 1: Per-feed error states on an open socket reject sendFeed and report feedIsOpen=false.
  p.subscribeFeed('ui', 'w1', {}, { onState() {}, onData() {} });
  p.subscribeFeed('watch', 'w1', {}, { onState() {}, onData() {} });
  p.sock().up();
  assert.equal(p.feedIsOpen('ui'), true);
  assert.equal(p.sendFeed('ui', { type: 'ping' }), true);

  p.sock().sent.length = 0;
  p.fail('ui', 'w1', 'overflow', '跟不上'); // -> 'retry'
  assert.equal(p.feedIsOpen('ui'), false, 'retry state is not open');
  assert.equal(p.sendFeed('ui', { type: 'dropped' }), false, 'sendFeed rejects during retry');
  assert.deepEqual(p.sock().sent, [], 'no frame transmitted into dead feed');
  assert.equal(p.feedIsOpen('watch'), true, 'healthy sibling feed stays open');

  // Exhaust retry cycle -> still false.
  p.advance(1000);
  assert.equal(p.feedIsOpen('ui'), true, 'resubscribed feed becomes open again');
  p.fail('ui', 'w1', 'overflow'); p.advance(2000);
  p.fail('ui', 'w1', 'overflow'); // -> 'exhausted'
  assert.equal(p.feedIsOpen('ui'), false, 'exhausted feed is not open');
  assert.equal(p.sendFeed('ui', { type: 'dropped' }), false);

  // Refused / unavailable states -> false.
  p.fail('watch', 'w1', 'unavailable', 'inotify 耗尽');
  assert.equal(p.feedIsOpen('watch'), false);
  assert.equal(p.sendFeed('watch', { type: 'dropped' }), false);
  p.subscribeFeed('bridge', 'w1', {}, { onState() {}, onData() {} });
  p.fail('bridge', 'w1', 'forbidden', '无权限');
  assert.equal(p.feedIsOpen('bridge'), false);
  assert.equal(p.sendFeed('bridge', { type: 'dropped' }), false);

  // Part 2: Background host unsubscribe retires socket and listeners when feeds reach 0.
  const bgFeed = p.subscribeFeed('agents', '', {}, { client: host('host-b'), onState() {}, onData() {} });
  const bgSock = p.sock();
  bgSock.up();
  assert.equal(p.hostBuses.has('host-b'), true);
  assert.equal(bus.count('manual-reconnect'), 2);
  assert.equal(win.count('pageshow'), 2);

  p.unsubscribeFeed('agents', bgFeed);
  assert.equal(bgSock.sent.at(-1).type, 'unsubscribe', 'sent unsubscribe before closing background socket');
  assert.equal(bgSock.closed, true, 'closed empty background host socket');
  assert.equal(p.hostBuses.has('host-b'), false, 'removed empty background host bus');
  assert.equal(bus.count('manual-reconnect'), 1, 'released background manual-reconnect listener');
  assert.equal(win.count('pageshow'), 1, 'released background pageshow listener');

  // Part 3: Non-subscribing bus exports after retireEvents(activeHost) never resurrect the bus or leak listeners.
  p.retireEvents('host-a');
  assert.equal(p.hostBuses.has('host-a'), false);
  assert.equal(bus.count('manual-reconnect'), 0);
  assert.equal(win.count('pageshow'), 0);

  // activeHostID() is STILL 'host-a' during async focus transition.
  assert.equal(p.sendFeed('ui', { type: 'late' }), false);
  assert.equal(p.feedIsOpen('ui'), false);
  assert.equal(p.resubscribeFeed('ui'), false);
  assert.deepEqual(plain(p.eventsInfo()), { open: false, state: 'idle', feeds: [] });
  assert.equal(p.hostBuses.has('host-a'), false, 'retired bus must not be resurrected');
  assert.equal(bus.count('manual-reconnect'), 0, 'no leaked manual-reconnect listener');
  assert.equal(win.count('pageshow'), 0, 'no leaked pageshow listener');
});

// ---------- B40: sessions.js ----------

test('B40: 409 already-running in another workspace switches cleanly and opens pane with zero mismatch toasts', async () => {
  const { beginNavigation, navigationIntent } = await import('../../js/navigation.js');
  async function createSessionsEnv({ resumeErr, terminalInfo, switchMode = 'immediate', workspaces = [{ id: 'wsA' }, { id: 'wsB' }], agentsByWs = null } = {}) {
    let activeHost = 'host-a';
    const app = { wsId: 'wsB', workspaces, agentsByWs };
    const bus = makeBus();
    const opened = [];
    const adopted = [];
    const termLookups = [];
    let pendingSwitch = null;

    bus.on('open-in-workspace', async ({ ws, ctx, then }) => {
      beginNavigation();
      app.wsId = ws;
      bus.emit('workspace');
      if (switchMode === 'deferred') {
        pendingSwitch = deferred();
        await pendingSwitch.promise;
      }
      if (app.wsId === ws) await then?.();
    });

    const loaded = await loadModule('sessions.js', {
      stubs: {
        './util.js': { bus },
        './api.js': {
          apiFor: (hostID) => ({
            resumeCheck: async () => ({ leader: false }),
            resumeSession: async () => { throw resumeErr; },
            forkSession: async () => ({ id: 'forked' }),
            terminal: async (id) => {
              termLookups.push([hostID, id]);
              return typeof terminalInfo === 'function' ? terminalInfo(id) : terminalInfo;
            },
          }),
        },
        './state.js': {
          app,
          focusRef: () => ({ hostID: activeHost, wsID: app.wsId }),
          stillFocused: (ref) => ref.hostID === activeHost && ref.wsID === app.wsId,
        },
        './terminals.js': {
          adoptTerminal: (info, opts) => { adopted.push([info, opts]); return { key: `terminal:${info.id}` }; },
          revealPane: () => {},
          openTerminal: async (id, opts) => {
            opened.push({ id, hostID: opts.hostID, ws: opts.ws, intentOk: opts.intent ? opts.intent() : true });
            return opts.ws === 'wsA' && app.wsId === 'wsA' && (!opts.intent || opts.intent());
          },
          paneOf: () => null,
          placePaneTabBefore: () => {},
          codexContextDialog: async () => ({}),
        },
        './session-drop-model.js': { sessionDropPlacement: () => ({}) },
        './session-vault.js': { openSessionVault: () => {} },
        './agent-history.js': { openAgentHistory: () => {} },
        './navigation.js': { beginNavigation, navigationIntent },
      },
    });
    return {
      launch: loaded.ns.launchNativeSession,
      app, bus, opened, adopted, termLookups,
      setHost: (h) => { activeHost = h; bus.emit('host', h); },
      finishSwitch: () => pendingSwitch?.resolve(),
    };
  }

  // Case 1: Server 409 without terminalWS -> queries terminal(id), discovers wsA, switches to wsA, opens termA cleanly.
  const err1 = Object.assign(new Error('这个会话已在 Argo 的某个终端里打开'), { status: 409, body: { terminal: 'termA' } });
  const e1 = await createSessionsEnv({
    resumeErr: err1,
    terminalInfo: { id: 'termA', ws: 'wsA', context: 'root:/repoA', alive: true },
  });
  const r1 = await e1.launch({ id: 's1', engine: 'claude', context: 'root:/repoB' }, 'resume', 'wsB', { newTab: true });
  assert.equal(r1, 'running');
  assert.equal(e1.app.wsId, 'wsA');
  assert.deepEqual(e1.termLookups, [['host-a', 'termA']]);
  assert.deepEqual(e1.opened, [{ id: 'termA', hostID: 'host-a', ws: 'wsA', intentOk: true }], 'never called openTerminal with wrong workspace wsB');

  // Case 2: Server 409 with terminalWS -> switches directly without redundant terminal(id) lookup.
  const err2 = Object.assign(new Error('already running'), { status: 409, body: { terminal: 'termA', terminalWS: 'wsA' } });
  const e2 = await createSessionsEnv({ resumeErr: err2 });
  const r2 = await e2.launch({ id: 's1', engine: 'claude' }, 'resume', 'wsB', { newTab: true });
  assert.equal(r2, 'running');
  assert.deepEqual(e2.termLookups, []);
  assert.deepEqual(e2.opened, [{ id: 'termA', hostID: 'host-a', ws: 'wsA', intentOk: true }]);

  // Case 3: Navigation cancellation during cross-workspace switch settles immediately as 'stale' without hanging.
  const e3 = await createSessionsEnv({
    resumeErr: err2,
    switchMode: 'deferred',
    workspaces: [{ id: 'wsA' }, { id: 'wsB' }, { id: 'wsC' }],
  });
  const pending = e3.launch({ id: 's1', engine: 'claude' }, 'resume', 'wsB', { newTab: true });
  await flush();
  assert.equal(e3.app.wsId, 'wsA');
  // User navigates to wsC before wsA finishes loading.
  beginNavigation();
  e3.app.wsId = 'wsC';
  e3.bus.emit('workspace');
  assert.equal(await pending, 'stale', 'resolves immediately as stale when user leaves target workspace');
  e3.finishSwitch();
  await flush();
  assert.deepEqual(e3.opened, [], 'cancelled jump never opens termA');

  // Case 4: Target workspace absent from app.workspaces -> re-throws original 409 without calling openTerminal with wrong ws.
  const e4 = await createSessionsEnv({
    resumeErr: err2,
    workspaces: [{ id: 'wsB' }],
  });
  await assert.rejects(() => e4.launch({ id: 's1', engine: 'claude' }, 'resume', 'wsB', { newTab: true }), /already running/);
  assert.deepEqual(e4.opened, [], 'must not trigger wrong-workspace warning toast');

  // Case 5: Server 409 without terminalWS when agentsByWs already knows termA belongs to wsA -> skips extra terminal(id) lookup.
  const e5 = await createSessionsEnv({
    resumeErr: err1,
    agentsByWs: new Map([['wsA', [{ run: 'runA', ws: 'wsA', terminal: 'termA', context: 'root:/repoA' }]]]),
  });
  const r5 = await e5.launch({ id: 's1', engine: 'claude' }, 'resume', 'wsB', { newTab: true });
  assert.equal(r5, 'running');
  assert.deepEqual(e5.termLookups, []);
  assert.deepEqual(e5.opened, [{ id: 'termA', hostID: 'host-a', ws: 'wsA', intentOk: true }]);
});
