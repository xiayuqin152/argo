import assert from 'node:assert/strict';
import vm from 'node:vm';
import { questionFields } from '../../js/agent-reply.js';
import fs from 'node:fs/promises';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { NodeSearchWorker } from '../termsrch-worker-node.mjs';
import { ChatWindow } from '../../js/agent-chat-window.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { askChoices, askLabels } from '../../js/ask-model.js';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';
import * as teamModel from '../../js/team-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const flush = () => new Promise((resolve) => setImmediate(resolve));
const workers = [];

async function createHarness(hidden, { search = false, mac = true, scrollback = 5000 } = {}) {
  const root = new URL('../../js/', import.meta.url).pathname;
  const file = root + 'team.js';
  const source = await fs.readFile(file, 'utf8');
  const timers = new Map(), requests = [], observers = [], resizeObservers = [];
  const state = { paneVisible: true };
  const dom = createDOM();
  const { document, window, Node, dispatch } = dom;
  document.hidden = hidden;
  Object.defineProperty(document, 'visibilityState', { get: () => document.hidden ? 'hidden' : 'visible' });
  document.emit = () => dispatch(document, 'visibilitychange');
  // The shared DOM fixture has selection ranges and bubbling focusout. Supply
  // the input.select()/non-bubbling blur used by xterm's helper textarea here.
  Node.prototype.select = function () { this.setSelectionRange(0, this.value.length); };
  document.addEventListener('focusout', e => dispatch(e.target, 'blur'), true);
  const noop = () => {};
  class FakeTerminal extends Terminal {
    constructor(options) {
      super({ cols: 8, rows: 3, allowProposedApi: true, ...options });
      this.writes = []; this.resets = 0;
      this.addons = []; this.disposedAddons = []; this.events = new Map();
      this.inputCalls = []; this.inputBindings = 0; this.decorations = new Set();
    }
    loadAddon(addon) { this.addons.push(addon); addon.activate?.(this); }
    write(text) { this.writes.push(text); }
    reset() { this.resets++; super.reset(); this.clearSelection(); }
    get textarea() { return this.fixtureTextarea; }
    open(host) {
      this.fixtureTextarea = document.createElement('textarea');
      const xterm = document.createElement('div'); xterm.className = 'xterm';
      xterm.append(this.textarea); host.append(xterm);
    }
    focus() { this.textarea?.focus(); }
    dispose() {
      for (const addon of this.addons) { addon.dispose?.(); this.disposedAddons.push(addon); }
      this.textarea?.parentNode.remove();
      super.dispose();
      this.disposed = true;
    }
    input(text) { this.inputCalls.push(text); }
    onData() { this.inputBindings++; return { dispose: noop }; }
    onBinary() { this.inputBindings++; return { dispose: noop }; }
    onUserInput() { this.inputBindings++; return { dispose: noop }; }
    listen(name, fn) {
      const callbacks = this.events.get(name) || new Set();
      this.events.set(name, callbacks); callbacks.add(fn);
      return { dispose: () => callbacks.delete(fn) };
    }
    onWriteParsed(fn) { return this.listen('write', fn); }
    onResize(fn) { return this.listen('resize', fn); }
    onLineFeed(fn) { return this.listen('line', fn); }
    onCursorMove(fn) { return this.listen('cursor', fn); }
    async setBuffer(rows) {
      // Keep the real buffer/line events required by SearchBufferReader.
      // Only DOM rendering, selection and decorations use the inert adapter.
      super.reset();
      const text = rows.map((row, i) => {
        const cells = typeof row === 'string' ? [...row] : row.cells;
        return (i && !row.wrapped ? '\r\n' : '') + cells.map(cell => Array.isArray(cell) ? cell[0] : cell).join('');
      }).join('');
      await new Promise(resolve => super.write(text, resolve));
      for (const fn of this.events.get('write') || []) fn();
    }
    getSelectionPosition() { return this.selection; }
    hasSelection() { return !!this.selection; }
    getSelection() {
      if (!this.selection) return '';
      const { start, end } = this.selection;
      let text = '';
      for (let y = start.y; y <= end.y; y++) {
        const line = this.buffer.active.getLine(y);
        if (y > start.y && !line.isWrapped) text += '\n';
        text += line.translateToString(false, y === start.y ? start.x : 0, y === end.y ? end.x : this.cols);
      }
      return text;
    }
    clearSelection() { this.selection = undefined; }
    select(x, y, length) { this.selection = { start: { x, y }, end: { x: (x + length) % this.cols, y: y + Math.floor((x + length) / this.cols) } }; }
    scrollLines(n) { super.scrollLines(n); }
    registerMarker(offset) { return { line: this.buffer.active.baseY + this.buffer.active.cursorY + offset, dispose: noop }; }
    registerDecoration(options) {
      const disposeListeners = new Set();
      const decoration = { ...options, onRender: () => ({ dispose: noop }),
        onDispose: fn => { disposeListeners.add(fn); return { dispose: () => disposeListeners.delete(fn) }; },
        dispose: () => { this.decorations.delete(decoration); for (const fn of [...disposeListeners]) fn(); },
      };
      this.decorations.add(decoration); return decoration;
    }
  }
  class FakeIntersectionObserver {
    constructor(fn) { this.fn = fn; observers.push(this); }
    observe(el) { this.el = el; }
    disconnect() { this.disconnected = true; }
    fire(isIntersecting) { this.fn([{ isIntersecting }]); }
  }
  const paneMap = new Map(), tab = { id: 'tab', focus: '', tree: {} };
  const spaces = new Map([['ctx', { order: [], el: document.body }]]);
  const app = { settings: { termScrollback: scrollback }, terms: new Map() };
  const context = vm.createContext({
    ...dom, console, queueMicrotask, AbortController, navigator: { platform: mac ? 'MacIntel' : 'Linux x86_64', userAgent: mac ? 'Macintosh' : 'Linux', language: 'zh-CN' },
    localStorage: dom.storage, sessionStorage: dom.storage,
    IntersectionObserver: FakeIntersectionObserver,
    ResizeObserver: class { constructor() { resizeObservers.push(this); } observe() {} disconnect() { this.disconnected = true; } },
    setTimeout(fn, ms) { const id = nextTimer++; timers.set(id, { fn, ms }); return id; },
    clearTimeout(id) { timers.delete(id); },
    routing: { panes: paneMap, spaces, tab, document },
  });
  let nextTimer = 1, createTranscript, util;
  // Execute onFocus and focusedPane unchanged; transcript keeps its real kind
  // and key, and is registered only in the normal pane map, never app.terms.
  const terminalSource = await fs.readFile(root + 'terminals.js', 'utf8');
  const section = (text, start, end) => {
    const a = text.indexOf(start), b = text.indexOf(end, a);
    assert.ok(a >= 0 && b > a, `production section ${start}`);
    return text.slice(a, b);
  };
  const routing = new vm.SourceTextModule(`
    const {panes, spaces, tab, document} = globalThis.routing;
    const pendingNewTab = null, floating = null, cur = () => 'ctx', T = () => ({active: tab.id, tabs: [tab]});
    const activeTab = () => tab, zoomKey = () => null, isFloating = () => false;
    const tabOf = () => tab, saveUiNow = () => {}, renderTabs = () => {};
    const $$ = (selector, root) => root.querySelectorAll(selector), bus = {emit() {}};
    ${section(terminalSource, 'export const paneKey =', '\n')}
    ${section(terminalSource, 'const leaves =', 'function replaceLeaf')}
    ${section(terminalSource, 'function onFocus(key)', '// ---------- command blocks')}
    ${section(terminalSource, 'export function focusedPane()', 'async function copyText')}
    export const isActivePane = ({
      ${section(terminalSource, '    isActivePane: (pane) => {', '\n  });\n  installTermHints')}
    }).isActivePane;
    export {onFocus as notePaneFocus};
  `, { context, identifier: root + '__transcript_focus_fixture__.js' });
  await routing.link(noop); await routing.evaluate();
  const special = {
    './api.js': { api: {}, apiFor: () => ({ taskTranscript: (id, since, generation) => new Promise((resolve, reject) => requests.push({ id, since, generation, resolve, reject })) }) },
    './host-client.js': { activeHostID: () => 'host-a', createTerminalSearchWorker: () => {
      const worker = new NodeSearchWorker(); workers.push(worker); return worker;
    } },
    './agents.js': { memberExtras: [], memberOrder: [], teamHeaderExtras: [] },
    './tasks.js': { progressExtras: [] },
    './terminals.js': { registerPaneType: (_kind, def) => { createTranscript = def.create; }, visiblePane: () => state.paneVisible,
      notePaneFocus: routing.namespace.notePaneFocus, focusedPane: routing.namespace.focusedPane },
    './team-model.js': teamModel,
    './term-fit.js': { OverlayScrollbarFitAddon: class { fit() {} } },
    './term-scheme.js': { bindXtermTheme: () => noop, currentScheme: () => ({ mode: 'dark' }) },
    './state.js': { app },
    './ui.js': { dialogOpen: () => false, menuOpen: () => false, consumeDialogShortcut: () => false },
    './util.js': null,
  };
  const real = new Set(['team.js', 'polling.js', 'termsrch.js', 'termsrch-model.js', 'dependency-error.js', 'termsrch-addon.js', 'termsrch-client.js', 'termsrch-reader.js', 'ime.js', 'commands.js', 'keylabel.js', 'shortcuts-model.js', 'terminal-themes.js', 'terminal-theme-data.js'].map(file => root + file));
  for (const file of ['addon-search.mjs', 'deferred-reflow.mjs']) real.add(fileURLToPath(new URL('../../vendor/xterm/' + file, import.meta.url)));
  const modules = new Map();
  const texts = [source, ...await Promise.all(['termsrch.js', 'commands.js'].map(f => fs.readFile(root + f, 'utf8')))];
  function names(specifier) {
    return texts.flatMap(text => [...text.matchAll(/import\s+\{([^}]+)\}\s+from\s+'([^']+)'/g)]
      .filter(match => match[2] === specifier)
      .flatMap(match => match[1].split(',').map(name => name.trim().split(/\s+as\s+/)[0]).filter(Boolean)));
  }
  function synthetic(identifier, exports) {
    assert.ok(exports, `fixture exports for ${identifier}`);
    return new vm.SyntheticModule(Object.keys(exports), function () {
      for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
    }, { context, identifier });
  }
  // Use the real DOM builder and bus with their unrelated imports stubbed.
  const utilSource = await fs.readFile(root + 'util.js', 'utf8');
  util = new vm.SourceTextModule(utilSource, { context, identifier: root + 'util.js' });
  await util.link(specifier => synthetic(specifier, {
    './clis.js': { cliIcon: noop }, './cli-brand-icons.js': { CLI_BRAND_PATHS: {} }, './perf.js': { count: noop },
    './page-state.js': { hydratePageState: noop, mirrorWrite: noop }, './fuzzy.js': { fuzzy: noop },
    './time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map(key => [key, String])),
  }[specifier]));
  await util.evaluate(); modules.set(root + 'util.js', util);
  async function link(specifier, referencingModule) {
    const identifier = fileURLToPath(specifier.startsWith('/vendor/')
      ? new URL('../..' + specifier, import.meta.url)
      : new URL(specifier, pathToFileURL(referencingModule?.identifier || file)));
    if (modules.has(identifier)) return modules.get(identifier);
    const pending = (async () => {
      if (specifier === '/vendor/xterm/xterm.mjs') return synthetic(identifier, { Terminal: FakeTerminal });
      if (real.has(identifier)) {
        return new vm.SourceTextModule(await fs.readFile(identifier, 'utf8'), { context, identifier });
      }
      return synthetic(identifier, { ...Object.fromEntries(names(specifier).map(name => [name, noop])), ...(special[specifier] || {}) });
    })();
    modules.set(identifier, pending);
    return pending;
  }

  const module = await link('./team.js');
  await module.link(link); await module.evaluate();
  const newPane = (id = 'task-1') => {
    const pane = createTranscript({ id }, 'ctx');
    paneMap.set(pane.key, pane); document.body.append(pane.el);
    return pane;
  };
  const pane = newPane();
  let commands, termsrch;
  if (search) {
    const browserSource = await fs.readFile(root + 'browser.js', 'utf8');
    const main = await fs.readFile(root + 'main.js', 'utf8');
    const entry = new vm.SourceTextModule(`
      import {isMac} from './util.js'; import {register, commandSource, run as runCommand} from './commands.js';
      import {focusedPane} from './terminals.js';
      import {openTerminalSearch, canStepTerminalSearch, stepTerminalSearch} from './termsrch.js';
      const settingsOpen = () => false, focusSettingsSearch = () => false, inShell = () => false;
      const nativeFocus = new Map(), lastPointerPane = null;
      ${section(browserSource, 'const focusedBrowser =', 'const shortcutEnabled =')}
      ${section(browserSource, "register('find',", '// K-05:')}
      ${section(browserSource, 'const findingPane =', "register('browserFocusAddress',")}
      const needCtx = () => true, showChanges = () => { throw new Error('unexpected diff'); };
      ${main.split('\n').find(line => line.startsWith('const C = '))}
      ${section(main, "C('gitPanel',", "C('save',")}
    `, { context, identifier: root + '__transcript_command_fixture__.js' });
    await entry.link(link); await entry.evaluate();
    commands = (await modules.get(root + 'commands.js')).namespace;
    termsrch = (await modules.get(root + 'termsrch.js')).namespace;
    // The real close path restores focus only for the active layout pane.
    termsrch.installTermSearch({ register: commands.register, isMac: util.namespace.isMac,
      focusedPane: routing.namespace.focusedPane, isActivePane: routing.namespace.isActivePane });
    commands.installKeys();
  }
  return {
    pane, document, requests, timers, state, app, dispatch, commands, termsrch, window, newPane, resizeObservers,
    focus: routing.namespace.focusedPane,
    observer: observers[0],
    running: { generation: 1, next: 0, text: '', status: 'running', ended: false },
    finished: { generation: 1, next: 0, text: '', status: 'done', ended: true },
    fireTimers() { const all = [...timers.values()]; timers.clear(); for (const timer of all) timer.fn(); },
    async settleSearch() {
      do {
        await pane.searchAddon?.navigationTail;
        await flush();
      } while (pane.searchAddon?.navigationTail);
    },
  };
}

