// Pure helpers of the read-only session page (sessions_ux S1/S9/S2), kept
// apart from the pane so node can test them. The Markdown here is a small,
// safe subset: the page builds text nodes from these tokens and never
// injects HTML from a transcript.

// FOLD_LINES: a longer message starts folded with an 「展开」 button.
export const FOLD_LINES = 40;

export function lineCount(text) {
  if (!text) return 0;
  const s = String(text);
  let n = 1;
  for (let i = s.indexOf('\n'); i >= 0; i = s.indexOf('\n', i + 1)) n++;
  return n;
}

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^\s`]*)/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const RULE = /^ {0,3}([-*_])(\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}>\s?(.*)$/;
const TABLE_RULE = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/;
const ESCAPABLE = /[\\`*_[\]()#|>-]/;
const URL_BEFORE = /[\s(（:：,，]/;
const BARE_URL = /https?:\/\/[^\s<>"'`）)，。]+/y;
const TRAILING_PUNCT = /[.,;:!?]+$/;
const INLINE_TRIGGER = /[\\`*\[]|https?:\/\//g;

const tableCells = (line) => {
  let s = line.trim();
  if (s.startsWith('|')) s = s.slice(1);
  if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
  return s.split(/(?<!\\)\|/).map((c) => parseInline(c.trim().replace(/\\\|/g, '|')));
};

// parseMarkdown returns blocks: code {lang,text}, heading {level,inline},
// para {inline}, list {ordered,items:[inline]}, quote {blocks}, table
// {head,rows}, rule. Unknown syntax stays text.
export function parseMarkdown(text) {
  const raw = String(text || '');
  const lines = (raw.includes('\r') ? raw.replace(/\r\n?/g, '\n') : raw).split('\n');
  const blocks = [];
  let para = [];
  const flush = () => {
    if (para.length) blocks.push({ type: 'para', inline: parseInline(para.join('\n')) });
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
    if (heading) { flush(); blocks.push({ type: 'heading', level: heading[1].length, inline: parseInline(heading[2]) }); continue; }
    if (RULE.test(line)) { flush(); blocks.push({ type: 'rule' }); continue; }
    let quote = QUOTE.exec(line);
    if (quote) {
      flush();
      const body = [quote[1]];
      i++;
      while (i < lines.length && (quote = QUOTE.exec(lines[i]))) { body.push(quote[1]); i++; }
      i--;
      blocks.push({ type: 'quote', blocks: parseMarkdown(body.join('\n')) });
      continue;
    }
    if (line.includes('|') && i + 1 < lines.length && TABLE_RULE.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      flush();
      const head = tableCells(line);
      const rows = [];
      i += 2;
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) rows.push(tableCells(lines[i++]));
      i--;
      blocks.push({ type: 'table', head, rows });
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
      blocks.push({ type: 'list', ordered, start: ordered ? parseInt(item[2], 10) : 1, items: items.map((p) => parseInline(p.join('\n'))) });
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

function scanSimpleLink(s, start) {
  const n = s.length;
  let j = start + 1;
  while (j < n && s[j] !== ']' && s[j] !== '\n') j++;
  if (j >= n || s[j] === '\n') return { failUntil: j };
  const closeBracket = j;
  if (closeBracket === start + 1 || s[closeBracket + 1] !== '(') return { failUntil: closeBracket };
  let k = closeBracket + 2;
  while (k < n && s[k] !== ')' && !/\s/.test(s[k])) k++;
  if (k === closeBracket + 2 || k >= n || s[k] !== ')') return { failUntil: closeBracket };
  return { from: start, closeBracket, destStart: closeBracket + 2, destEnd: k, end: k + 1 };
}

// parseInline: text, code, strong, em and link nodes. A marker without its
// closing half is text.
export function parseInline(text) {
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
  let maxTickMiss = Infinity;
  let noDoubleStar = false;
  let badBracketEnd = -1;
  let linkSpan = null;
  let rejectedLinkClose = -1;
  let i = 0;
  while (i < n) {
    INLINE_TRIGGER.lastIndex = i;
    const hit = INLINE_TRIGGER.exec(s);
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
    if (c === '*') {
      if (s[i + 1] === '*') {
        if (!noDoubleStar) {
          const end = s.indexOf('**', i + 2);
          if (end > i + 2) {
            push({ type: 'strong', children: parseInline(s.slice(i + 2, end)) }, i);
            i = textStart = end + 2;
            continue;
          }
          if (end === -1) noDoubleStar = true;
        }
      } else if (i + 1 < n && s[i + 1] !== ' ') {
        const end = s.indexOf('*', i + 1);
        if (end > i + 1 && s[end - 1] !== ' ') {
          push({ type: 'em', children: parseInline(s.slice(i + 1, end)) }, i);
          i = textStart = end + 1;
          continue;
        }
      }
      i++;
      continue;
    }
    if (c === '[') {
      if (i >= badBracketEnd && i >= rejectedLinkClose) {
        let m;
        if (linkSpan && i >= linkSpan.from && i < linkSpan.closeBracket) m = linkSpan;
        else {
          m = scanSimpleLink(s, i);
          if (m.failUntil !== undefined) {
            if (m.failUntil > badBracketEnd) badBracketEnd = m.failUntil;
            m = null;
          } else linkSpan = m;
        }
        if (m && m.closeBracket > i + 1) {
          const href = safeHref(s.slice(m.destStart, m.destEnd));
          if (href) {
            push({ type: 'link', href, children: parseInline(s.slice(i + 1, m.closeBracket)) }, i);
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

// The page opens at the last Agent answer (S1).
export function lastAnswerIndex(items) {
  for (let i = (items || []).length - 1; i >= 0; i--) {
    if (items[i]?.type === 'message' && items[i].role === 'assistant') return i;
  }
  return -1;
}

// hitIndex finds the message a full-text snippet came from (S2): the same
// role and instant, else the message containing the snippet's hit.
export function hitIndex(items, match) {
  if (!match) return -1;
  const list = items || [];
  const at = Date.parse(match.at || '');
  const role = match.role || '';
  const hit = snippetHit(match);
  const byRole = (it) => it?.type === 'message' && (!role || it.role === role);
  if (!isNaN(at)) {
    const same = list.findIndex((it) => byRole(it) && Date.parse(it.at) === at && (!hit || String(it.text || '').toLowerCase().includes(hit.toLowerCase())));
    if (same >= 0) return same;
    const sameTime = list.findIndex((it) => byRole(it) && Date.parse(it.at) === at);
    if (sameTime >= 0) return sameTime;
  }
  if (hit) return list.findIndex((it) => byRole(it) && String(it.text || '').toLowerCase().includes(hit.toLowerCase()));
  return -1;
}

// snippetHit is the first highlighted run of a snippet (rune ranges).
export function snippetHit(match) {
  const chars = Array.from(String(match?.snippet || ''));
  const r = (match?.ranges || [])[0];
  if (!r) return '';
  return chars.slice(r[0], r[1]).join('');
}

// queryTerms splits a body-search query the way loomd does (S4): white
// space separates words, a quoted phrase ("…", “…”, 「…」) is one term.
export function queryTerms(q) {
  const out = [];
  const add = (t) => { t = t.trim(); if (t && !out.includes(t)) out.push(t); };
  const close = { '"': '"', '“': '”', '「': '」' };
  const s = Array.from(String(q || ''));
  for (let i = 0; i < s.length;) {
    if (/\s/.test(s[i])) { i++; continue; }
    const end = close[s[i]] ? s.indexOf(close[s[i]], i + 1) : -1;
    if (end > i) { add(s.slice(i + 1, end).join('')); i = end + 1; continue; }
    let j = i;
    while (j < s.length && !/\s/.test(s[j])) j++;
    add(s.slice(i, j).join(''));
    i = j;
  }
  return out;
}

// textRanges are the [start, end) code-unit ranges of any of terms in text,
// ignoring case, sorted and without overlaps; the page marks them in the hit
// message.
export function textRanges(text, terms) {
  const s = String(text || '').toLowerCase();
  const found = [];
  for (const term of [].concat(terms || [])) {
    const t = String(term || '').toLowerCase();
    if (!t) continue;
    for (let i = s.indexOf(t); i >= 0; i = s.indexOf(t, i + t.length)) found.push([i, i + t.length]);
  }
  found.sort((a, b) => a[0] - b[0] || b[1] - a[1]);
  const out = [];
  for (const r of found) if (!out.length || r[0] >= out[out.length - 1][1]) out.push(r);
  return out;
}

export const stepsSummary = (steps) => `${(steps || []).length} 个工具调用`;

export function roleLabel(item) {
  if (item.role === 'user') return '你';
  if (item.role === 'assistant') return 'Agent';
  return item.label || item.role || '';
}
