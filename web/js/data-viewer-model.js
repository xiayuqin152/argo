// Read-only data viewer, pure part (FT41-02/03; tested in
// web/dev/test/data-viewer.test.mjs). data-viewer.js draws it.
//
// JSON: our own parser, not JSON.parse, so a number keeps its source text (a
// 19-digit ad id survives copy), duplicate keys stay visible, and a
// selection can be cut out of surrounding text. Text: log level of a line and
// the filter (substring + 「只看 ERROR / WARN」).

export const MAX_PARSE_BYTES = 2 * 1024 * 1024;
const MAX_DEPTH = 512;

// UTF-8 size of `s`, stopping once it passes `limit`.
export function utf8Bytes(s, limit = Infinity) {
  let n = 0;
  for (let i = 0; i < s.length && n <= limit; i++) {
    const c = s.charCodeAt(i);
    if (c < 0x80) n += 1;
    else if (c < 0x800) n += 2;
    else if (c >= 0xd800 && c < 0xdc00 && i + 1 < s.length) { n += 4; i++; }
    else n += 3;
  }
  return n;
}
const tooBig = (s) => s.length > MAX_PARSE_BYTES || (s.length * 3 > MAX_PARSE_BYTES && utf8Bytes(s, MAX_PARSE_BYTES) > MAX_PARSE_BYTES);

// ---------- parser ----------
// Nodes: {type:'object', entries:[[key, node]]} | {type:'array', items:[node]}
// | {type:'string', value} | {type:'number', raw} | {type:'boolean', value}
// | {type:'null'}.
// Failure is a return value (undefined, with p.err set), not an exception: a
// selection of log lines fails at thousands of starts, and throwing that
// often costs seconds.
const NUM = /-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?/y;
const isAlpha = (c) => c >= 97 && c <= 122;
const isNumCh = (c) => (c >= 48 && c <= 57) || c === 45 || c === 43 || c === 46 || c === 101 || c === 69;

// Terminal cells of one code point (xterm with unicode11: CJK and emoji 2).
function cells(cp) {
  if (cp < 0x300) return 1;
  if (cp < 0x370) return 0; // combining marks
  if (cp < 0x1100) return 1;
  return (cp <= 0x115f || (cp >= 0x2e80 && cp <= 0xa4cf && cp !== 0x303f) || (cp >= 0xac00 && cp <= 0xd7a3) || (cp >= 0xf900 && cp <= 0xfaff)
    || (cp >= 0xfe30 && cp <= 0xfe4f) || (cp >= 0xff00 && cp <= 0xff60) || (cp >= 0xffe0 && cp <= 0xffe6)
    || (cp >= 0x1f300 && cp <= 0x1f64f) || (cp >= 0x1f900 && cp <= 0x1f9ff) || (cp >= 0x20000 && cp <= 0x3fffd)) ? 2 : 1;
}
export function textWidth(s) { let w = 0; for (const ch of s) w += cells(ch.codePointAt(0)); return w; }

// Where the text continues after the line break (`\r?\n`) at i and up to
// `indent` spaces of the next line's indentation.
function afterBreak(s, i, indent) {
  let j = i + (s[i] === '\r' ? 2 : 1);
  for (let k = 0; k < indent && (s[j] === ' ' || s[j] === '\t'); k++) j++;
  return j;
}
const isBreak = (s, i) => s[i] === '\n' || (s[i] === '\r' && s[i + 1] === '\n');

