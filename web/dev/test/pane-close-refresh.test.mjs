import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { removeEven } from '../../js/split-model.js';
import { moveTo } from '../../js/tabdrag-model.js';
import { TextEditModel, applySourceInput } from '../../js/text-edit-model.js';
import { fixture as fileFixture, deferred, flush } from './support/file-browser-fixture.mjs';

const read = name => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');
const select = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, `production section ${start}`);
  return source.slice(a, b);
};
const terminalSource = read('terminals.js');
const agentListener = read('agents.js').split('\n').find(line => line.startsWith("bus.on('agents-changed'"));
assert.ok(agentListener, 'production Agent refresh listener is loaded');
const closeSource = select(terminalSource, 'async function closePane(', '// FT13-02')
  + select(terminalSource, 'function dropClosedPane(', '// FT16-02');
const leafSource = select(terminalSource, 'const leaves =', 'function replaceLeaf');

// Run the production close path and Agent event consumer. Only DOM, persistence
// and HTTP are adapted; split removal and focus selection use production code.
function fixture(kind, instance = null) {
  const ctx = instance?.ctx || 'ctx', id = instance?.id || `${kind}-1`, key = instance?.key || `${kind}:${id}`;
  const sibling = { k: 'terminal', id: 'keep' }, siblingKey = 'terminal:keep';
  const leaf = { k: kind, id };
  const tab = { id: 'tab-1', tree: { d: 'h', r: 0.5, a: leaf, b: sibling }, focus: key };
  const contextUi = { tabs: [tab], active: tab.id };
  const panes = new Map(), spaces = new Map([[ctx, { order: [key, siblingKey] }]]);
  const events = [], reads = [], deletes = [], renders = [];
  const listeners = new Map();
  const bus = {
    on(name, fn) { if (!listeners.has(name)) listeners.set(name, []); listeners.get(name).push(fn); },
    emit(name, payload) { events.push([name, payload]); for (const fn of listeners.get(name) || []) fn(payload); },
  };
  const app = { wsId: 'ws-a', terms: new Map() };
  const apiFor = hostID => ({
    agents: async ws => { reads.push({ hostID, ws }); return []; },
    deleteTerminal: async termID => { deletes.push({ hostID, termID }); },
  });
  let beforeClose = 0, saves = 0;
  const pane = instance || {
    kind, id, key, ctx, hostID: 'host-a', info: { alive: false },
    dispose({ closed }) { this.disposed = closed; },
    ...(kind === 'browser' ? { beforeClose: async () => { beforeClose++; return true; } } : {}),
  };
  panes.set(key, pane);
  const env = {
    panes, spaces, termCtx: new Map(), app, bus, apiFor, removeEven,
    activeHostID: () => 'host-a', refreshWs: ws => apiFor('host-a').agents(ws),
    paneKey: leaf => `${leaf.k}:${leaf.id}`,
    focusRef: () => ({ hostID: 'host-a', wsID: app.wsId }), stillFocused: () => true,
    asksBeforeClose: () => false, closeRecordOf: () => null,
    tabOf: () => tab, ctxUi: () => contextUi, cur: () => ctx,
    broadcasts: new Set(), broadcastMeta: new Map(), broadcastWs: new Map(),
    saveUiNow: () => { saves++; }, reconcileBroadcast: () => {},
    renderContext: (ctx, tabs) => renders.push({ ctx, tabs }),
    focusActive: () => true, focusEmpty: () => {}, forgetTerminal: () => {},
  };
  const { closePane } = vm.runInNewContext(`${leafSource}\n${closeSource}\n${agentListener}\n({ closePane })`, env);
  return {
    async close() { await closePane(key, { ask: false }); },
    assertLayout() {
      assert.equal(pane.disposed, true);
      assert.equal(panes.has(key), false);
      assert.deepEqual(spaces.get(ctx).order, [siblingKey]);
      assert.deepEqual(tab.tree, sibling);
      assert.equal(tab.focus, siblingKey);
      assert.equal(contextUi.active, tab.id);
      assert.equal(saves, 1);
      assert.equal(renders.length, 1);
      assert.equal(renders[0].tabs.length, 2);
      assert.equal(renders[0].tabs[0], tab);
      assert.equal(renders[0].tabs[1], tab);
    },
    events: () => events.map(([name, payload]) => [name, payload?.terminalListChanged]),
    reads, deletes, pane, panes, tab, renders, beforeClose: () => beforeClose,
  };
}

