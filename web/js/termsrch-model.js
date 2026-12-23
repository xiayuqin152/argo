// Pure model for terminal search (docs/api.md 「终端」). No DOM, no API: the
// search bar state machine, result grouping, matching and buffer lookup are
// unit-tested in web/dev/test/termsrch.test.mjs.
import { localSearchHint } from './dependency-error.js';
import { lineSpan } from '../vendor/xterm/deferred-reflow.mjs';

export const MAX_RESULTS = 100;
// FT60-05: xterm's search addon counts (and decorates) at most this many
// matches; a selected match past them has resultIndex -1. Passed to the addon
// explicitly so the 「+」 below follows it.
export const HIGHLIGHT_LIMIT = 1000;

// Split a context line into [{text, hit}] segments for highlighting.
export function splitHighlights(text, ranges) {
  const runes = Array.from(String(text));
  const spans = (Array.isArray(ranges) ? ranges : [])
    .map(([a, b]) => [Math.max(0, Math.min(runes.length, a | 0)), Math.max(0, Math.min(runes.length, b | 0))])
    .filter(([a, b]) => b > a)
    .sort((x, y) => x[0] - y[0]);
  const out = [];
  let at = 0;
  for (const [a, b] of spans) {
    const start = Math.max(at, a);
    if (start > at) out.push({ text: runes.slice(at, start).join(''), hit: false });
    if (b > start) out.push({ text: runes.slice(start, b).join(''), hit: true });
    at = Math.max(at, b);
  }
  if (at < runes.length) out.push({ text: runes.slice(at).join(''), hit: false });
  return out;
}

// Group the daemon's answer by terminal. A match is preview-only when it was
// produced on the alternate screen; an exited terminal keeps its replay.
export function groupResults(payload) {
  const terminals = Array.isArray(payload?.terminals) ? payload.terminals : [];
  return terminals
    .filter((t) => Array.isArray(t?.matches) && t.matches.length)
    .map((t) => {
      const matches = t.matches.map((m) => ({
        ...m,
        lineLabel: `第 ${(Number.isFinite(m.line) ? m.line : 0) + 1} 行`,
        previewOnly: !!m.alt,
      }));
      // FT168-01: total is every hit in the replay (0/absent from an older
      // ptyd, which only says truncated).
      const total = Number.isInteger(t.total) && t.total > matches.length ? t.total : null;
      return {
        id: t.id,
        ws: t.ws || '',
        title: t.title || t.cwd || t.id,
        cwd: t.cwd || '',
        alive: t.alive !== false,
        exitCode: t.exitCode ?? null,
        truncated: !!t.truncated,
        previewOnly: matches.every((m) => m.previewOnly),
        matches,
        matchCount: matches.length,
        total,
        more: total !== null,
        countLabel: total !== null ? `共 ${total} 处 · 显示 ${matches.length}` : `${matches.length}${t.truncated ? '+' : ''}`,
      };
    });
}

// The result box header: how many terminals matched when the daemon says
// (FT168-01), else how many matches are listed.
export function countSummary(payload, groups) {
  const n = payload?.terminalsMatched;
  if (Number.isInteger(n) && n > 0) return `${n} 个终端命中`;
  const listed = groups.reduce((k, g) => k + g.matchCount, 0);
  return listed ? `${listed} 条` : '无匹配';
}

// FT171-01: the listed results as plain text for the clipboard or an Agent.
// Only the context lines the search returned; a group that lists fewer than
// it has says how many are left out.
export function resultsText({ query, regex = false, caseSensitive = false, groups, scope = 'ws', workspaces = [] }) {
  const names = new Map((Array.isArray(workspaces) ? workspaces : []).map((w) => [w.id, w.name || w.id]));
  const opts = [regex && '正则', caseSensitive && '区分大小写'].filter(Boolean).join(' · ');
  const listed = groups.reduce((k, g) => k + g.matchCount, 0);
  const out = [`终端搜索「${query}」${opts ? `（${opts}）` : ''}：${groups.length} 个终端命中，列出 ${listed} 处`];
  for (const g of groups) {
    const source = [g.title, g.cwd && g.cwd !== g.title ? g.cwd : '', scope === 'all' && g.ws ? `工作区 ${names.get(g.ws) || g.ws}` : ''].filter(Boolean).join(' · ');
    out.push('', source + (g.alive ? '' : '（已退出）'));
    for (const m of g.matches) out.push(`${m.lineLabel}：${m.text}`);
    if (g.total !== null) out.push(`……另有 ${g.total - g.matchCount} 处未列出`);
  }
  return out.join('\n');
}

