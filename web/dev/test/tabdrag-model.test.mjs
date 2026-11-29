// D70 / ST-07: tab drag geometry and tree edits; FT31-03 sidebar row drags.
import test from 'node:test';
import assert from 'node:assert/strict';
import { pastSlop, dropIndex, moveTo, edgeAt, splitEdgeAt, edgeBox, dockTree, rowDraggable, movePane, unsplitPanes, unsplitAll } from '../../js/tabdrag-model.js';
import { removeEven } from '../../js/split-model.js';

const keyOf = (n) => `${n.k}:${n.id}`;
const ids = (tabs) => tabs.map((t) => t.id);

test('a drag starts only past the slop', () => {
  assert.equal(pastSlop(10, 10, 13, 10), false);
  assert.equal(pastSlop(10, 10, 12, 12), false);
  assert.equal(pastSlop(10, 10, 14, 10), true);
});

test('drop index follows the other tabs\' middles', () => {
  const boxes = [{ left: 0, width: 100 }, { left: 100, width: 100 }, { left: 200, width: 100 }];
  assert.equal(dropIndex(boxes, 10), 0);
  assert.equal(dropIndex(boxes, 60), 1);
  assert.equal(dropIndex(boxes, 160), 2);
  assert.equal(dropIndex(boxes, 900), 3);
});

test('moveTo reorders, and says when nothing moves', () => {
  const tabs = [{ id: 'a' }, { id: 'b' }, { id: 'c' }, { id: 'd' }];
  assert.deepEqual(ids(moveTo(tabs, 'a', 3)), ['b', 'c', 'd', 'a']);
  assert.deepEqual(ids(moveTo(tabs, 'd', 0)), ['d', 'a', 'b', 'c']);
  assert.deepEqual(ids(moveTo(tabs, 'b', 2)), ['a', 'c', 'b', 'd']);
  assert.equal(moveTo(tabs, 'b', 1), null);
  assert.equal(moveTo(tabs, 'x', 0), null);
  assert.deepEqual(ids(tabs), ['a', 'b', 'c', 'd'], 'input untouched');
});

test('edgeAt picks the nearest edge; edgeBox is that half', () => {
  const r = { left: 0, top: 0, width: 400, height: 200 };
  assert.equal(edgeAt(r, 20, 100), 'left');
  assert.equal(edgeAt(r, 390, 100), 'right');
  assert.equal(edgeAt(r, 200, 10), 'top');
  assert.equal(edgeAt(r, 200, 195), 'bottom');
  assert.deepEqual(edgeBox(r, 'right'), { left: 200, top: 0, width: 200, height: 200 });
  assert.deepEqual(edgeBox(r, 'top'), { left: 0, top: 0, width: 400, height: 100 });
});

test('session drops use edgeAt only in the outer band and keep the center for a new tab', () => {
  const r = { left: 0, top: 0, width: 400, height: 200 };
  assert.equal(splitEdgeAt(r, 200, 100), '');
  assert.equal(splitEdgeAt(r, 20, 100), edgeAt(r, 20, 100));
  assert.equal(splitEdgeAt(r, 390, 100), edgeAt(r, 390, 100));
  assert.equal(splitEdgeAt(r, 200, 10), edgeAt(r, 200, 10));
  assert.equal(splitEdgeAt(r, 200, 195), edgeAt(r, 200, 195));
});

test('dockTree splits the target pane and keeps the rest of the tree', () => {
  const tree = { d: 'h', r: 0.3, a: { k: 'terminal', id: '1' }, b: { k: 'terminal', id: '2' } };
  const moved = { k: 'terminal', id: '9' };
  assert.deepEqual(dockTree(tree, 'terminal:2', moved, 'bottom', keyOf),
    { d: 'h', r: 0.3, a: { k: 'terminal', id: '1' }, b: { d: 'v', r: 0.5, a: { k: 'terminal', id: '2' }, b: moved } });
  assert.deepEqual(dockTree(tree, 'terminal:1', moved, 'left', keyOf).a, { d: 'h', r: 0.5, a: moved, b: { k: 'terminal', id: '1' } });
  assert.deepEqual(dockTree({ k: 'terminal', id: '1' }, 'terminal:1', moved, 'top', keyOf), { d: 'v', r: 0.5, a: moved, b: { k: 'terminal', id: '1' } });
  // A moved tab with its own split goes in whole.
  const split = { d: 'v', r: 0.5, a: { k: 'terminal', id: '8' }, b: moved };
  assert.deepEqual(dockTree({ k: 'terminal', id: '1' }, 'terminal:1', split, 'right', keyOf), { d: 'h', r: 0.5, a: { k: 'terminal', id: '1' }, b: split });
  assert.equal(dockTree(tree, 'terminal:7', moved, 'left', keyOf), null);
});

