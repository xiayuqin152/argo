import test from 'node:test';
import assert from 'node:assert/strict';
import { floatingRect, sanitizeFloatingTerminal, sanitizeUi, makeNativeLayout, parseNativeLayout } from '../../js/layout-model.js';
import { TermPool } from '../../js/termpool.js';
import { terminalQuote } from '../../js/quote-model.js';
import fs from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { runNodeTests } from './support/node-test-child.mjs';
import { overlayPage } from './support/overlay-page.mjs';

const bounds = { x: 288, y: 42, width: 1104, height: 820 };
const binding = { hostID: 'host-a', ws: 'ws-a', ctx: 'root:/repo', id: 'term-a', collapsed: true,
  rect: { x: 600, y: 420, width: 640, height: 380 } };

test('floating layout/native roundtrip keeps only the borrowed terminal identity and geometry', () => {
  const raw = { ...binding, token: 'secret', output: 'terminal content', rect: { ...binding.rect, cookie: 'secret' } };
  assert.deepEqual(sanitizeUi({ floatingTerminal: raw }).floatingTerminal, binding);
  const native = makeNativeLayout({ hostID: 'host-a', lastWs: 'ws-b', savedAt: 12,
    workspaces: { 'ws-b': { savedAt: 12, ui: { floatingTerminal: raw } } } });
  assert.deepEqual(parseNativeLayout(native, 'host-a').workspaces['ws-b'].ui.floatingTerminal, binding,
    'reload from another workspace retains the original workspace binding');
  assert.ok(!JSON.stringify(native).includes('secret'));
});

test('bad floating layout is rejected without losing the normal terminal tabs', () => {
  for (const raw of [null, [], {}, { ...binding, id: '' }, { ...binding, hostID: 'x\n' },
    { ...binding, rect: { ...binding.rect, width: NaN } }, { ...binding, rect: { ...binding.rect, height: 0 } }]) {
    assert.equal(sanitizeFloatingTerminal(raw), null);
    assert.deepEqual(sanitizeUi({ contexts: { a: { tabs: [] } }, floatingTerminal: raw }).contexts, { a: { tabs: [] } });
  }
});

test('moving/resizing/restoring a floating terminal cannot cover sidebar, titlebar or statusbar', () => {
  for (const rect of [null, binding.rect, { x: -1000, y: -1000, width: 100, height: 90 },
    { x: 2000, y: 2000, width: 9999, height: 9999 }]) {
    const r = floatingRect(rect, bounds);
    assert.ok(r.x >= bounds.x && r.y >= bounds.y);
    assert.ok(r.x + r.width <= bounds.x + bounds.width && r.y + r.height <= bounds.y + bounds.height);
    assert.ok(r.width >= 320 && r.height >= 190);
  }
  assert.deepEqual(floatingRect(binding.rect, { x: 8, y: 42, width: 230, height: 150 }), { x: 8, y: 42, width: 230, height: 150 });
});

test('collapsed floating terminal keeps the same xterm/socket when other workspaces fill the pool', () => {
  const released = [];
  const pool = new TermPool({ max: 2, release: (_p, id) => released.push(id) });
  const pane = { socket: 'original' };
  pool.add('float', pane);
  pool.pin('float');
  for (let i = 0; i < 12; i++) pool.add('other-' + i, {});
  pool.setMax(1);
  assert.equal(pool.get('float'), pane);
  assert.deepEqual(pool.live(), ['float']);
  assert.ok(!released.includes('float'), 'the collapsed view must keep receiving output for its activity dot');
  pool.unpin('float');
  pool.add('newest', {});
  assert.ok(released.includes('float'), 'after returning the terminal normal LRU rules apply');
  pool.delete('float');
  assert.ok(!pool.pinned.has('float'));
});

