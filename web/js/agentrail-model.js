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

// The first `length` code points of the prompt's first non-empty line. A
// multi-line prompt is echoed as a prompt line followed by separate logical
// lines, so including the rest of the message in the key would make it
// impossible to find at all. An empty prompt has no key: it cannot be located
// honestly.
export function matchKey(text, length = MATCH_PREFIX) {
  const lines = String(text ?? '').replace(/\r\n?/g, '\n').split('\n');
  for (const line of lines) {
    const normalized = matchText(line);
    if (normalized) return [...normalized].slice(0, Math.max(0, length)).join('');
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
    if ([...text].length < MATCH_PREFIX) {
      for (let j = i + 1; j < lines.length; j++) {
        const next = lines[j];
        if (!next || !String(next.text ?? '').trim() || !isIndented(next)) break;
        if (inExclusion(next, exclusion)) break;
        raw += next.text;
        text = matchText(raw);
        texts.push(text);
        if ([...text].length >= MATCH_PREFIX) break;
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
function matchBoundary(texts, key, prefixLen) {
  const keyLen = [...key].length;
  for (let i = 0; i < texts.length; i++) {
    const text = texts[i];
    if (keyLen < prefixLen ? text === key : text.startsWith(key)) return i;
    if (!key.startsWith(text)) return -1;
  }
  return -1;
}

export function matchRows(lines, key, { prefixLen = MATCH_PREFIX, cursorRow = null } = {}) {
  if (!key) return [];
  const rows = [];
  for (const candidate of candidateChains(Array.isArray(lines) ? lines : [], { cursorRow })) {
    if (matchBoundary(candidate.texts, key, prefixLen) >= 0) rows.push(candidate.row);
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
  const candidates = candidateChains(Array.isArray(lines) ? lines : [], { cursorRow });
  for (const [key, group] of groups) {
    let found = [];
    let hasOwnLine = false;
    for (const candidate of candidates) {
      const at = matchBoundary(candidate.texts, key, prefixLen);
      if (at < 0) continue;
      found.push(candidate.row);
      if (at === 0) hasOwnLine = true;
    }
    // A wrap-chain collision can add a false candidate whose first line is a
    // proper prefix of this key and whose continuation completes it. When
    // there are more candidates than turns in this key group, prefer the
    // candidates that matched their own first line (no continuation needed).
    if (hasOwnLine && found.length > group.length) {
      found = [];
      for (const candidate of candidates) {
        if (matchBoundary(candidate.texts, key, prefixLen) === 0) found.push(candidate.row);
      }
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
  let found = [];
  let hasOwnLine = false;
  for (const candidate of candidateChains(Array.isArray(lines) ? lines : [], { cursorRow })) {
    const at = matchBoundary(candidate.texts, key, prefixLen);
    if (at < 0) continue;
    found.push(candidate.row);
    if (at === 0) hasOwnLine = true;
  }
  const groupSize = info.size[index];
  if (hasOwnLine && found.length > groupSize) {
    found = [];
    for (const candidate of candidateChains(Array.isArray(lines) ? lines : [], { cursorRow })) {
      if (matchBoundary(candidate.texts, key, prefixLen) === 0) found.push(candidate.row);
    }
  }
  const fromNewest = info.fromNewest[index];
  const n = Math.min(found.length, groupSize);
  return fromNewest >= 0 && fromNewest < n ? found[found.length - 1 - fromNewest] : null;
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