class Parser {
  // wrap (extractJSON only): {indent, width()} — the continuation indent of
  // the value's first line and the widest line of the selection.
  constructor(s, at, wrap = null) { this.s = s; this.i = at; this.nodes = 0; this.err = ''; this.wrap = wrap; this.joins = 0; this.joinedLast = false; }
  fail(err = 'invalid') { this.err = err; return undefined; }
  ws() { const s = this.s; let i = this.i; for (let c = s.charCodeAt(i); c === 32 || c === 9 || c === 10 || c === 13; c = s.charCodeAt(++i)); this.i = i; }
  value(depth) {
    // Starts nested inside a too-deep value are about as deep: 'deep' ends the search.
    if (depth > MAX_DEPTH) return this.fail('deep');
    this.ws();
    this.nodes++;
    const s = this.s, i = this.i;
    const c = s[i];
    if (c === '{') return this.object(depth);
    if (c === '[') return this.array(depth);
    if (c === '"') {
      const v = this.string();
      if (v === undefined) return v;
      if (!this.joinedLast) return { type: 'string', value: v };
      this.joins++;
      return { type: 'string', value: v, joined: true };
    }
    if (!this.wrap) {
      if (c === 't') {
        if (s.startsWith('true', i)) { this.i = i + 4; return { type: 'boolean', value: true }; }
        return this.fail();
      }
      if (c === 'f') {
        if (s.startsWith('false', i)) { this.i = i + 5; return { type: 'boolean', value: false }; }
        return this.fail();
      }
      if (c === 'n') {
        if (s.startsWith('null', i)) { this.i = i + 4; return { type: 'null' }; }
        return this.fail();
      }
      const cc = s.charCodeAt(i);
      if (cc === 45 || (cc >= 48 && cc <= 57)) {
        NUM.lastIndex = i;
        const m = NUM.exec(s);
        if (m) { this.i = NUM.lastIndex; return { type: 'number', raw: m[0] }; }
      }
      return this.fail();
    }
    if (c === 't' || c === 'f' || c === 'n') {
      const word = this.token(isAlpha);
      if (word === 'true') return { type: 'boolean', value: true };
      if (word === 'false') return { type: 'boolean', value: false };
      if (word === 'null') return { type: 'null' };
      return this.fail();
    }
    const raw = this.token(isNumCh);
    NUM.lastIndex = 0;
    const m = NUM.exec(raw);
    if (!m || m[0].length !== raw.length) return this.fail();
    return { type: 'number', raw };
  }
  // The characters of a number or word from i; with `wrap` a line break and
  // its indent inside the token are dropped (a TUI wrapped mid-token).
  token(ok) {
    const s = this.s, start = this.i;
    let i = start;
    while (ok(s.charCodeAt(i))) i++;
    if (!this.wrap || i === start || !isBreak(s, i)) {
      this.i = i;
      return s.slice(start, i);
    }
    let out = s.slice(start, i);
    for (;;) {
      const next = afterBreak(s, i, Infinity);
      if (!ok(s.charCodeAt(next))) break;
      const seg = next;
      i = next + 1;
      while (ok(s.charCodeAt(i))) i++;
      out += s.slice(seg, i);
      if (!isBreak(s, i)) break;
    }
    this.i = i;
    return out;
  }
  object(depth) {
    this.i++;
    const entries = [];
    this.ws();
    if (this.s[this.i] === '}') { this.i++; return { type: 'object', entries }; }
    for (;;) {
      this.ws();
      if (this.s[this.i] !== '"') return this.fail();
      const k = this.string();
      if (k === undefined) return k;
      this.ws();
      if (this.s[this.i++] !== ':') return this.fail();
      const v = this.value(depth + 1);
      if (v === undefined) return v;
      entries.push([k, v]);
      this.ws();
      const c = this.s[this.i++];
      if (c === '}') return { type: 'object', entries };
      if (c !== ',') return this.fail();
    }
  }
  array(depth) {
    this.i++;
    const items = [];
    this.ws();
    if (this.s[this.i] === ']') { this.i++; return { type: 'array', items }; }
    for (;;) {
      const v = this.value(depth + 1);
      if (v === undefined) return v;
      items.push(v);
      this.ws();
      const c = this.s[this.i++];
      if (c === ']') return { type: 'array', items };
      if (c !== ',') return this.fail();
    }
  }
  string() {
    const s = this.s, a = this.i;
    let i = a + 1, esc = false, from = a + 1, parts = null, inEsc = 0;
    for (;; i++) {
      const c = s.charCodeAt(i);
      if (this.wrap && (c === 10 || c === 13) && isBreak(s, i)) {
        // BG59-01: a raw newline is never part of a JSON string, so this is a
        // TUI wrap. If the next character would not have fit on the line (the
        // widest line is the wrap width), the TUI broke mid-word: join as is.
        // If it would have fit, the TUI broke at a space it dropped: put one
        // back, unless a space is already on either side, the break is inside
        // an escape, or the line may break there without a space (measured:
        // Codex breaks after / and ? in a URL and between CJK characters).
        const next = afterBreak(s, i, this.wrap.indent);
        const prev = s.slice(s.lastIndexOf('\n', i - 1) + 1, i);
        const a1 = cells(prev.codePointAt(prev.length - (/[\udc00-\udfff]$/.test(prev) ? 2 : 1)) || 0), b1 = cells(s.codePointAt(next) || 0);
        const fits = textWidth(prev) < this.wrap.width(); // b1 is 1 below
        const sep = !inEsc && fits && a1 === 1 && b1 === 1 && !/[ /?!|\-–—]$/.test(prev) && s[next] !== ' ' ? ' ' : '';
        (parts ||= []).push(s.slice(from, i), sep);
        from = next; i = next - 1;
        continue;
      }
      if (Number.isNaN(c) || c < 0x20) { this.i = i; return this.fail(); }
      if (inEsc) { inEsc = c === 117 && inEsc === 1 ? 4 : inEsc - 1; continue; } // \uXXXX: four more
      if (c === 92) { esc = true; inEsc = 1; continue; }
      if (c === 34) break;
    }
    this.i = i + 1;
    this.joinedLast = !!parts;
    const body = parts ? parts.join('') + s.slice(from, i) : s.slice(a + 1, i);
    if (!esc) return body;
    try { return JSON.parse('"' + body + '"'); } catch { return this.fail(); }
  }
}