// Execute the real view/replacement methods, with only DOM/terminal services
// stubbed. In particular dispose calls the real forget(), as a TerminalPane does.
const viewSource = fs.readFileSync(new URL('../../js/floating-terminal.js', import.meta.url), 'utf8');
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
function replacementFixture({ foreign = false, collapsed = false } = {}) {
  const key = id => 'terminal:' + id;
  const saves = [], pins = [], renders = [], events = [], focused = [];
  const slot = { isConnected: true, replaceWith() { this.isConnected = false; } };
  const el = () => ({ isConnected: false, classList: { add() {}, remove() {} }, replaceWith() { this.isConnected = false; } });
  const c = vm.createContext({ h: el, sanitizeFloatingTerminal, floatingRect, activeHostID: () => binding.hostID,
    termKey: key, panes: new Map(), app: { wsId: foreign ? 'ws-b' : binding.ws, terms: new Map() },
    termCtx: new Map(), spaces: new Map(), PANE_TYPES: new Map(),
    tabOf: () => tab, saveUiNow() {}, replaceLeaf: (_tree, _key, leaf) => leaf,
    renderContext: ctx => renders.push(ctx), renderTabs() {}, cur: () => binding.ctx,
    focusTerminal: id => focused.push(id),
    bus: { emit: name => events.push(name) }, document: { hidden: false } });
  vm.runInContext(viewSource.slice(viewSource.indexOf('export class')).replace('export class', 'this.FloatingTerminal = class'), c);
  const floating = Object.create(c.FloatingTerminal.prototype);
  Object.assign(floating, { state: { ...binding, collapsed, rect: { ...binding.rect } }, pane: null, serial: 0, activity: true,
    placeholder: slot, paint() {}, body: { replaceChildren(...kids) { this.children = kids; } },
    env: { save: s => saves.push(structuredClone(s)), pin: (p, on) => pins.push([p.id, on]),
      returnPane() {}, resolve: async () => next } });
  const old = { ...binding, kind: 'terminal', key: key(binding.id), el: el(),
    dispose() { floating.forget(this); this.disposed = true; c.panes.delete(this.key); c.termCtx.delete(this.id); } };
  const next = { ...old, id: 'term-new', key: key('term-new'), el: el(), ensureOpen() {}, refit() {}, connect() {},
    focus: () => assert.fail('async resolve must not steal focus') };
  const info = { id: next.id, ws: binding.ws, context: binding.ctx };
  const tab = { tree: { k: 'terminal', id: old.id }, focus: old.key };
  floating.pane = old;
  c.floating = floating;
  if (!foreign) { c.panes.set(old.key, old); c.app.terms.set(old.id, old); c.termCtx.set(old.id, old.ctx); }
  c.PANE_TYPES.set('terminal', { create: () => next });
  const swap = terminalSource.slice(terminalSource.indexOf('export function swapTerminal('), terminalSource.indexOf('// The terminal is gone on the server:'));
  vm.runInContext(swap.replace('export function', 'function') + '; this.swap = swapTerminal;', c);
  return { c, floating, old, next, info, tab, slot, saves, pins, renders, events, focused };
}

test('restarting a floating terminal retains its frame, binding and source slot', async t => {
  for (const foreign of [false, true]) for (const collapsed of [false, true]) await t.test(`${foreign ? 'other' : 'same'} workspace, ${collapsed ? 'collapsed' : 'open'}`, async () => {
    const f = replacementFixture({ foreign, collapsed });
    const before = structuredClone(f.floating.state);
    assert.equal(f.c.swap(f.old.id, f.info), true);
    assert.equal(f.old.disposed, true, 'old socket/xterm is disposed');
    assert.deepEqual(f.saves[0], { ...before, id: f.next.id }, 'save new id before old pane disposal or reload');
    await new Promise(setImmediate);
    assert.equal(f.floating.pane, f.next);
    assert.equal(f.floating.owns(f.next), true);
    assert.equal(f.floating.placeholder, f.slot, 'unmounted replacement reuses original source slot');
    assert.deepEqual(f.floating.state, { ...before, id: f.next.id });
    assert.deepEqual(f.pins, [[f.next.id, true]]);
    assert.deepEqual(f.events, ['terminals-changed']);
    assert.deepEqual(f.focused, [], 'replacement must not move focus out of the floating frame');
    if (foreign) {
      assert.equal(f.c.app.terms.size, 0, 'foreign terminal never enters selected workspace catalog');
      assert.equal(f.c.termCtx.size, 0);
      assert.deepEqual(f.renders, [], 'foreign context never renders into selected workspace');
    } else {
      assert.equal(f.tab.tree.id, f.next.id);
      assert.equal(f.tab.focus, f.next.key);
    }
  });
});

test('terminal replacements ignore missing metadata and terminals on another host', () => {
  const f = replacementFixture({ foreign: true });
  assert.equal(f.c.swap(f.old.id, {}), false);
  f.old.hostID = 'other-host';
  assert.equal(f.c.swap(f.old.id, f.info), false);
  assert.equal(f.old.disposed, undefined);
  assert.deepEqual(f.saves, []);
});

