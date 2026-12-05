// Read xterm on its owner thread. Only strings and exceptional Unicode cells
// cross the Worker boundary; no DOM, terminal object or per-character map.
import { lineSpan, reflowRevision } from '../vendor/xterm/deferred-reflow.mjs';

export function sourceStamp(term) {
  const buffer = term.buffer.active;
  return [buffer, term.cols, term.rows, buffer.length, buffer.baseY,
    buffer.cursorX, buffer.cursorY, buffer.getLine(0)?._line,
    buffer.getLine(buffer.length - 1)?._line, reflowRevision(buffer)];
}

export function sameSource(term, stamp) {
  const now = sourceStamp(term);
  return now.every((value, i) => value === stamp[i]);
}

const NON_ASCII = /[^\x20-\x7e]/;

function readRow(term, y, reusable) {
  const buffer = term.buffer.active, line = buffer.getLine(y);
  const span = buffer.type === 'normal' ? lineSpan(buffer, line) : term.cols;
  const text = line.translateToString(false, 0, span);
  const cells = [];
  // ASCII cells are implicit. Keep only wide tails, surrogate pairs and
  // combining sequences, without a per-character retained object graph.
  if (NON_ASCII.test(text)) {
    for (let x = 0; x < span; x++) {
      const cell = line.getCell(x, reusable), chars = cell.getChars(), width = cell.getWidth();
      if (width !== 1 || (chars && (chars.length !== 1 || chars.charCodeAt(0) > 126))) cells.push(x, chars, width);
    }
  }
  return { text, cells, span, isWrapped: line.isWrapped, empty: line.getCell(span - 1, reusable)?.getCode() === 0 };
}

function snapshot(term, getRow) {
  const buffer = term.buffer.active;
  const rows = [];
  const wrapped = new Uint8Array(buffer.length);
  const lastEmpty = new Uint8Array(buffer.length);
  const empty = new Uint8Array(buffer.length);
  const spans = new Uint32Array(buffer.length);
  const cells = {};
  let previous;
  for (let y = 0; y < buffer.length; y++) {
    const row = getRow(y);
    wrapped[y] = Number(row.isWrapped);
    empty[y] = Number(row.empty);
    spans[y] = row.span;
    if (row.isWrapped && previous) lastEmpty[y - 1] = Number(previous.empty);
    if (row.cells.length) cells[y] = row.cells;
    rows.push(row.text);
    previous = row;
  }
  return { cols: term.cols, height: term.rows, baseY: buffer.baseY, rows, wrapped, lastEmpty, empty, spans, cells };
}

export function readSearchBuffer(term) {
  const reusable = term.buffer.active.getNullCell?.();
  return snapshot(term, y => readRow(term, y, reusable));
}

// One live source subscription per terminal, shared by the addon and temporary
// workspace reveal. clear/reset have no sufficient public mutation event;
// restore their original instance methods when the last observer leaves.
const sources = new WeakMap();
export function observeSearchSource(term, changed) {
  let source = sources.get(term);
  if (!source) {
    const listeners = new Set(), subscriptions = [], structures = [];
    const notify = event => { for (const listener of [...listeners]) listener(event); };
    const bind = () => {
      for (const sub of structures.splice(0)) sub.dispose();
      const service = term._core._bufferService;
      for (const buffer of [service.buffers.normal, service.buffers.alt]) {
        for (const kind of ['Trim', 'Insert', 'Delete']) structures.push(buffer.lines['on' + kind](data => {
          if (service.buffer === buffer) notify({ kind: kind.toLowerCase(), data });
        }));
      }
    };
    bind();
    subscriptions.push(term.onWriteParsed(() => notify({ kind: 'parsed' })),
      term.onResize(() => notify({ kind: 'full', reason: 'resize' })),
      term.buffer.onBufferChange(() => { bind(); notify({ kind: 'full', reason: 'buffer' }); }));
    const originals = new Map();
    for (const name of ['clear', 'reset']) {
      const original = term[name];
      const wrapped = function (...args) {
        const result = original.apply(this, args);
        if (name === 'reset') bind();
        notify({ kind: 'full', reason: name });
        return result;
      };
      originals.set(name, { original, wrapped });
      term[name] = wrapped;
    }
    source = { listeners, dispose() {
      for (const sub of [...subscriptions, ...structures]) sub.dispose();
      for (const [name, { original, wrapped }] of originals) if (term[name] === wrapped) term[name] = original;
      sources.delete(term);
    } };
    sources.set(term, source);
  }
  source.listeners.add(changed);
  let disposed = false;
  return { dispose() {
    if (disposed) return;
    disposed = true;
    source.listeners.delete(changed);
    if (!source.listeners.size) source.dispose();
  } };
}

