import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import * as M from '../../js/delivery-model.js';
import { HostScopedMap } from '../../js/host-client.js';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const deliverySource = read('delivery.js');

function section(source, start, end) {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section: ${start}`);
  return source.slice(a, b).replace(/^export /gm, '');
}

function makeFixture() {
  const dom = createDOM(), { document, window, Node } = dom;
  document.head = document.createElement('head');
  document.append(document.head);
  Node.prototype.insertBefore = function(node, before) {
    if (!before) return this.append(node);
    const i = this.childNodes.indexOf(before);
    assert.ok(i >= 0);
    node.remove();
    this.childNodes.splice(i, 0, node);
    node.parentNode = this;
  };
  Node.prototype.prepend = function(...nodes) {
    for (let i = nodes.length - 1; i >= 0; i--) this.insertBefore(nodes[i], this.childNodes[0] || null);
  };
  Node.prototype.setRangeText = function(text, start = this.selectionStart ?? this.value.length, end = this.selectionEnd ?? start, mode = 'end') {
    const val = this.value || '';
    this.value = val.slice(0, start) + text + val.slice(end);
    const caret = mode === 'start' ? start : start + text.length;
    this.selectionStart = this.selectionEnd = caret;
  };
  function h(selector, ...parts) {
    const props = parts[0] && typeof parts[0] === 'object' && !(parts[0] instanceof Node) ? parts.shift() : {};
    const node = document.createElement(selector.split(/[.#]/)[0] || 'div');
    for (const match of selector.matchAll(/([.#])([\w-]+)/g)) {
      if (match[1] === '#') node.id = match[2]; else node.classList.add(match[2]);
    }
    for (const [k, v] of Object.entries(props)) {
      if (k.startsWith('on') && typeof v === 'function') node[k] = v;
      else if (k === 'dataset') Object.assign(node.dataset, v);
      else if (k === 'hidden') node.hidden = !!v;
      else if (k === 'disabled') node.disabled = !!v;
      else if (k === 'checked') node.checked = !!v;
      else if (v != null && v !== false) node.setAttribute(k, v === true ? '' : v);
    }
    for (const p of parts.flat()) if (p != null && p !== false) node.append(p);
    return node;
  }

  let host = 'host-a';
  class ScopedHostMap extends HostScopedMap {
    constructor(hostFn = () => host, ...rest) { super(hostFn, ...rest); }
  }
  const panes = new Map(), floatingPanes = new Map();
  const focusCalls = [], writes = [], menuCalls = [], chipFactories = [], storageListeners = [];
  const storeData = new Map();
  const localStore = {
    getItem: k => storeData.get(k) ?? null,
    setItem: (k, v) => storeData.set(k, String(v)),
  };
  const win = {
    localStorage: localStore,
    sessionStorage: { getItem: () => null, setItem() {} },
    addEventListener: (ev, fn) => { if (ev === 'storage') storageListeners.push(fn); },
  };
  const app = { wsId: 'ws-a', ws: { id: 'ws-a', roots: [] }, agents: new Map(), terms: new Map(), ui: { ctx: 'c' } };
  const handlers = new Map();
  const bus = {
    on(type, fn) { if (!handlers.has(type)) handlers.set(type, new Set()); handlers.get(type).add(fn); return () => handlers.get(type).delete(fn); },
    emit(type, ...args) { for (const fn of [...(handlers.get(type) || [])]) fn(...args); },
  };

  function makePane(id, run, { floating = false } = {}) {
    const el = h('section.pane'), head = h('header.pane-head'), acts = h('div.acts');
    head.append(acts);
    el.append(head);
    document.body.append(el);
    const headUpdaters = [];
    const pane = {
      id, hostID: host, ws: 'ws-a', kind: 'terminal', floating,
      agent: run ? { run, engine: 'claude', profile: 'Claude Code' } : null,
      info: { cwd: '/repo', alive: true, title: id },
      el, head,
      label: () => id,
      refit() {},
      focus() { focusCalls.push(id); },
      onHeadUpdate(fn) { headUpdaters.push(fn); },
      fireHeadUpdate() { for (const fn of headUpdaters) fn(pane); },
    };
    if (floating) floatingPanes.set(id, pane); else panes.set(id, pane);
    if (run) app.agents.set(run, { run, terminal: id, engine: 'claude', state: 'working', queued: 0, nativeHistory: 0 });
    return pane;
  }

  const hostApi = {
    enqueue: async (...args) => { writes.push(['enqueue', ...args]); return { delivered: true }; },
    upload: async (...args) => { writes.push(['upload', ...args]); return [{ path: '/tmp/a.txt' }]; },
    complete: async () => [],
    completeSessions: async () => [],
    sessionRef: async () => ({ title: 'ref', text: 'ref-text' }),
    pasteImage: async (f) => ({ path: `/tmp/${f.name || 'img.png'}` }),
    queue: async () => ({ items: [] }),
  };
  let addQuoteImpl = () => true;
  let htmlToMarkdownImpl = () => ({ text: '' });
  let pastedImagesImpl = () => ({ images: [], dropped: 0, unsupported: [] });

  const sandbox = {
    ...dom, document, window: win, localStore, sessionStore: win.sessionStorage,
    M, app, bus, h, HostScopedMap: ScopedHostMap, resourceKey: (h, k, id) => `${h}:${k}:${id}`,
    activeHostID: () => host, hostIdentity: () => host,
    apiFor: () => hostApi,
    allPanes: () => [...panes.values()],
    paneOf: (id) => panes.get(id) || floatingPanes.get(id) || null,
    paneChips: chipFactories,
    composerAddons: [],
    icon: () => h('span'), cliLabel: x => x || 'Claude', cliLogo: () => h('span'),
    isMac: false, shortcutOf: () => 'Ctrl+Shift+M',
    deferRender: () => false, count() {}, renderSidebar() {}, agentName: x => x,
    openQueue() {}, focusTerminal: id => focusCalls.push(id),
    setTime() {}, whenText: () => '刚刚',
    toast() {}, toastError() {}, errorLine: e => e.message, showError() {},
    contextMenu: (...args) => menuCalls.push(args), promptDialog: async () => null, confirmDialog: async () => true,
    quotaResetAt: () => null, coldSend: () => null, wakeupPlaceholder: () => '',
    maskField: () => () => {}, slashTable: async () => [{ name: 'compact', desc: '压缩' }],
    createImeGuard: () => ({ ownsKeyDown: () => false }), bindImeGuard() {},
    debounce: fn => { const d = (...a) => fn(...a); d.cancel = () => {}; return d; },
    soon: fn => fn,
    codeContextFor: () => null, pinnedCodeContexts: () => [], prepareCodeContext: async () => null,
    preparePins: async () => [], finishCodeContext() {}, finishPins() {}, renderCodeContexts() {},
    addQuote: (...args) => addQuoteImpl(...args), foreignReference: () => null, codeContextLabel: () => '',
    withCodeContext: t => t, joinCodeContexts: () => '', needsCodeText: () => false,
    deliverEach: async (_d, ts, fn) => Promise.all(ts.map(async t => ({ ...t, r: await fn(t) }))),
    sendSummary: () => ({ kind: 'delivered', state: 'ok' }),
    sendTargets: (runs, self) => runs.map(r => r === self.run ? { key: r, run: r, terminal: self.terminal } : { key: r, run: r }),
    retargetDrops: t => t, codeRefFor: () => '',
    deliver: async (...args) => { writes.push(['deliver', ...args]); return { ok: true, delivered: true }; },
    targetCwd: () => '/repo', targetEngine: () => 'claude',
    resumePasteBar: () => ({ el: h('div'), typed() {}, gate: async () => true }),
    hasFiles: () => false, isVscodeDrag: () => false, vscodePaths: () => [], safeForTerminal: () => true,
    dropText: () => '', checkFiles: () => '',
    pastedImages: (...args) => pastedImagesImpl(...args),
    tooManyImagesText: () => '', clipboardImageFile: () => null, unsupportedImagesText: () => '',
    DOMParser: class { parseFromString(html) { return { body: html }; } },
    htmlToMarkdown: (...args) => htmlToMarkdownImpl(...args), richSummary: () => '已转为 Markdown', RICH_MAX: 65536,
    newAttemptID: () => 'att-1', LINK_WAIT_MS: 20000, writesPaused: () => false,
    questionAnswered() {},
    viewImage: async () => {}, inlineURL: () => '', ensureStylesheet() {}, asset: x => x, modal: async () => null,
    URL: { createObjectURL: () => 'blob:x', revokeObjectURL() {} },
    Image: class { decode() { return Promise.reject(new Error('headless')); } },
    setTimeout, clearTimeout, Date, FormData, File: class { constructor(parts, name, opts) { this.parts = parts; this.name = name; this.type = opts?.type || ''; } },
    Object, Set, Map, WeakMap, Array, Promise, Error, JSON, Math, String, Number,
  };

  const code = [
    section(deliverySource, 'const queuedOf =', '// deliver('),
    section(deliverySource, 'function badge(', '\naddAgentRowExtra'),
    section(deliverySource, 'function render() {', '\nconst renderSoon'),
    section(deliverySource, 'const composers =', '\nexport const composerAddons ='),
    section(deliverySource, 'export function toggleComposer(', '\nregister(\'agentComposer\''),
    'globalThis.exports = { render, toggleComposer, closeComposer, composers, setDiscussOn, discussTags };',
  ].join('\n');
  const ctx = vm.createContext(sandbox);
  vm.runInContext(code, ctx, { filename: 'delivery-fallback-shell.js' });
  return {
    ...ctx.exports, makePane, app, hostApi, focusCalls, writes, menuCalls, chipFactories, storageListeners, storeData,
    dispatch: dom.dispatch,
    setHost: (hId) => { host = hId; },
    setAddQuote: (fn) => { addQuoteImpl = fn; },
    setHtmlToMarkdown: (fn) => { htmlToMarkdownImpl = fn; },
    setPastedImages: (fn) => { pastedImagesImpl = fn; },
  };
}

test('UX-14: render() closes open composer without refocusing and hides 讨论中 when Agent exits to fallback shell (including floating panes)', () => {
  const f = makeFixture();
  const pane = f.makePane('t1', 'run-1');
  const floating = f.makePane('t-float', 'run-float', { floating: true });
  for (const p of [pane, floating]) {
    const tag = f.chipFactories[0](p);
    assert.ok(tag);
    p.head.append(tag);
  }
  f.setDiscussOn('run-1', true);
  f.setDiscussOn('run-float', true);
  f.render();
  assert.ok(pane.head.querySelector('.dq-toggle'));
  assert.equal(f.toggleComposer('t1', true, { focus: false }), true);
  assert.equal(f.toggleComposer('t-float', true, { focus: false }), true);
  assert.equal(f.composers.has('t1'), true);
  assert.equal(f.composers.has('t-float'), true);
  assert.equal(f.discussTags.get(pane).hidden, false);

  // Release both panes back to plain fallback shells.
  pane.agent = null;
  floating.agent = null;
  f.render();

  assert.equal(pane.head.querySelector('.dq-toggle'), null, '.dq-toggle removed on fallback shell');
  assert.equal(f.composers.has('t1'), false, 'docked composer closed on fallback shell');
  assert.equal(f.composers.has('t-float'), false, 'floating composer closed by sweep');
  assert.equal(f.discussTags.get(pane).hidden, true, '讨论中 hidden on docked pane');
  assert.equal(f.discussTags.get(floating).hidden, true, '讨论中 hidden on floating pane');
  assert.deepEqual(f.focusCalls, [], 'closing composer on fallback shell MUST NOT push focus into fallback shell PTY');
});

test('UX-14: pane.onHeadUpdate hides 讨论中 immediately and composer actions refuse to write or throw after Agent exit', async () => {
  const f = makeFixture();
  const pane = f.makePane('t2', 'run-2');
  const tag = f.chipFactories[0](pane);
  pane.head.append(tag);
  f.setDiscussOn('run-2', true);
  assert.equal(tag.hidden, false);

  assert.equal(f.toggleComposer('t2', true, { focus: false }), true);
  const comp = f.composers.get('t2');
  comp.ta.value = '/compact';
  const sendBtn = comp.el.querySelector('.dq-send');
  const nowBtn = comp.el.querySelector('.dq-now');
  const laterBtn = comp.el.querySelector('.dq-later-btn');
  const asFileBtn = comp.el.querySelector('.dq-as-file');

  // Agent exits to fallback shell before render() runs!
  pane.agent = null;
  pane.fireHeadUpdate();
  assert.equal(tag.hidden, true, 'onHeadUpdate immediately hides 讨论中');

  // sync() must not throw TypeError on p.agent === null.
  assert.doesNotThrow(() => comp.sync());

  // Clicking send / interject / later / sendAsFile closes composer with refocus:false and sends nothing.
  for (const btn of [sendBtn, nowBtn, laterBtn, asFileBtn]) {
    if (!f.composers.has('t2')) {
      pane.agent = { run: 'run-2', engine: 'claude', profile: 'Claude Code' };
      f.toggleComposer('t2', true, { focus: false });
      pane.agent = null;
    }
    const cur = f.composers.get('t2');
    cur.ta.value = 'x'.repeat(10);
    await btn.onclick?.();
    assert.equal(f.composers.has('t2'), false, 'stale composer closes on interaction');
  }
  assert.deepEqual(f.writes, [], 'zero writes dispatched after agent release');
  assert.deepEqual(f.menuCalls, [], 'laterMenu does not open after agent release');
  assert.deepEqual(f.focusCalls, [], 'no refocus into fallback shell PTY');
});

test('UX-14: render() closes stale composer when pane rebinds to a different managed run', () => {
  const f = makeFixture();
  const pane = f.makePane('t3', 'run-old');
  f.render();
  assert.equal(f.toggleComposer('t3', true, { focus: false }), true);
  assert.equal(f.composers.get('t3').run, 'run-old');

  pane.agent = { run: 'run-new', engine: 'codex', profile: 'Codex' };
  f.app.agents.set('run-new', { run: 'run-new', terminal: 't3', engine: 'codex', state: 'done', queued: 0, nativeHistory: 0 });
  f.render();
  assert.equal(f.composers.has('t3'), false, 'stale run-old composer closed on rebind');
  assert.deepEqual(f.focusCalls, [], 'rebind close uses refocus: false');
});

test('delivery-picksession-race-and-paste-drafts: pickSession captures ws and guards host/workspace/close/replace races on resolve & reject', async t => {
  const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(setImmediate); };
  for (const race of ['host', 'workspace', 'close', 'replace', 'exit']) {
    for (const fail of [false, true]) {
      await t.test(`${race}/${fail ? 'reject' : 'resolve'}`, async () => {
        const f = makeFixture();
        const pane = f.makePane('t-sess', 'run-sess');
        const quotes = [];
        f.setAddQuote((...args) => { quotes.push(args); return true; });
        const refCalls = [];
        let settleRef;
        f.hostApi.completeSessions = async () => [{ id: 's1', engine: 'claude', cli: 'Claude', title: 'Old Chat', updated: '2026-12-01T00:00:00Z', source: 'src' }];
        f.hostApi.sessionRef = (...args) => {
          refCalls.push(args);
          return new Promise((resolve, reject) => { settleRef = { resolve, reject }; });
        };

        assert.equal(f.toggleComposer('t-sess', true, { focus: false }), true);
        const comp = f.composers.get('t-sess');
        comp.ta.value = 'see @Old';
        comp.ta.setSelectionRange(8, 8);
        f.dispatch(comp.ta, 'input');
        await flush();

        // Trigger pickSession via Tab on the completion listbox.
        f.dispatch(comp.ta, 'keydown', { key: 'Tab' });
        assert.equal(refCalls.length, 1);
        assert.equal(refCalls[0][0], 'ws-a', 'sessionRef receives captured ws');

        if (race === 'host') f.setHost('host-b');
        if (race === 'workspace') f.app.wsId = 'ws-b';
        if (race === 'close') f.closeComposer('t-sess', { refocus: false });
        if (race === 'replace') {
          f.closeComposer('t-sess', { refocus: false });
          f.toggleComposer('t-sess', true, { focus: false });
        }
        if (race === 'exit') pane.agent = null;

        if (fail) settleRef.reject(new Error('network boom'));
        else settleRef.resolve({ title: 'Old Chat', text: 'reference block' });
        await flush();

        assert.equal(quotes.length, 0, 'stale pickSession never calls addQuote');
        assert.equal(comp.notice.textContent, '', 'stale pickSession never writes error notice');
        assert.equal(comp.ta.value, 'see @Old', 'stale pickSession leaves textarea untouched');
      });
    }
  }

  // Live pickSession strips @word + runs afterEdit(); when @word was edited away it still calls keepDraft().
  for (const editedAway of [false, true]) {
    await t.test(`live/${editedAway ? 'edited-away' : 'drops-at-word'}`, async () => {
      const f = makeFixture();
      f.makePane('t-live', 'run-live');
      const quotes = [];
      f.setAddQuote((...args) => { quotes.push(args); return true; });
      let resolveRef;
      f.hostApi.completeSessions = async () => [{ id: 's1', engine: 'claude', cli: 'Claude', title: 'Alpha', updated: '2026-12-01T00:00:00Z', source: 'src' }];
      f.hostApi.sessionRef = () => new Promise(resolve => { resolveRef = resolve; });

      f.toggleComposer('t-live', true, { focus: false });
      const comp = f.composers.get('t-live');
      Object.defineProperty(comp.ta, 'scrollHeight', { get: () => 64, configurable: true });
      comp.ta.value = '/compact @Alp';
      comp.ta.setSelectionRange(13, 13);
      f.dispatch(comp.ta, 'input');
      await flush();

      f.dispatch(comp.ta, 'keydown', { key: 'Tab' });
      if (editedAway) {
        comp.ta.value = 'completely different draft';
        comp.ta.setSelectionRange(26, 26);
      }
      f.storeData.clear();
      resolveRef({ title: 'Alpha', text: 'session ref body' });
      await flush();

      assert.equal(quotes.length, 1);
      const saved = JSON.parse(f.storeData.get(M.draftKey('host-a')) || '{}')['run-live'];
      if (editedAway) {
        assert.equal(saved?.text, 'completely different draft', 'keepDraft persists draft even when @word was edited away');
      } else {
        assert.equal(comp.ta.value, '/compact ');
        assert.equal(saved?.text, '/compact ', 'afterEdit persists updated draft');
        assert.match(comp.notice.textContent, /作为命令发给/, 'afterEdit runs noteSlash');
      }
    });
  }
});

test('delivery-picksession-race-and-paste-drafts: pick, insertText, richPaste, undoRich, cleanPaste, and text+image paste all run unified afterEdit()', async () => {
  const flush = async () => { for (let i = 0; i < 6; i++) await new Promise(setImmediate); };
  const f = makeFixture();
  f.makePane('t-edit', 'run-edit');
  f.toggleComposer('t-edit', true, { focus: false });
  const comp = f.composers.get('t-edit');
  const richBar = comp.el.querySelector('.dq-rich');
  const richUndoBtn = richBar.querySelector('button');
  let mockScrollH = 56;
  Object.defineProperty(comp.ta, 'scrollHeight', { get: () => mockScrollH, configurable: true });
  const savedDraft = () => JSON.parse(f.storeData.get(M.draftKey('host-a')) || '{}')['run-edit'];

  // 1. richPaste sets richAt, keeps rich bar visible, grows, persists draft, and runs noteSlash.
  comp.ta.setSelectionRange(0, 0);
  f.setHtmlToMarkdown(() => ({ text: '**bold** text', counts: { links: 1 } }));
  f.storeData.clear();
  mockScrollH = 72;
  f.dispatch(comp.ta, 'paste', {
    clipboardData: {
      files: [],
      getData: (type) => (type === 'text/html' ? '<b>bold</b> text' : 'bold text'),
    },
  });
  await flush();
  assert.equal(comp.ta.value, '**bold** text');
  assert.equal(comp.ta.style.height, '72px', 'richPaste runs grow()');
  assert.equal(richBar.hidden, false, 'richPaste keeps rich undo bar visible');
  assert.equal(savedDraft()?.text, '**bold** text', 'richPaste persists draft via keepDraft()');

  // 2. undoRich restores plain text, hides rich bar, grows, persists draft, and runs noteSlash.
  f.storeData.clear();
  mockScrollH = 44;
  richUndoBtn.onclick();
  await flush();
  assert.equal(comp.ta.value, 'bold text');
  assert.equal(richBar.hidden, true);
  assert.equal(comp.ta.style.height, '44px', 'undoRich runs grow()');
  assert.equal(savedDraft()?.text, 'bold text', 'undoRich persists draft via keepDraft()');

  // 3. insertText runs grow, keepDraft, noteSlash, and hides invalidated rich bar.
  comp.ta.value = '';
  comp.ta.setSelectionRange(0, 0);
  f.dispatch(comp.ta, 'paste', {
    clipboardData: { files: [], getData: (type) => (type === 'text/html' ? '<b>bold</b>' : 'bold') },
  });
  assert.equal(richBar.hidden, false);
  // Overwrite selection covering richAt span via insertText with a slash command!
  comp.ta.setSelectionRange(0, comp.ta.value.length);
  f.storeData.clear();
  mockScrollH = 48;
  comp.insertText('/compact');
  await flush();
  assert.equal(comp.ta.value, '/compact');
  assert.equal(comp.ta.style.height, '48px', 'insertText runs grow()');
  assert.equal(richBar.hidden, true, 'insertText hides invalidated rich bar');
  assert.equal(savedDraft()?.text, '/compact', 'insertText persists draft via keepDraft()');
  assert.match(comp.notice.textContent, /作为命令发给/, 'insertText runs noteSlash()');

  // 4. pick() (slash completion) runs grow, keepDraft, noteSlash, and hides invalidated rich bar.
  comp.ta.value = '/co';
  comp.ta.setSelectionRange(3, 3);
  f.dispatch(comp.ta, 'input');
  await flush();
  f.storeData.clear();
  mockScrollH = 52;
  f.dispatch(comp.ta, 'keydown', { key: 'Tab' });
  await flush();
  assert.equal(comp.ta.value, '/compact ');
  assert.equal(comp.ta.style.height, '52px', 'pick() runs grow()');
  assert.equal(savedDraft()?.text, '/compact ', 'pick() persists draft via keepDraft()');
  assert.match(comp.notice.textContent, /作为命令发给/, 'pick() runs noteSlash()');

  // 5. cleanPaste sets notice BEFORE afterEdit() so noteSlash() preserves cleanPaste's notice while still growing & saving draft.
  comp.ta.value = '';
  comp.ta.setSelectionRange(0, 0);
  f.storeData.clear();
  mockScrollH = 60;
  f.dispatch(comp.ta, 'paste', {
    clipboardData: { files: [], getData: (type) => (type === 'text/plain' ? '\x1b[31m/compact\x1b[0m' : '') },
  });
  await flush();
  assert.equal(comp.ta.value, '/compact');
  assert.equal(comp.ta.style.height, '60px', 'cleanPaste runs grow()');
  assert.equal(comp.notice.textContent, '已去掉终端控制码，进度条只留最后状态', 'cleanPaste notice preserved across afterEdit/noteSlash');
  assert.equal(savedDraft()?.text, '/compact', 'cleanPaste persists draft via keepDraft()');

  // 6. text + image paste calls afterEdit() (grow, keepDraft, noteSlash, hideRich).
  comp.ta.value = '';
  comp.ta.setSelectionRange(0, 0);
  comp.notice.textContent = '';
  f.setPastedImages(() => ({ images: [{ name: 'p.png', type: 'image/png' }], dropped: 0, unsupported: [] }));
  f.storeData.clear();
  mockScrollH = 68;
  f.dispatch(comp.ta, 'paste', {
    clipboardData: {
      files: [{ name: 'p.png', type: 'image/png' }],
      getData: (type) => (type === 'text/plain' ? '/compact with-img' : ''),
    },
  });
  await flush();
  assert.equal(comp.ta.value, '/compact with-img');
  assert.equal(comp.ta.style.height, '68px', 'text+image paste runs grow()');
  assert.equal(savedDraft()?.text, '/compact with-img', 'text+image paste persists draft via keepDraft()');
});
