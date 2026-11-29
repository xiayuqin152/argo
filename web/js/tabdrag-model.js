// Tab drag (D70, ST-07): pure geometry and tree edits, node --test.
//
// A drag starts only after the pointer moved DRAG_SLOP px from where it went
// down, so a click or a slightly shaky double-click never reorders.
export const DRAG_SLOP = 4;
export const pastSlop = (x0, y0, x, y) => Math.hypot(x - x0, y - y0) >= DRAG_SLOP;

// Where a tab dragged to clientX lands in the strip: the index (in the order
// without the dragged tab) before which it goes. `boxes` are the other tabs'
// {left, width} in strip order; the pointer passing a tab's middle moves the
// insertion point past it.
export function dropIndex(boxes, x) {
  let i = 0;
  for (const b of boxes) { if (x > b.left + b.width / 2) i++; else break; }
  return i;
}

// Move `id` so it ends up at `index` among the other tabs. Returns a new list,
// or null when nothing moves.
export function moveTo(tabs, id, index) {
  const from = tabs.findIndex((t) => t.id === id);
  if (from < 0) return null;
  const rest = tabs.filter((t) => t.id !== id);
  const at = Math.max(0, Math.min(index, rest.length));
  if (at === from) return null;
  return [...rest.slice(0, at), tabs[from], ...rest.slice(at)];
}

// The pane edge a drop over `r` docks to: the nearest edge by the pointer's
// relative position (left/right split along x, top/bottom along y).
export function edgeAt(r, x, y) {
  const fx = (x - r.left) / r.width, fy = (y - r.top) / r.height;
  const d = { left: fx, right: 1 - fx, top: fy, bottom: 1 - fy };
  return Object.keys(d).reduce((a, b) => (d[b] < d[a] ? b : a));
}
// Session drops keep a generous center for a new tab. Only the outer 10% band
// docks; its direction still comes from the tab drag's one edgeAt rule.
export function splitEdgeAt(r, x, y) {
  const fx = (x - r.left) / r.width, fy = (y - r.top) / r.height;
  if (fx > 0.1 && fx < 0.9 && fy > 0.1 && fy < 0.9) return '';
  return edgeAt(r, x, y);
}
// The half of `r` the docked tab will take, for the drop preview.
export function edgeBox(r, edge) {
  const w = r.width / 2, hgt = r.height / 2;
  if (edge === 'left') return { left: r.left, top: r.top, width: w, height: r.height };
  if (edge === 'right') return { left: r.left + w, top: r.top, width: w, height: r.height };
  if (edge === 'top') return { left: r.left, top: r.top, width: r.width, height: hgt };
  return { left: r.left, top: r.top + hgt, width: r.width, height: hgt };
}

// Dock a whole tab's tree next to pane `key` of `tree`: the target pane and
// the moved tree share its slot half and half, the moved one on `edge`'s side.
// `keyOf(leaf)` is the page's paneKey. Returns null when `key` is not a leaf.
export function dockTree(tree, key, moved, edge, keyOf) {
  let found = false;
  const walk = (n) => {
    if (n.k) {
      if (keyOf(n) !== key) return n;
      found = true;
      const first = edge === 'left' || edge === 'top';
      return { d: edge === 'left' || edge === 'right' ? 'h' : 'v', r: 0.5, a: first ? moved : n, b: first ? n : moved };
    }
    return { ...n, a: walk(n.a), b: walk(n.b) };
  };
  const out = tree ? walk(tree) : null;
  return found ? out : null;
}

// ---------- sidebar rows (FT31-03) ----------
// A sidebar Agent/terminal row drags its terminal's pane. Only a row of the
// workspace on screen whose pane lives in the context on screen can: the
// page has no pane for another workspace's terminal, and moving one out of
// another context would change which context it belongs to.
export const rowDraggable = ({ rowWs, ws, paneCtx, ctx }) => !!rowWs && rowWs === ws && !!paneCtx && paneCtx === ctx;

