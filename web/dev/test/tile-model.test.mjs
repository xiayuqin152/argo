// FT19-01: tile Agents into one tab, put them back, equalize dividers.
import test from 'node:test';
import assert from 'node:assert/strict';
import { gridRows, tileTree, tileTabs, untileTabs, returnable, joinTile, leaveTile, joinState, tileOffer, MAX_TILE } from '../../js/tile-model.js';

const keyOf = (n) => `${n.k}:${n.id}`;
const T = (id) => ({ k: 'terminal', id });
const ids = (tabs) => tabs.map((t) => t.id);
// Rendered pane rectangles of a tree in a 1×1 box, rounded, by pane id.
function rects(n, box = { x: 0, y: 0, w: 1, h: 1 }, out = {}) {
  if (n.k) { out[n.id] = [box.x, box.y, box.w, box.h].map((v) => Math.round(v * 1000) / 1000); return out; }
  const h = n.d === 'h';
  const a = h ? { ...box, w: box.w * n.r } : { ...box, h: box.h * n.r };
  const b = h ? { ...box, x: box.x + a.w, w: box.w - a.w } : { ...box, y: box.y + a.h, h: box.h - a.h };
  rects(n.a, a, out); rects(n.b, b, out);
  return out;
}
let seq = 0;
const newId = () => `new-${++seq}`;

test('grid shapes: 2×1, 2×2, 3×2, and nothing past the cap', () => {
  const third = 0.333, half = 0.5;
  const cases = [
    [1, [1], { a: [0, 0, 1, 1] }],
    [2, [2], { a: [0, 0, half, 1], b: [half, 0, half, 1] }],
    [3, [2, 1], { a: [0, 0, half, half], b: [half, 0, half, half], c: [0, half, 1, half] }],
    [4, [2, 2], { a: [0, 0, half, half], b: [half, 0, half, half], c: [0, half, half, half], d: [half, half, half, half] }],
    [5, [3, 2], { a: [0, 0, third, half], b: [third, 0, third, half], c: [0.667, 0, third, half], d: [0, half, half, half], e: [half, half, half, half] }],
    [6, [3, 3], { a: [0, 0, third, half], b: [third, 0, third, half], c: [0.667, 0, third, half], d: [0, half, third, half], e: [third, half, third, half], f: [0.667, half, third, half] }],
  ];
  for (const [n, rows, want] of cases) {
    assert.deepEqual(gridRows(n), rows, `rows ${n}`);
    assert.deepEqual(rects(tileTree('abcdef'.slice(0, n).split('').map(T))), want, `rects ${n}`);
  }
  assert.equal(tileTree('abcdefg'.split('').map(T)), null);
  assert.equal(MAX_TILE, 6);
});

test('tiling takes the panes out of their tabs and remembers each tab once', () => {
  const split = { d: 'v', r: 0.7, a: T('s'), b: T('b') }; // shell s over Agent b
  const tabs = [
    { id: 'x', tree: T('x'), focus: 'terminal:x' },
    { id: 'ta', tree: T('a'), focus: 'terminal:a' },
    { id: 'tb', tree: split, focus: 'terminal:b' },
    { id: 'tc', tree: T('c'), focus: 'terminal:c' },
  ];
  const { tabs: out, tile } = tileTabs(tabs, ['terminal:a', 'terminal:b', 'terminal:c'], keyOf, 'tile-1');
  // Tile tab sits where the first moved pane's tab was; tb keeps its shell.
  assert.deepEqual(ids(out), ['x', 'tile-1', 'tb']);
  assert.deepEqual(out[2].tree, T('s'));
  assert.equal(out[2].focus, 'terminal:s');
  assert.deepEqual(Object.keys(rects(tile.tree)), ['a', 'b', 'c']);
  assert.deepEqual(tile.tile.from.map((f) => [f.id, f.after]), [['ta', 'x'], ['tb', 'ta'], ['tc', 'tb']]);
  assert.deepEqual(tile.tile.from[1].tree, split);
  assert.deepEqual(ids(tabs), ['x', 'ta', 'tb', 'tc'], 'input untouched');
  // Unknown pane, duplicates, past the cap: nothing moves.
  assert.equal(tileTabs(tabs, ['terminal:a', 'terminal:zz'], keyOf, 't'), null);
  assert.equal(tileTabs(tabs, ['terminal:a', 'terminal:a'], keyOf, 't'), null);
  assert.equal(tileTabs(tabs, 'abcdefg'.split('').map((k) => 'terminal:' + k), keyOf, 't'), null);
});

