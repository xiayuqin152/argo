// Markdown is the persisted document. ProseMirror nodes retain source ranges;
// unchanged subtrees never pass through a Markdown serializer.
import { Schema, tableNodes, fromMarkdown, toMarkdown, gfm, gfmFromMarkdown, gfmToMarkdown, math, mathFromMarkdown, mathToMarkdown, frontmatter, frontmatterFromMarkdown } from '../vendor/rich-markdown/rich-markdown.mjs';
import { applySourceInput } from './text-edit-model.js';
import { looksLikeNonMathSpan } from './markdown-model.js';

const origin = { default: null };
const block = (spec) => ({ ...spec, attrs: { ...spec.attrs, origin } });
const textblock = (tag, extra = {}) => block({ content: 'inline*', group: 'block', toDOM: () => [tag, 0], ...extra });
export const safeDestination = (s) => typeof s === 'string' && !!s && !/[\u0000-\u0020\u007f]/.test(s) && !s.startsWith('//') && (!/^[a-z][\w+.-]*:/i.test(s) || /^(https?:|mailto:)/i.test(s));
const tables = tableNodes({ tableGroup: 'block', cellContent: 'paragraph', cellAttributes: { align: { default: null, getFromDOM: (el) => el.style.textAlign || null, setDOMAttr: (v, attrs) => { if (v) attrs.style = `text-align: ${v}`; } } } });
export const richSchema = new Schema({
  nodes: {
    doc: { content: 'block+' },
    paragraph: textblock('p'),
    heading: textblock('h2', { attrs: { level: { default: 2 } }, defining: true, toDOM: (n) => ['h' + n.attrs.level, 0] }),
    blockquote: block({ content: 'block+', group: 'block', defining: true, toDOM: () => ['blockquote', 0] }),
    bullet_list: block({ content: 'list_item+', group: 'block', toDOM: () => ['ul', 0] }),
    ordered_list: block({ content: 'list_item+', group: 'block', attrs: { order: { default: 1 } }, toDOM: (n) => ['ol', { start: n.attrs.order }, 0] }),
    list_item: block({ content: 'paragraph block*', defining: true, attrs: { checked: { default: null } }, toDOM: (n) => ['li', n.attrs.checked === null ? {} : { 'data-checked': String(n.attrs.checked) }, 0] }),
    code_block: block({ content: 'text*', marks: '', group: 'block', code: true, defining: true, attrs: { language: { default: '' } }, toDOM: () => ['pre', ['code', 0]] }),
    math_block: block({ content: 'text*', marks: '', group: 'block', code: true, defining: true, toDOM: () => ['pre', { class: 'rmd-math' }, 0] }),
    source_block: block({ content: 'text*', marks: '', group: 'block', code: true, defining: true, isolating: true, attrs: { syntax: { default: '源文' } }, toDOM: () => ['pre', { class: 'rmd-source' }, 0] }),
    horizontal_rule: block({ group: 'block', toDOM: () => ['hr'] }),
    ...Object.fromEntries(Object.entries(tables).map(([key, spec]) => [key, block(spec)])),
    text: { group: 'inline' },
    hard_break: { inline: true, group: 'inline', selectable: false, toDOM: () => ['br'] },
    image: { inline: true, group: 'inline', atom: true, attrs: { src: {}, alt: { default: '' }, title: { default: null } }, toDOM: (n) => ['img', { alt: n.attrs.alt, title: n.attrs.title }] },
    inline_math: { inline: true, group: 'inline', atom: true, attrs: { value: {} }, toDOM: (n) => ['span', { class: 'rmd-inline-math' }, n.attrs.value] },
  },
  marks: {
    em: { toDOM: () => ['em', 0] }, strong: { toDOM: () => ['strong', 0] }, strike: { toDOM: () => ['s', 0] },
    link: { attrs: { href: {}, title: { default: null } }, inclusive: false, toDOM: (m) => ['a', { href: safeDestination(m.attrs.href) ? m.attrs.href : null, title: m.attrs.title, rel: 'noopener noreferrer' }, 0] },
    code: { code: true, toDOM: () => ['code', 0] },
  },
});

const parseRawAST = (text) => fromMarkdown(text, { extensions: [gfm(), math(), frontmatter(['yaml', 'toml'])], mdastExtensions: [gfmFromMarkdown(), mathFromMarkdown(), frontmatterFromMarkdown(['yaml', 'toml'])] });

function isInvalidSingleDollarMath(rawSpan, val, prevCh, nextCh, afterTail) {
  if (!rawSpan.startsWith('$') || rawSpan.startsWith('$$')) return false;
  if (!val || /^\s/.test(val) || (val.length > 1 && /\s$/.test(val))) return true;
  if (val.endsWith('\\')) return true;
  if (/[A-Za-z0-9$\\]/.test(prevCh) || /\d/.test(nextCh) || nextCh === '$') return true;
  if (/^[A-Za-z]/.test(nextCh) && !/^(?:th|st|nd|rd|s)(?![A-Za-z])/i.test(afterTail)) return true;
  if (typeof looksLikeNonMathSpan === 'function' && looksLikeNonMathSpan(val)) return true;
  return false;
}

