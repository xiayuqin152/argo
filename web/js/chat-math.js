// Acyclic UI leaf for LaTeX formula rendering across AgentChat, SessionPane,
// FilePreview, WorkspaceNotes, Consult, and AgentAnswer. Lazily loads the
// vendored KaTeX 0.19.1 bundle + Computer Modern WOFF2 stylesheet on first
// formula encounter, sanitizes output through a strict span/svg/path/line
// allowlist via createElement / createElementNS (zero innerHTML), and renders
// synchronously from an LRU cache thereafter.
import { asset, ensureStylesheet, h, icon } from './util.js';
import { copyText } from './clipboard.js';
import { MAX_MATH_TEX_LENGTH, buildKaTeXDOM, extractKaTeXErrorMessage, getKaTeXRenderOptions, isDocumentLevelLaTeX, isMathLanguage, parseAndSanitizeKaTeXHTML, sanitizeMathSource, stripOuterMathDelimiters } from './chat-math-model.js';

const MATH_CACHE_MAX = 512;
const mathCache = new Map(); // "${display ? 1 : 0}\0${cleanTex}" -> { ok: true, tree } | { ok: false, error }

let katexSync = null;
let katexLoadPromise = null;
const pendingHydrations = new Set();

export function hasKatexLoaded() {
  return !!katexSync;
}

export function setKatexForTesting(katexInstance) {
  katexSync = katexInstance || null;
  mathCache.clear();
}

function ensureKatexStylesheetLoaded() {
  if (typeof document === 'undefined' || !document.head || typeof ensureStylesheet !== 'function' || typeof asset !== 'function') {
    return Promise.resolve();
  }
  const existing = document.querySelector?.('link[data-loom="katex"]');
  if (existing?.dataset?.failed === 'true') existing.remove?.();
  const link = ensureStylesheet('katex', asset('/vendor/rich-markdown/katex.css'));
  if (!link || link.sheet || link.dataset?.loaded === 'true' || link.dataset?.failed === 'true' || link.isConnected === false) {
    return Promise.resolve();
  }
  const isRealLink = typeof HTMLLinkElement === 'function' && link instanceof HTMLLinkElement;
  if (!isRealLink || typeof link.addEventListener !== 'function') return Promise.resolve();
  if (!link._katexWait) {
    link._katexWait = new Promise((resolve) => {
      let timer = 0;
      const onLoad = () => {
        if (link.dataset) link.dataset.loaded = 'true';
        cleanup();
        resolve();
      };
      const onError = () => {
        if (link.dataset) link.dataset.failed = 'true';
        link.remove?.();
        cleanup();
        resolve();
      };
      const cleanup = () => {
        if (timer && typeof clearTimeout === 'function') {
          clearTimeout(timer);
          timer = 0;
        }
        link.removeEventListener('load', onLoad);
        link.removeEventListener('error', onError);
      };
      link.addEventListener('load', onLoad, { once: true });
      link.addEventListener('error', onError, { once: true });
      if (typeof setTimeout === 'function') {
        timer = setTimeout(() => {
          cleanup();
          resolve();
        }, 5000);
      }
    });
  }
  return link._katexWait;
}

export function loadKatexLibrary() {
  if (katexSync) return Promise.resolve(katexSync);
  if (!katexLoadPromise) {
    const p = Promise.all([
      import('../vendor/rich-markdown/katex.mjs'),
      ensureKatexStylesheetLoaded(),
    ])
      .then(([mod]) => {
        const lib = mod?.katex || mod?.default?.katex || null;
        if (!lib || typeof lib.renderToString !== 'function') {
          throw new Error('KaTeX 组件未就绪');
        }
        katexSync = lib;
        flushPendingHydrations();
        return lib;
      })
      .catch(() => {
        if (katexLoadPromise === p) katexLoadPromise = null;
        pendingHydrations.clear();
        return null;
      });
    katexLoadPromise = p;
  }
  return katexLoadPromise;
}