test('swapTerminal reads real TerminalPane ctx getter before replace() nulls floating.pane and attaches synchronously before renderContext', () => {
  const f = replacementFixture({ foreign: false, collapsed: false });
  // Simulate returning from another workspace where termCtx does NOT have old.id,
  // and old.ctx is the real getter reading floating.state.ctx while floating.owns(this) is true.
  f.c.termCtx.clear();
  Object.defineProperty(f.old, 'ctx', {
    get() { return f.floating.owns(this) ? f.floating.state.ctx : f.c.termCtx.get(this.id); },
  });
  let ownedAtRender = null;
  f.c.renderContext = (ctx) => {
    ownedAtRender = f.floating.owns(f.next);
    f.renders.push(ctx);
  };
  assert.equal(f.c.swap(f.old.id, f.info), true);
  assert.deepEqual(f.renders, [binding.ctx], 'renderContext receives floating.state.ctx, never undefined');
  assert.equal(ownedAtRender, true, 'floating.owns(next) is already true when renderContext runs');
  assert.equal(f.c.app.terms.get(f.next.id)?.hostID, binding.hostID, 'replacement info carries hostID');
});

test('a late old-terminal resolve cannot replace the restarted floating terminal', async () => {
  const f = replacementFixture();
  let finishOld;
  f.floating.env.resolve = () => new Promise(resolve => { finishOld = resolve; });
  const pending = f.floating.resolve();
  f.floating.replace(f.next.id);
  f.floating.env.resolve = async () => f.next;
  await f.floating.resolve();
  finishOld(f.old);
  await pending;
  assert.equal(f.floating.pane, f.next);
  assert.equal(f.floating.state.id, f.next.id);
});

// The quote command must recover a floating source only when the palette's
// existing restoreFocus protocol asks for it. Execute the real keyboard,
// focusedPane, FloatingTerminal.hasFocus and palette close/choose/list methods.
const quoteFocusRead = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const quoteFocusBetween = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `extract ${start}`);
  return source.slice(a, b);
};
const quoteFocusModules = source => source.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
class QuoteFocusElement {
  constructor(name, parent = null, { pane = '', xterm = false } = {}) {
    this.name = name; this.parent = parent; this.dataset = pane ? { pane } : {};
    this.pane = pane; this.xterm = xterm; this.isConnected = true;
  }
  contains(el) { for (let p = el; p; p = p.parent) if (p === this) return true; return false; }
  closest(selector) {
    if (selector === '.pane') { for (let p = this; p; p = p.parent) if (p.pane) return p; }
    if (selector === '.xterm') { for (let p = this; p; p = p.parent) if (p.xterm) return p; }
    return null;
  }
  focus() { quoteFocusContext.document.activeElement = this; }
  remove() {
    if (this.contains(quoteFocusContext.document.activeElement)) quoteFocusContext.document.activeElement = quoteFocusContext.document.body;
    this.isConnected = false;
  }
}
const quoteFocusBody = new QuoteFocusElement('body');
const quoteAgentEl = new QuoteFocusElement('agent-pane', quoteFocusBody, { pane: 'agent-A' });
const quoteAgentText = new QuoteFocusElement('agent-textarea', new QuoteFocusElement('agent-xterm', quoteAgentEl, { xterm: true }));
const quoteFloatingEl = new QuoteFocusElement('floating', quoteFocusBody);
const quoteShellEl = new QuoteFocusElement('shell-pane', quoteFloatingEl, { pane: 'shell-B' });
const quoteShellText = new QuoteFocusElement('shell-textarea', new QuoteFocusElement('shell-xterm', quoteShellEl, { xterm: true }));
const quoteFocusTerm = text => ({
  hasSelection: () => true, getSelection: () => text,
  getSelectionPosition: () => ({ start: { x: 0, y: 0 }, end: { x: text.length, y: 0 } }),
  buffer: { active: { type: 'normal' } },
});
const quoteAgent = { id: 'agent-A', key: 'agent-A', kind: 'terminal', blocks: true, agent: { run: 'A' }, info: { alive: true },
  term: quoteFocusTerm('OLD-AGENT-A 中文旧选区'), label: () => 'Agent A', hasNativeFocus: () => false };
const quoteShell = { id: 'shell-B', key: 'shell-B', kind: 'terminal', blocks: true, agent: null, info: { alive: true },
  term: quoteFocusTerm('NEW-SHELL-B 中文新选区'), label: () => 'Shell B', hasNativeFocus: () => false };
