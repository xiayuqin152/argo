// Regression coverage for v1.0.111 frontend fixes:
// 1. agent-chat.js: Escape/blur/hide during async loadSlashTable cancels pending
//    lookup without triggering stopBtn.click() or opening a zombie slash menu /
//    leaking outside pointerdown listener.
// 2. agent-chat-selection.js: ChatSelectionBar capture-phase Escape does not
//    hijack Escape from sibling panes/navigation/composer or double-dismiss
//    alongside open modals/menus, while still dismissing on bar/scroller/body.
// 3. change-view.js: GitChanges.discover() in MR mode never assigns an out-of-list
//    preferred repo to select.value (preventing permanent "正在查找仓库…" wedge).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';
import { teamFixture, settle } from '../team-workspace-fixture.mjs';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');
const unmodule = (code) => code
  .replace(/^import\s+[\s\S]*?from\s+['"][^'"]+['"];?\s*$/gm, '')
  .replace(/^export\s+default\s+/gm, '')
  .replace(/^export\s+(?=(?:async\s+)?(?:function|class|const|let|var)\b)/gm, '')
  .replace(/^export\s*\{[^}]*\};?\s*$/gm, '');

test('change-view.js: MR discover with out-of-list preferred repo selects opened.repo instead of wedging', async (t) => {
  const f = await teamFixture({ members: [], editor: true });
  f.context.document.head = new f.Element('head');
  const dialogs = [];
  const reviewFilesCalls = [];
  const api = {
    reviewMrOpen: async () => ({
      repo: '/repo/mr-matched',
      spec: { base: 'aaa111', head: 'bbb222', mode: 'merge-base' },
      needFetch: false,
    }),
    reviewFiles: async (params) => {
      reviewFilesCalls.push(params);
      return { files: [{ path: 'src/main.go', status: 'M', added: 5, removed: 1 }] };
    },
    reviewDiff: async () => ({ patch: '@@ -1,1 +1,5 @@\n+ok\n' }),
    reviewNotes: async () => ({ notes: [] }),
  };

  const deps = {
    './util.js': {
      ...f.util,
      basename: (p) => String(p || '').split('/').filter(Boolean).pop() || p,
      joinPath: (a, b) => `${String(a).replace(/\/+$/, '')}/${String(b).replace(/^\/+/, '')}`,
    },
    './host-client.js': { activeHostID: () => 'host-a' },
    './state.js': { app: { wsId: 'ws-a', ui: { ctx: 'root:/repo/other' } } },
    './api.js': { apiFor: () => api },
    './ui.js': {
      modal: (options) => new Promise((resolve) => {
        const header = f.util.h('header', f.util.h('button.dlg-close'));
        const box = f.util.h('div.dlg', header, options.body);
        const ctl = { box, close: resolve };
        options.init?.(ctl);
        dialogs.push({ ...options, ctl, close: (v) => { options.onDispose?.(); resolve(v); } });
        f.context.document.body.append(box);
      }),
      toastError: (_p, e) => assert.fail(e.message),
    },
    './review-notes.js': {
      ReviewNotes: class {
        constructor() { this.el = f.util.h('div'); this.compare = {}; }
        async load() {}
        show() {}
        dispose() {}
      },
    },
    './review-format.js': { agentRepoLabel: (r) => r.name },
    './file-links.js': { openLocalPath() {} },
    './change-lines.js': await import('../../js/change-lines.js'),
  };
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context: f.context });
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/change-view.js', import.meta.url), 'utf8'), { context: f.context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  // Preferred repo is `/repo/other` (from cwd), NOT `/repo/mr-matched` returned by reviewMrOpen!
  mod.namespace.openGitChanges(
    {
      hostID: 'host-a',
      ws: 'ws-a',
      ctx: 'root:/repo/other',
      review: { mode: 'mr', mr: 'https://example.invalid/mr/42' },
      title: 'MR 改动',
    },
    [{ repo: '/repo/other', name: 'other' }],
    '/repo/other',
  );
  t.after(() => { for (const d of dialogs) d.close(null); });
  await settle();
  await settle();

  assert.equal(dialogs.length, 1);
  assert.equal(reviewFilesCalls.length, 1, 'discover() must proceed to load() and call reviewFiles');
  assert.equal(reviewFilesCalls[0].repo, '/repo/mr-matched');
});

