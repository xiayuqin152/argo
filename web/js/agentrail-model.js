// Pure helpers for the Agent user-message rail (agentrail.js).
//
// The rail shows only genuine user prompts from the native transcript. A mark
// is located in the terminal's own normal buffer (scrollback included) by
// matching a short normalized prefix of the prompt's first line after a
// known TUI prompt glyph (`>`, `›`, `❯`), so a click can scroll the original
// xterm to the rendered line without mistaking assistant output for the
// prompt. Repeated prompts keep their separate native ids and are bound from
// the bottom. These helpers stay free of DOM and network so node --test covers
// them directly.
import { whenText } from './time-text.js';

// The compact rail never grows with the pane: at most this many short ticks
// are visible, centred vertically. Older messages are reached by paging.
export const MAX_TICKS = 12;
const PREVIEW_MAX = 160;

// A search never scans more than this many buffer rows. xterm's configured
// scrollback is smaller, so this only bounds a pathological/configured buffer.
export const MATCH_MAX_LINES = 10000;
// The prompt prefix that identifies a rendered prompt line. ~40 characters is
// long enough to stay specific and short enough to survive a TUI truncation.
export const MATCH_PREFIX = 40;

const CONTROL_OR_ZERO = /[\u0000-\u001f\u007f-\u009f\u200b-\u200f\u202a-\u202e\u2060\ufeff]/g;

// The glyphs a supported Agent TUI draws at the start of the line that echoes
// a user message: Claude Code and Command Code use `❯` (and `>` on legacy
// consoles), Codex uses `›`. Verified against Orca's composer/prompt matchers
// (`COMPOSER_PROMPT_LINE = /^\s*([❯›])\s?(.*)$/`, `command-code-output-status`
// uses `[❯>]`). A line without one of these is never a user message: assistant
// output, tool output, diffs and indented Markdown quotes are not candidates.
// Only the line start counts: at most one leading space is tolerated.
const PROMPT_PREFIXES = ['>', '›', '❯'];
const PROMPT_LINE = new RegExp(`^ ?([${PROMPT_PREFIXES.join('')}])`, 'u');

// The text after a prompt glyph when the logical line starts with one (at most
// one leading space). A line with deeper indentation is not a user message.
function promptRest(line) {
  const raw = String(line?.text ?? '');
  const match = PROMPT_LINE.exec(raw);
  if (!match) return null;
  return raw.slice(match[0].length);
}

// Whitespace- and width-insensitive text for matching. NFKC folds CJK
// full-width forms and compatibility characters; stripping every whitespace
// run makes a soft wrap (which drops or moves the space at the break) compare
// equal to the prompt as the user typed it.
export function matchText(text) {
  return String(text ?? '')
    .normalize('NFKC')
    .replace(CONTROL_OR_ZERO, '')
    .replace(/\s+/gu, '');
}

function codePointCount(s, limit = Infinity) {
  let n = 0;
  for (let i = 0; i < s.length && n < limit; i++) {
    const c = s.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
      const lo = s.charCodeAt(i + 1);
      if (lo >= 0xdc00 && lo <= 0xdfff) i++;
    }
    n++;
  }
  return n;
}

function sliceCodePoints(s, max) {
  if (max <= 0 || !s) return '';
  if (s.length <= max) return s;
  let n = 0, i = 0;
  while (i < s.length && n < max) {
    const c = s.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
      const lo = s.charCodeAt(i + 1);
      if (lo >= 0xdc00 && lo <= 0xdfff) i++;
    }
    i++;
    n++;
  }
  return i >= s.length ? s : s.slice(0, i);
}

// The first `length` code points of the prompt's first non-empty line. A
// multi-line prompt is echoed as a prompt line followed by separate logical
// lines, so including the rest of the message in the key would make it
// impossible to find at all. An empty prompt has no key: it cannot be located
// honestly.
export function matchKey(text, length = MATCH_PREFIX) {
  const raw = String(text ?? '');
  const maxLen = Math.max(0, length);
  let pos = 0;
  while (pos < raw.length) {
    let end = pos;
    while (end < raw.length) {
      const c = raw.charCodeAt(end);
      if (c === 10 || c === 13) break;
      end++;
    }
    const normalized = matchText(raw.slice(pos, end));
    if (normalized) return sliceCodePoints(normalized, maxLen);
    pos = end + (raw.charCodeAt(end) === 13 && raw.charCodeAt(end + 1) === 10 ? 2 : 1);
  }
  return '';
}

