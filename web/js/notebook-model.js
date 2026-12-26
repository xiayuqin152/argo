// Pure zero-DOM model for Jupyter Notebook (.ipynb, nbformat 3 & 4) preview.
// Normalizes cells, attachments, ANSI stream/traceback output, base64 images,
// sanitized SVG, LaTeX, Markdown, and sandboxed HTML rich outputs.

export const MAX_NOTEBOOK_MIB = 20;
export const MAX_NOTEBOOK_CELLS = 500;
const MAX_INLINE_IMAGE_B64 = 4 * Math.ceil((15 * 1024 * 1024) / 3);

const RASTER_MIMES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp'];

// eslint-disable-next-line no-control-regex
const ANSI_ESCAPE_RE = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])/g;

export function joinNotebookMultiline(value) {
  if (typeof value === 'string') return value.replace(/\r\n/g, '\n');
  if (Array.isArray(value)) return value.map((v) => String(v ?? '')).join('').replace(/\r\n/g, '\n');
  return '';
}

export function stripNotebookAnsi(raw) {
  const s = String(raw ?? '');
  if (!s) return '';
  const noAnsi = s.replace(/\r\n/g, '\n').replace(ANSI_ESCAPE_RE, '');
  if (!noAnsi.includes('\r')) return noAnsi;
  return noAnsi.split('\n').map((line) => {
    if (!line.includes('\r')) return line;
    const parts = line.split('\r');
    let buf = '';
    for (let i = 0; i < parts.length; i++) {
      const seg = parts[i];
      if (!seg && i === parts.length - 1) continue;
      buf = seg + buf.slice(seg.length);
    }
    return buf;
  }).join('\n');
}

function cleanBase64Image(mime, raw) {
  const compact = joinNotebookMultiline(raw).replace(/\s+/g, '');
  if (!compact || compact.length > MAX_INLINE_IMAGE_B64) return null;
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(compact)) return null;
  return `data:${mime};base64,${compact}`;
}

const FORBIDDEN_NOTEBOOK_SVG_TAGS = new Set([
  'script', 'foreignobject', 'iframe', 'frame', 'frameset', 'object', 'embed',
  'applet', 'audio', 'video', 'source', 'link', 'meta', 'base', 'a', 'set',
  'animate', 'animatemotion', 'animatetransform', 'discard', 'handler', 'listener', 'mpath',
]);

const NOTEBOOK_SVG_URL_ATTRS = new Set([
  'fill', 'stroke', 'filter', 'clip-path', 'mask',
  'marker', 'marker-start', 'marker-mid', 'marker-end', 'cursor',
]);