// ---------- FT31-03: sidebar rows ----------

const L = (id) => ({ k: 'terminal', id });
const opts = { keyOf, remove: removeEven, newTab: (leaf) => ({ id: 'new-' + leaf.id, tree: leaf, focus: keyOf(leaf) }) };
const leavesOf = (n) => (n.k ? [n.id] : [...leavesOf(n.a), ...leavesOf(n.b)]);
const where = (tabs) => Object.fromEntries(tabs.map((t) => [t.id, leavesOf(t.tree).join()]));

test('only a row of the workspace and context on screen drags', () => {
  const here = { rowWs: 'w1', ws: 'w1', paneCtx: 'c1', ctx: 'c1' };
  for (const [over, want] of [[{}, true], [{ rowWs: 'w2' }, false], [{ paneCtx: 'c2' }, false], [{ paneCtx: null }, false], [{ rowWs: '', ws: '' }, false]]) {
    assert.equal(rowDraggable({ ...here, ...over }), want, JSON.stringify(over));
  }
});

test('movePane docks a pane from another tab and moves it, never copies', () => {
  // tab a: 1 | 2 (equal row); tab b: 3 alone.
  const tabs = [{ id: 'a', tree: { d: 'h', r: 0.5, a: L('1'), b: L('2') }, focus: 'terminal:2' }, { id: 'b', tree: L('3'), focus: 'terminal:3' }];
  // 2 out of a into b's right half: a keeps 1 (focus follows), b gets 3 | 2.
  const m = movePane(tabs, 'terminal:2', { kind: 'pane', tabId: 'b', key: 'terminal:3', edge: 'right' }, opts);
  assert.deepEqual(where(m.tabs), { a: '1', b: '3,2' });
  assert.equal(m.tabs[0].focus, 'terminal:1');
  assert.equal(m.tab.focus, 'terminal:2');
  assert.equal(m.tab.tree.d, 'h');
  // A lone pane takes its tab with it.
  const lone = movePane(tabs, 'terminal:3', { kind: 'pane', tabId: 'a', key: 'terminal:1', edge: 'top' }, opts);
  assert.deepEqual(where(lone.tabs), { a: '3,1,2' });
  assert.deepEqual(lone.tab.tree.a, { d: 'v', r: 0.5, a: L('3'), b: L('1') });
  assert.deepEqual(where(tabs), { a: '1,2', b: '3' }, 'input untouched');
});

test('movePane re-docks inside its own tab; its own pane or a missing one is no move', () => {
  const tabs = [{ id: 'a', tree: { d: 'h', r: 0.5, a: L('1'), b: L('2') }, focus: 'terminal:1' }];
  const m = movePane(tabs, 'terminal:2', { kind: 'pane', tabId: 'a', key: 'terminal:1', edge: 'bottom' }, opts);
  assert.deepEqual(m.tabs[0].tree, { d: 'v', r: 0.5, a: L('1'), b: L('2') });
  assert.equal(movePane(tabs, 'terminal:2', { kind: 'pane', tabId: 'a', key: 'terminal:2', edge: 'left' }, opts), null);
  assert.equal(movePane(tabs, 'terminal:2', { kind: 'pane', tabId: 'a', key: 'terminal:9', edge: 'left' }, opts), null);
  assert.equal(movePane(tabs, 'terminal:9', { kind: 'strip', beforeId: null }, opts), null);
});

test('movePane onto the strip: a split pane gets its own tab, a lone one moves its tab', () => {
  const tabs = [{ id: 'a', tree: L('1'), focus: 'terminal:1' }, { id: 'b', tree: { d: 'h', r: 0.5, a: L('2'), b: L('3') }, focus: 'terminal:3' }, { id: 'c', tree: L('4'), focus: 'terminal:4' }];
  const out = movePane(tabs, 'terminal:3', { kind: 'strip', beforeId: 'a' }, opts);
  assert.deepEqual(out.tabs.map((t) => t.id), ['new-3', 'a', 'b', 'c']);
  assert.deepEqual(where(out.tabs), { 'new-3': '3', a: '1', b: '2', c: '4' });
  assert.equal(out.tab.id, 'new-3');
  assert.deepEqual(movePane(tabs, 'terminal:3', { kind: 'strip', beforeId: null }, opts).tabs.map((t) => t.id), ['a', 'b', 'c', 'new-3']);
  assert.deepEqual(movePane(tabs, 'terminal:1', { kind: 'strip', beforeId: null }, opts).tabs.map((t) => t.id), ['b', 'c', 'a']);
  assert.equal(movePane(tabs, 'terminal:1', { kind: 'strip', beforeId: 'b' }, opts), null, 'already there');
});

// ---------- 取消拆分 ----------

const row3 = { d: 'h', r: 1 / 3, a: L('1'), b: { d: 'h', r: 0.5, a: L('2'), b: L('3') } };

