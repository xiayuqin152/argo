import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { createDOM } from './support/overlay-dom.mjs';
import { removeEven } from '../../js/split-model.js';
import { sameLogicalFocusTarget } from '../../js/focus.js';
import { exportSnapshot, bufferCut, prevOutputTail } from '../../js/termexport-model.js';

const root = fileURLToPath(new URL('../../..', import.meta.url));

// Execute the production overlay and its real DOM/IME/focus dependencies. Only
// util.js's unrelated branding, persistence and metrics imports are stubbed.
async function tabSearchPage() {
  const dom = createDOM();
  const context = vm.createContext({ ...dom, console,
    navigator: { platform: 'MacIntel', userAgent: 'Mac' },
    localStorage: dom.storage, sessionStorage: dom.storage,
    setTimeout, clearTimeout, requestAnimationFrame: fn => setTimeout(fn, 0),
    innerWidth: 1200, innerHeight: 900, URL, URLSearchParams,
  });
  const noop = () => {};
  const dialogStack = [];
  let isMenuOpen = false;
  const stubs = {
    'clis.js': { cliIcon: () => null },
    'cli-brand-icons.js': { CLI_BRAND_PATHS: {} },
    'perf.js': { count: noop },
    'page-state.js': { hydratePageState: noop, mirrorWrite: noop },
    'time-text.js': Object.fromEntries(['whenText', 'relText', 'waitText', 'fullText', 'overnight'].map(k => [k, String])),
    'ui.js': {
      registerDialog: (spec) => {
        const entry = { ...spec, isTop: () => dialogStack.at(-1) === entry, remove: () => { const i = dialogStack.indexOf(entry); if (i >= 0) dialogStack.splice(i, 1); } };
        dialogStack.push(entry);
        return entry;
      },
      menuOpen: () => isMenuOpen,
    },
  };
  const modules = new Map();
  function moduleFor(file) {
    if (modules.has(file)) return modules.get(file);
    const rel = path.relative(path.join(root, 'web/js'), file);
    let module;
    if (Object.hasOwn(stubs, rel)) {
      const values = stubs[rel];
      module = new vm.SyntheticModule(Object.keys(values), function() {
        for (const [key, value] of Object.entries(values)) this.setExport(key, value);
      }, { context, identifier: file });
    } else {
      module = new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file });
    }
    modules.set(file, module);
    return module;
  }
  const entry = new vm.SourceTextModule("import * as tabs from './tabsearch.js'; export { tabs };", {
    context, identifier: path.join(root, 'web/js/__tabsearch_accessibility_test__.js'),
  });
  await entry.link((specifier, owner) => moduleFor(path.resolve(path.dirname(owner.identifier), specifier)));
  await entry.evaluate();
  return { ...dom, tabs: entry.namespace.tabs, bus: modules.get(path.join(root, 'web/js/util.js')).namespace.bus };
}

test('same-title overflow options and icon close buttons expose their visible disambiguating tags', async () => {
  const page = await tabSearchPage();
  const anchor = page.document.createElement('button');
  page.document.body.append(anchor);
  const rows = [
    { id: 'a', title: '交付标题检查', tag: 'main · Claude Code', words: '', active: true,
      logo: null, onActivate() {}, onDelete() {} },
    { id: 'b', title: '交付标题检查', tag: 'feature-x · Codex', words: '等你回答', active: false,
      logo: null, onActivate() {}, onDelete() { deleted.push('b'); } },
  ];
  const deleted = [];
  page.tabs.openTabSearch(anchor, () => rows);
  const options = [...page.document.querySelectorAll('li[role="option"]')];
  const visibleNames = options.map(option => option.querySelector('.tbs-name').textContent);
  assert.deepEqual(visibleNames, [
    '交付标题检查 · main · Claude Code',
    '交付标题检查 · feature-x · Codex',
  ]);

  // The existing keyboard path still reaches the same logical row and action.
  const input = page.document.querySelector('.tbs-input');
  page.dispatch(input, 'keydown', { key: 'ArrowDown' });
  page.dispatch(page.document.activeElement, 'keydown', { key: 'ArrowDown' });
  assert.equal(page.document.activeElement.dataset.tab, 'b');
  page.dispatch(page.document.activeElement, 'keydown', { key: 'Delete' });
  assert.deepEqual(deleted, ['b']);

  const actual = {
    optionNames: options.map(option => option.getAttribute('aria-label')),
    closeNames: options.map(option => option.querySelector('.tbs-close').getAttribute('aria-label')),
  };
  console.log('accessible names:', JSON.stringify(actual));
  assert.deepEqual(actual, {
    optionNames: [
      '交付标题检查 · main · Claude Code，标签 1，当前',
      '交付标题检查 · feature-x · Codex，标签 2，等你回答',
    ],
    closeNames: [
      '关闭标签 交付标题检查 · main · Claude Code，标签 1',
      '关闭标签 交付标题检查 · feature-x · Codex，标签 2',
    ],
  });
  page.tabs.closeTabSearch(false);
});

