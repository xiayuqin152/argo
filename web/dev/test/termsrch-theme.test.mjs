import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath, pathToFileURL } from 'node:url';

const WEB = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..');
const SUPPORT = process.env.ARGO_THEME_SUPPORT_WEB ? path.resolve(process.env.ARGO_THEME_SUPPORT_WEB) : WEB;
const load = (relative) => import(pathToFileURL(path.join(SUPPORT, relative)).href);
const noop = () => {};
const mediaListeners = new Set();
const media = {
  matches: true,
  addEventListener: (_name, fn) => mediaListeners.add(fn),
  removeEventListener: (_name, fn) => mediaListeners.delete(fn),
};
const flipSystem = (dark) => { media.matches = dark; for (const fn of mediaListeners) fn(); };
const storage = { getItem: () => null, setItem: noop, removeItem: noop };
globalThis.localStorage = storage;
globalThis.matchMedia = () => media;
globalThis.window = { localStorage: storage, addEventListener: noop };
globalThis.document = {
  addEventListener: noop, hidden: false, getElementById: () => null, querySelector: () => null,
  documentElement: { setAttribute: noop, classList: { add: noop, remove: noop }, style: { setProperty: noop } },
};

const { app } = await load('js/state.js');
const { bus } = await load('js/util.js');
const appearance = await load('js/appearance.js');
const schemes = await load('js/term-scheme.js');
const { themeById, searchDecorations } = await load('js/terminal-themes.js');
const { SearchBarState } = await load('js/termsrch-model.js');
const { Terminal } = await load('vendor/xterm/xterm.mjs');
const { SearchAddon } = await load('vendor/xterm/addon-search.mjs');

class Element {
  constructor(tag = 'div') {
    this.tagName = tag.toUpperCase(); this.children = []; this.listeners = new Map(); this.attrs = {};
    this.hidden = false; this.value = ''; this.textContent = ''; this.removed = false;
    const classes = new Set();
    this.classList = {
      add: (...names) => names.forEach((name) => classes.add(name)),
      toggle: (name, force) => { if (force) classes.add(name); else classes.delete(name); },
      contains: (name) => classes.has(name),
    };
  }
  addEventListener(name, fn) { if (!this.listeners.has(name)) this.listeners.set(name, new Set()); this.listeners.get(name).add(fn); }
  removeEventListener(name, fn) { this.listeners.get(name)?.delete(fn); }
  dispatchEvent(event) { for (const fn of this.listeners.get(event.type) || []) fn(event); }
  append(...nodes) { this.children.push(...nodes.filter(Boolean)); }
  remove() { this.removed = true; }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  focus() { this.focused = true; }
  select() { this.selected = true; }
}
function h(spec, ...args) {
  const [tag, ...classes] = spec.split('.');
  const el = new Element(tag);
  el.classList.add(...classes);
  const props = args[0] && typeof args[0] === 'object' && !(args[0] instanceof Element) && !Array.isArray(args[0]) ? args.shift() : null;
  if (props) for (const [key, value] of Object.entries(props)) {
    if (key === 'dataset') Object.assign(el.dataset ||= {}, value);
    else if (key.startsWith('on')) el.addEventListener(key.slice(2), value);
    else el[key] = value;
  }
  el.append(...args);
  return el;
}

const context = vm.createContext({
  console, SearchBarState, h, icon: noop, bus,
  currentScheme: schemes.currentScheme, searchDecorations,
  createImeGuard: () => ({ ownsKeyDown: () => false, reset: noop }), bindImeGuard: () => noop,
});
const source = fs.readFileSync(process.env.ARGO_TERMSRCH_SOURCE ? path.resolve(process.env.ARGO_TERMSRCH_SOURCE) : path.join(WEB, 'js/termsrch.js'), 'utf8');
const start = source.indexOf('function optionButton(');
const end = source.indexOf('// ---------- workspace-wide search');
assert.ok(start >= 0 && end > start);
vm.runInContext(`let bar = null;\n${source.slice(start, end).replaceAll('export function ', 'function ')}\nthis.TerminalSearchBar = TerminalSearchBar; this.openTerminalSearch = openTerminalSearch; this.closeTerminalSearch = closeTerminalSearch;`, context);