async function checkPageVisibility() {
  const h = await createHarness(true);
  h.observer.fire(true);
  await flush();
  assert.equal(h.requests.length, 0, 'hidden page: no initial transcript read');

  h.document.hidden = false; h.document.emit();
  await flush();
  assert.equal(h.requests.length, 1);
  h.pane.poll(); h.pane.poll();
  assert.equal(h.requests.length, 1, 'explicit polls share the active read');

  h.document.hidden = true; h.document.emit();
  h.document.hidden = false; h.document.emit();
  h.requests[0].resolve(h.running);
  await flush();
  assert.equal(h.requests.length, 2, 'visible resume during a read queues exactly one fresh read');

  h.document.hidden = true; h.document.emit();
  h.requests[1].resolve(h.running);
  await flush();
  assert.equal(h.timers.size, 0, 'the answer that landed hidden starts no timer');
  h.fireTimers();
  await flush();
  assert.equal(h.requests.length, 2);

  h.document.hidden = false; h.document.emit();
  await flush();
  assert.equal(h.requests.length, 3);
  h.requests[2].resolve(h.running);
  await flush();
  assert.deepEqual([...h.timers.values()].map((timer) => timer.ms), [1000]);
  h.document.hidden = true; h.document.emit();
  assert.equal(h.timers.size, 0, 'hidden clears the one-second timer');
  h.fireTimers();
  await flush();
  assert.equal(h.requests.length, 3);

  h.document.hidden = false; h.document.emit();
  await flush();
  assert.equal(h.requests.length, 4);
  h.requests[3].resolve(h.finished);
  await flush();
  assert.equal(h.timers.size, 0);
  h.pane.dispose();
  assert.equal(h.observer.disconnected, true);
}

