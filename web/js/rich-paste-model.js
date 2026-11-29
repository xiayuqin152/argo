// FT59-04: rich text pasted into the Agent composer (online docs, web pages) keeps
// its links, tables, lists, headings and code blocks as Markdown instead of
// the browser's flattened text/plain. Pure: it walks a parsed DOM (the page
// hands it DOMParser's body) through nodeType / nodeName / nodeValue /
// childNodes / getAttribute only, so it runs under `node --test` too.

// Bigger clipboards are pasted as plain text: parsing them would stall typing.
export const RICH_MAX = 1 << 20;

const SKIP = new Set(['SCRIPT', 'STYLE', 'HEAD', 'TITLE', 'META', 'LINK', 'TEMPLATE', 'NOSCRIPT']);
const BLOCK = new Set(['P', 'DIV', 'SECTION', 'ARTICLE', 'HEADER', 'FOOTER', 'MAIN', 'NAV', 'ASIDE', 'FIGURE', 'FIGCAPTION', 'DL', 'DT', 'DD', 'ADDRESS', 'CENTER']);
const SAFE_HREF = /^(?:https?:|mailto:)/i;

// → {text, counts: {links, tables, lists, headings, code}}; `text` is null
// when the clipboard has none of those, so the plain paste stays as it is.
export function htmlToMarkdown(root) {
  const counts = { links: 0, tables: 0, lists: 0, headings: 0, code: 0 };
  const out = node(root, { counts, depth: 0 });
  const kept = counts.links + counts.tables + counts.lists + counts.headings + counts.code;
  if (!kept) return { text: null, counts };
  const text = out.replace(/[ \t]+\n/g, '\n').replace(/\n{3,}/g, '\n\n').replace(/^\n+|\s+$/g, '');
  return { text, counts };
}

// 「已保留 3 个链接、1 张表」, empty when nothing was kept.
export function richSummary(c) {
  const parts = [[c.links, '个链接'], [c.tables, '张表'], [c.lists, '个列表'], [c.headings, '个标题'], [c.code, '个代码块']]
    .filter(([n]) => n > 0).map(([n, w]) => `${n} ${w}`);
  return parts.length ? '已保留 ' + parts.join('、') : '';
}

const kids = (n, st) => [...(n.childNodes || [])].map((k) => node(k, st)).join('');
const block = (s) => (s.trim() ? '\n' + s.trim() + '\n' : '');
// Text inside a cell, link or heading: one line.
const oneLine = (s) => s.replace(/\s*\n\s*/g, ' ').replace(/\s+/g, ' ').trim();

function node(n, st) {
  if (n.nodeType === 3) return n.nodeValue.replace(/\s+/g, ' ');
  if (n.nodeType !== 1 && n.nodeType !== 9 && n.nodeType !== 11) return '';
  const tag = n.nodeName;
  if (SKIP.has(tag)) return '';
  switch (tag) {
    case 'BR': return '\n';
    case 'HR': return '\n\n---\n\n';
    case 'A': return link(n, st);
    case 'H1': case 'H2': case 'H3': case 'H4': case 'H5': case 'H6': {
      const t = oneLine(kids(n, st));
      if (!t) return '';
      st.counts.headings++;
      return `\n\n${'#'.repeat(+tag[1])} ${t}\n\n`;
    }
    case 'UL': case 'OL': return list(n, st);
    case 'PRE': return pre(n, st);
    case 'CODE': {
      const t = textOf(n);
      if (!t) return '';
      const tick = t.includes('`') ? '``' : '`';
      return tick === '``' ? `\`\` ${t} \`\`` : `\`${t}\``;
    }
    case 'TABLE': return table(n, st);
    case 'BLOCKQUOTE': {
      const t = kids(n, st).trim();
      return t ? '\n\n' + t.replace(/\n{3,}/g, '\n\n').split('\n').map((l) => '> ' + l).join('\n') + '\n\n' : '';
    }
    case 'IMG': return n.getAttribute('alt') || '';
    case 'P': return '\n' + block(kids(n, st)) + '\n';
    default: return BLOCK.has(tag) ? block(kids(n, st)) : kids(n, st);
  }
}

