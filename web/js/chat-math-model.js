// Pure Node-testable LaTeX formula classification, width estimation, and strict
// presentation-MathML parser + allowlist sanitizer (zero innerHTML, zero raw HTML).

export const MATHML_NS = 'http://www.w3.org/1998/Math/MathML';
export const SVG_NS = 'http://www.w3.org/2000/svg';

const MATH_LANGS = new Set(['math', 'latex', 'tex']);

export function isMathLanguage(lang) {
  return MATH_LANGS.has(String(lang || '').trim().toLowerCase());
}

const DOC_LATEX_RE = /\\(?:documentclass|usepackage|includeonly|input|bibliography|bibliographystyle)\b|\\begin[ \t\r\n]*\{[ \t\r\n]*(?:document|tikzpicture|pgfpicture|verbatim|lstlisting|minted|tabular|figure|table)[ \t\r\n]*\}|\\(?:chapter|section|subsection|subsubsection|paragraph)(?:[ \t\r\n]*\*)?[ \t\r\n]*\{/;

export function isDocumentLevelLaTeX(text) {
  return DOC_LATEX_RE.test(String(text || ''));
}

// Strip one redundant outer $$...$$ or \[...\] wrapper inside a ```math/latex fence.
export function stripOuterMathDelimiters(text) {
  const raw = String(text ?? '');
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (trimmed.startsWith('$$') && trimmed.endsWith('$$') && trimmed.length > 4) {
    const inner = trimmed.slice(2, -2);
    if (!hasUnescapedDoubleDollar(inner)) return inner.trim();
  }
  if (trimmed.startsWith('\\[') && trimmed.endsWith('\\]') && trimmed.length > 4) {
    const inner = trimmed.slice(2, -2);
    if (!hasUnescapedBracketClose(inner)) return inner.trim();
  }
  return trimmed;
}

function hasUnescapedDoubleDollar(s) {
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\') { i++; continue; }
    if (s[i] === '$' && s[i + 1] === '$') return true;
  }
  return false;
}

function hasUnescapedBracketClose(s) {
  for (let i = 0; i < s.length; i++) {
    if (s[i] === '\\') {
      if (s[i + 1] === ']') return true;
      i++;
    }
  }
  return false;
}

const CTRL_CHARS_REPLACE_RE = /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/g;
const CTRL_CHARS_TEST_RE = /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/;

const LATEX_TEXT_CMD_QUOTES_RE = /(\\(?:text|textrm|textit|textbf|texttt|textsf|mbox|hbox)\s*\{)([^{}]*)(\})/g;

export function sanitizeMathSource(tex) {
  let clean = String(tex ?? '').replace(CTRL_CHARS_REPLACE_RE, '');
  if (clean.includes('``') || clean.includes("''")) {
    clean = clean.replace(LATEX_TEXT_CMD_QUOTES_RE, (_m, open, inner, close) => (
      open + inner.replace(/``/g, '“').replace(/''/g, '”') + close
    ));
  }
  return clean;
}

const ALLOWED_MATHML_TAGS = new Set([
  'math', 'mrow', 'mi', 'mn', 'mo', 'mtext', 'mspace',
  'mfrac', 'msqrt', 'mroot', 'msub', 'msup', 'msubsup',
  'munder', 'mover', 'munderover', 'mtable', 'mtr', 'mtd',
  'mstyle', 'mpadded', 'mphantom', 'menclose',
]);

const DROPPED_SUBTREE_TAGS = new Set(['annotation', 'annotation-xml']);

const ALLOWED_ATTRS = new Set([
  'xmlns', 'display', 'mathvariant', 'mathsize', 'mathcolor', 'mathbackground',
  'displaystyle', 'scriptlevel', 'fence', 'separator', 'stretchy', 'symmetric',
  'maxsize', 'minsize', 'largeop', 'movablelimits', 'accent', 'accentunder',
  'lspace', 'rspace', 'linethickness', 'numalign', 'denomalign', 'bevelled',
  'width', 'height', 'depth', 'voffset', 'columnalign', 'rowalign',
  'columnspacing', 'rowspacing', 'columnlines', 'rowlines', 'frame',
  'framespacing', 'equalrows', 'equalcolumns', 'side', 'minlabelspacing',
  'rowspan', 'columnspan', 'notation', 'class', 'style',
]);