test('closing the tile tab puts every pane back where it was', () => {
  const split = { d: 'v', r: 0.7, a: T('s'), b: T('b') };
  const before = [
    { id: 'x', tree: T('x'), focus: 'terminal:x' },
    { id: 'ta', tree: T('a'), focus: 'terminal:a' },
    { id: 'tb', tree: split, focus: 'terminal:s' },
    { id: 'tc', tree: T('c'), focus: 'terminal:c' },
  ];
  const { tabs } = tileTabs(before, ['terminal:a', 'terminal:b', 'terminal:c'], keyOf, 'tile-1');
  const { tabs: back, homes } = untileTabs(tabs, 'tile-1', keyOf, newId);
  assert.deepEqual(back, before, 'same tabs, order, trees and ratios');
  assert.deepEqual([...homes], [['terminal:a', 'ta'], ['terminal:b', 'tb'], ['terminal:c', 'tc']]);
  assert.equal(untileTabs(before, 'x', keyOf, newId), null, 'not a tile tab');
  // a ended while tiled: b and c still come back right after x, no gap.
  const tile = tabs.find((t) => t.id === 'tile-1');
  const noA = { ...tile, tree: { d: 'v', r: 0.5, a: T('b'), b: T('c') } };
  const r = untileTabs(tabs.map((t) => (t === tile ? noA : t)), 'tile-1', keyOf, newId);
  assert.deepEqual(ids(r.tabs), ['x', 'tb', 'tc']);
  // Same with a tab after them: b goes where it was, not to the end.
  const four = [{ id: 'x', tree: T('x') }, { id: 'ta', tree: T('a') }, { id: 'tb', tree: T('b') }, { id: 'y', tree: T('y') }];
  const t4 = tileTabs(four, ['terminal:a', 'terminal:b'], keyOf, 'tile-4').tabs.map((t) => (t.id === 'tile-4' ? { ...t, tree: T('b') } : t));
  assert.deepEqual(ids(untileTabs(t4, 'tile-4', keyOf, newId).tabs), ['x', 'tb', 'y']);
});

test('putting back while the layout changed in between', () => {
  const before = [
    { id: 'ta', tree: T('a'), focus: 'terminal:a' },
    { id: 'tb', tree: { d: 'h', r: 0.5, a: T('s'), b: T('b') }, focus: 'terminal:s' },
    { id: 'tc', tree: T('c'), focus: 'terminal:c' },
  ];
  let { tabs } = tileTabs(before, ['terminal:a', 'terminal:b', 'terminal:c'], keyOf, 'tile-1');
  const tile = tabs.find((t) => t.id === 'tile-1');
  // In the tile tab: c was closed, a new shell n was split in. In tb: shell p was added next to s.
  tile.tree = { d: 'v', r: 0.5, a: { d: 'h', r: 0.5, a: T('a'), b: T('b') }, b: T('n') };
  const tb = tabs.find((t) => t.id === 'tb');
  tb.tree = { d: 'h', r: 0.5, a: T('s'), b: T('p') };
  seq = 0;
  const { tabs: back, homes } = untileTabs(tabs, 'tile-1', keyOf, newId);
  // a returns to its own tab; b opens next to tb (tb has panes it did not have); n keeps a tab where the tile was; c is gone.
  assert.deepEqual(ids(back), ['ta', 'new-2', 'tb', 'new-1']);
  assert.deepEqual(back.find((t) => t.id === 'tb').tree, tb.tree);
  assert.deepEqual(back.find((t) => t.id === 'new-1').tree, T('b'));
  assert.deepEqual(back.find((t) => t.id === 'new-2').tree, T('n'));
  assert.deepEqual(Object.fromEntries(homes), { 'terminal:a': 'ta', 'terminal:b': 'new-1', 'terminal:n': 'new-2' });
});