const themeListeners = () => bus.m.get('term-scheme')?.size || 0;
function startTheme(t) {
  app.settings.uiAppearance = 'dark';
  app.settings.termThemeDark = 'argo-dark';
  app.settings.termThemeLight = 'argo-light';
  media.matches = true;
  const systemChanged = () => appearance.applyAppearance();
  const offAppearanceSettings = bus.on('settings', systemChanged);
  media.addEventListener('change', systemChanged);
  const offAppearance = bus.on('appearance', schemes.applyTermScheme);
  const offSettings = bus.on('settings', schemes.applyTermScheme);
  appearance.applyAppearance();
  schemes.applyTermScheme();
  t.after(() => {
    offSettings(); offAppearance(); offAppearanceSettings();
    media.removeEventListener('change', systemChanged);
  });
}
async function searchFixture(t, hostID = 'host-a', output = 'panic\npanic\npanic\npanic') {
  const term = new Terminal({ allowProposedApi: true, cols: 80, rows: 2 });
  term._core._selectionService = {
    selectionStart: undefined, selectionEnd: undefined,
    get hasSelection() { return !!(this.selectionStart && this.selectionEnd); },
    get selectionText() {
      if (!this.hasSelection) return '';
      const [sx, sy] = this.selectionStart, [ex, ey] = this.selectionEnd;
      const buffer = term.buffer.active;
      const text = (y, start, end) => buffer.getLine(y)?.translateToString(true, start, end) || '';
      if (sy === ey) return text(sy, sx, ex);
      const lines = [text(sy, sx)];
      for (let y = sy + 1; y < ey; y++) {
        const value = text(y, 0);
        if (buffer.getLine(y)?.isWrapped) lines[lines.length - 1] += value; else lines.push(value);
      }
      const value = text(ey, 0, ex);
      if (buffer.getLine(ey)?.isWrapped) lines[lines.length - 1] += value; else lines.push(value);
      return lines.join('\n');
    },
    setSelection(x, y, length) {
      const end = x + length;
      this.selectionStart = [x, y];
      this.selectionEnd = [end % term.cols, y + Math.floor(end / term.cols)];
    },
    clearSelection() { this.selectionStart = this.selectionEnd = undefined; },
  };
  const addon = new SearchAddon();
  term.loadAddon(addon);
  await new Promise((resolve) => term.write(output, resolve));
  const pane = { hostID, term, searchAddon: addon, el: new Element(), ensureOpen: noop, searchBarLast: '' };
  t.after(() => {
    context.closeTerminalSearch(pane);
    addon.dispose(); term.dispose();
  });
  const openBar = () => {
    assert.equal(context.openTerminalSearch(pane), true);
    return pane.searchUI;
  };
  return { pane, term, addon, openBar, open: () => {
    const bar = openBar();
    bar.input.value = 'panic';
    bar.input.dispatchEvent({ type: 'input', isComposing: false });
    return bar;
  } };
}
const readDecorations = (addon) => ({
  all: addon._decorationManager._highlightDecorations.map((item) => item.decoration.options.backgroundColor),
  active: addon._resultTracker.selectedDecoration?.decorations.map((item) => item.options.backgroundColor) || [],
});
const snapshot = (bar) => ({
  query: bar.state.query, input: bar.input.value, regex: bar.state.regex, caseSensitive: bar.state.caseSensitive,
  index: bar.state.index, count: bar.state.count,
  active: bar.pane.searchAddon._resultTracker.selectedDecoration?.match || null,
  selection: bar.pane.term.getSelectionPosition() || null, viewport: bar.pane.term.buffer.active.viewportY,
});
function lightTheme() {
  app.settings.uiAppearance = 'light';
  bus.emit('settings', app.settings);
}
const light = searchDecorations(themeById('argo-light'));
const dark = searchDecorations(themeById('argo-dark'));