const SAFE_CLASS_RE = /^[A-Za-z0-9_ -]{1,64}$/;
const SAFE_COLOR_RE = /^(?:#[0-9a-fA-F]{3,8}|[A-Za-z]{2,24}|currentColor|transparent)$/;
const SAFE_ATTR_VAL_RE = /^[A-Za-z0-9._+%#(), -]{1,120}$/;
// KaTeX MathML only emits inline style on \pmb (text-shadow) and \fcolorbox / \colorbox (border / background).
const SAFE_STYLE_DECLARATION_RE = /^(?:text-shadow:[ \t]*[0-9.+-]+(?:em|px)[ \t]+[0-9.+-]+(?:em|px)[ \t]+[0-9.+-]+(?:em|px)|border(?:-top|-right|-bottom|-left)?:[ \t]*[0-9.+-]+(?:em|px)[ \t]+(?:solid|dashed|dotted)(?:[ \t]+(?:#[0-9a-fA-F]{3,8}|[A-Za-z]{2,24}))?|background(?:-color)?:[ \t]*(?:#[0-9a-fA-F]{3,8}|[A-Za-z]{2,24})|color:[ \t]*(?:#[0-9a-fA-F]{3,8}|[A-Za-z]{2,24}))$/;

function sanitizeStyleValue(val) {
  const parts = String(val || '').split(';').map((p) => p.trim()).filter(Boolean);
  if (!parts.length || parts.length > 4) return '';
  for (const part of parts) {
    if (!SAFE_STYLE_DECLARATION_RE.test(part)) return '';
  }
  return parts.join('; ');
}

function validateMathAttr(tag, name, rawVal) {
  if (!ALLOWED_ATTRS.has(name)) return null;
  const val = String(rawVal ?? '').trim();
  if (!val || val.length > 160 || CTRL_CHARS_TEST_RE.test(val)) return null;
  if (name === 'xmlns') return tag === 'math' && val === MATHML_NS ? MATHML_NS : null;
  if (name === 'display') return tag === 'math' && (val === 'block' || val === 'inline') ? val : null;
  if (name === 'class') return SAFE_CLASS_RE.test(val) ? val : null;
  if (name === 'mathcolor' || name === 'mathbackground') return SAFE_COLOR_RE.test(val) ? val : null;
  if (name === 'style') {
    const clean = sanitizeStyleValue(val);
    return clean || null;
  }
  if (/url\s*\(|expression\s*\(|javascript:|data:/i.test(val)) return null;
  return SAFE_ATTR_VAL_RE.test(val) ? val : null;
}

const NAMED_ENTITIES = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
  nbsp: ' ',
};

function decodeEntities(raw) {
  if (!raw || !raw.includes('&')) return raw;
  return raw.replace(/&(?:#x([0-9a-fA-F]{1,6})|#([0-9]{1,7})|([a-zA-Z]{2,8}));/g, (full, hex, dec, named) => {
    if (hex || dec) {
      const cp = hex ? parseInt(hex, 16) : parseInt(dec, 10);
      if (!Number.isFinite(cp) || cp <= 0 || cp > 0x10ffff || (cp >= 0xd800 && cp <= 0xdfff)) return '�';
      if (cp < 0x20 && cp !== 0x09 && cp !== 0x0a) return '';
      try { return String.fromCodePoint(cp); } catch { return '�'; }
    }
    return Object.hasOwn(NAMED_ENTITIES, named) ? NAMED_ENTITIES[named] : full;
  });
}

const ATTR_TOKEN_RE = /([A-Za-z_:][A-Za-z0-9_.:-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')/y;
const WS_RE = /\s+/y;

function parseStartTagAttrs(attrSlice, tag) {
  const attrs = [];
  let pos = 0;
  const len = attrSlice.length;
  while (pos < len) {
    WS_RE.lastIndex = pos;
    const ws = WS_RE.exec(attrSlice);
    if (ws) pos = WS_RE.lastIndex;
    if (pos >= len) break;
    ATTR_TOKEN_RE.lastIndex = pos;
    const m = ATTR_TOKEN_RE.exec(attrSlice);
    if (!m) return null;
    pos = ATTR_TOKEN_RE.lastIndex;
    const attrName = m[1].toLowerCase();
    const rawVal = decodeEntities(m[2] ?? m[3] ?? '');
    const cleanVal = validateMathAttr(tag, attrName, rawVal);
    if (cleanVal !== null) attrs.push([attrName, cleanVal]);
  }
  return attrs;
}

const MAX_MATH_DEPTH = 64;
const MAX_MATH_NODES = 4000;

// Parses KaTeX MathML markup into a clean presentation-MathML AST or returns null.
// Drops <annotation>/<annotation-xml>, unwraps <semantics>, and rejects any
// unknown/HTML/SVG tag or malformed markup.
export function parseAndSanitizeMathML(markup, { display = false } = {}) {
  const src = String(markup || '');
  const mathStart = src.indexOf('<math');
  if (mathStart < 0) return null;
  const mathEnd = src.lastIndexOf('</math>');
  if (mathEnd < mathStart) return null;
  const xml = src.slice(mathStart, mathEnd + '</math>'.length);
  const len = xml.length;

  const rootHolder = { tag: '#root', attrs: [], children: [] };
  const stack = [rootHolder];
  let skipDepth = 0;
  let skipTag = '';
  let nodeCount = 0;
  let i = 0;

  while (i < len) {
    const lt = xml.indexOf('<', i);
    if (lt < 0) {
      if (stack.length !== 1) return null;
      break;
    }
    if (lt > i && skipDepth === 0) {
      const text = decodeEntities(xml.slice(i, lt));
      if (text) {
        const top = stack[stack.length - 1];
        if (top === rootHolder) {
          if (text.trim()) return null;
        } else {
          if (++nodeCount > MAX_MATH_NODES) return null;
          top.children.push({ type: 'text', text });
        }
      }
    }
    if (lt + 1 >= len) return null;
    const next = xml[lt + 1];
    if (next === '!' || next === '?') return null; // Forbid comments, CDATA, DOCTYPE, PIs

    // Find closing '>' respecting quotes.
    let gt = lt + 1;
    let quote = '';
    while (gt < len) {
      const ch = xml[gt];
      if (quote) {
        if (ch === quote) quote = '';
      } else if (ch === '"' || ch === "'") {
        quote = ch;
      } else if (ch === '>') {
        break;
      }
      gt++;
    }
    if (gt >= len) return null;

    const inside = xml.slice(lt + 1, gt).trim();
    i = gt + 1;
    if (!inside) return null;

    if (inside[0] === '/') {
      const closeName = inside.slice(1).trim().toLowerCase();
      if (!closeName) return null;
      if (skipDepth > 0) {
        if (closeName === skipTag) {
          skipDepth--;
          if (skipDepth === 0) skipTag = '';
        }
        continue;
      }
      const top = stack.pop();
      if (!top || top === rootHolder || top.tag !== closeName) return null;
      continue;
    }

    const selfClosing = inside.endsWith('/');
    const core = selfClosing ? inside.slice(0, -1).trim() : inside;
    const nameMatch = /^([A-Za-z][A-Za-z0-9:-]*)/.exec(core);
    if (!nameMatch) return null;
    const tag = nameMatch[1].toLowerCase();
    const attrSlice = core.slice(nameMatch[0].length);

    if (skipDepth > 0) {
      if (!selfClosing && tag === skipTag) skipDepth++;
      continue;
    }

    if (DROPPED_SUBTREE_TAGS.has(tag)) {
      if (!selfClosing) {
        skipDepth = 1;
        skipTag = tag;
      }
      continue;
    }

    if (tag === 'semantics') {
      if (!selfClosing) {
        if (stack.length + 1 > MAX_MATH_DEPTH) return null;
        // Transparent wrapper: children attach straight onto parent's children array!
        const parent = stack[stack.length - 1];
        if (parent === rootHolder) return null;
        stack.push({ tag: 'semantics', attrs: [], children: parent.children });
      }
      continue;
    }

    if (!ALLOWED_MATHML_TAGS.has(tag)) return null;
    if (stack[stack.length - 1] === rootHolder && (tag !== 'math' || rootHolder.children.length > 0)) {
      return null;
    }
    if (tag === 'math' && stack[stack.length - 1] !== rootHolder) return null;
    if (stack.length + 1 > MAX_MATH_DEPTH) return null;
    if (++nodeCount > MAX_MATH_NODES) return null;

    const attrs = parseStartTagAttrs(attrSlice, tag);
    if (!attrs) return null;

    const elem = { type: 'element', tag, attrs, children: [] };
    stack[stack.length - 1].children.push(elem);
    if (!selfClosing) stack.push(elem);
  }

  if (skipDepth !== 0 || stack.length !== 1 || rootHolder.children.length !== 1) return null;
  const mathRoot = rootHolder.children[0];
  if (mathRoot.tag !== 'math') return null;

  const normalized = [['xmlns', MATHML_NS]];
  if (display) normalized.push(['display', 'block']);
  for (const [k, v] of mathRoot.attrs) {
    if (k === 'xmlns' || k === 'display') continue;
    normalized.push([k, v]);
  }
  mathRoot.attrs = normalized;
  return mathRoot;
}

export function buildMathMLDOM(tree, doc = typeof document !== 'undefined' ? document : null) {
  if (!tree || !doc) return null;
  const createEl = typeof doc.createElementNS === 'function'
    ? (tag) => doc.createElementNS(MATHML_NS, tag)
    : (tag) => doc.createElement(tag);
  const build = (node) => {
    if (node.type === 'text') return doc.createTextNode(node.text);
    const el = createEl(node.tag);
    for (let i = 0; i < node.attrs.length; i++) {
      const [k, v] = node.attrs[i];
      el.setAttribute(k, v);
    }
    for (let i = 0; i < node.children.length; i++) {
      const child = build(node.children[i]);
      if (typeof el.appendChild === 'function') el.appendChild(child);
      else el.append(child);
    }
    return el;
  };
  return build(tree);
}

// ---------- Strict KaTeX HTML + inline SVG allowlist parser & DOM builder ----------

export const MAX_MATH_TEX_LENGTH = 10000;

export function getKaTeXRenderOptions(displayMode = false, { throwOnError = false } = {}) {
  return {
    output: 'html',
    displayMode: !!displayMode,
    throwOnError: !!throwOnError,
    trust: false,
    strict: 'ignore',
    maxExpand: 1000,
    maxSize: 100,
    errorColor: '#e05252',
  };
}

export function extractKaTeXErrorMessage(markup) {
  const src = String(markup || '').trim();
  if (!src.startsWith('<span') || !/\bkatex-error\b/.test(src.slice(0, 120))) return '';
  const gt = src.indexOf('>');
  if (gt < 0) return '公式语法错误';
  const m = /\btitle=(?:"([^"]*)"|'([^']*)')/i.exec(src.slice(0, gt));
  const raw = decodeEntities(m ? (m[1] ?? m[2] ?? '') : '');
  const cleaned = raw.replace(/^(?:ParseError:\s*)?(?:KaTeX parse error:\s*)?/i, '').trim();
  return cleaned || '公式语法错误';
}

const KATEX_SPAN_CLASS_RE = /^[A-Za-z0-9_ -]{1,120}$/;
const KATEX_DIM_RE = /^-?(?:\d+(?:\.\d+)?|\.\d+)(?:em|ex|px|%)?$/;
const KATEX_CALC_WIDTH_RE = /^calc\(100%[ \t]+-[ \t]+(?:\d+(?:\.\d+)?|\.\d+)em\)$/;
const KATEX_MULTI_DIM_RE = /^-?(?:\d+(?:\.\d+)?|\.\d+)(?:em|ex|px|%)?(?:[ \t]+-?(?:\d+(?:\.\d+)?|\.\d+)(?:em|ex|px|%)?){0,3}$/;
const KATEX_BORDER_STYLE_RE = /^(?:solid|dashed|dotted|none)(?:[ \t]+(?:solid|dashed|dotted|none)){0,3}$/;
const KATEX_TEXT_SHADOW_RE = /^-?(?:\d+(?:\.\d+)?|\.\d+)(?:em|px)[ \t]+-?(?:\d+(?:\.\d+)?|\.\d+)(?:em|px)[ \t]+-?(?:\d+(?:\.\d+)?|\.\d+)(?:em|px)$/;
const KATEX_VIEWBOX_RE = /^-?\d+(?:\.\d+)?[ \t]+-?\d+(?:\.\d+)?[ \t]+\d+(?:\.\d+)?[ \t]+\d+(?:\.\d+)?$/;
const KATEX_PRESERVE_AR_RE = /^[A-Za-z0-9 ]{1,32}$/;
const KATEX_PATH_D_RE = /^[MmLlHhVvCcSsQqTtAaZz0-9.,+\- \t\r\n]{1,32768}$/;

const KATEX_DIM_PROPS = new Set([
  'height', 'width', 'min-width', 'max-width', 'top', 'bottom', 'left', 'vertical-align',
  'margin-left', 'margin-right', 'margin-top', 'margin-bottom',
  'padding-left', 'padding-right', 'border-bottom-width', 'border-top-width', 'border-right-width', 'border-left-width',
]);

function sanitizeKaTeXStyle(rawStyle) {
  const parts = String(rawStyle || '').split(';').map((p) => p.trim()).filter(Boolean);
  if (!parts.length || parts.length > 16) return '';
  const kept = [];
  for (const part of parts) {
    const colon = part.indexOf(':');
    if (colon <= 0) return '';
    const prop = part.slice(0, colon).trim().toLowerCase();
    const val = part.slice(colon + 1).trim();
    if (!val || val.length > 120 || CTRL_CHARS_TEST_RE.test(val)) return '';
    if (KATEX_DIM_PROPS.has(prop)) {
      if (prop === 'width' ? !(KATEX_DIM_RE.test(val) || KATEX_CALC_WIDTH_RE.test(val)) : !KATEX_DIM_RE.test(val)) return '';
    } else if (prop === 'border-width' || prop === 'margin' || prop === 'padding') {
      if (!KATEX_MULTI_DIM_RE.test(val)) return '';
    } else if (prop === 'position') {
      if (val !== 'relative' && val !== 'absolute' && val !== 'static') return '';
    } else if (prop === 'border-style' || prop === 'border-right-style' || prop === 'border-left-style' || prop === 'border-top-style' || prop === 'border-bottom-style') {
      if (!KATEX_BORDER_STYLE_RE.test(val)) return '';
    } else if (prop === 'color' || prop === 'background-color' || prop === 'border-color') {
      if (!SAFE_COLOR_RE.test(val)) return '';
    } else if (prop === 'text-shadow') {
      if (!KATEX_TEXT_SHADOW_RE.test(val)) return '';
    } else {
      return '';
    }
    kept.push(`${prop}:${val}`);
  }
  return kept.join(';');
}

function validateKaTeXHTMLAttr(tag, rawName, rawVal) {
  const val = String(rawVal ?? '').trim();
  if (CTRL_CHARS_TEST_RE.test(val)) return null;
  const lower = rawName.toLowerCase();

  if (tag === 'span') {
    if (lower === 'class') return val && KATEX_SPAN_CLASS_RE.test(val) ? ['class', val] : null;
    if (lower === 'aria-hidden') return val === 'true' ? ['aria-hidden', 'true'] : null;
    if (lower === 'style') {
      const s = sanitizeKaTeXStyle(val);
      return s ? ['style', s] : null;
    }
    return null;
  }

  if (tag === 'svg') {
    if (lower === 'xmlns') return val === SVG_NS ? ['xmlns', SVG_NS] : null;
    if (lower === 'width' || lower === 'height') return KATEX_DIM_RE.test(val) ? [lower, val] : null;
    if (lower === 'viewbox') return KATEX_VIEWBOX_RE.test(val) ? ['viewBox', val] : null;
    if (lower === 'preserveaspectratio') return KATEX_PRESERVE_AR_RE.test(val) ? ['preserveAspectRatio', val] : null;
    if (lower === 'style') {
      const s = sanitizeKaTeXStyle(val);
      return s ? ['style', s] : null;
    }
    return null;
  }

  if (tag === 'path') {
    if (lower === 'd') return KATEX_PATH_D_RE.test(val) ? ['d', val] : null;
    return null;
  }

  if (tag === 'line') {
    if (lower === 'x1' || lower === 'y1' || lower === 'x2' || lower === 'y2' || lower === 'stroke-width') {
      return KATEX_DIM_RE.test(val) ? [lower, val] : null;
    }
    return null;
  }

  return null;
}

function parseKaTeXTagAttrs(attrSlice, tag) {
  const attrs = [];
  let pos = 0;
  const len = attrSlice.length;
  while (pos < len) {
    WS_RE.lastIndex = pos;
    const ws = WS_RE.exec(attrSlice);
    if (ws) pos = WS_RE.lastIndex;
    if (pos >= len) break;
    ATTR_TOKEN_RE.lastIndex = pos;
    const m = ATTR_TOKEN_RE.exec(attrSlice);
    if (!m) return null;
    pos = ATTR_TOKEN_RE.lastIndex;
    const rawVal = decodeEntities(m[2] ?? m[3] ?? '');
    const pair = validateKaTeXHTMLAttr(tag, m[1], rawVal);
    if (pair) attrs.push(pair);
  }
  return attrs;
}

const MAX_KATEX_DEPTH = 256;
const MAX_KATEX_NODES = 24000;

// Parses KaTeX `output: 'html'` markup into a strictly validated AST allowing ONLY
// `span` (HTML) and `svg` / `path` / `line` (inside `<svg>`), rejecting any other tag.
export function parseAndSanitizeKaTeXHTML(markup) {
  const src = String(markup || '').trim();
  if (!src.startsWith('<span') || !src.endsWith('</span>')) return null;
  const len = src.length;

  const rootHolder = { tag: '#root', svgDepth: 0, attrs: [], children: [] };
  const stack = [rootHolder];
  let nodeCount = 0;
  let i = 0;

  while (i < len) {
    const lt = src.indexOf('<', i);
    if (lt < 0) {
      if (stack.length !== 1) return null;
      break;
    }
    if (lt > i) {
      const text = decodeEntities(src.slice(i, lt));
      if (text) {
        const top = stack[stack.length - 1];
        if (top === rootHolder) {
          if (text.trim()) return null;
        } else {
          if (++nodeCount > MAX_KATEX_NODES) return null;
          top.children.push({ type: 'text', text });
        }
      }
    }
    if (lt + 1 >= len) return null;
    const next = src[lt + 1];
    if (next === '!' || next === '?') return null;

    let gt = lt + 1;
    let quote = '';
    while (gt < len) {
      const ch = src[gt];
      if (quote) {
        if (ch === quote) quote = '';
      } else if (ch === '"' || ch === "'") {
        quote = ch;
      } else if (ch === '>') {
        break;
      }
      gt++;
    }
    if (gt >= len) return null;

    const inside = src.slice(lt + 1, gt).trim();
    i = gt + 1;
    if (!inside) return null;

    if (inside[0] === '/') {
      const closeName = inside.slice(1).trim().toLowerCase();
      const top = stack.pop();
      if (!top || top === rootHolder || top.tag !== closeName) return null;
      continue;
    }

    const selfClosing = inside.endsWith('/');
    const core = selfClosing ? inside.slice(0, -1).trim() : inside;
    const nameMatch = /^([A-Za-z][A-Za-z0-9:-]*)/.exec(core);
    if (!nameMatch) return null;
    const tag = nameMatch[1].toLowerCase();
    const attrSlice = core.slice(nameMatch[0].length);
    const parent = stack[stack.length - 1];

    let svgDepth = parent.svgDepth;
    if (tag === 'span') {
      if (svgDepth > 0) return null;
    } else if (tag === 'svg') {
      if (parent === rootHolder || svgDepth > 0) return null;
      svgDepth = 1;
    } else if (tag === 'path' || tag === 'line') {
      if (svgDepth !== 1) return null;
    } else {
      return null;
    }

    if (parent === rootHolder && rootHolder.children.length > 0) return null;
    if (stack.length + 1 > MAX_KATEX_DEPTH) return null;
    if (++nodeCount > MAX_KATEX_NODES) return null;

    const attrs = parseKaTeXTagAttrs(attrSlice, tag);
    if (!attrs) return null;

    const elem = { type: 'element', tag, svg: svgDepth > 0, svgDepth, attrs, children: [] };
    parent.children.push(elem);
    if (!selfClosing) stack.push(elem);
  }

  if (stack.length !== 1 || rootHolder.children.length !== 1) return null;
  const root = rootHolder.children[0];
  if (root.tag !== 'span') return null;
  const cls = root.attrs.find(([k]) => k === 'class')?.[1] || '';
  if (!/(?:^|\s)katex(?:-display)?(?:\s|$)/.test(cls)) return null;
  return root;
}

export function buildKaTeXDOM(tree, doc = typeof document !== 'undefined' ? document : null) {
  if (!tree || !doc) return null;
  const build = (node) => {
    if (node.type === 'text') return doc.createTextNode(node.text);
    const el = node.svg && typeof doc.createElementNS === 'function'
      ? doc.createElementNS(SVG_NS, node.tag)
      : doc.createElement(node.tag);
    for (let i = 0; i < node.attrs.length; i++) {
      const [k, v] = node.attrs[i];
      el.setAttribute(k, v);
    }
    for (let i = 0; i < node.children.length; i++) {
      const child = build(node.children[i]);
      if (typeof el.appendChild === 'function') el.appendChild(child);
      else el.append(child);
    }
    return el;
  };
  return build(tree);
}

// Compact visual width estimate for table column sizing (inlineEmWidth).
export function estimateMathEmWidth(tex, display = false) {
  if (display) return Infinity;
  const s = String(tex || '');
  if (!s) return 0;
  if (s.includes('\n') || s.includes('\\\\') || /\\begin\s*\{/.test(s)) return Infinity;
  // Collapse LaTeX command names (\alpha, \frac, \Delta) to ~1 glyph and drop structural braces/scripts.
  const compact = s
    .replace(/\\text\s*\{([^}]*)\}/g, '$1')
    .replace(/\\[A-Za-z]+/g, 'M')
    .replace(/[{}_^]/g, '')
    .replace(/\s+/g, ' ')
    .trim();
  let w = 0;
  for (let i = 0; i < compact.length; i++) {
    const c = compact.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff && i + 1 < compact.length) {
      i++;
      w += 1;
      continue;
    }
    w += c >= 0x2e80 ? 1 : 0.58;
  }
  return Math.max(0.6, w);
}