// Pinned xterm can mutate every screen row but emit only the final parse's
// dirty range (and no viewport refresh while scrolled up). Retain history;
// reread the transformed old screen, new screen and unknown rows instead.
export class SearchBufferReader {
  constructor(term, changed) {
    this.term = term;
    this.rows = new Map();
    this.reset();
    this.subscription = observeSearchSource(term, event => { this.update(event); changed(event); });
  }

  reset() {
    this.rows.clear();
    this.base = this.length = 0;
    this.full = true;
    this.ops = [];
    this.dirty = new Set();
    this.screen = this.currentScreen();
    this.reflow = reflowRevision(this.term.buffer.active);
  }

  currentScreen() {
    const screen = new Set();
    const start = this.base + this.term.buffer.active.baseY;
    for (let i = 0; i < this.term.rows; i++) screen.add(start + i);
    return screen;
  }

  moveIndices(transform) {
    const moveSet = (src) => {
      const dst = new Set();
      for (const key of src) {
        const y = transform(key - this.base);
        if (y >= 0) dst.add(this.base + y);
      }
      return dst;
    };
    this.screen = moveSet(this.screen);
    this.dirty = moveSet(this.dirty);
  }

  extend(length) {
    if (length <= this.length) return;
    this.ops.push({ kind: 'insert', index: this.length, amount: length - this.length });
    for (let y = this.length; y < length; y++) this.dirty.add(this.base + y);
    this.length = length;
  }

  update({ kind, data }) {
    if (kind === 'full' || this.reflow !== reflowRevision(this.term.buffer.active)) { this.reset(); return; }
    if (this.full) return;
    if (kind === 'trim') {
      const amount = Math.min(data, this.length);
      // Rows, dirty entries and the previous screen use the same absolute
      // keys. A trim only drops its prefix; even a large pending dirty set
      // needs no N-entry reindexing on each output line.
      for (let y = 0; y < amount; y++) {
        this.rows.delete(this.base + y);
        this.dirty.delete(this.base + y);
        this.screen.delete(this.base + y);
      }
      this.base += amount;
      this.length -= amount;
      this.ops.push({ kind, amount });
    } else if (kind === 'delete') {
      const { index } = data, amount = Math.min(data.amount, Math.max(0, this.length - index));
      for (let y = index; y < this.length; y++) {
        const row = this.rows.get(this.base + y + amount);
        if (row) this.rows.set(this.base + y, row); else this.rows.delete(this.base + y);
      }
      this.length -= amount;
      this.moveIndices(y => y < index ? y : y >= index + amount ? y - amount : -1);
      this.ops.push({ kind, index, amount });
    } else if (kind === 'insert') {
      const { index, amount } = data;
      this.extend(index);
      for (let y = this.length - 1; y >= index; y--) {
        const row = this.rows.get(this.base + y);
        if (row) this.rows.set(this.base + y + amount, row); else this.rows.delete(this.base + y + amount);
        this.rows.delete(this.base + y);
      }
      this.length += amount;
      this.moveIndices(y => y < index ? y : y + amount);
      for (let y = index; y < index + amount; y++) this.dirty.add(this.base + y);
      this.ops.push({ kind, index, amount });
    } else if (kind === 'parsed') {
      for (const y of this.screen) this.dirty.add(y);
      this.screen = this.currentScreen();
      for (const y of this.screen) this.dirty.add(y);
      this.extend(this.term.buffer.active.length);
    }
    if (this.ops.length > 512) { this.reset(); return; }
  }

  read(full) {
    if (this.reflow !== reflowRevision(this.term.buffer.active)) this.reset();
    if (this.full) {
      this.length = this.term.buffer.active.length;
      for (let y = 0; y < this.length; y++) this.dirty.add(this.base + y);
    }
    const rows = [];
    const reusable = this.dirty.size ? this.term.buffer.active.getNullCell?.() : undefined;
    for (const key of this.dirty) {
      const y = key - this.base;
      if (y < 0 || y >= this.length) continue;
      const row = readRow(this.term, y, reusable);
      this.rows.set(key, row);
      rows.push([y, row]);
    }
    const input = full || this.full ? { snapshot: snapshot(this.term, y => this.rows.get(this.base + y)) }
      : { patch: { ops: this.ops, rows, length: this.length, baseY: this.term.buffer.active.baseY } };
    this.full = false;
    this.ops = [];
    this.dirty.clear();
    this.screen = this.currentScreen();
    return input;
  }

  dispose() { this.subscription.dispose(); this.reset(); }
}
