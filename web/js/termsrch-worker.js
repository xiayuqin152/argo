// Module Workers do not inherit the page's import map. The page supplies the
// content-versioned addon URL explicitly. This file has no static imports.
let engineModule;
let engineURL;
let terminal;
let lineCache;
let engine;
let bufferRegexKey;
let bufferRegex;
let lines = new Map();
let lineBase = 0;
let sourceGeneration;
let modelModule;
let modelURL;

class VirtualCell {
  constructor(chars, width, empty) {
    this._chars = chars;
    this._width = width;
    this._empty = empty;
  }
  getChars() { return this._chars; }
  getWidth() { return this._width; }
  getCode() { return this._empty ? 0 : (this._chars.codePointAt(0) || 0); }
}

function bufferLine(row, span) {
  const cells = row.cells;
  let cursorCol = 0;
  let cursorIdx = 0;
  let cursorDelta = 0;
  return {
    isWrapped: row.isWrapped,
    length: span,
    translateToString: (trim) => trim ? row.text.replace(/ +$/, '') : row.text,
    getCell: (col) => {
      if (col < 0 || col >= span) return;
      let offset = col;
      let chars;
      let width = 1;
      if (cells.length > 0) {
        if (col < cursorCol) {
          cursorIdx = 0;
          cursorDelta = 0;
        }
        while (cursorIdx < cells.length && cells[cursorIdx] < col) {
          const value = cells[cursorIdx + 1], cellWidth = cells[cursorIdx + 2];
          cursorDelta += cellWidth === 0 ? -1 : (value.length || 1) - 1;
          cursorIdx += 3;
        }
        cursorCol = col;
        if (cursorIdx < cells.length && cells[cursorIdx] === col) {
          chars = cells[cursorIdx + 1];
          width = cells[cursorIdx + 2];
        }
        offset = col + cursorDelta;
      }
      chars ??= row.text[offset] || ' ';
      // Map only the cell the engine actually asks about. Wrapped megabyte
      // lines must not materialize a second per-character object graph here.
      return new VirtualCell(chars, width, col === span - 1 && row.empty);
    },
  };
}

// Cache entries are keyed by stable virtual line identity, so a prefix trim
// moves neither N rows nor N cached logical strings. Invalidate the old and
// new logical chains around each changed row/boundary, including the previous
// row whose wide-character filler can depend on the following wrapped row.
function invalidateAt(row) {
  const buffer = terminal.buffer.active;
  for (const at of [row - 1, row]) {
    let start = at;
    if (!buffer.getLine(start)) continue;
    while (start > 0 && buffer.getLine(start)?.isWrapped) start--;
    lineCache._linesCache?.delete(buffer.getLine(start));
  }
}

function updateInput(request) {
  const { snapshot, patch } = request;
  if (snapshot) {
    terminal.cols = snapshot.cols;
    terminal.rows = snapshot.height;
    lineBase = 0;
    lines = new Map(snapshot.rows.map((text, y) => [y, bufferLine({ text, cells: snapshot.cells[y] || [],
      isWrapped: !!snapshot.wrapped[y], empty: !!snapshot.empty[y] }, snapshot.spans[y])]));
    terminal.buffer.active = { baseY: snapshot.baseY, length: lines.size,
      getLine: row => lines.get(lineBase + row) };
    lineCache._destroyLinesCache();
  } else {
    if (request.fromGeneration !== sourceGeneration) throw new Error('终端搜索来源已变化');
    if (patch) {
      const buffer = terminal.buffer.active;
      for (const { kind, index = 0, amount } of patch.ops) {
        invalidateAt(index);
        invalidateAt(index + (kind === 'insert' ? 0 : amount));
        if (kind === 'trim') {
          for (let y = 0; y < amount; y++) {
            lineCache._linesCache?.delete(buffer.getLine(y));
            lines.delete(lineBase + y);
          }
          lineBase += amount;
          buffer.length -= amount;
        } else if (kind === 'delete') {
          for (let y = index; y < index + amount; y++) lineCache._linesCache?.delete(buffer.getLine(y));
          for (let y = index; y < buffer.length; y++) {
            const line = buffer.getLine(y + amount);
            if (line) lines.set(lineBase + y, line); else lines.delete(lineBase + y);
          }
          buffer.length -= amount;
        } else if (kind === 'insert') {
          for (let y = buffer.length - 1; y >= index; y--) {
            const line = buffer.getLine(y);
            if (line) lines.set(lineBase + y + amount, line); else lines.delete(lineBase + y + amount);
            lines.delete(lineBase + y);
          }
          buffer.length += amount;
        }
        invalidateAt(index);
      }
      for (const [y] of patch.rows) invalidateAt(y);
      for (const [y, row] of patch.rows) {
        lineCache._linesCache?.delete(buffer.getLine(y));
        lines.set(lineBase + y, bufferLine(row, row.span));
      }
      for (const [y] of patch.rows) invalidateAt(y);
      if (buffer.length !== patch.length) throw new Error('终端搜索行补丁不完整');
      buffer.baseY = patch.baseY;
    }
  }
  sourceGeneration = request.sourceGeneration;
}

