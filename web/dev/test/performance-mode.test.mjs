// Unified Performance Mode (high default | eco) tests across model, state,
// config transfer, TermPool/WebGL live switching, VS Code unload/cap switching,
// Quick Open cache pruning, Settings UI, sidebar style sync, and Mac NativeBridge sync.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import {
  PERFORMANCE_MODES, DEFAULT_PERFORMANCE_MODE, PERFORMANCE_MODE_LABELS,
  validPerformanceMode, normalizePerformanceMode, performanceProfile,
} from '../../js/performance-model.js';
import { planUnload, nextUnloadAt, EDITOR_UNLOAD, editorUnloadPolicy } from '../../js/editor-unload-model.js';
import { TermPool, DEFAULT_MAX, termPoolMax, pressureBudget, webglPressureBudget } from '../../js/termpool.js';
import { MAX_EDITOR_TABS, MAX_EDITOR_FRAMES, editorLimits } from '../../js/layout-model.js';
import * as transfer from '../../js/config-transfer-model.js';
import { SIDEBAR_STYLE_KEY } from '../../js/sidebar-model.js';
import {
  El, all, app, bus, settings, control, openPage, closePage, saved, settle, records,
} from './support/settings-fixture.mjs';
import { sleepSettingsRow } from '../../js/browser-sleep.js';

const readWeb = (rel) => fs.readFileSync(new URL('../../' + rel, import.meta.url), 'utf8');

test('performance-model: high (default) vs eco profiles and validation', () => {
  assert.deepEqual(PERFORMANCE_MODES, ['high', 'eco']);
  assert.equal(DEFAULT_PERFORMANCE_MODE, 'high');
  assert.equal(PERFORMANCE_MODE_LABELS.high, '高性能（默认）');
  assert.equal(PERFORMANCE_MODE_LABELS.eco, '省内存');
  assert.equal(validPerformanceMode('high'), true);
  assert.equal(validPerformanceMode('eco'), true);
  assert.equal(validPerformanceMode('turbo'), false);
  assert.equal(validPerformanceMode(null), false);
  assert.equal(normalizePerformanceMode('eco'), 'eco');
  assert.equal(normalizePerformanceMode('invalid'), 'high');
  assert.equal(normalizePerformanceMode(undefined), 'high');

  const high = performanceProfile('high');
  const eco = performanceProfile('eco');
  assert.deepEqual(high.editorUnload, { idleMs: Infinity, maxHidden: 16 });
  assert.deepEqual(eco.editorUnload, { idleMs: 10 * 60 * 1000, maxHidden: 3 });
  assert.equal(high.editorTabs, 32);
  assert.equal(high.editorFrames, 24);
  assert.equal(eco.editorTabs, 12);
  assert.equal(eco.editorFrames, 12);
  assert.deepEqual(high.termPool, { max: 128, warning: 128, critical: 40, webglMax: 12, webglWarning: 12, webglCritical: 6 });
  assert.deepEqual(eco.termPool, { max: 40, warning: 20, critical: 10, webglMax: 12, webglWarning: 6, webglCritical: 3 });
  assert.deepEqual(high.quickOpen, { listTtlMs: 300_000, cacheMax: 128 });
  assert.deepEqual(eco.quickOpen, { listTtlMs: 30_000, cacheMax: 32 });
});