test('unsplitPanes: the pane gets a tab right after its own, the rest stays split', () => {
  const tabs = [{ id: 'a', tree: row3, focus: 'terminal:2' }, { id: 'z', tree: L('9'), focus: 'terminal:9' }];
  const r = unsplitPanes(tabs, 'a', ['terminal:2'], opts);
  assert.deepEqual(r.tabs.map((t) => t.id), ['a', 'new-2', 'z']);
  assert.deepEqual(where(r.tabs), { a: '1,3', 'new-2': '2', z: '9' });
  assert.equal(r.tabs[0].focus, 'terminal:1', 'the source tab moves its focus off the pane that left');
  assert.equal(r.moved[0].focus, 'terminal:2');
  // The two panes left in the equal row are equal again (removeEven).
  assert.equal(r.tabs[0].tree.r, 0.5);
  assert.deepEqual(where(tabs), { a: '1,2,3', z: '9' }, 'input untouched');
});

test('unsplitPanes: several panes keep tree order after their tab; the last tab case appends', () => {
  const tabs = [{ id: 'z', tree: L('9'), focus: 'terminal:9' }, { id: 'a', tree: row3, focus: 'terminal:1' }];
  const r = unsplitPanes(tabs, 'a', ['terminal:2', 'terminal:3'], opts);
  assert.deepEqual(r.tabs.map((t) => t.id), ['z', 'a', 'new-2', 'new-3']);
  assert.deepEqual(where(r.tabs), { z: '9', a: '1', 'new-2': '2', 'new-3': '3' });
  assert.deepEqual(r.moved.map((t) => t.id), ['new-2', 'new-3']);
});

test('unsplitPanes: tab fields other than the layout stay on the source tab, never on the new one', () => {
  const tabs = [{ id: 'a', tree: row3, focus: 'terminal:1', tile: { from: [] } }];
  const r = unsplitPanes(tabs, 'a', ['terminal:3'], opts);
  assert.deepEqual(r.tabs[0].tile, { from: [] });
  assert.equal('tile' in r.tabs[1], false);
});

test('unsplitPanes refuses what is not a split: unknown tab/pane, a lone pane, every pane, duplicates', () => {
  const tabs = [{ id: 'a', tree: row3, focus: 'terminal:1' }, { id: 'b', tree: L('4'), focus: 'terminal:4' }];
  assert.equal(unsplitPanes(tabs, 'x', ['terminal:1'], opts), null);
  assert.equal(unsplitPanes(tabs, 'a', ['terminal:7'], opts), null);
  assert.equal(unsplitPanes(tabs, 'b', ['terminal:4'], opts), null, 'a lone pane has nothing to leave');
  assert.equal(unsplitPanes(tabs, 'a', ['terminal:1', 'terminal:2', 'terminal:3'], opts), null, 'one pane stays');
  assert.equal(unsplitPanes(tabs, 'a', ['terminal:2', 'terminal:2'], opts), null);
  assert.equal(unsplitPanes(tabs, 'a', [], opts), null);
});

test('unsplitAll: the first pane keeps the tab, the others follow it in reading order', () => {
  // (1 over 2) | 3: reading order 1, 2, 3.
  const grid = { d: 'h', r: 0.5, a: { d: 'v', r: 0.5, a: L('1'), b: L('2') }, b: L('3') };
  const tabs = [{ id: 'a', tree: grid, focus: 'terminal:3' }, { id: 'z', tree: L('9'), focus: 'terminal:9' }];
  const r = unsplitAll(tabs, 'a', opts);
  assert.deepEqual(r.tabs.map((t) => t.id), ['a', 'new-2', 'new-3', 'z']);
  assert.deepEqual(where(r.tabs), { a: '1', 'new-2': '2', 'new-3': '3', z: '9' });
  assert.equal(r.tabs[0].focus, 'terminal:1');
  assert.equal(r.tabs[0].tree.k, 'terminal');
  assert.equal(unsplitAll(tabs, 'z', opts), null, 'nothing is split');
  assert.equal(unsplitAll(tabs, 'nope', opts), null);
});

test('unsplit then dock back: the panes return to one tab', () => {
  const tabs = [{ id: 'a', tree: { d: 'h', r: 0.5, a: L('1'), b: L('2') }, focus: 'terminal:2' }];
  const out = unsplitPanes(tabs, 'a', ['terminal:2'], opts);
  const back = movePane(out.tabs, 'terminal:2', { kind: 'pane', tabId: 'a', key: 'terminal:1', edge: 'right' }, opts);
  assert.deepEqual(where(back.tabs), { a: '1,2' });
  assert.deepEqual(back.tabs[0].tree, { d: 'h', r: 0.5, a: L('1'), b: L('2') });
});
