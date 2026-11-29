// FT124-03: while 「演示中」 (FT124-02, the Mac shell's switch) credentials in a
// terminal are covered with 「••••」 on screen: xterm decorations over the
// cells loomd's redact rules name. The buffer is not changed, so copying and
// 发给 Agent still carry the real text; leaving the presentation removes every
// cover at once. Scrollback is covered too (one scan when it starts, then the
// rows new output touched).
import { api } from './api.js';
import { redactText } from './redact.js';
import { logicalLines, coverRanges, presenting, MASK_BATCH } from './termmask-model.js';
import { lineSpan, reflowRevision } from '../vendor/xterm/deferred-reflow.mjs';

const SCAN_DELAY = 120; // ms after output before the touched rows are asked about
// BG238-01: loomd did not answer: the lines stay covered whole and are asked
// about again after these waits (the last one repeats).
export const RETRY_MS = [1000, 2000, 5000, 10000];
const masks = new Set();

export class TermMask {
  constructor(pane) {
    this.pane = pane;
    this.decos = new Set(); // covers on screen; their markers follow the buffer
    this.rowDecos = new WeakMap(); // native BufferLine identity follows scroll/trim
    this.done = 0;          // rows below this were asked about (absolute buffer rows)
    this.epoch = 0;
    this.reflow = 0;
    this.timer = 0;
    this.retry = 0;         // BG238-01: asks again after loomd did not answer
    this.busy = -1;         // epoch of the scan waiting for loomd
    this.again = false;     // output came while it waited
    this.fails = 0;
    masks.add(this);
  }
  get term() { return this.pane.term; }
  // A new xterm, a reset, another buffer or reflow: old cell ranges are stale.
  restart() {
    this.clear();
    if (this.term) this.reflow = reflowRevision(this.term.buffer.active);
    if (presenting()) { this.rough(true); this.soon(true); }
  }
  refreshReflow() {
    if (!this.term || this.reflow === reflowRevision(this.term.buffer.active)) return false;
    this.restart();
    return true;
  }
  clear() {
    this.epoch++;
    clearTimeout(this.timer); this.timer = 0;
    clearTimeout(this.retry); this.retry = 0;
    for (const d of this.decos) d.dispose();
    this.decos.clear();
    this.rowDecos = new WeakMap();
    this.done = 0;
    this.again = false;
    this.fails = 0;
  }
  dispose() { this.clear(); masks.delete(this); }
  *covers(t, first, last) {
    const b = t.buffer.active;
    for (let y = Math.max(0, first); y <= last && y < b.length; y++) {
      const line = b.getLine(y), entries = this.rowDecos.get(line._line ?? line);
      if (entries) yield* entries;
    }
  }
  // New output: the screen rows (and anything written below what was asked about).
  // BG270-01: until loomd answers, a line the page's own copy of the rules
  // (redact.js) finds a credential in is covered whole, before it is drawn.
  output() { if (presenting() && !this.refreshReflow()) { this.rough(); this.soon(false); } }
  // A pending full scan must not expose a newly revealed history window,
  // including trim replacing its content without changing viewportY.
  scroll() {
    if (!presenting() || this.refreshReflow()) return;
    const b = this.term.buffer.active;
    if (this.done < b.length) this.rough(true);
  }
  soon(all) {
    if (all) this.done = 0;
    if (this.timer) return;
    this.timer = setTimeout(() => { this.timer = 0; this.scan(); }, all ? 0 : SCAN_DELAY);
  }
  // The lines new output can have touched: the screen and below what was asked about.
  touched(t, from = this.done, end = t.buffer.active.length, complete = true) {
    const b = t.buffer.active;
    const start = Math.max(0, Math.min(from, b.baseY + b.cursorY - t.rows + 1));
    return { end, lines: this.readLines(t, start, end, complete) };
  }
  readLines(t, start, end, complete = true) {
    const b = t.buffer.active;
    const cell = b.getNullCell();
    const getRow = (y) => {
      // xterm's circular list can return a live slot beyond its logical end.
      if (y < 0 || y >= b.length) return null;
      const line = b.getLine(y);
      if (!line) return null;
      // Match export's retained normal-buffer text while mapping each
      // character back to its physical cell for decorations. Capacity padding
      // and the wide-character wrap pad are not part of a credential.
      let span = b.type === 'normal' ? lineSpan(b, line) : t.cols;
      const next = y + 1 < b.length ? b.getLine(y + 1) : null, last = line.getCell(span - 1);
      if (next?.isWrapped && next.getCell(0)?.getWidth() === 2 && last?.getWidth() === 1 && !last.getChars()) span--;
      const partial = !complete && span > t.cols;
      if (!complete) span = Math.min(span, t.cols);
      const cells = [];
      for (let x = 0; x < span; x++) { const c = line.getCell(x, cell); cells.push({ chars: c?.getChars() || '', width: c ? c.getWidth() : 1 }); }
      return { cells, wrapped: line.isWrapped, partial };
    };
    return logicalLines(getRow, start, end, complete);
  }
  // Restart/scroll protects the reading viewport; output covers the cursor's
  // screen. Incomplete wrapped context is covered conservatively; only the
  // asynchronous precise scan completes its potentially long logical line.
  rough(viewport = false) {
    const t = this.term;
    if (!t) return;
    const b = t.buffer.active;
    const end = viewport ? Math.min(b.length, b.viewportY + t.rows) : b.length;
    for (const l of this.touched(t, viewport ? b.viewportY : Infinity, end, false).lines) {
      if (!l.partial && redactText(l.text) === l.text) continue;
      const last = l.at.length ? l.at[l.at.length - 1].y : l.y;
      // Covered already for this very text (loomd's answer or an earlier pass).
      let covered = false;
      const missing = l.partial ? new Map(coverRanges(l, [[0, l.text.trimEnd().length]]).map(r => [r.y, r])) : null;
      for (const d of this.covers(t, l.y, last)) {
        if (d.text !== l.text || d.marker.line < l.y || d.marker.line > last) continue;
        // Two overlapping windows may have identical text. A partial window
        // needs every row opaque, including the newly revealed edge row.
        if (missing) {
          const r = missing.get(d.marker.line);
          if (r && d.options.x <= r.x && d.options.x + d.options.width >= r.x + r.width) missing.delete(r.y);
          if (missing.size) continue;
        }
        covered = true; break;
      }
      if (covered) continue;
      this.cover(t, l, [[0, l.text.trimEnd().length]], 0, true);
    }
  }
  async scan() {
    const t = this.term;
    if (!t || !presenting()) return;
    if (this.refreshReflow()) return;
    if (this.busy === this.epoch) { this.again = true; return; } // one request at a time; the rows it misses are asked next
    // Rough covers wait for loomd's answer however far they scrolled.
    let from = this.done;
    for (const d of this.decos) if (d.rough && d.marker.line >= 0) from = Math.min(from, d.marker.line);
    const { end, lines } = this.touched(t, from);
    const b = t.buffer.active;
    if (!lines.length) { this.done = end; return; }
    // Rows move up when a full scrollback drops its oldest lines while loomd
    // answers; a marker on the first row says by how much.
    const anchor = t.registerMarker(lines[0].y - (b.baseY + b.cursorY));
    const epoch = this.epoch;
    this.busy = epoch;
    let failed = false, shift = 0;
    try {
      for (let i = 0; i < lines.length; i += MASK_BATCH) {
        const part = lines.slice(i, i + MASK_BATCH);
        let res;
        try { res = await api.redactSpans(part.map((l) => l.text)); } catch { failed = true; }
        if (epoch !== this.epoch || this.term !== t || !presenting()) return;
        if (this.refreshReflow()) return;
        if (!anchor || anchor.isDisposed) { this.soon(true); return; } // its rows are gone: start over
        shift = anchor.line - lines[0].y;
        const last = part[part.length - 1];
        const current = this.readLines(t, part[0].y + shift,
          failed ? b.length : (last.at.length ? last.at[last.at.length - 1].y : last.y) + shift + 1);
        if (failed) {
          // BG238-01: unknown means covered: every line not asked about yet
          // is covered using its current text, not a stale request's cell map.
          for (const l of current) this.cover(t, l, [[0, l.text.trimEnd().length]], 0, true);
          this.done = Math.max(0, Math.min(this.done, lines[i].y + shift));
          break;
        }
        // CR/erase can replace text without a resize or marker movement. An
        // answer only owns the corresponding current logical line's text.
        if (current.length !== part.length || part.some((l, k) =>
          current[k].y !== l.y + shift || current[k].text !== l.text)) {
          this.done = Math.max(0, Math.min(this.done, part[0].y + shift));
          this.rough(true); // keep existing covers and protect the current viewport
          this.again = false;
          this.soon(false);
          return;
        }
        current.forEach((l, k) => this.cover(t, l, res?.spans?.[k] || [], 0));
      }
    } finally {
      anchor?.dispose();
      if (this.busy === epoch) this.busy = -1;
    }
    if (failed) {
      // New output still asks at once; without it, this asks again.
      clearTimeout(this.retry);
      this.retry = setTimeout(() => { this.retry = 0; this.scan(); }, RETRY_MS[Math.min(this.fails++, RETRY_MS.length - 1)]);
    } else {
      clearTimeout(this.retry); this.retry = 0;
      this.fails = 0;
      this.done = Math.max(0, Math.min(end + shift, b.length));
    }
    if (this.again) { this.again = false; this.soon(false); }
  }
  // rough: covered whole until loomd answers about this line.
  cover(t, line, spans, shift, rough = false) {
    // The line was asked about again: its old covers go (its text may have changed).
    const first = line.y + shift, last = (line.at.length ? line.at[line.at.length - 1].y : line.y) + shift;
    for (const d of this.covers(t, first, last)) d.dispose();
    const ranges = coverRanges(line, spans);
    if (!ranges.length) return;
    const b = t.buffer.active;
    for (const r of ranges) {
      if (r.y + shift < 0) continue;
      const marker = t.registerMarker(r.y + shift - (b.baseY + b.cursorY));
      if (!marker) continue;
      const d = t.registerDecoration({ marker, buffer: b.type, x: r.x, width: r.width, layer: 'top' });
      if (!d) { marker.dispose(); continue; }
      const row = b.getLine(marker.line), key = row._line ?? row;
      let entries = this.rowDecos.get(key);
      if (!entries) this.rowDecos.set(key, entries = new Set());
      entries.add(d);
      d.onRender((el) => {
        if (el.dataset.mask) return;
        el.dataset.mask = '1';
        el.classList.add('term-mask');
        el.textContent = '•'.repeat(r.width);
      });
      d.text = line.text;
      d.rough = rough;
      d.onDispose(() => { marker.dispose(); this.decos.delete(d); entries.delete(d); });
      this.decos.add(d);
    }
  }
}

