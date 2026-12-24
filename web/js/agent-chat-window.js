import { CHAT_WINDOW } from './agent-chat-model.js';

function userPromptBaseId(it) {
  if (!it || it.type !== 'message' || it.role !== 'user' || typeof it.id !== 'string' || !it.id || it.id.startsWith('record:')) return '';
  const colon = it.id.indexOf(':');
  return colon >= 0 ? it.id.slice(0, colon) : it.id;
}

function sameWindowValue(a, b) {
  if (a === b) return true;
  if (!a || !b || typeof a !== 'object' || typeof b !== 'object') return false;
  if (Array.isArray(a)) {
    if (!Array.isArray(b) || a.length !== b.length) return false;
    for (let i = 0; i < a.length; i++) if (!sameWindowValue(a[i], b[i])) return false;
    return true;
  }
  if (Array.isArray(b)) return false;
  let countA = 0;
  for (const k in a) {
    if (!Object.hasOwn(a, k) || a[k] === undefined) continue;
    countA++;
    if (!Object.hasOwn(b, k) || !sameWindowValue(a[k], b[k])) return false;
  }
  let countB = 0;
  for (const k in b) {
    if (Object.hasOwn(b, k) && b[k] !== undefined) countB++;
  }
  return countA === countB;
}

// Scroll by half a window so the reader's current text stays mounted.
// A folded step costs a third of a full message by default; when foldedProcess
// is active in a real session viewport, result rows (which emit zero DOM) cost
// 0 and folded tool/thinking steps cost 0.2 (bounded by MAX_FOLDED_SPAN) so
// 400-step tool turns never evict surrounding user and assistant messages.
const budget = CHAT_WINDOW * 3;
const MAX_FOLDED_SPAN = CHAT_WINDOW * 12;
const FOLDED_BUDGET = budget * 2;
const FOLDED_MAX_SPAN = MAX_FOLDED_SPAN * 2;
function walk(rows, edge, direction, remaining, foldedProcess = false, maxSteps = Infinity) {
  let steps = 0;
  while (direction < 0 ? edge > 0 : edge < rows.length) {
    if (steps >= maxSteps) break;
    const type = rows[direction < 0 ? edge - 1 : edge].type;
    let cost;
    if (foldedProcess) {
      cost = type === 'result' ? 0 : (type === 'tool' || type === 'thinking' ? 0.2 : 3);
    } else {
      cost = type === 'tool' || type === 'result' || type === 'thinking' ? 1 : 3;
    }
    remaining -= cost;
    if (remaining < 0) break;
    edge += direction;
    steps++;
  }
  return edge;
}