function getCachedMath(key) {
  const hit = mathCache.get(key);
  if (hit !== undefined) {
    mathCache.delete(key);
    mathCache.set(key, hit);
  }
  return hit;
}

function putCachedMath(key, val) {
  mathCache.delete(key);
  mathCache.set(key, val);
  while (mathCache.size > MATH_CACHE_MAX) {
    mathCache.delete(mathCache.keys().next().value);
  }
}

export function compileMathTree(rawTex, display = false, { throwOnError = false } = {}) {
  if (!katexSync) return null;
  const clean = sanitizeMathSource(rawTex);
  if (!clean.trim()) return { ok: false, error: '空公式' };
  if (clean.length > MAX_MATH_TEX_LENGTH) return { ok: false, error: '公式过长' };
  const key = `${display ? 1 : 0}\0${throwOnError ? 1 : 0}\0${clean}`;
  const cached = getCachedMath(key);
  if (cached) return cached;
  let result;
  try {
    const markup = katexSync.renderToString(clean, getKaTeXRenderOptions(display, { throwOnError }));
    const tree = parseAndSanitizeKaTeXHTML(markup);
    if (tree) {
      result = { ok: true, tree };
    } else {
      const katexErr = extractKaTeXErrorMessage(markup);
      result = { ok: false, error: katexErr || '公式排版校验未通过' };
    }
  } catch (err) {
    const msg = String(err?.message || err || '公式语法错误').replace(/^KaTeX parse error:\s*/i, '');
    result = { ok: false, error: msg };
  }
  putCachedMath(key, result);
  return result;
}

function onMathCopyAnimEnd(e) {
  const el = e.currentTarget || e.target;
  if (e.target === el && (!e.animationName || e.animationName === 'chat-copy-hold')) {
    delete el.dataset.copied;
    el.removeEventListener?.('animationend', onMathCopyAnimEnd);
  }
}

function defaultFlashCopied(el) {
  if (!el?.dataset) return;
  if (el.dataset.copied === 'true') {
    delete el.dataset.copied;
    void el.offsetWidth;
  }
  el.dataset.copied = 'true';
  el.addEventListener?.('animationend', onMathCopyAnimEnd);
}

async function defaultCopyValue(text, done) {
  if (typeof copyText === 'function') return copyText(text, done);
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    return false;
  }
}

function hasActiveSelection() {
  const sel = typeof document !== 'undefined' && typeof document.getSelection === 'function' ? document.getSelection() : null;
  return !!(sel && !sel.isCollapsed && String(sel.toString?.() || '').trim());
}

function handleMathClipboardCopy(e, wrapper, rawTex, display) {
  if (!e?.clipboardData || typeof document === 'undefined' || typeof document.getSelection !== 'function') return;
  const sel = document.getSelection();
  if (!sel || sel.isCollapsed || sel.rangeCount !== 1) return;
  const range = sel.getRangeAt(0);
  // Only intercept when selection lies entirely inside this single formula wrapper.
  if (wrapper?.contains?.(range.startContainer) && wrapper?.contains?.(range.endContainer)) {
    e.preventDefault?.();
    e.clipboardData.setData('text/plain', display ? `$$${rawTex}$$` : `$${rawTex}$`);
  }
}

function populateMathSlot(slot, wrapper, rawTex, display, { fallbackAsCodeBlock = null, strict = false } = {}) {
  if (typeof document !== 'undefined' && document.head && typeof ensureStylesheet === 'function' && typeof asset === 'function') {
    ensureStylesheet('katex', asset('/vendor/rich-markdown/katex.css'));
  }
  const compiled = compileMathTree(rawTex, display, { throwOnError: !!strict });
  if (!compiled) return false;
  if (compiled.ok) {
    const mathEl = buildKaTeXDOM(compiled.tree);
    if (mathEl) {
      delete wrapper.dataset.mathError;
      if (wrapper._defaultTitle !== undefined) {
        if (wrapper._defaultTitle) wrapper.title = wrapper._defaultTitle;
        else wrapper.removeAttribute?.('title');
      }
      slot.replaceChildren(mathEl);
      return true;
    }
  }
  if (typeof fallbackAsCodeBlock === 'function' && wrapper.parentNode) {
    const replacement = fallbackAsCodeBlock();
    if (replacement) {
      const mdRoot = wrapper.closest?.('.file-markdown');
      if (mdRoot?.dataset) mdRoot.dataset.mathFallbackReplaced = 'true';
      wrapper.replaceWith(replacement);
      return true;
    }
  }
  wrapper.dataset.mathError = 'true';
  if (compiled.error) wrapper.title = `公式语法提示：${compiled.error}`;
  slot.replaceChildren(h('code.sv-math-fallback', rawTex));
  return true;
}

