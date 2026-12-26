// Markdown → DOM for the read-only file tab (docs, READMEs, AGENTS.md, MDX,
// and Notebook Markdown cells). Relative links stay inside Argo, relative
// images load through /api/image, headings get anchors, frontmatter becomes a
// collapsed metadata block, fenced code supports syntax/diff highlighting,
// Mermaid diagrams, KaTeX blocks, GFM task lists, Callouts, and TSV table copy.
import { h, icon } from './util.js';
import { copyText } from './clipboard.js';
import { parseMarkdown, extractFrontmatter, frontmatterRows, createHeadingSlugger, extractMarkdownHeadings, safeCodeHttpUrl } from './markdown-model.js';
export { extractMarkdownHeadings };
import { highlight } from './highlight-model.js';
import { safeTSVCell } from './table-model.js';
import { isDiffLanguage, isMermaidLanguage, parseDiffLines, resolveTableColumnAlignments, isBoldSummaryRow } from './chat-code-model.js';
import { renderChatMermaidBlock, openCodeZoomModal } from './chat-mermaid.js';
import { renderMathBlockNode, renderMathInlineNode, tryRenderFencedMathBlock } from './chat-math.js';
import { mediaURL, retryImageWithMediaKey } from './page-key.js';

const HL_CLASS = { kw: 'hl-kw', str: 'hl-str', num: 'hl-num', com: 'hl-com', tag: 'hl-tag', attr: 'hl-attr' };
const GFM_TASK_RE = /^\[([ xX])\]\s+/;
const CALLOUT_LABELS = {
  note: '备注',
  tip: '提示',
  important: '重要',
  warning: '警告',
  caution: '注意',
};

function extractFmdCellTSVText(node) {
  if (!node) return '';
  if (typeof node === 'string') return node;
  if (node.nodeType === 3) return node.data ?? node.nodeValue ?? '';
  if (typeof node.text === 'string' && !node.tagName && !node.children) return node.text;
  const tag = String(node.tagName || node.localName || '').toLowerCase();
  if (tag === 'button') return '';
  if (tag === 'br') return '\n';
  if (node.dataset?.tex !== undefined) return node.dataset.tex;
  const kids = node.childNodes || node.children;
  if (kids && kids.length !== undefined) {
    let out = '';
    for (let i = 0; i < kids.length; i++) out += extractFmdCellTSVText(kids[i]);
    return out;
  }
  return node.textContent || '';
}

function fmdTableToTSV(tableEl) {
  const rows = typeof tableEl?.querySelectorAll === 'function' ? [...tableEl.querySelectorAll('tr')] : [];
  return rows.map((tr) => {
    const cells = typeof tr.querySelectorAll === 'function' ? [...tr.querySelectorAll('th, td')] : [];
    return cells.map((cell) => {
      const val = extractFmdCellTSVText(cell);
      return typeof safeTSVCell === 'function' ? safeTSVCell(val) : String(val ?? '').replace(/[\t\r\n]+/g, ' ');
    }).join('\t');
  }).join('\n');
}

// renderFileMarkdown returns the nodes of one document.
//   imageURL(src)   → a URL to load, or null to show the alt text
//   linkTarget(dest) → {path, fragment, line} for a local destination, or null
//   onOpenLink(target) / onExternal(href) handle clicks
export function renderFileMarkdown(text, {
  imageURL = () => null,
  linkTarget = () => null,
  onOpenLink = () => {},
  onExternal = () => {},
  allowAttachments = false,
} = {}) {
  const { data, body } = extractFrontmatter(text);
  const out = [];
  const fm = data === null ? null : frontmatterBlock(data);
  if (fm) out.push(fm);
  const anchor = createHeadingSlugger();
  out.push(...renderBlocks(parseMarkdown(body, { relativeLinks: true, images: true, allowAttachments: Boolean(allowAttachments) }), { imageURL, linkTarget, onOpenLink, onExternal, anchor }));
  return out;
}

function frontmatterBlock(raw) {
  const rows = frontmatterRows(raw);
  if (!rows.length) return null;
  return h('details.fmd-frontmatter',
    h('summary', `frontmatter · ${rows.length} 项`),
    h('dl', ...rows.flatMap((r) => [h('dt', r.key), h('dd', r.value || '—')])));
}

function renderListItemChildren(it, opts) {
  if (Array.isArray(it)) return inlineNodes(it, opts);
  if (it && Array.isArray(it.blocks)) {
    return it.blocks.flatMap((child, idx) => (idx === 0 && child.type === 'para' ? inlineNodes(child.inline, opts) : renderBlocks([child], opts)));
  }
  return [];
}