// The presentation switch flips every pane at once.
function onPresentation() {
  for (const m of masks) { if (presenting()) m.restart(); else m.clear(); }
}
if (typeof window !== 'undefined') {
  window.addEventListener('loom:native', (e) => { if (e.detail?.type === 'presentation') onPresentation(); });
}

// FT124-03 ③: a text field (the Agent composer) or text showing what was
// sent: while presenting, a value that holds a credential is shown as dots
// (the whole value; a textarea cannot cover part of its text). The value
// itself is untouched.
const fields = new Set();
export function maskField(el, read = () => el.value ?? el.textContent) {
  let timer = 0, asked = 0, stopped = false;
  const check = () => {
    clearTimeout(timer); timer = 0;
    if (stopped) return;
    if (!presenting()) { el.classList.remove('mask-secret'); return; }
    const text = read() || '';
    if (!text) { el.classList.remove('mask-secret'); return; }
    const my = ++asked;
    api.redactSpans([text]).then((res) => { if (!stopped && my === asked) el.classList.toggle('mask-secret', !!res?.spans?.[0]?.length && presenting()); }, () => {
      // BG238-01: unknown means covered, and asked again later.
      if (stopped || my !== asked) return;
      el.classList.toggle('mask-secret', presenting());
      if (presenting() && !timer) timer = setTimeout(check, RETRY_MS[0]);
    });
  };
  const soon = () => { if (!stopped && presenting() && !timer) timer = setTimeout(check, 250); };
  const f = { check, el };
  fields.add(f);
  el.addEventListener('input', soon);
  const observer = new MutationObserver(soon);
  observer.observe(el, { childList: true, characterData: true, subtree: true });
  check();
  return () => {
    if (stopped) return;
    stopped = true;
    asked++; // Invalidate a redact answer already in flight for this node.
    fields.delete(f);
    clearTimeout(timer); timer = 0;
    observer.disconnect();
    el.removeEventListener('input', soon);
  };
}
if (typeof window !== 'undefined') {
  window.addEventListener('loom:native', (e) => {
    if (e.detail?.type !== 'presentation') return;
    for (const f of fields) { if (!f.el.isConnected) fields.delete(f); else f.check(); }
  });
}
