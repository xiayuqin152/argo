// Pure helpers of the read-only session page (sessions_ux S1/S9/S2), kept
// apart from the pane so node can test them. The Markdown here is a small,
// safe subset: the page builds text nodes from these tokens and never
// injects HTML from a transcript.

// FOLD_LINES: a longer message starts folded with an 「展开」 button.
export const FOLD_LINES = 40;

export const lineCount = (text) => (text ? String(text).split('\n').length : 0);

const FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^\s`]*)/;
const HEADING = /^ {0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
const ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
const RULE = /^ {0,3}([-*_])(\s*\1){2,}\s*$/;
const QUOTE = /^ {0,3}>\s?(.*)$/;
const TABLE_RULE = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)*\|?\s*$/;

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
  const lines = String(text || '').replace(/\r\n?/g, '\n').split('\n');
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
      while (i < lines.length && !lines[i].trimStart().startsWith(mark[0].repeat(mark.length))) body.push(lines[i++]);
      blocks.push({ type: 'code', lang: fence[2] || '', text: body.join('\n') });
      continue;
    }
    if (!line.trim()) { flush(); continue; }
    const heading = HEADING.exec(line);
    if (heading) { flush(); blocks.push({ type: 'heading', level: heading[1].length, inline: parseInline(heading[2]) }); continue; }
    if (RULE.test(line)) { flush(); blocks.push({ type: 'rule' }); continue; }
    if (QUOTE.test(line)) {
      flush();
      const body = [];
      while (i < lines.length && QUOTE.test(lines[i])) body.push(QUOTE.exec(lines[i++])[1]);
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

// parseInline: text, code, strong, em and link nodes. A marker without its
// closing half is text.
export function parseInline(text) {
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
    if (c === '*' && s[i + 1] === '*') {
      const end = s.indexOf('**', i + 2);
      if (end > i + 2) { push({ type: 'strong', children: parseInline(s.slice(i + 2, end)) }); i = end + 2; continue; }
    } else if (c === '*' && s[i + 1] && s[i + 1] !== ' ') {
      const end = s.indexOf('*', i + 1);
      if (end > i + 1 && s[end - 1] !== ' ') { push({ type: 'em', children: parseInline(s.slice(i + 1, end)) }); i = end + 1; continue; }
    }
    if (c === '[') {
      const m = /^\[([^\]\n]+)\]\(([^)\s]+)\)/.exec(s.slice(i));
      const href = m && safeHref(m[2]);
      if (href) { push({ type: 'link', href, children: parseInline(m[1]) }); i += m[0].length; continue; }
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