// Logical lines of the normal buffer: a row xterm marks as wrapped belongs to
// the row above it. Only the newest `maxLines` rows are scanned, and a partial
// continuation at that boundary is skipped rather than attributed to a line
// whose start was not read. `translateToString` uses xterm's cell widths, so
// CJK/wide characters never depend on JavaScript string columns.
export function logicalLines(buffer, { maxLines = MATCH_MAX_LINES } = {}) {
  const out = [];
  if (!buffer || buffer.type !== 'normal' || typeof buffer.getLine !== 'function') return out;
  const length = Number.isFinite(buffer.length) ? buffer.length : 0;
  if (length <= 0) return out;
  const cap = Number.isFinite(maxLines) && maxLines > 0 ? Math.floor(maxLines) : MATCH_MAX_LINES;
  let start = Math.max(0, length - cap);
  if (start > 0) {
    while (start < length && buffer.getLine(start)?.isWrapped) start++;
  }
  for (let row = start; row < length; row++) {
    const line = buffer.getLine(row);
    if (!line) break;
    const text = typeof line.translateToString === 'function' ? line.translateToString(true) : String(line.text || '');
    if (line.isWrapped && out.length) {
      out[out.length - 1].text += text;
      out[out.length - 1].end = row;
    } else if (!line.isWrapped) {
      out.push({ row, end: row, text });
    }
  }
  return out;
}

function isIndented(line) {
  return /^\s/u.test(String(line?.text ?? ''));
}

// The cursor block that must not be treated as a user message. Claude and
// Codex keep the cursor in the composer, even though both draw a footer below
// it, so the block is excluded unconditionally. It reaches upward through
// indented continuation rows to its prompt glyph, so a multi-line composer
// draft is excluded as a whole. Known limitation: for the instant before an
// Ink/ratatui redraw moves the cursor back, a real message line can hold the
// cursor and be excluded as if it were the composer.
function cursorExclusion(lines, { cursorRow = null } = {}) {
  if (cursorRow === null) return null;
  const index = lines.findIndex((line) => line && line.row <= cursorRow && cursorRow <= (line.end ?? line.row));
  if (index < 0) return null;
  let top = index;
  while (top > 0 && promptRest(lines[top]) === null && isIndented(lines[top])) top--;
  if (promptRest(lines[top]) === null) return null;
  return { from: lines[top].row, to: lines[index].end ?? lines[index].row };
}

function inExclusion(line, exclusion) {
  if (!exclusion || !line) return false;
  const end = line.end ?? line.row;
  return line.row <= exclusion.to && end >= exclusion.from;
}

// Candidate user-message rows, built before any normalization so the scan cost
// is proportional to prompt lines, not to the whole scrollback. TUI-pre-wrapped
// continuation rows are indented logical lines; they are tried one at a time.
// The candidate keeps every normalized boundary so the key decides where the
// wrapped first line ends: a short key stops on equality, a 40-character key on
// its prefix, and joining continues only while the boundary is still a proper
// prefix of the key. This does not depend on which column the TUI wrapped at,
// so right margins, odd widths and non-edge word wrapping all work.
function candidateChains(lines, options = {}) {
  const prefixLen = Number.isFinite(options.prefixLen) && options.prefixLen > 0 ? options.prefixLen : MATCH_PREFIX;
  const exclusion = cursorExclusion(lines, options);
  const out = [];
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    if (!line || inExclusion(line, exclusion)) continue;
    const rest = promptRest(line);
    if (rest === null) continue;
    let raw = rest;
    let text = matchText(raw);
    const texts = [text];
    if (codePointCount(text, prefixLen) < prefixLen) {
      for (let j = i + 1; j < lines.length; j++) {
        const next = lines[j];
        if (!next || !String(next.text ?? '').trim() || !isIndented(next)) break;
        if (inExclusion(next, exclusion)) break;
        raw += next.text;
        text = matchText(raw);
        texts.push(text);
        if (codePointCount(text, prefixLen) >= prefixLen) break;
      }
    }
    out.push({ row: line.row, texts });
  }
  return out;
}

