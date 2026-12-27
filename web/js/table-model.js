// Pure rules of the read-only table view (FT41-01 answer tables, FT3-04
// csv/tsv previews): cell text, TSV, number columns, sorting, and the CSV
// reader. A table is {head: cells, rows: cells[]}, a cell being inline nodes
// as markdown-model.js parses them ([{type:'text', text}] for plain text).

// cellText is a cell's visible text, formatting dropped.
export const cellText = (nodes) => (nodes || []).map((n) => (n?.type === 'br' ? '\n' : n?.children ? cellText(n.children) : n?.text || '')).join('');

const cellHasBr = (nodes) => Array.isArray(nodes) && nodes.some((n) => n && (n.type === 'br' || (n.children && cellHasBr(n.children))));

// tableTSV is the table as tab-separated text, the shape a spreadsheet
// (online sheets, Excel) pastes into cells. A tab or line break in a cell
// becomes a space, else it would split the cell.
// A cell starting with = + - @ is a formula to the spreadsheet (a log's
// =HYPERLINK(...) would run): it gets a leading ' so it pastes as text
// (BG50-02). A plain signed number (-0.5, +3.2%) or a placeholder (-)
// stays as it is.
export function safeTSVCell(v) {
  return /^[=+\-@]/.test(v) && !NUMBER.test(v.trim()) && !EMPTY.test(v.trim()) ? "'" + v : v;
}

export function tableTSV(t, rows = t.rows) {
  const line = (cells) => cells.map((c) => safeTSVCell(cellText(c).replace(/[\t\r\n]+/g, ' '))).join('\t');
  return [line(t.head), ...rows.map(line)].join('\n');
}

// A placeholder (—, -, N/A) is an empty cell for typing and sorting.
const EMPTY = /^(?:|[-—–]|n\/?a|null)$/i;
const NUMBER = /^[+\-−]?(?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d+)?[ \t]*(%|‰|pp|bp|[kmgt]i?b?|ns|us|µs|ms|s|min|h|万|亿|倍|x)?$/i;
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
    let hasFilled = false;
    for (let r = 0; r < t.rows.length; r++) {
      const cell = t.rows[r]?.[i];
      if (cellHasBr(cell)) return false;
      const v = value(cell);
      if (EMPTY.test(v)) continue;
      if (!NUMBER.test(v)) return false;
      hasFilled = true;
    }
    return hasFilled;
  });
}

const zhCollator = new Intl.Collator('zh');

// sortRows orders the rows by column col (dir 1 or -1); empty cells go last
// either way. The table itself is not changed.
// A number column sorts by value once its units are converted (850 ms
// before 1.2 s); when they are of different kinds it sorts as text.
export function sortRows(t, col, dir) {
  const inBounds = col >= 0 && col < t.head.length;
  const nRows = t.rows.length;
  const entries = new Array(nRows);
  let allNumeric = inBounds;
  let hasFilled = false;
  let singleDim = null;
  for (let i = 0; i < nRows; i++) {
    const r = t.rows[i];
    const cell = r?.[col];
    if (allNumeric && cellHasBr(cell)) allNumeric = false;
    const v = value(cell);
    const empty = EMPTY.test(v);
    let n = 0;
    if (!empty) {
      hasFilled = true;
      if (allNumeric) {
        const m = NUMBER.exec(v);
        if (!m) {
          allNumeric = false;
        } else {
          const unit = (m[1] || '').toLowerCase();
          const [dim, factor] = UNITS[unit] || [unit, 1];
          if (singleDim === null) singleDim = dim;
          else if (singleDim !== dim) allNumeric = false;
          if (allNumeric) n = toNumber(v) * factor;
        }
      }
    }
    entries[i] = { r, i, v, empty, n };
  }
  const byValue = hasFilled && allNumeric;
  entries.sort((a, b) => {
    if (a.empty || b.empty) return a.empty === b.empty ? a.i - b.i : a.empty ? 1 : -1;
    const c = byValue ? a.n - b.n : zhCollator.compare(a.v, b.v);
    return c * dir || a.i - b.i;
  });
  const out = new Array(nRows);
  for (let i = 0; i < nRows; i++) out[i] = entries[i].r;
  return out;
}

// ---------- CSV / TSV (FT3-04) ----------

const textCell = (text) => [{ type: 'text', text }];

// parseCSV reads RFC 4180 records (quoted fields with "" and line breaks,
// CRLF or LF) separated by sep. complete=false means text is a head cut from
// a longer file: what follows its last line break is dropped. The first
// record is the header; at most maxRows rows follow, more says some did not.
export function parseCSV(text, { sep = ',', complete = true, maxRows = 500 } = {}) {
  const records = [];
  let rec = [], field = '', quoted = false, i = 0, moreFromLimit = false;
  const s = String(text || '');
  const limit = Number.isFinite(maxRows) ? Math.max(0, maxRows) + 1 : Infinity;
  const endField = () => { rec.push(field); field = ''; };
  const endRecord = () => { endField(); records.push(rec); rec = []; };
  while (i < s.length) {
    if (quoted) {
      const q = s.indexOf('"', i);
      if (q < 0) { field += s.slice(i); i = s.length; break; }
      if (q > i) field += s.slice(i, q);
      if (s[q + 1] === '"') { field += '"'; i = q + 2; continue; }
      quoted = false; i = q + 1; continue;
    }
    const c = s[i];
    if (c === '"' && field === '') { quoted = true; i++; continue; }
    if (c === sep) { endField(); i++; continue; }
    if (c === '\n' || c === '\r') {
      endRecord();
      i += c === '\r' && s[i + 1] === '\n' ? 2 : 1;
      if (records.length >= limit) {
        if (!complete) break;
        if (i < s.length) {
          moreFromLimit = !(s[i] === '"' && (i + 1 === s.length || (s[i + 1] === '"' && i + 2 === s.length)));
        }
        field = ''; rec = [];
        break;
      }
      continue;
    }
    field += c; i++;
  }
  // A record ends at a line break outside quotes, so every ended record is
  // whole; what follows the last one is a partial record in a cut head.
  if (complete && records.length < limit && (field !== '' || rec.length)) endRecord();
  let width = 0;
  for (let k = 0; k < records.length; k++) {
    if (records[k].length > width) width = records[k].length;
  }
  const pad = (r) => Array.from({ length: width }, (_, j) => textCell(r[j] ?? ''));
  const head = records.length ? records[0] : [];
  const bodyLen = Math.max(0, Math.min(records.length - 1, maxRows));
  const outRows = new Array(bodyLen);
  for (let k = 0; k < bodyLen; k++) outRows[k] = pad(records[k + 1]);
  return { head: pad(head), rows: outRows, more: moreFromLimit || records.length - 1 > maxRows || !complete };
}
