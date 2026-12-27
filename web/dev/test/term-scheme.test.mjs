import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { switchTimings } from '../../js/terminal-switch-timing.js';
import { createResizeGate } from '../../js/ptyresize.js';
import { themeById, xtermTheme } from '../../js/terminal-themes.js';
import { Terminal as Xterm } from '../../vendor/xterm/xterm.mjs';

const noop = () => {};
const attrs = {}, styles = {}, mediaListeners = new Set();
const media = {
  matches: true,
  addEventListener: (_name, fn) => mediaListeners.add(fn),
  removeEventListener: (_name, fn) => mediaListeners.delete(fn),
};
const flipSystem = dark => { media.matches = dark; for (const fn of mediaListeners) fn(); };
const storage = { getItem: () => null, setItem: noop, removeItem: noop };
globalThis.localStorage = storage;
globalThis.matchMedia = () => media;
globalThis.window = { localStorage: storage, addEventListener: noop };
globalThis.document = {
  addEventListener: noop, hidden: false, getElementById: () => null, querySelector: () => null,
  documentElement: {
    setAttribute: (name, value) => { attrs[name] = value; },
    classList: { add: noop, remove: noop },
    style: { setProperty: (name, value) => { styles[name] = value; } },
  },
};
const { app } = await import('../../js/state.js');
const { bus } = await import('../../js/util.js');
const { HostScopedMap } = await import('../../js/host-client.js');
const appearance = await import('../../js/appearance.js');
const schemes = await import('../../js/term-scheme.js');

function start(t) {
  app.settings.uiAppearance = 'dark';
  app.settings.termThemeDark = 'argo-dark';
  app.settings.termThemeLight = 'argo-light';
  media.matches = true;
  const stopAppearance = appearance.initAppearance();
  const stopSchemes = schemes.initTermScheme();
  t.after(() => { stopSchemes?.(); stopAppearance?.(); });
  return { stopAppearance, stopSchemes };
}

test('read-only process panes get the selected ANSI and selection palette in both appearances', () => {
  for (const mode of ['dark', 'light']) {
    app.settings.uiAppearance = mode;
    const want = xtermTheme(themeById(`argo-${mode}`));
    assert.deepEqual(schemes.transcriptTheme(), { ...want, cursor: want.background });
  }
});

// Run the shipped TerminalPane methods with terminal/transport services stubbed.
// A theme change may only assign options.theme, never reset the buffer or send input.
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
function terminalFixture() {
  class Terminal {
    constructor(options) {
      this.options = { ...options };
      this.unicode = {};
      this.parser = { registerOscHandler: noop };
      this.buffer = { active: { text: 'existing output' }, onBufferChange: noop };
      this.selection = { start: 2, end: 7 };
      this._core = { coreService: { onUserInput: noop } };
    }
    loadAddon() {} onData() {} onBinary() {} onResize() {} onWriteParsed() {} onScroll() {} registerLinkProvider() {}
    open() { this.opens = (this.opens || 0) + 1; }
    reset() { assert.fail('theme changes must preserve output'); }
    dispose() { this.disposed = true; }
  }
  class Addon { restart() {} closed() {} dispose() {} fit() {} }
  let focusedHost = 'aaaaaaaa-0000-4000-8000-000000000001';
  const panes = new HostScopedMap(() => focusedHost);
  const context = vm.createContext({
    switchTimings, app, bus, Terminal, AbortController, bindXtermTheme: schemes.bindXtermTheme, terminalDisplay: schemes.terminalDisplay,
    WORD_SEPARATOR: '', HIGHLIGHT_LIMIT: 100, fontFamilyFor: () => 'monospace', termFontSize: () => 14,
    optionIsMeta: () => false, minContrast: () => 4.5, screenReader: () => false,
    OverlayScrollbarFitAddon: Addon, Unicode11Addon: Addon, SearchAddon: Addon, TermMask: Addon, TermFlow: Addon,
    cancelAnimationFrame: noop, clearTimeout: noop, fontGesture: null, floating: null,
    resizeGate: createResizeGate({ isDragging: () => false }),
    closeTerminalSearch: noop, closeTermHints: noop, leaveImage: noop, leavePath: noop,
    forgetTerm: noop, termBatch: { drop: noop }, pool: { delete: noop }, poolKey: id => id, panes,
    FONT: 'monospace', apiFor: () => ({}), activeHostID: () => focusedHost,
    h: () => ({ addEventListener: noop, isConnected: true, offsetParent: {}, remove: noop }), icon: noop,
    createPaneCloseButton: noop, closePane: noop,
    createVisiblePoller: () => ({ start: noop }), bindPageVisibility: () => noop,
    IntersectionObserver: class { observe() {} disconnect() { this.disconnected = true; } },
    ResizeObserver: class { observe() {} disconnect() { this.disconnected = true; } },
  });
  vm.runInContext(terminalSource.slice(terminalSource.indexOf('class TerminalPane {'), terminalSource.indexOf("registerPaneType('terminal'"))
    + '\nthis.TerminalPane = TerminalPane;', context);
  const teamSource = fs.readFileSync(new URL('../../js/team.js', import.meta.url), 'utf8');
  vm.runInContext(teamSource.slice(teamSource.indexOf('class TranscriptPane {'), teamSource.indexOf("registerPaneType('transcript'"))
    + '\nthis.TranscriptPane = TranscriptPane;', context);
  const create = id => {
    const p = Object.create(context.TerminalPane.prototype);
    Object.assign(p, {
      id, key: `terminal:${id}`, hostID: focusedHost, info: {}, probes: [],
      inputHold: { drop: noop }, endPointerDrag: noop, dropWebgl: noop,
      host: { append: noop }, el: { remove: noop }, newOut: { hidden: true }, topNote: { hidden: true },
      chat: { input: { value: 'unfinished draft', selectionStart: 2, selectionEnd: 7 }, cancelRead: noop, dispose: noop },
      sock: { close() { this.closed = true; } },
    });
    p.makeTerm();
    panes.set(p.key, p);
    return p;
  };
  return { create, createTranscript: () => new context.TranscriptPane({ id: 'task' }, 'context'),
    switchHost: () => { focusedHost = 'bbbbbbbb-0000-4000-8000-000000000002'; } };
}

