// Pure helpers of the read-only session page (sessions_ux S1/S9/S2), kept
// apart from the pane so node can test them. Markdown parsing delegates to
// markdown-model.js while projecting the standalone AST shape expected by
// session-view.test.mjs.
import {
  parseMarkdown as sharedParseMarkdown,
  parseInline as sharedParseInline,
  safeHref,
} from './markdown-model.js';

export { safeHref };

// FOLD_LINES: a longer message starts folded with an 「展开」 button.
export const FOLD_LINES = 40;

export function lineCount(text) {
  if (!text) return 0;
  const s = String(text);
  let n = 1;
  for (let i = s.indexOf('\n'); i >= 0; i = s.indexOf('\n', i + 1)) n++;
  return n;
}

function projectStandaloneInline(nodes) {
  return (nodes || []).map((n) => {
    if (!n || typeof n !== 'object') return n;
    if (n.type === 'link') {
      return { type: 'link', href: n.href, children: projectStandaloneInline(n.children) };
    }
    if (Array.isArray(n.children)) {
      return { ...n, children: projectStandaloneInline(n.children) };
    }
    return n;
  });
}

function projectStandaloneBlocks(blocks) {
  return (blocks || []).map((b) => {
    if (!b || typeof b !== 'object') return b;
    switch (b.type) {
      case 'code':
        return { type: 'code', lang: b.lang || '', text: b.text };
      case 'heading':
        return { type: 'heading', level: b.level, inline: projectStandaloneInline(b.inline) };
      case 'para':
        return { type: 'para', inline: projectStandaloneInline(b.inline) };
      case 'quote':
        return { type: 'quote', blocks: projectStandaloneBlocks(b.blocks) };
      case 'callout':
        return { type: 'callout', kind: b.kind, blocks: projectStandaloneBlocks(b.blocks) };
      case 'table':
        return {
          type: 'table',
          head: b.head.map(projectStandaloneInline),
          rows: b.rows.map((r) => r.map(projectStandaloneInline)),
        };
      case 'list':
        return {
          type: 'list',
          ordered: b.ordered,
          start: b.start,
          items: b.items.map((it) => (Array.isArray(it)
            ? projectStandaloneInline(it)
            : { ...it, blocks: projectStandaloneBlocks(it.blocks) })),
        };
      default:
        return b;
    }
  });
}

export function parseInline(text) {
  return projectStandaloneInline(sharedParseInline(text));
}

export function parseMarkdown(text) {
  return projectStandaloneBlocks(sharedParseMarkdown(text));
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
