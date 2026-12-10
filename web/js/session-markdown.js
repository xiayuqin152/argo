// Shared text-node-only Markdown renderer for native session views.
import { h, icon } from './util.js';
import { openExternal } from './bridge.js';
import { toast } from './ui.js';
import { copyText } from './clipboard.js';
import { parseMarkdown } from './markdown-model.js';
import { chatSourceFile } from './chat-source-links-model.js';
import { viewImage } from './images.js';
import { mediaURL, retryImageWithMediaKey } from './page-key.js';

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
  const img = h('img', { src: typeof mediaURL === 'function' ? mediaURL(url) : url, alt, loading: 'lazy', decoding: 'async' });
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
  const onFail = () => {
    btn.classList.add('chat-image-failed');
    btn.title = '图片无法读取或已过期';
    btn.setAttribute('aria-label', '图片无法读取或已过期');
    btn.replaceChildren(h('span.chat-image-failed-icon', icon('image')));
  };
  if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, url, onFail);
  else img.addEventListener('error', onFail, { once: true });
  return btn;
}

export function inlineEmWidth(nodes, limit = Infinity) {
  const bound = limit + 1e-9;
  const walk = (list, w) => {
    if (!list) return w;
    for (let j = 0; j < list.length; j++) {
      const n = list[j];
      if (!n) continue;
      if (n.type === 'br' || n.type === 'image') return Infinity;
      if (n.type === 'strong' || n.type === 'em' || n.type === 'link') {
        w = walk(n.children, w);
        if (!Number.isFinite(w) || w > bound) return w;
        continue;
      }
      const text = n.text || '';
      for (let i = 0; i < text.length; i++) {
        const c = text.charCodeAt(i);
        if (c === 10) return Infinity;
        if (c >= 0xd800 && c <= 0xdbff && i + 1 < text.length) {
          const lo = text.charCodeAt(i + 1);
          if (lo >= 0xdc00 && lo <= 0xdfff) {
            i++;
            w += 1;
            if (w > bound) return w;
            continue;
          }
        }
        w += c >= 0x2e80 ? 1 : 0.55;
        if (w > bound) return w;
      }
    }
    return w;
  };
  return walk(nodes, 0);
}

function tableToTSV(table) {
  const rows = table.rows ? [...table.rows] : table.querySelectorAll('tr');
  return rows.map((tr) => {
    const cells = tr.cells ? [...tr.cells] : tr.querySelectorAll('th, td');
    return cells.map((cell) => (cell.textContent || '').replace(/[\t\r\n]+/g, ' ').trim()).join('\t');
  }).join('\n');
}

function onCopyAnimEnd(e) {
  const btn = e.currentTarget || e.target;
  if (e.target === btn && (!e.animationName || e.animationName === 'chat-copy-hold')) {
    delete btn.dataset.copied;
    btn.removeEventListener?.('animationend', onCopyAnimEnd);
  }
}

function flashMdCopied(btn) {
  if (!btn?.dataset) return;
  if (btn.dataset.copied === 'true') {
    delete btn.dataset.copied;
    void btn.offsetWidth;
  }
  btn.dataset.copied = 'true';
  btn.addEventListener?.('animationend', onCopyAnimEnd);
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
    const labelPath = file ? (file.path || file.relPath || '') : '';
    return file ? h('a.chat-source-link', { href: '#', title: `${labelPath}${file.line ? ':' + file.line : ''}`, onclick: (e) => { e.preventDefault(); options.openFile(file); } }, ...children) : null;
  };
  return nodes.map((n) => {
    switch (n.type) {
      case 'code': {
        const chip = n.text.length > 0 && n.text.length <= 24 && !/\s/.test(n.text);
        const link = options?.inLink ? null : local(n.text, [n.text]);
        if (link || !n.text || options?.inLink) return h('code', chip ? { dataset: { chip: '' } } : null, link || n.text);
        const codeEl = h('code', {
          dataset: chip ? { chip: '', copyCode: '' } : { copyCode: '' },
          title: '点击复制',
          onclick: (e) => {
            if (e && (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey)) return;
            if (codeEl.closest?.('a')) return;
            const sel = typeof document !== 'undefined' && typeof document.getSelection === 'function' ? document.getSelection() : null;
            if (sel && !sel.isCollapsed && String(sel.toString?.() || '').trim()) return;
            Promise.resolve(copyValue(n.text, '已复制')).then((ok) => { if (ok !== false) flashMdCopied(codeEl); });
          },
        }, n.text);
        return codeEl;
      }
      case 'strong': return h('strong', ...inlineNodes(n.children, options));
      case 'em': return h('em', ...inlineNodes(n.children, options));
      case 'image': return markdownImageNode(n, options);
      case 'link': {
        const children = inlineNodes(n.children, { inLink: true });
        if (n.relative) return local(n.href, children, true) || h('span', { title: n.href }, ...children);
        return h('a', { href: n.href, rel: 'noopener noreferrer', target: '_blank', onclick: (e) => { e.preventDefault(); openExternal(n.href); } }, ...children);
      }
      default: return document.createTextNode(n.text);
    }
  });
}

