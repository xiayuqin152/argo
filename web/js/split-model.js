// FT110-01: equal rows and columns in a tab's split tree (pure, node --test).
// A tab is a binary tree of {d: 'h'|'v', r, a, b} splits over {k, id} panes.
// A row (d 'h') or column (d 'v') is a maximal chain of same-direction splits;
// its items are the subtrees hanging off that chain (a pane, or a nested
// split in the other direction, which counts as one item). Equalizing a row
// sets each chain node's r to items(a) / items(a + b), the same 1/n column
// rule WF-01's addTabColumn uses, and keeps the tree's shape (no pane moves).

const keyOf = (n) => `${n.k}:${n.id}`;
// Ratios saved as rounded numbers still count as equal: each item within 2 %
// of 1/n of its row.
export const EVEN_TOLERANCE = 0.02;

const items = (n, d) => (n && !n.k && n.d === d ? items(n.a, d) + items(n.b, d) : 1);

// The item widths (fractions of the row) of the row whose top is `n`.
export function widths(n, d) {
  if (!n || n.k || n.d !== d) return [1];
  return [...widths(n.a, d).map((w) => w * n.r), ...widths(n.b, d).map((w) => w * (1 - n.r))];
}
export function rowEven(n, d) {
  const w = widths(n, d);
  return w.every((x) => Math.abs(x - 1 / w.length) < EVEN_TOLERANCE);
}

// One row: only the chain of direction d below `n`; nested rows keep theirs.
function evenRow(n, d) {
  if (!n || n.k || n.d !== d) return n;
  return { ...n, r: items(n.a, d) / items(n, d), a: evenRow(n.a, d), b: evenRow(n.b, d) };
}

// 均分窗格: every row and column of the tab.
export function equalizeAll(n) {
  if (!n || n.k) return n;
  return { ...n, r: items(n.a, n.d) / items(n, n.d), a: equalizeAll(n.a), b: equalizeAll(n.b) };
}

// Root-to-node path of the node `match` picks (identity or leaf key).
function pathTo(n, match, path = []) {
  if (!n) return null;
  const here = [...path, n];
  if (match(n)) return here;
  if (n.k) return null;
  return pathTo(n.a, match, here) || pathTo(n.b, match, here);
}
// The top of the row that `path`'s last node belongs to as a chain node.
function rowTop(path, d) {
  let i = path.length - 1;
  while (i > 0 && !path[i - 1].k && path[i - 1].d === d) i--;
  return path[i];
}
function replaceNode(n, target, repl) {
  if (n === target) return repl;
  if (!n || n.k) return n;
  const a = replaceNode(n.a, target, repl), b = replaceNode(n.b, target, repl);
  return a === n.a && b === n.b ? n : { ...n, a, b };
}
function dropLeaf(n, key) {
  if (!n) return null;
  if (n.k) return keyOf(n) === key ? null : n;
  const a = dropLeaf(n.a, key), b = dropLeaf(n.b, key);
  if (!a) return b;
  if (!b) return a;
  return a === n.a && b === n.b ? n : { ...n, a, b };
}

// Replaces pane `key` with {d: dir, a: pane, b: leaf} and evens the row the
// new split joins: n + 1 equal items in a same-direction row, a half when the
// direction differs (the new split is a row of two). A row that was not
// equal (dragged, or an Agent's 40 : 60 browser) keeps its ratios, as on
// close: only the split pane is halved.
export function splitEven(tree, key, dir, leaf) {
  const path = pathTo(tree, (n) => n.k && keyOf(n) === key);
  if (!path) return tree;
  const old = path.at(-1);
  const node = { d: dir, r: 0.5, a: old, b: leaf };
  const next = replaceNode(tree, old, node);
  const was = rowTop(path, dir);
  if (items(was, dir) > 1 && !rowEven(was, dir)) return next;
  const top = rowTop(pathTo(next, (n) => n === node), dir);
  return replaceNode(next, top, evenRow(top, dir));
}

// Removes pane `key`. When the row it was in was equal, the rest of that row
// is equalized; a row the user dragged keeps its ratios. null when the tab
// is left empty; the tree unchanged when `key` is not in it.
export function removeEven(tree, key) {
  const path = pathTo(tree, (n) => n.k && keyOf(n) === key);
  if (!path) return tree;
  if (path.length === 1) return null;
  const parent = path.at(-2);
  const top = rowTop(path.slice(0, -1), parent.d);
  const even = rowEven(top, parent.d);
  const rest = dropLeaf(top, key);
  return replaceNode(tree, top, even ? evenRow(rest, parent.d) : rest);
}

// After `node` was put in place of `sibling` (a reopen next to its old
// neighbour): when the row `sibling` sat in had several items and was equal,
// the row that now holds `node` is equalized; otherwise the recorded ratio
// stands (a lone neighbour gets its exact old split back).
export function evenAfterInsert(before, sibling, after, node) {
  const d = node.d;
  const was = pathTo(before, (n) => n === sibling);
  if (!was) return after;
  const top = rowTop(was, d);
  if (items(top, d) < 2 || !rowEven(top, d)) return after;
  const now = pathTo(after, (n) => n === node);
  if (!now) return after;
  const nowTop = rowTop(now, d);
  return replaceNode(after, nowTop, evenRow(nowTop, d));
}
