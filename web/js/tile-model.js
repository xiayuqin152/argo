// Tile Agents (FT19-01, FT156-01): pure split-tree edits, node --test.
//
// A tab's tree is a leaf {k, id, …} or a split {d: 'h'|'v', r, a, b}; r is
// a's share. `keyOf(leaf)` is the page's paneKey. Nothing here touches a PTY:
// tiling moves leaves between tabs, closing a tile tab moves them back.
// Equal shares are split-model's (均分窗格 uses the same rule).
import { equalizeAll, removeEven } from './split-model.js';

export const MAX_TILE = 6;

const leaves = (n) => (!n ? [] : n.k ? [n] : [...leaves(n.a), ...leaves(n.b)]);

// Panes per row: 2 → 2×1, 3–4 → 2×2, 5–6 → 3×2 (a short last row spans).
export function gridRows(n) {
  if (n <= 2) return [n];
  const w = n <= 4 ? 2 : 3;
  return [w, n - w];
}
const chain = (list, d) => (list.length === 1 ? list[0] : { d, r: 0.5, a: list[0], b: chain(list.slice(1), d) });
export function tileTree(list) {
  if (!list.length || list.length > MAX_TILE) return null;
  const rows = [];
  let i = 0;
  for (const w of gridRows(list.length)) { rows.push(chain(list.slice(i, i + w), 'h')); i += w; }
  return equalizeAll(chain(rows, 'v'));
}

// The tree with only the leaves in `keep`; a split losing one side becomes
// the other side. null when nothing is kept.
export function pruneTo(n, keep, keyOf) {
  if (!n) return null;
  if (n.k) return keep.has(keyOf(n)) ? n : null;
  const a = pruneTo(n.a, keep, keyOf), b = pruneTo(n.b, keep, keyOf);
  if (!a) return b;
  if (!b) return a;
  return { ...n, a, b };
}

// Move the panes `keys` (in that order) out of their tabs into one new tile
// tab. Each tab they leave is remembered once in tile.from as it was
// ({id, after, tree, focus}; `after` is the id of the tab before it), so
// closing the tile tab can put them back; a pane taken from another tile tab
// keeps that tab's record. Tabs left empty go
// away; the tile tab takes the place of the first tab a pane came from.
// → {tabs, tile} or null (unknown key, or not 1…MAX_TILE panes).
export function tileTabs(tabs, keys, keyOf, id) {
  if (!keys.length || keys.length > MAX_TILE || new Set(keys).size !== keys.length) return null;
  const want = new Set(keys);
  const leafOf = new Map();
  const from = [];
  let first = -1;
  tabs.forEach((tab, at) => {
    const moved = leaves(tab.tree).map(keyOf).filter((k) => want.has(k));
    if (!moved.length) return;
    if (first < 0) first = at;
    for (const l of leaves(tab.tree)) if (want.has(keyOf(l))) leafOf.set(keyOf(l), l);
    const covered = new Set();
    let after = tabs[at - 1]?.id ?? null;
    for (const f of tab.tile?.from || []) {
      const ks = leaves(f.tree).map(keyOf);
      if (!ks.some((k) => moved.includes(k))) continue;
      from.push({ ...f, after }); // it comes back from here now
      after = f.id;
      for (const k of ks) covered.add(k);
    }
    if (!moved.some((k) => !covered.has(k))) return;
    const own = covered.size ? pruneTo(tab.tree, new Set(leaves(tab.tree).map(keyOf).filter((k) => !covered.has(k))), keyOf) : tab.tree;
    from.push({ id: tab.id, after, tree: own, focus: tab.focus });
  });
  if (leafOf.size !== keys.length) return null;
  const rest = [];
  let place = 0;
  tabs.forEach((tab, at) => {
    const tree = pruneTo(tab.tree, new Set(leaves(tab.tree).map(keyOf).filter((k) => !want.has(k))), keyOf);
    if (!tree) return;
    rest.push(tree === tab.tree ? tab : { ...tab, tree, focus: leaves(tree).some((l) => keyOf(l) === tab.focus) ? tab.focus : keyOf(leaves(tree)[0]) });
    if (at <= first) place = rest.length;
  });
  const tile = { id, tree: tileTree(keys.map((k) => leafOf.get(k))), focus: keys[0], tile: { from } };
  rest.splice(place, 0, tile);
  return { tabs: rest, tile };
}