function tableBlock(b, inline) {
  const cell = (tag, nodes, maxEm) => h(tag, inlineEmWidth(nodes, maxEm) <= maxEm ? { dataset: { fit: '' } } : null, ...inline(nodes));
  const table = h('table.sv-table',
    h('thead', h('tr', ...b.head.map((c) => cell('th', c, 9)))),
    h('tbody', ...b.rows.map((r) => h('tr', ...r.map((c) => cell('td', c, 6))))));
  const copy = h('button.icon-btn.sv-table-copy', {
    type: 'button',
    title: '复制表格 (TSV)',
    'aria-label': '复制表格',
    onclick: () => Promise.resolve(copyValue(tableToTSV(table), '已复制表格')).then((ok) => { if (ok !== false) flashMdCopied(copy); }),
  }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
  return h('div.sv-table-wrap', h('div.sv-table-scroll', table), copy);
}

function codeBlock(b) {
  const copy = h('button.icon-btn.sv-copy', {
    type: 'button',
    title: '复制代码',
    'aria-label': '复制代码',
    onclick: () => Promise.resolve(copyValue(b.text, '已复制代码')).then((ok) => { if (ok !== false) flashMdCopied(copy); }),
  }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
  return h('div.sv-code', h('div.sv-code-head', h('span', b.lang || '代码'), copy), h('pre', h('code', b.text)));
}

const GFM_TASK_RE = /^\[([ xX])\]\s+/;

export function renderMarkdown(text, options) {
  const gallery = typeof options?.imageURL === 'function'
    ? (Array.isArray(options.gallery) ? options.gallery : [])
    : null;
  const renderOpts = typeof options?.imageURL === 'function'
    ? { ...options, _gallery: gallery }
    : options;
  const inline = (nodes) => inlineNodes(nodes, renderOpts);
  const cacheOut = Array.isArray(options?.cacheOut) ? options.cacheOut : null;
  const reuse = Array.isArray(options?.reuse) && options.reuse.length ? options.reuse : null;
  const parseOpts = {
    relativeLinks: !!renderOpts?.source,
    images: typeof renderOpts?.imageURL === 'function',
  };
  if (reuse) {
    parseOpts.reuse = reuse;
    if (typeof options.prevText === 'string') parseOpts.prevText = options.prevText;
  }
  if (cacheOut) parseOpts.includeRaw = true;
  const renderBlock = function block(b) {
    switch (b.type) {
      case 'code': return codeBlock(b);
      case 'heading': return h(`div.sv-h.sv-h${Math.min(b.level, 4)}`, { role: 'heading', 'aria-level': String(b.level + 2) }, ...inline(b.inline));
      case 'list': {
        if (!b.ordered) {
          const taskMatch = (it) => (it[0]?.type === 'text' ? GFM_TASK_RE.exec(it[0].text) : null);
          if (b.items.some((it) => !!taskMatch(it))) {
            return h('ul.sv-task-list', ...b.items.map((it) => {
              const m = taskMatch(it);
              if (!m) return h('li', ...inline(it));
              const checked = m[1] !== ' ';
              const restText = it[0].text.slice(m[0].length);
              const tokens = restText ? [{ type: 'text', text: restText }, ...it.slice(1)] : it.slice(1);
              return h('li.sv-task', { dataset: { checked: String(checked) } },
                h('span.sv-task-box', { role: 'img', 'aria-label': checked ? '已完成' : '未完成' }, checked ? icon('check') : null),
                h('span.sv-task-body', ...inline(tokens)));
            }));
          }
        }
        return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {}, ...b.items.map((it) => h('li', ...inline(it))));
      }
      case 'quote': return h('blockquote', ...b.blocks.map(block));
      case 'table': return tableBlock(b, inline);
      case 'rule': return h('hr');
      default: return h('p', ...inline(b.inline));
    }
  };
  return parseMarkdown(text, parseOpts).map((b) => {
    if (b.type === 'reused' && reuse) {
      const prev = reuse[b.index];
      if (prev) {
        if (gallery && prev.galleryItems?.length) gallery.push(...prev.galleryItems);
        if (prev.inlinePaths?.length) options?.onReplayPaths?.(prev.inlinePaths);
        if (cacheOut) cacheOut.push(prev.sealedEnd === b.sealedEnd ? prev : { ...prev, sealedEnd: b.sealedEnd });
        return prev.node;
      }
    }
    const gStart = gallery ? gallery.length : 0;
    const blockPaths = cacheOut && typeof options?._setBlockPaths === 'function' ? [] : null;
    if (blockPaths) options._setBlockPaths(blockPaths);
    let node;
    try {
      node = renderBlock(b);
    } finally {
      if (blockPaths) options._setBlockPaths(null);
    }
    if (cacheOut) {
      cacheOut.push({
        raw: b.raw,
        type: b.type,
        sealedEnd: b.sealedEnd || 0,
        node,
        galleryItems: gallery && gallery.length > gStart ? gallery.slice(gStart) : null,
        inlinePaths: blockPaths && blockPaths.length ? blockPaths : null,
      });
    }
    return node;
  });
}