test('editor-unload-model, layout-model, termpool and config-transfer honor high and eco profiles', async () => {
  assert.deepEqual(EDITOR_UNLOAD, { idleMs: Infinity, maxHidden: 16 });
  assert.deepEqual(editorUnloadPolicy('high'), { idleMs: Infinity, maxHidden: 16 });
  assert.deepEqual(editorUnloadPolicy('eco'), { idleMs: 600_000, maxHidden: 3 });

  const MIN = 60 * 1000;
  const f = (key, o = {}) => ({ key, live: true, shown: false, review: false, hiddenAt: 0, lastShown: 0, ...o });
  const frames = [f('s', { shown: true }), f('a', { hiddenAt: 0, lastShown: 1 }), f('b', { hiddenAt: 0, lastShown: 2 }),
    f('c', { hiddenAt: 0, lastShown: 3 }), f('d', { hiddenAt: 0, lastShown: 4 })];
  assert.deepEqual(await planUnload(frames, 15 * MIN, editorUnloadPolicy('high'), async () => false), []);
  assert.equal(nextUnloadAt(frames, editorUnloadPolicy('high')), Infinity);
  assert.deepEqual((await planUnload(frames, 5 * MIN, editorUnloadPolicy('eco'), async () => false)), ['a'], 'eco maxHidden=3 evicts 4th hidden frame');
  assert.deepEqual((await planUnload(frames, 10 * MIN, editorUnloadPolicy('eco'), async () => false)).sort(), ['a', 'b', 'c', 'd'], 'eco unloads all clean hidden frames at 10m');
  assert.equal(nextUnloadAt(frames, editorUnloadPolicy('eco')), 10 * MIN);

  assert.equal(MAX_EDITOR_TABS, 32);
  assert.equal(MAX_EDITOR_FRAMES, 24);
  assert.deepEqual(editorLimits('high'), { tabs: 32, frames: 24 });
  assert.deepEqual(editorLimits('eco'), { tabs: 12, frames: 12 });

  assert.equal(DEFAULT_MAX, 128);
  assert.equal(termPoolMax('high'), 128);
  assert.equal(termPoolMax('eco'), 40);
  assert.equal(pressureBudget('normal', { mode: 'high' }), 128);
  assert.equal(pressureBudget('warning', { mode: 'high' }), 128);
  assert.equal(pressureBudget('critical', { mode: 'high' }), 40);
  assert.equal(pressureBudget('normal', { mode: 'eco' }), 40);
  assert.equal(pressureBudget('warning', { mode: 'eco' }), 20);
  assert.equal(pressureBudget('critical', { mode: 'eco' }), 10);
  assert.equal(webglPressureBudget('normal', { mode: 'high' }), 12);
  assert.equal(webglPressureBudget('warning', { mode: 'high' }), 12);
  assert.equal(webglPressureBudget('critical', { mode: 'high' }), 6);
  assert.equal(webglPressureBudget('normal', { mode: 'eco' }), 12);
  assert.equal(webglPressureBudget('warning', { mode: 'eco' }), 6);
  assert.equal(webglPressureBudget('critical', { mode: 'eco' }), 3);
  assert.equal(webglPressureBudget('critical', { mode: 'eco', shown: 5 }), 5, 'never drops below shown panes');

  const [goodEco, goodHigh, bad] = transfer.planPage([
    { key: 'performanceMode', value: 'eco' },
    { key: 'performanceMode', value: 'high' },
    { key: 'performanceMode', value: 'fast' },
  ], []);
  assert.equal(goodEco.status, 'new');
  assert.equal(goodHigh.status, 'new');
  assert.equal(bad.status, 'skipped');
});