for (const mode of ['direct', 'system']) {
  test(`open search refreshes ${mode} theme without moving the third match, selection, viewport or count`, async (t) => {
    startTheme(t);
    const f = await searchFixture(t), bar = f.open();
    bar.step(1); bar.step(1);
    f.term.scrollToTop();
    const before = snapshot(bar);
    assert.equal(before.index, 2); assert.equal(before.count, 4); assert.equal(before.viewport, 0);
    assert.deepEqual(readDecorations(f.addon).all, Array(4).fill(dark.matchBackground));
    if (mode === 'direct') lightTheme();
    else {
      f.pane.hidden = true;
      f.pane.parked = true;
      app.settings.uiAppearance = 'system';
      bus.emit('settings', app.settings);
      flipSystem(false);
    }
    assert.deepEqual(readDecorations(f.addon), { all: Array(4).fill(light.matchBackground), active: [light.activeMatchBackground] });
    assert.deepEqual(snapshot(bar), before);
    assert.equal(bar.input.value, 'panic');
  });
}

for (const change of ['changed', 'cleared']) {
  test(`theme refresh keeps the active match independent from ${change} user selection`, async (t) => {
    startTheme(t);
    const f = await searchFixture(t), bar = f.open();
    bar.step(1); bar.step(1);
    if (change === 'changed') f.term.select(0, 1, 4); else f.term.clearSelection();
    f.term.scrollToTop();
    const before = snapshot(bar);
    assert.equal(before.index, 2); assert.equal(before.active.row, 2);
    lightTheme();
    assert.deepEqual(readDecorations(f.addon), { all: Array(4).fill(light.matchBackground), active: [light.activeMatchBackground] });
    assert.deepEqual(snapshot(bar), before);
    app.settings.uiAppearance = 'system';
    bus.emit('settings', app.settings);
    flipSystem(true);
    assert.deepEqual(readDecorations(f.addon), { all: Array(4).fill(dark.matchBackground), active: [dark.activeMatchBackground] });
    assert.deepEqual(snapshot(bar), before);
    flipSystem(false);
    assert.deepEqual(readDecorations(f.addon), { all: Array(4).fill(light.matchBackground), active: [light.activeMatchBackground] });
    assert.deepEqual(snapshot(bar), before);
  });
}

test('close and the shared release/dispose path unsubscribe and retain the query', async (t) => {
  startTheme(t);
  const f = await searchFixture(t), baseline = themeListeners(), bar = f.open();
  assert.equal(themeListeners(), baseline + 1);
  let calls = 0;
  const findNext = f.addon.findNext.bind(f.addon);
  f.addon.findNext = (...args) => { calls++; return findNext(...args); };
  bar.close(false);
  assert.equal(themeListeners(), baseline);
  assert.equal(f.pane.searchBarLast, 'panic');
  lightTheme();
  assert.equal(calls, 0);
  const reopened = f.open();
  assert.equal(reopened.state.query, 'panic');
  assert.equal(themeListeners(), baseline + 1);
  context.closeTerminalSearch(f.pane);
  assert.equal(themeListeners(), baseline);
  calls = 0;
  app.settings.uiAppearance = 'dark'; bus.emit('settings', app.settings); lightTheme();
  assert.equal(calls, 0);
});

test('switching host panes closes the old subscription instead of refreshing its released search', async (t) => {
  startTheme(t);
  const a = await searchFixture(t, 'host-a'), b = await searchFixture(t, 'host-b');
  const baseline = themeListeners();
  a.open();
  assert.equal(themeListeners(), baseline + 1);
  let aCalls = 0;
  const aFind = a.addon.findNext.bind(a.addon);
  a.addon.findNext = (...args) => { aCalls++; return aFind(...args); };
  const bBar = b.open();
  assert.equal(themeListeners(), baseline + 1);
  lightTheme();
  assert.equal(aCalls, 0);
  assert.deepEqual(readDecorations(b.addon), { all: Array(4).fill(light.matchBackground), active: [light.activeMatchBackground] });
  assert.equal(bBar.state.index, 0);
  context.closeTerminalSearch(b.pane);
  assert.equal(themeListeners(), baseline);
});