const MD_BACKSLASH_UNESCAPE_RE = /\\([!"#$%&'()*+,\-./:;<=>?@[\\\]^_`{|}~])/g;

function scanInlineMathInPlainRun(node, source) {
  if (!node?.position || node.position.start.line !== node.position.end.line) return [node];
  const baseOff = node.position.start.offset;
  const endOff = node.position.end.offset;
  const raw = source.slice(baseOff, endOff);
  if ((!raw.includes('\\(') && !raw.includes('$')) || raw.includes('&')) return [node];
  const unescapePlain = raw === node.value
    ? (seg) => seg
    : (seg) => seg.replace(MD_BACKSLASH_UNESCAPE_RE, '$1');
  if (raw !== node.value && unescapePlain(raw) !== node.value) return [node];
  const line = node.position.start.line;
  const baseCol = node.position.start.column;
  const posAt = (idx) => ({ line, column: baseCol + idx, offset: baseOff + idx });
  const out = [];
  let textStart = 0;
  let i = 0;
  const flushText = (to) => {
    if (to > textStart) {
      out.push({
        type: 'text',
        value: unescapePlain(raw.slice(textStart, to)),
        position: { start: posAt(textStart), end: posAt(to) },
      });
    }
  };
  while (i < raw.length) {
    if (raw[i] === '\\' && raw[i + 1] === '(' && (i === 0 || raw[i - 1] !== '\\')) {
      const close = raw.indexOf('\\)', i + 2);
      if (close > i + 2) {
        const inner = raw.slice(i + 2, close).trim();
        if (inner) {
          flushText(i);
          out.push({
            type: 'inlineMath',
            value: inner,
            position: { start: posAt(i), end: posAt(close + 2) },
          });
          i = textStart = close + 2;
          continue;
        }
      }
    }
    if (raw[i] === '$' && raw[i + 1] !== '$' && (i === 0 || raw[i - 1] !== '\\')) {
      let close = -1;
      for (let j = i + 1; j < raw.length; j++) {
        if (raw[j] === '\\') { j++; continue; }
        if (raw[j] === '$') { close = j; break; }
      }
      if (close > i + 1) {
        const spanRaw = raw.slice(i, close + 1);
        const inner = raw.slice(i + 1, close);
        const prevCh = baseOff + i > 0 ? source[baseOff + i - 1] : '';
        const nextCh = baseOff + close + 1 < source.length ? source[baseOff + close + 1] : '';
        const afterTail = source.slice(baseOff + close + 1, baseOff + close + 7);
        if (!isInvalidSingleDollarMath(spanRaw, inner, prevCh, nextCh, afterTail)) {
          flushText(i);
          out.push({
            type: 'inlineMath',
            value: inner,
            position: { start: posAt(i), end: posAt(close + 1) },
          });
          i = textStart = close + 1;
          continue;
        }
      }
    }
    i++;
  }
  if (!out.length) return [node];
  flushText(raw.length);
  return out;
}

function refineRichMathAST(ast, source) {
  const refineInlineList = (list) => {
    if (!Array.isArray(list) || !list.length) return list;
    let demotedAny = false;
    const pass1 = list.map((child) => {
      if (!child?.position) return child;
      if (child.type === 'inlineMath') {
        const s = child.position.start.offset;
        const e = child.position.end.offset;
        const rawSpan = source.slice(s, e);
        const prevCh = s > 0 ? source[s - 1] : '';
        const nextCh = e < source.length ? source[e] : '';
        const afterTail = source.slice(e, e + 6);
        if (isInvalidSingleDollarMath(rawSpan, child.value, prevCh, nextCh, afterTail)) {
          demotedAny = true;
          return { type: 'text', value: rawSpan, position: child.position, _demoted: true };
        }
        return child;
      }
      if (Array.isArray(child.children)) {
        child.children = refineInlineList(child.children);
      }
      return child;
    });
    const merged = [];
    for (const item of pass1) {
      const prev = merged.at(-1);
      if (demotedAny && prev?.type === 'text' && item?.type === 'text'
        && prev.position?.end?.offset === item.position?.start?.offset
        && (prev._demoted || item._demoted)) {
        prev.value += item.value;
        prev.position = { start: prev.position.start, end: item.position.end };
        prev._demoted = true;
      } else {
        merged.push(item);
      }
    }
    return merged.flatMap((item) => {
      if (item?.type === 'text') {
        delete item._demoted;
        return scanInlineMathInPlainRun(item, source);
      }
      return [item];
    });
  };

  const walkBlockContainer = (container) => {
    if (!Array.isArray(container?.children)) return;
    container.children = container.children.map((node) => {
      if (!node?.position) return node;
      if (node.type === 'paragraph' && node.position.start.column === 1) {
        const raw = source.slice(node.position.start.offset, node.position.end.offset);
        const m = /^ {0,3}\\\[[ \t]*\r?\n([\s\S]*?)\r?\n {0,3}\\\][ \t]*$/.exec(raw);
        if (m && !/(?:^|\n) {0,3}\\\][ \t]*(?:\r?\n|$)/.test(m[1])) {
          return {
            type: 'math',
            value: m[1].replace(/\r\n/g, '\n'),
            position: node.position,
          };
        }
      }
      if (node.type === 'paragraph' || node.type === 'heading' || node.type === 'tableCell') {
        node.children = refineInlineList(node.children);
      } else if (node.type === 'blockquote' || node.type === 'list' || node.type === 'listItem' || node.type === 'table' || node.type === 'tableRow') {
        walkBlockContainer(node);
      }
      return node;
    });
  };

  walkBlockContainer(ast);
  return ast;
}
const children = (node) => Array.from({ length: node.childCount }, (_, i) => node.child(i));
function sameNonOriginAttrs(a, b) {
  if (a === b) return true;
  if (!a || !b) return false;
  for (const k in a) {
    if (k === 'origin') continue;
    const av = a[k], bv = b[k];
    if (av === bv) continue;
    if (av && bv && typeof av === 'object' && typeof bv === 'object') {
      if (JSON.stringify(av) !== JSON.stringify(bv)) return false;
    } else return false;
  }
  for (const k in b) {
    if (k !== 'origin' && !(k in a) && b[k] !== undefined) return false;
  }
  return true;
}
const rawHandler = (n) => n.value;
const printExtensions = [gfmToMarkdown(), mathToMarkdown()];
const print = (ast, options = {}) => toMarkdown(ast, { extensions: printExtensions, handlers: { rawSource: rawHandler }, bullet: '-', fences: true, listItemIndent: 'one', ...options }).replace(/\n$/, '');
const inlineSize = (a) => a.children ? a.children.reduce((n, c) => n + inlineSize(c), 0) : ['text', 'inlineCode'].includes(a.type) ? a.value.length : 1;
const offsetInRaw = (raw, index) => {
  let at = 0;
  for (let n = 0; n < index; n++, at++) if (raw[at] === '\r' && raw[at + 1] === '\n') at++;
  return at;
};

function phrasing(node) {
  const out = [];
  for (const child of children(node)) {
    let a;
    switch (child.type.name) {
      case 'text': a = { type: 'text', value: child.text }; break;
      case 'hard_break': a = { type: 'break' }; break;
      case 'image': a = { type: 'image', url: child.attrs.src, alt: child.attrs.alt, title: child.attrs.title }; break;
      case 'inline_math': a = { type: 'inlineMath', value: child.attrs.value }; break;
      default: throw new Error(`无法序列化行内节点 ${child.type.name}`);
    }
    for (const mark of [...child.marks].reverse()) {
      const type = { em: 'emphasis', strong: 'strong', strike: 'delete', link: 'link', code: 'inlineCode' }[mark.type.name];
      if (type === 'inlineCode') {
        if (child.isText) a = { type, value: child.text };
      } else a = { type, children: [a], ...(type === 'link' ? { url: mark.attrs.href, title: mark.attrs.title } : {}) };
    }
    // Merge adjacent identical mark wrappers (e.g. text on both sides of an image).
    const prev = out.at(-1);
    if (a.children && prev?.type === a.type && prev.url === a.url && prev.title === a.title) prev.children.push(...a.children);
    else out.push(a);
  }
  return out;
}

function asAST(node) {
  const c = () => children(node).map(asAST);
  switch (node.type.name) {
    case 'paragraph': return { type: 'paragraph', children: phrasing(node) };
    case 'heading': return { type: 'heading', depth: node.attrs.level, children: phrasing(node) };
    case 'blockquote': return { type: 'blockquote', children: c() };
    case 'bullet_list': case 'ordered_list': return { type: 'list', ordered: node.type.name === 'ordered_list', start: node.attrs.order || 1, spread: false, children: c() };
    case 'list_item': return { type: 'listItem', checked: node.attrs.checked, spread: false, children: c() };
    case 'code_block': return { type: 'code', lang: node.attrs.language || null, value: node.textContent };
    case 'math_block': return { type: 'math', value: node.textContent };
    case 'source_block': return { type: 'rawSource', value: node.textContent };
    case 'horizontal_rule': return { type: 'thematicBreak' };
    case 'table': return { type: 'table', align: children(node.firstChild).map((n) => n.attrs.align), children: c() };
    case 'table_row': return { type: 'tableRow', children: c() };
    case 'table_header': case 'table_cell': return { type: 'tableCell', children: phrasing(node.firstChild) };
    default: throw new Error(`无法序列化块 ${node.type.name}`);
  }
}

export class MarkdownDocument {
  constructor(source) {
    this.source = String(source); this.records = new Map(); this.nextID = 0;
    this.eol = this.source.includes('\r\n') ? '\r\n' : '\n';
    // The BOM belongs to the document, not to the first block's lifetime.
    this.bom = this.source.startsWith('\ufeff') ? '\ufeff' : '';
    const ast = parseRawAST(this.source);
    // micromark consumes a leading BOM before counting source offsets.
    // Translate every range back into the original byte-preserving string.
    if (this.bom) {
      const shift = (n) => { if (n.position) { n.position.start.offset++; n.position.end.offset++; } n.children?.forEach(shift); };
      shift(ast);
    }
    refineRichMathAST(ast, this.source);
    this.ast = ast;
    this._patchCache = new WeakMap();
    this._canonicalCache = new WeakMap();
    this._patchUsedCanonical = new WeakSet();
    this._hasSourceBlock = new WeakSet();
    const nodes = ast.children.map((n) => this.convert(n));
    this.doc = richSchema.node('doc', null, nodes.length ? nodes : [richSchema.node('paragraph')]);
    let end = this.bom.length, prevOrigin = 0;
    for (const n of nodes) {
      const r = this.records.get(n.attrs.origin);
      r.before = this.source.slice(end, r.start);
      r.prevOrigin = prevOrigin;
      prevOrigin = n.attrs.origin;
      end = r.end;
    }
    this.tail = this.source.slice(end);
  }
  remember(ast, type, extra = {}, content = null) {
    const id = ++this.nextID;
    const node = richSchema.node(type, { ...extra, origin: id }, content);
    if (type === 'source_block' || (Array.isArray(content) && content.some((c) => this._hasSourceBlock.has(c)))) {
      this._hasSourceBlock.add(node);
    }
    const r = { start: ast.position.start.offset, end: ast.position.end.offset, ast, node };
    this.records.set(id, r);
    if (['paragraph', 'heading', 'table_header', 'table_cell'].includes(type)) {
      const first = ast.children?.[0], last = ast.children?.at(-1);
      if (first) {
        r.inlineStart = first.position.start.offset;
        r.inlineEnd = last.position.end.offset;
      } else if (type === 'table_header' || type === 'table_cell') {
        const rawCell = this.source.slice(r.start, r.end);
        const leadPipe = /^[ \t]*\|[ \t]?/.exec(rawCell);
        r.inlineStart = r.start + (leadPipe ? leadPipe[0].length : rawCell.search(/\S|$/));
        r.inlineEnd = r.inlineStart;
      } else {
        r.inlineStart = r.start + this.source.slice(r.start, r.end).search(/\S|$/);
        r.inlineEnd = r.inlineStart;
      }
      r.inlineSpans = [];
      const walk = (nodes, at = 0) => {
        for (const n of nodes) {
          const end = at + inlineSize(n);
          r.inlineSpans.push({ ast: n, from: at, to: end });
          if (n.children) walk(n.children, at);
          at = end;
        }
      };
      walk(ast.children || []);
    }
    return node;
  }
  inline(nodes, marks = []) {
    return nodes.flatMap((a) => {
      const withMark = (name, options) => this.inline(a.children, [...marks, richSchema.mark(name, options)]);
      switch (a.type) {
        case 'text': return a.value ? [richSchema.text(a.value, marks)] : [];
        case 'emphasis': return withMark('em');
        case 'strong': return withMark('strong');
        case 'delete': return withMark('strike');
        case 'link': if (!safeDestination(a.url)) throw new Error('不支持的链接'); return withMark('link', { href: a.url, title: a.title });
        case 'inlineCode': return a.value ? [richSchema.text(a.value, [...marks, richSchema.mark('code')])] : [];
        case 'break': return [richSchema.node('hard_break', null, null, marks)];
        case 'image': if (!safeDestination(a.url)) throw new Error('不支持的图片地址'); return [richSchema.node('image', { src: a.url, alt: a.alt || '', title: a.title }, null, marks)];
        case 'inlineMath': return [richSchema.node('inline_math', { value: a.value }, null, marks)];
        default: throw new Error(`保留源文语法 ${a.type}`);
      }
    });
  }
  convert(a) {
    const raw = () => this.remember(a, 'source_block', { syntax: ({ yaml: 'front matter', toml: 'front matter', html: 'HTML', definition: '引用定义' })[a.type] || a.type }, this.source.slice(a.position.start.offset, a.position.end.offset) ? richSchema.text(this.source.slice(a.position.start.offset, a.position.end.offset)) : null);
    const blocks = () => a.children.map((n) => this.convert(n));
    try {
      switch (a.type) {
        case 'paragraph': {
          // Multi-line container prefixes are outside the inline grammar. A
          // source block keeps them intact until that syntax can be edited
          // without losing the quote/list continuation indentation.
          const prefixed = a.position.start.column > 1 && a.children.some((n) => n.position.start.line !== n.position.end.line);
          if (prefixed) return raw();
          return this.remember(a, 'paragraph', {}, this.inline(a.children));
        }
        case 'heading': {
          if (a.position.start.column > 1 && a.position.start.line !== a.position.end.line) return raw();
          return this.remember(a, 'heading', { level: a.depth }, this.inline(a.children));
        }
        case 'blockquote': {
          const content = blocks();
          return content.some((n) => this._hasSourceBlock.has(n)) ? raw() : this.remember(a, 'blockquote', {}, content);
        }
        case 'list': {
          const leadPrefix = a.position.start.column > 1
            ? this.source.slice(a.position.start.offset - (a.position.start.column - 1), a.position.start.offset)
            : '';
          if (leadPrefix.includes('>')) return raw();
          const content = blocks();
          const unsupported = content.some((n) => this._hasSourceBlock.has(n));
          return unsupported ? raw() : this.remember(a, a.ordered ? 'ordered_list' : 'bullet_list', a.ordered ? { order: a.start || 1 } : {}, content);
        }
        case 'listItem': {
          const content = blocks();
          if (!content.length || content[0].type.name !== 'paragraph') return raw();
          return this.remember(a, 'list_item', { checked: a.checked ?? null }, content);
        }
        case 'code': {
          // Indented code, container-prefixed multi-line fences, info-string
          // metadata and open fences remain source blocks so editing preserves
          // container continuation prefixes and syntax.
          if (a.position.start.column > 1 && a.position.start.line !== a.position.end.line) return raw();
          const source = this.source.slice(a.position.start.offset, a.position.end.offset);
          const fence = /^( {0,3})(`{3,}|~{3,})[^\r\n]*\r?\n/.exec(source);
          if (!fence || a.meta || !new RegExp(`(?:^|\\n) {0,3}${fence[2][0]}{${fence[2].length},}[ \\t]*$`).test(source)) return raw();
          return this.remember(a, 'code_block', { language: a.lang || '' }, a.value ? richSchema.text(a.value) : null);
        }
        case 'math': {
          const source = this.source.slice(a.position.start.offset, a.position.end.offset);
          const fence = /^( {0,3})(\${2,}|\\\[)[^\r\n]*\r?\n/.exec(source);
          if (!fence || a.meta) return raw();
          const closePrefix = a.position.start.column > 1 ? '(?:[ \\t]*>[ \\t]*)* {0,3}' : ' {0,3}';
          const closePattern = fence[2] === '\\['
            ? /(?:^|\n) {0,3}\\\][ \t]*$/
            : new RegExp(`(?:^|\\n)${closePrefix}\\${fence[2][0]}{${fence[2].length},}[ \\t]*$`);
          if (!closePattern.test(source)) return raw();
          return this.remember(a, 'math_block', {}, a.value ? richSchema.text(a.value) : null);
        }
        case 'thematicBreak': return this.remember(a, 'horizontal_rule');
        case 'table': {
          if (a.position.start.column > 1 && a.position.start.line !== a.position.end.line) return raw();
          const width = a.children[0].children.length;
          if (a.children.some((r) => r.children.length !== width)) return raw();
          const rows = a.children.map((row, i) => this.remember(row, 'table_row', {}, row.children.map((cell, j) => {
            const para = this.remember(cell, 'paragraph', {}, this.inline(cell.children));
            return this.remember(cell, i ? 'table_cell' : 'table_header', { align: a.align[j] || null }, [para]);
          })));
          return this.remember(a, 'table', {}, rows);
        }
        default: return raw();
      }
    } catch (e) {
      // Unsupported inline/child syntax is a visible source block, never an
      // incomplete rich representation. Programming errors still surface.
      if (/^(保留源文语法|不支持的)/.test(e.message) || e instanceof RangeError) return raw();
      throw e;
    }
  }
  canonical(node) {
    const cached = this._canonicalCache.get(node);
    if (cached !== undefined) return cached;
    const colWidth = (s, startCol = 0) => {
      let col = startCol;
      for (const ch of s) col = ch === '\t' ? col + (4 - (col % 4)) : col + 1;
      return col - startCol;
    };
    const ast = asAST(node);
    let text;
    if (node.type.name === 'list_item') {
      const r = this.records.get(node.attrs.origin), marker = r && /^(\d+[.)]|[-*+])([ \t]+)/.exec(this.source.slice(r.start, r.end));
      const ordered = !!marker && /^\d/.test(marker[1]);
      text = print({ type: 'list', ordered, start: ordered ? parseInt(marker[1], 10) : null, children: [ast] }, ordered ? { bulletOrdered: marker[1].at(-1) } : { bullet: marker?.[1] || '-' });
      if (marker) {
        const lineStart = Math.max(this.bom.length, this.source.lastIndexOf('\n', r.start - 1) + 1);
        const leadCols = colWidth(this.source.slice(lineStart, r.start));
        const width = /^(?:\d+[.)]|[-*+])[ \t]+/.exec(text)[0].length;
        const wantCols = colWidth(marker[0], leadCols);
        text = text.replace(/^(?:\d+[.)]|[-*+])[ \t]+/, marker[0]);
        if (wantCols > width) text = text.replace(/\n/g, '\n' + ' '.repeat(wantCols - width));
      }
    } else text = print(ast);
    const out = node.type.name === 'source_block' ? text : text.replace(/\r?\n/g, this.eol);
    this._canonicalCache.set(node, out);
    return out;
  }
  patchList(node, r) {
    const prefixCols = (s, startCol = 0) => {
      let col = startCol;
      for (const ch of s) col = ch === '\t' ? col + (4 - (col % 4)) : col + 1;
      return col - startCol;
    };
    const old = children(r.node), positions = new Map(old.map((n, i) => [n.attrs.origin, i]));
    const first = this.records.get(old[0].attrs.origin);
    const raw = this.source.slice(first.start, first.end), marker = /^(\d+[.)]|[-*+])([ \t]+)/.exec(raw);
    const listLineStart = Math.max(this.bom.length, this.source.lastIndexOf('\n', r.start - 1) + 1);
    const indentCols = prefixCols(this.source.slice(listLineStart, r.start));
    const indent = ' '.repeat(indentCols), used = new Set();
    const style = marker ? marker[1] : '-';
    let out = '';
    for (const [i, item] of children(node).entries()) {
      const oldIndex = positions.get(item.attrs.origin), ir = this.records.get(item.attrs.origin);
      const reusable = oldIndex !== undefined && !used.has(item.attrs.origin);
      let gap = i ? this.eol + indent : '';
      if (i && reusable && oldIndex > 0) gap = this.source.slice(this.records.get(old[oldIndex - 1].attrs.origin).end, ir.start);
      let value;
      if (reusable) {
        used.add(item.attrs.origin); value = this.patch(item);
        // Structural edits inside an existing item can change its children;
        // keep that item's original marker even when its body is reserialized.
        const own = /^(\d+[.)]|[-*+])([ \t]+)/.exec(this.source.slice(ir.start, ir.end));
        if (own) value = value.replace(/^(\d+[.)]|[-*+])([ \t]+)/, own[0]);
        if (indent && this._patchUsedCanonical.has(item)) value = value.replace(/\r?\n/g, this.eol + indent);
      } else {
        const nextMarker = /^\d/.test(style) ? `${(node.attrs.order || 1) + i}${style.at(-1)}` : style;
        const nextPrefix = nextMarker + (marker?.[2] || ' ');
        const canon = this.canonical(item);
        const oldPrefix = /^(?:\d+[.)]|[-*+])[ \t]+/.exec(canon)?.[0] || '';
        const oldCols = prefixCols(oldPrefix, indentCols);
        const nextCols = prefixCols(nextPrefix, indentCols);
        const extra = nextCols > oldCols ? ' '.repeat(nextCols - oldCols) : '';
        value = canon.replace(/^(?:\d+[.)]|[-*+])[ \t]+/, nextPrefix);
        value = value.replace(/\r?\n/g, () => `${this.eol}${indent}${extra}`);
      }
      out += gap + value;
    }
    return out;
  }
  patchTable(node, r) {
    const oldRows = children(r.node), headerRecord = this.records.get(oldRows[0].attrs.origin);
    const afterHeader = this.source.slice(headerRecord.end, r.end);
    const match = /^(\r\n|\n|\r)([^\r\n]+)(\r\n|\n|\r)?/.exec(afterHeader);
    if (!match) { this._patchUsedCanonical.add(node); return this.canonical(node); }
    const delimiter = match[2], parts = delimiter.split('|');
    const left = /^\s*$/.test(parts[0]) ? parts.shift() + '|' : '';
    const right = /^\s*$/.test(parts.at(-1)) ? '|' + parts.pop() : '';
    const columns = new Map(), cellRows = new Map();
    for (const row of oldRows) children(row).forEach((cell, i) => { columns.set(cell.attrs.origin, i); cellRows.set(cell.attrs.origin, row); });
    const rows = children(node);
    const mapping = children(node.firstChild).map((cell, i) => {
      for (const row of rows) { const oldColumn = columns.get(row.child(i).attrs.origin); if (oldColumn !== undefined) return oldColumn; }
      return null;
    });
    const sameColumns = mapping.length === parts.length && mapping.every((n, i) => n === i);
    const needOuterPipe = mapping.length === 1 && !sameColumns;
    const ruleLeft = needOuterPipe && !left ? '|' : left;
    const ruleRight = needOuterPipe && !left && !right ? '|' : right;
    const rule = sameColumns ? delimiter : ruleLeft + mapping.map((col, i) => col === null ? ({ left: ':---', right: '---:', center: ':---:' })[node.firstChild.child(i).attrs.align] || '---' : parts[col]).join('|') + ruleRight;
    const rowText = (row) => {
      const rr = this.records.get(row.attrs.origin);
      const originalRow = rr && this.source.slice(rr.start, rr.end);
      const template = originalRow || this.source.slice(headerRecord.start, headerRecord.end);
      const prefix = /^[ \t]*\|/.exec(template)?.[0] || '', suffix = /\|[ \t]*$/.exec(template)?.[0] || '';
      const rowPrefix = needOuterPipe && !prefix ? '|' : prefix;
      const rowSuffix = needOuterPipe && !prefix && !suffix ? '|' : suffix;
      return rowPrefix + children(row).map((cell) => {
        const cr = this.records.get(cell.attrs.origin);
        if (!cr || !columns.has(cell.attrs.origin)) return ' ' + print({ type: 'tableCell', children: phrasing(cell.firstChild) }) + ' ';
        if (!cr.node.content.eq(cell.content) && !cr.ast.children?.length) {
          return ' ' + print({ type: 'tableCell', children: phrasing(cell.firstChild) }) + ' ';
        }
        const value = cr.node.content.eq(cell.content) ? this.source.slice(cr.start, cr.end) : this.patchInline(cell, cr);
        const column = columns.get(cell.attrs.origin), oldRow = cellRows.get(cell.attrs.origin);
        let body = value;
        if (column === 0 && prefix) body = body.slice(prefix.length);
        else if (column > 0 && body.startsWith('|')) body = body.slice(1);
        if (column === oldRow.childCount - 1 && suffix && body.endsWith(suffix)) body = body.slice(0, -suffix.length);
        return body;
      }).join('|') + rowSuffix;
    };
    return rowText(rows[0]) + match[1] + rule + (rows.length > 1 ? (match[3] || this.eol) + rows.slice(1).map(rowText).join(this.eol) : '');
  }
  patchInline(node, r) {
    const inline = node.isTextblock ? node : node.firstChild;
    if (node.type.name === 'heading' && (!r.ast.children?.length || !inline.content.size)) {
      this._patchUsedCanonical.add(node);
      return this.canonical(node);
    }
    const previous = r.node.isTextblock ? r.node : r.node.firstChild;
    const start = previous.content.findDiffStart(inline.content);
    const end = previous.content.findDiffEnd(inline.content);
    if (start === null || !end) return this.source.slice(r.start, r.end);
    const overlap = start - Math.min(end.a, end.b);
    if (overlap > 0) { end.a += overlap; end.b += overlap; }
    const delta = end.b - end.a;
    const container = r.ast.type === 'tableCell' ? 'tableCell' : 'paragraph';
    const spans = r.inlineSpans.filter((s) => s.from <= start && s.to >= end.a).sort((a, b) => (a.to - a.from) - (b.to - b.from));
    for (const span of spans) {
      const a = span.ast;
      if (a.type !== 'text') continue;
      const now = inline.content.cut(span.from, span.to + delta), old = previous.content.cut(span.from, span.to);
      if (now.childCount === 0) continue;
      const sameMarks = children({ childCount: now.childCount, child: (i) => now.child(i) }).every((n) => n.isText && n.sameMarkup(old.firstChild));
      if (!sameMarks) continue;
      const raw = this.source.slice(a.position.start.offset, a.position.end.offset);
      let value = now.textBetween(0, now.size);
      const hasMarks = (old.firstChild?.marks?.length || 0) > 0;
      if (hasMarks && (/[[\]*_~`\\$<>]/.test(value) || /^\s|\s$/.test(value))) continue;
      const from = start - span.from, oldTo = end.a - span.from, newTo = end.b - span.from;
      const atSecondaryLine = a.position.start.line > r.ast.position.start.line;
      const hasLineStart = a.position.start.column === 1 || span.from === 0 || a.value.includes('\n') || value.includes('\n');
      const blockTriggerAtLineStart = hasLineStart && (
        /^(?: {0,3}(?:#{1,6}(?:[ \t]|$)|(?:[-*+]|\d{1,9}[.)])(?:[ \t]|$)|>\s?|`{3,}|~{3,}|(?:\*[ \t]*){3,}$|(?:-[ \t]*){3,}$|(?:_[ \t]*){3,}$))/m.test(value)
        || /\n {0,3}(?:=+|-+)[ \t]*$/m.test(value)
        || (atSecondaryLine && /^ {0,3}(?:=+|-+)[ \t]*$/m.test(value))
      );
      if (!blockTriggerAtLineStart && raw.replace(/\r\n?/g, '\n') === a.value && !(start > span.from && a.value[start - span.from - 1] === '\\')) {
        const inserted = value.slice(from, newTo);
        // Give the serializer the surrounding word context: a space typed at
        // the end of a heading is not a leading space of a fresh paragraph.
        const head = from && a.value[from - 1] !== '\n' ? 'a' : '';
        const tail = oldTo < a.value.length && a.value[oldTo] !== '\n' ? 'a' : '';
        const escaped = inserted ? print({ type: container, children: [{ type: 'text', value: head + inserted + tail }] }).slice(head.length, tail ? -tail.length : undefined) : '';
        value = raw.slice(0, offsetInRaw(raw, from)) + escaped.replace(/\r?\n/g, this.eol) + raw.slice(offsetInRaw(raw, oldTo));
      } else value = print({ type: container, children: [{ type: 'text', value }] }).replace(/\r?\n/g, this.eol);
      return this.source.slice(r.start, a.position.start.offset) + value + this.source.slice(a.position.end.offset, r.end);
    }
    // A mark/image/link edit rewrites only the touched top-level inline nodes.
    let at = 0;
    const top = (r.ast.children || []).map((a) => { const span = { ast: a, from: at, to: at + inlineSize(a) }; at = span.to; return span; });
    const touched = top.filter((s) => s.to > start && s.from < end.a || start === end.a && s.from <= start && s.to >= start);
    if (touched.length) {
      const first = touched[0], last = touched.at(-1);
      const fragment = inline.content.cut(first.from, last.to + delta);
      const value = print({ type: container, children: phrasing(schemaParagraph(fragment)) });
      return this.source.slice(r.start, first.ast.position.start.offset) + value.replace(/\r?\n/g, this.eol) + this.source.slice(last.ast.position.end.offset, r.end);
    }
    const value = print({ type: container, children: phrasing(inline) });
    return this.source.slice(r.start, r.inlineStart) + value.replace(/\r?\n/g, this.eol) + this.source.slice(r.inlineEnd, r.end);
  }
  patch(node) {
    const cached = this._patchCache.get(node);
    if (cached !== undefined) return cached;
    const out = this._patch(node);
    this._patchCache.set(node, out);
    return out;
  }
  _patch(node) {
    const r = this.records.get(node.attrs.origin);
    if (!r || node.type !== r.node.type) { this._patchUsedCanonical.add(node); return this.canonical(node); }
    const original = this.source.slice(r.start, r.end);
    if (node.eq(r.node)) return original;
    if (node.type.name === 'source_block') return node.textContent;
    const sameAttrs = sameNonOriginAttrs(node.attrs, r.node.attrs);
    if (sameAttrs && node.type.name === 'table') return this.patchTable(node, r);
    if (sameAttrs && ['bullet_list', 'ordered_list'].includes(node.type.name) && (node.childCount !== r.node.childCount || children(node).some((n, i) => n.attrs.origin !== r.node.child(i).attrs.origin))) return this.patchList(node, r);
    if (sameAttrs && (node.type.name === 'code_block' || node.type.name === 'math_block') && r.ast.position.start.column === 1) {
      const opening = /^( {0,3})(`{3,}|~{3,}|\${2,}|\\\[)[^\r\n]*\r?\n/.exec(original);
      if (opening) {
        const close = original.lastIndexOf('\n');
        const closingLine = original.slice(close + 1);
        const marker = opening[2];
        const validClose = marker === '\\['
          ? /^ {0,3}\\\][ \t]*$/.test(closingLine)
          : new RegExp(`^ {0,3}\\${marker[0]}{${marker.length},}[ \\t]*$`).test(closingLine);
        const collision = marker === '\\['
          ? /(?:^|\n) {0,3}\\\][ \t]*(?:\r?\n|$)/.test(node.textContent)
          : new RegExp(`^ {0,3}\\${marker[0]}{${marker.length},}[ \\t]*$`, 'm').test(node.textContent);
        if (!collision && validClose && close >= opening[0].length - 1) {
          const rawBody = original.slice(opening[0].length, close + 1), ending = /(?:\r\n|\n|\r)$/.exec(rawBody)?.[0] || this.eol;
          const body = rawBody.replace(/(?:\r\n|\n|\r)$/, '');
          return opening[0] + applySourceInput(body, node.textContent.replace(/\r\n?/g, '\n')) + (node.textContent ? ending : '') + closingLine;
        }
      }
    }
    if (sameAttrs && r.inlineStart !== undefined && (node.isTextblock || node.type.name.startsWith('table_'))) {
      return this.patchInline(node, r);
    }
    const old = children(r.node), now = children(node);
    const taskOnly = node.type.name === 'list_item' && old.length === now.length && node.attrs.origin === r.node.attrs.origin;
    if ((sameAttrs || taskOnly) && old.length === now.length && now.every((n, i) => n.attrs.origin && n.attrs.origin === old[i].attrs.origin && n.type === old[i].type)) {
      let at = r.start, out = '';
      for (const child of now) {
        const cr = this.records.get(child.attrs.origin);
        const childText = this.patch(child);
        if (this._patchUsedCanonical.has(child) && cr.ast.position.start.column > 1 && childText.includes('\n')) {
          this._patchUsedCanonical.add(node);
          return this.canonical(node);
        }
        out += this.source.slice(at, cr.start) + childText; at = cr.end;
      }
      out += this.source.slice(at, r.end);
      if (taskOnly && node.attrs.checked !== r.node.attrs.checked) {
        const marker = /^(\s*(?:[-+*]|\d+[.)])[ \t]+)/;
        if (node.attrs.checked === null) out = out.replace(/^(\s*(?:[-+*]|\d+[.)])[ \t]+)\[[ xX]\][ \t]+/, '$1');
        else if (r.node.attrs.checked === null) out = out.replace(marker, `$1[${node.attrs.checked ? 'x' : ' '}] `);
        else out = out.replace(/^(\s*(?:[-+*]|\d+[.)])[ \t]+)\[[ xX]\]/, `$1[${node.attrs.checked ? 'x' : ' '}]`);
      }
      return out;
    }
    this._patchUsedCanonical.add(node);
    return this.canonical(node);
  }
  serialize(doc = this.doc) {
    if (doc.eq(this.doc)) return this.source;
    const used = new Set(); let out = '', prevOrigin = 0;
    doc.forEach((node, _, index) => {
      const r = this.records.get(node.attrs.origin);
      const reusable = !!(r && r.before !== undefined && node.type === r.node.type && !used.has(node.attrs.origin));
      const gap = reusable && prevOrigin === r.prevOrigin ? r.before : (index ? this.eol + this.eol : '');
      if (reusable) used.add(node.attrs.origin);
      out += gap + (reusable ? this.patch(node) : this.canonical(node));
      prevOrigin = reusable ? node.attrs.origin : null;
    });
    return this.bom + out + this.tail;
  }
}

export const parseRichMarkdown = (source) => new MarkdownDocument(source);
const schemaParagraph = (fragment) => richSchema.nodes.paragraph.create(null, fragment);