async function focusFixture(query = 'build') {
  const page = await tabSearchPage();
  const anchor = page.document.createElement('button');
  page.document.body.append(anchor);
  anchor.focus();
  const deleted = [], activated = [];
  const rows = ['build', 'other'].map(id => ({
    id, title: id, words: id === 'build' ? '等你回答' : '',
    onActivate: () => activated.push(id),
    onDelete: () => {
      deleted.push(id);
      rows.splice(rows.findIndex(row => row.id === id), 1);
      page.bus.emit('terminals-changed');
    },
  }));
  page.tabs.openTabSearch(anchor, () => rows);
  const input = page.document.querySelector('.tbs-input');
  input.value = query;
  page.dispatch(input, 'input');
  const key = key => page.dispatch(page.document.activeElement, 'keydown', { key });
  return { ...page, anchor, rows, input, key, deleted, activated };
}

test('tab search focus returns to query when closing the last matching tab', async t => {
  for (const key of ['Delete', 'Backspace']) await t.test(key, async () => {
    const f = await focusFixture();
    try {
      f.key('ArrowDown');
      assert.equal(f.document.activeElement.dataset.tab, 'build');
      f.key(key);
      assert.deepEqual(f.deleted, ['build']);
      assert.equal(f.rows.length, 1, 'an unmatched tab keeps the overlay open');
      assert.equal(f.tabs.tabSearchOpen(), true);
      assert.equal(f.document.querySelectorAll('li[role="option"]').length, 0);
      assert.equal(f.input.getAttribute('aria-activedescendant'), null);
      assert.equal(f.document.activeElement === f.input, true, 'empty results must return focus to the query');
      assert.equal(f.input.value, 'build', 'keep the query available for editing');
      f.key('Backspace');
      assert.deepEqual(f.deleted, ['build'], 'Backspace in the query closes no other tab');
      f.input.value = '';
      f.dispatch(f.input, 'input');
      f.key('ArrowDown');
      f.key('Enter');
      assert.deepEqual(f.activated, ['other'], 'editing the query restores keyboard navigation');
    } finally { f.tabs.closeTabSearch(false); }
  });
});

test('tab search focus follows a close-button refresh with remaining results', async () => {
  const f = await focusFixture('');
  try {
    const button = f.document.querySelector('li[role="option"] .tbs-close');
    button.focus();
    f.dispatch(button, 'click');
    assert.deepEqual(f.deleted, ['build']);
    assert.equal(f.document.activeElement.dataset.tab, 'other', 'close-button focus must follow its row after refresh');
    assert.equal(f.input.getAttribute('aria-activedescendant'), f.document.activeElement.id);
    f.key('Enter');
    assert.deepEqual(f.activated, ['other']);
  } finally { f.tabs.closeTabSearch(false); }
});

