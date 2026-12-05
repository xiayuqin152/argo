// FT124-03 (pure, tested in web/dev/test/termmask.test.mjs): while 「演示中」
// the terminal covers credentials on screen. Which characters loomd decides
// (POST /api/redact/spans, internal/redact's own rules); this module turns
// buffer rows into the lines it asks about and its answer into cells.

// FT124-02's state as the Mac shell sets it (window.loomNative.presentation).
export const presenting = (w = globalThis.window) => w?.loomNative?.presentation === true;

// Lines per request (loomd takes at most 2000).
export const MASK_BATCH = 500;

// getRow(y) → {cells: [{chars, width}], wrapped} | null for rows [start, end).
// A start inside a wrapped line goes back to its first row. Each line is
// {y, text, at}: at[i] = {y, x, w} for every UTF-16 index i of text.
export function logicalLines(getRow, start, end, complete = true) {
  let y0 = start;
  if (complete) while (y0 > 0 && getRow(y0)?.wrapped) y0--;
  const out = [];
  let cur = null;
  for (let y = y0; y < end; y++) {
    const r = getRow(y);
    if (!r) continue;
    if (!r.wrapped || !cur) {
      cur = { y, text: '', at: [] }; out.push(cur);
      if (!complete && r.wrapped) cur.partial = true;
    }
    if (r.partial) cur.partial = true;
    r.cells.forEach((c, x) => {
      if (!c.width) return;
      const s = c.chars || ' ';
      for (let i = 0; i < s.length; i++) cur.at.push({ y, x, w: c.width });
      cur.text += s;
    });
  }
  // Synchronous presentation protection reads only this window. Missing
  // wrapped context stays opaque until the complete asynchronous scan answers.
  if (!complete) {
    if (cur && getRow(end)?.wrapped) cur.partial = true;
    return out;
  }
  // A wrapped line that goes on past `end` is completed so its spans are whole.
  for (let y = end; cur; y++) {
    const r = getRow(y);
    if (!r?.wrapped) break;
    r.cells.forEach((c, x) => {
      if (!c.width) return;
      const s = c.chars || ' ';
      for (let i = 0; i < s.length; i++) cur.at.push({ y, x, w: c.width });
      cur.text += s;
    });
  }
  return out;
}

// spans: [[start, end)] UTF-16 indices of line.text → [{y, x, width}] cell
// ranges, one per row a span touches.
export function coverRanges(line, spans) {
  const out = [];
  for (const [a, b] of spans || []) {
    let run = null;
    for (let i = Math.max(0, a); i < Math.min(b, line.at.length); i++) {
      const c = line.at[i];
      if (run && run.y === c.y && c.x < run.x + run.width) continue; // the other half of a surrogate pair
      if (run && run.y === c.y && run.x + run.width === c.x) { run.width += c.w; continue; }
      run = { y: c.y, x: c.x, width: c.w };
      out.push(run);
    }
  }
  return out;
}