// Match boundaries in order. `继续` (short key) hits only on exact equality;
// a 40-character key hits on its prefix. A boundary that is not a proper
// prefix of the key means the message's next hard line started, so no later
// boundary can match either. Returns the matched boundary index so a
// self-contained first line (index 0) can outrank text assembled from another
// message's wrap chain.
function matchBoundary(texts, key, prefixLen, keyLen = codePointCount(key, prefixLen + 1)) {
  for (let i = 0; i < texts.length; i++) {
    const text = texts[i];
    if (keyLen < prefixLen ? text === key : text.startsWith(key)) return i;
    if (!key.startsWith(text)) return -1;
  }
  return -1;
}

export function matchRows(lines, key, { prefixLen = MATCH_PREFIX, cursorRow = null } = {}) {
  if (!key) return [];
  const keyLen = codePointCount(key, prefixLen + 1);
  const rows = [];
  for (const candidate of candidateChains(Array.isArray(lines) ? lines : [], { cursorRow, prefixLen })) {
    if (matchBoundary(candidate.texts, key, prefixLen, keyLen) >= 0) rows.push(candidate.row);
  }
  return rows;
}

// Bind every rail turn to a buffer row. Turns are grouped by their normalized
// first-line key: the newest turn takes the bottom-most match, the next newest
// the one above it, and so on. That keeps two identical prompts on their own
// native ids while remaining honest when the older rendering has been trimmed
// away (that turn gets no row).
export function locateTurns(turns, lines, { prefixLen = MATCH_PREFIX, cursorRow = null } = {}) {
  const rows = new Map();
  const groups = new Map();
  (Array.isArray(turns) ? turns : []).forEach((turn, index) => {
    const key = matchKey(turn?.text, prefixLen);
    if (!turn?.nativeId || !key) return;
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key).push({ turn, index });
  });
  if (!groups.size) return rows;
  const candidates = candidateChains(Array.isArray(lines) ? lines : [], { cursorRow, prefixLen });
  if (!candidates.length) return rows;
  // Single-line candidates (the overwhelming majority) can only ever match the
  // group equal to their `prefixLen`-code-point prefix, turning O(G * C) into
  // O(G + C). Multi-line continuation candidates stay in `complex` and merge in
  // ascending row order when present.
  const singleByKey = new Map();
  const complex = [];
  for (let i = 0; i < candidates.length; i++) {
    const c = candidates[i];
    if (c.texts.length === 1) {
      const t0 = c.texts[0];
      if (!t0) continue;
      const p0 = sliceCodePoints(t0, prefixLen);
      const last = p0.charCodeAt(p0.length - 1);
      if (last < 0xd800 || last > 0xdbff) {
        let bucket = singleByKey.get(p0);
        if (!bucket) { bucket = []; singleByKey.set(p0, bucket); }
        bucket.push(c.row);
        continue;
      }
    }
    complex.push(c);
  }
  for (const [key, group] of groups) {
    const singleRows = singleByKey.get(key);
    let found;
    if (!complex.length) {
      found = singleRows;
      if (!found || !found.length) continue;
    } else {
      const keyLen = codePointCount(key, prefixLen + 1);
      found = [];
      let ownRows = null;
      let sIdx = 0;
      const sLen = singleRows ? singleRows.length : 0;
      for (let j = 0; j < complex.length; j++) {
        const candidate = complex[j];
        while (sIdx < sLen && singleRows[sIdx] < candidate.row) {
          const r = singleRows[sIdx++];
          found.push(r);
          (ownRows ||= []).push(r);
        }
        const at = matchBoundary(candidate.texts, key, prefixLen, keyLen);
        if (at < 0) continue;
        found.push(candidate.row);
        if (at === 0) (ownRows ||= []).push(candidate.row);
      }
      while (sIdx < sLen) {
        const r = singleRows[sIdx++];
        found.push(r);
        (ownRows ||= []).push(r);
      }
      // A wrap-chain collision can add a false candidate whose first line is a
      // proper prefix of this key and whose continuation completes it. When
      // there are more candidates than turns in this key group, prefer the
      // candidates that matched their own first line (no continuation needed).
      if (ownRows && found.length > group.length) found = ownRows;
      if (!found.length) continue;
    }
    const n = Math.min(found.length, group.length);
    for (let i = 0; i < n; i++) {
      // group is in rail order (oldest first); bind from the newest end.
      rows.set(group[group.length - 1 - i].turn.nativeId, found[found.length - 1 - i]);
    }
  }
  return rows;
}