function flushPendingHydrations() {
  if (!pendingHydrations.size || !katexSync) return;
  const batch = [...pendingHydrations];
  pendingHydrations.clear();

  const scrollerStates = new Map();
  for (let i = 0; i < batch.length; i++) {
    const item = batch[i];
    const wrap = item.wrapper;
    if (!wrap?.isConnected) continue;
    const scroller = wrap.closest?.('.chat-scroll, .sv-body');
    if (scroller && !scrollerStates.has(scroller)) {
      const sh = scroller.scrollHeight || 0;
      const st = scroller.scrollTop || 0;
      const ch = scroller.clientHeight || 0;
      const stuck = ch > 0 && sh - st - ch <= 32;
      let anchor = null;
      let anchorTop = 0;
      if (!stuck && typeof scroller.getBoundingClientRect === 'function') {
        const sTop = scroller.getBoundingClientRect().top;
        const candidates = scroller.querySelectorAll?.('.sv-msg, .chat-process') || [];
        for (const c of candidates) {
          if (typeof c.getBoundingClientRect !== 'function') continue;
          const r = c.getBoundingClientRect();
          if (r.bottom > sTop + 4) {
            anchor = c;
            anchorTop = r.top;
            break;
          }
        }
      }
      scrollerStates.set(scroller, { stuck, anchor, anchorTop, settleTarget: wrap.closest?.('.chat-list') || wrap });
    }
  }

  for (let i = 0; i < batch.length; i++) {
    const { slot, wrapper, rawTex, display, fallbackAsCodeBlock, strict } = batch[i];
    if (!wrapper?.isConnected) continue;
    populateMathSlot(slot, wrapper, rawTex, display, { fallbackAsCodeBlock, strict });
  }

  for (const [scroller, st] of scrollerStates) {
    if (!scroller.isConnected) continue;
    if (!st.stuck && st.anchor?.isConnected && typeof st.anchor.getBoundingClientRect === 'function') {
      const delta = st.anchor.getBoundingClientRect().top - st.anchorTop;
      if (delta) scroller.scrollTop += delta;
    } else if (st.stuck && typeof CustomEvent === 'function') {
      const target = (st.settleTarget?.isConnected && st.settleTarget) || scroller.querySelector?.('.chat-list') || scroller;
      if (typeof target.dispatchEvent === 'function') {
        target.dispatchEvent(new CustomEvent('chat-image-settle', { bubbles: true }));
      }
    }
  }
}

function enqueueHydration(entry) {
  if (pendingHydrations.size >= 64) {
    for (const prev of pendingHydrations) {
      if (prev.wrapper && prev.wrapper.isConnected === false && prev.wrapper.parentNode == null) {
        pendingHydrations.delete(prev);
      }
    }
  }
  pendingHydrations.add(entry);
  void loadKatexLibrary();
}

function makeCopyHintGlyph() {
  return h('span.sv-math-copy-hint', { 'aria-hidden': 'true' },
    icon('copy', 'copy-glyph'),
    icon('check', 'copied-glyph'));
}

