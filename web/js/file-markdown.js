// Markdown → DOM for the read-only file tab (docs, READMEs, AGENTS.md).
// Richer than the transcript renderer: relative links stay inside Argo,
// relative images load through /api/image, headings get anchors, frontmatter
// becomes a collapsed metadata block, fenced code is highlighted. Every node
// is built with h() from parsed tokens; a document can never inject HTML,
// script or a javascript: destination.
import { h, icon } from './util.js';
import { copyText } from './clipboard.js';
import { parseMarkdown, extractFrontmatter, frontmatterRows, headingSlug } from './markdown-model.js';
import { highlight } from './highlight-model.js';
import { renderMathBlockNode, renderMathInlineNode, tryRenderFencedMathBlock } from './chat-math.js';
import { mediaURL, retryImageWithMediaKey } from './page-key.js';

const HL_CLASS = { kw: 'hl-kw', str: 'hl-str', num: 'hl-num', com: 'hl-com', tag: 'hl-tag', attr: 'hl-attr' };

const inlineText = (nodes) => (nodes || []).map((n) => {
  if (n.type === 'text' || n.type === 'code' || n.type === 'math') return n.text;
  if (n.children) return inlineText(n.children);
  return '';
}).join('');

// renderFileMarkdown returns the nodes of one document.
//   imageURL(src)   → a URL to load, or null to show the alt text
//   linkTarget(dest) → {path, fragment, line} for a local destination, or null
//   onOpenLink(target) / onExternal(href) handle clicks
export function renderFileMarkdown(text, { imageURL = () => null, linkTarget = () => null, onOpenLink = () => {}, onExternal = () => {} } = {}) {
  const { data, body } = extractFrontmatter(text);
  const out = [];
  const fm = data === null ? null : frontmatterBlock(data);
  if (fm) out.push(fm);
  const used = new Map();
  const anchor = (inline) => {
    const base = headingSlug(inlineText(inline)) || 'section';
    const n = used.get(base) || 0;
    used.set(base, n + 1);
    return n ? `${base}-${n}` : base;
  };
  out.push(...renderBlocks(parseMarkdown(body, { relativeLinks: true, images: true }), { imageURL, linkTarget, onOpenLink, onExternal, anchor }));
  return out;
}

function frontmatterBlock(raw) {
  const rows = frontmatterRows(raw);
  if (!rows.length) return null;
  return h('details.fmd-frontmatter',
    h('summary', `frontmatter · ${rows.length} 项`),
    h('dl', ...rows.flatMap((r) => [h('dt', r.key), h('dd', r.value || '—')])));
}

function renderBlocks(blocks, opts) {
  return blocks.map((b) => {
    switch (b.type) {
      case 'code': return codeBlock(b);
      case 'math': return typeof renderMathBlockNode === 'function' ? renderMathBlockNode(b.text, { unclosed: !!b.unclosed }) : h('div.sv-math-block', { dataset: { tex: b.text } }, h('pre.sv-math-raw', b.text));
      case 'heading': {
        const level = Math.min(b.level, 4);
        return h(`div.fmd-h.fmd-h${level}`, { role: 'heading', 'aria-level': String(b.level + 1), id: opts.anchor(b.inline) },
          ...inlineNodes(b.inline, opts));
      }
      case 'list': return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {},
        ...b.items.map((it) => h('li', ...inlineNodes(it, opts))));
      case 'quote': return h('blockquote', ...renderBlocks(b.blocks, opts));
      case 'table': return h('div.fmd-table-wrap', h('table.fmd-table',
        h('thead', h('tr', ...b.head.map((c) => h('th', ...inlineNodes(c, opts))))),
        h('tbody', ...b.rows.map((r) => h('tr', ...r.map((c) => h('td', ...inlineNodes(c, opts))))))));
      case 'rule': return h('hr');
      default: return h('p', ...inlineNodes(b.inline, opts));
    }
  });
}

function buildPlainFileCodeBlock(b) {
  const copy = h('button.icon-btn.fmd-copy', { type: 'button', title: '复制代码', 'aria-label': '复制代码', onclick: () => copyText(b.text, '已复制代码') }, icon('copy'));
  const code = document.createElement('code');
  const useAppendChild = typeof code.appendChild === 'function';
  const tokens = highlight(b.text, b.lang);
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
  return h('div.fmd-code', h('div.fmd-code-head', h('span.fmd-lang', b.lang || '代码'), copy), h('pre', code));
}

function codeBlock(b) {
  if (typeof tryRenderFencedMathBlock === 'function') {
    const mathNode = tryRenderFencedMathBlock(b, { buildFallbackCodeBlock: () => buildPlainFileCodeBlock(b) });
    if (mathNode) return mathNode;
  }
  return buildPlainFileCodeBlock(b);
}

function inlineNodes(nodes, opts) {
  return (nodes || []).map((n) => {
    switch (n.type) {
      case 'code': return h('code', n.text);
      case 'math':
        return typeof renderMathInlineNode === 'function'
          ? renderMathInlineNode(n.text, { display: !!n.display, inLink: !!opts?.inLink })
          : h(n.display ? 'span.sv-math-inline-display' : 'span.sv-math-inline', { dataset: { tex: n.text } }, h('code.sv-math-pending', n.text));
      case 'strong': return h('strong', ...inlineNodes(n.children, opts));
      case 'em': return h('em', ...inlineNodes(n.children, opts));
      case 'image': {
        const src = opts.imageURL(n.src);
        if (!src) return h('span.fmd-img-alt', `[图片：${n.alt || n.src}]`);
        const img = h('img.fmd-img', { src: mediaURL(src), alt: n.alt || '', loading: 'lazy' });
        if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, src);
        return img;
      }
      case 'link': {
        const linkChildOpts = { ...opts, inLink: true };
        if (!n.relative) {
          return h('a', { href: n.href, rel: 'noopener noreferrer', target: '_blank', onclick: (e) => { e.preventDefault(); opts.onExternal(n.href); } },
            ...inlineNodes(n.children, linkChildOpts));
        }
        const target = opts.linkTarget(n.href);
        // A destination that leaves the context's folders is plain text: no
        // link exists that could open it.
        if (!target) return h('span.fmd-link-off', ...inlineNodes(n.children, linkChildOpts));
        return h('a', { href: '#', onclick: (e) => { e.preventDefault(); opts.onOpenLink(target); } }, ...inlineNodes(n.children, linkChildOpts));
      }
      default: return document.createTextNode(n.text);
    }
  });
}