function decodeNotebookCssEscapes(raw) {
  let out = String(raw || '');
  for (let pass = 0; pass < 16; pass++) {
    const next = out
      .replace(/\/\*[\s\S]*?(?:\*\/|$)/g, ' ')
      .replace(/\\([0-9a-fA-F]{1,6})(?:\r\n|[\t\n\r\f ])?|\\([^\n\r\f0-9a-fA-F])/g, (_, hex, ch) => {
        if (hex) {
          const cp = parseInt(hex, 16);
          if (!(cp > 0 && cp <= 0x10ffff) || cp <= 0x1f || cp === 0x7f) return ' ';
          return String.fromCodePoint(cp);
        }
        return ch || ' ';
      })
      .replace(/[\x00-\x1f\x7f]/g, ' ');
    if (next === out) break;
    out = next;
  }
  return out.replace(/\\/g, ' ').replace(/\/\*|\*\//g, ' ');
}

function cleanNotebookSvgStyleDecl(css) {
  let out = decodeNotebookCssEscapes(css);
  for (;;) {
    const next = decodeNotebookCssEscapes(out)
      .replace(/@[A-Za-z_-][^{;]*(?:\{[^}]*\}|;|$)/g, ' ')
      .replace(/expression\s*\([^)]*(?:\)|$)/gi, ' ')
      .replace(/javascript\s*:/gi, ' ')
      .replace(/(?:-webkit-)?image-set\s*\([^);}]*(?:\)|(?=[;}])|$)/gi, 'none')
      .replace(/url\s*\(\s*(?!['"]?#[A-Za-z0-9_.:-]+['"]?\s*\))[^);}]*(?:\)|(?=[;}])|$)/gi, 'none')
      .replace(/\bposition\s*:[^;}]*/gi, 'position: static')
      .replace(/\/\*|\*\//g, ' ');
    if (next === out) break;
    out = next;
  }
  return out;
}

function isSafeNotebookSvgPresentationUrl(val) {
  const decoded = decodeNotebookCssEscapes(val).trim();
  if (!/(?:url|image-set)\s*\(/i.test(decoded)) return true;
  return /^url\(\s*['"]?#[A-Za-z0-9_.:-]+['"]?\s*\)$/i.test(decoded);
}

function isSafeNotebookSvgFragmentRef(val) {
  return /^#[A-Za-z0-9_.:-]+$/.test(String(val || '').trim());
}

function decodeXmlEntities(raw) {
  return String(raw || '').replace(/&#x([0-9a-fA-F]+);?|&#([0-9]+);?|&(amp|lt|gt|quot|apos|tab|newline);/gi, (m, hex, dec, named) => {
    if (hex !== undefined || dec !== undefined) {
      const cp = hex !== undefined ? parseInt(hex, 16) : parseInt(dec, 10);
      if (cp >= 0 && cp <= 0x10ffff) return String.fromCodePoint(cp);
      return m;
    }
    const key = named.toLowerCase();
    if (key === 'amp') return '&';
    if (key === 'lt') return '<';
    if (key === 'gt') return '>';
    if (key === 'quot') return '"';
    if (key === 'apos') return "'";
    if (key === 'tab') return '\t';
    if (key === 'newline') return '\n';
    return m;
  });
}

function escapeXmlAttr(val) {
  return String(val || '')
    .replace(/&/g, '&amp;')
    .replace(/"/g, '&quot;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;');
}

function escapeXmlText(val) {
  return String(val || '')
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;');
}

function findTagEndLinear(s, from) {
  let quote = '';
  for (let i = from; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (c === quote) quote = '';
      continue;
    }
    if (c === '"' || c === "'") { quote = c; continue; }
    if (c === '>') return i;
  }
  return -1;
}

function stripSvgPrologLinear(raw) {
  let s = raw.replace(/^﻿/, '').trim();
  let i = 0;
  while (i < s.length) {
    while (i < s.length && /\s/.test(s[i])) i++;
    if (s.startsWith('<!--', i)) {
      const end = s.indexOf('-->', i + 4);
      if (end < 0) return '';
      i = end + 3;
      continue;
    }
    if (s.startsWith('<?', i)) {
      const end = s.indexOf('?>', i + 2);
      if (end < 0) return '';
      i = end + 2;
      continue;
    }
    if (/^<!doctype(?=[\s>])/i.test(s.slice(i, i + 10))) {
      const end = findTagEndLinear(s, i + 9);
      if (end < 0) return '';
      // Reject internal DTD subsets (`<!DOCTYPE svg [<!ENTITY ...>]>`) outright.
      if (s.slice(i, end).includes('[')) return '';
      i = end + 1;
      continue;
    }
    break;
  }
  return s.slice(i).trim();
}

function sanitizeSvgTagAttrsLinear(rawAttrs) {
  const kept = [];
  const n = rawAttrs.length;
  let i = 0;
  while (i < n) {
    while (i < n && /[\s/]/.test(rawAttrs[i])) i++;
    if (i >= n) break;
    const nameStart = i;
    while (i < n && !/[\s=/>"']/.test(rawAttrs[i])) i++;
    if (i === nameStart) { i++; continue; }
    const fullName = rawAttrs.slice(nameStart, i);
    while (i < n && /\s/.test(rawAttrs[i])) i++;
    let rawVal = '';
    if (i < n && rawAttrs[i] === '=') {
      i++;
      while (i < n && /\s/.test(rawAttrs[i])) i++;
      if (i < n && (rawAttrs[i] === '"' || rawAttrs[i] === "'")) {
        const q = rawAttrs[i++];
        const vStart = i;
        const close = rawAttrs.indexOf(q, i);
        if (close < 0) {
          rawVal = rawAttrs.slice(vStart);
          i = n;
        } else {
          rawVal = rawAttrs.slice(vStart, close);
          i = close + 1;
        }
      } else {
        const vStart = i;
        while (i < n && !/[\s/>]/.test(rawAttrs[i])) i++;
        rawVal = rawAttrs.slice(vStart, i);
      }
    }
    if (!/^[A-Za-z_:][\w:.-]*$/.test(fullName)) continue;
    const lowerFull = fullName.toLowerCase();
    const colon = lowerFull.indexOf(':');
    const local = colon >= 0 ? lowerFull.slice(colon + 1) : lowerFull;
    if (lowerFull.startsWith('on') || local.startsWith('on')) continue;
    const decoded = decodeXmlEntities(rawVal);
    if (local === 'href' || local === 'src') {
      if (!isSafeNotebookSvgFragmentRef(decoded)) continue;
      kept.push(`${fullName}="${escapeXmlAttr(decoded.trim())}"`);
      continue;
    }
    if (local === 'style') {
      kept.push(`${fullName}="${escapeXmlAttr(cleanNotebookSvgStyleDecl(decoded))}"`);
      continue;
    }
    if (NOTEBOOK_SVG_URL_ATTRS.has(local) && !isSafeNotebookSvgPresentationUrl(decoded)) continue;
    kept.push(`${fullName}="${escapeXmlAttr(decoded)}"`);
  }
  return kept.length ? ' ' + kept.join(' ') : '';
}

function sanitizeNotebookSvgFallbackLinear(src) {
  if (!/^<svg(?=[\s/>])/i.test(src)) return '';
  let out = '';
  const forbiddenStack = [];
  let i = 0;
  const n = src.length;

  while (i < n) {
    const lt = src.indexOf('<', i);
    if (lt < 0) {
      if (!forbiddenStack.length) out += src.slice(i);
      break;
    }
    if (!forbiddenStack.length && lt > i) {
      out += src.slice(i, lt);
    }
    if (src.startsWith('<!--', lt)) {
      const end = src.indexOf('-->', lt + 4);
      if (end < 0) break;
      i = end + 3;
      continue;
    }
    if (src.startsWith('<?', lt)) {
      const end = src.indexOf('?>', lt + 2);
      if (end < 0) break;
      i = end + 2;
      continue;
    }
    if (src.startsWith('<![CDATA[', lt)) {
      const end = src.indexOf(']]>', lt + 9);
      if (end < 0) break;
      if (!forbiddenStack.length) out += src.slice(lt, end + 3);
      i = end + 3;
      continue;
    }
    if (src[lt + 1] === '!') {
      const end = findTagEndLinear(src, lt + 2);
      if (end < 0) break;
      i = end + 1;
      continue;
    }
    const gt = findTagEndLinear(src, lt + 1);
    if (gt < 0) break;
    const inside = src.slice(lt + 1, gt);
    const m = /^(\/)?\s*([A-Za-z_][\w:.-]*)([\s\S]*)$/.exec(inside);
    if (!m) {
      if (!forbiddenStack.length) out += '&lt;';
      i = lt + 1;
      continue;
    }
    const isClose = Boolean(m[1]);
    const rawName = m[2];
    const rest = m[3] || '';
    const selfClose = !isClose && /\/\s*$/.test(rest);
    const lowerFull = rawName.toLowerCase();
    const colon = lowerFull.indexOf(':');
    const local = colon >= 0 ? lowerFull.slice(colon + 1) : lowerFull;

    if (forbiddenStack.length) {
      if (isClose && forbiddenStack[forbiddenStack.length - 1] === local) {
        forbiddenStack.pop();
      } else if (!isClose && !selfClose && FORBIDDEN_NOTEBOOK_SVG_TAGS.has(local)) {
        forbiddenStack.push(local);
      }
      i = gt + 1;
      continue;
    }

    if (FORBIDDEN_NOTEBOOK_SVG_TAGS.has(local)) {
      if (!isClose && !selfClose) forbiddenStack.push(local);
      i = gt + 1;
      continue;
    }

    if (local === 'style' && !isClose && !selfClose) {
      // Collect raw CSS up to matching </...style> linearly.
      let search = gt + 1;
      let styleEnd = -1;
      let styleCloseAfter = -1;
      while (search < n) {
        const nextLt = src.indexOf('<', search);
        if (nextLt < 0) break;
        const nextGt = findTagEndLinear(src, nextLt + 1);
        if (nextGt < 0) break;
        const cm = /^\/\s*([A-Za-z_][\w:.-]*)\s*$/.exec(src.slice(nextLt + 1, nextGt));
        if (cm) {
          const cFull = cm[1].toLowerCase();
          const cCol = cFull.indexOf(':');
          const cLoc = cCol >= 0 ? cFull.slice(cCol + 1) : cFull;
          if (cLoc === 'style') {
            styleEnd = nextLt;
            styleCloseAfter = nextGt + 1;
            break;
          }
        }
        search = nextGt + 1;
      }
      if (styleEnd < 0) break;
      const safeAttrs = sanitizeSvgTagAttrsLinear(rest);
      const styleRaw = src.slice(gt + 1, styleEnd).trim();
      const rawCss = styleRaw.startsWith('<![CDATA[') && styleRaw.endsWith(']]>')
        ? styleRaw.slice(9, -3)
        : decodeXmlEntities(styleRaw);
      out += `<${rawName}${safeAttrs}>${escapeXmlText(cleanNotebookSvgStyleDecl(rawCss))}</${rawName}>`;
      i = styleCloseAfter;
      continue;
    }

    if (isClose) {
      out += `</${rawName}>`;
    } else {
      const attrsPart = selfClose ? rest.replace(/\/\s*$/, '') : rest;
      const safeAttrs = sanitizeSvgTagAttrsLinear(attrsPart);
      out += `<${rawName}${safeAttrs}${selfClose ? '/>' : '>'}`;
    }
    i = gt + 1;
  }

  return /^<svg(?=[\s/>])/i.test(out) ? out : '';
}

export function sanitizeNotebookSvg(rawSvg) {
  const src = stripSvgPrologLinear(joinNotebookMultiline(rawSvg));
  if (!src || !/^<svg(?=[\s/>])/i.test(src)) return '';

  if (typeof DOMParser === 'function' && typeof XMLSerializer === 'function') {
    const doc = new DOMParser().parseFromString(src, 'image/svg+xml');
    const root = doc?.documentElement;
    if (!root || String(root.localName || '').toLowerCase() !== 'svg') return '';
    if (doc.querySelector?.('parsererror')) return '';

    const nodes = [root, ...root.querySelectorAll('*')];
    for (const el of nodes) {
      const local = String(el.localName || el.tagName || '').toLowerCase();
      if (FORBIDDEN_NOTEBOOK_SVG_TAGS.has(local)) {
        el.remove();
        continue;
      }
      if (local === 'style') {
        el.textContent = cleanNotebookSvgStyleDecl(el.textContent || '');
      }
      for (const attr of [...el.attributes]) {
        const attrName = String(attr.name || '').toLowerCase();
        const attrLocal = String(attr.localName || attrName).toLowerCase();
        const val = String(attr.value || '').trim();
        if (attrName.startsWith('on') || attrLocal.startsWith('on')) {
          el.removeAttributeNode(attr);
          continue;
        }
        if (attrLocal === 'href' || attrLocal === 'src') {
          if (!isSafeNotebookSvgFragmentRef(val)) el.removeAttributeNode(attr);
          continue;
        }
        if (attrLocal === 'style') {
          el.setAttribute(attr.name, cleanNotebookSvgStyleDecl(val));
          continue;
        }
        if (NOTEBOOK_SVG_URL_ATTRS.has(attrLocal) && !isSafeNotebookSvgPresentationUrl(val)) {
          el.removeAttributeNode(attr);
        }
      }
    }
    return new XMLSerializer().serializeToString(root);
  }

  return sanitizeNotebookSvgFallbackLinear(src);
}

function extractAttachments(rawAttachments) {
  const map = new Map();
  if (!rawAttachments || typeof rawAttachments !== 'object') return map;
  for (const [name, bundle] of Object.entries(rawAttachments)) {
    if (!name || !bundle || typeof bundle !== 'object') continue;
    for (const mime of RASTER_MIMES) {
      if (bundle[mime] !== undefined) {
        const uri = cleanBase64Image(mime, bundle[mime]);
        if (uri) { map.set(name, uri); break; }
      }
    }
    if (!map.has(name) && bundle['image/svg+xml'] !== undefined) {
      const cleanSvg = sanitizeNotebookSvg(bundle['image/svg+xml']);
      if (cleanSvg) map.set(name, `data:image/svg+xml;charset=utf-8,${encodeURIComponent(cleanSvg)}`);
    }
  }
  return map;
}

function normalizeMimeBundle(data, metadata) {
  if (!data || typeof data !== 'object') return [];
  const items = [];
  for (const mime of RASTER_MIMES) {
    if (data[mime] !== undefined) {
      const src = cleanBase64Image(mime, data[mime]);
      if (src) {
        const meta = metadata && typeof metadata[mime] === 'object' ? metadata[mime] : null;
        items.push({
          kind: 'image',
          mime,
          src,
          width: Number.isFinite(meta?.width) && meta.width > 0 ? meta.width : 0,
          height: Number.isFinite(meta?.height) && meta.height > 0 ? meta.height : 0,
          alt: typeof data['text/plain'] !== 'undefined' ? stripNotebookAnsi(joinNotebookMultiline(data['text/plain'])).trim() : '',
        });
        return items;
      }
    }
  }
  if (data['image/svg+xml'] !== undefined) {
    const cleanSvg = sanitizeNotebookSvg(data['image/svg+xml']);
    if (cleanSvg) {
      items.push({
        kind: 'image',
        mime: 'image/svg+xml',
        src: `data:image/svg+xml;charset=utf-8,${encodeURIComponent(cleanSvg)}`,
        width: 0,
        height: 0,
        alt: 'SVG output',
      });
      return items;
    }
  }
  if (data['text/latex'] !== undefined || data['application/x-latex'] !== undefined) {
    const tex = joinNotebookMultiline(data['text/latex'] ?? data['application/x-latex']).trim();
    if (tex) {
      items.push({ kind: 'latex', tex });
      return items;
    }
  }
  if (data['text/markdown'] !== undefined) {
    const md = joinNotebookMultiline(data['text/markdown']);
    if (md.trim()) {
      items.push({ kind: 'markdown', text: md });
      return items;
    }
  }
  if (data['text/html'] !== undefined) {
    const html = joinNotebookMultiline(data['text/html']);
    const plain = data['text/plain'] !== undefined ? stripNotebookAnsi(joinNotebookMultiline(data['text/plain'])) : '';
    if (html.trim()) {
      items.push({ kind: 'html', html, plain });
      return items;
    }
  }
  if (data['application/json'] !== undefined) {
    try {
      const formatted = typeof data['application/json'] === 'string'
        ? data['application/json']
        : JSON.stringify(data['application/json'], null, 2);
      items.push({ kind: 'json', text: formatted });
      return items;
    } catch { /* fall through */ }
  }
  if (data['text/plain'] !== undefined) {
    const text = stripNotebookAnsi(joinNotebookMultiline(data['text/plain']));
    if (text) items.push({ kind: 'text', text });
  }
  return items;
}

function normalizeLegacyV3Bundle(out) {
  const bundle = {};
  if (out.png !== undefined) bundle['image/png'] = out.png;
  if (out.jpeg !== undefined) bundle['image/jpeg'] = out.jpeg;
  if (out.gif !== undefined) bundle['image/gif'] = out.gif;
  if (out.svg !== undefined) bundle['image/svg+xml'] = out.svg;
  if (out.latex !== undefined) bundle['text/latex'] = out.latex;
  if (out.html !== undefined) bundle['text/html'] = out.html;
  if (out.json !== undefined) bundle['application/json'] = out.json;
  if (out.text !== undefined) bundle['text/plain'] = out.text;
  return normalizeMimeBundle(bundle, out.metadata);
}

function normalizeOutputs(rawOutputs) {
  if (!Array.isArray(rawOutputs) || !rawOutputs.length) return [];
  const out = [];
  for (const raw of rawOutputs) {
    if (!raw || typeof raw !== 'object') continue;
    const type = String(raw.output_type || '');
    if (type === 'stream') {
      const name = raw.name === 'stderr' ? 'stderr' : 'stdout';
      const text = stripNotebookAnsi(joinNotebookMultiline(raw.text));
      if (!text) continue;
      const prev = out.at(-1);
      if (prev && prev.kind === 'stream' && prev.name === name) {
        prev.text += text;
      } else {
        out.push({ kind: 'stream', name, text });
      }
      continue;
    }
    if (type === 'error' || type === 'pyerr') {
      const ename = String(raw.ename || 'Error');
      const evalue = String(raw.evalue || '');
      const tbRaw = Array.isArray(raw.traceback) ? raw.traceback.join('\n') : String(raw.traceback || '');
      const traceback = stripNotebookAnsi(tbRaw) || [ename, evalue].filter(Boolean).join(': ');
      out.push({ kind: 'error', ename, evalue, text: traceback });
      continue;
    }
    if (type === 'execute_result' || type === 'display_data' || type === 'pyout') {
      const executionCount = Number.isInteger(raw.execution_count)
        ? raw.execution_count
        : (Number.isInteger(raw.prompt_number) ? raw.prompt_number : null);
      const rich = raw.data && typeof raw.data === 'object'
        ? normalizeMimeBundle(raw.data, raw.metadata)
        : normalizeLegacyV3Bundle(raw);
      for (const item of rich) {
        out.push({ ...item, executionCount });
      }
    }
  }
  return out;
}

const NOTEBOOK_HTML_BLOCK_DROP_TAGS = new Set(['script', 'iframe', 'frame', 'frameset', 'object', 'applet']);
const NOTEBOOK_HTML_VOID_DROP_TAGS = new Set(['base', 'embed', 'meta', 'link']);

function findHtmlTagEndLinear(s, from) {
  // HTML5 tag attribute tokenizer: only enter quote mode when `"` or `'`
  // appears as an attribute value opener immediately after `=` + optional ASCII whitespace.
  let state = 'beforeAttr'; // 'beforeAttr' | 'attrName' | 'afterAttrName' | 'beforeVal' | 'unquotedVal'
  let quote = '';
  for (let i = from; i < s.length; i++) {
    const c = s[i];
    if (quote) {
      if (c === quote) { quote = ''; state = 'beforeAttr'; }
      continue;
    }
    if (c === '>') return i;
    const isWs = c === ' ' || c === '\t' || c === '\n' || c === '\r' || c === '\f';
    if (state === 'beforeAttr') {
      if (isWs || c === '/') continue;
      state = 'attrName';
    } else if (state === 'attrName') {
      if (c === '=') state = 'beforeVal';
      else if (isWs) state = 'afterAttrName';
    } else if (state === 'afterAttrName') {
      if (isWs) continue;
      if (c === '=') state = 'beforeVal';
      else if (c === '/') state = 'beforeAttr';
      else state = 'attrName';
    } else if (state === 'beforeVal') {
      if (isWs) continue;
      if (c === '"' || c === "'") { quote = c; }
      else state = 'unquotedVal';
    } else if (state === 'unquotedVal') {
      if (isWs) state = 'beforeAttr';
    }
  }
  return -1;
}

function stripUnsafeNotebookHtml(raw) {
  const s = String(raw || '');
  if (!s.includes('<')) return s;
  let out = '';
  let i = 0;
  const n = s.length;
  while (i < n) {
    const lt = s.indexOf('<', i);
    if (lt < 0) {
      out += s.slice(i);
      break;
    }
    if (lt > i) out += s.slice(i, lt);
    if (s.startsWith('<!--', lt)) {
      const pos = lt + 4;
      if (pos < n && s[pos] === '>') {
        i = pos + 1;
        continue;
      }
      if (pos + 1 < n && s[pos] === '-' && s[pos + 1] === '>') {
        i = pos + 2;
        continue;
      }
      const endStd = s.indexOf('-->', pos);
      const endBang = s.indexOf('--!>', pos);
      if (endStd < 0 && endBang < 0) break;
      if (endStd >= 0 && (endBang < 0 || endStd <= endBang)) i = endStd + 3;
      else i = endBang + 4;
      continue;
    }
    const m = /^<(\/)?([a-z][a-z0-9:-]*)(?=[\t\n\r\f />]|$)/i.exec(s.slice(lt, Math.min(n, lt + 48)));
    if (!m) {
      out += '&lt;';
      i = lt + 1;
      continue;
    }
    const isClose = Boolean(m[1]);
    const tag = m[2].toLowerCase();
    if (NOTEBOOK_HTML_BLOCK_DROP_TAGS.has(tag)) {
      const gt = findHtmlTagEndLinear(s, lt + m[0].length);
      if (gt < 0) break;
      if (isClose) {
        i = gt + 1;
        continue;
      }
      // HTML5 ignores self-closing `/>` on non-void elements like `<script/>`;
      // scan forward once for the matching closing tag, or drop to EOF in O(1).
      let search = gt + 1;
      let closedAt = -1;
      while (search < n) {
        const cLt = s.indexOf('<', search);
        if (cLt < 0) break;
        if (s[cLt + 1] === '/') {
          const cm = /^<\/([a-z][a-z0-9:-]*)(?=[\t\n\r\f >]|$)/i.exec(s.slice(cLt, Math.min(n, cLt + 48)));
          if (cm && cm[1].toLowerCase() === tag) {
            const cGt = findHtmlTagEndLinear(s, cLt + cm[0].length);
            closedAt = cGt < 0 ? n : cGt + 1;
            break;
          }
        }
        search = cLt + 1;
      }
      if (closedAt < 0) break;
      i = closedAt;
      continue;
    }
    if (NOTEBOOK_HTML_VOID_DROP_TAGS.has(tag)) {
      const gt = findHtmlTagEndLinear(s, lt + m[0].length);
      if (gt < 0) break;
      i = gt + 1;
      continue;
    }
    const gt = findHtmlTagEndLinear(s, lt + m[0].length);
    if (gt < 0) break;
    out += s.slice(lt, gt + 1);
    i = gt + 1;
  }
  return out;
}

export function buildNotebookHtmlSrcdoc(htmlFragment) {
  const safeBody = stripUnsafeNotebookHtml(htmlFragment);
  return [
    '<!doctype html><html><head><meta charset="utf-8">',
    "<meta http-equiv=\"Content-Security-Policy\" content=\"default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none';\">",
    '<style>',
    ':root { color-scheme: light dark; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; font-size: 13px; line-height: 1.5; }',
    'body { margin: 8px; overflow: auto; }',
    'table { border-collapse: collapse; font-size: 12px; }',
    'th, td { border: 1px solid rgba(128,128,128,0.3); padding: 4px 8px; text-align: left; }',
    'thead th { background: rgba(128,128,128,0.1); font-weight: 600; }',
    'img, svg { max-width: 100%; height: auto; }',
    '</style></head><body>',
    safeBody,
    '</body></html>',
  ].join('');
}

export function parseNotebook(rawText) {
  let nb;
  try {
    nb = JSON.parse(String(rawText ?? ''));
  } catch (err) {
    return { ok: false, error: `Notebook JSON 解析失败：${err.message}` };
  }
  if (!nb || typeof nb !== 'object' || Array.isArray(nb)) {
    return { ok: false, error: '文件不是有效的 Jupyter Notebook 对象' };
  }
  let rawCells = null;
  if (Array.isArray(nb.cells)) {
    rawCells = nb.cells;
  } else if (Array.isArray(nb.worksheets)) {
    rawCells = nb.worksheets.flatMap((ws) => (Array.isArray(ws?.cells) ? ws.cells : []));
  }
  if (!rawCells) {
    return { ok: false, error: 'Notebook 缺少 cells 列表' };
  }
  const language = String(
    nb.metadata?.kernelspec?.language
    || nb.metadata?.language_info?.name
    || 'python',
  ).trim().toLowerCase() || 'python';
  const kernelDisplayName = String(
    nb.metadata?.kernelspec?.display_name
    || nb.metadata?.kernelspec?.name
    || '',
  ).trim();
  const nbformat = Number.isInteger(nb.nbformat) ? nb.nbformat : 4;
  const totalCells = rawCells.length;
  const truncatedCells = Math.max(0, totalCells - MAX_NOTEBOOK_CELLS);
  const cells = rawCells.slice(0, MAX_NOTEBOOK_CELLS).map((cell, index) => {
    const rawType = String(cell?.cell_type || 'raw').toLowerCase();
    let cellType = rawType === 'code' || rawType === 'markdown' ? rawType : 'raw';
    let source = joinNotebookMultiline(cell?.source ?? cell?.input ?? '');
    if (rawType === 'heading') {
      cellType = 'markdown';
      const level = Math.max(1, Math.min(6, Number(cell?.level) || 1));
      source = `${'#'.repeat(level)} ${source}`;
    }
    const executionCount = Number.isInteger(cell?.execution_count)
      ? cell.execution_count
      : (Number.isInteger(cell?.prompt_number) ? cell.prompt_number : null);
    return {
      index,
      id: typeof cell?.id === 'string' && cell.id ? cell.id : `cell-${index + 1}`,
      cellType,
      source,
      executionCount,
      attachments: cellType === 'markdown' ? extractAttachments(cell?.attachments) : null,
      outputs: cellType === 'code' ? normalizeOutputs(cell?.outputs) : [],
    };
  });
  return {
    ok: true,
    nbformat,
    language,
    kernelDisplayName,
    totalCells,
    truncatedCells,
    cells,
  };
}
