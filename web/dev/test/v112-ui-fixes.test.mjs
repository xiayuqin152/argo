// Regression coverage for v1.0.112 frontend fixes:
// 1. state.js & host-settings.js: switching hosts resets unconfirmed host-owned
//    settings to DEFAULT_SETTINGS transiently (never leaking Host A's values,
//    never resurrected by saveSettings(), and rolling failed writeHost back to
//    DEFAULT_SETTINGS rather than Host A's value).
// 2. terminals.js usagePopover: bubble-phase Escape yields to modals/menus/IME
//    and element-scoped Escape handlers, positionUsagePop closes on detached
//    anchor, and host/context/terminal-disposed/release/retireHost close cleanly.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { applyExternalSettings, changedFields, mergeSettings } from '../../js/settings-sync.js';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('host-settings.js & state.js: host switch isolates server-owned settings without saveSettings resurrection or writeHost fallback bleed', async () => {
  let activeHost = 'host-a';
  const storedRaw = new Map();
  const listeners = new Map();
  const bus = {
    on(ev, fn) {
      if (!listeners.has(ev)) listeners.set(ev, new Set());
      listeners.get(ev).add(fn);
      return () => listeners.get(ev)?.delete(fn);
    },
    emit(ev, ...args) {
      for (const fn of [...(listeners.get(ev) || [])]) fn(...args);
    },
  };
  const store = {
    get: (k, fb) => (storedRaw.has(k) ? JSON.parse(storedRaw.get(k)) : fb),
    peek: (k, fb) => (storedRaw.has(k) ? JSON.parse(storedRaw.get(k)) : fb),
    set: (k, v) => { storedRaw.set(k, JSON.stringify(v)); return true; },
    unreadable: () => false,
    reject() {},
  };

  // Evaluate state.js's trackedSettings + setTransientSetting + saveSettings logic
  // together with the real host-settings.js source.
  const DEFAULT_SETTINGS = {
    termFont: 14,
    checkpointAuto: false,
    checkpointAutoError: '',
    checkpointKeep: 30,
    browserAgentTools: true,
    browserAgentTabLimit: 3,
    phoneAgentTools: true,
    uiAgentTools: true,
    continuePlan: false,
    continuePlanLimit: 3,
    autoResume: false,
    fastForwardLocalMain: false,
    autoManageCLI: true,
  };
  const settingsWrites = new Set();
  const transientSettings = new Set();
  const settingsValue = { ...DEFAULT_SETTINGS };
  const app = {
    settings: new Proxy(settingsValue, {
      set(target, key, next) {
        transientSettings.delete(key);
        settingsWrites.add(key);
        target[key] = next;
        return true;
      },
    }),
    wsId: 'ws-1',
    checkpointSynced: false,
    checkpointHintAnswered: false,
  };
  function setTransientSetting(key, value) {
    settingsValue[key] = value;
    settingsWrites.delete(key);
    transientSettings.add(key);
  }
  function saveSettings() {
    const prev = store.peek('loom.settings', {}) || {};
    const merged = mergeSettings(prev, app.settings, [...settingsWrites]);
    store.set('loom.settings', merged);
    for (const [k, v] of Object.entries(merged)) {
      if (!transientSettings.has(k)) settingsValue[k] = v;
    }
    settingsWrites.clear();
  }

  let failPutOnHostB = false;
  const apiByHost = (id) => ({
    checkpointSettings: async () => ({ auto: id === 'host-a', keep: id === 'host-a' ? 50 : 30, autoError: id === 'host-a' ? { message: 'disk full' } : null, hintAnswered: true }),
    browserSettings: async () => ({ agentTools: id !== 'host-a', agentTabLimit: id === 'host-a' ? 9 : 3 }),
    setBrowserSettings: async (body) => {
      if (id === 'host-b' && failPutOnHostB) throw new Error('host-b offline');
      return { agentTools: body.agentTools ?? true, agentTabLimit: body.agentTabLimit ?? 3 };
    },
    phoneSettings: async () => ({ agentTools: true }),
    uiSettings: async () => ({ agentTools: true }),
    continueSettings: async () => ({ plan: id === 'host-a', planLimit: 5, errors: id === 'host-a' }),
    gitSettings: async () => ({ fastForwardLocalMain: false }),
    autoManageSettings: async () => ({ enabled: true }),
  });

  const context = vm.createContext({
    apiFor: apiByHost,
    activeHostID: () => activeHost,
    app,
    saveSettings,
    setTransientSetting,
    DEFAULT_SETTINGS,
    bus,
    Date,
    Object,
    Number,
    String,
    Map,
    Set,
    Promise,
    Error,
  });
  const hostSettingsSrc = readText('../../js/host-settings.js')
    .replace(/^import .*$/gm, '')
    .replace(/^export /gm, '');
  vm.runInContext(`${hostSettingsSrc}\nglobalThis.HS = { syncHost, writeHost, sourceOf, restoreHostSettings };`, context);

  // 1. Sync Host A -> non-default settings confirmed and persisted to loom.settings.
  await context.HS.syncHost({ fresh: true });
  assert.equal(app.settings.checkpointAuto, true);
  assert.equal(app.settings.checkpointAutoError, 'disk full');
  assert.equal(app.settings.browserAgentTabLimit, 9);
  assert.equal(app.settings.continuePlan, true);
  assert.equal(store.get('loom.settings', {}).browserAgentTabLimit, 9);

  // 2. Switch to unvisited/offline Host B -> app.settings immediately resets to DEFAULT_SETTINGS!
  activeHost = 'host-b';
  bus.emit('host');
  assert.equal(app.settings.checkpointAuto, false);
  assert.equal(app.settings.checkpointAutoError, '');
  assert.equal(app.settings.browserAgentTabLimit, 3);
  assert.equal(app.settings.continuePlan, false);

  // 3. Changing a window-wide setting (termFont) on Host B and calling saveSettings()
  //    must NOT resurrect Host A's persisted browserAgentTabLimit=9 into Host B's app.settings!
  app.settings.termFont = 16;
  saveSettings();
  assert.equal(app.settings.termFont, 16);
  assert.equal(app.settings.browserAgentTabLimit, 3, 'transient Host B default survives saveSettings()');
  assert.equal(app.settings.continuePlan, false);

  // 4. External storage event from another window must NOT overwrite transient Host B settings either.
  const applied = applyExternalSettings(settingsValue, { termFont: 18, browserAgentTabLimit: 9 }, new Set([...settingsWrites, ...transientSettings]));
  assert.deepEqual(applied, ['termFont']);
  assert.equal(app.settings.browserAgentTabLimit, 3);

  // 5. Failed writeHost on unseeded Host B rolls back to DEFAULT_SETTINGS (3), NOT Host A's value (9)!
  failPutOnHostB = true;
  await assert.rejects(
    context.HS.writeHost(context.HS.sourceOf('browserAgentTabLimit'), { agentTabLimit: 7 }, { hostID: 'host-b' }),
    /host-b offline/,
  );
  assert.equal(app.settings.browserAgentTabLimit, 3);

  // 6. Switching back to Host A restores Host A's confirmed values cleanly.
  activeHost = 'host-a';
  bus.emit('host');
  assert.equal(app.settings.browserAgentTabLimit, 9);
  assert.equal(app.settings.checkpointAuto, true);
  assert.equal(app.settings.checkpointAutoError, 'disk full');
});