test('tab search focus returns to query when a live title or status stops matching', async t => {
  for (const event of ['terminal-title', 'agents-changed']) await t.test(event, async () => {
    const f = await focusFixture(event === 'terminal-title' ? 'build' : '等你回答');
    try {
      f.key('ArrowDown');
      f.rows[0].title = 'renamed';
      f.rows[0].words = '';
      f.bus.emit(event);
      assert.equal(f.document.querySelectorAll('li[role="option"]').length, 0);
      assert.equal(f.document.activeElement === f.input, true, 'empty results must return focus to the query');
      f.key('Escape');
      assert.equal(f.tabs.tabSearchOpen(), false);
      assert.equal(f.document.activeElement === f.anchor, true, 'Escape still returns focus to the trigger');
    } finally { f.tabs.closeTabSearch(false); }
  });
});

test('tab search focus respects the query, other overlays and the last-tab close', async () => {
  const f = await focusFixture();
  try {
    f.bus.emit('terminal-title');
    assert.equal(f.document.activeElement === f.input, true, 'query editing keeps its input');
    const dialogButton = f.document.createElement('button');
    f.document.getElementById('overlays').append(dialogButton);
    dialogButton.focus();
    f.rows[0].title = 'renamed';
    f.bus.emit('terminal-title');
    assert.equal(f.document.activeElement === dialogButton, true, 'a refresh preserves another overlay keyboard owner');
    dialogButton.remove();
    f.input.focus();
    f.rows.length = 0;
    f.bus.emit('terminals-changed');
    assert.equal(f.tabs.tabSearchOpen(), false, 'closing every tab still dismisses the overlay');
    assert.equal(f.document.activeElement === f.anchor, true);
  } finally { f.tabs.closeTabSearch(false); }
});

async function multiPaneCloseFixture() {
  const page = await tabSearchPage();
  const anchor = page.document.createElement('button');
  page.document.body.append(anchor);
  anchor.focus();
  const ctx = 'root:/repo', panes = new Map(), frames = new Map(), deleted = [], focused = [];
  let frameId = 0;
  for (const id of ['build-a', 'build-b', 'other']) {
    const el = page.document.createElement('button');
    page.document.body.append(el);
    panes.set('terminal:' + id, {
      id, key: 'terminal:' + id, kind: 'terminal', ctx, hostID: 'local', info: { alive: false }, el,
      label: () => id, logo: () => null, status: () => null,
      focus() { focused.push(id); el.focus(); }, dispose() { el.remove(); },
    });
  }
  const emptyButton = page.document.createElement('button');
  page.document.body.append(emptyButton);
  const leaf = id => ({ k: 'terminal', id });
  const layout = { active: 'other-tab', tabs: [
    { id: 'build-tab', tree: { d: 'h', r: 0.5, a: leaf('build-a'), b: leaf('build-b') }, focus: 'terminal:build-a' },
    { id: 'other-tab', tree: leaf('other'), focus: 'terminal:other' },
  ] };
  const source = fs.readFileSync(path.join(root, 'web/js/terminals.js'), 'utf8');
  const section = (start, end) => {
    const from = source.indexOf(start), to = source.indexOf(end, from);
    assert.ok(from >= 0 && to > from, start);
    return source.slice(from, to);
  };
  const scope = {
    document: page.document, bus: page.bus, panes, removeEven, sameLogicalFocusTarget,
    pendingNewTab: null,
    app: { wsId: 'ws', terms: new Map() }, termCtx: new Map(),
    spaces: new Map([[ctx, { order: [...panes.keys()], el: { querySelector: () => emptyButton } }]]),
    paneKey: leaf => `${leaf.k}:${leaf.id}`, cur: () => ctx, T: () => layout, ctxUi: () => layout,
    workspaceTags: () => new Map(), linkUnknown: () => false, statusText: () => '',
    focusRef: () => ({ hostID: 'local', wsID: 'ws' }), stillFocused: () => true,
    asksBeforeClose: () => false, closeRecordOf: () => null, isTileTab: () => false,
    newClosedId: () => 'batch', broadcasts: new Set(), broadcastMeta: new Map(), broadcastWs: new Map(),
    saveUiNow() {}, reconcileBroadcast() {}, renderContext() {}, forgetTerminal() {},
    apiFor: () => ({ deleteTerminal: async id => { deleted.push(id); } }),
    requestAnimationFrame: fn => { frames.set(++frameId, fn); return frameId; },
    cancelAnimationFrame: id => frames.delete(id),
    openTabSearch: (button, rows) => page.tabs.openTabSearch(button, rows), layout,
  };
  const functions = vm.runInNewContext(
    section('const leaves =', 'function replaceLeaf')
    + section('function openMoreTabs(', 'function renderTabs(')
    + section('let pendingFocusFrames =', '// Focus a terminal anywhere').replace(/^export /gm, '')
    + section('async function closePane(', '// FT13-02')
    + section('function dropClosedPane(', '// FT16-02')
    + section('const closeTab =', '// FT15-02')
    + '\nfunction tabOf(ctx, key) { return layout.tabs.find(tab => leafKeys(tab.tree).includes(key)); }'
    + section('const PREV_LINES =', 'async function confirmLargeOutput(')
    + '\n({ openMoreTabs, closeTab, closeTabs, focusActive, reopenHere })', scope);
  return { ...page, anchor, panes, layout, deleted, focused, emptyButton, scope, ...functions,
    flushFrames: () => { for (const frame of [...frames.values()]) frame(); } };
}

