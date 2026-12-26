export { findPathTokens } from './path-tokens.js';
import { hasHttpSchemeAt, safeAutoHref, scanUrlBoundary, trimBareUrl } from './url-tokens.js';

export const PASTE_START = '\x1b[200~';
export const PASTE_END = '\x1b[201~';
// Text can end a paste early with its own ESC[201~ and have the rest typed as
// keys: both markers are removed first, until none is left (removing one can
// join the pieces around it into another). The one place text enters a paste.
export function stripPasteMarkers(s) {
  for (;;) {
    const clean = s.split(PASTE_START).join('').split(PASTE_END).join('');
    if (clean === s) return s;
    s = clean;
  }
}
export const bracketed = (s) => PASTE_START + stripPasteMarkers(s) + PASTE_END;
// v1.10: an agent terminal gets every multi-line paste bracketed (agent CLIs
// would otherwise run each line on its own); a shell only in 2004 mode.
// t: {agent, bracketedMode}
export const wantsBracket = (text, t) => !!t?.bracketedMode || (!!t?.agent && /[\r\n]/.test(text));
export const wrapFor = (text, t) => (wantsBracket(text, t) ? bracketed(text) : text);

// Path relative to the target terminal's cwd; absolute when not under it.
export function refPath(path, cwd) {
  if (!cwd) return path;
  const base = cwd.replace(/\/+$/, '');
  if (path === base) return '.';
  return path.startsWith(base + '/') ? path.slice(base.length + 1) : path;
}

// <path>:<start>-<end>  (single line: <path>:<line>) + fenced code block.
export function selectionReference({ path, cwd, startLine, endLine, language, code }) {
  const p = refPath(path, cwd);
  const end = endLine || startLine;
  const loc = startLine === end ? `${p}:${startLine}` : `${p}:${startLine}-${end}`;
  return codeReference(loc, language, code);
}
function codeReference(loc, language, code, whole = false) {
  const normalized = String(code).replace(/\r\n/g, '\n');
  const body = whole ? normalized : normalized.replace(/\n$/, '');
  let fence = '```';
  while (body.includes(fence)) fence += '`';
  const lang = language && language !== 'plaintext' ? language : '';
  return `${loc}\n${fence}${lang}\n${body}${whole && body.endsWith('\n') ? '' : '\n'}${fence}\n`;
}
export const fileReference = (path, cwd) => {
  const p = refPath(path, cwd);
  return `@${/[\s"\\]/.test(p) ? JSON.stringify(p) : p} `;
};

