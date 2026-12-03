// Local patch for xterm 6.0.0. See ../VERSIONS.md.
// Keep the active row group's physical coordinates during a resize redraw.
// Printing normally repacks it, except an expanded prefix whose wrapped suffix
// still occupies the next physical row. LF completes that editing stage.
// Pending rows retain their logical span separately from BufferLine.length:
// every current-grid column must remain addressable by native cell controls.
// No output bytes are replayed.
const deferred = new WeakMap();
const revisions = new WeakMap();
const linesOf = buffer => Array.from({ length: buffer.lines.length }, (_, i) => buffer.lines.get(i));

// Cell-range consumers must discard snapshots when deferred rows reflow
// during parsing, which does not emit a public resize event.
export const reflowRevision = buffer => revisions.get(buffer._buffer ?? buffer) ?? 0;

export function clearDeferred(buffer) {
  deferred.delete(buffer);
}

export function lineSpan(buffer, line) {
  // Accept xterm's public buffer/line wrappers for the copy/export caller.
  const inner = line._line ?? line;
  const span = deferred.get(buffer._buffer ?? buffer)?.get(inner);
  // ICH can move existing text beyond its original span; plain capacity
  // growth only adds null cells and must not lengthen a wrapped prefix.
  return span === undefined ? line.length : Math.max(span, inner.getTrimmedLength());
}

export function prepareResize(buffer, cols) {
  if (!buffer._isReflowEnabled || buffer._optionsService.rawOptions.reflowCursorLine) return;
  let pending = deferred.get(buffer);
  if ((cols === buffer._cols && !pending?.size) || !buffer.lines.length) return;
  const at = buffer.ybase + buffer.y, line = buffer.lines.get(at);
  // A short, unwrapped active row already fits. In particular, don't make
  // the next ordinary write scan scrollback after resizing a blank prompt.
  if (!pending?.size && !line.isWrapped && !(at + 1 < buffer.lines.length && buffer.lines.get(at + 1).isWrapped) &&
      line.getTrimmedLength() <= cols && buffer.x < cols && (buffer.savedY !== at || buffer.savedX < cols)) return;
  flushDeferred(buffer, false);
  const lines = linesOf(buffer), cursor = buffer.ybase + buffer.y;
  let start = cursor, end = cursor + 1;
  while (start > 0 && lines[start].isWrapped) start--;
  while (end < lines.length && lines[end].isWrapped) end++;
  if (!pending) deferred.set(buffer, pending = new Map());
  for (let i = start; i < end; i++) if (!pending.has(lines[i])) pending.set(lines[i], lines[i].length);
  return { cursor: lines[cursor], x: buffer.x, saved: lines[buffer.savedY], savedX: buffer.savedX };
}

export function resizeLine(buffer, line, cols, cell) {
  return line.resize(deferred.get(buffer)?.has(line) ? Math.max(cols, line.length) : cols, cell);
}

export function finishResize(buffer, state) {
  if (!state) return;
  const pending = deferred.get(buffer), lines = linesOf(buffer), retained = new Set(lines);
  const cursor = lines.indexOf(state.cursor), saved = lines.indexOf(state.saved);
  if (cursor >= 0) {
    buffer.y = Math.max(0, Math.min(buffer._rows - 1, cursor - buffer.ybase));
    buffer.x = cursor < buffer.ybase ? Math.min(state.x, Math.max(0, buffer._cols - 1)) : state.x;
  }
  if (saved >= 0 && pending.has(state.saved)) { buffer.savedY = saved; buffer.savedX = state.savedX; }
  for (const line of pending.keys()) if (!retained.has(line)) pending.delete(line);
  if (cursor < buffer.ybase && pending?.size) flushDeferred(buffer, false);
}

export function eraseEnd(buffer, line, end, toEnd) {
  return toEnd && deferred.get(buffer)?.has(line) && end === buffer._cols ? line.length : end;
}

export function erasedLine(buffer, line, start, end, selective, cell) {
  if (!selective && start === 0 && end >= line.length && deferred.get(buffer)?.delete(line)) line.resize(buffer._cols, cell);
}

export function restoreDeferredCursor(buffer) {
  if (buffer._isReflowEnabled && !buffer._optionsService.rawOptions.reflowCursorLine &&
      (deferred.get(buffer)?.has(buffer.lines.get(buffer.savedY)) || buffer.savedX === buffer._cols)) buffer.x = buffer.savedX;
}