test('agent-chat-selection.js: Escape respects modal/menu layering and sibling focus while closing on bar/scroller/body', () => {
  let modalIsOpen = false;
  let menuIsOpen = false;
  const docListeners = new Map();
  const makeNode = (name) => ({
    name,
    children: [],
    hidden: false,
    classList: { add() {}, remove() {}, toggle() {}, contains: () => false },
    dataset: {},
    style: {},
    setAttribute() {},
    removeAttribute() {},
    addEventListener() {},
    removeEventListener() {},
    remove() {},
    append(...kids) { for (const k of kids) if (k && typeof k === 'object') { k.parentNode = this; this.children.push(k); } },
    replaceChildren(...kids) { this.children = []; this.append(...kids); },
    contains(other) {
      for (let cur = other; cur; cur = cur.parentNode) if (cur === this) return true;
      return false;
    },
    focus() { doc.activeElement = this; },
  });
  const doc = makeNode('#document');
  doc.body = makeNode('body');
  doc.documentElement = makeNode('html');
  doc.documentElement.append(doc.body);
  doc.activeElement = doc.body;
  doc.hidden = false;
  doc.addEventListener = (type, fn) => {
    if (!docListeners.has(type)) docListeners.set(type, []);
    docListeners.get(type).push(fn);
  };
  doc.removeEventListener = (type, fn) => {
    docListeners.set(type, (docListeners.get(type) || []).filter((x) => x !== fn));
  };

  const h = (spec, attrs, ...kids) => {
    const n = makeNode(spec);
    if (attrs && typeof attrs === 'object' && !('children' in attrs)) Object.assign(n, attrs);
    else if (attrs) n.append(attrs);
    n.append(...kids.flat());
    return n;
  };
  const context = vm.createContext({
    document: doc,
    h,
    icon: () => makeNode('svg'),
    copyText: () => true,
    createImeGuard: () => ({ composing: false, ownsKeyDown: () => false, reset() {} }),
    bindImeGuard: () => () => {},
    selectionInChat: () => null,
    dialogOpen: () => modalIsOpen,
    menuOpen: () => menuIsOpen,
    requestAnimationFrame: (fn) => { fn(); return 1; },
    cancelAnimationFrame() {},
  });
  vm.runInContext(`${unmodule(readText('../../js/agent-chat-selection.js'))}\nglobalThis.ChatSelectionBar = ChatSelectionBar;`, context);

  const stage = makeNode('stage');
  const scroller = makeNode('scroller');
  const list = makeNode('list');
  const siblingInput = makeNode('sibling-input');
  scroller.append(list);
  stage.append(scroller);
  doc.body.append(stage, siblingInput);

  const chat = {
    active: true,
    visible: true,
    stage,
    scroller,
    list,
    isComposerReady: () => true,
  };
  const bar = new context.ChatSelectionBar(chat);
  stage.append(bar.el);
  bar.open = true;

  const fireEscape = (target) => {
    let prevented = false;
    let stopped = false;
    const ev = {
      key: 'Escape',
      keyCode: 27,
      isComposing: false,
      target,
      get defaultPrevented() { return prevented; },
      preventDefault() { prevented = true; },
      stopPropagation() { stopped = true; },
      stopImmediatePropagation() { stopped = true; },
    };
    for (const fn of docListeners.get('keydown') || []) fn(ev);
    return { prevented, stopped };
  };

  // 1. Sibling input focused -> must NOT hijack Escape!
  doc.activeElement = siblingInput;
  let r = fireEscape(siblingInput);
  assert.equal(r.prevented, false);
  assert.equal(bar.open, true);

  // 2. Modal open (even when activeElement is body) -> must NOT double-dismiss!
  doc.activeElement = doc.body;
  modalIsOpen = true;
  r = fireEscape(doc.body);
  assert.equal(r.prevented, false);
  assert.equal(bar.open, true);
  modalIsOpen = false;

  // 3. Context menu open -> must NOT double-dismiss!
  menuIsOpen = true;
  r = fireEscape(doc.body);
  assert.equal(r.prevented, false);
  assert.equal(bar.open, true);
  menuIsOpen = false;

  // 4. Body active after mouse drag-select (no modal/menu) -> closes bar cleanly!
  doc.activeElement = doc.body;
  r = fireEscape(doc.body);
  assert.equal(r.prevented, true);
  assert.equal(bar.open, false);

  // 5. Bar input focused -> closes bar and restores focus to scroller!
  bar.open = true;
  doc.activeElement = bar.input;
  r = fireEscape(bar.input);
  assert.equal(r.prevented, true);
  assert.equal(bar.open, false);
  assert.equal(doc.activeElement, scroller);

  bar.dispose();
});