export function codeMention({ path, cwd, startLine, endLine }) {
  const p = refPath(path, cwd), quoted = /[\s"\\#]/.test(p) ? JSON.stringify(p) : p;
  const end = endLine || startLine;
  return '@' + quoted + (startLine > 0 ? '#' + startLine + (end !== startLine ? '-' + end : '') : '');
}

// A bridge `send`/`selection` message → the text to type into a terminal whose
// cwd is `cwd`. A message without text (file sent from the explorer) is `@path `.
export function referenceFor(msg, cwd) {
  if (!msg || typeof msg.path !== 'string' || !msg.path) return '';
  if (typeof msg.text !== 'string' || msg.text === '' || !(msg.startLine > 0)) return fileReference(msg.path, cwd);
  return selectionReference({ path: msg.path, cwd, startLine: msg.startLine, endLine: msg.endLine, language: msg.language, code: msg.text });
}

const norm = (s) => s.replace(/\r\n/g, '\n').trim();
// v1.5 「复制即引用」: the clipboard equals the context's latest VS Code
// selection, ignoring leading/trailing whitespace (and CRLF vs LF).
export function pasteMatchesSelection(clip, sel) {
  if (typeof clip !== 'string' || !sel || typeof sel.text !== 'string') return false;
  const a = norm(clip);
  return a !== '' && a === norm(sel.text);
}
// What a paste into terminal `t` ({agent, cwd, bracketedMode}) should write,
// or null to let xterm paste the clipboard as is:
// - agent terminal, clipboard = the latest selection: the reference text;
// - agent terminal, multi-line text, 2004 off: the text bracketed (xterm
//   would send it unbracketed), newlines as CR like xterm's own paste.
export function pasteDecision(clip, sel, t) {
  if (!t?.agent || typeof clip !== 'string') return null;
  if (pasteMatchesSelection(clip, sel)) return wrapFor(referenceFor(sel, t.cwd), t);
  if (!t.bracketedMode && /[\r\n]/.test(clip)) return bracketed(clip.replace(/\r?\n/g, '\r'));
  return null;
}

// TM-07: a paste over 1 MiB asks first, whatever the modes: its echo can
// flood the terminal for a while. null below that. Whether lines run on
// their own is FT59-01's question (pasteGuard).
export const PASTE_CONFIRM_BYTES = 1 << 20;
export function pasteLarge(text) {
  // UTF-8 length without encoding a short text: at most 3 bytes per UTF-16 unit.
  if (typeof text !== 'string' || text.length * 3 <= PASTE_CONFIRM_BYTES) return null;
  const bytes = new TextEncoder().encode(text).length;
  if (bytes <= PASTE_CONFIRM_BYTES) return null;
  return { bytes, lines: text.replace(/\r\n?/g, '\n').replace(/\n$/, '').split('\n').length };
}

// FT59-01: a program without bracketed paste (2004) runs a pasted text line
// by line as it arrives. `t` is the pane pasted into (not an Agent pane, guard
// switch on), `targets` the broadcast receivers (BG126-01: each judged by its
// own mode, since the source bracketing its copy says nothing about theirs).
// A pane runs the lines when 2004 is off and it is not in the alternate screen.
// Returns, with `runs` = those panes (source first):
// - null: nobody runs it (no newline, or every pane brackets it);
// - {trim, runs}: one line plus a trailing newline: paste it without that newline;
// - {lines, preview, oneLine, runs}: more than one line, ask first. `preview`
//   is the first PREVIEW_LINES lines cut to PREVIEW_COLS code points; `oneLine`
//   joins the lines with spaces (a trailing `\` continuation dropped) for 「作为一行粘贴」.
// t: {agent, bracketedMode, alternate, guard}; targets: [{bracketedMode, alternate}]
const PREVIEW_LINES = 5;
const PREVIEW_COLS = 120;
const NL = /\r\n|\r|\n/;
const runsLines = (p) => !p.bracketedMode && !p.alternate;
export function pasteGuard(text, t, targets = []) {
  if (!t?.guard || t.agent || typeof text !== 'string') return null;
  const runs = [t, ...targets].filter(runsLines);
  if (!runs.length) return null;
  const body = text.replace(/(?:\r\n|\r|\n)$/, '');
  if (!NL.test(body)) return body === text ? null : { trim: body, runs };
  const lines = body.split(NL);
  const cut = (l) => { const cps = [...l]; return cps.length > PREVIEW_COLS ? cps.slice(0, PREVIEW_COLS).join('') + '…' : l; };
  const oneLine = lines.map((l) => l.replace(/\\$/, '').trim()).filter(Boolean).join(' ');
  return { lines: lines.length, preview: lines.slice(0, PREVIEW_LINES).map(cut), oneLine, runs };
}

// Pick the target terminal: most recently focused agent terminal, else most
// recently focused terminal. `order` is most-recent-first [{id, agent, alive}].
export function pickTarget(order) {
  const live = order.filter((t) => t.alive !== false);
  return live.find((t) => t.agent) || live[0] || null;
}

// Full-width / CJK punctuation never belongs to a URL: “ ” ‘ ’ … — and the
// CJK symbol, vertical, compatibility and full-width form blocks (，。：（）【】「」…).
// CJK letters stay allowed (decoded IRIs such as zh.wikipedia.org/wiki/中文).
const URL_RE = /https?:\/\/[^\s"'<>`\u2014\u2018-\u201f\u2026\u3000-\u303f\ufe10-\ufe1f\ufe30-\ufe6f\uff00-\uffef]+/gi;

// http(s) URLs in terminal output. start/end delimit the visible link after
// trimming; rawEnd preserves the match boundary for bounded line collectors.
export function findUrls(text) {
  const s = String(text || '');
  const out = [];
  for (const m of s.matchAll(URL_RE)) {
    if (m.index > 0 && /[A-Za-z0-9]/.test(s[m.index - 1])) continue;
    const rawMatch = m[0];
    let pos = 0;
    while (pos < rawMatch.length) {
      if (!hasHttpSchemeAt(rawMatch, pos)) break;
      const { end: boundEnd, rawValid, splitBeforeNextUrl } = scanUrlBoundary(rawMatch, pos, () => true);
      if (rawValid) {
        const url = trimBareUrl(rawMatch.slice(pos, boundEnd));
        if (url && safeAutoHref(url)) {
          const remainder = rawMatch.slice(pos + url.length);
          const hasAnotherUrl = splitBeforeNextUrl || /https?:\/\//i.test(remainder);
          const rawEnd = hasAnotherUrl
            ? m.index + boundEnd
            : (/^[.,;:!?'"*_~)\]}]*$/.test(remainder) ? m.index + rawMatch.length : m.index + pos + url.length);
          out.push({ url, start: m.index + pos, end: m.index + pos + url.length, rawEnd });
        }
      }
      if (splitBeforeNextUrl) {
        pos = boundEnd + 1;
        continue;
      }
      const nextRe = /https?:\/\//gi;
      nextRe.lastIndex = Math.max(boundEnd, pos + 1);
      let nextPos = -1;
      for (let nm = nextRe.exec(rawMatch); nm; nm = nextRe.exec(rawMatch)) {
        if (nm.index === 0 || !/[A-Za-z0-9]/.test(rawMatch[nm.index - 1])) {
          nextPos = nm.index;
          break;
        }
      }
      if (nextPos < 0) break;
      pos = nextPos;
    }
  }
  return out;
}

export function resolveTermPath(p, cwd, home) {
  let abs;
  if (p.startsWith('~/')) { if (!home) return null; abs = home.replace(/\/+$/, '') + p.slice(1); }
  else if (p.startsWith('/')) abs = p;
  else { if (!cwd || !cwd.startsWith('/')) return null; abs = cwd.replace(/\/+$/, '') + '/' + p; }
  const segs = [];
  for (const s of abs.split('/')) { if (!s || s === '.') continue; if (s === '..') segs.pop(); else segs.push(s); }
  return '/' + segs.join('/');
}

// Commit ids in terminal output and answers (FT80-01): 7–40 lower-case hex
// digits standing alone — between backticks, whitespace, Markdown emphasis or
// (CJK) punctuation.
// A "." or ":" counts only as sentence punctuation, so file.abc1234 and
// abc1234.go are no commits. Only candidates: loomd confirms which exist.
const CJK_PUNCT = /[\u2014\u2018-\u201f\u2026\u3000-\u303f\ufe10-\ufe1f\ufe30-\ufe6f\uff00-\uffef]/;
const WORD = /[\p{L}\p{N}_]/u;
const edgeOk = (text, i, step) => {
  const c = text[i];
  if (c === undefined || /\s/.test(c) || CJK_PUNCT.test(c) || (step < 0 ? /[`'"([{<,;!?*~]/ : /[`'")\]}>,;!?*~]/).test(c)) return true;
  if (c !== '.' && c !== ':') return false;
  const next = text[i + step];
  return next === undefined || !(WORD.test(next) || next === '/');
};
export function findCommitTokens(text) {
  const s = String(text || '');
  const blocked = findUrls(s);
  const out = [];
  for (const m of s.matchAll(/[0-9a-f]{7,}/g)) {
    const start = m.index, end = start + m[0].length;
    if (m[0].length > 40 || !edgeOk(s, start - 1, -1) || !edgeOk(s, end, 1)) continue;
    if (blocked.some((u) => start < u.end && end > u.start)) continue;
    out.push({ text: m[0], start, end });
  }
  return out;
}