// The duplicate-group bookkeeping locateTurns needs, computed once per
// transcript load. A hover asks "is this one turn locatable, and where?"; with
// this index that costs one buffer scan instead of re-grouping every turn and
// re-scanning the buffer once per distinct key (W4: hover cost does not grow
// with the number of user messages).
export function makeTurnIndex(turns, prefixLen = MATCH_PREFIX) {
  const list = Array.isArray(turns) ? turns : [];
  const keys = new Array(list.length);
  const size = new Array(list.length).fill(0);
  const fromNewest = new Array(list.length).fill(-1);
  const groups = new Map();
  for (let i = 0; i < list.length; i++) {
    const key = matchKey(list[i]?.text, prefixLen);
    keys[i] = key;
    // locateTurns only groups real rail entries (stable native id + key).
    if (!list[i]?.nativeId || !key) continue;
    let group = groups.get(key);
    if (!group) { group = []; groups.set(key, group); }
    group.push(i);
  }
  for (const group of groups.values()) {
    for (let j = 0; j < group.length; j++) {
      size[group[j]] = group.length;
      fromNewest[group[j]] = group.length - 1 - j;
    }
  }
  return { keys, size, fromNewest };
}

// The row locateTurns would bind to turns[index], or null. This is the same
// per-key rule (bottom-most match, wrap-collision preference) applied to one
// group, so hover and click always agree on whether a turn is locatable.
export function locateTurnRow(turns, lines, index, { prefixLen = MATCH_PREFIX, cursorRow = null, turnIndex = null } = {}) {
  const list = Array.isArray(turns) ? turns : [];
  const info = turnIndex || makeTurnIndex(list, prefixLen);
  const turn = list[index];
  const key = info.keys[index];
  if (!turn?.nativeId || !key) return null;
  const src = Array.isArray(lines) ? lines : [];
  if (!src.length) return null;
  const exclusion = cursorExclusion(src, { cursorRow });
  const keyLen = codePointCount(key, prefixLen + 1);
  const groupSize = info.size[index];
  const fromNewest = info.fromNewest[index];
  if (fromNewest < 0) return null;
  // Fast path for the newest turn of a key group: scan from the bottom. An
  // own-first-line match (at === 0) before any wrapped match is unconditionally
  // the bottom-most match under both the normal and wrap-collision rules.
  if (fromNewest === 0) {
    let fallbackWrapRow = null;
    for (let i = src.length - 1; i >= 0; i--) {
      const line = src[i];
      if (!line || inExclusion(line, exclusion)) continue;
      const rest = promptRest(line);
      if (rest === null) continue;
      let text = matchText(rest);
      if (keyLen < prefixLen ? text === key : text.startsWith(key)) {
        if (fallbackWrapRow === null || groupSize <= 1) return line.row;
        // We saw a wrapped match below and now found an own-line match above:
        // found.length >= 2, so if groupSize === 1 own-line wins; if groupSize >= 2
        // keep checking only if total matches could exceed groupSize.
        break;
      }
      if (!key.startsWith(text)) continue;
      let raw = rest;
      for (let j = i + 1; j < src.length; j++) {
        const next = src[j];
        if (!next || !String(next.text ?? '').trim() || !isIndented(next)) break;
        if (inExclusion(next, exclusion)) break;
        raw += next.text;
        text = matchText(raw);
        if (keyLen < prefixLen ? text === key : text.startsWith(key)) {
          if (fallbackWrapRow === null) fallbackWrapRow = line.row;
          break;
        }
        if (!key.startsWith(text)) break;
      }
    }
    if (fallbackWrapRow === null) return null;
    if (groupSize === 1) return fallbackWrapRow;
  }
  const found = [];
  let ownRows = null;
  for (let i = 0; i < src.length; i++) {
    const line = src[i];
    if (!line || inExclusion(line, exclusion)) continue;
    const rest = promptRest(line);
    if (rest === null) continue;
    let text = matchText(rest);
    if (keyLen < prefixLen ? text === key : text.startsWith(key)) {
      found.push(line.row);
      (ownRows ||= []).push(line.row);
      continue;
    }
    if (!key.startsWith(text)) continue;
    let raw = rest;
    for (let j = i + 1; j < src.length; j++) {
      const next = src[j];
      if (!next || !String(next.text ?? '').trim() || !isIndented(next)) break;
      if (inExclusion(next, exclusion)) break;
      raw += next.text;
      text = matchText(raw);
      if (keyLen < prefixLen ? text === key : text.startsWith(key)) {
        found.push(line.row);
        break;
      }
      if (!key.startsWith(text)) break;
    }
  }
  const effective = ownRows && found.length > groupSize ? ownRows : found;
  const n = Math.min(effective.length, groupSize);
  return fromNewest < n ? effective[effective.length - 1 - fromNewest] : null;
}