const quoteFocusStaged = [], quoteFocusStore = new Map();
const quoteFocusContext = vm.createContext({
  pendingNewTab: null,
  console, QuoteFocusElement, quoteFocusBody, quoteAgent, quoteShell, quoteShellText, quoteFloatingEl,
  document: { body: quoteFocusBody, activeElement: quoteFocusBody, removeEventListener() {}, querySelectorAll() { return []; } },
  window: {}, dialog: { remove() {} }, // 208's close() also owns a dialog handle.
  isMac: true, dialogOpen: () => false, menuOpen: () => false, consumeDialogShortcut: () => false, isImeOwned: () => false, keyName: key => key,
  withTerminalAlias: specs => specs, displaySpec: specs => specs[0], codeKey: code => code.replace(/^Key/, ''),
  parseKey: () => ({ key: 'L', mod: true, ctrl: false, shift: true, alt: false }),
  h: () => ({}), icon: () => ({}), highlight: text => text,
  floatingRect: value => value, sanitizeFloatingTerminal: value => value, trackPointer: () => {},
  app: { ws: {}, projects: [], ui: { ctx: 'ctx' } }, terminalQuote,
  focusRef: () => ({ hostID: 'host', wsID: 'ws' }), stillFocused: () => true, navigationIntent: () => () => true,
  turnFor: async () => null, sourceName: pane => pane.label(), codeReferenceTarget: () => quoteAgent,
  addQuote: (id, quote) => {
    const source = quote.text.includes('NEW-SHELL-B') ? 'shell-B' : quote.text.includes('OLD-AGENT-A') ? 'agent-A' : 'unknown';
    quoteFocusStaged.push({ id, source, quote });
    return true;
  },
  toast: message => { throw new Error(message); }, terminalMenuExtras: [],
  store: { get: (_key, fallback) => quoteFocusStore.get(_key) ?? fallback, set: (key, value) => quoteFocusStore.set(key, value) },
  KEYWORDS: {}, newDot: () => null, matchEntry: () => ({ score: 1, pos: [], via: '' }), whyText: () => '当前不可用',
  orderCommandRows: rows => rows, settingCommands: () => [], shortcutList: () => [], pushRecent: () => [],
});
for (const [name, source] of [
  ['commands.js', quoteFocusModules(quoteFocusRead('commands.js'))],
  ['focus.js', quoteFocusModules(quoteFocusBetween(quoteFocusRead('focus.js'), 'export function findFocusTarget', '\n// True when both nodes'))],
  ['floating-terminal.js', quoteFocusModules(viewSource)],
  ['focusedPane.js', quoteFocusModules(quoteFocusBetween(terminalSource, 'export function focusedPane()', '\nasync function copyText'))],
  ['quote.js', quoteFocusModules(quoteFocusBetween(quoteFocusRead('quote.js'), 'export async function quoteSelection(p) {', '\n// FT131-01'))],
]) vm.runInContext(source, quoteFocusContext, { filename: name });
const quotePaletteClose = quoteFocusBetween(quoteFocusRead('palette.js'), '  function close(restore = true) {', '\n  function paint()');
const quotePaletteChoose = quoteFocusBetween(quoteFocusRead('palette.js'), '  function choose(target) {', '\n  function refreshItems()');
const quotePaletteCommands = quoteFocusBetween(quoteFocusRead('palette.js'), '  function updateCommands(q) {', '\n  function update() {');
vm.runInContext(`
  const panes = new Map([['agent-A', quoteAgent], ['shell-B', quoteShell]]);
  const paneOf = id => panes.get(id);
  const spaces = new Map([['ctx', { order: ['agent-A', 'shell-B'] }]]);
  const tab = { id: 'tab', focus: 'agent-A' };
  const cur = () => 'ctx', T = () => ({ tabs: [tab], active: tab.id }), leafKeys = () => ['agent-A'];
  let floating = null, open = null, input = null, updateSeq = 0, back = null, prev = null, prevTarget = null;
  let items = [], baseItems = [], extraItems = [], sel = 0, hidden = 0, shortcutsOnly = false, commandQuery = null;
  const unwatch = [], CMD_RECENT_KEY = 'loom.cmdRecent', why = { hidden: false, textContent: '' };
  const mark = () => {}, onKey = () => {}, refreshItems = () => { items = [...baseItems, ...extraItems]; sel = 0; };
  register('plainCommand', { title: 'Plain command', run: () => {} });
  const allCommands = () => [get('quoteSelection'), get('plainCommand')];
  let focusAtCommandRun = null;
  const runCommand = id => { focusAtCommandRun = focusedPane()?.id || null; return run(id); };
  ${quotePaletteClose}
  ${quotePaletteChoose}
  ${quotePaletteCommands}
  globalThis.quoteFocusReview = {
    setFloating(on) {
      floating = on ? Object.assign(Object.create(FloatingTerminal.prototype), { pane: quoteShell, el: quoteFloatingEl }) : null;
      tab.focus = on ? 'agent-A' : 'shell-B';
      spaces.get('ctx').order = on ? ['agent-A', 'shell-B'] : ['shell-B', 'agent-A'];
      document.activeElement = quoteShellText;
      back?.remove(); back = null; open = null;
    },
    keydown() {
      let prevented = false;
      onKeyDown({ code: 'KeyL', metaKey: true, ctrlKey: false, altKey: false, shiftKey: true, target: quoteShellText,
        preventDefault() { prevented = true; }, stopPropagation() {} });
      return prevented;
    },
    openPalette() {
      prev = document.activeElement; prevTarget = null;
      const palette = new QuoteFocusElement('palette', quoteFocusBody);
      input = new QuoteFocusElement('palette-input', palette);
      back = new QuoteFocusElement('backdrop', quoteFocusBody); palette.parent = back;
      document.activeElement = input; open = { input }; updateCommands('');
      return { focused: focusedPane()?.id || null, rows: items.length, why: items[0]?.why || '' };
    },
    choose(id = 'quoteSelection') {
      const index = items.findIndex(it => it.id === id);
      if (index < 0) throw new Error('missing palette row ' + id);
      choose(index); return focusAtCommandRun;
    },
    isOpen() { return !!open; },
  };
`, quoteFocusContext, { filename: 'quote-palette-fixture.js' });
const quoteFocusReview = quoteFocusContext.quoteFocusReview;

