// Pure rules of the read-only table view (FT41-01 answer tables, FT3-04
// csv/tsv previews): cell text, TSV, number columns, sorting, and the CSV
// reader. A table is {head: cells, rows: cells[]}, a cell being inline nodes
// as markdown-model.js parses them ([{type:'text', text}] for plain text).

// cellText is a cell's visible text, formatting dropped.
export const cellText = (nodes) => (nodes || []).map((n) => (n.children ? cellText(n.children) : n.text || '')).join('');

// tableTSV is the table as tab-separated text, the shape a spreadsheet
// (online sheets, Excel) pastes into cells. A tab or line break in a cell
// becomes a space, else it would split the cell.
// A cell starting with = + - @ is a formula to the spreadsheet (a log's
// =HYPERLINK(...) would run): it gets a leading ' so it pastes as text
// (BG50-02). A plain signed number (-0.5, +3.2%) or a placeholder (-)
// stays as it is.
export function tableTSV(t, rows = t.rows) {
  const safe = (v) => (/^[=+\-@]/.test(v) && !NUMBER.test(v.trim()) && !EMPTY.test(v.trim()) ? "'" + v : v);
  const line = (cells) => cells.map((c) => safe(cellText(c).replace(/[\t\r\n]+/g, ' '))).join('\t');
  return [line(t.head), ...rows.map(line)].join('\n');
}

// A placeholder (—, -, N/A) is an empty cell for typing and sorting.
const EMPTY = /^(?:|[-—–]|n\/?a|null)$/i;
const NUMBER = /^[+\-−]?(?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d+)?\s*(%|‰|pp|bp|[kmgt]i?b?|ns|us|µs|ms|s|min|h|万|亿|倍|x)?$/i;
const value = (nodes) => cellText(nodes).trim();
const toNumber = (s) => parseFloat(s.replace(/,/g, '').replace('−', '-'));
// Units one column may mix, by dimension: a duration, a size, a count
// (a bare number, 万, 亿). Anything else (a lone m: minutes or million?)
// converts only to itself (BG50-02).
const UNITS = {
  ns: ['time', 1e-9], us: ['time', 1e-6], 'µs': ['time', 1e-6], ms: ['time', 1e-3], s: ['time', 1], min: ['time', 60], h: ['time', 3600],
  b: ['size', 1], kb: ['size', 1024], mb: ['size', 1024 ** 2], gb: ['size', 1024 ** 3], tb: ['size', 1024 ** 4],
  kib: ['size', 1024], mib: ['size', 1024 ** 2], gib: ['size', 1024 ** 3], tib: ['size', 1024 ** 4],
  '': ['count', 1], '万': ['count', 1e4], '亿': ['count', 1e8], '%': ['percent', 1], '‰': ['percent', 0.1],
};
// measure is a number cell as {dim, n} in its dimension's base unit.
function measure(v) {
  const m = NUMBER.exec(v);
  const unit = (m?.[1] || '').toLowerCase();
  const [dim, factor] = UNITS[unit] || [unit, 1];
  return { dim, n: toNumber(v) * factor };
}

// numericColumns marks the columns whose filled cells are all numbers; the
// layer right-aligns them and sorts them as numbers.
export function numericColumns(t) {
  return t.head.map((_, i) => {
    const filled = t.rows.map((r) => value(r[i])).filter((v) => !EMPTY.test(v));
    return filled.length > 0 && filled.every((v) => NUMBER.test(v));
  });
}

// sortRows orders the rows by column col (dir 1 or -1); empty cells go last
// either way. The table itself is not changed.
// A number column sorts by value once its units are converted (850 ms
// before 1.2 s); when they are of different kinds it sorts as text.
export function sortRows(t, col, dir) {
  const filled = t.rows.map((r) => value(r[col])).filter((v) => !EMPTY.test(v));
  const dims = new Set(filled.map((v) => measure(v).dim));
  const byValue = numericColumns(t)[col] && dims.size === 1;
  return t.rows.map((r, i) => ({ r, i })).sort((a, b) => {
    const x = value(a.r[col]), y = value(b.r[col]);
    const ex = EMPTY.test(x), ey = EMPTY.test(y);
    if (ex || ey) return ex === ey ? a.i - b.i : ex ? 1 : -1;
    const c = byValue ? measure(x).n - measure(y).n : x.localeCompare(y, 'zh');
    return c * dir || a.i - b.i;
  }).map((x) => x.r);
}

// ---------- CSV / TSV (FT3-04) ----------

const textCell = (text) => [{ type: 'text', text }];

// parseCSV reads RFC 4180 records (quoted fields with "" and line breaks,
// CRLF or LF) separated by sep. complete=false means text is a head cut from
// a longer file: what follows its last line break is dropped. The first
// record is the header; at most maxRows rows follow, more says some did not.
export function parseCSV(text, { sep = ',', complete = true, maxRows = 500 } = {}) {
  const records = [];
  let rec = [], field = '', quoted = false, i = 0;
  const s = String(text || '');
  const endField = () => { rec.push(field); field = ''; };
  const endRecord = () => { endField(); records.push(rec); rec = []; };
  while (i < s.length) {
    const c = s[i];
    if (quoted) {
      if (c === '"' && s[i + 1] === '"') { field += '"'; i += 2; continue; }
      if (c === '"') { quoted = false; i++; continue; }
      field += c; i++; continue;
    }
    if (c === '"' && field === '') { quoted = true; i++; continue; }
    if (c === sep) { endField(); i++; continue; }
    if (c === '\n' || c === '\r') { endRecord(); i += c === '\r' && s[i + 1] === '\n' ? 2 : 1; continue; }
    field += c; i++;
  }
  // A record ends at a line break outside quotes, so every ended record is
  // whole; what follows the last one is a partial record in a cut head.
  if (complete && (field !== '' || rec.length)) endRecord();
  const width = Math.max(0, ...records.map((r) => r.length));
  const pad = (r) => Array.from({ length: width }, (_, j) => textCell(r[j] ?? ''));
  const [head = [], ...body] = records;
  return { head: pad(head), rows: body.slice(0, maxRows).map(pad), more: body.length > maxRows || !complete };
}