test('terminals live pool budgets update immediately when switching performanceMode and under pressure', () => {
  const src = readWeb('js/terminals.js');
  const start = src.indexOf("let lastPressureLevel = 'normal';");
  const end = src.indexOf('// A rename of a hand-started CLI', start);
  assert.ok(start > 0 && end > start);

  const releasedTerms = [];
  const releasedGl = [];
  const pool = new TermPool({ max: termPoolMax('high'), release: (_p, id) => releasedTerms.push(id) });
  const webglPool = new TermPool({ max: 12, release: (_p, id) => releasedGl.push(id) });
  for (let i = 0; i < 60; i++) pool.add(`t${i}`, {});
  for (let i = 0; i < 12; i++) webglPool.add(`g${i}`, {});

  const listeners = new Map();
  const localBus = {
    handlers: new Map(),
    on(ev, fn) { (this.handlers.get(ev) || this.handlers.set(ev, []).get(ev)).push(fn); },
    emit(ev, ...args) { for (const fn of this.handlers.get(ev) || []) fn(...args); },
  };
  const fakeApp = { settings: { performanceMode: 'high' } };
  const ctx = vm.createContext({
    app: fakeApp,
    bus: localBus,
    pool,
    webglPool,
    pressureBudget,
    webglPressureBudget,
    shownPanes: () => [{ id: 'visible-1' }],
    window: { addEventListener: (t, fn) => listeners.set(t, fn) },
    console: { info() {} },
    Math,
  });
  vm.runInContext(src.slice(start, end), ctx);

  // Switch high -> eco while normal: TermPool immediately trims from 60 down to 40; WebGL stays 12.
  fakeApp.settings.performanceMode = 'eco';
  localBus.emit('performance-mode', 'eco');
  assert.equal(pool.max, 40);
  assert.equal(pool.live().length, 40);
  assert.equal(releasedTerms.length, 20);
  assert.equal(webglPool.max, 12);

  // Eco under warning: TermPool trims 40 -> 20, WebGL trims 12 -> 6.
  listeners.get('loom:native')({ detail: { type: 'memoryPressure', level: 'warning' } });
  assert.equal(pool.max, 20);
  assert.equal(pool.live().length, 20);
  assert.equal(webglPool.max, 6);
  assert.equal(webglPool.live().length, 6);

  // Switch eco -> high while still under warning: budgets immediately expand back to 128 / 12.
  fakeApp.settings.performanceMode = 'high';
  localBus.emit('performance-mode', 'high');
  assert.equal(pool.max, 128);
  assert.equal(webglPool.max, 12);

  // High under critical: 40 / 6; switching to eco under critical drops to 10 / 3.
  listeners.get('loom:native')({ detail: { type: 'memoryPressure', level: 'critical' } });
  assert.equal(pool.max, 40);
  assert.equal(webglPool.max, 6);
  fakeApp.settings.performanceMode = 'eco';
  localBus.emit('performance-mode', 'eco');
  assert.equal(pool.max, 10);
  assert.equal(pool.live().length, 10);
  assert.equal(webglPool.max, 3);
  assert.equal(webglPool.live().length, 3);
});