test('closing a transcript starts no Agent list GET', async () => {
    const f = fixture('transcript');
    await f.close();
    assert.equal(f.reads.length, 0);
    assert.deepEqual(f.events(), [['terminals-changed', false]]);
    f.assertLayout();
});

test('terminal and business-effect pane closes retain Agent refresh and layout updates', async t => {
  for (const kind of ['terminal', 'browser']) await t.test(kind, async () => {
    const f = fixture(kind);
    await f.close();
    assert.deepEqual(f.reads, [{ hostID: 'host-a', ws: 'ws-a' }]);
    assert.deepEqual(f.events(), [
      ...(kind === 'terminal' ? [['terminal-close-start', undefined], ['terminal-closed', undefined]] : []),
      ['agents-changed', undefined], ['terminals-changed', kind === 'terminal'],
    ]);
    assert.equal(f.beforeClose(), kind === 'browser' ? 1 : 0);
    assert.deepEqual(f.deletes, kind === 'terminal' ? [{ hostID: 'host-a', termID: 'terminal-1' }] : []);
    f.assertLayout();
  });
});

test('Delete closes the dragged tab that owns keyboard focus, not the active tab', () => {
  const c = { active: 'A', tabs: ['A', 'B', 'C'].map(id => ({ id, tree: { k: 'terminal', id } })) };
  const document = { activeElement: null, body: {} }, closed = [];
  class Tab {
    constructor(id) { this.dataset = { tab: id }; this.classList = { contains: name => name === 'tab' }; }
    closest(selector) { return selector === '.tab' ? this : null; }
    focus() { document.activeElement = this; }
  }
  const tabsEl = {
    nodes: [], keydown: null,
    addEventListener(type, fn) { if (type === 'keydown') this.keydown = fn; },
    querySelector(selector) {
      const id = /data-tab="([^"]+)"/.exec(selector)?.[1];
      return this.nodes.find(node => node.dataset.tab === id) || null;
    },
  };
  const renderTabs = () => {
    // The production strip's focus contract: replace the nodes, then focus the
    // same data-tab. A strip reorder deliberately does not activate that tab.
    const focused = document.activeElement?.closest?.('.tab')?.dataset.tab || null;
    tabsEl.nodes = c.tabs.map(tab => new Tab(tab.id));
    if (focused) tabsEl.querySelector(`[data-tab="${focused}"]`)?.focus({ preventScroll: true });
  };
  const env = {
    T: () => c, tabsEl, document, moveTo, renderTabs, window: {},
    isMac: true, CSS: { escape: value => value }, saveUiNow() {},
    closeTab: id => closed.push(id), activate() {}, focusActive() {},
    tabLabelPane: () => null, tabMenu() {}, rename() {},
  };
  const { reorderTab } = vm.runInNewContext(
    select(terminalSource, 'function reorderTab(', 'export function placePaneTabBefore')
    + select(terminalSource, "  tabsEl.addEventListener('keydown'", "  bodyEl = h('div.term-body')")
    + '({ reorderTab })', env);
  tabsEl.nodes = c.tabs.map(tab => new Tab(tab.id));
  tabsEl.nodes[1].focus(); // pointerdown on inactive B, then a drag past the slop
  reorderTab(c.tabs[1], 2); // [A,B,C] -> [A,C,B], active remains A
  assert.deepEqual(c.tabs.map(tab => tab.id), ['A', 'C', 'B']);
  assert.equal(c.active, 'A');
  assert.equal(document.activeElement.dataset.tab, 'B');
  let prevented = false;
  tabsEl.keydown({ key: 'Delete', target: document.activeElement, preventDefault() { prevented = true; } });
  assert.equal(prevented, true);
  assert.deepEqual(closed, ['B']);
});

