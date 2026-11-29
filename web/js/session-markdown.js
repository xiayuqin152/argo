// Shared text-node-only Markdown renderer for native session views.
import { h, icon } from './util.js';
import { openExternal } from './bridge.js';
import { toast } from './ui.js';
import { parseMarkdown } from './markdown-model.js';
import { chatSourceFile } from './chat-source-links-model.js';

function inlineNodes(nodes, options) {
  const local = (text, children, markdown = false) => {
    const file = options?.openFile && chatSourceFile(text, options.source, markdown);
    return file ? h('a.chat-source-link', { href: '#', title: `${file.path}${file.line ? ':' + file.line : ''}`, onclick: (e) => { e.preventDefault(); options.openFile(file); } }, ...children) : null;
  };
  return nodes.map((n) => {
    switch (n.type) {
      case 'code': return h('code', local(n.text, [n.text]) || n.text);
      case 'strong': return h('strong', ...inlineNodes(n.children, options));
      case 'em': return h('em', ...inlineNodes(n.children, options));
      case 'link': {
        const children = inlineNodes(n.children);
        if (n.relative) return local(n.href, children, true) || h('span', { title: n.href }, ...children);
        return h('a', { href: n.href, rel: 'noopener noreferrer', target: '_blank', onclick: (e) => { e.preventDefault(); openExternal(n.href); } }, ...children);
      }
      default: return document.createTextNode(n.text);
    }
  });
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
  const inline = (nodes) => inlineNodes(nodes, options);
  return parseMarkdown(text, { relativeLinks: !!options?.source }).map(function block(b) {
    switch (b.type) {
      case 'code': return codeBlock(b);
      case 'heading': return h(`div.sv-h.sv-h${Math.min(b.level, 4)}`, { role: 'heading', 'aria-level': String(b.level + 2) }, ...inline(b.inline));
      case 'list': return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {}, ...b.items.map((it) => h('li', ...inline(it))));
      case 'quote': return h('blockquote', ...b.blocks.map(block));
      case 'table': return h('div.sv-table-wrap', h('table.sv-table',
        h('thead', h('tr', ...b.head.map((c) => h('th', ...inline(c))))),
        h('tbody', ...b.rows.map((r) => h('tr', ...r.map((c) => h('td', ...inline(c))))))));
      case 'rule': return h('hr');
      default: return h('p', ...inline(b.inline));
    }
  });
}