function renderBlocks(blocks, opts) {
  return blocks.map((b) => {
    switch (b.type) {
      case 'code': return codeBlock(b);
      case 'math': return typeof renderMathBlockNode === 'function' ? renderMathBlockNode(b.text, { unclosed: !!b.unclosed }) : h('div.sv-math-block', { dataset: { tex: b.text } }, h('pre.sv-math-raw', b.text));
      case 'heading': {
        const level = Math.min(b.level, 6);
        return h(`div.fmd-h.fmd-h${level}`, { role: 'heading', 'aria-level': String(Math.min(b.level + 1, 6)), id: opts.anchor(b.inline) },
          ...inlineNodes(b.inline, opts));
      }
      case 'list': {
        if (!b.ordered) {
          const getLead = (it) => (Array.isArray(it) ? it : (it?.blocks?.[0]?.type === 'para' ? it.blocks[0].inline : null));
          const taskMatch = (it) => {
            const lead = getLead(it);
            return lead?.[0]?.type === 'text' ? GFM_TASK_RE.exec(lead[0].text) : null;
          };
          if (b.items.some((it) => !!taskMatch(it))) {
            return h('ul.sv-task-list', ...b.items.map((it) => {
              const m = taskMatch(it);
              if (!m) return h('li', ...renderListItemChildren(it, opts));
              const checked = m[1] !== ' ';
              const lead = getLead(it);
              const restText = lead[0].text.slice(m[0].length);
              const tokens = restText ? [{ type: 'text', text: restText }, ...lead.slice(1)] : lead.slice(1);
              const extraBlocks = !Array.isArray(it) && Array.isArray(it?.blocks) ? renderBlocks(it.blocks.slice(1), opts) : [];
              const bodyTag = extraBlocks.length ? 'div.sv-task-body' : 'span.sv-task-body';
              return h('li.sv-task', { dataset: { checked: String(checked) } },
                h('span.sv-task-box', { role: 'img', 'aria-label': checked ? '已完成' : '未完成' }, checked ? icon('check') : null),
                h(bodyTag, ...inlineNodes(tokens, opts), ...extraBlocks));
            }));
          }
        }
        return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {},
          ...b.items.map((it) => h('li', ...renderListItemChildren(it, opts))));
      }
      case 'callout': {
        const kind = b.kind || 'note';
        return h(`aside.md-callout.md-callout-${kind}`, { dataset: { callout: kind } },
          h('div.md-callout-title', CALLOUT_LABELS[kind] || kind.toUpperCase()),
          ...renderBlocks(b.blocks, opts));
      }
      case 'quote': return h('blockquote', ...renderBlocks(b.blocks, opts));
      case 'table': {
        const aligns = typeof resolveTableColumnAlignments === 'function' ? resolveTableColumnAlignments(b) : [];
        const cell = (tag, nodes, colIdx) => {
          const align = aligns[colIdx] || '';
          return h(tag, align ? { dataset: { align } } : null, ...inlineNodes(nodes, opts));
        };
        const table = h('table.fmd-table',
          h('thead', h('tr', ...b.head.map((c, i) => cell('th', c, i)))),
          h('tbody', ...b.rows.map((r, rIdx) => {
            const summary = typeof isBoldSummaryRow === 'function' && isBoldSummaryRow(b.rows, rIdx);
            return h('tr', summary ? { dataset: { summary: 'true' } } : null, ...r.map((c, i) => cell('td', c, i)));
          })));
        const copyBtn = h('button.icon-btn.sv-table-copy', {
          type: 'button',
          title: '复制表格 (TSV)',
          'aria-label': '复制表格',
          onclick: () => copyText(fmdTableToTSV(table), '已复制表格'),
        }, icon('copy'));
        return h('div.fmd-table-wrap', table, copyBtn);
      }
      case 'rule': return h('hr');
      default: return h('p', ...inlineNodes(b.inline, opts));
    }
  });
}

function buildPlainFileCodeBlock(b) {
  const lang = String(b.lang || '').trim();
  const text = String(b.text ?? '');
  const copy = h('button.icon-btn.fmd-copy', { type: 'button', title: '复制代码', 'aria-label': '复制代码', onclick: () => copyText(text, '已复制代码') }, icon('copy'));
  const zoom = typeof openCodeZoomModal === 'function'
    ? h('button.icon-btn.sv-code-zoom', {
        type: 'button',
        title: '放大查看代码',
        'aria-label': '放大查看代码',
        onclick: () => openCodeZoomModal({
          text,
          lang,
          buildCodeNode: () => buildHighlightedFileCode(text, lang),
          copyValue: (v, msg) => copyText(v, msg),
          flashCopied: () => {},
        }),
      }, icon('maximize'))
    : null;
  const code = buildHighlightedFileCode(text, lang);
  const headActs = zoom ? h('div.sv-code-actions', zoom, copy) : copy;
  return h('div.fmd-code', h('div.fmd-code-head', h('span.fmd-lang', lang || '代码'), headActs), h('pre', code));
}