// FT10-01: terminal groups of an all-workspace answer under their workspace,
// in the daemon's order (the current workspace first). A workspace the page
// does not know keeps its id as the name.
export function groupByWorkspace(groups, workspaces) {
  const names = new Map((Array.isArray(workspaces) ? workspaces : []).map((w) => [w.id, w.name || w.id]));
  const out = [];
  const byId = new Map();
  for (const g of groups) {
    let ws = byId.get(g.ws);
    if (!ws) {
      ws = { id: g.ws, name: names.get(g.ws) || g.ws, groups: [] };
      byId.set(g.ws, ws);
      out.push(ws);
    }
    ws.groups.push(g);
  }
  return out;
}

// The search bar's state machine. UI code only asks it what to show; the
// transitions (query changes reset the result set, toggling an option starts a
// new search) are unit-tested without a DOM.
export class SearchBarState {
  constructor() {
    this.open = false;
    this.query = '';
    this.caseSensitive = false;
    this.regex = false;
    this.count = 0;
    this.index = -1;
    this.error = '';
  }
  show() { this.open = true; this.error = ''; return this; }
  close() { this.open = false; this.count = 0; this.index = -1; this.error = ''; return this; }
  setQuery(q) {
    const query = String(q ?? '');
    if (query === this.query) return false;
    this.query = query; this.count = 0; this.index = -1; this.error = '';
    return true;
  }
  setOption(name, value) {
    if (name !== 'caseSensitive' && name !== 'regex') return false;
    const next = !!value;
    if (this[name] === next) return false;
    this[name] = next; this.count = 0; this.index = -1; this.error = '';
    return true;
  }
  setResults(index, count) {
    const n = Number.isFinite(count) ? Math.max(0, count | 0) : 0;
    this.count = n;
    // -1 with matches: the selected one lies past the addon's limit (unknown place).
    this.index = n && Number.isFinite(index) && index >= 0 ? Math.min(index, n - 1) : -1;
  }
  setError(message) { this.error = String(message || ''); this.count = 0; this.index = -1; }
  get hasMatch() { return this.count > 0 && this.index >= 0; }
  status() {
    if (this.error) return this.error;
    if (!this.query) return '';
    if (!this.count) return '无匹配';
    return `${this.index < 0 ? '?' : this.index + 1}/${this.count}${this.count >= HIGHLIGHT_LIMIT ? '+' : ''}`;
  }
}

// A JavaScript matcher over one line of xterm text. Returns [[start,end],…]
// in UTF-16 indices (xterm's buffer strings), or null for an invalid regex.
export function makeMatcher(query, { regex = false, caseSensitive = false } = {}) {
  const q = String(query ?? '');
  if (!q) return () => [];
  if (regex) {
    let re;
    try { re = new RegExp(q, caseSensitive ? 'g' : 'gi'); } catch { return null; }
    return (text) => {
      const out = [];
      re.lastIndex = 0;
      let m;
      while ((m = re.exec(text))) {
        out.push([m.index, m.index + m[0].length]);
        if (!m[0].length) re.lastIndex++;
      }
      return out;
    };
  }
  const needle = caseSensitive ? q : q.toLowerCase();
  return (text) => {
    const hay = caseSensitive ? String(text) : String(text).toLowerCase();
    const out = [];
    if (!needle) return out;
    let at = 0;
    for (;;) {
      const i = hay.indexOf(needle, at);
      if (i < 0) break;
      out.push([i, i + needle.length]);
      at = i + Math.max(1, needle.length);
    }
    return out;
  };
}