export function previewText(text, max = PREVIEW_MAX) {
  const one = String(text || '').replace(/\r\n?/g, '\n')
    .split('\n').map((s) => s.trim()).filter(Boolean).join(' ')
    .replace(/\s+/g, ' ').trim();
  const chars = [...one];
  return chars.length > max ? chars.slice(0, max - 1).join('') + '…' : one;
}

// Native user turns are deduplicated by their stable native message id, not
// by prompt text: two identical prompts are two turns.
// Records without a native id cannot be idempotent across snapshots, so they
// are not rail entries.
export function normalizeUserTurns(list) {
  const out = [];
  const seen = new Set();
  for (const t of Array.isArray(list) ? list : []) {
    const nativeId = typeof t?.nativeId === 'string' ? t.nativeId : '';
    if (!nativeId) continue;
    if (seen.has(nativeId)) continue;
    seen.add(nativeId);
    const turn = {
      nativeId,
      text: typeof t.text === 'string' ? t.text : '',
      at: typeof t.at === 'string' ? t.at : '',
    };
    if (t.by === 'argo') Object.assign(turn, { by: 'argo', reason: String(t.reason || ''), error: String(t.error || '') });
    out.push(turn);
  }
  return out;
}

// The lightweight /user-turns identity for a terminal pane, managed or manual.
// Managed runs carry the run id and current native session/source from the
// terminal view; a manual CLI carries its engine and proven session/source.
export function turnReadSource(pane) {
  if (!pane) return null;
  const run = pane.agent?.run || '';
  if (run) {
    return {
      kind: 'managed',
      run,
      engine: pane.agent?.engine || '',
      session: pane.agent?.session || '',
      source: pane.agent?.source || '',
    };
  }
  const u = pane.info?.unmanaged;
  const engine = u?.engine || '';
  if (!engine) return null;
  return {
    kind: 'unmanaged',
    run: '',
    engine,
    session: u?.session?.id || '',
    source: u?.session?.source || '',
  };
}

export function sameTurnSource(a, b) {
  if (!a || !b) return !a && !b;
  return a.kind === b.kind && a.run === b.run && a.engine === b.engine
    && a.session === b.session && a.source === b.source;
}

export function turnReadQuery(src) {
  return src && src.session ? { session: src.session } : {};
}

