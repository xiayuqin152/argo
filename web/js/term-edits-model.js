// A header, numbered gutter and signed change distinguish a native patch
// from the result of a shell command or a code example in an answer.
const codexHeader = /^ *(?:• (?:Edited|Added|Deleted)|└) (.+) \(\+(\d+) -(\d+)\) *$/;
const claudeHeader = /^ *[●⏺] (?:Update|Write)\((.+)\) *$/;
const claudeStats = /^ *⎿ +(Added|Removed|Wrote) \d+ lines?\b/i;
const numbered = /^( {3,}\d+) ([-+ ]|$)/;
const gap = /^ {4,}[⋮…] *$/;

// Codex wraps long source lines itself, replacing the gutter with spaces.
// A terminal resize can also wrap a physical row, including the filename.
export function patchBody(text) {
  return numbered.test(text) || gap.test(text) || /^ {7,}\S/.test(text) || claudeStats.test(text);
}

export const patchHeader = text => /^ *[•└●⏺] /.test(text);

// Feed contiguous ranges independently. A scrollback checkpoint carries
// only the unfinished header or its counters, never the changed source.
export function scanEdits(engine, start, end, read, previous) {
  const codex = engine === 'codex';
  const edits = [];
  let active = previous ? { ...previous } : null;
  function finish(at) {
    if (!active?.changed || at === start) return;
    const { name, stats, changed } = active;
    edits.push({ start: active.start, end: at, name, stats: codex ? stats : changed + ' 行变更' });
  }
  for (let i = start; i < end; i++) {
    const { text, wrapped } = read(i);
    if (wrapped) {
      if (active?.header) active.header += text;
      continue;
    }
    if (active?.header) {
      const match = (codex ? codexHeader : claudeHeader).exec(active.header);
      active = match ? { start: active.start, name: match[1], changed: 0, indent: 0,
        stats: codex ? '+' + match[2] + ' −' + match[3] : '' } : null;
      if (active && !codex && claudeStats.test(text)) continue;
    }
    if (active) {
      if (gap.test(text)) continue;
      const row = numbered.exec(text);
      if (row) {
        active.indent = row[1].length + 2;
        if (row[2] === '+' || row[2] === '-' || (!codex && /^ {3,}\d+ +[+-]/.test(text))) active.changed++;
        continue;
      }
      if (active.indent && text.length > active.indent && text.startsWith(' '.repeat(active.indent))) continue;
      finish(i);
    }
    active = patchHeader(text) ? { start: i, header: text } : null;
  }
  finish(end);
  return { edits, active };
}

// Work backwards from the last edit. All later rows, especially the live
// prompt and cursor, stay at their native coordinates.
export function compactHistory(edits, top, expanded = null) {
  const end = edits.at(-1)?.end;
  if (!end || end <= top) return null;
  const height = end - top;
  const lines = [];
  let patch = edits.length - 1;
  for (let i = end; i > 0 && lines.length < height;) {
    const edit = edits[patch];
    if (edit?.end === i) {
      if (expanded?.has(edit.start)) {
        while (i > edit.start + 1 && lines.length < height) lines.push(--i);
      }
      if (lines.length < height) lines.push(edit);
      i = edit.start;
      patch--;
    } else lines.push(--i);
  }
  return { height, lines: lines.reverse() };
}