test('quote direct shortcut and palette preserve their terminal source and restore the opener', async t => {
  if (!vm.SourceTextModule) {
    await runNodeTests(['--jitless', '--experimental-vm-modules', '--test', '--test-concurrency=1',
      '--test-name-pattern=quote direct shortcut and palette preserve', fileURLToPath(import.meta.url)], {
      timeout: 15000,
      expectedNames: ['quote direct shortcut and palette preserve their terminal source and restore the opener'],
    });
    return;
  }
  await t.test('direct keydown reads the focused floating shell', () => {
    quoteFocusStaged.length = 0; quoteFocusReview.setFloating(true);
    assert.equal(quoteFocusReview.keydown(), true);
    assert.deepEqual(quoteFocusStaged.map(({ id, source }) => ({ id, source })), [{ id: 'agent-A', source: 'shell-B' }]);
    assert.match(quoteFocusStaged[0].quote.text, /^以下引用自 Shell B · 选取于 \d{2}:\d{2} 的输出：\n```text\nNEW-SHELL-B 中文新选区\n```$/);
    assert.equal(quoteFocusContext.document.activeElement, quoteShellText);
  });
  for (const floating of [false, true]) await t.test(`${floating ? 'floating' : 'regular'} palette close/run`, async () => {
    quoteFocusStaged.length = 0; quoteFocusReview.setFloating(floating);
    const opened = quoteFocusReview.openPalette(), atRun = quoteFocusReview.choose();
    await new Promise(setImmediate);
    if (floating) assert.equal(opened.focused, 'agent-A', 'the palette really takes focus from the floating shell');
    assert.equal(atRun, 'shell-B');
    assert.deepEqual(quoteFocusStaged.map(({ id, source }) => ({ id, source })), [{ id: 'agent-A', source: 'shell-B' }]);
    assert.match(quoteFocusStaged[0].quote.text, /^以下引用自 Shell B · 选取于 \d{2}:\d{2} 的输出：\n```text\nNEW-SHELL-B 中文新选区\n```$/);
    assert.equal(quoteFocusContext.document.activeElement, quoteShellText, 'closing restores the original terminal input');
    assert.equal(quoteFocusReview.isOpen(), false);
  });
  await t.test('a command without restoreFocus still restores the original terminal opener', () => {
    quoteFocusStaged.length = 0; quoteFocusReview.setFloating(true); quoteFocusReview.openPalette();
    assert.equal(quoteFocusReview.choose('plainCommand'), 'shell-B');
    assert.equal(quoteFocusStaged.length, 0);
    assert.equal(quoteFocusContext.document.activeElement, quoteShellText);
    assert.equal(quoteFocusReview.isOpen(), false);
  });
  for (const floating of [false, true]) await t.test(`${floating ? 'floating' : 'regular'} palette successor dialog inherits the terminal opener`, async () => {
    const p = await overlayPage();
    const opener = p.terminal;
    if (floating) p.document.body.append(p.util.h('div.floating-terminal', opener.parentNode));
    opener.focus();
    const commandSources = [];
    let pendingDialog;
    p.commands.register('successorDialog', { title: 'Open successor dialog', run: () => {
      commandSources.push(p.document.activeElement);
      pendingDialog = (async () => {
        await Promise.resolve();
        return p.ui.modal({ title: 'Successor dialog', body: p.util.h('input', { 'aria-label': 'successor field' }) });
      })();
    } });
    p.palette.openPalette('commands', 'Open successor dialog');
    const paletteInput = p.document.activeElement;
    assert.notEqual(paletteInput, opener);
    p.dispatch(paletteInput, 'keydown', { key: 'Enter', code: 'Enter' });
    assert.equal(commandSources.length, 1);
    assert.equal(commandSources[0], opener, 'the command starts from the original terminal');
    assert.equal(p.palette.paletteOpen(), false);
    await new Promise(setImmediate);
    assert.equal(paletteInput.isConnected, false);
    assert.equal(p.ui.dialogOpen(), true);
    const field = p.document.activeElement;
    assert.equal(field.getAttribute('aria-label'), 'successor field');
    p.dispatch(field, 'keydown', { key: 'Escape', code: 'Escape' });
    assert.equal(await pendingDialog, null);
    assert.equal(p.ui.dialogOpen(), false);
    assert.equal(p.document.activeElement, opener, 'the successor dialog inherits the terminal, not the removed palette input');
  });
});