const leafList = (n) => (!n ? [] : n.k ? [n] : [...leafList(n.a), ...leafList(n.b)]);

// Move pane `key` (a leaf of one of `tabs`) to `target`. The pane leaves its
// old place — it is never copied — through `remove(tree, key)` (the page's
// removeEven: an equal row stays equal), and a tab left empty goes away.
//   {kind: 'pane', tabId, key, edge}: docked beside pane `key` of tab `tabId`
//     (dockTree), which may be the tab it came from (its own pane is gone
//     by then, so a drop onto itself is no move);
//   {kind: 'strip', beforeId}: a tab of its own before tab `beforeId` (last
//     when null or not found); a pane already alone in its tab moves that tab.
// `newTab(leaf)` builds the tab for a pane taken out of a split. Returns
// {tabs, tab}: the new list (tabs that change are new objects) and the tab
// that now holds the pane, or null when nothing changes.
export function movePane(tabs, key, target, { keyOf, remove, newTab }) {
  const from = tabs.find((t) => leafList(t.tree).some((l) => keyOf(l) === key));
  if (!from || !target) return null;
  const leaf = leafList(from.tree).find((l) => keyOf(l) === key);
  const rest = remove(from.tree, key);
  const left = rest && { ...from, tree: rest, focus: from.focus === key ? keyOf(leafList(rest)[0]) : from.focus };
  if (target.kind === 'strip') {
    if (!rest) {
      const others = tabs.filter((t) => t !== from);
      const at = others.findIndex((t) => t.id === target.beforeId);
      const next = moveTo(tabs, from.id, at < 0 ? others.length : at);
      return next && { tabs: next, tab: from };
    }
    const tab = newTab(leaf);
    const list = tabs.map((t) => (t === from ? left : t));
    const at = list.findIndex((t) => t.id === target.beforeId);
    const i = at < 0 ? list.length : at;
    return { tabs: [...list.slice(0, i), tab, ...list.slice(i)], tab };
  }
  const into = tabs.find((t) => t.id === target.tabId);
  if (!into) return null;
  const tree = dockTree(into === from ? rest : into.tree, target.key, leaf, target.edge, keyOf);
  if (!tree) return null;
  const tab = { ...into, tree, focus: key };
  const out = [];
  for (const t of tabs) {
    if (t === into) out.push(tab);
    else if (t === from) { if (left) out.push(left); }
    else out.push(t);
  }
  return { tabs: out, tab };
}

// 取消拆分: panes `keys` of tab `tabId` each leave its split for a tab of
// their own, in that order, right after the tab they came from (a drag to the
// strip before the tab that followed it, movePane). A tab keeps at least one
// pane: leaving every pane would only move the tab. The tab and the others
// keep their layout through `remove` (an equal row stays equal).
// → {tabs, moved: [new tab…]} or null (unknown tab or pane, nothing to keep).
export function unsplitPanes(tabs, tabId, keys, opts) {
  const at = tabs.findIndex((t) => t.id === tabId);
  if (at < 0 || !keys.length || new Set(keys).size !== keys.length) return null;
  const have = leafList(tabs[at].tree).map(opts.keyOf);
  if (keys.length >= have.length || !keys.every((k) => have.includes(k))) return null;
  const beforeId = tabs[at + 1]?.id ?? null;
  let list = tabs;
  const moved = [];
  for (const key of keys) {
    const m = movePane(list, key, { kind: 'strip', beforeId }, opts);
    if (!m) return null;
    list = m.tabs;
    moved.push(m.tab);
  }
  return { tabs: list, moved };
}

// 全部取消拆分: every pane but the first (in reading order, a before b) of
// the tab leaves it, so the tab keeps the first pane and the others follow it
// as tabs in tree order. → as unsplitPanes; null when the tab has one pane.
export function unsplitAll(tabs, tabId, opts) {
  const tab = tabs.find((t) => t.id === tabId);
  return tab ? unsplitPanes(tabs, tabId, leafList(tab.tree).map(opts.keyOf).slice(1), opts) : null;
}
