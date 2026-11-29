// Small LRU of keys (pure). Used for the VS Code iframes: the most recently
// used `max` contexts keep a live iframe, older ones are evicted (docs/api.md
// v1.5, v1.7: default 2, settable 1~3).
export class LRU {
  constructor(max) { this.max = Math.max(1, max | 0); this.order = []; }
  // Mark `key` most recent; returns the keys that fell out.
  touch(key) {
    this.order = [key, ...this.order.filter((k) => k !== key)];
    return this.trim();
  }
  setMax(n) { this.max = Math.max(1, n | 0); return this.trim(); }
  trim() { return this.order.length > this.max ? this.order.splice(this.max) : []; }
  delete(key) { this.order = this.order.filter((k) => k !== key); }
  has(key) { return this.order.includes(key); }
  keys() { return [...this.order]; }
}
