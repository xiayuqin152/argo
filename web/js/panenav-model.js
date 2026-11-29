// Tab and pane navigation (MAC-08): ⌘⇧] / ⌘⇧[ and ⌃Tab / ⌃⇧Tab step through
// the tabs of the current context, ⌘⌥←→↑↓ move the focus to the split pane on
// that side. Pure geometry over the panes' screen rectangles so node tests can
// pin the choice.

// The tab `step` places away from `active`, wrapping at both ends. null when
// there is nothing to switch to.
export function stepTab(ids, active, step) {
  if (!ids.length) return null;
  const i = ids.indexOf(active);
  if (i < 0) return ids[0];
  if (ids.length === 1) return null;
  return ids[((i + step) % ids.length + ids.length) % ids.length];
}

const EPS = 2; // px: a split divider is a few pixels wide

// rects: [{ key, left, top, right, bottom }]. Returns the key of the pane
// next to `from` in direction dir ('left' | 'right' | 'up' | 'down'), or null
// at the edge. A pane that shares an edge span with `from` wins over one that
// is only diagonal; among those, the nearest, then the one with the larger
// shared span, then the one whose centre is closest. No wrapping: the edge of
// the tab stays the edge, like iTerm2 and VS Code.
export function paneToward(rects, from, dir) {
  const cur = rects.find((r) => r.key === from);
  if (!cur) return null;
  const horizontal = dir === 'left' || dir === 'right';
  const gap = (r) => {
    switch (dir) {
      case 'left': return cur.left - r.right;
      case 'right': return r.left - cur.right;
      case 'up': return cur.top - r.bottom;
      case 'down': return r.top - cur.bottom;
      default: return -Infinity;
    }
  };
  const overlap = (r) => horizontal
    ? Math.min(cur.bottom, r.bottom) - Math.max(cur.top, r.top)
    : Math.min(cur.right, r.right) - Math.max(cur.left, r.left);
  const centre = (r) => horizontal
    ? Math.abs((r.top + r.bottom) / 2 - (cur.top + cur.bottom) / 2)
    : Math.abs((r.left + r.right) / 2 - (cur.left + cur.right) / 2);
  let best = null;
  for (const r of rects) {
    if (r.key === from || r.right - r.left <= 0 || r.bottom - r.top <= 0) continue;
    const d = gap(r);
    if (d < -EPS) continue; // not on that side
    const o = overlap(r);
    const score = [o > EPS ? 0 : 1, Math.max(0, d), -o, centre(r)];
    if (!best || less(score, best.score)) best = { key: r.key, score };
  }
  return best?.key ?? null;
}
function less(a, b) {
  for (let i = 0; i < a.length; i++) if (a[i] !== b[i]) return a[i] < b[i];
  return false;
}