async function checkPaneVisibility() {
  const h = await createHarness(false);
  h.observer.fire(true);
  await flush();
  assert.equal(h.requests.length, 1);
  h.requests[0].resolve(h.running);
  await flush();
  assert.equal(h.timers.size, 1);

  h.state.paneVisible = false;
  h.fireTimers();
  await flush();
  assert.equal(h.requests.length, 1, 'a switched-away tab does not read even before IO delivery');
  assert.equal(h.timers.size, 0);
  h.observer.fire(false);

  h.state.paneVisible = true;
  h.observer.fire(true);
  await flush();
  assert.equal(h.requests.length, 2, 'showing the pane reads immediately');
  h.requests[1].resolve(h.running);
  await flush();
  assert.equal(h.timers.size, 1);

  h.observer.fire(false);
  assert.equal(h.timers.size, 0, 'collapsing the pane clears its timer');
  h.fireTimers();
  await flush();
  assert.equal(h.requests.length, 2);
  h.observer.fire(true);
  await flush();
  assert.equal(h.requests.length, 3);
  h.requests[2].resolve(h.finished);
  await flush();
  h.pane.dispose();
}

async function checkEmptyPages() {
  const h = await createHarness(false);
  h.observer.fire(true);
  await flush();
  const respond = async (page) => { h.requests.at(-1).resolve(page); await flush(); };
  const next = async () => { h.fireTimers(); await flush(); };
  const page = (next, text) => ({ generation: 7, next, text, status: 'done', ended: true });

  await respond(page(100, 'first\n'));
  await next();
  assert.equal(h.requests.length, 2);
  await respond(page(200, ''));
  assert.equal(h.pane.poller.live, true, '空文本页游标已推进，不是 EOF');
  assert.equal(h.pane.term.writes.some((text) => text.startsWith('■ 任务')), false, '中间页不能提前写结束标记');
  await next();
  assert.equal(h.requests.length, 3, '继续读取最终回复所在页');
  await respond(page(300, 'final reply\n'));
  await next();
  assert.equal(h.requests.length, 4);
  await respond(page(300, ''));
  assert.equal(h.pane.poller.live, false, '同 generation 游标不再推进才是真正 EOF');
  assert.equal(h.timers.size, 0);
  await next();
  assert.equal(h.requests.length, 4, 'EOF 后不再轮询');
  assert.deepEqual(h.requests.map((r) => [r.since, r.generation]), [[0, undefined], [100, 7], [200, 7], [300, 7]]);
  assert.ok(h.pane.term.writes.includes(teamModel.termText('final reply\n')));
  assert.equal(h.pane.term.writes.filter((text) => text.startsWith('■ 任务')).length, 1);
  h.pane.dispose();
}

