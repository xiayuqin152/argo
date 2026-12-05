import { CHAT_WINDOW } from './agent-chat-model.js';

function userPromptBaseId(it) {
  if (!it || it.type !== 'message' || it.role !== 'user' || typeof it.id !== 'string' || !it.id || it.id.startsWith('record:')) return '';
  const colon = it.id.indexOf(':');
  return colon >= 0 ? it.id.slice(0, colon) : it.id;
}

// Server cursors address whole JSONL records, never individual content blocks.
// Keep one bounded server page and page its blocks locally before crossing a
// record boundary. Only visible blocks are projected into the DOM.
export class ChatWindow {
  constructor() { this.rev = 0; this.clear(); }
  clear() {
    this.items = [];
    this.slotOffsets = [];
    this.byId = new Map();
    this.userPromptBases = new Map();
    this.base = 0;
    this.start = this.end = this.from = this.to = 0;
    this.newer = false;
    this.rev = (this.rev || 0) + 1;
  }
  get visible() { return this.items.slice(this.from, this.to); }
  get older() { return this.from > 0 || this.start > 0; }
  get later() { return this.to < this.items.length || this.newer; }
  seek(id, offset) {
    const at = this.items.findIndex(it => it.id === id && it.offset === offset);
    if (at < 0) return false;
    const from = Math.floor(at / CHAT_WINDOW) * CHAT_WINDOW;
    const to = Math.min(this.items.length, from + CHAT_WINDOW);
    if (from !== this.from || to !== this.to) { this.from = from; this.to = to; this.rev++; }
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
    this.rev++;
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
      this.slotOffsets = [];
      this.byId.clear();
      this.userPromptBases.clear();
      this.base = 0;
    }
    let applied = false;
    for (const it of page.items) {
      const promptBase = userPromptBaseId(it);
      if (tail && promptBase) {
        const seen = this.userPromptBases.get(promptBase);
        if (seen && seen.offset !== it.offset) continue;
      }
      const idx = this.byId.get(it.id);
      if (idx !== undefined) {
        const slot = idx - this.base;
        const prev = this.items[slot];
        const prevBase = userPromptBaseId(prev);
        this.items[slot] = it;
        if (this.slotOffsets[slot] === undefined) this.slotOffsets[slot] = it.offset;
        if (prevBase !== promptBase) {
          if (prevBase) {
            const oldSeen = this.userPromptBases.get(prevBase);
            if (oldSeen) {
              oldSeen.count--;
              if (oldSeen.count <= 0) this.userPromptBases.delete(prevBase);
            }
          }
          if (promptBase) {
            const seen = this.userPromptBases.get(promptBase);
            if (seen) seen.count++;
            else this.userPromptBases.set(promptBase, { offset: it.offset, count: 1 });
          }
        }
        applied = true;
      } else {
        this.byId.set(it.id, this.base + this.items.length);
        this.items.push(it);
        this.slotOffsets.push(it.offset);
        if (promptBase) {
          const seen = this.userPromptBases.get(promptBase);
          if (seen) seen.count++;
          else this.userPromptBases.set(promptBase, { offset: it.offset, count: 1 });
        }
        applied = true;
      }
    }
    if (tail && !applied) {
      this.end = page.end; this.newer = page.newer;
      return false;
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
      const offset = this.slotOffsets[this.from];
      const cut = this.slotOffsets.indexOf(offset);
      if (cut > 0) {
        for (let i = 0; i < cut; i++) {
          const dropped = this.items[i];
          this.byId.delete(dropped.id);
          const promptBase = userPromptBaseId(dropped);
          if (promptBase) {
            const seen = this.userPromptBases.get(promptBase);
            if (seen) {
              seen.count--;
              if (seen.count <= 0) this.userPromptBases.delete(promptBase);
            }
          }
        }
        this.items = this.items.slice(cut);
        this.slotOffsets = this.slotOffsets.slice(cut);
        this.base += cut;
        this.start = offset;
        this.from -= cut;
        this.to -= cut;
      }
    }
    this.rev++;
    return true;
  }
}