function layoutPerfFixture() {
  const saves = [];
  const rafQueue = [];
  let rafSeq = 0;
  const winListeners = new Map();
  let roCallback = null;
  let mainRect = { left: 280, top: 34, right: 1400, height: 836 };
  let sideRect = { right: 280 };
  let sideOffsetWidth = 280;
  let getElementCalls = 0;

  function makeStyle(writes) {
    const store = {};
    return new Proxy(store, {
      set(target, prop, value) {
        writes.push([prop, value]);
        target[prop] = value;
        return true;
      },
    });
  }

  function makeEl(tag, attrs = {}) {
    const classes = new Set();
    const listeners = new Map();
    const styleWrites = [];
    const el = {
      tag,
      isConnected: true,
      hidden: Boolean(attrs.hidden),
      disabled: false,
      title: attrs.title || '',
      textContent: '',
      attrs: { ...attrs },
      styleWrites,
      style: makeStyle(styleWrites),
      children: [],
      classList: {
        add(c) { classes.add(c); },
        remove(c) { classes.delete(c); },
        contains(c) { return classes.has(c); },
        toggle(c, force) {
          const on = force === undefined ? !classes.has(c) : Boolean(force);
          if (on) classes.add(c); else classes.delete(c);
          return on;
        },
      },
      setAttribute(k, v) { this.attrs[k] = v; },
      getAttribute(k) { return this.attrs[k]; },
      addEventListener(type, fn) {
        if (!listeners.has(type)) listeners.set(type, []);
        listeners.get(type).push(fn);
      },
      dispatch(type, event) {
        for (const fn of listeners.get(type) || []) fn(event);
      },
      replaceChildren(...kids) { this.children = kids; },
      replaceWith() { this.isConnected = false; },
      remove() { this.isConnected = false; },
      focus() {},
      contains() { return false; },
      closest() { return null; },
    };
    return el;
  }

  const mainEl = {
    isConnected: true,
    getBoundingClientRect: () => ({ ...mainRect }),
  };
  const sideEl = {
    isConnected: true,
    get offsetWidth() { return sideOffsetWidth; },
    getBoundingClientRect: () => ({ ...sideRect }),
  };

  const doc = {
    hidden: false,
    activeElement: null,
    body: {
      children: [],
      classList: { add() {}, remove() {} },
      append(...els) { this.children.push(...els); },
    },
    getElementById(id) {
      getElementCalls++;
      if (id === 'main') return mainEl;
      if (id === 'sidebar') return sideEl;
      return null;
    },
  };

  const win = {
    addEventListener(type, fn) {
      if (!winListeners.has(type)) winListeners.set(type, []);
      winListeners.get(type).push(fn);
    },
    dispatch(type) {
      for (const fn of winListeners.get(type) || []) fn();
    },
  };

  const c = vm.createContext({
    document: doc,
    window: win,
    ResizeObserver: class {
      constructor(cb) { roCallback = cb; }
      observe() {}
      disconnect() {}
    },
    requestAnimationFrame(fn) {
      const id = ++rafSeq;
      rafQueue.push({ id, fn, cancelled: false });
      return id;
    },
    cancelAnimationFrame(id) {
      for (const item of rafQueue) if (item.id === id) item.cancelled = true;
    },
    h: (tag, attrs, ...kids) => {
      const isAttrObj = attrs && typeof attrs === 'object' && !attrs.tag && !Array.isArray(attrs);
      const el = makeEl(tag, isAttrObj ? attrs : {});
      if (tag.includes('floating-terminal-trigger')) {
        Object.defineProperty(el, 'offsetWidth', { get() { return el.classList.contains('new-activity') ? 120 : 110; } });
        Object.defineProperty(el, 'offsetHeight', { get() { return 36; } });
      }
      el.children = isAttrObj ? kids : [attrs, ...kids].filter(Boolean);
      return el;
    },
    icon: name => ({ tag: 'svg', name }),
    floatingRect,
    sanitizeFloatingTerminal,
    trackPointer: () => () => {},
  });
  vm.runInContext(viewSource.slice(viewSource.indexOf('export class')).replace('export class', 'this.FloatingTerminal = class'), c);

  const env = {
    save: s => saves.push(structuredClone(s)),
    pin() {},
    returnPane() {},
    search() {},
    focus() {},
    dragEnded() {},
    layoutChanged() {},
  };
  const floating = new c.FloatingTerminal(env);

  let boundsCalls = 0;
  let placeCalls = 0;
  const origBounds = floating.bounds.bind(floating);
  const origPlace = floating.place.bind(floating);
  floating.bounds = () => { boundsCalls++; return origBounds(); };
  floating.place = r => { placeCalls++; return origPlace(r); };

  let currentLabel = 'Shell 1';
  const pane = {
    kind: 'terminal',
    hostID: 'host-a',
    ws: 'ws-a',
    id: 'term-1',
    ctx: 'root:/repo',
    el: makeEl('div.pane'),
    host: { offsetWidth: 100 },
    label: () => currentLabel,
    ensureOpen() {},
    refit() {},
    focus() {},
    connect() {},
  };

  return {
    floating, pane, saves, win,
    setLabel: v => { currentLabel = v; },
    setMainRect: r => { mainRect = { ...mainRect, ...r }; },
    triggerResizeObserver: () => roCallback(),
    flushRaf: () => {
      const items = rafQueue.splice(0);
      for (const item of items) if (!item.cancelled) item.fn();
    },
    counts: () => ({
      bounds: boundsCalls,
      place: placeCalls,
      elWrites: floating.el.styleWrites.length,
      triggerWrites: floating.trigger.styleWrites.length,
      getElementCalls,
    }),
    resetCounts: () => {
      boundsCalls = 0;
      placeCalls = 0;
      floating.el.styleWrites.length = 0;
      floating.trigger.styleWrites.length = 0;
      getElementCalls = 0;
    },
  };
}