test('vscode unloadPolicy immediately schedules eviction on high->eco and cancels timer on eco->high', () => {
  const src = readWeb('js/vscode.js');
  const start = src.indexOf('const resolveUnloadPolicy = () => {');
  const end = src.indexOf('function markHidden(', start);
  assert.ok(start > 0 && end > start);

  const timers = new Map();
  let nextTimerId = 1;
  let clearedCount = 0;
  const localBus = {
    handlers: new Map(),
    on(ev, fn) { (this.handlers.get(ev) || this.handlers.set(ev, []).get(ev)).push(fn); },
    emit(ev, ...args) { for (const fn of this.handlers.get(ev) || []) fn(...args); },
  };
  const now = 1_000_000;
  const fakeApp = { settings: { performanceMode: 'high' } };
  const frames = new Map([
    ['s', { url: 'http://x/s', iframe: { src: 'http://x/s' }, wrap: { hidden: false }, hiddenAt: null }],
    ['h1', { url: 'http://x/1', iframe: { src: 'http://x/1' }, wrap: { hidden: true }, hiddenAt: now - 60_000 }],
    ['h2', { url: 'http://x/2', iframe: { src: 'http://x/2' }, wrap: { hidden: true }, hiddenAt: now - 30_000 }],
  ]);
  const ctx = vm.createContext({
    app: fakeApp,
    bus: localBus,
    frames,
    shown: 's',
    reviews: new Map(),
    closing: new Set(),
    shownAt: new Map([['h1', 1], ['h2', 2]]),
    EDITOR_UNLOAD,
    editorUnloadPolicy,
    planUnload,
    nextUnloadAt,
    apiFor: () => ({ editorWindow: async () => ({ dirty: 0 }) }),
    evict() {},
    Date: { now: () => now },
    Math,
    setTimeout: (fn, ms) => { const id = nextTimerId++; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => { if (id && timers.delete(id)) clearedCount++; },
    Map, Set,
  });
  vm.runInContext(src.slice(start, end).replace('export function setUnloadPolicy', 'function setUnloadPolicy')
    + '\nthis.state = () => ({ unloadPolicy, unloadTimer });', ctx);

  // High mode: idleMs=Infinity, no timer scheduled.
  assert.equal(ctx.state().unloadPolicy.idleMs, Infinity);
  assert.equal(timers.size, 0);

  // Switch high -> eco: arms 10m idle timer for earliest hidden frame (h1, 9m remaining).
  fakeApp.settings.performanceMode = 'eco';
  localBus.emit('performance-mode', 'eco');
  assert.equal(ctx.state().unloadPolicy.idleMs, 600_000);
  assert.equal(ctx.state().unloadPolicy.maxHidden, 3);
  assert.equal(timers.size, 1);
  assert.equal([...timers.values()][0].ms, 9 * 60_000);

  // Switch eco -> high: cancels the pending idle timer immediately!
  fakeApp.settings.performanceMode = 'high';
  localBus.emit('performance-mode', 'high');
  assert.equal(ctx.state().unloadPolicy.idleMs, Infinity);
  assert.equal(ctx.state().unloadPolicy.maxHidden, 16);
  assert.equal(clearedCount, 1);
  assert.equal(timers.size, 0);
});

test('quick-open cache prunes stale (>30s) and excess (>32) entries immediately on high->eco', () => {
  const src = readWeb('js/quick-open.js');
  const start = src.indexOf('export const LIST_TTL =');
  const end = src.indexOf('function fetchRoot(', start);
  assert.ok(start > 0 && end > start);

  const localBus = {
    handlers: new Map(),
    on(ev, fn) { (this.handlers.get(ev) || this.handlers.set(ev, []).get(ev)).push(fn); },
    emit(ev, ...args) { for (const fn of this.handlers.get(ev) || []) fn(...args); },
  };
  const fakeApp = { settings: { performanceMode: 'high' }, ws: null, ui: {} };
  const now = 2_000_000;
  const ctx = vm.createContext({
    app: fakeApp,
    bus: localBus,
    DEFAULT_PERFORMANCE_MODE,
    performanceProfile,
    contextRoots: () => [],
    Date: { now: () => now },
    Map, Math,
  });
  const code = src.slice(start, end)
    .replaceAll('export const ', 'const ')
    .replaceAll('export function ', 'function ');
  vm.runInContext(code + '\nthis.api = { cache, remember, quickOpenLimits, pruneQuickOpenCache };', ctx);

  assert.deepEqual(ctx.api.quickOpenLimits(), { listTtlMs: 300_000, cacheMax: 128 });
  // Populate 10 entries aged 45s (valid in high 5m, stale in eco 30s) and 40 fresh entries.
  for (let i = 0; i < 10; i++) ctx.api.remember(`old-${i}`, { at: now - 45_000, items: [] });
  for (let i = 0; i < 40; i++) ctx.api.remember(`fresh-${i}`, { at: now - 5_000 + i, items: [] });
  assert.equal(ctx.api.cache.size, 50);

  // Switch to eco: stale entries (>30s) dropped, remaining 40 trimmed to 32 newest!
  fakeApp.settings.performanceMode = 'eco';
  localBus.emit('performance-mode', 'eco');
  assert.deepEqual(ctx.api.quickOpenLimits(), { listTtlMs: 30_000, cacheMax: 32 });
  assert.equal(ctx.api.cache.size, 32);
  assert.equal(ctx.api.cache.has('old-0'), false, 'entries older than 30s pruned');
  assert.equal(ctx.api.cache.has('fresh-0'), false, 'oldest fresh entries evicted beyond 32');
  assert.equal(ctx.api.cache.has('fresh-39'), true, 'newest entries kept');
});

test('settings UI exposes 性能模式 and 侧栏风格, updates dynamic descriptions, and syncs browser-sleep copy', async () => {
  const origQuery = El.prototype.querySelector, origQueries = El.prototype.querySelectorAll;
  const match = (n, sel) => {
    if (sel === '.set-row') return n.classList.contains('set-row');
    if (sel === '.lbl') return n.classList.contains('lbl');
    if (sel === 'small') return n.tagName === 'SMALL';
    if (sel === '[data-key]') return !!n.dataset.key;
    if (sel === '[data-key]:not(.set-reset)') return !!n.dataset.key && !n.classList.contains('set-reset');
    if (sel.includes('.set-changed')) return ['.set-changed', '.set-reset', '.set-reset-slot', '.set-read-err'].some((c) => n.classList.contains(c.slice(1)));
    return false;
  };
  El.prototype.querySelectorAll = function (sel) { return all(this).filter((n) => n !== this && match(n, sel)); };
  El.prototype.querySelector = function (sel) { return this.querySelectorAll(sel)[0] || null; };
  const host = await openPage('terminal');
  try {
    // Default high mode selected
    assert.equal(app.settings.performanceMode, 'high');
    assert.equal(control(host, 'performanceMode:high').getAttribute('aria-pressed'), 'true');
    assert.equal(control(host, 'performanceMode:eco').getAttribute('aria-pressed'), 'false');
    assert.match(host.textContent, /当前模式下普通终端缓存最多 128 个/);
    assert.match(host.textContent, /最多保留 32 个编辑器标签（同时运行最多 24 个窗口）/);

    // Switch to eco -> persists and updates copy + shows reset button with default label
    control(host, 'performanceMode:eco').click();
    assert.equal(app.settings.performanceMode, 'eco');
    assert.equal(saved().performanceMode, 'eco');
    assert.equal(control(host, 'performanceMode:eco').getAttribute('aria-pressed'), 'true');
    assert.match(host.textContent, /当前模式下普通终端缓存最多 40 个/);
    assert.match(host.textContent, /最多保留 12 个编辑器标签（同时运行最多 12 个窗口）/);
    const resetBtn = control(host, 'reset:performanceMode');
    assert.match(resetBtn.getAttribute('title'), /高性能（默认）/);

    // Reset back to high
    resetBtn.click();
    assert.equal(app.settings.performanceMode, 'high');
    assert.equal(saved().performanceMode, 'high');
    assert.equal(control(host, 'performanceMode:high').getAttribute('aria-pressed'), 'true');

    // Appearance tab exposes 侧栏风格 synced with argo.sidebar.style
    const requested = [];
    const offReq = bus.on('sidebar-style-request', (s) => requested.push(s));
    try {
      settings.openSettings('appearance');
      await settle();
      assert.match(host.textContent, /与侧栏「项目」栏切换按钮实时同步/);
      assert.doesNotMatch(host.textContent, /侧栏底部切换按钮/);
      assert.equal(control(host, 'sidebarStyle:persona').getAttribute('aria-pressed'), 'true');
      control(host, 'sidebarStyle:classic').click();
      assert.equal(localStorage.getItem(SIDEBAR_STYLE_KEY), 'classic');
      assert.deepEqual(requested, ['classic']);
      assert.equal(control(host, 'sidebarStyle:classic').getAttribute('aria-pressed'), 'true');
      control(host, 'sidebarStyle:persona').click();
      assert.equal(localStorage.getItem(SIDEBAR_STYLE_KEY), 'persona');
      assert.deepEqual(requested, ['classic', 'persona']);
    } finally {
      offReq();
    }

    // SETTINGS_INDEX registers both controls
    assert.ok(settings.SETTINGS_INDEX.some((e) => e.sel === '[data-key="performanceMode"]' && e.cat === 'terminal'));
    assert.ok(settings.SETTINGS_INDEX.some((e) => e.sel === '[data-key="sidebarStyle"]' && e.cat === 'appearance'));

    // browser-sleep row copy follows performanceMode
    const prevNative = window.loomNative;
    window.loomNative = { browserSleep: { enabled: false } };
    try {
      assert.match(sleepSettingsRow('high').textContent, /3 小时没显示/);
      assert.match(sleepSettingsRow('eco').textContent, /30 分钟没显示/);
    } finally {
      window.loomNative = prevNative;
    }
  } finally {
    await closePage(host);
    El.prototype.querySelector = origQuery;
    El.prototype.querySelectorAll = origQueries;
  }
});

test('state.js falls back invalid stored performanceMode to high and preserves stored eco', async () => {
  const prev = records.get('loom.settings');
  try {
    records.set('loom.settings', JSON.stringify({ performanceMode: 'invalid-mode' }));
    const badBoot = await import('../../js/state.js?perfmode-bad-boot');
    assert.equal(badBoot.app.settings.performanceMode, 'high');
    assert.equal(badBoot.performanceModeStoredAtBoot(), false);

    records.set('loom.settings', JSON.stringify({ performanceMode: 'eco' }));
    const ecoBoot = await import('../../js/state.js?perfmode-eco-boot');
    assert.equal(ecoBoot.app.settings.performanceMode, 'eco');
    assert.equal(ecoBoot.performanceModeStoredAtBoot(), true);
  } finally {
    if (prev === undefined) records.delete('loom.settings');
    else records.set('loom.settings', prev);
  }
});

test('performance-mode.js hydrates from Mac native shell on fresh origin and publishes local changes', async () => {
  const prevWebkit = window.webkit;
  const prevLoom = window.loom;
  const prevNative = window.loomNative;
  const posted = [];
  const emitted = [];
  const offMode = bus.on('performance-mode', (m) => emitted.push(m));
  const nativeListeners = [];
  const origAdd = window.addEventListener;
  const origRm = window.removeEventListener;
  window.addEventListener = (type, fn) => {
    if (type === 'loom:native') nativeListeners.push(fn);
    return origAdd.call(window, type, fn);
  };
  window.removeEventListener = (type, fn) => {
    if (type === 'loom:native') {
      const i = nativeListeners.indexOf(fn);
      if (i >= 0) nativeListeners.splice(i, 1);
    }
    return origRm.call(window, type, fn);
  };

  window.webkit = { messageHandlers: { loom: { postMessage: (msg) => posted.push(msg) } } };
  window.loom = { shell: { build: 1, caps: ['performance.mode'] } };
  window.loomNative = {};

  const { initPerformanceMode } = await import('../../js/performance-mode.js?test-fresh');
  const { saveSettings } = await import('../../js/state.js');
  const prevMode = app.settings.performanceMode;
  app.settings.performanceMode = 'high';

  const dispose = initPerformanceMode();
  try {
    // Fresh boot (no stored performanceMode at boot): must NOT clobber Mac UserDefaults.
    assert.deepEqual(posted, []);

    // Mac shell pushes saved 'eco' on didFinish -> hydrates without bouncing back!
    for (const fn of [...nativeListeners]) fn({ detail: { type: 'performanceMode', mode: 'eco' } });
    assert.equal(app.settings.performanceMode, 'eco');
    assert.equal(emitted.at(-1), 'eco');
    assert.deepEqual(posted, [], 'hydration must not bounce back to Mac shell');

    // Explicit user switch back to 'high' publishes to Mac shell!
    app.settings.performanceMode = 'high';
    saveSettings();
    assert.equal(emitted.at(-1), 'high');
    assert.equal(posted.length, 1);
    assert.deepEqual(posted[0], { hostID: 'self', type: 'performanceMode', mode: 'high', persist: true });

    // Without capability, publishPerformanceMode refuses to post.
    window.loom = { shell: { build: 1, caps: [] } };
    app.settings.performanceMode = 'eco';
    saveSettings();
    assert.equal(posted.length, 1, 'old shell without performance.mode capability receives no post');
  } finally {
    dispose();
    offMode();
    app.settings.performanceMode = prevMode;
    records.delete('loom.settings');
    window.addEventListener = origAdd;
    window.removeEventListener = origRm;
    window.webkit = prevWebkit;
    window.loom = prevLoom;
    window.loomNative = prevNative;
  }
});

test('agent-chat.css connects .agent-chat and .chat-dock to --chat-surface', () => {
  const css = readWeb('css/agent-chat.css');
  assert.match(css, /\.agent-chat\s*\{[^}]*background:\s*var\(--chat-surface\);/);
  assert.match(css, /\.chat-dock\s*\{[^}]*background:\s*var\(--chat-surface\);/);
});