test('single-snapshot reopen racing a UI47 close preserves the newer overlay focus owner', async () => {
  const page = await multiPaneCloseFixture();
  const pane = page.panes.get('terminal:build-a');
  let snapshots = 0, release;
  const created = new Promise(resolve => { release = resolve; });
  const adopted = [];
  Object.assign(page.scope, {
    activeHostID: () => 'local', contextOf: () => ({}), defaultRoot: () => '/repo',
    exportSnapshot: (...args) => { snapshots++; return exportSnapshot(...args); },
    bufferCut, prevOutputTail, adoptTerminal: info => adopted.push(info.id),
    swapPaneTerminal: () => assert.fail('a closed pane cannot be replaced by a late reopen'),
    apiFor: () => ({ createTerminal: () => created, deleteTerminal: async () => {} }),
  });
  const row = { isWrapped: false, getCell: index => ({ getChars: () => index ? '' : '中', getWidth: () => index ? 0 : 2 }) };
  Object.assign(pane, { ws: 'ws', term: { cols: 2, rows: 2, options: { scrollback: 5000 },
    buffer: { active: { type: 'normal', length: 2, getLine: index => index ? { isWrapped: false, getCell: () => undefined } : row } } } });
  const reopening = page.reopenHere(pane);
  assert.equal(snapshots, 1);
  assert.equal(await page.reopenHere(pane), false, 'duplicate reopen does not export again');
  page.openMoreTabs(page.anchor);
  const input = page.document.querySelector('.tbs-input');
  input.value = 'build-a'; page.dispatch(input, 'input');
  page.dispatch(input, 'keydown', { key: 'ArrowDown' });
  try {
    await page.closeTab('build-tab');
    page.flushFrames();
    assert.equal(page.document.activeElement, input);
    const owner = page.document.createElement('button');
    page.document.getElementById('overlays').append(owner); owner.focus();
    release({ id: 'new-shell' });
    assert.equal(await reopening, false);
    page.flushFrames();
    assert.equal(page.document.activeElement, owner);
    assert.deepEqual(page.focused, []);
    assert.deepEqual(adopted, ['new-shell']);
    assert.equal(snapshots, 1);
  } finally { release({ id: 'new-shell' }); await reopening; page.tabs.closeTabSearch(false); }
});