function buildHighlightedFileCode(text, lang) {
  if (typeof isDiffLanguage === 'function' && isDiffLanguage(lang) && typeof parseDiffLines === 'function') {
    const rows = parseDiffLines(text);
    return h('code.sv-diff-code', ...rows.map((row) => h(`span.sv-diff-line.sv-diff-${row.kind}`, row.text + '\n')));
  }
  const code = document.createElement('code');
  const useAppendChild = typeof code.appendChild === 'function';
  const tokens = highlight(text, lang);
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    let node;
    if (tok.c) {
      node = document.createElement('span');
      node.className = HL_CLASS[tok.c] || ('hl-' + tok.c);
      node.textContent = tok.t;
    } else {
      node = document.createTextNode(tok.t);
    }
    if (useAppendChild) code.appendChild(node);
    else code.append(node);
  }
  return code;
}

function codeBlock(b) {
  const lang = String(b.lang || '').trim();
  if (typeof isMermaidLanguage === 'function' && isMermaidLanguage(lang) && typeof renderChatMermaidBlock === 'function') {
    return renderChatMermaidBlock(b, {
      copyValue: (v, msg) => copyText(v, msg),
      flashMdCopied: () => {},
    });
  }
  if (typeof tryRenderFencedMathBlock === 'function') {
    const mathNode = tryRenderFencedMathBlock(b, { buildFallbackCodeBlock: () => buildPlainFileCodeBlock(b) });
    if (mathNode) return mathNode;
  }
  return buildPlainFileCodeBlock(b);
}

export function renderFileInlineNodes(nodes, {
  imageURL = () => null,
  linkTarget = () => null,
  onOpenLink = () => {},
  onExternal = () => {},
  inLink = false,
  plainImages = false,
} = {}) {
  return inlineNodes(nodes, { imageURL, linkTarget, onOpenLink, onExternal, inLink, plainImages });
}

function inlineNodes(nodes, opts) {
  return (nodes || []).map((n, idx) => {
    switch (n.type) {
      case 'br': return h('br');
      case 'code': {
        if (!opts?.inLink && typeof safeCodeHttpUrl === 'function') {
          const codeUrl = safeCodeHttpUrl(n.text);
          if (codeUrl) {
            return h('a.chat-code-link', { href: codeUrl, rel: 'noopener noreferrer', target: '_blank', onclick: (e) => { e.preventDefault(); opts?.onExternal?.(codeUrl); } },
              h('code', n.text));
          }
        }
        if (!n.text || opts?.inLink) return h('code', n.text);
        return h('code', {
          dataset: { copyCode: '' },
          title: '点击复制',
          onclick: (e) => {
            if (e && (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey)) return;
            const sel = typeof document !== 'undefined' && typeof document.getSelection === 'function' ? document.getSelection() : null;
            if (sel && !sel.isCollapsed && String(sel.toString() || '').trim()) return;
            copyText(n.text, '已复制');
          },
        }, n.text);
      }
      case 'math':
        return typeof renderMathInlineNode === 'function'
          ? renderMathInlineNode(n.text, { display: !!n.display, inLink: !!opts?.inLink })
          : h(n.display ? 'span.sv-math-inline-display' : 'span.sv-math-inline', { dataset: { tex: n.text } }, h('code.sv-math-pending', n.text));
      case 'strong': return h('strong', ...inlineNodes(n.children, opts));
      case 'em': return h('em', ...inlineNodes(n.children, opts));
      case 'del': return h('del', ...inlineNodes(n.children, opts));
      case 'image': {
        if (opts?.plainImages) return document.createTextNode(n.alt || '');
        const src = opts?.imageURL?.(n.src) ?? null;
        if (!src) return h('span.fmd-img-alt', `[图片：${n.alt || n.src}]`);
        const isData = typeof src === 'string' && src.startsWith('data:');
        const img = h('img.fmd-img', { src: isData ? src : mediaURL(src), alt: n.alt || '', loading: 'lazy' });
        if (!isData && typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, src);
        return img;
      }
      case 'link': {
        const linkChildOpts = { ...opts, inLink: true };
        if (opts?.inLink) {
          return h('span', ...inlineNodes(n.children, linkChildOpts));
        }
        if (!n.relative) {
          return h('a', { href: n.href, rel: 'noopener noreferrer', target: '_blank', onclick: (e) => { e.preventDefault(); opts?.onExternal?.(n.href); } },
            ...inlineNodes(n.children, linkChildOpts));
        }
        const target = opts?.linkTarget?.(n.href) ?? null;
        // A destination that leaves the context's folders is plain text: no
        // link exists that could open it.
        if (!target) return h('span.fmd-link-off', ...inlineNodes(n.children, linkChildOpts));
        return h('a', { href: '#', onclick: (e) => { e.preventDefault(); opts?.onOpenLink?.(target); } }, ...inlineNodes(n.children, linkChildOpts));
      }
      default: {
        let txt = n.text ?? '';
        const prev = idx > 0 ? nodes[idx - 1] : null;
        if (prev && (prev.type === 'br' || (prev.type === 'math' && prev.display)) && txt.startsWith('\n')) txt = txt.slice(1);
        if (idx + 1 < nodes.length && nodes[idx + 1]?.type === 'math' && nodes[idx + 1].display && txt.endsWith('\n')) txt = txt.slice(0, -1);
        return document.createTextNode(txt);
      }
    }
  });
}