// A late reply is valid only for the same host/terminal/run/session/source.
export function turnResponseMatches(src, data) {
  const id = data?.identity;
  if (!src || !id?.engine || !id.session || (id.run || '') !== src.run) return false;
  return (!src.engine || id.engine === src.engine)
    && (!src.session || id.session === src.session)
    && (!src.source || data.source === src.source);
}
// Keep the identity the server proved for the next conditional read.
export function adoptTurnSource(src, data) {
  if (!src) return src;
  const id = data?.identity && typeof data.identity === 'object' ? data.identity : null;
  const session = id && typeof id.session === 'string' && id.session ? id.session : src.session;
  const source = typeof data?.source === 'string' && data.source ? data.source : src.source;
  if (session === src.session && source === src.source) return src;
  return { ...src, session, source };
}

// FT50-01: a prompt Argo typed itself (by: 'argo', from the run's record of
// automatic writes) is shown as this grey label, never as the user's words.
// The status codes are the upstream ones automatic resume acts on
// (providers.upstreamError).
const UPSTREAM_CODE = /\b(429|500|502|503|504|529)\b/;
export function autoLabel(item) {
  if (item?.reason === 'plan_continue') return 'Argo 自动续跑 · 计划未完成';
  const err = String(item?.error || '');
  const code = UPSTREAM_CODE.exec(err)?.[1];
  const why = code || (/overload/i.test(err) ? '过载' : /rate.?limit|too many requests/i.test(err) ? '限流' : '');
  return why ? `Argo 自动续跑 · 因 ${why}` : 'Argo 自动续跑 · 因上游出错';
}

// autoRecords is the drawer's list of automatic writes, newest first, each
// with its time (whenText) and label.
export function autoRecords(list, now = new Date()) {
  const out = [];
  for (const r of Array.isArray(list) ? list : []) {
    const when = whenText(r?.at, now);
    if (!when) continue;
    out.push({ at: r.at, when, label: autoLabel(r), error: String(r.error || '') });
  }
  return out.reverse();
}

// Which slice of the turn list is visible. With no explicit start the newest
// messages are shown; focus scrolls the window just enough to include it.
// Never returns a zoomed/full-height window.
export function compactWindow(total, cap, { start = null, focus = null } = {}) {
  const n = Math.max(0, Number.isInteger(total) ? total : 0);
  if (!n) return { start: 0, end: 0 };
  const size = Math.max(1, Math.min(Number.isInteger(cap) ? cap : MAX_TICKS, n));
  let s;
  if (Number.isInteger(start)) s = start;
  else if (Number.isInteger(focus)) s = focus - Math.floor(size / 2);
  else s = n - size;
  s = Math.max(0, Math.min(n - size, s));
  return { start: s, end: s + size };
}

// FT2-04: where ⌘↑/⌘↓ goes from buffer row `ref`. rows[i] is turn i's row
// (null: not in this buffer). Up takes the nearest located turn above ref,
// down the nearest below; past the last one down returns to the bottom. Up
// with nothing located above says whether the first turn is already reached
// or the earlier ones are gone — never a guessed row.
// → {index} | {bottom: true} | {first: true} | {gone: true}
export function stepTurn(rows, ref, dir) {
  let best = -1;
  for (let i = 0; i < rows.length; i++) {
    const r = rows[i];
    if (r === null || r === undefined) continue;
    if (dir < 0 ? r < ref && (best < 0 || r > rows[best]) : r > ref && (best < 0 || r < rows[best])) best = i;
  }
  if (best >= 0) return { index: best };
  if (dir > 0) return { bottom: true };
  const first = rows.findIndex((r) => r !== null && r !== undefined);
  return first === 0 ? { first: true } : { gone: true };
}

// FT2-05: the newest turn's row when a pane still at the bottom has it above
// the viewport (the round starts off screen), else null.
export function readHintRow(rows, { viewportY, baseY }) {
  if (viewportY !== baseY || !rows.length) return null;
  const r = rows[rows.length - 1];
  return r !== null && r !== undefined && r < viewportY ? r : null;
}