for (const query of ['build', 'build-a']) test('closing a matching multi-pane tab retains query focus: ' + query, async () => {
  const page = await multiPaneCloseFixture();
  try {
    page.openMoreTabs(page.anchor);
    const input = page.document.querySelector('.tbs-input');
    input.value = query;
    page.dispatch(input, 'input');
    page.dispatch(input, 'keydown', { key: 'ArrowDown' });
    page.dispatch(page.document.activeElement, 'keydown', { key: 'Delete' });
    await new Promise(setImmediate); // Both mocked HTTP closes resolve in this event-loop turn.
    page.flushFrames();
    assert.deepEqual(page.deleted, ['build-a', 'build-b']);
    assert.deepEqual(page.layout.tabs.map(tab => tab.id), ['other-tab']);
    assert.equal(page.layout.active, 'other-tab');
    assert.equal(page.tabs.tabSearchOpen(), true);
    assert.equal(input.getAttribute('aria-activedescendant'), null);
    assert.equal(page.document.activeElement === input, true, 'the empty query results retain the keyboard');
    assert.deepEqual(page.focused, [], 'deferred focus must respect the overlay input owner');
  } finally { page.tabs.closeTabSearch(false); }
});

test('a close batch keeps its focus owner while another pane close is pending', async () => {
  const page = await multiPaneCloseFixture();
  let secondStarted, release;
  const second = new Promise(resolve => { secondStarted = resolve; });
  const pending = new Promise(resolve => { release = resolve; });
  page.scope.apiFor = () => ({ deleteTerminal: async id => {
    page.deleted.push(id);
    if (id === 'build-b') { secondStarted(); await pending; }
  } });
  page.openMoreTabs(page.anchor);
  const input = page.document.querySelector('.tbs-input');
  input.value = 'build-a';
  page.dispatch(input, 'input');
  page.dispatch(input, 'keydown', { key: 'ArrowDown' });
  const closing = page.closeTab('build-tab');
  try {
    await second;
    assert.equal(page.document.activeElement === input, true, 'first close hands the empty query its keyboard');
    page.flushFrames();
    assert.equal(page.document.activeElement === input, true, 'an intermediate RAF respects the query owner');
    const dialogButton = page.document.createElement('button');
    page.document.getElementById('overlays').append(dialogButton);
    dialogButton.focus();
    release();
    await closing;
    page.flushFrames();
    assert.equal(page.document.activeElement === dialogButton, true, 'later closes cannot claim a newer overlay owner');
    assert.deepEqual(page.focused, []);
  } finally {
    release();
    await closing;
    page.tabs.closeTabSearch(false);
  }
});

test('ordinary close batches still focus the next pane or the empty-context action', async () => {
  for (const all of [false, true]) {
    const page = await multiPaneCloseFixture();
    page.layout.active = 'build-tab';
    page.panes.get('terminal:build-a').el.focus();
    if (all) await page.closeTabs(['build-tab', 'other-tab'], 'other');
    else await page.closeTab('build-tab');
    page.flushFrames();
    if (all) {
      assert.equal(page.layout.tabs.length, 0);
      assert.equal(page.document.activeElement === page.emptyButton, true);
    } else {
      assert.equal(page.layout.active, 'other-tab');
      assert.deepEqual(page.focused, ['other']);
    }
  }
});

