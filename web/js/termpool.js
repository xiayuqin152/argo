// xterm instance budget across workspaces (docs/api.md v1.10 「终端」): hidden
// terminals keep their xterm and socket and go on receiving output; only the
// least recently used beyond `max` (default 128) are released. Released panes
// of the current workspace come back on demand (one replay write); released
// panes of other workspaces are dropped. Pure bookkeeping over LRU.
import { LRU } from './lru.js';

export const DEFAULT_MAX = 128;

// MAC-11 / WEB-02: transient macOS .warning pressure keeps the full terminal
// budget so builds/Docker spikes do not evict live terminals; only sustained
// .critical pressure trims the pool (to 40 at default 128), and it comes back
// when the system says normal. It never goes below what is on screen plus a
// little headroom, so the visible tab is never the one released.
export function pressureBudget(level, { base = DEFAULT_MAX, shown = 0 } = {}) {
  const step = level === 'critical' ? Math.ceil(base * 5 / 16) : base;
  return Math.max(step, shown + 2);
}

export class TermPool {
  // release(pane): free the pane's xterm and socket
  constructor({ max = DEFAULT_MAX, release } = {}) {
    this.lru = new LRU(max);
    this.panes = new Map(); // terminal id -> pane (live xterm or released)
    this.pinned = new Set(); // a borrowed floating pane keeps its output stream, also while collapsed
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
  trim(limit = this.max) {
    const ids = [];
    while (this.lru.order.length > limit) {
      const at = this.lru.order.findLastIndex(id => !this.pinned.has(id));
      if (at < 0) break;
      ids.unshift(...this.lru.order.splice(at, 1));
    }
    this.evict(ids);
  }
  evict(ids) { for (const id of ids) { const p = this.panes.get(id); if (p) this.release(p, id); } }
}