function link(n, st) {
  const label = oneLine(kids(n, st));
  const href = (n.getAttribute('href') || '').trim();
  if (!SAFE_HREF.test(href)) return label;
  st.counts.links++;
  // Spaces and parentheses would end the destination early.
  const dest = href.replace(/[\s()<>]/g, (c) => '%' + c.charCodeAt(0).toString(16).toUpperCase().padStart(2, '0'));
  if (!label || label === href) return dest;
  return `[${label.replace(/[[\]\\]/g, '\\$&')}](${dest})`;
}

function list(n, st) {
  if (st.depth === 0) st.counts.lists++;
  const ordered = n.nodeName === 'OL';
  const start = ordered ? Number.parseInt(n.getAttribute('start') || '1', 10) || 1 : 1;
  const items = [...(n.childNodes || [])].filter((k) => k.nodeType === 1 && k.nodeName === 'LI');
  const lines = items.map((li, i) => {
    const mark = ordered ? `${start + i}. ` : '- ';
    const body = kids(li, { ...st, depth: st.depth + 1 }).trim().replace(/\n{2,}/g, '\n');
    const pad = ' '.repeat(mark.length);
    return mark + body.split('\n').map((l, j) => (j ? pad + l : l)).join('\n');
  });
  return lines.length ? '\n' + lines.join('\n') + '\n' : '';
}

// Code keeps its own whitespace; editors render each line as a <div> or
// break it with <br>.
function textOf(n) {
  if (n.nodeType === 3) return n.nodeValue.replace(/\u00a0/g, ' ');
  if (n.nodeType !== 1) return '';
  if (n.nodeName === 'BR') return '\n';
  const inner = [...(n.childNodes || [])].map(textOf).join('');
  return (n.nodeName === 'DIV' || n.nodeName === 'P') && !inner.endsWith('\n') ? inner + '\n' : inner;
}
function pre(n, st) {
  const code = textOf(n).replace(/^\n|\n+$/g, '');
  if (!code.trim()) return '';
  st.counts.code++;
  const lang = langOf(n) || [...(n.childNodes || [])].filter((k) => k.nodeType === 1).map(langOf).find(Boolean) || '';
  let fence = '```';
  while (code.includes(fence)) fence += '`';
  return `\n\n${fence}${lang}\n${code}\n${fence}\n\n`;
}
const langOf = (n) => /(?:^|\s)(?:language|lang)-([\w+#.-]+)/.exec(n.getAttribute?.('class') || '')?.[1] || '';

function table(n, st) {
  const rows = [];
  const walk = (x) => {
    for (const k of x.childNodes || []) {
      if (k.nodeType !== 1 || k.nodeName === 'TABLE') continue; // a nested table stays inside its cell
      if (k.nodeName === 'TR') rows.push(k); else walk(k);
    }
  };
  walk(n);
  const cells = (tr) => [...(tr.childNodes || [])].filter((c) => c.nodeType === 1 && (c.nodeName === 'TD' || c.nodeName === 'TH'));
  // A table inside a cell has no Markdown form: its cells' text, in order.
  if (st.inCell) return ' ' + rows.flatMap(cells).map((c) => oneLine(kids(c, st))).filter(Boolean).join(' ') + ' ';
  const grid = rows.map((tr) => cells(tr).flatMap((c) => {
    const t = oneLine(kids(c, { ...st, depth: st.depth + 1, inCell: true })).replace(/\|/g, '\\|');
    const span = Math.max(1, Math.min(50, Number.parseInt(c.getAttribute('colspan') || '1', 10) || 1));
    return [t, ...Array(span - 1).fill('')];
  })).filter((r) => r.length);
  if (!grid.length) return '';
  st.counts.tables++;
  const width = Math.max(...grid.map((r) => r.length));
  const line = (r) => '| ' + [...r, ...Array(width - r.length).fill('')].join(' | ') + ' |';
  return '\n\n' + [line(grid[0]), line(Array(width).fill('---')), ...grid.slice(1).map(line)].join('\n') + '\n\n';
}
