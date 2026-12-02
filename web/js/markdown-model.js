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
const ESCAPABLE = /[\\`*_[\]()#|>-]/;
const DEST_ESCAPABLE = /[ !"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~]/;
const URL_BEFORE = /[\s(（:：,，]/;
const BARE_URL = /https?:\/\/[^\s<>"'`）)，。]+/y;
const TRAILING_PUNCT = /[.,;:!?]+$/;
const INLINE_TRIGGER = /[\\`*\[]|https?:\/\//g;
const INLINE_TRIGGER_IMG = /[\\`*\[]|!\[|https?:\/\//g;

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
  const raw = String(text || '');
  const lines = (raw.includes('\r') ? raw.replace(/\r\n?/g, '\n') : raw).split('\n');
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
      while (i < lines.length && !lines[i].trimStart().startsWith(mark)) body.push(lines[i++]);
      blocks.push({ type: 'code', lang: fence[2] || '', text: body.join('\n') });
      continue;
    }
    if (!line.trim()) { flush(); continue; }
    const heading = HEADING.exec(line);
    if (heading) { flush(); blocks.push({ type: 'heading', level: heading[1].length, inline: parseInline(heading[2], options) }); continue; }
    if (RULE.test(line)) { flush(); blocks.push({ type: 'rule' }); continue; }
    let quote = QUOTE.exec(line);
    if (quote) {
      flush();
      const body = [quote[1]];
      i++;
      while (i < lines.length && (quote = QUOTE.exec(lines[i]))) { body.push(quote[1]); i++; }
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
function scanMarkdownLink(s, start) {
  const n = s.length;
  let j = start + 1;
  while (j < n) {
    const c = s[j];
    if (c === ']') break;
    if (c === '\n') return { failUntil: j };
    if (c === '\\') {
      if (j + 1 >= n) return { failUntil: j };
      const cc = s.charCodeAt(j + 1);
      if (cc === 10 || cc === 13 || cc === 0x2028 || cc === 0x2029) return { failUntil: j };
      j += 2;
      continue;
    }
    j++;
  }
  if (j >= n) return { failUntil: n };
  const closeBracket = j;
  if (s[closeBracket + 1] !== '(') return { failUntil: closeBracket };
  let i = closeBracket + 2;
  while (i < n && (s[i] === ' ' || s[i] === '\t')) i++;
  const angle = s[i] === '<';
  if (angle) i++;
  let destination = '';
  let segStart = i;
  let depth = 0;
  for (; i < n; i++) {
    const c = s[i];
    if (c === '\n' || c === '\r') return { failUntil: closeBracket };
    if (c === '\\' && i + 1 < n && DEST_ESCAPABLE.test(s[i + 1])) {
      if (i > segStart) destination += s.slice(segStart, i);
      destination += s[++i];
      segStart = i + 1;
      continue;
    }
    if (angle && c === '>') {
      if (i > segStart) destination += s.slice(segStart, i);
      segStart = ++i;
      break;
    }
    if (!angle) {
      if (c === '(') depth++;
      if (c === ')') {
        if (!depth) {
          if (i > segStart) destination += s.slice(segStart, i);
          segStart = i;
          break;
        }
        depth--;
      }
      if (/\s/.test(c)) {
        if (i > segStart) destination += s.slice(segStart, i);
        segStart = i;
        break;
      }
    }
  }
  if (i > segStart) destination += s.slice(segStart, i);
  while (i < n && (s[i] === ' ' || s[i] === '\t')) i++;
  if (s[i] !== ')' || !destination) return { failUntil: closeBracket };
  return { from: start, closeBracket, destination, end: i + 1 };
}

// parseInline: text, code, strong, em, link, and (file previews only) image
// nodes. A marker without its closing half is text.
export function parseInline(text, options = {}) {
  const s = String(text || '');
  const n = s.length;
  if (!n) return [];
  const out = [];
  let buf = '';
  let textStart = 0;
  const flushText = (end) => {
    if (end > textStart) {
      const slice = textStart === 0 && end === n ? s : s.slice(textStart, end);
      buf = buf ? buf + slice : slice;
    }
    textStart = end;
  };
  const push = (node, at) => {
    flushText(at);
    if (buf) { out.push({ type: 'text', text: buf }); buf = ''; }
    out.push(node);
  };
  const trigger = options.images ? INLINE_TRIGGER_IMG : INLINE_TRIGGER;
  let maxTickMiss = Infinity;
  let noDoubleStar = false;
  let badBracketEnd = -1;
  let linkSpan = null;
  let rejectedLinkClose = -1;
  let rejectedImgClose = -1;
  const getLinkSpan = (pos) => {
    if (pos < badBracketEnd) return null;
    if (linkSpan && pos >= linkSpan.from && pos < linkSpan.closeBracket) return linkSpan;
    const m = scanMarkdownLink(s, pos);
    if (m.failUntil !== undefined) {
      if (m.failUntil > badBracketEnd) badBracketEnd = m.failUntil;
      return null;
    }
    return linkSpan = m;
  };
  let i = 0;
  while (i < n) {
    trigger.lastIndex = i;
    const hit = trigger.exec(s);
    if (!hit) break;
    i = hit.index;
    const c = s[i];
    if (c === '\\') {
      if (i + 1 < n && ESCAPABLE.test(s[i + 1])) {
        flushText(i);
        buf += s[i + 1];
        i += 2;
        textStart = i;
        continue;
      }
      i++;
      continue;
    }
    if (c === '`') {
      let len = 1;
      while (i + len < n && s[i + len] === '`') len++;
      if (len < maxTickMiss) {
        const tick = len === 1 ? '`' : '`'.repeat(len);
        const end = s.indexOf(tick, i + len);
        if (end !== -1) {
          push({ type: 'code', text: s.slice(i + len, end).replace(/^ (.*) $/, '$1') }, i);
          i = textStart = end + len;
          continue;
        }
        maxTickMiss = len;
      }
      i += len;
      continue;
    }
    if (c === '!' && i + 1 < n && s[i + 1] === '[' && options.images) {
      const pos = i + 1;
      if (pos >= rejectedImgClose) {
        const m = getLinkSpan(pos);
        if (m) {
          const src = relativeDest(m.destination);
          if (src) {
            push({ type: 'image', alt: s.slice(pos + 1, m.closeBracket), src }, i);
            i = textStart = m.end;
            continue;
          }
          if (m.closeBracket > rejectedImgClose) rejectedImgClose = m.closeBracket;
        }
      }
      i++;
      continue;
    }
    if (c === '*') {
      if (s[i + 1] === '*') {
        if (!noDoubleStar) {
          const end = s.indexOf('**', i + 2);
          if (end > i + 2) {
            push({ type: 'strong', children: parseInline(s.slice(i + 2, end), options) }, i);
            i = textStart = end + 2;
            continue;
          }
          if (end === -1) noDoubleStar = true;
        }
      } else if (i + 1 < n && s[i + 1] !== ' ') {
        const end = s.indexOf('*', i + 1);
        if (end > i + 1 && s[end - 1] !== ' ') {
          push({ type: 'em', children: parseInline(s.slice(i + 1, end), options) }, i);
          i = textStart = end + 1;
          continue;
        }
      }
      i++;
      continue;
    }
    if (c === '[') {
      if (i >= rejectedLinkClose) {
        const m = getLinkSpan(i);
        if (m && m.closeBracket > i + 1) {
          const href = safeHref(m.destination);
          const relative = href ? '' : (options.relativeLinks ? relativeDest(m.destination) : '');
          if (href || relative) {
            push({ type: 'link', href: href || relative, relative: !!relative, children: parseInline(s.slice(i + 1, m.closeBracket), options) }, i);
            i = textStart = m.end;
            continue;
          }
          if (m.closeBracket > rejectedLinkClose) rejectedLinkClose = m.closeBracket;
        }
      }
      i++;
      continue;
    }
    if (c === 'h' && (i === 0 || URL_BEFORE.test(s[i - 1]))) {
      BARE_URL.lastIndex = i;
      const m = BARE_URL.exec(s);
      if (m) {
        const raw = m[0].replace(TRAILING_PUNCT, '');
        const href = safeHref(raw);
        if (href) {
          push({ type: 'link', href, children: [{ type: 'text', text: raw }] }, i);
          i = textStart = i + raw.length;
          continue;
        }
      }
    }
    i++;
  }
  flushText(n);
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
