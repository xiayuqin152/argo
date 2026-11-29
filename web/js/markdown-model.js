// Safe Markdown subset for read-only Agent text: the 「本轮回答」 layer
// (FT2-01) and the read-only session page (sessions_ux S1, which defined it;
// moved here unchanged so both share one parser). Callers build text nodes
// from these tokens and never inject HTML from a transcript.
import './path-tokens.js';

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^\s`]*)/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const RULE = /^ {0,3}([-*_])(\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}>\s?(.*)$/;
const TABLE_RULE = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/;

const tableCells = (line, options) => {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  return s.split(/(?<!\\)\|/).map((c) => parseInline(c.trim().replace(/\\\|/g, '|'), options));
};

// parseMarkdown returns blocks: code {lang,text}, heading {level,inline},
// para {inline}, list {ordered,items:[inline]}, quote {blocks}, table
// {head,rows,source} (source: its original lines, FT41-01), rule. Unknown
// syntax stays text.
//
// options (file previews only; a transcript keeps the safe defaults):
//   relativeLinks: a [text](docs/a.md) destination is kept as a relative link
//                  node the file viewer resolves inside the workspace;
//   images:        ![alt](img/a.png) becomes an image node, never a link;
//   safeURL:       an optional filter for remote image/link destinations.
export function parseMarkdown(text, options = {}) {
  const lines = String(text || '').replace(/\r\n?/g, '\n').split('\n');
  const blocks = [];
  let para = [];
  const flush = () => {
    if (para.length) blocks.push({ type: 'para', inline: parseInline(para.join('\n'), options) });
    para = [];
  };
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const fence = FENCE.exec(line);
    if (fence) {
      flush();
      const mark = fence[1];
      const body = [];
      i++;
      while (i < lines.length && !lines[i].trimStart().startsWith(mark[0].repeat(mark.length))) body.push(lines[i++]);
      blocks.push({ type: 'code', lang: fence[2] || '', text: body.join('\n') });
      continue;
    }
    if (!line.trim()) { flush(); continue; }
    const heading = HEADING.exec(line);
    if (heading) { flush(); blocks.push({ type: 'heading', level: heading[1].length, inline: parseInline(heading[2], options) }); continue; }
    if (RULE.test(line)) { flush(); blocks.push({ type: 'rule' }); continue; }
    if (QUOTE.test(line)) {
      flush();
      const body = [];
      while (i < lines.length && QUOTE.test(lines[i])) body.push(QUOTE.exec(lines[i++])[1]);
      i--;
      blocks.push({ type: 'quote', blocks: parseMarkdown(body.join('\n'), options) });
      continue;
    }
    if (line.includes('|') && i + 1 < lines.length && TABLE_RULE.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      flush();
      const start = i;
      const head = tableCells(line, options);
      const rows = [];
      i += 2;
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) rows.push(tableCells(lines[i++], options));
      i--;
      blocks.push({ type: 'table', head, rows, source: lines.slice(start, i + 1).join('\n') });
      continue;
    }
    const item = ITEM.exec(line);
    if (item && !(para.length && /^\d/.test(item[2]))) {
      flush();
      const ordered = /^\d/.test(item[2]);
      const items = [];
      let cur = [item[3]];
      i++;
      for (; i < lines.length; i++) {
        const next = ITEM.exec(lines[i]);
        if (next && next[1].length <= item[1].length) {
          if (/^\d/.test(next[2]) !== ordered) break; // the other kind of list starts
          items.push(cur);
          cur = [next[3]];
        } else if (next || (lines[i].trim() && /^\s{2,}/.test(lines[i]))) {
          cur.push(lines[i].trim()); // a nested item or a continuation line stays in this item
        } else break;
      }
      i--;
      items.push(cur);
      blocks.push({ type: 'list', ordered, start: ordered ? parseInt(item[2], 10) : 1, items: items.map((p) => parseInline(p.join('\n'), options)) });
      continue;
    }
    para.push(line);
  }
  flush();
  return blocks;
}

// safeHref accepts http(s) links only: a transcript must not be able to put a
// javascript: or file: link into the page.
export function safeHref(url) {
  try {
    const u = new URL(url);
    return u.protocol === 'http:' || u.protocol === 'https:' ? u.href : '';
  } catch { return ''; }
}

// relativeDest is a document destination a file preview may resolve itself:
// no scheme (javascript:, data:, file:), no protocol-relative //host, no
// control characters, at most 2 KiB.
export function relativeDest(dest) {
  const s = String(dest || '');
  if (!s || s.length > 2048 || /[\x00-\x1f]/.test(s)) return '';
  if (/^[a-z][\w+.-]*:/i.test(s)) {
    const file = globalThis.loomPathTokens.codePath(s);
    if (!file || /^[a-z][\w+.-]*:/i.test(file.path)) return '';
  }
  if (s.startsWith('//')) return '';
  return s;
}

// Read a Markdown destination without treating an escaped ')' as its end.
// Angle brackets preserve spaces; backslash escapes also preserve a space
// or punctuation in a bare destination. No HTML or URI scheme is enabled.
function markdownLink(text) {
  const label = /^\[((?:\\.|[^\]\\\n])*)\]\([ \t]*/.exec(text);
  if (!label) return null;
  let i = label[0].length, destination = '', depth = 0;
  const angle = text[i] === '<';
  if (angle) i++;
  for (; i < text.length; i++) {
    const c = text[i];
    if (c === '\n' || c === '\r') return null;
    if (c === '\\' && /[ !"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~]/.test(text[i + 1] || '')) { destination += text[++i]; continue; }
    if (angle && c === '>') { i++; break; }
    if (!angle) {
      if (c === '(') depth++;
      if (c === ')') { if (!depth) break; depth--; }
      if (/\s/.test(c)) break;
    }
    destination += c;
  }
  while (/[ \t]/.test(text[i] || '') && i < text.length) i++;
  if (text[i] !== ')' || !destination) return null;
  return { label: label[1], destination, length: i + 1 };
}

// parseInline: text, code, strong, em, link, and (file previews only) image
// nodes. A marker without its closing half is text.
export function parseInline(text, options = {}) {
  const s = String(text || '');
  const out = [];
  let buf = '';
  const push = (node) => { if (buf) out.push({ type: 'text', text: buf }); buf = ''; out.push(node); };
  for (let i = 0; i < s.length;) {
    const c = s[i];
    if (c === '\\' && i + 1 < s.length && /[\\`*_[\]()#|>-]/.test(s[i + 1])) { buf += s[i + 1]; i += 2; continue; }
    if (c === '`') {
      let n = 1;
      while (s[i + n] === '`') n++;
      const tick = '`'.repeat(n);
      const end = s.indexOf(tick, i + n);
      if (end > i + n - 1) { push({ type: 'code', text: s.slice(i + n, end).replace(/^ (.*) $/, '$1') }); i = end + n; continue; }
      buf += tick; i += n; continue;
    }
    if (c === '!' && s[i + 1] === '[' && options.images) {
      const m = markdownLink(s.slice(i + 1));
      const src = m && relativeDest(m.destination);
      if (src) { push({ type: 'image', alt: m.label, src }); i += m.length + 1; continue; }
    }
    if (c === '*' && s[i + 1] === '*') {
      const end = s.indexOf('**', i + 2);
      if (end > i + 2) { push({ type: 'strong', children: parseInline(s.slice(i + 2, end), options) }); i = end + 2; continue; }
    } else if (c === '*' && s[i + 1] && s[i + 1] !== ' ') {
      const end = s.indexOf('*', i + 1);
      if (end > i + 1 && s[end - 1] !== ' ') { push({ type: 'em', children: parseInline(s.slice(i + 1, end), options) }); i = end + 1; continue; }
    }
    if (c === '[') {
      const m = markdownLink(s.slice(i));
      if (m?.label) {
        const href = safeHref(m.destination);
        const relative = href ? '' : (options.relativeLinks ? relativeDest(m.destination) : '');
        if (href || relative) { push({ type: 'link', href: href || relative, relative: !!relative, children: parseInline(m.label, options) }); i += m.length; continue; }
      }
    }
    if (c === 'h' && (s.startsWith('http://', i) || s.startsWith('https://', i)) && (i === 0 || /[\s(（:：,，]/.test(s[i - 1]))) {
      const m = /^https?:\/\/[^\s<>"'`）)，。]+/.exec(s.slice(i));
      const href = m && safeHref(m[0].replace(/[.,;:!?]+$/, ''));
      if (href) { const raw = m[0].replace(/[.,;:!?]+$/, ''); push({ type: 'link', href, children: [{ type: 'text', text: raw }] }); i += raw.length; continue; }
    }
    buf += c;
    i++;
  }
  if (buf) out.push({ type: 'text', text: buf });
  return out;
}

