// FT110-01 equal rows/columns in a tab's split tree.
import test from 'node:test';
import assert from 'node:assert/strict';
import { splitEven, removeEven, equalizeAll, rowEven, widths } from '../../js/split-model.js';

const T = (id) => ({ k: 'terminal', id });
const close = (a, b) => a.every((x, i) => Math.abs(x - b[i]) < 1e-9) && a.length === b.length;

test('three ⌘D from one pane give four equal columns, not 1/2 1/4 1/8 1/8', () => {
  let tree = T('1');
  // Each split is made from the newest (focused) pane, as ⌘D does.
  for (const id of ['2', '3', '4']) tree = splitEven(tree, 'terminal:' + (id - 1), 'h', T(id));
  assert.ok(close(widths(tree, 'h'), [0.25, 0.25, 0.25, 0.25]), JSON.stringify(widths(tree, 'h')));
  // Splitting the first pane instead keeps the row equal too.
  assert.ok(close(widths(splitEven(tree, 'terminal:1', 'h', T('5')), 'h'), [0.2, 0.2, 0.2, 0.2, 0.2]));
});

test('a split across the row direction halves only that pane; nested rows count as one item', () => {
  const row = splitEven(splitEven(T('1'), 'terminal:1', 'h', T('2')), 'terminal:2', 'h', T('3'));
  const down = splitEven(row, 'terminal:2', 'v', T('4'));
  assert.ok(close(widths(down, 'h'), [1 / 3, 1 / 3, 1 / 3]));
  const col = JSON.stringify(down).includes('"d":"v","r":0.5');
  assert.ok(col, JSON.stringify(down));
  // Another vertical split in that column makes it three equal rows; the
  // horizontal row is untouched.
  const down2 = splitEven(down, 'terminal:4', 'v', T('5'));
  assert.ok(close(widths(down2, 'h'), [1 / 3, 1 / 3, 1 / 3]));
  const colNode = (n) => (n.k ? null : n.d === 'v' ? n : colNode(n.a) || colNode(n.b));
  assert.ok(close(widths(colNode(down2), 'v'), [1 / 3, 1 / 3, 1 / 3]));
});

test('a split in a row that was not equal halves only that pane', () => {
  // The Agent's terminal and its browser at 40 : 60; the user splits the browser.
  const agent = { d: 'h', r: 0.4, a: T('agent'), b: { k: 'browser', id: 'b' } };
  assert.ok(close(widths(splitEven(agent, 'browser:b', 'h', T('2')), 'h'), [0.4, 0.3, 0.3]));
});

test('closing a pane of an equal row re-equalizes it; a dragged row keeps its ratios', () => {
  let tree = T('1');
  for (const id of ['2', '3', '4']) tree = splitEven(tree, 'terminal:' + (id - 1), 'h', T(id));
  const after = removeEven(tree, 'terminal:2');
  assert.ok(close(widths(after, 'h'), [1 / 3, 1 / 3, 1 / 3]), JSON.stringify(widths(after, 'h')));
  // Within 2 % of 1/n still counts as equal (a ratio saved with rounding).
  const nearly = { d: 'h', r: 0.51, a: T('1'), b: { d: 'h', r: 0.5, a: T('2'), b: T('3') } };
  assert.equal(rowEven(nearly, 'h'), false); // 0.51 / 0.245 / 0.245 against 1/3
  const near = { d: 'h', r: 0.345, a: T('1'), b: { d: 'h', r: 0.5, a: T('2'), b: T('3') } };
  assert.equal(rowEven(near, 'h'), true);
  assert.ok(close(widths(removeEven(near, 'terminal:1'), 'h'), [0.5, 0.5]));
  // The user dragged the first sash: the rest keep what they had.
  const dragged = { d: 'h', r: 0.6, a: T('1'), b: { d: 'h', r: 0.5, a: T('2'), b: T('3') } };
  assert.deepEqual(removeEven(dragged, 'terminal:3'), { d: 'h', r: 0.6, a: T('1'), b: T('2') });
});

test('closing inside a nested column re-balances only that column', () => {
  const tree = { d: 'h', r: 0.5, a: T('1'), b: { d: 'v', r: 1 / 3, a: T('2'), b: { d: 'v', r: 0.5, a: T('3'), b: T('4') } } };
  const after = removeEven(tree, 'terminal:3');
  assert.equal(after.r, 0.5);
  assert.deepEqual(after.b, { d: 'v', r: 0.5, a: T('2'), b: T('4') });
  assert.deepEqual(removeEven(T('1'), 'terminal:1'), null);
  assert.deepEqual(removeEven(tree, 'terminal:missing'), tree);
});

test('equalizeAll evens every row and column of the tab and keeps its shape', () => {
  const tree = { d: 'h', r: 0.8, a: { d: 'h', r: 0.1, a: T('1'), b: T('2') }, b: { d: 'v', r: 0.9, a: T('3'), b: T('4') } };
  const even = equalizeAll(tree);
  assert.ok(close(widths(even, 'h'), [1 / 3, 1 / 3, 1 / 3]));
  assert.equal(even.b.r, 0.5);
  assert.deepEqual(JSON.stringify(even).replace(/"r":[\d.e-]+/g, ''), JSON.stringify(tree).replace(/"r":[\d.e-]+/g, ''));
  assert.deepEqual(equalizeAll(T('1')), T('1'));
  assert.equal(equalizeAll(null), null);
});