test('same-title tagless team panes use menu ordinals while activation keeps pane identity', async () => {
  const page = await tabSearchPage();
  const anchor = page.document.createElement('button');
  page.document.body.append(anchor);
  const title = '团队 · 手动中文 <b>&';
  const panes = new Map([
    ['team-tab-a', { kind: 'agent-session', id: 'pane-a', run: 'long-execution-identity-a', title }],
    ['team-tab-b', { kind: 'agent-session', id: 'pane-b', run: 'long-execution-identity-b', title }],
    ['preview-tab', { kind: 'browser', id: 'preview', run: '', title: '预览' }],
  ]);
  const layout = { tabs: [...panes.keys()].map(id => ({ id })), active: 'preview-tab' };
  const storedNames = JSON.stringify([...panes]);
  const activated = [], closed = [];
  const scope = {
    T: () => layout,
    // These panes have no terminals, so the real provider always emits empty tags.
    workspaceTags: () => new Map(),
    tabState: tab => {
      const pane = panes.get(tab.id);
      assert.ok(pane, 'the provider must resolve an existing pane');
      return { p: { ...pane, label: () => pane.title, logo: () => null },
        st: null, stText: '', unread: false };
    },
    openTabSearch: (button, rows) => page.tabs.openTabSearch(button, rows),
    activate: id => {
      const pane = panes.get(id);
      assert.ok(pane, 'activation stays bound to the real tab id');
      activated.push({ tab: id, pane: pane.id, run: pane.run });
      layout.active = id;
    },
    focusActive() {},
    closeTab: id => closed.push(id),
  };
  // Run the existing row provider, including its tab.id activation/delete
  // closures, with inert tab state and the production overlay above.
  const terminals = fs.readFileSync(path.join(root, 'web/js/terminals.js'), 'utf8');
  const from = terminals.indexOf('function openMoreTabs(');
  const to = terminals.indexOf('// What a tab shows', from);
  assert.ok(from >= 0 && to > from);
  vm.runInNewContext(terminals.slice(from, to), scope);
  const open = () => scope.openMoreTabs(anchor);
  const options = () => [...page.document.querySelectorAll('li[role="option"]')];
  const labels = () => options().map(option => option.getAttribute('aria-label'));
  const selected = () => options().find(option => option.getAttribute('aria-selected') === 'true').dataset.tab;
  const key = value => page.dispatch(page.document.activeElement, 'keydown', { key: value });

  open();
  assert.deepEqual(options().map(option => option.dataset.tab), ['team-tab-a', 'team-tab-b', 'preview-tab']);
  assert.deepEqual(options().map(option => option.querySelector('.tbs-name').textContent), [title, title, '预览']);
  assert.ok(options().every(option => option.querySelector('.tbs-tag') === null));
  assert.equal(page.document.querySelector('b'), null, 'custom names remain literal text');
  assert.equal(layout.active, 'preview-tab');
  assert.equal(selected(), 'team-tab-a', 'initial keyboard selection keeps the existing first-row rule');
  const initial = { optionNames: labels(), closeNames: options().map(option => option.querySelector('.tbs-close').getAttribute('aria-label')) };
  console.log('tagless team names:', JSON.stringify(initial));
  assert.equal(new Set(initial.optionNames).size, 3, 'tagless team option names must be unique');
  assert.equal(new Set(initial.closeNames).size, 3, 'tagless team close names must be unique');
  assert.deepEqual(initial, {
    optionNames: [`${title}，标签 1`, `${title}，标签 2`, '预览，标签 3，当前'],
    closeNames: [`关闭标签 ${title}，标签 1`, `关闭标签 ${title}，标签 2`, '关闭标签 预览，标签 3'],
  });
  assert.ok(options().every(option => !option.textContent.includes('标签 ') && !option.textContent.includes('long-execution')));
  assert.ok(initial.optionNames.concat(initial.closeNames).every(name => !name.includes('long-execution')));

  // Each same-title row clicks its own pane, even though neither has a tag.
  page.dispatch(options()[0], 'click');
  assert.deepEqual(activated.at(-1), { tab: 'team-tab-a', pane: 'pane-a', run: 'long-execution-identity-a' });
  open();
  page.dispatch(options()[1], 'click');
  assert.deepEqual(activated.at(-1), { tab: 'team-tab-b', pane: 'pane-b', run: 'long-execution-identity-b' });

  layout.active = 'preview-tab';
  open();
  key('ArrowDown');
  key('ArrowDown');
  assert.equal(page.document.activeElement.dataset.tab, 'team-tab-b');
  layout.tabs = ['team-tab-b', 'preview-tab', 'team-tab-a'].map(id => ({ id }));
  page.bus.emit('terminals-changed');
  const reordered = [`${title}，标签 1`, '预览，标签 2，当前', `${title}，标签 3`];
  assert.deepEqual(labels(), reordered);
  assert.equal(selected(), 'team-tab-b');
  assert.equal(page.document.activeElement.dataset.tab, 'team-tab-b');
  assert.equal(page.document.querySelector('.tbs-input').getAttribute('aria-activedescendant'), page.document.activeElement.id);
  page.bus.emit('agents-changed');
  assert.deepEqual(labels(), reordered, 'an unchanged refresh keeps the current menu names');
  assert.equal(selected(), 'team-tab-b');
  assert.equal(page.document.activeElement.dataset.tab, 'team-tab-b');
  assert.equal(layout.active, 'preview-tab', 'refresh and keyboard focus do not activate another tab');
  key('End');
  assert.equal(page.document.activeElement.dataset.tab, 'team-tab-a');
  key('Home');
  assert.equal(page.document.activeElement.dataset.tab, 'team-tab-b');
  key('Enter');
  assert.deepEqual(activated.at(-1), { tab: 'team-tab-b', pane: 'pane-b', run: 'long-execution-identity-b' });

  // Filtering changes menu positions, never the identity routed by Enter.
  open();
  const input = page.document.querySelector('.tbs-input');
  input.value = '团队';
  page.dispatch(input, 'input');
  assert.deepEqual(labels(), [`${title}，标签 1，当前`, `${title}，标签 2`]);
  key('ArrowDown');
  key('End');
  assert.equal(page.document.activeElement.dataset.tab, 'team-tab-a');
  key('Enter');
  assert.deepEqual(activated.at(-1), { tab: 'team-tab-a', pane: 'pane-a', run: 'long-execution-identity-a' });
  open();
  assert.deepEqual(labels(), [`${title}，标签 1`, '预览，标签 2', `${title}，标签 3，当前`]);
  const activationsBeforeClose = activated.length;
  page.dispatch(options()[2].querySelector('.tbs-close'), 'click');
  assert.deepEqual(closed, ['team-tab-a']);
  assert.equal(activated.length, activationsBeforeClose, 'close does not activate a same-title row');
  assert.equal(JSON.stringify([...panes]), storedNames, 'stored custom names and run associations are unchanged');
  page.tabs.closeTabSearch(false);
});