test('only a visible live viewer can publish color and cell changes on a capable stream', t => {
  start(t);
  const pane = terminalFixture().create('pal');
  t.after(() => pane.dispose());
  const frames = [];
  let focused = true;
  pane.canClaimGeometry = () => focused;
  pane.opened = true;
  pane.syncing = false;
  pane.sock.open = true;
  pane.sock.sendJSON = frame => { frames.push(frame); return true; };
  Object.assign(pane.host, { offsetWidth: 900, offsetHeight: 650 });
  const cell = { width: 8.42, height: 16 };
  pane.term._core._renderService = { dimensions: { device: { cell } } };
  pane.sendDisplay();
  assert.equal(frames.length, 0, 'legacy streams get no new controls');
  pane.displaySupported = true;
  pane.sendDisplay();
  pane.sendDisplay();
  assert.equal(frames.length, 1, 'repeated fits are silent');
  assert.equal(frames[0].type, 'display');
  assert.deepEqual(frames[0].display.cell, [8, 16]);
  cell.width = 10;
  focused = false; pane.sendDisplay(true);
  focused = true; pane.host.offsetWidth = 0; pane.sendDisplay();
  pane.host.offsetWidth = 900; pane.chat.active = true; pane.sendDisplay();
  pane.chat.active = false; pane.syncing = true; pane.sendDisplay();
  assert.equal(frames.length, 1, 'hidden and syncing panes cannot win a claim');
  pane.syncing = false; pane.sendDisplay();
  assert.deepEqual(frames[1].display.cell, [10, 16]);
  pane.sendDisplay(true);
  assert.equal(frames.length, 3, 'returning from another window reclaims the palette');
});

test('existing, parked, new and revived terminals follow appearance without losing session state', t => {
  start(t);
  const fixture = terminalFixture();
  const parked = fixture.create('parked');
  fixture.switchHost();
  const visible = fixture.create('visible');
  const term = parked.term, buffer = term.buffer, selection = term.selection, sock = parked.sock, draft = parked.chat.input;
  t.after(() => { parked.dispose(); visible.dispose(); });

  app.settings.uiAppearance = 'light';
  bus.emit('settings', app.settings);
  const light = themeById('argo-light');
  assert.equal(attrs['data-theme'], 'light');
  assert.equal(styles['--term-bg'], light.background);
  assert.equal(attrs['data-term-mode'], 'light');
  for (const p of [parked, visible]) assert.deepEqual(p.term.options.theme, xtermTheme(light));
  assert.equal(parked.term, term);
  assert.equal(term.buffer, buffer);
  assert.equal(term.selection, selection);
  assert.equal(parked.sock, sock);
  assert.equal(sock.closed, undefined);
  assert.equal(parked.chat.input, draft);
  assert.equal(draft.value, 'unfinished draft');
  assert.deepEqual([draft.selectionStart, draft.selectionEnd], [2, 7]);

  const fresh = fixture.create('fresh');
  t.after(() => fresh.dispose());
  assert.deepEqual(fresh.term.options.theme, xtermTheme(light));
  app.settings.uiAppearance = 'system';
  bus.emit('settings', app.settings);
  assert.equal(parked.term.options.theme.background, themeById('argo-dark').background);
  flipSystem(false);
  assert.deepEqual(parked.term.options.theme, xtermTheme(light));
  app.settings.termThemeLight = 'github-light';
  bus.emit('settings', app.settings);
  assert.deepEqual(parked.term.options.theme, xtermTheme(themeById('github-light')));

  const beforeRelease = bus.m.get('term-scheme').size;
  parked.release();
  assert.equal(bus.m.get('term-scheme').size, beforeRelease - 1);
  parked.makeTerm();
  assert.equal(bus.m.get('term-scheme').size, beforeRelease);
  assert.deepEqual(parked.term.options.theme, xtermTheme(themeById('github-light')));
  visible.dispose();
  assert.equal(bus.m.get('term-scheme').size, beforeRelease - 1);
  const writes = [];
  Object.defineProperty(term.options, 'theme', { set: value => writes.push(value) });
  flipSystem(true);
  assert.deepEqual(writes, [], 'released xterm is unsubscribed');
});