async function checkGenerationChange() {
  const h = await createHarness(false);
  h.observer.fire(true);
  await flush();
  const respond = async (generation, next, text) => { h.requests.at(-1).resolve({ generation, next, text, status: 'done', ended: true }); await flush(); };
  const next = async () => { h.fireTimers(); await flush(); };

  await respond(3, 10, 'old\n');
  const initialResets = h.pane.term.resets;
  await next();
  await respond(4, 20, '');
  assert.equal(h.pane.term.resets, initialResets + 1, '换 generation 时清空旧日志');
  assert.equal(h.pane.poller.live, true, '新 generation 的空文本页仍要按新游标续读');
  await next();
  await respond(4, 40, 'new final\n');
  await next();
  await respond(4, 40, '');
  assert.equal(h.pane.poller.live, false);
  assert.deepEqual(h.requests.map((r) => [r.since, r.generation]), [[0, undefined], [10, 3], [20, 4], [40, 4]]);
  assert.ok(h.pane.term.writes.includes(teamModel.termText('new final\n')));
  assert.equal(h.pane.term.writes.filter((text) => text.startsWith('■ 任务')).length, 1);
  h.pane.dispose();
}


async function query(h, text) {
  const ui = h.pane.searchUI;
  ui.input.value = text; h.dispatch(ui.input, 'input');
  await h.settleSearch();
  return ui;
}
const position = term => JSON.parse(JSON.stringify(term.getSelectionPosition()));
const listenerCount = node => [...node.listeners.values()].reduce((n, list) => n + list.length, 0);
const terminalListenerCount = term => [...term.events.values()].reduce((n, callbacks) => n + callbacks.size, 0);

async function checkSearchEntry(mac) {
  const scrollback = mac ? 5000 : 20000;
  const h = await createHarness(false, { search: true, mac, scrollback });
  const { pane, document } = h;
  pane.focus();
  assert.equal(h.focus(), pane, 'real focus tracking resolves the transcript');
  assert.equal(pane.kind, 'transcript');
  assert.equal(pane.key, 'transcript:task-1');
  assert.equal(h.app.terms.size, 0, 'no fake global terminal identity');
  assert.equal(pane.term.options.disableStdin, true);
  assert.equal(pane.term.options.scrollback, scrollback, 'transcript uses the configured scrollback limit');
  assert.equal(h.commands.get('find').enabled(), true);
  const key = h.dispatch(pane.term.textarea, 'keydown', { key: 'f', code: 'KeyF', metaKey: mac, ctrlKey: !mac, shiftKey: !mac });
  assert.equal(key.defaultPrevented, true, 'production key dispatcher accepts the platform find binding');
  assert.ok(pane.searchUI, 'the user key opens the actual terminal search UI');
  const ui = pane.searchUI;
  assert.equal(document.activeElement, ui.input);
  assert.equal(h.window.loom.command('find'), true, 'native/menu entry reuses find');
  assert.equal(pane.searchUI, ui, 'reopening focuses the existing bar');

  const ansi = '\x1b[31m命中\x1b[0m\n';
  pane.accept({ generation: 1, next: 20, text: ansi, status: 'running', ended: false });
  assert.equal(pane.term.writes.at(-1), teamModel.termText(ansi), 'ANSI is passed intact to xterm');
  await pane.term.setBuffer(['hit one', 'hit two', 'abcdwxyz', { cells: [...'key tail'], wrapped: true },
    { cells: [['命', 2], ['', 0], ['中', 2], ['', 0], ' ', 'h', 'i', 't'] }]);
  await query(h, 'hit');
  assert.equal(ui.count.textContent, '1/3');
  assert.equal(position(pane.term).start.y, 0);
  h.dispatch(ui.input, 'keydown', { key: 'Enter', code: 'Enter' });
  await h.settleSearch();
  assert.equal(ui.count.textContent, '2/3');
  assert.equal(position(pane.term).start.y, 1);
  h.dispatch(ui.input, 'keydown', { key: 'Enter', code: 'Enter', shiftKey: true });
  await h.settleSearch();
  assert.equal(ui.count.textContent, '1/3');
  ui.prevBtn.click();
  await h.settleSearch();
  assert.equal(ui.count.textContent, '3/3', 'previous wraps to the last parsed row');
  ui.nextBtn.click();
  await h.settleSearch();
  assert.equal(ui.count.textContent, '1/3');
  await query(h, 'xyzkey');
  assert.equal(ui.count.textContent, '1/1', 'real addon matches a soft wrapped line');
  assert.deepEqual(position(pane.term), { start: { x: 5, y: 2 }, end: { x: 3, y: 3 } });
  await query(h, '命中');
  assert.equal(ui.count.textContent, '1/1', 'search uses parsed wide Chinese cells');
  assert.deepEqual(position(pane.term), { start: { x: 0, y: 4 }, end: { x: 4, y: 4 } });
  pane.term.clearSelection();
  await query(h, 'hit');
  const esc = h.dispatch(ui.input, 'keydown', { key: 'Escape', code: 'Escape' });
  assert.equal(esc.defaultPrevented, true);
  assert.equal(pane.searchUI, null);
  assert.equal(document.activeElement, pane.term.textarea, 'Esc restores read-only transcript focus');
  assert.equal(ui.el.isConnected, false);
  assert.equal(listenerCount(ui.input), 0, 'closing releases input and IME listeners');
  assert.equal(ui.off, null, 'closing removes the addon result subscription');
  assert.equal(pane.term.decorations.size, 0, 'closing releases all search decorations');
  assert.equal(h.termsrch.canStepTerminalSearch(pane), true);
  if (mac) {
    const next = h.dispatch(pane.term.textarea, 'keydown', { key: 'g', code: 'KeyG', metaKey: true });
    await h.settleSearch();
    assert.equal(next.defaultPrevented, true);
    assert.equal(position(pane.term).start.y, 1, 'Cmd+G continues after Esc');
    h.dispatch(pane.term.textarea, 'keydown', { key: 'g', code: 'KeyG', metaKey: true, shiftKey: true });
    await h.settleSearch();
    assert.equal(position(pane.term).start.y, 0, 'Shift+Cmd+G goes back');
  } else {
    const plain = h.dispatch(pane.term.textarea, 'keydown', { key: 'f', code: 'KeyF', ctrlKey: true });
    assert.equal(plain.defaultPrevented, false, 'plain Ctrl+F keeps the existing terminal shortcut contract');
    assert.equal(pane.searchUI, null);
  }
  assert.equal(h.window.loom.command('find'), true);
  await h.settleSearch();
  assert.equal(pane.searchUI.input.value, 'hit', 'reopen keeps the last query');
  const closeUI = pane.searchUI;
  h.dispatch(closeUI.input, 'compositionstart');
  h.dispatch(closeUI.input, 'compositionend');
  closeUI.el.querySelector('.ts-close').click();
  assert.equal(pane.searchUI, null);
  assert.equal(document.activeElement, pane.term.textarea, 'close button restores transcript focus');
  assert.equal(listenerCount(closeUI.input), 0);
  assert.deepEqual(pane.term.inputCalls, []);
  assert.equal(pane.term.inputBindings, 0, 'no PTY/worker input listener was installed');
  assert.equal(h.requests.length, 0, 'search never sends an API request');
  pane.dispose();
  assert.equal(pane.searchAddon, null);
  assert.equal(pane.term.disposedAddons.length, 2, 'xterm disposes fit and search addons');
  assert.equal(terminalListenerCount(pane.term), 0, 'addon listeners are disposed');
  assert.equal(listenerCount(pane.term.textarea), 0, 'resume blur listener is disposed');
  assert.equal(h.timers.size, 0);
}

