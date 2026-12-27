// Pure, Node-testable helpers for ChatUI code blocks, unified diffs, Mermaid
// SVG sanitization, and Markdown table alignment / summary-row detection.
import { numericColumns } from './table-model.js';

const DIFF_LANGS = new Set(['diff', 'patch', 'udiff', 'git-diff']);

export function isDiffLanguage(lang) {
  return DIFF_LANGS.has(String(lang || '').trim().toLowerCase());
}

export function isMermaidLanguage(lang) {
  return String(lang || '').trim().toLowerCase() === 'mermaid';
}

// Classifies each line of a unified diff / patch block:
//   'meta' -> diff --git, index, --- a/..., +++ b/..., similarity, rename
//   'hunk' -> @@ -l,s +l,s @@
//   'add'  -> +... (excluding +++ header)
//   'del'  -> -... (excluding --- header)
//   'ctx'  -> unchanged context line
export function parseDiffLines(text) {
  const lines = String(text ?? '').split('\n');
  return lines.map((line) => {
    if (/^(?:diff --git\b|index [0-9a-f]+\.\.[0-9a-f]+|---\s|\+\+\+\s|new file mode\b|deleted file mode\b|similarity index\b|rename (?:from|to)\b)/i.test(line)) {
      return { kind: 'meta', text: line };
    }
    if (/^@@\s+-\d+(?:,\d+)?\s+\+\d+(?:,\d+)?\s+@@/.test(line)) {
      return { kind: 'hunk', text: line };
    }
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return { kind: 'add', text: line };
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return { kind: 'del', text: line };
    }
    return { kind: 'ctx', text: line };
  });
}

// Parses the GFM separator line (line 2 of table.source) into per-column
// explicit alignments: 'left' | 'center' | 'right' | '' (unspecified).
export function parseTableRuleAlignments(source) {
  const lines = String(source || '').split('\n');
  if (lines.length < 2) return [];
  let rule = lines[1].trim();
  if (rule.startsWith('|')) rule = rule.slice(1);
  if (rule.endsWith('|') && !rule.endsWith('\\|')) rule = rule.slice(0, -1);
  return rule.split('|').map((raw) => {
    const c = raw.trim();
    const left = c.startsWith(':');
    const right = c.endsWith(':');
    if (left && right) return 'center';
    if (right) return 'right';
    if (left) return 'left';
    return '';
  });
}

// Author's explicit GFM alignment wins; unspecified columns auto-right-align
// only when all non-placeholder data cells are unambiguous numbers/units.
export function resolveTableColumnAlignments(table) {
  if (!table?.head?.length) return [];
  const explicit = parseTableRuleAlignments(table.source);
  const numeric = numericColumns(table);
  return table.head.map((_, i) => {
    const exp = explicit[i] || '';
    if (exp) return exp;
    return numeric[i] ? 'right' : '';
  });
}

function cellHasContent(nodes) {
  if (!Array.isArray(nodes) || !nodes.length) return false;
  return nodes.some((n) => (n.children ? cellHasContent(n.children) : Boolean(String(n.text || '').trim())));
}

function cellIsAllStrong(nodes) {
  if (!Array.isArray(nodes) || !nodes.length) return false;
  let sawStrong = false;
  for (const n of nodes) {
    if (!n || n.type === 'br') continue;
    if (n.type === 'strong' && cellHasContent(n.children)) {
      sawStrong = true;
      continue;
    }
    if (n.type === 'text' && !String(n.text || '').trim()) continue;
    return false;
  }
  return sawStrong;
}

// Detects a bold summary footer row (when a table has >= 2 rows and every
// non-empty cell in the last row is wrapped in **bold**).
export function isBoldSummaryRow(rows, rowIndex) {
  if (!Array.isArray(rows) || rows.length < 2 || rowIndex !== rows.length - 1) return false;
  const row = rows[rowIndex];
  if (!Array.isArray(row) || !row.length) return false;
  let nonEmpty = 0;
  for (const cell of row) {
    if (!cellHasContent(cell)) continue;
    nonEmpty++;
    if (!cellIsAllStrong(cell)) return false;
  }
  return nonEmpty > 0;
}

const FORBIDDEN_SVG_TAGS = new Set([
  'script', 'foreignobject', 'iframe', 'frame', 'frameset', 'object', 'embed',
  'applet', 'form', 'input', 'button', 'select', 'textarea', 'option', 'a',
  'audio', 'video', 'source', 'link', 'meta', 'base', 'set', 'animate',
  'animatemotion', 'animatetransform', 'discard', 'handler', 'listener',
]);

const SVG_URL_ATTRS = new Set([
  'fill', 'stroke', 'filter', 'clip-path', 'mask',
  'marker', 'marker-start', 'marker-mid', 'marker-end', 'cursor',
]);