// Close tile tab `id` by putting its panes back: each pane returns to the tab
// it was taken from, in that tab's remembered layout (minus panes that are no
// longer there). A tab that went away comes back after the tab that was
// before it (or that tab's predecessor, if it is gone too); one that
// still exists and has gained panes of its own keeps them and the returning
// panes open as a tab next to it. Panes without a record (split or docked
// into the tile tab later) stay together in a plain tab where the tile was.
// `newId()` names such extra tabs. → {tabs, homes: Map key → tab id} or null.
export function untileTabs(tabs, id, keyOf, newId) {
  const at = tabs.findIndex((t) => t.id === id);
  if (at < 0 || !tabs[at].tile) return null;
  const tile = tabs[at];
  const here = new Set(leaves(tile.tree).map(keyOf));
  const out = tabs.filter((t) => t !== tile);
  const homes = new Map();
  const taken = new Set();
  const records = tile.tile.from || [];
  const before = new Map(records.map((f) => [f.id, f.after]));
  const extraAfter = new Map(); // tab id → the extra tab opened right after it
  // Records are in tab order, so the tab a record follows is already placed
  // unless it is gone: then its own predecessor is tried. Nothing found: first.
  const insert = (tab, f) => {
    let p = f.after;
    const seen = new Set();
    while (p != null && !out.some((t) => t.id === p) && before.has(p) && !seen.has(p)) { seen.add(p); p = before.get(p); }
    p = extraAfter.get(p) || p;
    const i = p == null ? -1 : out.findIndex((t) => t.id === p);
    out.splice(p == null ? 0 : i < 0 ? out.length : i + 1, 0, tab);
  };
  for (const f of records) {
    const keys = leaves(f.tree).map(keyOf).filter((k) => here.has(k) && !taken.has(k));
    if (!keys.length) continue;
    for (const k of keys) taken.add(k);
    const pick = (tree) => (leaves(tree).some((l) => keyOf(l) === f.focus) ? f.focus : keyOf(leaves(tree)[0]));
    const old = out.find((t) => t.id === f.id);
    let tab;
    if (!old) {
      const tree = pruneTo(f.tree, new Set(keys), keyOf);
      tab = { id: f.id, tree, focus: pick(tree) };
      insert(tab, f);
    } else {
      const own = leaves(old.tree).map(keyOf);
      const original = new Set(leaves(f.tree).map(keyOf));
      if (own.every((k) => original.has(k))) {
        const tree = pruneTo(f.tree, new Set([...own, ...keys]), keyOf);
        tab = { ...old, tree, focus: old.focus };
        out.splice(out.indexOf(old), 1, tab);
      } else {
        const tree = pruneTo(f.tree, new Set(keys), keyOf);
        tab = { id: newId(), tree, focus: pick(tree) };
        out.splice(out.indexOf(old) + 1, 0, tab);
        extraAfter.set(old.id, tab.id);
      }
    }
    for (const k of keys) homes.set(k, tab.id);
  }
  const left = [...here].filter((k) => !taken.has(k));
  if (left.length) {
    const tree = pruneTo(tile.tree, new Set(left), keyOf);
    const tab = { id: newId(), tree, focus: left.includes(tile.focus) ? tile.focus : left[0] };
    const next = out.findIndex((t) => t.id === tabs[at + 1]?.id);
    out.splice(next < 0 ? out.length : next, 0, tab);
    for (const k of left) homes.set(k, tab.id);
  }
  return { tabs: out, homes };
}

// Panes of the tile tab that closing it would move back (have a record).
export function returnable(tab, keyOf) {
  if (!tab?.tile) return [];
  const here = new Set(leaves(tab.tree).map(keyOf));
  return [...new Set((tab.tile.from || []).flatMap((f) => leaves(f.tree).map(keyOf)))].filter((k) => here.has(k));
}