async function checkSearchLifecycle() {
  const h = await createHarness(false, { search: true });
  const { pane } = h;
  pane.focus();
  pane.accept(h.running);
  await pane.term.setBuffer(Array.from({ length: 1005 }, () => 'hit'));
  h.window.loom.command('find');
  const ui = await query(h, 'hit');
  assert.equal(ui.count.textContent, '1/1000+', 'existing highlight cap and plus marker are reused');
  assert.equal(pane.term.decorations.size, 1001, '1000 background decorations plus one active result');
  h.dispatch(ui.input, 'compositionstart');
  const imeEsc = h.dispatch(ui.input, 'keydown', { key: 'Escape', code: 'Escape', isComposing: true });
  assert.equal(imeEsc.defaultPrevented, false);
  assert.equal(pane.searchUI, ui, 'IME owns Escape while composing');
  h.dispatch(ui.input, 'compositionend');

  pane.el.hidden = true; h.state.paneVisible = false; h.observer.fire(false);
  h.document.hidden = true; h.document.emit();
  assert.equal(h.requests.length, 0);
  assert.equal(pane.term.inputBindings, 0);
  pane.el.hidden = false; h.state.paneVisible = true;
  h.document.hidden = false; h.document.emit(); h.observer.fire(true);
  await flush();
  assert.equal(h.requests.length, 1, 'showing the pane resumes its existing read contract');
  h.requests[0].resolve(h.running); await flush();
  assert.equal(h.window.loom.command('find'), true);
  await h.settleSearch();
  assert.equal(pane.searchUI, ui);
  assert.equal(h.document.activeElement, ui.input, 'shown search bar regains keyboard focus');
  assert.equal(ui.input.value, 'hit', 'Find seeds the current single-line terminal selection');
  assert.equal(ui.count.textContent, '2/1000+', 'reseeding the existing query advances the real addon');
  assert.equal(position(pane.term).start.y, 1);
  ui.nextBtn.click();
  await h.settleSearch();
  assert.equal(ui.count.textContent, '3/1000+');
  assert.equal(position(pane.term).start.y, 2);

  const addon = pane.searchAddon, term = pane.term;
  pane.dispose();
  assert.equal(pane.searchUI, null, 'dispose closes the active search bar');
  assert.equal(ui.el.isConnected, false);
  assert.equal(listenerCount(ui.input), 0);
  assert.equal(term.disposedAddons.includes(addon), true, 'xterm owns addon release');
  assert.equal(terminalListenerCount(term), 0);
  assert.equal(term.decorations.size, 0);
  assert.equal(h.observer.disconnected, true);
  assert.equal(h.resizeObservers[0].disconnected, true);
  assert.equal((h.document.listeners.get('visibilitychange') || []).length, 0);
  assert.equal(h.timers.size, 0);
  assert.equal(h.termsrch.openTerminalSearch(pane), false, 'disposed pane cannot reopen search');

  const reopened = h.newPane('task-1');
  reopened.focus(); h.window.loom.command('find');
  assert.ok(reopened.searchUI, 'closing/recreating the same task gets a fresh search bar');
  assert.notEqual(reopened.searchAddon, addon);
  assert.equal(reopened.searchUI.input.value, '');
  reopened.dispose();
  assert.equal(h.timers.size, 0);
  assert.equal(h.app.terms.size, 0);
  assert.deepEqual(term.inputCalls, []);
}