// Server cursors address whole JSONL records, never individual content blocks.
// Keep all blocks in the two boundary records reachable locally, including
// records that are larger than a window by themselves.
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
  // Don't fetch another record page if it would evict what we just showed.
  // Large image and tool payloads are still available by scrolling.
  get canFill() {
    return this.canFillWith(null);
  }
  canFillWith(opts = null) {
    const folded = Boolean(opts?.foldedProcess);
    const maxSpan = folded ? MAX_FOLDED_SPAN : Infinity;
    return this.start > 0 && !this.from && !this.later && this.end - this.start < 4 * 1024 * 1024
      && walk(this.items, this.to, -1, budget - CHAT_WINDOW / 3, folded, maxSpan) === 0;
  }
  seek(id, offset) {
    const at = this.items.findIndex(it => it.id === id && it.offset === offset);
    if (at < 0) return false;
    const from = Math.floor(at / CHAT_WINDOW) * CHAT_WINDOW;
    const to = Math.min(this.items.length, from + CHAT_WINDOW);
    if (from !== this.from || to !== this.to) { this.from = from; this.to = to; this.rev++; }
    return true;
  }
  move(dir, continuous = false, opts = null) {
    if (continuous) {
      if (dir === 'before' && this.from > 0) this.slide(dir, this.from, opts);
      else if (dir === 'after' && this.to < this.items.length) this.slide(dir, this.to, opts);
      else return false;
    } else if (dir === 'before' && this.from > 0) {
      this.to = this.from;
      this.from = Math.max(0, this.to - CHAT_WINDOW);
    } else if (dir === 'after' && this.to < this.items.length) {
      this.from = this.to;
      this.to = Math.min(this.items.length, this.from + CHAT_WINDOW);
    } else return false;
    this.rev++;
    return true;
  }
  slide(dir, edge, opts = null) {
    const folded = Boolean(opts?.foldedProcess);
    const winBudget = folded ? FOLDED_BUDGET : budget;
    const maxSpan = folded ? FOLDED_MAX_SPAN : Infinity;
    const halfSpan = folded ? Math.floor(FOLDED_MAX_SPAN / 2) : Infinity;
    if (dir === 'before') {
      this.from = walk(this.items, edge, -1, winBudget / 2, folded, halfSpan);
      this.to = walk(this.items, this.from, 1, winBudget, folded, maxSpan);
    } else {
      this.to = walk(this.items, edge, 1, winBudget / 2, folded, halfSpan);
      this.from = walk(this.items, this.to, -1, winBudget, folded, maxSpan);
    }
  }
  merge(rows, dedupe, offsets, preferIncomingOnEqual = false) {
    let applied = false;
    for (const [i, it] of rows.entries()) {
      const promptBase = userPromptBaseId(it);
      if (dedupe && promptBase) {
        const seen = this.userPromptBases.get(promptBase);
        if (seen && seen.offset !== it.offset) continue;
      }
      const idx = this.byId.get(it.id);
      if (idx !== undefined) {
        const slot = idx - this.base;
        const prev = this.items[slot];
        if (!sameWindowValue(prev, it)) {
          const prevBase = userPromptBaseId(prev);
          this.items[slot] = it;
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
        } else if (preferIncomingOnEqual && prev !== it) {
          this.items[slot] = it;
        }
      } else {
        this.byId.set(it.id, this.base + this.items.length);
        this.items.push(it);
        this.slotOffsets.push(offsets ? offsets[i] : it.offset);
        if (promptBase) {
          const seen = this.userPromptBases.get(promptBase);
          if (seen) seen.count++;
          else this.userPromptBases.set(promptBase, { offset: it.offset, count: 1 });
        }
        applied = true;
      }
    }
    return applied;
  }
  read(page, dir, continuous = false, opts = null) {
    const folded = Boolean(opts?.foldedProcess);
    const tail = dir === 'tail';
    const fill = dir === 'fill';
    const maxSpan = folded ? (tail ? FOLDED_MAX_SPAN : MAX_FOLDED_SPAN) : Infinity;
    const winBudget = folded && tail ? FOLDED_BUDGET : budget;
    const prepend = fill || (continuous && dir === 'before');
    const append = continuous && dir === 'after';
    const previous = prepend && { items: this.items, offsets: this.slotOffsets, end: this.end, newer: this.newer };
    if (!tail && !append) {
      this.items = [];
      this.slotOffsets = [];
      this.byId.clear();
      this.userPromptBases.clear();
      this.base = 0;
      this.start = page.start;
    }
    let edge = this.items.length;
    const applied = this.merge(page.items, tail || append);
    this.end = page.end;
    this.newer = page.newer;
    if (tail && !applied) return false;
    if (prepend) {
      edge = this.items.length;
      this.merge(previous.items, true, previous.offsets, true);
      this.end = previous.end;
      this.newer = previous.newer;
    }
    if ((prepend && !fill) || append) {
      this.slide(dir, edge, opts);
    } else {
      this.to = dir === 'after' ? Math.min(this.items.length, CHAT_WINDOW) : this.items.length;
      this.from = continuous && dir !== 'after'
        ? walk(this.items, this.to, -1, winBudget, folded, maxSpan) : Math.max(0, this.to - CHAT_WINDOW);
    }
    // Evict only complete records at the far edge. The next request in the
    // opposite direction resumes at the first byte of the discarded record.
    if (prepend && this.to < this.items.length) {
      const cut = this.slotOffsets.lastIndexOf(this.slotOffsets[this.to - 1]) + 1;
      if (cut < this.items.length) {
        this.end = this.slotOffsets[cut];
        this.newer = true;
        this.discard(cut, this.items.length);
      }
    } else if ((tail || append || fill) && this.from > 0) {
      const cut = this.slotOffsets.indexOf(this.slotOffsets[this.from]);
      if (cut > 0) {
        this.start = this.slotOffsets[cut];
        this.discard(0, cut);
        this.base += cut;
        this.from -= cut;
        this.to -= cut;
      }
    }
    this.rev++;
    return true;
  }
  discard(from, to) {
    for (let i = from; i < to; i++) {
      const dropped = this.items[i];
      this.byId.delete(dropped.id);
      const base = userPromptBaseId(dropped);
      if (base) {
        const seen = this.userPromptBases.get(base);
        if (--seen.count === 0) this.userPromptBases.delete(base);
      }
    }
    this.items.splice(from, to - from);
    this.slotOffsets.splice(from, to - from);
  }
}
