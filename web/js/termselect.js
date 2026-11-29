// Terminal selection helpers (pure, tested in web/dev/test/termselect.test.mjs).
//
// FT69-01: xterm's double-click selects a run of cells between separators.
// Chinese has no spaces, so its punctuation joins the separators and a Han
// cell is selected by word (Intl.Segmenter); ASCII words, paths and URLs keep
// xterm's own rule.
// FT69-02: a multi-line selection copied from an Agent's TUI drops the layout
// the TUI adds: the Claude / Codex marks at the start of a row, the indent all
// lines share and the spaces at line ends. It goes by the fixed layout only.

// xterm's default (" ()[]{}',\"`") plus Chinese punctuation.
export const WORD_SEPARATOR = " ()[]{}',\"`" + '，。；：！？、（）【】「」《》“”‘’';

const HAN = /\p{Script=Han}/u;
let segmenter;

// cells: one buffer row as [{chars, width}] (width 0: the second half of a
// wide character) → {x, len} in columns of the word at column `col`, or null
// when the cell is not part of a Han word.
export function cjkWordAt(cells, col) {
  let start = col;
  while (start > 0 && cells[start]?.width === 0) start--;
  if (!HAN.test(cells[start]?.chars || '')) return null;
  // The row's text with the column each character starts at.
  let text = '';
  const at = [];
  cells.forEach((c, x) => {
    if (!c.width) return;
    const s = c.chars || ' ';
    for (let i = 0; i < s.length; i++) at.push(x);
    text += s;
  });
  const i = at.indexOf(start);
  segmenter ||= new Intl.Segmenter('zh', { granularity: 'word' });
  const seg = segmenter.segment(text).containing(i);
  if (!seg?.isWordLike || !HAN.test(seg.segment)) return null;
  const x = at[seg.index];
  const last = at[seg.index + seg.segment.length - 1];
  return { x, len: last + (cells[last].width || 1) - x };
}

// Marks a TUI draws in front of a row, followed by a space, in columns 0–3:
// Claude's ⏺ (an answer) and ⎿ (a tool result), a box rule │, Codex's › prompt.
const MARK = /^( {0,3})[⏺⎿│›] /;

// text: the selection; firstCol: the column its first line starts at.
export function tidyAgentCopy(text, firstCol = 0) {
  const lines = String(text).split('\n');
  if (lines.length < 2) return text;
  const rows = lines.map((line, i) => {
    let s = line.replace(/[ \t\r]+$/, '');
    const col = i ? 0 : firstCol;
    const m = MARK.exec(s);
    // A mark becomes blanks of its width, so blocks keep their places.
    if (m && col + m[1].length <= 3) s = m[1] + '  ' + s.slice(m[0].length);
    return { s, col };
  });
  const indent = (r) => r.col + r.s.length - r.s.trimStart().length;
  const shared = Math.min(...rows.filter((r) => r.s.trim()).map(indent));
  if (!Number.isFinite(shared)) return rows.map((r) => r.s).join('\n');
  return rows.map((r) => r.s.slice(Math.max(0, Math.min(shared - r.col, r.s.length)))).join('\n');
}