// Workspace reveal consumes one target. Produce only the positive, in-bounds
// ranges the full owner mapper would retain. Fold expansion can put a literal
// result beyond the original UTF-16 text: it must not consume an ordinal.
function* bufferCandidates({ query, regex, caseSensitive, text, lineStarts }) {
  let line = 0, contextLine = -1, lineText;
  function candidate(a, b) {
    if (b <= a || a >= text.length || b > text.length) return;
    while (line + 1 < lineStarts.length && lineStarts[line + 1] <= a) line++;
    if (contextLine !== line) {
      const end = line + 1 < lineStarts.length ? lineStarts[line + 1] - 1 : text.length;
      lineText = text.slice(lineStarts[line], end).trim();
      contextLine = line;
    }
    return { range: [a, b], lineText };
  }
  if (regex) {
    const key = JSON.stringify([query, !!caseSensitive]);
    if (bufferRegexKey !== key) {
      bufferRegex = new RegExp(query, caseSensitive ? 'g' : 'gi');
      bufferRegexKey = key;
    }
    const re = bufferRegex;
    re.lastIndex = 0;
    let match;
    while ((match = re.exec(text))) {
      const hit = candidate(match.index, match.index + match[0].length);
      if (hit) yield hit;
      if (!match[0].length) re.lastIndex++;
    }
  } else {
    const haystack = caseSensitive ? text : text.toLowerCase();
    const needle = caseSensitive ? query : query.toLowerCase();
    for (let at = 0; (at = haystack.indexOf(needle, at)) >= 0; at += Math.max(1, needle.length)) {
      const hit = candidate(at, at + needle.length);
      if (hit) yield hit;
    }
  }
}

async function search(request) {
  if (request.kind === 'buffer') {
    if (!request.query) return { range: null };
    if (modelURL !== request.modelURL) {
      modelModule = await import(request.modelURL);
      modelURL = request.modelURL;
    }
    const target = modelModule.pickBufferMatchFrom(bufferCandidates(request), request.hint);
    return { range: target?.range || null };
  }
  if (engineURL !== request.addonURL) {
    engineModule = await import(request.addonURL);
    engineURL = request.addonURL;
    lineCache?.dispose();
    const noopEvent = () => ({ dispose() {} });
    terminal = { buffer: {}, onLineFeed: noopEvent, onCursorMove: noopEvent, onResize: noopEvent,
      getSelectionPosition: () => terminal.selection, clearSelection: () => { terminal.selection = null; } };
    // The worker owns source invalidation; it has no cursor/resize callbacks
    // and needs no idle cache timer. Reuse the pinned line translation logic.
    lineCache = new class extends engineModule.SearchLineCache {
      initLinesCache() { this._linesCache ||= new Map(); }
      getLineFromCache(row) { return this._linesCache?.get(terminal.buffer.active.getLine(row)); }
      setLineInCache(row, value) { this._linesCache?.set(terminal.buffer.active.getLine(row), value); }
    }(terminal);
    engine = new engineModule.SearchEngine(terminal, lineCache);
  }
  const { query, options, selection, previousQuery, direction, highlightLimit, highlight } = request;
  terminal.selection = selection;
  updateInput(request);
  const matches = [];
  if (highlight && query) {
    let previous;
    let hit = engine.find(query, 0, 0, options);
    while (hit && (previous?.row !== hit.row || previous?.col !== hit.col) && matches.length < highlightLimit) {
      previous = hit;
      matches.push(hit);
      const nextRow = hit.col + hit.term.length >= terminal.buffer.active.getLine(hit.row).length;
      hit = engine.find(query, nextRow ? hit.row + 1 : hit.row, nextRow ? 0 : hit.col + 1, options);
    }
  }
  const selected = direction < 0
    ? engine.findPreviousWithSelection(query, options, previousQuery)
    : engine.findNextWithSelection(query, options, previousQuery);
  if (selected?.pendingLayout) throw new Error('匹配位于待重排的终端行，调整宽度或等待后续输出后可定位');
  return { matches, selected };
}

// Tests use a Node worker_threads adapter which implements this Web Worker
// message surface; the shipped module always runs in a dedicated Worker.
self.onmessage = async ({ data }) => {
  try { self.postMessage({ id: data.id, result: await search(data) }); }
  catch (error) { self.postMessage({ id: data.id, error: error?.message || '终端搜索失败' }); }
};