test('unchanged live refreshes preserve li DOM nodes while updating callbacks, and in-place mutations repaint', async () => {
  const page = await tabSearchPage();
  const anchor = page.document.createElement('button');
  page.document.body.append(anchor);
  let generation = 0;
  const activated = [], deleted = [];
  const state = [
    { id: 'a', title: 'alpha', tag: 'main', words: '思考中', active: true, statusKind: 'working' },
    { id: 'b', title: 'beta', tag: 'feat', words: '', active: false, statusKind: 'done' },
  ];
  const makeStatusLogo = (kind) => {
    const sp = page.document.createElement('span');
    sp.classList.add('st', 'sm', kind === 'working' ? 'working' : 'complete');
    sp.setAttribute('aria-label', kind);
    const svg = page.document.createElement('svg');
    svg._childrenSignature = kind === 'done' ? 'check' : kind === 'background' ? 'clock' : 'dot';
    sp.append(svg);
    return sp;
  };
  let currentRows = [];
  const buildRows = () => {
    const gen = ++generation;
    currentRows = state.map((s) => ({
      id: s.id, title: s.title, tag: s.tag, words: s.words, active: s.active,
      logo: makeStatusLogo(s.statusKind),
      onActivate: () => activated.push(`${s.id}@${gen}`),
      onDelete: () => deleted.push(`${s.id}@${gen}`),
    }));
    return currentRows;
  };
  page.tabs.openTabSearch(anchor, buildRows);
  const initialLis = [...page.document.querySelectorAll('li[role="option"]')];
  assert.equal(initialLis.length, 2);

  // Unchanged live refreshes keep exact <li> DOM nodes while updating callbacks.
  page.bus.emit('agents-changed');
  page.bus.emit('terminal-title');
  const afterUnchanged = [...page.document.querySelectorAll('li[role="option"]')];
  assert.equal(afterUnchanged[0], initialLis[0], 'first li node preserved across unchanged refreshes');
  assert.equal(afterUnchanged[1], initialLis[1], 'second li node preserved across unchanged refreshes');

  // Delegated close button invokes the latest generation's onDelete callback.
  page.dispatch(afterUnchanged[1].querySelector('.tbs-close'), 'click');
  assert.deepEqual(deleted, [`b@${generation}`]);

  // Logo icon change with same CSS class (.complete: done -> background) triggers rebuild.
  state[1].statusKind = 'background';
  page.bus.emit('agents-changed');
  const afterLogoChange = [...page.document.querySelectorAll('li[role="option"]')];
  assert.notEqual(afterLogoChange[1], initialLis[1], 'status child icon change triggers rebuild');

  // In-place mutations on the same returned row object still trigger repaints.
  const sameObjRows = [
    { id: 'x', title: 'orig', tag: '', words: '', active: false, logo: null,
      onActivate: () => activated.push('x'), onDelete: () => deleted.push('x') },
  ];
  page.tabs.closeTabSearch(false);
  page.tabs.openTabSearch(anchor, () => sameObjRows);
  const li0 = page.document.querySelector('li[role="option"]');
  sameObjRows[0].title = 'mutated-title';
  page.bus.emit('terminal-title');
  assert.notEqual(page.document.querySelector('li[role="option"]'), li0);
  assert.equal(page.document.querySelector('.tbs-name').textContent, 'mutated-title');
  sameObjRows[0].words = '等你回答';
  page.bus.emit('agents-changed');
  assert.equal(page.document.querySelector('.tbs-words').textContent, '等你回答');
  sameObjRows[0].active = true;
  page.bus.emit('terminals-changed');
  assert.equal(page.document.querySelector('.tbs-cur').textContent, '当前');
  page.tabs.closeTabSearch(false);
});