test('paint skips layout on repeated title updates (open & collapsed) and re-layouts on collapse, show and collapsed activity', () => {
  const f = layoutPerfFixture();
  f.floating.open(f.pane);
  assert.ok(f.counts().elWrites > 0, 'initial open places el');

  // Repeated title updates while open: 0 bounds/place/style writes
  f.resetCounts();
  for (let i = 0; i < 5; i++) {
    f.setLabel(`Shell ${i}`);
    f.floating.paint();
  }
  assert.equal(f.floating.title.textContent, 'Shell 4 · /repo');
  assert.equal(f.counts().bounds, 0, 'open title paint must not call bounds()');
  assert.equal(f.counts().place, 0, 'open title paint must not call place()');
  assert.equal(f.counts().elWrites, 0);

  // Collapse triggers layout & positions trigger without touching el.style
  f.resetCounts();
  f.floating.collapse();
  assert.equal(f.counts().bounds, 1);
  assert.equal(f.counts().place, 1);
  assert.equal(f.counts().elWrites, 0, 'collapsed placement must not write el.style');
  assert.ok(f.counts().triggerWrites > 0, 'collapsed placement writes trigger.style');
  const leftBeforeDot = parseFloat(f.floating.trigger.style.left);

  // Repeated title updates while collapsed: 0 bounds/place/style writes
  f.resetCounts();
  for (let i = 0; i < 5; i++) {
    f.setLabel(`Collapsed ${i}`);
    f.floating.paint();
  }
  assert.equal(f.counts().bounds, 0, 'collapsed title paint must not call bounds()');
  assert.equal(f.counts().place, 0, 'collapsed title paint must not call place()');
  assert.equal(f.counts().elWrites, 0);
  assert.equal(f.counts().triggerWrites, 0);

  // Collapsed noteOutput toggles activity dot width (+10px) -> re-anchors trigger.style.left without writing el.style
  f.resetCounts();
  f.floating.noteOutput(f.pane);
  assert.equal(f.counts().bounds, 1, 'collapsed activity transition must re-layout trigger');
  assert.equal(f.counts().place, 1);
  assert.equal(f.counts().elWrites, 0, 'collapsed activity re-layout must not write el.style');
  assert.ok(f.counts().triggerWrites > 0);
  const leftAfterDot = parseFloat(f.floating.trigger.style.left);
  assert.equal(leftAfterDot, leftBeforeDot - 10, 'trigger.style.left shifts left by activity dot width');

  // Subsequent noteOutput while already active is a no-op
  f.resetCounts();
  f.floating.noteOutput(f.pane);
  assert.equal(f.counts().bounds, 0);
  assert.equal(f.counts().triggerWrites, 0);

  // show() transitions collapsed -> open and runs layout
  f.resetCounts();
  f.floating.show();
  assert.equal(f.counts().bounds, 1);
  assert.equal(f.counts().place, 1);
});