test('tiling again keeps the first origin; returnable lists only panes with one', () => {
  const before = [
    { id: 'ta', tree: T('a'), focus: 'terminal:a' },
    { id: 'tb', tree: T('b'), focus: 'terminal:b' },
    { id: 'tc', tree: T('c'), focus: 'terminal:c' },
  ];
  let { tabs } = tileTabs(before, ['terminal:a', 'terminal:b'], keyOf, 'tile-1');
  const t1 = tabs.find((t) => t.id === 'tile-1');
  t1.tree = { d: 'h', r: 0.5, a: t1.tree, b: T('n') }; // a shell split into the tile tab
  assert.deepEqual(returnable(t1, keyOf), ['terminal:a', 'terminal:b']);
  assert.deepEqual(returnable(tabs.find((t) => t.id === 'tc'), keyOf), []);
  ({ tabs } = tileTabs(tabs, ['terminal:a', 'terminal:b', 'terminal:c', 'terminal:n'], keyOf, 'tile-2'));
  assert.deepEqual(ids(tabs), ['tile-2']);
  const t2 = tabs[0];
  assert.deepEqual(t2.tile.from.map((f) => f.id), ['ta', 'tb', 'tile-1', 'tc']);
  const { tabs: back } = untileTabs(tabs, 'tile-2', keyOf, newId);
  assert.deepEqual(ids(back), ['ta', 'tb', 'tile-1', 'tc'], 'a, b home; n back in the tab it was split into');
  assert.deepEqual(back[2].tree, T('n'));
  assert.equal(back[2].tile, undefined, 'a returned tab is a plain tab');
});

// ---------- FT156-01 joining and leaving a tile tab ----------
const tiled = () => {
  const before = [
    { id: 'x', tree: T('x'), focus: 'terminal:x' },
    { id: 'ta', tree: T('a'), focus: 'terminal:a' },
    { id: 'tb', tree: T('b'), focus: 'terminal:b' },
    { id: 'tc', tree: T('c'), focus: 'terminal:c' },
  ];
  return { before, ...tileTabs(before, ['terminal:a', 'terminal:b', 'terminal:c'], keyOf, 'tile-1') };
};

test('an Agent started after tiling joins the grid; closing the tile tab sends it home', () => {
  const { tabs } = tiled();
  // d started later in its own tab; e shares a tab with shell s.
  const later = [...tabs, { id: 'td', tree: T('d'), focus: 'terminal:d' }, { id: 'te', tree: { d: 'h', r: 0.3, a: T('s'), b: T('e') }, focus: 'terminal:s' }];
  const r = joinTile(later, 'tile-1', ['terminal:d', 'terminal:e'], keyOf);
  assert.deepEqual(r.added, ['terminal:d', 'terminal:e']);
  assert.deepEqual(ids(r.tabs), ['x', 'tile-1', 'te'], 'td emptied away, te keeps its shell, the tile stays put');
  assert.deepEqual(r.tabs[2].tree, T('s'));
  const tile = r.tabs[1];
  // Five panes: the 3×2 grid, every row and column equal.
  assert.deepEqual(rects(tile.tree), rects(tileTree('abcde'.split('').map(T))));
  assert.deepEqual(Object.keys(rects(tile.tree)), ['a', 'b', 'c', 'd', 'e']);
  // Put back: d and e return to their own tabs and layout.
  const back = untileTabs(r.tabs, 'tile-1', keyOf, newId).tabs;
  assert.deepEqual(back, [...tiled().before, ...later.slice(-2)]);
});

test('joining stops at the cap and never takes a pane twice', () => {
  const { tabs } = tiled();
  const more = [...tabs, ...'defg'.split('').map((k) => ({ id: 't' + k, tree: T(k), focus: 'terminal:' + k }))];
  const r = joinTile(more, 'tile-1', ['terminal:d', 'terminal:e', 'terminal:f', 'terminal:g'], keyOf);
  assert.deepEqual(r.added, ['terminal:d', 'terminal:e', 'terminal:f'], 'three free slots of six');
  assert.deepEqual(ids(r.tabs), ['x', 'tile-1', 'tg']);
  assert.equal(joinTile(r.tabs, 'tile-1', ['terminal:g'], keyOf), null, 'full');
  assert.equal(joinTile(tabs, 'tile-1', ['terminal:a'], keyOf), null, 'already in the tile');
  assert.equal(joinTile(tabs, 'tile-1', ['terminal:zz'], keyOf), null, 'unknown pane');
  assert.equal(joinTile(tabs, 'x', ['terminal:x'], keyOf), null, 'not a tile tab');
});