const markdownFile = f => ({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/note.md' });
const markdownSaves = f => f.reads.filter(r => r.kind === 'save');
async function dirtyFileClose(modal) {
  const files = await fileFixture({ realPanes: true, modal });
  const pane = files.view.openFileView(markdownFile(files));
  pane.edit = new TextEditModel({ text: 'base', revision: 'r1' });
  pane.applySourceInput = applySourceInput;
  pane.render(); pane.setDraft('draft'); pane.sourceInput.focus();
  return { files, pane: pane.group, close: fixture('file', pane.group) };
}

test('repeated dirty file close shares one decision and one save', async () => {
  const prompts = [];
  const { files, pane, close } = await dirtyFileClose(() => {
    const prompt = deferred(); prompts.push(prompt); return prompt.promise;
  });
  const first = close.close(), second = close.close(); await flush();
  const decision = pane.closing.decision;
  assert.equal(pane.beforeClose(), decision);
  assert.equal(prompts.length, 1);
  prompts[0].resolve('save'); await flush();
  assert.equal(markdownSaves(files).length, 1);
  markdownSaves(files)[0].resolve({ text: 'draft', revision: 'r2' });
  await Promise.all([first, second]);
  close.assertLayout();
  assert.equal(prompts.length, 1);
});

test('canceling dirty file close releases the decision for a retry', async () => {
  const choices = ['cancel', 'discard']; let prompts = 0;
  const { files, pane, close } = await dirtyFileClose(async () => { prompts++; return choices.shift(); });
  const input = pane.activeDocument.sourceInput;
  await close.close();
  assert.equal(pane.closing, null);
  assert.equal(pane.disposed, false); assert.equal(close.panes.get(pane.key), pane);
  assert.equal(close.tab.focus, pane.key); assert.equal(pane.activeDocument.edit.draft, 'draft');
  assert.equal(input.isConnected, true); assert.equal(input.focused, true);
  await close.close();
  close.assertLayout();
  assert.equal(prompts, 2); assert.equal(markdownSaves(files).length, 0);
});

test('save failure during dirty file close releases the decision for a retry', async () => {
  const { files, pane, close } = await dirtyFileClose(async () => 'save');
  const input = pane.activeDocument.sourceInput, closing = close.close(); await flush();
  assert.equal(markdownSaves(files).length, 1);
  markdownSaves(files)[0].reject(new Error('EACCES close fixture'));
  await closing; await flush();
  assert.equal(pane.closing, null);
  assert.equal(pane.disposed, false); assert.equal(close.panes.get(pane.key), pane);
  assert.equal(pane.activeDocument.edit.draft, 'draft'); assert.equal(pane.activeDocument.edit.saving, null);
  assert.match(pane.activeDocument.statusEl.textContent, /保存失败：EACCES close fixture；草稿已保留/);
  assert.equal(input.isConnected, true); assert.equal(input.focused, true);
  const retry = close.close(); await flush();
  assert.equal(markdownSaves(files).length, 2);
  markdownSaves(files)[1].resolve({ text: 'draft', revision: 'r2' });
  await retry;
  close.assertLayout();
});

test('shared close decisions cannot remove a same-key replacement pane', async () => {
  const prompts = [];
  const { pane, close } = await dirtyFileClose(() => {
    const prompt = deferred(); prompts.push(prompt); return prompt.promise;
  });
  const first = close.close(), second = close.close(); await flush();
  const decision = pane.closing.decision;
  assert.equal(pane.beforeClose(), decision); assert.equal(prompts.length, 1);
  const replacement = { kind: 'file', key: pane.key, disposed: false, dispose() { this.disposed = true; } };
  close.panes.set(pane.key, replacement);
  prompts[0].resolve('discard');
  await Promise.all([first, second]);
  assert.equal(pane.closing, null);
  assert.equal(pane.disposed, false); assert.equal(replacement.disposed, false);
  assert.equal(close.panes.get(pane.key), replacement);
  assert.equal(close.tab.focus, pane.key); assert.equal(close.renders.length, 0);
});
