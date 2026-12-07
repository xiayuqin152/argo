// Shared text-node-only Markdown renderer for native session views.
import { h, icon } from './util.js';
import { openExternal } from './bridge.js';
import { toast } from './ui.js';
import { copyText } from './clipboard.js';
import { parseMarkdown } from './markdown-model.js';
import { chatSourceFile } from './chat-source-links-model.js';
import { viewImage } from './images.js';

const safeImgURL = (url) => typeof url === 'string' && (url.startsWith('/api/') || url.startsWith('blob:'));

function markdownImageNode(n, options) {
  const resolved = typeof options?.imageURL === 'function' ? options.imageURL(n.src, n.alt) : null;
  const url = typeof resolved === 'string' ? resolved : (resolved?.url || '');
  if (!safeImgURL(url)) return h('span.chat-md-image-fallback', `[图片：${n.alt || n.src}]`);
  const alt = n.alt || '';
  const name = (typeof resolved === 'object' && resolved?.name) || alt || n.src || '图片';
  const open = typeof options?.openImage === 'function' ? options.openImage
    : (typeof viewImage === 'function' ? (file, opts) => viewImage(file, opts).catch?.(() => {}) : null);
  const info = typeof resolved === 'object' && resolved
    ? { ...resolved, url, name }
    : { hostID: options?.source?.hostID, url, name, ctx: options?.source?.ctx, terminal: options?.source?.terminal };
  const gallery = options?._gallery;
  const idx = Array.isArray(gallery) ? gallery.length : -1;
  if (Array.isArray(gallery)) gallery.push(info);
  const img = h('img', { src: url, alt, loading: 'lazy', decoding: 'async' });
  const btn = h('button.chat-md-image', {
    type: 'button',
    title: name,
    'aria-label': `查看图片 ${name}`.trim(),
    onclick: (e) => {
      e.preventDefault();
      if (!open) return;
      if (Array.isArray(gallery) && gallery.length > 0) open(info, { images: gallery, index: idx });
      else open(info);
    },
  }, img);
  img.addEventListener('error', () => {
    btn.classList.add('chat-image-failed');
    btn.title = '图片无法读取或已过期';
    btn.setAttribute('aria-label', '图片无法读取或已过期');
    btn.replaceChildren(h('span.chat-image-failed-icon', icon('image')));
  }, { once: true });
  return btn;
}

export function inlineEmWidth(nodes) {
  let w = 0;
  for (const n of nodes || []) {
    if (!n) continue;
    if (n.type === 'br' || n.type === 'image') return Infinity;
    if (n.type === 'strong' || n.type === 'em' || n.type === 'link') {
      w += inlineEmWidth(n.children);
      if (!Number.isFinite(w)) return Infinity;
      continue;
    }
    const text = n.text || '';
    for (const ch of text) {
      if (ch === '\n') return Infinity;
      w += ch.codePointAt(0) >= 0x2e80 ? 1 : 0.55;
    }
  }
  return w;
}

function tableToTSV(table) {
  const rows = table.rows ? [...table.rows] : table.querySelectorAll('tr');
  return rows.map((tr) => {
    const cells = tr.cells ? [...tr.cells] : tr.querySelectorAll('th, td');
    return cells.map((cell) => (cell.textContent || '').replace(/[\t\r\n]+/g, ' ').trim()).join('\t');
  }).join('\n');
}

async function copyValue(text, done) {
  if (typeof copyText === 'function') return copyText(text, done);
  try {
    await navigator.clipboard.writeText(text);
    if (typeof toast === 'function') toast(done);
    return true;
  } catch (e) {
    if (typeof toast === 'function') toast('复制失败：' + (e?.message || e), 'err');
    return false;
  }
}

function inlineNodes(nodes, options) {
  const local = (text, children, markdown = false) => {
    const file = options?.openFile && chatSourceFile(text, options.source, markdown);
    return file ? h('a.chat-source-link', { href: '#', title: `${file.path}${file.line ? ':' + file.line : ''}`, onclick: (e) => { e.preventDefault(); options.openFile(file); } }, ...children) : null;
  };
  return nodes.map((n) => {
    switch (n.type) {
      case 'code': {
        const chip = n.text.length > 0 && n.text.length <= 24 && !/\s/.test(n.text);
        return h('code', chip ? { dataset: { chip: '' } } : null, local(n.text, [n.text]) || n.text);
      }
      case 'strong': return h('strong', ...inlineNodes(n.children, options));
      case 'em': return h('em', ...inlineNodes(n.children, options));
      case 'image': return markdownImageNode(n, options);
      case 'link': {
        const children = inlineNodes(n.children);
        if (n.relative) return local(n.href, children, true) || h('span', { title: n.href }, ...children);
        return h('a', { href: n.href, rel: 'noopener noreferrer', target: '_blank', onclick: (e) => { e.preventDefault(); openExternal(n.href); } }, ...children);
      }
      default: return document.createTextNode(n.text);
    }
  });
}

function tableBlock(b, inline) {
  const cell = (tag, nodes, maxEm) => h(tag, inlineEmWidth(nodes) <= maxEm ? { dataset: { fit: '' } } : null, ...inline(nodes));
  const table = h('table.sv-table',
    h('thead', h('tr', ...b.head.map((c) => cell('th', c, 9)))),
    h('tbody', ...b.rows.map((r) => h('tr', ...r.map((c) => cell('td', c, 6))))));
  const copy = h('button.icon-btn.sv-table-copy', {
    type: 'button',
    title: '复制表格 (TSV)',
    'aria-label': '复制表格',
    onclick: () => copyValue(tableToTSV(table), '已复制表格'),
  }, icon('copy'));
  return h('div.sv-table-wrap', h('div.sv-table-scroll', table), copy);
}

function codeBlock(b) {
  const copy = h('button.icon-btn.sv-copy', { type: 'button', title: '复制代码', 'aria-label': '复制代码' }, icon('copy'));
  copy.addEventListener('click', async () => {
    try {
      await navigator.clipboard.writeText(b.text);
      toast('已复制代码');
    } catch (e) {
      toast('复制失败：' + (e.message || e), 'err');
    }
  });
  return h('div.sv-code', h('div.sv-code-head', h('span', b.lang || '代码'), copy), h('pre', h('code', b.text)));
}

export function renderMarkdown(text, options) {
  const renderOpts = typeof options?.imageURL === 'function'
    ? { ...options, _gallery: Array.isArray(options.gallery) ? options.gallery : [] }
    : options;
  const inline = (nodes) => inlineNodes(nodes, renderOpts);
  return parseMarkdown(text, { relativeLinks: !!renderOpts?.source, images: typeof renderOpts?.imageURL === 'function' }).map(function block(b) {
    switch (b.type) {
      case 'code': return codeBlock(b);
      case 'heading': return h(`div.sv-h.sv-h${Math.min(b.level, 4)}`, { role: 'heading', 'aria-level': String(b.level + 2) }, ...inline(b.inline));
      case 'list': return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {}, ...b.items.map((it) => h('li', ...inline(it))));
      case 'quote': return h('blockquote', ...b.blocks.map(block));
      case 'table': return tableBlock(b, inline);
      case 'rule': return h('hr');
      default: return h('p', ...inline(b.inline));
    }
  });
}