async function checkSearchComposition() {
  for (const trailingInput of [false, true]) {
    const h = await createHarness(false, { search: true });
    const { pane } = h;
    let next;
    try {
      pane.focus();
      await pane.term.setBuffer(['old', '命中', '命中', 'old']);
      h.window.loom.command('find');
      const ui = await query(h, 'old');
      assert.equal(position(pane.term).start.y, 0);
      h.dispatch(ui.input, 'compositionstart');
      ui.input.value = 'ming';
      h.dispatch(ui.input, 'input', { isComposing: true });
      const cancel = h.dispatch(ui.input, 'keydown', { key: 'Escape', code: 'Escape' });
      assert.equal(cancel.defaultPrevented, false, 'candidate Escape keeps its native default');
      assert.equal(pane.searchUI, ui, 'candidate Escape keeps the search open');
      const confirm = h.dispatch(ui.input, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 229, isComposing: true });
      assert.equal(confirm.defaultPrevented, false, 'candidate confirmation keeps its native default');
      assert.equal(position(pane.term).start.y, 0, 'candidate confirmation does not navigate');
      ui.input.value = '命中';
      h.dispatch(ui.input, 'input', { isComposing: true });
      h.dispatch(ui.input, 'compositionend', { data: '命中' });
      await h.settleSearch();
      assert.equal(ui.state.query, '命中', 'compositionend commits the displayed query without a trailing input');
      assert.equal(ui.count.textContent, '1/2');
      assert.equal(position(pane.term).start.y, 1);
      if (trailingInput) {
        h.dispatch(ui.input, 'input', { isComposing: false });
        await h.settleSearch();
        assert.equal(position(pane.term).start.y, 1, 'a trailing input does not advance the committed match twice');
        assert.equal(ui.count.textContent, '1/2');
      }
      const redispatch = h.dispatch(ui.input, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13 });
      await h.settleSearch();
      assert.equal(redispatch.defaultPrevented, true);
      assert.equal(position(pane.term).start.y, 1, 'the confirming Enter redispatch does not navigate');
      h.dispatch(ui.input, 'keyup', { key: 'Enter', code: 'Enter', keyCode: 13 });
      h.dispatch(ui.input, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13 });
      await h.settleSearch();
      assert.equal(position(pane.term).start.y, 2, 'the next deliberate Enter navigates the committed Chinese query');
      h.dispatch(ui.input, 'keydown', { key: 'Enter', code: 'Enter', keyCode: 13, shiftKey: true });
      await h.settleSearch();
      assert.equal(position(pane.term).start.y, 1);

      if (trailingInput) {
        h.dispatch(ui.input, 'compositionstart');
        h.dispatch(ui.input, 'keydown', { key: 'Enter', keyCode: 229, isComposing: true });
        h.dispatch(ui.input, 'keyup', { key: 'Enter', keyCode: 13 });
        next = h.newPane('task-2');
        next.focus(); h.window.loom.command('find');
        const fresh = next.searchUI;
        assert.equal(listenerCount(ui.input), 0, 'switching search owner removes old composition and key listeners');
        ui.input.value = '迟到';
        h.dispatch(ui.input, 'compositionend', { data: '迟到' });
        h.dispatch(ui.input, 'input');
        h.dispatch(ui.input, 'keydown', { key: 'Escape' });
        h.fireTimers();
        assert.equal(ui.state.query, '命中');
        assert.equal(pane.searchBarLast, '命中');
        assert.equal(next.searchUI, fresh);
        assert.equal(fresh.ime.composing, false);
        assert.equal(fresh.ime.pending(), false);
        h.dispatch(fresh.input, 'compositionstart');
        next.dispose();
        fresh.input.value = '晚到';
        h.dispatch(fresh.input, 'compositionend', { data: '晚到' });
        h.dispatch(fresh.input, 'input');
        assert.equal(fresh.state.query, '');
        assert.equal(listenerCount(fresh.input), 0, 'dispose removes the committed-value listener too');
        next = null;
      } else {
        h.dispatch(ui.input, 'keydown', { key: 'Escape', code: 'Escape' });
        assert.equal(pane.searchUI, null, 'deliberate Escape still closes search');
        assert.equal(h.document.activeElement, pane.term.textarea);
      }
      assert.equal(h.requests.length, 0);
      assert.deepEqual(pane.term.inputCalls, []);
    } finally {
      next?.dispose();
      pane.dispose();
    }
    assert.equal(h.timers.size, 0);
  }
}

async function createChatHarness(count = 1) {
  const source = (await fs.readFile(new URL('../../js/agent-chat.js', import.meta.url), 'utf8'))
    .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function');
  const visible = new Set(), callbacks = new Map(), observers = [], listeners = new Set(), cards = new Map(), timers = new Map();
  const state = { hostID: 'host' };
  const counts = { rows: 0, writes: 0, reads: 0 }, decisions = []; let timerID = 0;
  const document = { hidden: false, querySelector: () => true, addEventListener(name, fn) { if (name === 'visibilitychange') listeners.add(fn); }, removeEventListener(_name, fn) { listeners.delete(fn); } };
  class Element {
    constructor(selector = '', attrs = {}) { this.selector = selector; this.children = []; this.dataset = {}; this.value = ''; this.classList = { add() {}, toggle() {} }; this.style = { setProperty() {} }; Object.assign(this, attrs); }
    addEventListener() {} removeEventListener() {} setAttribute() {} after() {} remove() {}
    append(...nodes) { this.children.push(...nodes); } prepend(...nodes) { this.children.unshift(...nodes); }
    replaceChildren(...nodes) { this.children = nodes; }
    querySelector() { return this; }
  }
  const h = (selector, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || attrs instanceof Element) { children.unshift(attrs); attrs = {}; }
    const node = new Element(selector, attrs); node.append(...children.filter(v => v != null)); return node;
  };
  const emit = (name, value) => { for (const fn of callbacks.get(name) || []) fn(value); };
  const forbidDecision = (host, method, id) => { decisions.push({ host, method, id }); throw Error(`unexpected ${method} from visibility fixture`); };
  const context = vm.createContext({ document, window: { localStorage: { getItem: () => null }, addEventListener() {}, removeEventListener() {} },
    h, icon: () => h('svg'), projectChat, ChatWindow, askChoices, askLabels, questionFields, createImeGuard, bindImeGuard,
    chatScope: () => 'chat', apiFor: (host) => ({
      approveAgentRequest: id => forbidDecision(host, 'approve', id), rejectAgentRequest: id => forbidDecision(host, 'reject', id),
      replyAgent: id => forbidDecision(host, 'reply', id),
    }), approvalSnapshotVersion: () => 1, chatElapsed: () => '1 秒', visiblePane: key => visible.has(key),
    activeHostID: () => state.hostID, app: { agents: { bound: () => cards } },
    bus: { on(name, fn) { if (!callbacks.has(name)) callbacks.set(name, new Set()); callbacks.get(name).add(fn); return () => callbacks.get(name).delete(fn); }, emit },
    ChatNavigation: class { constructor() { this.el = h('nav'); } reset() {} resume() {} pause() {} dispose() {} },
    IntersectionObserver: class { constructor(fn) { this.fn = fn; observers.push(this); } observe() {} disconnect() {} fire(visible) { this.fn([{ isIntersecting: visible }]); } },
    ResizeObserver: class { observe() {} disconnect() {} }, cancelAnimationFrame() {},
    clearTimeout: id => timers.delete(id), setTimeout: (fn, ms) => { const id = ++timerID; timers.set(id, { fn, ms }); return id; },
  });
  // Use the shipped shared card, not a replacement that guesses status or
  // grants approval. Its transport is private and rejects every decision.
  const approvalFile = new URL('../../js/agent-approvals.js', import.meta.url).pathname;
  const approval = new vm.SourceTextModule(await fs.readFile(approvalFile, 'utf8'), { context, identifier: approvalFile });
  const imports = {
    './util.js': { h, bus: context.bus }, './api.js': { apiFor: context.apiFor },
    './host-client.js': { activeClient: () => ({ hostID: state.hostID }), clientFor: ref => typeof ref === 'string' ? { hostID: ref } : ref },
    './events.js': { subscribeFeed() {}, unsubscribeFeed() {} },
    './ui.js': { toast: body => h('div.toast', body), toastError: (_prefix, error) => { throw error; } },
  };
  await approval.link(specifier => {
    const exports = imports[specifier]; assert.ok(exports, `approval fixture import ${specifier}`);
    return new vm.SyntheticModule(Object.keys(exports), function () {
      for (const [name, value] of Object.entries(exports)) this.setExport(name, value);
    }, { context, identifier: specifier });
  });
  await approval.evaluate(); context.agentApprovalCard = approval.namespace.agentApprovalCard;
  vm.runInContext(`${source}\nglobalThis.Chat = AgentChat;`, context);
  const chats = [];
  for (let i = 0; i < count; i++) {
    const id = `pane-${i}`, run = `run-${i}`;
    const pane = { id, key: `terminal:${id}`, hostID: 'host', ws: 'workspace', agent: { run, engine: 'claude' }, info: {}, head: h('head'), host: h('host'), el: h('pane'), markSeen() {}, flushOutbox() {}, refit() {} };
    const chat = new context.Chat(pane);
    chat.active = chat.visible = true; chat.el.hidden = false; chat.identity = { engine: 'claude', session: 'one', run };
    chat.identityKey = JSON.stringify(chat.identity); chat.saveDraft = chat.resizeInput = () => {};
    chat.api.terminalChat = async () => { counts.reads++; return { identity: chat.identity, items: [], start: 0, end: 0 }; };
    cards.set(run, { state: 'working', stateStartedAt: '2026-11-13T00:00:00Z' });
    const history = Array.from({ length: 1000 }, (_, n) => ({ id: `row-${n}`, type: 'message', role: 'assistant', text: 'message' }));
    chat.items = new Map(history.slice(-300).map(row => [row.id, row]));
    const values = chat.items.values.bind(chat.items);
    chat.items.values = function* () { for (const row of values()) { counts.rows++; yield row; } };
    chat.projection();
    for (const [node, key] of [[chat.runStatus, 'hidden'], [chat.sendBtn, 'title'], [chat.runText, 'textContent']]) {
      let value = node[key]; Object.defineProperty(node, key, { get: () => value, set: next => { counts.writes++; value = next; }, configurable: true });
    }
    chats.push(chat);
  }
  return { chats, observers, cards, visible, document, counts, timers, state, decisions,
    reset() { counts.rows = counts.writes = counts.reads = 0; },
    emit,
    page(hidden) { document.hidden = hidden; for (const fn of listeners) fn(); },
  };
}