function decodeCssEscapes(raw) {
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

function cleanSvgStyleDeclarations(css) {
  let out = decodeCssEscapes(css);
  for (;;) {
    const next = decodeCssEscapes(out)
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

function findUnquotedChar(str, target, from = 0) {
  let quote = '';
  for (let i = from; i < str.length; i++) {
    const c = str[i];
    if (quote) {
      if (c === quote || c === '\n' || c === '\r' || c === '\f') quote = '';
      continue;
    }
    if (c === '"' || c === "'") { quote = c; continue; }
    if (c === target) return i;
  }
  return -1;
}

function hasUnterminatedCssString(str) {
  let quote = '';
  for (let i = 0; i < str.length; i++) {
    const c = str[i];
    if (quote) {
      if (c === '\n' || c === '\r' || c === '\f') return true;
      if (c === quote) quote = '';
      continue;
    }
    if (c === '"' || c === "'") quote = c;
  }
  return !!quote;
}

function splitTopLevelCssRules(css) {
  const rules = [];
  let start = 0, depth = 0, quote = '', badString = false;
  for (let i = 0; i < css.length; i++) {
    const c = css[i];
    if (quote) {
      if (c === '\n' || c === '\r' || c === '\f') { quote = ''; badString = true; continue; }
      if (c === quote) quote = '';
      continue;
    }
    if (c === '"' || c === "'") { quote = c; continue; }
    if (c === '{') depth++;
    else if (c === '}') {
      if (depth > 0) {
        depth--;
        if (depth === 0) {
          if (!badString) rules.push(css.slice(start, i + 1));
          badString = false;
          start = i + 1;
        }
      } else {
        badString = false;
        start = i + 1;
      }
    }
  }
  return rules;
}

function splitUnquotedCommaList(sel) {
  const parts = [];
  let start = 0, paren = 0, bracket = 0, quote = '';
  for (let i = 0; i < sel.length; i++) {
    const c = sel[i];
    if (quote) {
      if (c === quote || c === '\n' || c === '\r' || c === '\f') quote = '';
      continue;
    }
    if (c === '"' || c === "'") { quote = c; continue; }
    if (c === '(') paren++;
    else if (c === ')' && paren > 0) paren--;
    else if (c === '[') bracket++;
    else if (c === ']' && bracket > 0) bracket--;
    else if (c === ',' && paren === 0 && bracket === 0) {
      parts.push(sel.slice(start, i));
      start = i + 1;
    }
  }
  parts.push(sel.slice(start));
  return parts;
}

function skipRootCompoundQualifiers(s, from) {
  let i = from;
  while (i < s.length) {
    const c = s[i];
    if (c === '.' || c === '#') {
      const m = /^[.#][A-Za-z_-][\w-]*/.exec(s.slice(i));
      if (!m) break;
      i += m[0].length;
    } else if (c === '[') {
      let quote = '';
      i++;
      while (i < s.length) {
        const ch = s[i++];
        if (quote) { if (ch === quote) quote = ''; }
        else if (ch === '"' || ch === "'") quote = ch;
        else if (ch === ']') break;
      }
    } else if (c === ':') {
      const m = /^::?[A-Za-z_-][\w-]*/.exec(s.slice(i));
      if (!m) break;
      i += m[0].length;
      if (s[i] === '(') {
        let depth = 1, quote = '';
        i++;
        while (i < s.length && depth > 0) {
          const ch = s[i++];
          if (quote) { if (ch === quote) quote = ''; }
          else if (ch === '"' || ch === "'") quote = ch;
          else if (ch === '(') depth++;
          else if (ch === ')') depth--;
        }
      }
    } else break;
  }
  return i;
}

function isSafeSvgSelectorPart(part, rootId) {
  const s = part.trim();
  if (!s || hasUnterminatedCssString(s) || /:has\s*\(/i.test(s)) return false;
  if (findUnquotedChar(s, '{') >= 0 || findUnquotedChar(s, '}') >= 0 || findUnquotedChar(s, ';') >= 0) return false;
  if (/(?:^|[\s>+~,])(?:html|body|:root)\b/i.test(s)) return false;
  if (!rootId) return true;
  if (!s.startsWith(`#${rootId}`)) return false;
  const afterId = rootId.length + 1;
  if (afterId < s.length && !/^[\s.[:>+~]/.test(s[afterId])) return false;
  let i = skipRootCompoundQualifiers(s, afterId);
  const hadSpace = i < s.length && /\s/.test(s[i]);
  while (i < s.length && /\s/.test(s[i])) i++;
  if (i >= s.length) return true;
  // Never allow + or ~ sibling combinators directly off #<rootId> (they escape outside the <svg>).
  if (s[i] === '+' || s[i] === '~') return false;
  return hadSpace || s[i] === '>';
}

function cleanSvgStyleText(css, rootId = '') {
  const cleaned = cleanSvgStyleDeclarations(css);
  if (!cleaned.includes('{')) return cleaned;
  const rules = splitTopLevelCssRules(cleaned);
  const kept = [];
  for (const rule of rules) {
    const brace = findUnquotedChar(rule, '{');
    if (brace < 0) continue;
    const sel = rule.slice(0, brace).trim();
    const body = rule.slice(brace + 1, -1);
    if (!sel || sel.startsWith('@') || /:has\s*\(/i.test(sel)) continue;
    if (findUnquotedChar(sel, '}') >= 0 || findUnquotedChar(sel, ';') >= 0) continue;
    if (hasUnterminatedCssString(body) || findUnquotedChar(body, '{') >= 0 || findUnquotedChar(body, '}') >= 0) continue;
    const parts = splitUnquotedCommaList(sel).map((p) => p.trim()).filter(Boolean);
    if (!parts.length || !parts.every((p) => isSafeSvgSelectorPart(p, rootId))) continue;
    kept.push(`${parts.join(', ')}{${body}}`);
  }
  return kept.join('\n');
}

function isSafeSvgPresentationUrl(val) {
  const decoded = decodeCssEscapes(val).trim();
  if (!/(?:url|image-set)\s*\(/i.test(decoded)) return true;
  return /^url\(\s*['"]?#[A-Za-z0-9_.:-]+['"]?\s*\)$/i.test(decoded);
}

function isSafeSvgFragmentRef(val) {
  const s = String(val || '').trim();
  return /^#[A-Za-z0-9_.:-]+$/.test(s);
}

function sanitizeSvgStringFallback(src) {
  // Enforce a single outer <svg ...>...</svg> root with no trailing markup.
  const openMatch = /^<svg(?=[\s/>])/i.exec(src);
  if (!openMatch) return '';
  const closeMatch = /<\/svg\s*>$/i.exec(src);
  if (!closeMatch) return '';
  const withoutLastClose = src.slice(0, closeMatch.index);
  if (/<\/svg\b/i.test(withoutLastClose)) return '';

  let out = src.replace(/<!--[\s\S]*?-->/g, '');
  const forbiddenAlt = [...FORBIDDEN_SVG_TAGS].join('|');
  const tagRest = `(?:[^>"']|"[^"]*"|'[^']*')*`;
  const pairedRe = new RegExp(`<(${forbiddenAlt})(?=[\\s/>])${tagRest}>[\\s\\S]*?<\\/\\1\\s*>`, 'gi');
  const singleRe = new RegExp(`<(?:${forbiddenAlt})(?=[\\s/>])${tagRest}\\/?>`, 'gi');
  let prev;
  do {
    prev = out;
    out = out.replace(pairedRe, '').replace(singleRe, '');
  } while (out !== prev);

  const rootOpen = /^<svg(?=[\s/>])(?:[^>"']|"[^"]*"|'[^']*')*>/i.exec(out)?.[0] || '';
  const rootId = /\bid\s*=\s*(?:"([A-Za-z0-9_.:-]+)"|'([A-Za-z0-9_.:-]+)')/i.exec(rootOpen);
  const svgRootId = rootId?.[1] || rootId?.[2] || '';
  out = out.replace(/(<style(?=[\s>])(?:[^>"']|"[^"]*"|'[^']*')*>)([\s\S]*?)(<\/style\s*>)/gi, (_, open, css, close) => `${open}${cleanSvgStyleText(css, svgRootId)}${close}`);

  out = out.replace(/<([A-Za-z_:][\w:.-]*)((?:[\s/]+(?:[^>"']|"[^"]*"|'[^']*')*)?)>/g, (full, tag, rawAttrs) => {
    const lowerTag = tag.toLowerCase();
    if (FORBIDDEN_SVG_TAGS.has(lowerTag)) return '';
    const selfClosing = /\/\s*$/.test(rawAttrs);
    const attrBody = selfClosing ? rawAttrs.replace(/\/\s*$/, '') : rawAttrs;
    const kept = [];
    const attrRe = /([A-Za-z_:][\w:.-]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>`/]+)))?/g;
    for (const m of attrBody.matchAll(attrRe)) {
      const name = m[1];
      const lower = name.toLowerCase();
      const local = lower.split(':').pop() || lower;
      const rawVal = m[2] ?? m[3] ?? m[4] ?? '';
      if (lower.startsWith('on') || local.startsWith('on') || local === 'srcdoc' || local === 'formaction' || local === 'ping' || local === 'autofocus') continue;
      if (local === 'href' || local === 'src') {
        if (!isSafeSvgFragmentRef(rawVal)) continue;
        kept.push(`href="${rawVal.trim()}"`);
        continue;
      }
      if (SVG_URL_ATTRS.has(local)) {
        if (!isSafeSvgPresentationUrl(rawVal)) continue;
      }
      if (local === 'style') {
        const cleaned = cleanSvgStyleDeclarations(rawVal).replace(/"/g, "'");
        kept.push(`style="${cleaned}"`);
        continue;
      }
      const escaped = String(rawVal).replace(/"/g, '&quot;').replace(/>/g, '&gt;').replace(/</g, '&lt;');
      kept.push(m[2] !== undefined || m[3] !== undefined || m[4] !== undefined ? `${name}="${escaped}"` : name);
    }
    return `<${tag}${kept.length ? ' ' + kept.join(' ') : ''}${selfClosing ? '/>' : '>'}`;
  });

  return out.startsWith('<svg') ? out : '';
}

// Strict DOM-based + fallback SVG sanitizer for Mermaid output.
export function sanitizeMermaidSVG(rawSvg) {
  const src = String(rawSvg || '').trim();
  if (!/^<svg(?=[\s/>])/i.test(src)) return '';

  if (typeof DOMParser === 'function' && typeof XMLSerializer === 'function') {
    try {
      const doc = new DOMParser().parseFromString(src, 'image/svg+xml');
      const root = doc?.documentElement;
      if (!root || root.tagName?.toLowerCase() !== 'svg' || doc.querySelector?.('parsererror')) return '';
      const rootSvgId = root.getAttribute('id') || '';
      const els = [root, ...Array.from(root.querySelectorAll('*'))];
      for (const el of els) {
        const tag = (el.localName || el.tagName || '').toLowerCase();
        if (FORBIDDEN_SVG_TAGS.has(tag)) {
          el.remove();
          continue;
        }
        if (tag === 'style') {
          el.textContent = cleanSvgStyleText(el.textContent, rootSvgId);
        }
        for (const attr of Array.from(el.attributes || [])) {
          const lower = attr.name.toLowerCase();
          const local = (attr.localName || lower.split(':').pop() || lower).toLowerCase();
          if (lower.startsWith('on') || local.startsWith('on') || local === 'srcdoc' || local === 'formaction' || local === 'ping' || local === 'autofocus') {
            el.removeAttribute(attr.name);
            continue;
          }
          if (local === 'href' || local === 'src') {
            if (!isSafeSvgFragmentRef(attr.value)) el.removeAttribute(attr.name);
            continue;
          }
          if (SVG_URL_ATTRS.has(local) && !isSafeSvgPresentationUrl(attr.value)) {
            el.removeAttribute(attr.name);
            continue;
          }
          if (local === 'style') {
            el.setAttribute('style', cleanSvgStyleDeclarations(attr.value));
          }
        }
      }
      return new XMLSerializer().serializeToString(root);
    } catch {
      return '';
    }
  }

  return sanitizeSvgStringFallback(src);
}

// Suffix internal SVG IDs, scoped <style> #id selectors, and #fragment references
// so enlarged modal clones preserve Mermaid styles without colliding with inline IDs.
export function namespaceMermaidSVGIds(svg, suffix) {
  const clean = sanitizeMermaidSVG(svg);
  if (!clean || !suffix) return clean;
  const ids = new Set();
  for (const m of clean.matchAll(/\bid="([A-Za-z0-9_.:-]+)"/g)) ids.add(m[1]);
  if (!ids.size) return clean;
  return clean
    .replace(/(<style(?=[\s>])[^>]*>)([\s\S]*?)(<\/style\s*>)/gi, (_, open, css, close) => {
      const nextCss = css.replace(/(^|[^A-Za-z0-9_.:-])#([A-Za-z0-9_.:-]+)(?![A-Za-z0-9_.:-])/g, (m, pre, id) => (ids.has(id) ? `${pre}#${id}-${suffix}` : m));
      return `${open}${nextCss}${close}`;
    })
    .replace(/\bid="([A-Za-z0-9_.:-]+)"/g, (full, id) => (ids.has(id) ? `id="${id}-${suffix}"` : full))
    .replace(/url\((['"]?)#([A-Za-z0-9_.:-]+)\1\)/g, (full, q, id) => (ids.has(id) ? `url(${q}#${id}-${suffix}${q})` : full))
    .replace(/\b((?:[A-Za-z_:][\w:.-]*:)?href)="#([A-Za-z0-9_.:-]+)"/gi, (full, attr, id) => (ids.has(id) ? `${attr}="#${id}-${suffix}"` : full));
}
