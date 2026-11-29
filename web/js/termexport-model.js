// Pure helpers for copying/saving a terminal's output (docs/api.md v1.41).
// The text comes from xterm's active buffer: scrollback + screen, or only the
// screen while an alternate-screen program runs. Logical lines are xterm's
// rows joined across `isWrapped`, so a long wrapped line is one line again.
// Trailing spaces/tabs are removed per logical line; line breaks are kept.
// No serialize addon or new dependency is used.
import { lineSpan } from '../vendor/xterm/deferred-reflow.mjs';

// FT60-06: xterm keeps at most scrollback (≤ 20000, TM-10) + rows lines, so
// the old 100000 never asked; a copy or save this long asks first.
export const MAX_EXPORT_LINES = 10000;

// A normal buffer at rows + scrollback lines has dropped its oldest lines
// (FT18-04's 「更早的输出已不在终端里」); the export then says what it holds.
export const bufferCut = (buffer, rows, scrollback) => buffer?.type !== 'alternate' && buffer?.length >= rows + scrollback;
export const cutNote = (lines) => `仅含最近 ${lines} 行，更早的已不在终端里`;
// The saved file's first line carries the note.
export const withCutNote = (text, lines) => `[${cutNote(lines)}]\n${text}`;

// One xterm row as text: a wide grapheme occupies its lead cell (width 2) and a
// zero-width continuation cell; the continuation contributes nothing.
export function lineText(line, cols) {
  if (!line || !Number.isInteger(cols) || cols <= 0) return '';
  let out = '';
  for (let x = 0; x < cols; x++) {
    const cell = line.getCell(x);
    if (!cell) { out += ' '; continue; }
    if (cell.getWidth() === 0) continue;
    out += cell.getChars() || ' ';
  }
  return out;
}

const trimEnd = (s) => s.replace(/[ \t]+$/u, '');

// logicalLines reconstructs the buffer's lines. `buffer` is an xterm buffer
// (getLine/isWrapped/length) or a minimal object with the same shape.
export function logicalLines(buffer, cols) {
  if (!buffer || !Number.isInteger(cols) || cols <= 0 || !Number.isInteger(buffer.length) || typeof buffer.getLine !== 'function') return [];
  const rows = [];
  let cur = null;
  for (let y = 0; y < buffer.length; y++) {
    const line = buffer.getLine(y);
    if (!line) continue;
    // A normal row can retain its old span across physical edits after resize,
    // independently of its addressable cell capacity.
    // Alternate-screen rows still use the viewport width.
    let span = buffer.type === 'normal' ? lineSpan(buffer, line) : cols;
    const next = buffer.getLine(y + 1), last = line.getCell(span - 1);
    if (next?.isWrapped && next.getCell(0)?.getWidth() === 2 && last?.getWidth() === 1 && !last.getChars()) span--;
    const text = lineText(line, span);
    if (line.isWrapped && cur !== null) cur += text;
    else {
      if (cur !== null) rows.push(trimEnd(cur));
      cur = text;
    }
  }
  if (cur !== null) rows.push(trimEnd(cur));
  return rows;
}

// exportSnapshot keeps the logical count before dropping trailing blank rows
// from the text; no final newline is added and other breaks stay unchanged.
export function exportSnapshot(buffer, cols) {
  const rows = logicalLines(buffer, cols);
  const lines = rows.length;
  while (rows.length && rows[rows.length - 1] === '') rows.pop();
  return { text: rows.join('\n'), lines };
}

export const extractText = (buffer, cols) => exportSnapshot(buffer, cols).text;

export const exportLineCount = (buffer, cols) => logicalLines(buffer, cols).length;

const pad = (n) => String(n).padStart(2, '0');

// <标题>-<YYYYMMDD-HHmmss>.txt, with characters a filesystem rejects replaced.
export function exportFilename(title, now = new Date()) {
  const base = String(title || 'terminal')
    .replace(/[\\/:*?"<>|\u0000-\u001f]+/g, '-')
    .replace(/\s+/g, ' ')
    .trim()
    .slice(0, 80) || 'terminal';
  const stamp = `${now.getFullYear()}${pad(now.getMonth() + 1)}${pad(now.getDate())}-${pad(now.getHours())}${pad(now.getMinutes())}${pad(now.getSeconds())}`;
  return `${base}-${stamp}.txt`;
}

// FT110-02: the 「上次输出」 kept above a shell reopened in place: the last
// `max` lines of the old buffer's text, and how many were cut before them.
export function prevOutputTail(text, max) {
  if (!text) return { text: '', cut: 0 };
  const lines = text.split('\n');
  const cut = Math.max(0, lines.length - max);
  return { text: lines.slice(cut).join('\n'), cut };
}