test('delegated mousemove selects hovered row (ignoring close button) and click activates or deletes', async () => {
  const page = await tabSearchPage();
  const anchor = page.document.createElement('button');
  page.document.body.append(anchor);
  const activated = [], deleted = [];
  const rows = [
    { id: 'r1', title: 'first', tag: '', words: '', active: true, logo: null,
      onActivate: () => activated.push('r1'), onDelete: () => deleted.push('r1') },
    { id: 'r2', title: 'second', tag: '', words: '', active: false, logo: null,
      onActivate: () => activated.push('r2'), onDelete: () => deleted.push('r2') },
  ];
  page.tabs.openTabSearch(anchor, () => rows);
  const input = page.document.querySelector('.tbs-input');
  const lis = [...page.document.querySelectorAll('li[role="option"]')];
  assert.equal(lis[0].getAttribute('aria-selected'), 'true');
  assert.equal(lis[1].getAttribute('aria-selected'), 'false');

  // Hovering over the second row's close button must not change selection.
  page.dispatch(lis[1].querySelector('.tbs-close'), 'mousemove');
  assert.equal(lis[0].getAttribute('aria-selected'), 'true');
  assert.equal(lis[1].getAttribute('aria-selected'), 'false');
  assert.equal(input.getAttribute('aria-activedescendant'), 'tbs-opt-0');

  // Hovering over the second row's name selects it without stealing focus from input.
  page.dispatch(lis[1].querySelector('.tbs-name'), 'mousemove');
  assert.equal(lis[0].getAttribute('aria-selected'), 'false');
  assert.equal(lis[1].getAttribute('aria-selected'), 'true');
  assert.equal(input.getAttribute('aria-activedescendant'), 'tbs-opt-1');
  assert.equal(page.document.activeElement, input);

  // Clicking the close button deletes without activating or closing the overlay.
  page.dispatch(lis[1].querySelector('.tbs-close'), 'click');
  assert.deepEqual(deleted, ['r2']);
  assert.deepEqual(activated, []);
  assert.equal(page.tabs.tabSearchOpen(), true);

  // Clicking a row child activates the row and closes the overlay.
  page.dispatch(lis[0].querySelector('.tbs-name'), 'click');
  assert.deepEqual(activated, ['r1']);
  assert.equal(page.tabs.tabSearchOpen(), false);
});