const nodeText = node => typeof node === 'string' ? node : [node?.textContent || '', ...(node?.children || []).map(nodeText)].join(' ');
const descendants = node => [node, ...(node?.children || []).filter(child => child && typeof child === 'object').flatMap(descendants)];
const approvalItem = (chat, id, extra = {}) => ({ id, status: 'pending', workspace: chat.p.ws, run: chat.p.agent.run,
  terminal: chat.p.id, capability: 'write-global', summary: 'bounded approval fixture', details: '', ...extra });
function assertRejectedReceipt(chat, item) {
  assert.equal(chat.approvalItems.get(item.id)?.status, 'rejected', 'the exact decision stays in the host cache');
  const card = chat.approvals.children.find(node => node.dataset.approval === item.id);
  assert.ok(card, 'the originating chat keeps its receipt');
  assert.equal(card.dataset.status, 'rejected'); assert.ok(nodeText(card).includes('已拒绝'));
  const buttons = descendants(card).filter(node => node.selector?.startsWith('button'));
  const decisions = buttons.filter(node => node.children.includes('确认执行') || node.children.includes('拒绝'));
  assert.equal(decisions.length, 2);
  assert.ok(decisions.every(node => node.hidden && node.disabled), 'a receipt cannot offer another decision');
}

async function checkChatCounts() {
  const h = await createChatHarness(20); h.reset();
  h.emit('agents'); const hidden = { ...h.counts }; h.reset();
  h.visible.add(h.chats[0].p.key); h.emit('agents'); const shown = { ...h.counts }; h.reset();
  h.visible.add(h.chats[1].p.key); h.emit('agents'); const split = { ...h.counts }; h.reset();
  h.chats[0].visible = h.chats[1].visible = false; h.emit('agents'); const collapsed = { ...h.counts }; h.reset();
  h.chats[0].visible = h.chats[1].visible = true; h.state.hostID = 'other'; h.emit('agents'); const otherHost = { ...h.counts }; h.reset();
  h.state.hostID = 'host'; h.page(true); h.emit('agents'); const pageHidden = { ...h.counts };
  console.log({ hidden, shown, split, collapsed, otherHost, pageHidden });
  assert.deepEqual(hidden, { rows: 0, writes: 0, reads: 0 });
  assert.deepEqual(shown, { rows: 300, writes: 3, reads: 0 });
  assert.deepEqual(split, { rows: 600, writes: 3, reads: 0 }, 'only the newly shown pane writes its status');
  assert.deepEqual(collapsed, { rows: 0, writes: 0, reads: 0 });
  assert.deepEqual(otherHost, { rows: 0, writes: 0, reads: 0 });
  assert.deepEqual(pageHidden, { rows: 0, writes: 0, reads: 0 });
}