export function flushBeforePrint(buffer) {
  const pending = deferred.get(buffer);
  if (!pending?.size) return false;
  const at = buffer.ybase + buffer.y, line = buffer.lines.get(at);
  // Expanded prefixes are fully visible, but their new blank columns remain
  // editable independently of the wrapped suffix. Keep that physical layout
  // across print batches, including writes starting inside the old span.
  // Do not scan history here: other writes retain the usual flush path.
  if (pending.get(line) < buffer._cols && line.length === buffer._cols && buffer.x <= buffer._cols && at + 1 < buffer.lines.length &&
      buffer.lines.get(at + 1)?.isWrapped) return false;
  return flushDeferred(buffer);
}

export function noteDeferredWrap(buffer, line, cols) {
  const pending = deferred.get(buffer), span = pending?.get(line);
  // Only the native wrap branch knows the actual footprint after charset,
  // Unicode joining and wide-cell decisions. Preserve the traversed gap;
  // reflow/export still exclude the native wide-character wrap pad.
  if (span !== undefined && span < cols) pending.set(line, cols);
}

export function flushDeferred(buffer, includeCursor = true) {
  const pending = deferred.get(buffer);
  if (!pending?.size) return false;
  const all = linesOf(buffer), retained = new Set(all);
  for (const line of pending.keys()) if (!retained.has(line)) pending.delete(line);
  if (!pending.size) return false;
  const result = [], positions = [], mapped = [];
  const cursor = buffer.ybase + buffer.y, oldBase = buffer.ybase, oldDisplay = buffer.ydisp;
  // Public clear() can leave savedY beyond the remaining lines. DECRC already
  // clamps that row to the viewport; map the same effective saved position.
  const saved = Math.min(buffer.savedY, all.length - 1);
  const points = [{ y: cursor, x: buffer.x }, { y: saved, x: buffer.savedX }, { y: oldDisplay, x: 0 }];
  const cols = buffer._cols;
  let changed = false, vpGrowth = 0;
  for (let start = 0; start < all.length;) {
    let end = start + 1;
    let touched = pending.has(all[start]);
    while (end < all.length && all[end].isWrapped) { touched ||= pending.has(all[end]); end++; }
    const first = result.length;
    const eligible = touched && (includeCursor || cursor < start || cursor >= end);
    if (!eligible) {
      for (let y = start; y < end; y++) { positions[y] = result.length; result.push(all[y]); }
      for (let i = 0; i < points.length; i++) {
        const point = points[i];
        if (point.y >= start && point.y < end) mapped[i] = { y: first + point.y - start, x: point.x };
      }
      start = end;
      continue;
    }
    const source = all.slice(start, end), wrapPads = [];
    const lengths = source.map((line, i) => {
      let length = i === source.length - 1 ? line.getTrimmedLength() : lineSpan(buffer, line);
      // The existing xterm wide-character wrap pad is not part of the text.
      if (i !== source.length - 1 && !line.hasContent(length - 1) && line.getWidth(length - 1) === 1 && source[i + 1].getWidth(0) === 2) wrapPads[i] = --length;
      for (const point of points.slice(0, 2)) if (point.y === start + i) length = Math.max(length, point.x);
      return length;
    });
    const offsets = []; let offset = 0;
    lengths.forEach(length => { offsets.push(offset); offset += length; });
    const dest = [new source[0].constructor(cols, buffer.getNullCell(), source[0].isWrapped)], spans = [];
    let x = 0;
    for (let i = 0; i < source.length; i++) {
      for (let sx = 0; sx < lengths[i];) {
        let count = Math.min(lengths[i] - sx, cols - x);
        if (count && source[i].getWidth(sx + count - 1) === 2) count--;
        if (!count) {
          // A source pad contributes no logical offset. If its following wide
          // cell still needs a right-edge gap, preserve the actual empty cell,
          // including SGR/extended attributes, rather than a default null cell.
          if (x === cols - 1 && sx === 0 && i > 0 && wrapPads[i - 1] === lengths[i - 1]) {
            dest.at(-1).copyCellsFrom(source[i - 1], wrapPads[i - 1], x, 1, false);
          }
          spans.push(x);
          // Only the last maxLength rows of this group can survive the final
          // trim. Reuse its discarded prefix's cells instead of allocating
          // every row of a long log record at the narrower width. Keep empty
          // slots so cursor/marker mapping still uses the untrimmed indices.
          const reuse = dest.length - buffer.lines.maxLength;
          if (reuse >= 0) {
            const line = dest[reuse];
            dest[reuse] = undefined;
            line.fill(buffer.getNullCell());
            line.isWrapped = true;
            dest.push(line);
          } else dest.push(new source[0].constructor(cols, buffer.getNullCell(), true));
          x = 0;
          continue;
        }
        dest.at(-1).copyCellsFrom(source[i], sx, x, count, false);
        x += count; sx += count;
      }
    }
    spans.push(x);
    const starts = []; let consumed = 0;
    for (const span of spans) { starts.push(consumed); consumed += span; }
    function locate(offset, leading) {
      // A long active logical line can span the whole configured history.
      // Binary search avoids scanning its destinations once per source row.
      let low = 0, high = starts.length;
      while (low < high) {
        const mid = (low + high) >>> 1;
        if (starts[mid] < offset || (leading && starts[mid] === offset)) low = mid + 1;
        else high = mid;
      }
      const y = Math.max(0, low - 1);
      return { y: first + y, x: offset - starts[y] };
    }
    for (let i = 0; i < source.length; i++) positions[start + i] = locate(offsets[i], true).y;
    points.forEach((point, i) => {
      if (point.y >= start && point.y < end) mapped[i] = locate(offsets[point.y - start] + point.x, point.x === 0);
    });
    // Invalidate physical anchors before replacing rows or publishing trim.
    // SelectionService defers its public notification to the microtask checkpoint,
    // so reentrant selections see the completed layout, including cursor/trim maps.
    // Same-count repacking only affects this group; inserted/removed rows also
    // invalidate the old coordinates of every following group.
    if (spans.length !== lengths.length || spans.some((span, i) => span !== lengths[i])) {
      buffer.lines.onReflowEmitter.fire({ start, end: spans.length === lengths.length ? end : Infinity });
    }
    source.forEach(line => pending.delete(line));
    if (start >= oldBase) vpGrowth += dest.length - source.length;
    // A narrow grid can produce more rows than JavaScript's argument limit
    // before the configured history cap trims their prefix.
    for (const line of dest) result.push(line);
    changed = true;
    start = end;
  }
  if (!changed) return false;
  // Consume the blank tail below the cursor before adding scrollback, as the
  // upstream reflow does while the viewport is not yet full, and for
  // viewport-originated deferred growth when scrollback already exists.
  if (oldBase === 0) {
    while (result.length > all.length && result.length > mapped[0].y + 1 && !result.at(-1).isWrapped && !result.at(-1).getTrimmedLength()) result.pop();
  } else if (vpGrowth > 0) {
    let pop = vpGrowth;
    while (pop > 0 && result.length > all.length && result.length > mapped[0].y + 1) {
      const last = result.at(-1);
      if (!last || last.isWrapped || (last.getNoBgTrimmedLength ? last.getNoBgTrimmedLength() : last.getTrimmedLength()) > 0) break;
      result.pop();
      pop--;
    }
  }
  while (result.length < buffer._rows) result.push(buffer.getBlankLine(buffer.getNullCell()));
  const trim = Math.max(0, result.length - buffer.lines.maxLength);
  for (const marker of buffer.markers) marker.line = positions[marker.line];
  buffer.lines.length = Math.min(result.length, buffer.lines.maxLength);
  for (let i = trim; i < result.length; i++) buffer.lines.set(i - trim, result[i]);
  if (trim) buffer.lines.onTrimEmitter.fire(trim);
  buffer.ybase = Math.max(0, buffer.lines.length - buffer._rows);
  buffer.y = Math.max(0, Math.min(buffer._rows - 1, mapped[0].y - trim - buffer.ybase));
  buffer.x = mapped[0].x;
  buffer.savedY = Math.max(0, Math.min(buffer.lines.length - 1, mapped[1].y - trim)); buffer.savedX = mapped[1].x;
  buffer.ydisp = oldDisplay === oldBase ? buffer.ybase : Math.min(buffer.ybase, Math.max(0, mapped[2].y - trim));
  revisions.set(buffer, reflowRevision(buffer) + 1);
  if (buffer._bufferService.buffer === buffer) buffer._bufferService._onScroll.fire(buffer.ydisp);
  return true;
}
