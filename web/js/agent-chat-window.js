import { CHAT_WINDOW } from './agent-chat-model.js';

// Server cursors address whole JSONL records, never individual content blocks.
// Keep one bounded server page and page its blocks locally before crossing a
// record boundary. Only visible blocks are projected into the DOM.
export class ChatWindow {
  constructor() { this.clear(); }
  clear() {
    this.items = [];
    this.byId = new Map();
    this.base = 0;
    this.start = this.end = this.from = this.to = 0;
    this.newer = false;
  }
  get visible() { return this.items.slice(this.from, this.to); }
  get older() { return this.from > 0 || this.start > 0; }
  get later() { return this.to < this.items.length || this.newer; }
  seek(id, offset) {
    const at = this.items.findIndex(it => it.id === id && it.offset === offset);
    if (at < 0) return false;
    this.from = Math.floor(at / CHAT_WINDOW) * CHAT_WINDOW;
    this.to = Math.min(this.items.length, this.from + CHAT_WINDOW);
    return true;
  }
  move(dir) {
    if (dir === 'before' && this.from > 0) {
      this.to = this.from;
      this.from = Math.max(0, this.to - CHAT_WINDOW);
    } else if (dir === 'after' && this.to < this.items.length) {
      this.from = this.to;
      this.to = Math.min(this.items.length, this.from + CHAT_WINDOW);
    } else return false;
    return true;
  }
  read(page, dir) {
    const tail = dir === 'tail';
    if (tail && !page.items.length) {
      this.end = page.end; this.newer = page.newer;
      return false;
    }
    if (!tail) {
      this.items = [];
      this.byId.clear();
      this.base = 0;
    }
    for (const it of page.items) {
      const idx = this.byId.get(it.id);
      if (idx !== undefined) this.items[idx - this.base] = it;
      else {
        this.byId.set(it.id, this.base + this.items.length);
        this.items.push(it);
      }
    }
    if (!tail) this.start = page.start;
    this.end = page.end;
    this.newer = page.newer;
    this.from = dir === 'after' ? 0 : Math.max(0, this.items.length - CHAT_WINDOW);
    this.to = Math.min(this.items.length, this.from + CHAT_WINDOW);
    if (tail && this.from > 0) {
      // Polling must not accumulate old pages. Drop only complete records;
      // retain the prefix of a record straddling the visible window so every
      // block remains reachable, even when that one record has >300 blocks.
      const offset = this.items[this.from].offset;
      const cut = this.items.findIndex(it => it.offset === offset);
      if (cut > 0) {
        for (let i = 0; i < cut; i++) this.byId.delete(this.items[i].id);
        this.items = this.items.slice(cut);
        this.base += cut;
        this.start = offset;
        this.from -= cut;
        this.to -= cut;
      }
    }
    return true;
  }
}