// The whole of `text` (whitespace around it allowed) as one JSON value, for a
// file (FT3-04). → {ok:true, root, nodes} | {ok:false, reason:'too-big'|'invalid'}.
export function parseJSON(text) {
  const s = String(text ?? '');
  if (tooBig(s)) return { ok: false, reason: 'too-big' };
  const p = new Parser(s, 0);
  const root = p.value(0);
  if (root === undefined) return { ok: false, reason: 'invalid' };
  p.ws();
  if (p.i !== s.length) return { ok: false, reason: 'invalid' };
  return { ok: true, root, nodes: p.nodes };
}

// The JSON object or array inside a terminal selection. Agent TUIs indent
// every line and hard-wrap a long line anywhere, inside strings and numbers
// too. Between tokens a line break is whitespace; inside a number or word it
// and its indent are dropped; inside a string it is joined by the width rule
// in Parser.string and the string is marked `joined`. Text before and after
// the value (a prompt, 「⏺」, a log prefix) is skipped: the longest
// object/array that parses wins.
// → {ok:true, root, nodes, trimmed, joined} | {ok:false, reason:'too-big'|'invalid'}.
export function extractJSON(text) {
  const s = String(text ?? '');
  if (tooBig(s)) return { ok: false, reason: 'too-big' };
  const recs = lineRecords(s);
  if (recs) return recs;
  let widest = -1;
  const width = () => {
    if (widest < 0) { widest = 0; for (const l of s.split('\n')) widest = Math.max(widest, textWidth(l.replace(/\r$/, ''))); }
    return widest;
  };
  const START = /[{[]/g;
  let best = null;
  let budget = 4 * s.length + 1024; // failed starts may re-scan; bound the work
  START.lastIndex = 0;
  for (let m = START.exec(s); m; m = START.exec(s)) {
    const line = s.lastIndexOf('\n', m.index - 1) + 1;
    const p = new Parser(s, m.index, { indent: /^[ \t]*/.exec(s.slice(line, m.index))[0].length, width });
    const root = p.value(0);
    if (root !== undefined) {
      if (!best || p.i - m.index > best.end - best.start) best = { root, nodes: p.nodes, joined: p.joins, start: m.index, end: p.i };
      START.lastIndex = p.i; // values nested in this one are shorter
      continue;
    }
    budget -= p.i - m.index + 1;
    if (budget < 0 || p.err === 'deep') break;
  }
  if (!best) return { ok: false, reason: 'invalid' };
  return { ok: true, root: best.root, nodes: best.nodes, joined: best.joined, trimmed: !!s.slice(0, best.start).trim() || !!s.slice(best.end).trim() };
}

// FT143-01: the first object or array in one log line that parses on its
// own (`resp={…} req={…}` → resp's), or null. Scalars are not offered.
export function firstJSON(line) {
  const s = String(line ?? '');
  if (tooBig(s)) return null;
  const START = /[{[]/g;
  for (let m = START.exec(s); m; m = START.exec(s)) {
    const p = new Parser(s, m.index);
    const v = p.value(0);
    if (v !== undefined) return v;
    if (p.err === 'deep') return null;
  }
  return null;
}

// FT114-02 / BG166-01: JSON Lines in a selection. CLI tool output puts a
// mark before its lines (measured: Claude 2.1.289 「⎿」+NBSP, Codex 0.163
// 「└」; 「│」 in boxes) and wraps or cuts long records, so the mark and the
// indent are dropped first. A record starts at a line beginning with { or [
// and may run over several lines (TUI wraps, Claude's pretty-printed
// output), joined by the string rules in Parser.string; it must end its line.
// One that does not parse is kept as an incomplete record when it is the
// first or the last one, so the others keep their numbers (record N is the
// Nth line of the file and of `jq -s '.[N-1]'`). Two or more complete
// records, with only blank lines between them; lines before and after
// (the command, 「+ 1 line」) are skipped.
const MARK = /^[ \t\u00a0]*(?:[⎿└├│┃╰]+[ \t\u00a0]*)?/;
function lineRecords(s) {
  const lines = s.split('\n').map((l) => l.replace(/\r$/, '').replace(MARK, ''));
  const opens = (l) => l[0] === '{' || l[0] === '[';
  if (lines.filter(opens).length < 2) return null;
  const t = lines.join('\n');
  const at = [];
  for (let k = 0, o = 0; k < lines.length; o += lines[k].length + 1, k++) at.push(o);
  let widest = 0;
  for (const l of lines) widest = Math.max(widest, textWidth(l));
  const items = [], incomplete = [];
  let first = -1, last = -1, gap = false, nodes = 0;
  for (let k = 0; k < lines.length;) {
    const l = lines[k];
    if (!l.trim()) { k++; continue; }
    if (!opens(l)) { if (items.length) gap = true; k++; continue; }
    if (gap) return null; // text between records
    const p = new Parser(t, at[k], { indent: 0, width: () => widest });
    const v = p.value(0);
    let e = k;
    while (e + 1 < lines.length && at[e + 1] < p.i) e++;
    const rest = v === undefined ? 'x' : t.slice(p.i, e + 1 < lines.length ? at[e + 1] : t.length).trim();
    if (first < 0) first = k;
    if (!rest) { items.push(v); nodes += p.nodes; last = e; k = e + 1; continue; }
    items.push({ type: 'bad', raw: l, incomplete: true }); incomplete.push(items.length);
    last = k; k++;
  }
  // Only the first and the last record may be cut; two complete ones at least.
  if (items.length - incomplete.length < 2 || incomplete.some((n) => n !== 1 && n !== items.length)) return null;
  const trimmed = lines.slice(0, first).some((l) => l.trim()) || lines.slice(last + 1).some((l) => l.trim());
  return { ok: true, root: { type: 'array', items, records: { partial: false } }, nodes: nodes + 1, joined: 0, trimmed, incomplete };
}

// FT114-02: the lines of a .jsonl file (or a text view switched to records).
// A line that does not parse stays as it is ({type:'bad', raw}); `partial`
// (a tail) makes jq paths count from the end. → {root, bad}.
export function parseRecords(lines, { partial = false } = {}) {
  const items = [];
  let bad = 0;
  for (const l of lines) {
    if (!l.trim()) continue;
    const r = parseJSON(l);
    if (r.ok) items.push(r.root); else { items.push({ type: 'bad', raw: l }); bad++; }
  }
  return { root: { type: 'array', items, records: { partial } }, bad };
}

// ---------- strings holding JSON (FT114-01) ----------
// A string whose trimmed value is braced or bracketed is offered as JSON; it
// is parsed only when the user opens it (innerJSON caches the result on the
// node), so search and children see it only after that.
export function looksJSON(n) {
  if (n?.type !== 'string') return false;
  const v = n.value.trim();
  return ((v[0] === '{' && v.endsWith('}')) || (v[0] === '[' && v.endsWith(']'))) && !tooBig(v);
}
export function innerJSON(n) {
  if (!looksJSON(n)) return null;
  if (n.inner === undefined) { const r = parseJSON(n.value); n.inner = r.ok ? r.root : null; }
  return n.inner;
}
// The container whose children a node shows: itself, or an opened string's JSON.
const kids = (n) => (n.type === 'object' || n.type === 'array' ? n : n.type === 'string' && n.inner ? n.inner : null);

// ---------- paths and values ----------
const IDENT = /^[A-Za-z_][A-Za-z0-9_]*$/;
const JQ_WORDS = new Set(['and', 'or', 'not', 'if', 'then', 'elif', 'else', 'end', 'as', 'def', 'reduce', 'foreach', 'try', 'catch', 'label', 'import', 'include', '__loc__']);

// Between segments: the path steps into a string's JSON.
export const FROMJSON = Object.freeze({ fromjson: true });

// jq path of the segments [key | index | FROMJSON] from the root:
// .data.ads[0].style_id, .value | fromjson | .style; keys jq can't take bare
// become ["a-b"].
export function jqPath(segs) {
  const parts = [[]];
  for (const k of segs) if (k === FROMJSON) parts.push([]); else parts.at(-1).push(k);
  if (parts.length > 1 && !parts.at(-1).length) return parts.slice(0, -1).map(plainPath).join(' | fromjson | ') + ' | fromjson';
  return parts.map(plainPath).join(' | fromjson | ');
}
function plainPath(segs) {
  let out = '';
  for (const k of segs) {
    if (typeof k === 'number') out += (out ? '' : '.') + `[${k}]`;
    else if (IDENT.test(k) && !JQ_WORDS.has(k)) out += '.' + k;
    else out += (out ? '' : '.') + `[${JSON.stringify(k)}]`;
  }
  return out || '.';
}

// The segments of a simple jq path (what jqPath writes, plus ."key"), or null.
export function parsePath(text) {
  const parts = String(text).split(/\s*\|\s*fromjson\s*(?:\||$)/);
  const segs = [];
  for (let i = 0; i < parts.length; i++) {
    const last = i === parts.length - 1;
    const p = last && i > 0 && !parts[i].trim() ? [] : plainSegs(parts[i]);
    if (!p) return null;
    segs.push(...p);
    if (!last) segs.push(FROMJSON);
  }
  return segs;
}
function plainSegs(text) {
  const s = String(text).trim();
  if (s === '.') return [];
  const re = /\.([A-Za-z_][A-Za-z0-9_]*)|\.?\[(\d+)\]|\.?\[("(?:[^"\\]|\\.)*")\]|\.("(?:[^"\\]|\\.)*")/y;
  const segs = [];
  let i = 0;
  while (i < s.length) {
    re.lastIndex = i;
    const m = re.exec(s);
    if (!m || (i === 0 && s[0] !== '.')) return null;
    if (m[1] !== undefined) segs.push(m[1]);
    else if (m[2] !== undefined) segs.push(Number(m[2]));
    else { try { segs.push(JSON.parse(m[3] ?? m[4])); } catch { return null; } }
    i = re.lastIndex;
  }
  return segs.length ? segs : null;
}

export const childCount = (n) => { const c = kids(n); return !c ? 0 : c.type === 'object' ? c.entries.length : c.items.length; };
export const childAt = (n, i) => { const c = kids(n); return c.type === 'object' ? c.entries[i][1] : c.items[i]; };
export const keyAt = (n, i) => { const c = kids(n); return c.type === 'object' ? c.entries[i][0] : i; };

// Child-index route (what the view walks) → jq segments.
export function segsOf(root, route) {
  const segs = [];
  let n = root;
  for (const i of route) { if (n.type === 'string') segs.push(FROMJSON); segs.push(keyAt(n, i)); n = childAt(n, i); }
  return segs;
}

// jq segments → child-index route; for a duplicate key the last one, as jq.
// A FROMJSON step opens the string (parses it) on the way.
export function routeOf(root, segs) {
  const route = [];
  let n = root, c = kids(root);
  for (const k of segs) {
    if (k === FROMJSON) { c = n.type === 'string' ? innerJSON(n) : null; if (!c) return null; continue; }
    let i = -1;
    if (typeof k === 'number') { if (c?.type === 'array' && k < c.items.length) i = k; }
    else if (c?.type === 'object') { for (let j = c.entries.length - 1; j >= 0; j--) if (c.entries[j][0] === k) { i = j; break; } }
    if (i < 0) return null;
    route.push(i);
    n = c.type === 'object' ? c.entries[i][1] : c.items[i];
    c = n.type === 'object' || n.type === 'array' ? n : null;
  }
  return route;
}

// The path of the node at `route` as shown in the node menu and as copied.
// For records the copy is a jq -s command (shell-quoted): record 3 is
// .[2], or counted from the end for a file's tail.
export function pathText(root, route) {
  const segs = segsOf(root, route);
  if (!root.records) { const p = jqPath(segs); return { show: p, copy: p }; }
  if (!route.length) return { show: `全部 ${root.items.length} 条`, copy: "jq -s '.'" };
  const [i, ...rest] = segs;
  const at = root.records.partial ? i - root.items.length : i;
  const tail = rest.length ? jqPath(rest) : '';
  return { show: `第 ${i + 1} 条${tail ? ' ' + tail : ''}`, copy: `jq -s '${jqPath([at, ...rest]).replace(/'/g, "'\\''")}'` };
}

// Pretty JSON of a node with numbers as written.
export function toJSONText(n, indent = '') {
  if (n.type === 'string') return JSON.stringify(n.value);
  if (n.type === 'bad') return JSON.stringify(n.raw);
  if (n.type === 'number') return n.raw;
  if (n.type === 'boolean') return String(n.value);
  if (n.type === 'null') return 'null';
  const inner = indent + '  ';
  if (n.type === 'array') return n.items.length ? `[\n${n.items.map((c) => inner + toJSONText(c, inner)).join(',\n')}\n${indent}]` : '[]';
  return n.entries.length ? `{\n${n.entries.map(([k, c]) => `${inner}${JSON.stringify(k)}: ${toJSONText(c, inner)}`).join(',\n')}\n${indent}}` : '{}';
}

// One line of JSON (a record in JSON Lines).
const compactJSON = (n) => (n.type === 'bad' ? n.raw : n.type === 'array' ? `[${n.items.map(compactJSON).join(',')}]`
  : n.type === 'object' ? `{${n.entries.map(([k, c]) => JSON.stringify(k) + ':' + compactJSON(c)).join(',')}}` : toJSONText(n));

// What 「复制值」 copies: a string without its quotes, a line that did not
// parse as it is, records as JSON Lines, anything else as JSON.
export const valueText = (n) => (n.type === 'string' ? n.value : n.type === 'bad' ? n.raw : n.records ? n.items.map(compactJSON).join('\n') : toJSONText(n));

// Routes of keys containing `query` (case-insensitive), in document order;
// a query starting with "." is a jq path instead. → {routes, more}.
export function findKeys(root, query, limit = 1000) {
  const q = String(query).trim();
  if (!q) return { routes: [], more: false };
  if (q[0] === '.') {
    const segs = parsePath(q);
    const route = segs && routeOf(root, segs);
    return { routes: route ? [route] : [], more: false, path: true };
  }
  const lq = q.toLowerCase();
  const routes = [];
  const c0 = kids(root);
  if (!c0) return { routes, more: false };
  // Preorder over child slots: a key's row comes before its descendants'
  // and before its next sibling's.
  const containers = [c0], indices = [0], path = [];
  while (containers.length) {
    const top = containers.length - 1;
    const c = containers[top];
    const i = indices[top];
    if (c.type === 'object') {
      if (i >= c.entries.length) { containers.pop(); indices.pop(); path.pop(); continue; }
      indices[top] = i + 1;
      const entry = c.entries[i];
      if (entry[0].toLowerCase().includes(lq)) {
        if (routes.length >= limit) return { routes, more: true };
        const hit = path.slice();
        hit.push(i);
        routes.push(hit);
      }
      const child = kids(entry[1]);
      if (child) { path.push(i); containers.push(child); indices.push(0); }
    } else {
      if (i >= c.items.length) { containers.pop(); indices.pop(); path.pop(); continue; }
      indices[top] = i + 1;
      const child = kids(c.items[i]);
      if (child) { path.push(i); containers.push(child); indices.push(0); }
    }
  }
  return { routes, more: false };
}

// ---------- text / log ----------
const LEVELS = ['debug', 'info', 'warn', 'error'];
const WORD_SEV = Object.assign(Object.create(null), {
  FATAL: 3, PANIC: 3, CRITICAL: 3, CRIT: 3, ERROR: 3, ERR: 3, SEVERE: 3,
  WARNING: 2, WARN: 2, INFO: 1, NOTICE: 1, DEBUG: 0, TRACE: 0,
});
const UPPER = /\b(FATAL|PANIC|CRITICAL|CRIT|ERROR|ERR|SEVERE|WARNING|WARN|INFO|NOTICE|DEBUG|TRACE)\b/g;
// "Error 2026-11-06 …", "123:Warn …" (grep -n), "2026-11-06 12:00:01 Info …"
const LEAD = /^\s*(?:\d+[:-])?\s*(?:[\[(]?[\d][\d\-/:.,TZ+ ]*[\])]?\s+)?(Fatal|Panic|Error|Warning|Warn|Info|Debug|Trace)\b/;
const KEYED = /\b(?:level|severity|lvl)"?\s*[=:]\s*"?([A-Za-z]+)|\[(fatal|error|err|warning|warn|info|debug|trace)\]/gi;
const GLOG = /^\s*(?:\d+[:-])?([EWFI])\d{4} \d\d:\d\d/;
const GLOG_SEV = Object.assign(Object.create(null), { E: 3, F: 3, W: 2, I: 1 });

// The most severe level a line names: 'error' | 'warn' | 'info' | 'debug' | ''.
// Upper-case words count anywhere; "Error"-style words only at the line start
// (after a grep line number or a timestamp); level=… / "level":"…" / [error]
// and glog's E1106 prefix in any case.
export function logLevel(line) {
  if (!line) return '';
  let best = -1, m;
  UPPER.lastIndex = 0;
  while ((m = UPPER.exec(line))) {
    const s = WORD_SEV[m[1]];
    if (s > best) { if (s === 3) return 'error'; best = s; }
  }
  const lead = LEAD.exec(line);
  if (lead) {
    const s = WORD_SEV[lead[1].toUpperCase()];
    if (s > best) { if (s === 3) return 'error'; best = s; }
  }
  if (line.includes('=') || line.includes(':') || line.includes('[')) {
    KEYED.lastIndex = 0;
    while ((m = KEYED.exec(line))) {
      const s = WORD_SEV[(m[1] || m[2]).toUpperCase()];
      if (s > best) { if (s === 3) return 'error'; best = s; }
    }
  }
  const g = GLOG.exec(line);
  if (g) {
    const s = GLOG_SEV[g[1]];
    if (s > best) best = s;
  }
  return best < 0 ? '' : LEVELS[best];
}

export const splitLines = (text) => String(text ?? '').split('\n').map((l) => (l.endsWith('\r') ? l.slice(0, -1) : l));

// Indices of `lines` that pass: contain `query` (case-insensitive) and, with
// error/warn on, are of one of those levels. `levels[i]` = logLevel(lines[i]).
// FT145-02: how the shown lines were picked, for a copy or a send: '' when
// nothing filters them, else 「共 N 行，已按 ERROR 与「q」过滤出 M 行」.
export function filterNote(total, shown, { query = '', error = false, warn = false } = {}) {
  const q = query.trim();
  const parts = [[error && 'ERROR', warn && 'WARN'].filter(Boolean).join(' / '), q && `「${q}」`].filter(Boolean);
  // Spaces set off ERROR/WARN, not the corner brackets.
  return parts.length ? `共 ${total} 行，已按 ${parts.join(' 与 ')} 过滤出 ${shown} 行`.replace(/ 「/g, '「').replace(/」 /g, '」') : '';
}

export function filterLines(lines, levels, { query = '', error = false, warn = false, lower = null } = {}) {
  const q = query.toLowerCase();
  const out = [];
  for (let i = 0; i < lines.length; i++) {
    if ((error || warn) && !((error && levels[i] === 'error') || (warn && levels[i] === 'warn'))) continue;
    if (q && !(lower ? lower[i] : lines[i].toLowerCase()).includes(q)) continue;
    out.push(i);
  }
  return out;
}