// FT156-01: Agents started after tiling join the tile tab on request. Each
// pane leaves its own tab as tiling would (that tab is remembered in
// tile.from, so closing the tile tab sends it home) and the grid is rebuilt
// for the new count (gridRows), every row and column equal. At most MAX_TILE;
// the rest stay where they are. Panes in another tile tab are not taken.
// → {tabs, tile, added} or null (not a tile tab, full, nothing to add).
export function joinTile(tabs, tileId, keys, keyOf) {
  const tile = tabs.find((t) => t.id === tileId);
  if (!tile?.tile) return null;
  const inTile = leaves(tile.tree);
  const have = new Set(inTile.map(keyOf));
  const free = MAX_TILE - inTile.length;
  const source = new Map(); // key → its tab
  for (const t of tabs) if (!t.tile) for (const l of leaves(t.tree)) source.set(keyOf(l), t);
  const added = [...new Set(keys)].filter((k) => !have.has(k) && source.has(k)).slice(0, Math.max(0, free));
  if (!added.length) return null;
  const take = new Set(added);
  const from = [...(tile.tile.from || [])];
  const leafOf = new Map();
  const out = [];
  tabs.forEach((t, at) => {
    if (t === tile) { out.push(t); return; }
    const moved = leaves(t.tree).filter((l) => take.has(keyOf(l)));
    if (!moved.length) { out.push(t); return; }
    for (const l of moved) leafOf.set(keyOf(l), l);
    // The tab before it once the tile is put back: a tile tab right before it
    // stands for the last tab it returns (its last record).
    const prev = tabs[at - 1];
    const after = prev?.tile ? (prev === tile ? from : prev.tile.from || []).at(-1)?.id ?? null : prev?.id ?? null;
    from.push({ id: t.id, after, tree: t.tree, focus: t.focus });
    const rest = pruneTo(t.tree, new Set(leaves(t.tree).map(keyOf).filter((k) => !take.has(k))), keyOf);
    if (rest) out.push({ ...t, tree: rest, focus: leaves(rest).some((l) => keyOf(l) === t.focus) ? t.focus : keyOf(leaves(rest)[0]) });
  });
  const next = { ...tile, tree: tileTree([...inTile, ...added.map((k) => leafOf.get(k))]), tile: { ...tile.tile, from } };
  return { tabs: out.map((t) => (t === tile ? next : t)), tile: next, added };
}

// The tab-bar button for Agents waiting to join: how many fit, or 已满.
export function joinState(inTile, waiting) {
  if (!waiting) return null;
  const n = Math.min(waiting, Math.max(0, MAX_TILE - inTile));
  if (!n) return { label: '已满', disabled: true, n: 0 };
  return { label: n > 1 ? `加入平铺 ${n}` : '加入平铺', disabled: false, n };
}

// An Agent that ended leaves the tile tab: it goes back to the tab it came
// from (as closing the tile tab would put it back) and the rest of the grid
// closes up with removeEven, so rows and columns stay equal. The tile tab
// goes away with its last pane. → {tabs, home} or null (not in that tile).
export function leaveTile(tabs, tileId, key, keyOf, newId) {
  const at = tabs.findIndex((t) => t.id === tileId);
  const tile = tabs[at];
  if (!tile?.tile || !leaves(tile.tree).some((l) => keyOf(l) === key)) return null;
  const one = leaves(tile.tree).find((l) => keyOf(l) === key);
  const back = untileTabs(tabs.map((t) => (t === tile ? { ...tile, tree: one } : t)), tileId, keyOf, newId);
  const rest = removeEven(tile.tree, key);
  const out = back.tabs;
  if (rest) {
    // Back where it was: after the tab that preceded it, before the pane's home.
    const prev = tabs[at - 1]?.id;
    const i = prev == null ? -1 : out.findIndex((t) => t.id === prev);
    out.splice(i + 1, 0, { ...tile, tree: rest, focus: tile.focus === key ? keyOf(leaves(rest)[0]) : tile.focus });
  }
  return { tabs: out, home: back.homes.get(key) };
}

// FT156-02: whether a context's live Agents can be tiled, and why not (the
// menu entries grey out with this text; the command toasts it).
export function tileOffer(n) {
  if (n < 1) return { ok: false, why: '这里没有运行中的 Agent' };
  if (n < 2) return { ok: false, why: '这里只有 1 个 Agent，不需要平铺' };
  if (n > MAX_TILE) return { ok: false, why: `这里有 ${n} 个 Agent，一屏最多平铺 ${MAX_TILE} 个` };
  return { ok: true, why: '' };
}