test('appearance and scheme subscriptions can unmount and remount without duplicate listeners', t => {
  const { stopAppearance, stopSchemes } = start(t);
  assert.equal(typeof stopAppearance, 'function');
  assert.equal(typeof stopSchemes, 'function');
  assert.equal(appearance.initAppearance(), stopAppearance);
  assert.equal(schemes.initTermScheme(), stopSchemes);
  assert.equal(mediaListeners.size, 1);
  stopSchemes(); stopAppearance();
  assert.equal(mediaListeners.size, 0);
  assert.equal(bus.m.get('appearance').size, 0);
  assert.equal(bus.m.get('settings').size, 0);
  app.settings.uiAppearance = 'system';
  flipSystem(false);
  delete attrs['data-theme']; delete styles['--term-bg'];
  start(t);
  app.settings.uiAppearance = 'system';
  bus.emit('settings', app.settings);
  flipSystem(false);
  assert.equal(attrs['data-theme'], 'light');
  assert.equal(styles['--term-bg'], themeById('argo-light').background);
});

test('process panes keep output and subscribe exactly once until disposal', t => {
  start(t);
  const fixture = terminalFixture();
  const before = bus.m.get('term-scheme')?.size || 0;
  const p = fixture.createTranscript();
  t.after(() => p.dispose());
  assert.equal(p.abortController.signal.aborted, false);
  const term = p.term, buffer = term.buffer, selection = term.selection;
  p.offset = 42; p.generation = 3;
  p.ensureOpen(); p.ensureOpen();
  assert.equal(term.opens, 1);
  assert.equal(term.options.minimumContrastRatio, 4.5);
  assert.equal(term.options.drawBoldTextInBrightColors, false);
  assert.equal(bus.m.get('term-scheme').size, before + 1);
  fixture.switchHost();
  app.settings.uiAppearance = 'light';
  bus.emit('settings', app.settings);
  const light = xtermTheme(themeById('argo-light'));
  assert.deepEqual(term.options.theme, { ...light, cursor: light.background });
  assert.equal(p.term, term);
  assert.equal(term.buffer, buffer);
  assert.equal(term.selection, selection);
  assert.deepEqual([p.offset, p.generation], [42, 3]);
  p.dispose();
  assert.equal(p.abortController.signal.aborted, true, 'disposing the pane cancels its transcript reads');
  assert.equal(bus.m.get('term-scheme').size, before);
  assert.equal(p.observer.disconnected, true);
  assert.equal(p.resizeObserver.disconnected, true);
  const writes = [];
  Object.defineProperty(term.options, 'theme', { set: value => writes.push(value) });
  app.settings.uiAppearance = 'dark';
  bus.emit('settings', app.settings);
  assert.deepEqual(writes, []);
  const remounted = fixture.createTranscript();
  t.after(() => remounted.dispose());
  assert.equal(remounted.term.options.theme.background, themeById('argo-dark').background);
  app.settings.termMinContrast = false;
  const unadjusted = fixture.createTranscript();
  t.after(() => { unadjusted.dispose(); app.settings.termMinContrast = true; });
  assert.equal(unadjusted.term.options.minimumContrastRatio, 1);
});

test('real xterm keeps indexed ANSI and CLI RGB backgrounds without emitting input on a theme change', async t => {
  start(t);
  const term = new Xterm({ allowProposedApi: true, cols: 40, rows: 2 });
  const off = schemes.bindXtermTheme(term, { transcript: true });
  t.after(() => { off(); term.dispose(); });
  const sent = [];
  term.onData(data => sent.push(data));
  await new Promise(resolve => term.write('\x1b[41mindexed\x1b[48;2;12;34;56mtruecolor\x1b[0m', resolve));
  const buffer = term.buffer.active;
  const content = () => {
    const line = term.buffer.active.getLine(0), indexed = line.getCell(0), rgb = line.getCell(7);
    return { text: line.translateToString(true), indexed: indexed.isBgPalette(), index: indexed.getBgColor(),
      rgb: rgb.isBgRGB(), color: rgb.getBgColor() };
  };
  const before = content();
  assert.deepEqual(before, { text: 'indexedtruecolor', indexed: true, index: 1, rgb: true, color: 0x0c2238 });
  app.settings.uiAppearance = 'light';
  bus.emit('settings', app.settings);
  assert.equal(term.options.theme.red, themeById('argo-light').ansi[1]);
  assert.equal(term.buffer.active, buffer);
  assert.deepEqual(content(), before);
  assert.deepEqual(sent, []);
});

test('without matchMedia the live system appearance agrees with the first paint', async () => {
  const matchMedia = globalThis.matchMedia;
  delete globalThis.matchMedia;
  try {
    const withoutMedia = await import('../../js/appearance.js?without-match-media');
    app.settings.uiAppearance = 'system';
    assert.equal(withoutMedia.effectiveAppearance(), 'light');
  } finally { globalThis.matchMedia = matchMedia; }
});