// Read one text, with soft wraps joined and hard breaks separated by '\n',
// plus one offset/reference per physical row. Cell objects are needed only
// for hit endpoints, never for every UTF-16 unit in the buffer. References
// stay live: an async caller must discard this snapshot after output/resize.
export function snapshotBuffer(term) {
  const buf = term?.buffer?.active;
  const snapshot = { text: '', cols: term?.cols || 0, lines: [] };
  if (!buf) return snapshot;
  const len = buf.length;
  const isNormal = buf.type === 'normal';
  const cell = buf.getNullCell?.();
  const hiddenRows = new Uint32Array(len + 1);
  snapshot.hiddenRows = hiddenRows;
  const parts = [];
  let offset = 0;
  let y = 0;
  let first = len > 0 ? buf.getLine(0) : null;
  while (y < len) {
    // clear/retention can discard a wrapped line's prefix. The first
    // available row still starts the remaining logical text.
    if (!first || (y > 0 && first.isWrapped)) {
      y++;
      first = y < len ? buf.getLine(y) : null;
      continue;
    }
    if (snapshot.lines.length) offset++;
    const next = y + 1 < len ? buf.getLine(y + 1) : null;
    if (!next || !next.isWrapped) {
      const span = isNormal ? lineSpan(buf, first) : snapshot.cols;
      hiddenRows[y + 1] = hiddenRows[y] + Number(span > snapshot.cols);
      const text = first.translateToString(true, 0, span).trimEnd();
      const end = offset + text.length;
      snapshot.lines.push({ start: offset, end, rows: [{ start: offset, row: y, line: first, span }] });
      parts.push(text);
      offset = end;
      y++;
      first = next;
      continue;
    }
    const logical = { start: offset, end: offset, rows: [] };
    const chunks = [];
    let rowOffset = offset;
    let row = y;
    let line = first;
    let lookahead = next;
    for (;;) {
      const previous = logical.rows[logical.rows.length - 1];
      if (previous) {
        // Like xterm's search addon, omit a null cell left by a wide glyph
        // wrapping to the next row. A typed space has code 32 and stays.
        const tail = previous.line.getCell(previous.span - 1, cell);
        if (tail?.getCode() === 0 && tail.getWidth() === 1 && line.getCell(0, cell)?.getWidth() === 2) {
          chunks[chunks.length - 1] = chunks[chunks.length - 1].slice(0, -1);
          rowOffset--;
        }
      }
      const span = isNormal ? lineSpan(buf, line) : snapshot.cols;
      hiddenRows[row + 1] = hiddenRows[row] + Number(span > snapshot.cols);
      const isLast = !lookahead || !lookahead.isWrapped;
      const text = line.translateToString(isLast, 0, span);
      logical.rows.push({ start: rowOffset, row, line, span });
      chunks.push(text);
      rowOffset += text.length;
      row++;
      line = lookahead;
      if (isLast) break;
      lookahead = row + 1 < len ? buf.getLine(row + 1) : null;
    }
    const text = chunks.join('').trimEnd();
    logical.end = offset + text.length;
    snapshot.lines.push(logical);
    parts.push(text);
    offset = logical.end;
    y = row;
    first = line;
  }
  snapshot.text = parts.join('\n');
  return snapshot;
}

// Last row/line whose start is at or before this UTF-16 offset.
function precedingOffset(items, offset) {
  let lo = 0, hi = items.length;
  while (lo < hi) {
    const mid = (lo + hi) >>> 1;
    if (items[mid].start <= offset) lo = mid + 1;
    else hi = mid;
  }
  return items[lo - 1];
}

// Map matcher/worker UTF-16 ranges in their input order. A cursor local to
// this call scans each hit row forwards; dense hits do not rescan its prefix
// per match. Earlier or out-of-order endpoints simply restart that row.
export function mapBufferMatches(snapshot, ranges) {
  const out = [];
  let cursor;
  function cellAt(logical, offset) {
    const row = precedingOffset(logical.rows, offset);
    if (cursor?.row !== row || offset < cursor.offset) cursor = { row, x: 0, offset: row.start };
    for (; cursor.x < row.span; cursor.x++) {
      const cell = row.line.getCell(cursor.x, cursor.cell);
      cursor.cell = cell;
      if (!cell || cell.getWidth() === 0) continue;
      const width = cell.getWidth();
      const length = cell.getChars().length || 1;
      if (offset < cursor.offset + length) return { row: row.row, x: cursor.x, width };
      cursor.offset += length;
    }
    return null;
  }
  function positionAt(offset) {
    if (offset < 0 || offset >= snapshot.text.length) return null;
    const logical = precedingOffset(snapshot.lines, offset);
    if (offset === logical.end) {
      const last = logical.end > logical.start ? cellAt(logical, logical.end - 1) : null;
      return { row: last ? last.row : logical.rows[0].row,
        x: last ? last.x + last.width : 0, width: 1, newline: true, logical };
    }
    const cell = cellAt(logical, offset);
    return cell && { ...cell, logical };
  }
  for (const [a, b] of ranges || []) {
    if (b <= a) continue;
    // A match that starts on a line break selects from the next line; its
    // context stays the line the break ends, as the daemon reports it.
    const first = positionAt(a);
    const start = first?.newline ? positionAt(a + 1) || first : first;
    const stop = positionAt(b - 1);
    if (!start || !stop) continue;
    const size = Math.max(1, (stop.row - start.row) * snapshot.cols + stop.x + stop.width - start.x);
    const lineText = first.logical.lineText ??= snapshot.text.slice(first.logical.start, first.logical.end).trim();
    const pendingLayout = (!start.newline && start.x >= snapshot.cols) || (!stop.newline && stop.x + stop.width > snapshot.cols) ||
      snapshot.hiddenRows[stop.row] !== snapshot.hiddenRows[start.row];
    out.push({ row: start.row, x: start.x, size, text: lineText, lineText,
      ...(pendingLayout ? { pendingLayout: true } : {}) });
  }
  return out;
}