test('joinState names the button: count to add, or 已满', () => {
  assert.deepEqual(joinState(3, 1), { label: '加入平铺', disabled: false, n: 1 });
  assert.deepEqual(joinState(3, 2), { label: '加入平铺 2', disabled: false, n: 2 });
  assert.deepEqual(joinState(5, 3), { label: '加入平铺', disabled: false, n: 1 });
  assert.deepEqual(joinState(MAX_TILE, 1), { label: '已满', disabled: true, n: 0 });
  assert.equal(joinState(3, 0), null);
});

test('an exited Agent leaves the tile: its home tab comes back, the grid stays even', () => {
  const { tabs } = tiled();
  // 2×2 of a, b / c: c leaves → a | b over nothing → one equal row.
  const r = leaveTile(tabs, 'tile-1', 'terminal:c', keyOf, newId);
  assert.deepEqual(ids(r.tabs), ['x', 'tile-1', 'tc']);
  assert.equal(r.home, 'tc');
  assert.deepEqual(rects(r.tabs[1].tree), { a: [0, 0, 0.5, 1], b: [0.5, 0, 0.5, 1] });
  assert.equal(returnable(r.tabs[1], keyOf).length, 2, 'the others still go home on close');
  // From the top row: b leaves → a over c, rows still equal.
  const r2 = leaveTile(tabs, 'tile-1', 'terminal:b', keyOf, newId);
  assert.deepEqual(rects(r2.tabs[1].tree), { a: [0, 0, 1, 0.5], c: [0, 0.5, 1, 0.5] });
  assert.deepEqual(ids(r2.tabs), ['x', 'tile-1', 'tb']);
  // 3×2 grid (a b c / d e): b leaves the top row, a and c share it equally
  // (a plain collapse would leave c twice as wide as a).
  const five = tileTabs([...'abcde'].map((k) => ({ id: 't' + k, tree: T(k), focus: 'terminal:' + k })), [...'abcde'].map((k) => 'terminal:' + k), keyOf, 'tile-5').tabs;
  const r5 = leaveTile(five, 'tile-5', 'terminal:b', keyOf, newId);
  const g = rects(r5.tabs.find((t) => t.id === 'tile-5').tree);
  assert.deepEqual([g.a, g.c], [[0, 0, 0.5, 0.5], [0.5, 0, 0.5, 0.5]]);
  assert.deepEqual([g.d, g.e], [[0, 0.5, 0.5, 0.5], [0.5, 0.5, 0.5, 0.5]]);
  // The last pane leaving takes the tile tab away; not in the tile: null.
  let t = tabs;
  for (const k of ['terminal:a', 'terminal:b', 'terminal:c']) t = leaveTile(t, 'tile-1', k, keyOf, newId).tabs;
  assert.deepEqual(ids(t), ['x', 'ta', 'tb', 'tc']);
  assert.equal(leaveTile(tabs, 'tile-1', 'terminal:x', keyOf, newId), null);
});

// FT156-02: the menu entries are greyed out with the same reason the command
// would toast.
test('tileOffer: 2…6 live Agents can tile, otherwise the reason', () => {
  assert.deepEqual(tileOffer(0), { ok: false, why: '这里没有运行中的 Agent' });
  assert.deepEqual(tileOffer(1), { ok: false, why: '这里只有 1 个 Agent，不需要平铺' });
  assert.deepEqual(tileOffer(2), { ok: true, why: '' });
  assert.deepEqual(tileOffer(MAX_TILE), { ok: true, why: '' });
  assert.equal(tileOffer(MAX_TILE + 1).ok, false);
  assert.match(tileOffer(MAX_TILE + 1).why, /一屏最多平铺 6 个/);
});