export function renderMathBlockNode(tex, { unclosed = false, copyValue = defaultCopyValue, flashMdCopied = defaultFlashCopied, fallbackAsCodeBlock = null, strict = false } = {}) {
  const raw = String(tex ?? '');
  if (unclosed) {
    return h('div.sv-math-block.sv-math-streaming', { dataset: { tex: raw } },
      h('pre.sv-math-raw', raw));
  }
  const slot = h('div.sv-math-scroll');
  const defaultTitle = '点击复制 LaTeX 公式';
  const wrapper = h('div.sv-math-block', {
    role: 'math',
    'aria-label': raw,
    title: defaultTitle,
    dataset: { tex: raw, copyMath: '' },
    oncopy: (e) => handleMathClipboardCopy(e, wrapper, raw, true),
    onclick: (e) => {
      if (e && (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey)) return;
      if (wrapper.closest?.('a, button')) return;
      if (hasActiveSelection()) return;
      Promise.resolve(copyValue(raw, '已复制公式')).then((ok) => { if (ok !== false) flashMdCopied(wrapper); });
    },
  }, slot, makeCopyHintGlyph());
  wrapper._defaultTitle = defaultTitle;

  if (katexSync) {
    populateMathSlot(slot, wrapper, raw, true, { fallbackAsCodeBlock, strict });
  } else {
    slot.append(h('code.sv-math-pending', raw));
    enqueueHydration({ slot, wrapper, rawTex: raw, display: true, fallbackAsCodeBlock, strict });
  }
  return wrapper;
}

export function renderMathInlineNode(tex, { display = false, inLink = false, copyValue = defaultCopyValue, flashMdCopied = defaultFlashCopied } = {}) {
  const raw = String(tex ?? '');
  const cls = display ? 'span.sv-math-inline-display' : 'span.sv-math-inline';
  const defaultTitle = inLink ? '' : '点击复制 LaTeX 公式';
  const attrs = {
    role: 'math',
    'aria-label': raw,
    dataset: inLink ? { tex: raw } : { tex: raw, copyMath: '' },
    ...(defaultTitle ? { title: defaultTitle } : {}),
    oncopy: (e) => handleMathClipboardCopy(e, wrapper, raw, display),
  };
  if (!inLink) {
    attrs.onclick = (e) => {
      if (e && (e.metaKey || e.ctrlKey || e.altKey || e.shiftKey)) return;
      if (wrapper.closest?.('a, button')) return;
      if (hasActiveSelection()) return;
      Promise.resolve(copyValue(raw, '已复制公式')).then((ok) => { if (ok !== false) flashMdCopied(wrapper); });
    };
  }
  const slot = display ? h('span.sv-math-scroll') : null;
  const wrapper = display
    ? h(cls, attrs, slot, inLink ? null : makeCopyHintGlyph())
    : h(cls, attrs);
  wrapper._defaultTitle = defaultTitle;
  const targetSlot = slot || wrapper;

  if (katexSync) {
    populateMathSlot(targetSlot, wrapper, raw, display);
  } else {
    targetSlot.append(h('code.sv-math-pending', raw));
    enqueueHydration({ slot: targetSlot, wrapper, rawTex: raw, display });
  }
  return wrapper;
}

export function tryRenderFencedMathBlock(block, { copyValue, flashMdCopied, buildFallbackCodeBlock } = {}) {
  const lang = String(block?.lang || '').trim().toLowerCase();
  if (!isMathLanguage(lang)) return null;
  if (block?.unclosed) return null;
  const rawBody = String(block?.text ?? '');
  if (!rawBody.trim() || isDocumentLevelLaTeX(rawBody)) return null;
  const inner = stripOuterMathDelimiters(rawBody);
  if (!inner) return null;
  const isGenericLatex = lang === 'latex' || lang === 'tex';
  if (katexSync && isGenericLatex) {
    const compiled = compileMathTree(inner, true, { throwOnError: true });
    if (compiled && !compiled.ok) return null;
  }
  return renderMathBlockNode(inner, {
    unclosed: false,
    copyValue,
    flashMdCopied,
    strict: isGenericLatex,
    fallbackAsCodeBlock: isGenericLatex && typeof buildFallbackCodeBlock === 'function' ? buildFallbackCodeBlock : null,
  });
}