async function checkChatResume() {
  const h = await createChatHarness(), chat = h.chats[0], run = chat.p.agent.run;
  const text = nodeText;
  const question = n => h.cards.set(run, { state: 'waiting', ask: { kind: 'question', questionID: `q${n}`, text: `question ${n}`, options: [] } });
  chat.active = false; chat.visible = false; chat.mode = 'history'; h.visible.add(chat.p.key);
  question(1); h.reset(); chat.setActive(true);
  h.observers[0].fire(true);
  assert.ok(text(chat.cards).includes('question 1'), 'first display paints state when the pane becomes visible');
  h.visible.delete(chat.p.key); h.observers[0].fire(false);
  const previousCards = chat.cards.children; question(2); h.emit('agents');
  const item = approvalItem(chat, 'approval', { summary: 'hidden approval' });
  h.emit('agent-approval', { hostID: 'host', item });
  h.emit('agent-approval', { hostID: 'other', item: { ...item, summary: 'foreign host approval' } });
  assert.equal(chat.approvalItems.get(item.id), item, 'another host cannot replace the cached request');
  h.emit('agent-approval', { hostID: 'host', item: { ...item, id: 'foreign-workspace', workspace: 'other', summary: 'foreign workspace approval' } });
  h.emit('agent-approval', { hostID: 'host', item: { ...item, id: 'foreign-run', run: 'other', summary: 'foreign run approval' } });
  assert.equal(chat.cards.children, previousCards); assert.equal(chat.approvalItems.get('approval').summary, 'hidden approval');
  assert.ok(!text(chat.approvals).includes('hidden approval'));
  h.visible.add(chat.p.key); h.observers[0].fire(true);
  assert.ok(text(chat.cards).includes('question 2')); assert.ok(text(chat.approvals).includes('hidden approval'));
  assert.ok(!text(chat.approvals).includes('foreign'), 'only the matching host/workspace/run is rendered');
  assert.ok(text(chat.approvals).includes(item.id)); assert.ok(text(chat.approvals).includes(run));
  h.page(true); question(3); h.emit('agents'); assert.ok(text(chat.cards).includes('question 2'));
  h.page(false); assert.ok(text(chat.cards).includes('question 3'));
  chat.setActive(false); question(4); h.emit('agents'); chat.setActive(true);
  assert.ok(text(chat.cards).includes('question 4')); assert.equal(h.counts.reads, 0, 'history resumes without a new transcript read');
  h.cards.set(run, { state: 'waiting', ask: { kind: 'permission', questionID: 'permission', text: 'native permission',
    terminalOnly: '该权限仅由原终端确认', options: ['Allow'] } });
  h.emit('agents');
  assert.ok(text(chat.cards).includes('去终端批准')); assert.ok(text(chat.cards).includes('该权限仅由原终端确认'));
  assert.ok(!descendants(chat.cards).some(node => node.selector?.startsWith('button') && node.children.includes('Allow')));
  assert.deepEqual(h.decisions, [], 'visibility and user-request cards never answer native permissions or decide requests');
  chat.dispose();
}

async function checkApprovalRace() {
  const h = await createChatHarness(), chat = h.chats[0];
  h.visible.add(chat.p.key);
  const item = approvalItem(chat, 'approval-race');
  h.emit('agent-approval', { hostID: 'host', item });
  assert.equal(chat.approvalItems.size, 1);

  let resolveFirst;
  const first = new Promise((resolve) => { resolveFirst = resolve; });
  let reads = 0;
  chat.api.agentApprovals = () => ++reads === 1 ? first : Promise.resolve({ items: [] });
  const loading = chat.loadApprovals();
  h.emit('agent-approval', { hostID: 'host', item: { ...item, status: 'rejected' } });
  assertRejectedReceipt(chat, item);
  resolveFirst({ items: [item] }); // This list began before the decision arrived.
  await loading;

  assertRejectedReceipt(chat, item);
  assert.deepEqual(h.decisions, [], 'an old list cannot resubmit an already decided request');
  chat.dispose();
}

async function checkApprovalOverlap() {
  const h = await createChatHarness(), chat = h.chats[0];
  h.visible.add(chat.p.key);
  const item = approvalItem(chat, 'approval-overlap');
  h.emit('agent-approval', { hostID: 'host', item });
  let resolveFirst, resolveSecond, reads = 0;
  const first = new Promise((resolve) => { resolveFirst = resolve; });
  const second = new Promise((resolve) => { resolveSecond = resolve; });
  chat.api.agentApprovals = () => ++reads === 1 ? first : second;
  const older = chat.loadApprovals(), newer = chat.loadApprovals();
  h.emit('agent-approval', { hostID: 'host', items: [item], live: false, snapshot: 1 });
  resolveFirst({ items: [item] });
  await older;
  resolveSecond({ items: [] });
  await newer;
  assert.equal(chat.approvalItems.size, 0, 'an older list echo cannot block the newer empty list');

  h.emit('agent-approval', { hostID: 'host', items: [item], live: false, snapshot: 1 });
  assert.equal(chat.approvalItems.size, 0, 'a delayed old echo cannot overwrite the applied chat list');
  const later = { ...item, id: 'approval-newer-snapshot' };
  h.emit('agent-approval', { hostID: 'host', items: [later], live: false, snapshot: 2 });
  assert.equal(chat.approvalItems.has(later.id), true, 'a newer reconnect snapshot still updates the open chat');
  h.emit('agent-approval', { hostID: 'host', items: [], live: false, snapshot: 3 });
  assert.equal(chat.approvalItems.size, 0, 'an empty newer snapshot clears the chat without per-item echoes');
  h.emit('agent-approval', { hostID: 'host', items: [later], live: false, snapshot: 4 });
  assert.equal(chat.approvalItems.has(later.id), true);
  h.emit('agent-approval', { hostID: 'host', item: { ...later, status: 'rejected' }, live: true });
  assertRejectedReceipt(chat, later);
  h.emit('agent-approval', { hostID: 'host', items: [later], live: false, snapshot: 4 });
  assertRejectedReceipt(chat, later);
  h.emit('agent-approval', { hostID: 'host', items: [{ ...later, status: 'rejected' }], live: false, snapshot: 5 });
  assertRejectedReceipt(chat, later);
  assert.deepEqual(h.decisions, [], 'snapshot reconciliation has no approval authority');
  chat.dispose();
}

const scenarios = { 'search-mac': () => checkSearchEntry(true), 'search-other': () => checkSearchEntry(false), 'search-lifecycle': checkSearchLifecycle, 'search-ime': checkSearchComposition, page: checkPageVisibility, pane: checkPaneVisibility, pages: checkEmptyPages, generation: checkGenerationChange, 'chat-counts': checkChatCounts, 'chat-resume': checkChatResume, 'approval-race': checkApprovalRace, 'approval-overlap': checkApprovalOverlap };
const check = scenarios[process.argv[2]];
if (!check) throw new Error('用法：node --experimental-vm-modules transcript-hidden.vm.mjs <page|pane|pages|generation|search-mac|search-other|search-lifecycle|search-ime|chat-counts|chat-resume|approval-race|approval-overlap>');
try {
  await check();
  assert.ok(workers.every(worker => worker.terminated), 'disposed addons terminate their search Workers');
} finally {
  for (const worker of workers) worker.terminate();
  await Promise.all(workers.map(worker => worker.exited));
  console.log(JSON.stringify({ workers: workers.length, exitCodes: workers.map(worker => worker.exitCode) }));
}
console.log(`transcript ${process.argv[2]} hidden polling checks passed`);