test('agent-chat.js: Escape or blur during async loadSlashTable cancels pending lookup without interrupting run or opening zombie menu', async () => {
  // Extract the exact slash-menu & keydown methods from AgentChat to test deterministically.
  const src = readText('../../js/agent-chat.js');
  const start = src.indexOf('  bindPopoverOutsideClose() {');
  const end = src.indexOf('  clearComposerDraft() {');
  assert.ok(start > 0 && end > start);

  let activeEl = null;
  const docPointerListeners = new Set();
  const doc = {
    hidden: false,
    get activeElement() { return activeEl; },
    addEventListener: (t, fn) => { if (t === 'pointerdown') docPointerListeners.add(fn); },
    removeEventListener: (t, fn) => { if (t === 'pointerdown') docPointerListeners.delete(fn); },
  };
  const h = (spec, attrs = {}, ...kids) => ({
    spec,
    attrs,
    children: kids.flat().filter(Boolean),
    hidden: false,
    replaceChildren(...items) { this.children = items.flat().filter(Boolean); },
    contains(other) { return other === this || this.children.includes(other); },
    querySelector: () => null,
  });

  const Harness = vm.runInNewContext(
    `class SlashHarness {\n${src.slice(start, end)}\n}\nSlashHarness`,
    { document: doc, h, Number },
  );

  let resolveTable = null;
  const inst = new Harness();
  Object.assign(inst, {
    disposed: false,
    active: true,
    visible: true,
    slashItems: [],
    slashIndex: 0,
    slashMenuOpen: false,
    slashLookupSeq: 0,
    slashLookupPending: false,
    effortOpen: false,
    slashMenu: h('div.chat-slash-menu', { hidden: true }),
    input: { value: '/st', selectionStart: 3 },
    isComposerReady: () => true,
    currentEngine: () => 'claude',
    loadSlashTable: () => new Promise((r) => { resolveTable = r; }),
  });

  // Case 1: Escape pressed while loadSlashTable is in flight.
  activeEl = inst.input;
  const p1 = inst.syncSlashMenu();
  assert.equal(inst.slashLookupPending, true);
  let escPrevented = false;
  const consumed = inst.handleSlashKeyDown({
    key: 'Escape',
    preventDefault() { escPrevented = true; },
  });
  assert.equal(consumed, true, 'Escape consumed by pending slash lookup so stopBtn is NOT clicked');
  assert.equal(escPrevented, true);
  assert.equal(inst.slashLookupPending, false);
  resolveTable([{ name: 'status', desc: 'Status' }]);
  await p1;
  assert.equal(inst.slashMenuOpen, false, 'cancelled lookup must not open zombie slash menu');
  assert.equal(docPointerListeners.size, 0, 'no leaked document pointerdown listener');

  // Case 2: Composer blurred before loadSlashTable resolves.
  activeEl = inst.input;
  const p2 = inst.syncSlashMenu();
  assert.equal(inst.slashLookupPending, true);
  activeEl = { other: true }; // focus moved elsewhere
  resolveTable([{ name: 'status', desc: 'Status' }]);
  await p2;
  assert.equal(inst.slashMenuOpen, false, 'blurred composer must not open zombie slash menu');
  assert.equal(docPointerListeners.size, 0);
});
