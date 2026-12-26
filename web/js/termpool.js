// xterm instance budget across workspaces (docs/api.md v1.10 「终端」): hidden
// terminals keep their xterm and socket and go on receiving output; only the
// least recently used beyond `max` (default 128) are released. Released panes
// of the current workspace come back on demand (one replay write); released
// panes of other workspaces are dropped. Pure bookkeeping over LRU.
import { LRU } from './lru.js';
import { DEFAULT_PERFORMANCE_MODE, performanceProfile } from './performance-model.js';

export const DEFAULT_MAX = performanceProfile(DEFAULT_PERFORMANCE_MODE).termPool.max;

export function termPoolMax(mode = DEFAULT_PERFORMANCE_MODE) {
  return performanceProfile(mode).termPool.max;
}

// MAC-11 / WEB-02: high performance keeps 128 on normal/.warning and trims to
// 40 on sustained .critical; eco trims to 40 normal, 20 .warning, 10 .critical.
// Never goes below what is on screen plus headroom, so the visible tab is never
// the one released.
export function pressureBudget(level, { mode = DEFAULT_PERFORMANCE_MODE, base, shown = 0 } = {}) {
  const profile = performanceProfile(mode).termPool;
  let step;
  if (typeof base === 'number') {
    step = base;
    if (level === 'warning') step = mode === 'eco' ? Math.ceil(base / 2) : base;
    else if (level === 'critical') step = mode === 'eco' ? Math.ceil(base / 4) : Math.ceil(base * 5 / 16);
  } else {
    step = level === 'warning' ? profile.warning : level === 'critical' ? profile.critical : profile.max;
  }
  return Math.max(step, shown + 2);
}

// WebGL context budget under memory pressure: high keeps 12 on normal/.warning
// and trims to 6 on .critical; eco trims to 12 normal, 6 .warning, 3 .critical.
export function webglPressureBudget(level, { mode = DEFAULT_PERFORMANCE_MODE, shown = 0 } = {}) {
  const profile = performanceProfile(mode).termPool;
  const step = level === 'warning' ? profile.webglWarning : level === 'critical' ? profile.webglCritical : profile.webglMax;
  return Math.min(profile.webglMax, Math.max(shown, step));
}

export class TermPool {
  // release(pane): free the pane's xterm and socket.
  // isPinned(id, pane): an optional predicate for panes that must not be
  // evicted while they are on screen (the visible split, not just the focused
  // one). Pinned entries are skipped when trimming; if every entry is pinned
  // the pool keeps them rather than blanking the screen.
  constructor({ max = DEFAULT_MAX, release, isPinned } = {}) {
    this.lru = new LRU(max);
    this.panes = new Map(); // terminal id -> pane (live xterm or released)
    this.pinned = new Set(); // a borrowed floating pane keeps its output stream, also while collapsed
    this.isPinned = typeof isPinned === 'function' ? isPinned : null;
    this.release = release;
  }
  get max() { return this.lru.max; }
  setMax(n) { this.lru.max = Math.max(1, n | 0); this.trim(); }
  get(id) { return this.panes.get(id) || null; }
  add(id, pane) { this.panes.set(id, pane); this.touch(id); }
  // `id` was used (shown, focused, created): it is the last to go
  touch(id) { if (this.panes.has(id)) { this.lru.delete(id); this.lru.order.unshift(id); this.trim(); } }
  pin(id) { this.pinned.add(id); this.touch(id); }
  unpin(id) { this.pinned.delete(id); this.trim(); }
  // forget without releasing (the caller disposed it)
  delete(id) { this.pinned.delete(id); this.panes.delete(id); this.lru.delete(id); }
  // live xterm instances, most recent first
  live() { return this.lru.keys(); }
  // Pre-evict down to max - 1 before allocating a new pooled resource (e.g. a
  // WebGL context) so active resources never transiently exceed `max`.
  reserve(id) {
    this.trim(this.lru.has(id) ? this.max : Math.max(0, this.max - 1));
  }
  protectedEntry(id) {
    if (this.pinned.has(id)) return true;
    const isPinned = this.isPinned;
    if (!isPinned) return false;
    const pane = this.panes.get(id);
    try { if (isPinned(id, pane)) return true; } catch { /* try the pane-first form */ }
    try { return !!isPinned(pane, id); } catch { return false; }
  }
  trim(limit = this.max) {
    const ids = [];
    while (this.lru.order.length > limit) {
      const at = this.lru.order.findLastIndex(id => !this.protectedEntry(id));
      if (at < 0) break;
      ids.unshift(...this.lru.order.splice(at, 1));
    }
    this.evict(ids);
  }
  evict(ids) { for (const id of ids) { const p = this.panes.get(id); if (p) this.release(p, id); } }
}
