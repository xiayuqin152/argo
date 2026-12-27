// Shared text-node-only Markdown renderer for native session views.
import { h, icon } from './util.js';
import { openExternal } from './bridge.js';
import { toast } from './ui.js';
import { copyText } from './clipboard.js';
import { parseMarkdown, parseInline, safeCodeHttpUrl } from './markdown-model.js';
import { highlight } from './highlight-model.js';
import { safeTSVCell } from './table-model.js';
import { isDiffLanguage, isMermaidLanguage, parseDiffLines, resolveTableColumnAlignments, isBoldSummaryRow } from './chat-code-model.js';
import { renderChatMermaidBlock, openCodeZoomModal } from './chat-mermaid.js';
import { estimateMathEmWidth } from './chat-math-model.js';
import { renderMathBlockNode, renderMathInlineNode, tryRenderFencedMathBlock } from './chat-math.js';
import { chatSourceFile, findProsePathCandidates, settledPathScanText } from './chat-source-links-model.js';
import { viewImage } from './images.js';
import { mediaURL, retryImageWithMediaKey } from './page-key.js';

// Relay bodies are plain text, including any quoted Markdown or links.
export function renderPersonaRelay(text, dataset) {
  return h('aside.chat-relay', { dataset, 'aria-label': 'Persona 转发' },
    h('strong', 'Persona 转发'), h('div', text));
}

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
  const knownDims = typeof resolved === 'object' && resolved && resolved.width > 0 && resolved.height > 0
    ? { width: String(resolved.width), height: String(resolved.height) }
    : {};
  const img = h('img', { src: typeof mediaURL === 'function' ? mediaURL(url) : url, alt, loading: 'lazy', decoding: 'async', ...knownDims });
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
  const settle = typeof options?.onImageSettle === 'function' ? () => options.onImageSettle(btn) : null;
  const onFail = () => {
    btn.classList.add('chat-image-failed');
    btn.title = '图片无法读取或已过期';
    btn.setAttribute('aria-label', '图片无法读取或已过期');
    btn.replaceChildren(h('span.chat-image-failed-icon', icon('image')));
    settle?.();
  };
  if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, url, onFail, settle);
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
      if (n.type === 'math') {
        if (n.display) return Infinity;
        w += typeof estimateMathEmWidth === 'function' ? estimateMathEmWidth(n.text, false) : (n.text?.length || 0) * 0.55;
        if (!Number.isFinite(w) || w > bound) return w;
        continue;
      }
      if (n.type === 'strong' || n.type === 'em' || n.type === 'del' || n.type === 'link') {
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

function extractCellTSVText(node) {
  if (!node) return '';
  if (node.nodeType === 3) return node.nodeValue ?? node.data ?? node._text ?? '';
  const tag = String(node.tagName || node.localName || '').toLowerCase();
  if (tag === 'button') return '';
  if (tag === 'br') return '\n';
  if (node.dataset?.tex !== undefined) return node.dataset.tex;
  const kids = node.childNodes;
  if (!kids || typeof kids.length !== 'number') return node.textContent || '';
  if (kids.length === 0) return node._text ?? node.textContent ?? '';
  let out = '';
  for (let i = 0; i < kids.length; i++) out += extractCellTSVText(kids[i]);
  return out;
}

const TSV_EMPTY_CELL_RE = /^(?:|[-—–]|n\/?a|null)$/i;
const TSV_NUMBER_CELL_RE = /^[+\-−]?(?:\d{1,3}(?:,\d{3})+|\d+)(?:\.\d+)?\s*(?:%|‰|pp|bp|[kmgt]i?b?|ns|us|µs|ms|s|min|h|万|亿|倍|x)?$/i;
function escapeTSVCell(v) {
  if (typeof safeTSVCell === 'function') return safeTSVCell(v);
  return /^[=+\-@]/.test(v) && !TSV_NUMBER_CELL_RE.test(v.trim()) && !TSV_EMPTY_CELL_RE.test(v.trim()) ? "'" + v : v;
}

function tableToTSV(table) {
  const rows = table.rows ? [...table.rows] : [...(table.querySelectorAll?.('tr') || [])];
  return rows.map((tr) => {
    const cells = tr.cells ? [...tr.cells] : [...(tr.querySelectorAll?.('th, td') || [])];
    return cells.map((cell) => escapeTSVCell(extractCellTSVText(cell).replace(/[\t\r\n]+/g, ' ').trim())).join('\t');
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

function hasNonEmptySelection() {
  const sel = typeof document !== 'undefined' && typeof document.getSelection === 'function' ? document.getSelection() : null;
  return !!(sel && !sel.isCollapsed && String(sel.toString?.() || '').trim());
}

// Only suppress pointer clicks whose active selection intersects the link;
// keyboard Enter (detail === 0) and unrelated selections elsewhere still open.
function hasPointerSelectionOn(e, el) {
  if (!e || !(e.detail > 0)) return false;
  const sel = typeof document !== 'undefined' && typeof document.getSelection === 'function' ? document.getSelection() : null;
  if (!sel || sel.isCollapsed || !String(sel.toString?.() || '').trim()) return false;
  if (el && typeof sel.containsNode === 'function') return sel.containsNode(el, true);
  return true;
}

// Pure http(s) URL inside an inline code span (e.g. `https://...`): treated
// as an actionable link instead of copy-only so users can open it in Argo's
// browser, the system browser, or copy it from the shared link menu.
function hasCleanFallbackUrlTail(raw) {
  let paren = 0;
  let bracket = 0;
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i];
    if (ch === '(') paren++;
    else if (ch === ')') { if (--paren < 0) return false; }
    else if (ch === '[') bracket++;
    else if (ch === ']') { if (--bracket < 0) return false; }
  }
  if (paren !== 0 || bracket !== 0) return false;
  return !/[.,;:!?'"*_~]$/.test(raw);
}

function isValidFallbackHost(host) {
  if (!host) return false;
  if (/^\[[0-9a-f:.]+\]$/i.test(host)) return true;
  const trimmed = host.endsWith('.') && host.length > 1 ? host.slice(0, -1) : host;
  if (!trimmed || !/[a-z0-9]/i.test(trimmed)) return false;
  return /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$/i.test(trimmed);
}

function resolveCodeHttpUrl(text) {
  if (typeof safeCodeHttpUrl === 'function') return safeCodeHttpUrl(text);
  const raw = String(text || '').trim();
  if (!raw || !/^https?:\/\/[\x21-\x7e]+$/i.test(raw) || /["'<>\\`{}]/.test(raw)) return '';
  if (/^https?:\/\/[^/?#]*@/i.test(raw) || !hasCleanFallbackUrlTail(raw)) return '';
  if (typeof URL === 'function') {
    try {
      const u = new URL(raw);
      if (u.protocol !== 'http:' && u.protocol !== 'https:') return '';
      if (u.username !== '' || u.password !== '') return '';
      if (!isValidFallbackHost(u.hostname)) return '';
      return u.href;
    } catch { return ''; }
  }
  const parsed = parseMarkdown(raw);
  const first = parsed.length === 1 && parsed[0].type === 'para' && parsed[0].inline?.length === 1 ? parsed[0].inline[0] : null;
  if (!(first?.type === 'link' && !first.relative && first.href)) return '';
  const m = first.href.match(/^https?:\/\/(\[[0-9a-f:.]+\]|[^/:?#]+)/i);
  const host = m ? m[1] : '';
  if (!isValidFallbackHost(host)) return '';
  return first.href;
}

function makeExternalLink(href, children, options, cls = '') {
  const title = typeof options?.linkHint === 'function' ? options.linkHint(href) : '';
  const attrs = {
    href,
    rel: 'noopener noreferrer',
    target: '_blank',
    ...(title ? { title } : {}),
    onauxclick: (e) => {
      if (e?.button === 1) e.preventDefault?.();
    },
    onclick: (e) => {
      if (hasPointerSelectionOn(e, e?.currentTarget)) {
        e?.preventDefault?.();
        return;
      }
      if (typeof options?.openLink === 'function') {
        const handled = options.openLink(href, e);
        if (handled === true) return;
        if (handled === false) {
          e?.preventDefault?.();
          return;
        }
      }
      e?.preventDefault?.();
      openExternal(href);
    },
  };
  if (typeof options?.linkHint === 'function') {
    attrs.onmouseenter = (e) => {
      const next = options.linkHint(href) || '';
      if (e?.currentTarget && next && e.currentTarget.title !== next) e.currentTarget.title = next;
    };
  }
  return h(cls ? `a.${cls}` : 'a', attrs, ...children);
}

function replaceDomNodeWithMany(oldNode, replacementNodes) {
  const parent = oldNode?.parentNode;
  if (!parent || !replacementNodes.length) return;
  if (typeof oldNode.replaceWith === 'function') {
    oldNode.replaceWith(...replacementNodes);
    return;
  }
  if (typeof parent.insertBefore === 'function') {
    for (const r of replacementNodes) parent.insertBefore(r, oldNode);
    oldNode.remove?.();
    return;
  }
  if (Array.isArray(parent.childNodes)) {
    const idx = parent.childNodes.indexOf(oldNode);
    if (idx >= 0) {
      for (const r of replacementNodes) r.parentNode = parent;
      parent.childNodes.splice(idx, 1, ...replacementNodes);
      oldNode.parentNode = null;
    }
  }
}

export function renderInlineNodes(nodes, options) {
  return inlineNodes(nodes, options);
}

export function renderInlineRichText(text, options = null) {
  const s = String(text ?? '');
  if (!s) return [];
  if (typeof parseInline !== 'function') return [s];
  const tokens = parseInline(s, { relativeLinks: Boolean(options?.source), images: false });
  const interactive = options?.interactive !== false;
  const needsInteractiveTextPass = interactive && (
    typeof options?.renderText === 'function'
    || (!options?.inLink && Boolean(options?.openFile && options?.source)
      && typeof findProsePathCandidates === 'function'
      && (typeof options?.checkProseSourceFile === 'function' || typeof options?.onProseSourceCandidate === 'function'))
  );
  if (tokens.length === 1 && tokens[0].type === 'text' && !needsInteractiveTextPass) return [tokens[0].text];
  if (!interactive) {
    const renderInert = (list) => list.flatMap((n) => {
      if (!n) return [];
      switch (n.type) {
        case 'br': return [h('br')];
        case 'code': return [h('code', n.text)];
        case 'math':
          return [typeof renderMathInlineNode === 'function'
            ? renderMathInlineNode(n.text, { display: Boolean(n.display), inLink: true })
            : h(n.display ? 'span.sv-math-inline-display' : 'span.sv-math-inline', { dataset: { tex: n.text } }, h('code.sv-math-pending', n.text))];
        case 'strong': return [h('strong', ...renderInert(n.children))];
        case 'em': return [h('em', ...renderInert(n.children))];
        case 'del': return [h('del', ...renderInert(n.children))];
        case 'link': return [h('span.chat-inline-url', ...renderInert(n.children))];
        default: return [document.createTextNode(n.text || '')];
      }
    });
    return renderInert(tokens);
  }
  return inlineNodes(tokens, options || {});
}

function inlineNodes(nodes, options) {
  const makeAnchor = (file, children) => {
    const labelPath = file ? (file.path || file.relPath || '') : '';
    return h('a.chat-source-link', { href: '#', title: `${labelPath}${file.line ? ':' + file.line : ''}`, onclick: (e) => { e.preventDefault(); options.openFile(file); } }, ...children);
  };
  const local = (text, children, markdown = false) => {
    const file = options?.openFile && typeof chatSourceFile === 'function' && chatSourceFile(text, options.source, markdown);
    return file ? makeAnchor(file, children) : null;
  };
  const makeCopyCodeEl = (rawText, chip) => {
    const codeEl = h('code', {
      dataset: chip ? { chip: '', copyCode: '' } : { copyCode: '' },
      title: '点击复制',
      onclick: (e) => {
        if (codeEl.dataset?.copyCode === undefined) return;
        if (e && (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey)) return;
        if (codeEl.closest?.('a')) return;
        if (hasNonEmptySelection()) return;
        Promise.resolve(copyValue(rawText, '已复制')).then((ok) => { if (ok !== false) flashMdCopied(codeEl); });
      },
    }, rawText);
    return codeEl;
  };
  return (nodes || []).flatMap((n, idx) => {
    switch (n.type) {
      case 'br': return [h('br')];
      case 'code': {
        const chip = n.text.length > 0 && n.text.length <= 24 && !/\s/.test(n.text);
        if (!options?.inLink) {
          const candidate = options?.openFile && typeof chatSourceFile === 'function' ? chatSourceFile(n.text, options.source, false) : null;
          if (candidate) {
            const verdict = typeof options?.checkSourceFile === 'function' ? options.checkSourceFile(candidate) : true;
            if (verdict === true || (verdict && typeof verdict === 'object')) {
              const effectiveFile = verdict && typeof verdict === 'object' ? verdict : candidate;
              return [h('code', chip ? { dataset: { chip: '' } } : null, makeAnchor(effectiveFile, [n.text]))];
            }
            if (verdict === undefined && typeof options?.onCodeSourceCandidate === 'function') {
              const codeEl = makeCopyCodeEl(n.text, chip);
              const promoteToLink = (resolved) => {
                if (codeEl.querySelector?.('a.chat-source-link')) return;
                delete codeEl.dataset.copyCode;
                delete codeEl.dataset.copied;
                codeEl.removeAttribute?.('data-copy-code');
                codeEl.removeAttribute?.('title');
                codeEl.removeEventListener?.('animationend', onCopyAnimEnd);
                const targetFile = resolved && typeof resolved === 'object' ? resolved : candidate;
                codeEl.replaceChildren(makeAnchor(targetFile, [n.text]));
              };
              options.onCodeSourceCandidate(candidate, codeEl, {
                promoteToLink,
                updateTarget: promoteToLink,
                demoteToCopy: () => {},
              });
              return [codeEl];
            }
          }
          const codeUrl = resolveCodeHttpUrl(n.text);
          if (codeUrl) return [makeExternalLink(codeUrl, [h('code', chip ? { dataset: { chip: '' } } : null, n.text)], options, 'chat-code-link')];
          if (typeof options?.renderCodeInner === 'function') {
            const custom = options.renderCodeInner(n.text, { inLink: Boolean(options?.inLink) });
            if (Array.isArray(custom) && custom.length) {
              return [h('code', chip ? { dataset: { chip: '' } } : null, ...custom)];
            }
          }
        }
        if (!n.text || options?.inLink) return [h('code', chip ? { dataset: { chip: '' } } : null, n.text)];
        return [makeCopyCodeEl(n.text, chip)];
      }
      case 'math': {
        if (typeof renderMathInlineNode === 'function') {
          return [renderMathInlineNode(n.text, { display: !!n.display, inLink: !!options?.inLink, copyValue, flashMdCopied })];
        }
        return [h(n.display ? 'span.sv-math-inline-display' : 'span.sv-math-inline', { dataset: { tex: n.text } }, h('code.sv-math-pending', n.text))];
      }
      case 'strong': return [h('strong', ...inlineNodes(n.children, options))];
      case 'em': return [h('em', ...inlineNodes(n.children, options))];
      case 'del': return [h('del', ...inlineNodes(n.children, options))];
      case 'image':
        return [typeof options?.renderImage === 'function' ? options.renderImage(n) : markdownImageNode(n, options)];
      case 'link': {
        const children = inlineNodes(n.children, { ...options, inLink: true });
        if (n.relative) {
          if (typeof options?.renderRelativeLink === 'function') return [options.renderRelativeLink(n, children)];
          return [local(n.href, children, true) || h('span', { title: n.href }, ...children)];
        }
        return [makeExternalLink(n.href, children, options)];
      }
      default: {
        let txt = n.text ?? '';
        const prev = idx > 0 ? nodes[idx - 1] : null;
        if (prev && (prev.type === 'br' || (prev.type === 'math' && prev.display)) && txt.startsWith('\n')) txt = txt.slice(1);
        if (idx + 1 < nodes.length && nodes[idx + 1]?.type === 'math' && nodes[idx + 1].display && txt.endsWith('\n')) txt = txt.slice(0, -1);
        if (typeof options?.renderText === 'function') {
          return options.renderText(txt, { inLink: Boolean(options?.inLink) });
        }
        if (txt && !options?.inLink && options?.openFile && options?.source
          && typeof findProsePathCandidates === 'function'
          && (typeof options?.checkProseSourceFile === 'function' || typeof options?.onProseSourceCandidate === 'function')) {
          const scanSlice = options.streaming && typeof settledPathScanText === 'function' ? settledPathScanText(txt) : txt;
          const cands = scanSlice ? findProsePathCandidates(scanSlice, options.source) : [];
          if (scanSlice !== txt && typeof options._onHeldBackPath === 'function') {
            const fullCands = findProsePathCandidates(txt, options.source);
            if (fullCands.length > cands.length) options._onHeldBackPath();
          }
          if (cands.length) {
            const outParts = [];
            let pendingRun = [];
            let pendingStart = 0;

            const flushPendingText = (endIdx) => {
              const seg = txt.slice(pendingStart, endIdx);
              if (!seg) { pendingRun = []; return; }
              const tNode = document.createTextNode(seg);
              if (pendingRun.length && typeof options?.onProseSourceCandidate === 'function') {
                const localCands = pendingRun.map((c) => ({ ...c, start: c.start - pendingStart, end: c.end - pendingStart }));
                options.onProseSourceCandidate(localCands, tNode, seg, (verifiedMap) => {
                  const curVal = tNode.nodeValue ?? tNode.data ?? tNode._text ?? '';
                  if (curVal !== seg || !tNode.parentNode) return;
                  if (tNode.parentNode.closest?.('a, mark, code, pre')) return;
                  const pieces = [];
                  let pAt = 0;
                  localCands.forEach((lc, cIdx) => {
                    const hitFile = verifiedMap.get(cIdx);
                    if (!hitFile) return;
                    if (lc.start > pAt) pieces.push(document.createTextNode(seg.slice(pAt, lc.start)));
                    pieces.push(makeAnchor(hitFile, [lc.text]));
                    pAt = lc.end;
                  });
                  if (!pieces.length) return;
                  if (pAt < seg.length) pieces.push(document.createTextNode(seg.slice(pAt)));
                  replaceDomNodeWithMany(tNode, pieces);
                });
              }
              outParts.push(tNode);
              pendingRun = [];
            };

            for (let ci = 0; ci < cands.length; ci++) {
              const cand = cands[ci];
              const verdict = typeof options?.checkProseSourceFile === 'function' ? options.checkProseSourceFile(cand.file) : undefined;
              if (verdict && typeof verdict === 'object') {
                flushPendingText(cand.start);
                outParts.push(makeAnchor(verdict, [cand.text]));
                pendingStart = cand.end;
              } else if (verdict === undefined) {
                pendingRun.push(cand);
              }
            }
            flushPendingText(txt.length);
            if (outParts.length) return outParts;
          }
        }
        return [document.createTextNode(txt)];
      }
    }
  });
}

const HL_CLASS = { kw: 'hl-kw', str: 'hl-str', num: 'hl-num', com: 'hl-com', tag: 'hl-tag', attr: 'hl-attr' };

function tableBlock(b, inline) {
  const aligns = typeof resolveTableColumnAlignments === 'function' ? resolveTableColumnAlignments(b) : [];
  const cell = (tag, nodes, maxEm, colIdx) => {
    const fit = inlineEmWidth(nodes, maxEm) <= maxEm;
    const align = aligns[colIdx] || '';
    const ds = fit || align ? { ...(fit ? { fit: '' } : {}), ...(align ? { align } : {}) } : null;
    return h(tag, ds ? { dataset: ds } : null, ...inline(nodes));
  };
  const table = h('table.sv-table',
    h('thead', h('tr', ...b.head.map((c, i) => cell('th', c, 9, i)))),
    h('tbody', ...b.rows.map((r, rIdx) => {
      const summary = typeof isBoldSummaryRow === 'function' && isBoldSummaryRow(b.rows, rIdx);
      return h('tr', summary ? { dataset: { summary: 'true' } } : null, ...r.map((c, i) => cell('td', c, 6, i)));
    })));
  const copy = h('button.icon-btn.sv-table-copy', {
    type: 'button',
    title: '复制表格 (TSV)',
    'aria-label': '复制表格',
    onclick: () => Promise.resolve(copyValue(tableToTSV(table), '已复制表格')).then((ok) => { if (ok !== false) flashMdCopied(copy); }),
  }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
  return h('div.sv-table-wrap', h('div.sv-table-scroll', table), copy);
}

function buildHighlightedCodeNode(text, lang) {
  const src = String(text ?? '');
  if (typeof isDiffLanguage === 'function' && isDiffLanguage(lang) && typeof parseDiffLines === 'function') {
    const rows = parseDiffLines(src);
    return h('code.sv-diff-code', ...rows.map((row) => h(`span.sv-diff-line.sv-diff-${row.kind}`, row.text + '\n')));
  }
  if (typeof highlight === 'function' && lang) {
    const tokens = highlight(src, lang);
    if (tokens.length > 1 || (tokens.length === 1 && tokens[0].c)) {
      const code = h('code');
      for (let i = 0; i < tokens.length; i++) {
        const tok = tokens[i];
        if (tok.c) code.append(h(`span.${HL_CLASS[tok.c] || ('hl-' + tok.c)}`, tok.t));
        else code.append(document.createTextNode(tok.t));
      }
      return code;
    }
  }
  return h('code', src);
}

function buildPlainCodeBlock(b) {
  const lang = String(b.lang || '').trim();
  const text = String(b.text ?? '');
  const copy = h('button.icon-btn.sv-copy', {
    type: 'button',
    title: '复制代码',
    'aria-label': '复制代码',
    onclick: () => Promise.resolve(copyValue(text, '已复制代码')).then((ok) => { if (ok !== false) flashMdCopied(copy); }),
  }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
  const canZoom = !b.unclosed && typeof openCodeZoomModal === 'function' && (text.split('\n').length >= 8 || text.length >= 360);
  const zoom = canZoom ? h('button.btn.sm.sv-code-act', {
    type: 'button',
    title: '放大查看完整代码',
    onclick: () => openCodeZoomModal({ lang: lang || '代码', text, buildCodeNode: () => buildHighlightedCodeNode(text, lang), copyValue }),
  }, '放大') : null;
  const isDiff = typeof isDiffLanguage === 'function' && isDiffLanguage(lang);
  return h(isDiff ? 'div.sv-code.sv-code-diff' : 'div.sv-code',
    h('div.sv-code-head', h('span', lang || '代码'), zoom ? h('div.sv-code-actions', zoom, copy) : copy),
    h('pre', buildHighlightedCodeNode(text, lang)));
}

function codeBlock(b) {
  const lang = String(b.lang || '').trim();
  if (typeof isMermaidLanguage === 'function' && isMermaidLanguage(lang) && typeof renderChatMermaidBlock === 'function') {
    return renderChatMermaidBlock(b, { copyValue, flashMdCopied });
  }
  if (typeof tryRenderFencedMathBlock === 'function') {
    const mathNode = tryRenderFencedMathBlock(b, { copyValue, flashMdCopied, buildFallbackCodeBlock: () => buildPlainCodeBlock(b) });
    if (mathNode) return mathNode;
  }
  return buildPlainCodeBlock(b);
}

const GFM_TASK_RE = /^\[([ xX])\]\s+/;
const CALLOUT_LABELS = {
  note: '备注',
  tip: '提示',
  important: '重要',
  warning: '警告',
  caution: '注意',
};

export function renderMarkdown(text, options) {
  const gallery = typeof options?.imageURL === 'function'
    ? (Array.isArray(options.gallery) ? options.gallery : [])
    : null;
  const renderOpts = typeof options?.imageURL === 'function'
    ? { ...options, _gallery: gallery }
    : options;
  let blockHeldBackPath = false;
  let activeInlineOpts = renderOpts;
  const nonStreamingOpts = options?.streaming ? { ...renderOpts, streaming: false } : renderOpts;
  const tailStreamingOpts = options?.streaming ? {
    ...renderOpts,
    streaming: true,
    _onHeldBackPath: () => {
      blockHeldBackPath = true;
      if (options.streamingOut) options.streamingOut.heldBackPath = true;
    },
  } : renderOpts;
  const inline = (nodes) => inlineNodes(nodes, activeInlineOpts);
  const cacheOut = Array.isArray(options?.cacheOut) ? options.cacheOut : null;
  const reuse = Array.isArray(options?.reuse) && options.reuse.length ? options.reuse : null;
  const parseOpts = {
    relativeLinks: options?.relativeLinks !== undefined ? Boolean(options.relativeLinks) : Boolean(renderOpts?.source),
    images: options?.images !== undefined ? Boolean(options.images) : typeof renderOpts?.imageURL === 'function',
  };
  if (options?.streaming) {
    parseOpts.streaming = true;
    if (options.streamingOut) parseOpts.streamingOut = options.streamingOut;
  }
  if (reuse) {
    parseOpts.reuse = reuse;
    if (typeof options.prevText === 'string') parseOpts.prevText = options.prevText;
  }
  if (cacheOut) parseOpts.includeRaw = true;
  const renderListItemChildren = (it, blockFn) => {
    if (Array.isArray(it)) return inline(it);
    if (it && Array.isArray(it.blocks)) {
      return it.blocks.flatMap((child, idx) => (idx === 0 && child.type === 'para' ? inline(child.inline) : [blockFn(child)]));
    }
    return [];
  };
  const renderBlock = function block(b) {
    switch (b.type) {
      case 'code': return codeBlock(b);
      case 'math':
        return typeof renderMathBlockNode === 'function'
          ? renderMathBlockNode(b.text, { unclosed: !!b.unclosed, copyValue, flashMdCopied })
          : h('div.sv-math-block', { dataset: { tex: b.text } }, h('pre.sv-math-raw', b.text));
      case 'heading': return h(`div.sv-h.sv-h${Math.min(b.level, 4)}`, { role: 'heading', 'aria-level': String(b.level + 2) }, ...inline(b.inline));
      case 'list': {
        if (!b.ordered) {
          const getLeadTokens = (it) => (Array.isArray(it) ? it : (it?.blocks?.[0]?.type === 'para' ? it.blocks[0].inline : null));
          const taskMatch = (it) => {
            const lead = getLeadTokens(it);
            return lead?.[0]?.type === 'text' ? GFM_TASK_RE.exec(lead[0].text) : null;
          };
          if (b.items.some((it) => !!taskMatch(it))) {
            return h('ul.sv-task-list', ...b.items.map((it) => {
              const m = taskMatch(it);
              if (!m) return h('li', ...renderListItemChildren(it, block));
              const checked = m[1] !== ' ';
              const lead = getLeadTokens(it);
              const restText = lead[0].text.slice(m[0].length);
              const tokens = restText ? [{ type: 'text', text: restText }, ...lead.slice(1)] : lead.slice(1);
              const extraBlocks = !Array.isArray(it) && Array.isArray(it?.blocks) ? it.blocks.slice(1).map(block) : [];
              const bodyTag = extraBlocks.length ? 'div.sv-task-body' : 'span.sv-task-body';
              return h('li.sv-task', { dataset: { checked: String(checked) } },
                h('span.sv-task-box', { role: 'img', 'aria-label': checked ? '已完成' : '未完成' }, checked ? icon('check') : null),
                h(bodyTag, ...inline(tokens), ...extraBlocks));
            }));
          }
        }
        return h(b.ordered ? 'ol' : 'ul', b.ordered && b.start !== 1 ? { start: String(b.start) } : {},
          ...b.items.map((it) => h('li', ...renderListItemChildren(it, block))));
      }
      case 'callout': {
        const kind = b.kind || 'note';
        return h(`aside.md-callout.md-callout-${kind}`, { dataset: { callout: kind } },
          h('div.md-callout-title', CALLOUT_LABELS[kind] || kind.toUpperCase()),
          ...b.blocks.map(block));
      }
      case 'quote': return h('blockquote', ...b.blocks.map(block));
      case 'table': return tableBlock(b, inline);
      case 'rule': return h('hr');
      default: return h('p', ...inline(b.inline));
    }
  };
  const blocks = parseMarkdown(text, parseOpts);
  return blocks.map((b, bIdx) => {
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
    blockHeldBackPath = false;
    activeInlineOpts = options?.streaming && bIdx === blocks.length - 1 ? tailStreamingOpts : nonStreamingOpts;
    let node;
    try {
      node = renderBlock(b);
    } finally {
      activeInlineOpts = renderOpts;
      if (blockPaths) options._setBlockPaths(null);
    }
    if (cacheOut) {
      cacheOut.push({
        raw: blockHeldBackPath ? null : b.raw,
        type: b.type,
        sealedEnd: blockHeldBackPath ? 0 : (b.sealedEnd || 0),
        node,
        galleryItems: gallery && gallery.length > gStart ? gallery.slice(gStart) : null,
        inlinePaths: blockPaths && blockPaths.length ? blockPaths : null,
      });
    }
    return node;
  });
}