// ---------- file previews: frontmatter and heading anchors ----------

const FRONTMATTER = /^(---|\+\+\+)[ \t]*\r?\n([\s\S]*?)\r?\n\1[ \t]*(?:\r?\n|$)/;

// extractFrontmatter splits a document's leading YAML/TOML frontmatter from
// its body. No frontmatter returns data:null and the text unchanged.
export function extractFrontmatter(text) {
  const raw = String(text || '');
  const m = FRONTMATTER.exec(raw);
  if (!m) return { data: null, body: raw };
  return { data: m[2], body: raw.slice(m[0].length) };
}

// frontmatterRows reads the simple key: value (and "- item") shape a document
// header uses; anything else is ignored rather than shown as body text.
export function frontmatterRows(raw) {
  const rows = [];
  for (const line of String(raw || '').split('\n')) {
    if (!line.trim() || /^\s*#/.test(line)) continue;
    const kv = /^([^\s:#][^:]*):\s*(.*)$/.exec(line);
    if (kv) { rows.push({ key: kv[1].trim(), value: kv[2].trim() }); continue; }
    const item = /^\s*-\s+(.*)$/.exec(line);
    if (item && rows.length) rows[rows.length - 1].value += (rows[rows.length - 1].value ? '、' : '') + item[1].trim();
  }
  return rows;
}

// headingSlug is the link target of a heading: lowercase words, spaces as
// dashes, punctuation dropped, Unicode letters kept (AGENTS.md → agentsmd).
export function headingSlug(text) {
  const plain = String(text || '').replace(/`/g, '');
  return plain.trim().toLowerCase()
    .replace(/[*_~]/g, '')
    .replace(/[^\p{L}\p{N}\s-]/gu, '')
    .replace(/\s+/g, '-')
    .replace(/-+/g, '-')
    .replace(/^-|-$/g, '');
}