// All occurrences in daemon order, including matches across hard breaks.
// No cross-call cache: reveal may reflow/trim the buffer between two lookups.
export function findBufferMatches(term, matchText) {
  if (!term?.buffer?.active || typeof matchText !== 'function') return [];
  const snapshot = snapshotBuffer(term);
  return mapBufferMatches(snapshot, matchText(snapshot.text));
}

// Pick the occurrence the daemon reported. The buffer may have lost older
// lines, so a line with the reported context wins over the ordinal; among
// several such lines, the one closest to the ordinal. Candidates are opaque:
// a producer can yield ranges without mapping every match to buffer cells.
export function pickBufferMatchFrom(iterable, match) {
  const n = Number.isInteger(match?.occurrence) ? match.occurrence : -1;
  const want = String(match?.text || '').trim();
  let first = null, ordinal = null, best = null, bestDistance = Infinity, i = 0;
  for (const candidate of iterable) {
    if (i === 0) first = candidate;
    if (i === n) ordinal = candidate;
    if (want && candidate.lineText === want) {
      const distance = Math.abs(i - n);
      if (best === null || distance < bestDistance) {
        best = candidate;
        bestDistance = distance;
      }
      // With no usable ordinal the first context wins; an exact ordinal
      // cannot be improved. Returning also closes a generator producer.
      if (n < 0 || i === n) return best;
    } else if (!want && (n < 0 || i === n)) {
      return candidate;
    }
    i++;
  }
  return best ?? ordinal ?? first;
}

export function pickBufferMatch(list, match) {
  if (!Array.isArray(list) || !list.length) return null;
  return pickBufferMatchFrom(list, match);
}

export function scrollToRow(term, row) {
  const buf = term?.buffer?.active;
  if (!buf) return false;
  if (row < buf.viewportY || row >= buf.viewportY + term.rows) {
    term.scrollLines(row - buf.viewportY - Math.floor(term.rows / 2));
  }
  return true;
}

// FT10-02 「Agent 对话（更早）」: the live Agents' native sessions that match
// (GET /api/sessions/search?running=1), one group per Agent, named as the
// page names the Agent (name(run), '' when unknown) or by the session title.
export function convoGroups(result, name = () => '') {
  return (Array.isArray(result?.sessions) ? result.sessions : [])
    .filter((s) => s.run && Array.isArray(s.matches) && s.matches.length)
    .map((s) => ({ run: s.run, terminal: s.terminal || '', ws: s.runWs || '', title: name(s.run) || s.title || s.id, session: s, matches: s.matches }));
}

// convoNotice is the group's line when the conversation search did not run:
// the terminal results stay; only this group says what is missing. error
// marks a failure (red); a missing ripgrep or a busy search is a hint.
export function convoNotice(err) {
  if (!err) return null;
  if (err.body?.dependency === 'rg') return { text: err.body.installation?.managed === false ? localSearchHint : 'Agent 对话需要 ripgrep（rg）才能搜索，可在「历史会话」里安装', error: false };
  if (err.status === 429) return { text: '正在进行的会话搜索过多，Agent 对话这次没有搜索', error: false };
  return { text: 'Agent 对话搜索失败：' + (err.message || '未知错误'), error: true };
}