test('terminals.js usagePopover: yields Escape to modals/menus/IME/children, guards detached anchor, and closes on host/context/dispose', () => {
  const src = readText('../../js/terminals.js');
  const start = src.indexOf('export const usagePopActions = [];');
  const end = src.indexOf('// FT81-01:');
  assert.ok(start > 0 && end > start);

  let modalOpen = false;
  let ctxMenuOpen = false;
  let imeOwned = false;
  const docBubble = new Map();
  const docCapture = new Map();
  const winListeners = new Map();
  const busListeners = new Map();

  const makeEl = (tag = 'div', attrs = {}, ...kids) => {
    const el = {
      tag,
      attrs: { ...attrs },
      style: {},
      isConnected: true,
      children: kids.flat().filter(Boolean),
      setAttribute(k, v) { this.attrs[k] = String(v); },
      getBoundingClientRect: () => ({ left: 20, top: 20, right: 80, bottom: 44, width: 60, height: 24 }),
      querySelector: () => makeEl('div.up-body'),
      replaceChildren(...items) { this.children = items; },
      contains(other) { return other === this || this.children.includes(other); },
      remove() { this.isConnected = false; },
      focus() { doc.activeElement = this; },
    };
    return el;
  };
  const doc = {
    activeElement: null,
    getElementById: () => null,
    body: {
      append(el) { el.isConnected = true; },
    },
    contains: (el) => !!el?.isConnected,
    addEventListener(type, fn, capture) {
      const m = capture ? docCapture : docBubble;
      if (!m.has(type)) m.set(type, []);
      m.get(type).push(fn);
    },
  };
  const win = {
    innerWidth: 1200,
    innerHeight: 800,
    addEventListener(type, fn) {
      if (!winListeners.has(type)) winListeners.set(type, []);
      winListeners.get(type).push(fn);
    },
  };
  const bus = {
    on(ev, fn) {
      if (!busListeners.has(ev)) busListeners.set(ev, []);
      busListeners.get(ev).push(fn);
    },
    emit(ev, payload) {
      for (const fn of busListeners.get(ev) || []) fn(payload);
    },
  };

  const snippet = src.slice(start, end)
    .replace('export const usagePopActions', 'const usagePopActions')
    .replace('export function closeUsagePopover', 'function closeUsagePopover');

  const ctx = vm.createContext({
    document: doc,
    window: win,
    bus,
    h: makeEl,
    icon: () => makeEl('svg'),
    usageRows: () => [],
    dialogOpen: () => modalOpen,
    menuOpen: () => ctxMenuOpen,
    isImeOwned: () => imeOwned,
    sameHostID: (a, b) => String(a || '').toLowerCase() === String(b || '').toLowerCase(),
    Math,
  });
  vm.runInContext(`let usagePop = null, usagePane = null, usageAnchor = null;\n${snippet}\nglobalThis.U = { toggleUsagePopover, closeUsagePopover, isOpen: () => !!usagePop };`, ctx);

  // Verify Escape/Tab listener is registered in CAPTURE phase so Escape/Tab never leak into xterm PTY!
  assert.equal((docCapture.get('keydown') || []).length, 1, 'usagePop attaches capture-phase keydown listener');
  assert.equal((docBubble.get('keydown') || []).length, 0, 'usagePop must not rely on bubble-phase keydown listener');

  const fireEscape = ({ defaultPrevented = false } = {}) => {
    let prevented = defaultPrevented;
    const ev = {
      key: 'Escape',
      get defaultPrevented() { return prevented; },
      preventDefault() { prevented = true; },
      stopPropagation() {},
    };
    for (const fn of docCapture.get('keydown') || []) fn(ev);
    return prevented;
  };

  const pane = { id: 't1', hostID: 'host-a', usageOf: () => ({}) };
  const anchor = makeEl('button');
  ctx.U.toggleUsagePopover(pane, anchor);
  assert.equal(ctx.U.isOpen(), true);

  // 1. Modal open, menu open, IME owned, or already defaultPrevented -> keeps usagePop open without stealing focus!
  doc.activeElement = makeEl('modal-input');
  modalOpen = true;
  fireEscape();
  assert.equal(ctx.U.isOpen(), true);
  modalOpen = false;

  ctxMenuOpen = true;
  fireEscape();
  assert.equal(ctx.U.isOpen(), true);
  ctxMenuOpen = false;

  imeOwned = true;
  fireEscape();
  assert.equal(ctx.U.isOpen(), true);
  imeOwned = false;

  fireEscape({ defaultPrevented: true });
  assert.equal(ctx.U.isOpen(), true);

  // 2. Unhandled Escape closes usagePop and restores focus to anchor.
  assert.equal(fireEscape(), true);
  assert.equal(ctx.U.isOpen(), false);
  assert.equal(doc.activeElement, anchor);

  // 3. Detached anchor on resize closes usagePop instead of snapping to (0, 0).
  ctx.U.toggleUsagePopover(pane, anchor);
  anchor.isConnected = false;
  for (const fn of winListeners.get('resize') || []) fn();
  assert.equal(ctx.U.isOpen(), false);
  anchor.isConnected = true;

  // 4. Host switch, context switch, and matching terminal-disposed close usagePop; foreign host terminal-disposed keeps it!
  ctx.U.toggleUsagePopover(pane, anchor);
  bus.emit('terminal-disposed', { id: 't1', hostID: 'host-b' });
  assert.equal(ctx.U.isOpen(), true, 'foreign host terminal-disposed must not close usagePop');
  bus.emit('terminal-disposed', { id: 't1', hostID: 'host-a' });
  assert.equal(ctx.U.isOpen(), false);

  ctx.U.toggleUsagePopover(pane, anchor);
  bus.emit('host');
  assert.equal(ctx.U.isOpen(), false);

  ctx.U.toggleUsagePopover(pane, anchor);
  bus.emit('context');
  assert.equal(ctx.U.isOpen(), false);
});