test('place memoizes unchanged geometry and updates el.style after expanding when bounds changed while collapsed', () => {
  const f = layoutPerfFixture();
  f.floating.open(f.pane);

  // Repeated layout with unchanged bounds skips style writes and reuses cached DOM refs
  f.resetCounts();
  f.floating.layout();
  assert.equal(f.counts().bounds, 1);
  assert.equal(f.counts().getElementCalls, 0, 'bounds() reuses connected cached DOM refs');
  assert.equal(f.counts().elWrites, 0, 'place() skips el.style writes when geometry is unchanged');

  // Collapse and resize container while collapsed
  f.floating.collapse();
  f.resetCounts();
  f.floating.layout();
  assert.equal(f.counts().triggerWrites, 0, 'place() skips trigger.style writes when trigger coords are unchanged');

  f.setMainRect({ right: 900, height: 500 });
  f.resetCounts();
  f.win.dispatch('resize');
  f.win.dispatch('resize');
  assert.equal(f.counts().bounds, 0, 'window resize is rAF-coalesced');
  f.flushRaf();
  assert.equal(f.counts().bounds, 1, 'multiple window resizes coalesce into one layout');
  assert.equal(f.counts().elWrites, 0, 'el.style is not written while collapsed');
  assert.ok(f.counts().triggerWrites > 0, 'trigger.style updates for resized bounds');

  // ResizeObserver cancels pending rAF and runs synchronously
  f.setMainRect({ right: 820, height: 480 });
  f.resetCounts();
  f.win.dispatch('resize');
  f.triggerResizeObserver();
  assert.equal(f.counts().bounds, 1, 'ResizeObserver runs synchronously');
  f.flushRaf();
  assert.equal(f.counts().bounds, 1, 'ResizeObserver cancelled pending window resize rAF');

  // Expanding updates el.style to match the bounds that changed while collapsed
  f.resetCounts();
  f.floating.show();
  assert.equal(f.counts().bounds, 1);
  assert.ok(f.counts().elWrites > 0, 'show() updates el.style after bounds changed while collapsed');
  assert.ok(parseFloat(f.floating.el.style.left) + parseFloat(f.floating.el.style.width) <= 820 - 8);

  // Close cancels pending rAF and resets memo state
  f.win.dispatch('resize');
  f.floating.close({ focus: false });
  f.resetCounts();
  f.flushRaf();
  assert.equal(f.counts().bounds, 0, 'close() cancels pending layout rAF');
});

test('keyboard move/resize calls bounds() once per keydown and saves synchronously', () => {
  const f = layoutPerfFixture();
  f.floating.open(f.pane);
  f.saves.length = 0;

  for (const [control, key, expectedField] of [[f.floating.move, 'ArrowLeft', 'x'], [f.floating.resize, 'ArrowDown', 'height']]) {
    const before = f.floating.state.rect[expectedField];
    const savesBefore = f.saves.length;
    f.resetCounts();
    let prevented = false;
    control.dispatch('keydown', { key, shiftKey: false, preventDefault() { prevented = true; } });
    assert.equal(prevented, true);
    assert.equal(f.counts().bounds, 1, `${key} calls bounds() exactly once`);
    assert.equal(f.counts().place, 1);
    assert.ok(f.counts().elWrites > 0);
    assert.notEqual(f.floating.state.rect[expectedField], before);
    assert.equal(f.saves.length, savesBefore + 1, `${key} saves synchronously`);
    assert.deepEqual(f.saves.at(-1).rect, f.floating.state.rect);
  }

  // Ignored while dragging
  f.floating.dragging = true;
  f.resetCounts();
  const savesBeforeDrag = f.saves.length;
  f.floating.move.dispatch('keydown', { key: 'ArrowRight', shiftKey: false, preventDefault() {} });
  assert.equal(f.counts().bounds, 0, 'keydown ignored while dragging');
  assert.equal(f.saves.length, savesBeforeDrag);
});