test('search shortcut adopts only the current terminal single-line selection literally', async (t) => {
  startTheme(t);
  const a = await searchFixture(t, 'host-a', 'a.b axb A.B\npanic\npanic\npanic');
  a.pane.searchBarLast = 'old';
  a.pane.searchBarOpts = { regex: true, caseSensitive: true };
  a.term.select(0, 0, 3);
  assert.equal(a.term.getSelection(), 'a.b');
  const selected = a.openBar();
  assert.equal(selected.state.query, 'a\\.b', 'selection must seed a literal regex query');
  assert.equal(selected.input.value, 'a\\.b');
  assert.equal(selected.state.regex, true);
  assert.equal(selected.state.caseSensitive, true);
  assert.equal(selected.state.count, 1, 'regex and case options must survive and match only a.b');

  selected.close(false);
  a.term.clearSelection();
  const empty = a.openBar();
  assert.equal(empty.state.query, 'a\\.b', 'no selection keeps the previous query');
  assert.equal(empty.state.regex, true);
  assert.equal(empty.state.caseSensitive, true);

  empty.close(false);
  a.term.select(0, 0, 85);
  assert.match(a.term.getSelection(), /\n/, 'fixture selects across a hard line break');
  const multiline = a.openBar();
  assert.equal(multiline.state.query, 'a\\.b', 'hard-line selection keeps the single-line input query');

  const b = await searchFixture(t, 'host-b', 'needle other\npanic\npanic\npanic');
  b.term.select(0, 0, 6);
  const current = b.openBar();
  assert.equal(a.pane.searchUI, null, 'switching terminals closes the old bar');
  assert.equal(current.state.query, 'needle');
  assert.equal(current.state.regex, false);
  assert.equal(current.state.caseSensitive, false);

  b.term.select(7, 0, 5);
  assert.equal(context.openTerminalSearch(b.pane), true);
  assert.equal(b.pane.searchUI.state.query, 'other', 'an already open bar adopts a new selection');
  b.term.clearSelection();
  a.term.select(4, 0, 3);
  assert.equal(context.openTerminalSearch(b.pane), true);
  assert.equal(b.pane.searchUI.state.query, 'other', 'another terminal selection is never captured');

  const closed = { term: null, searchAddon: null, ensureOpen: () => { throw new Error('closed terminal reopened'); } };
  assert.equal(context.openTerminalSearch(closed), false);
  assert.equal(b.pane.searchUI.state.query, 'other', 'a closed target does not disturb the current search');
});

test('search shortcut keeps a long wrapped selection intact', async (t) => {
  startTheme(t);
  const output = 'x'.repeat(4096);
  const f = await searchFixture(t, 'host-long', output);
  f.term.select(0, 0, output.length);
  assert.equal(f.term.getSelection(), output, 'wrapped rows join without inventing hard line breaks');
  const bar = f.openBar();
  assert.equal(bar.state.query, output, 'long wrapped selection must not be truncated');
  assert.equal(bar.input.value, output);
});

test('an old asynchronous error cannot clear a newer or emptied search', async (t) => {
  for (const query of ['new query', '']) await t.test(query || 'empty query', async (t) => {
    startTheme(t);
    const f = await searchFixture(t);
    let rejectOld;
    let finishNew;
    let calls = 0;
    t.mock.method(f.addon, 'findNext', () => ++calls === 1
      ? new Promise((_resolve, reject) => { rejectOld = reject; })
      : new Promise((resolve) => { finishNew = resolve; }));
    const bar = f.open();
    rejectOld(new Error('older worker failed'));
    bar.input.value = query;
    bar.input.dispatchEvent({ type: 'input', isComposing: false });
    await Promise.resolve();
    assert.equal(bar.state.query, query);
    assert.equal(bar.state.error, '');
    finishNew?.(false);
    await Promise.resolve();
  });
});
