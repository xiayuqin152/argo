// Acyclic UI leaf for ChatUI Mermaid diagram blocks (lazy loader, dual-theme
// LRU cache, diagram/source toggle preserving zoom & pan, zoom modal viewer)
// and enlarged code/diff viewer modal.
import { h, icon } from './util.js';
import { modal } from './ui.js';
import { copyText } from './clipboard.js';
import { clientFor, pageHostID } from './host-client.js';
import { ensureMediaKey, mediaURL } from './page-key.js';
import { sanitizeMermaidSVG, namespaceMermaidSVGIds as sanitizeNamespaceMermaidSVGIds } from './chat-code-model.js';

const SVG_CACHE_MAX = 64;
const TRUSTED_SVG_MAX = 128;
const svgCache = new Map(); // "${theme}\0${source}" -> sanitized SVG string
// Strings produced by our own sanitizer/namespacer for this module. External
// input always goes through sanitizeMermaidSVG; only identical strings that
// already passed it skip the repeated DOMParser + attribute walk on mount/zoom.
const trustedSVGs = new Map();
let mermaidLoadPromise = null;
let renderChain = Promise.resolve();
let mermaidSeq = 0;

function rememberTrustedSVG(svg) {
  if (!svg) return svg;
  trustedSVGs.delete(svg);
  trustedSVGs.set(svg, true);
  while (trustedSVGs.size > TRUSTED_SVG_MAX) trustedSVGs.delete(trustedSVGs.keys().next().value);
  return svg;
}

function isTrustedSVG(svg) {
  if (!trustedSVGs.has(svg)) return false;
  trustedSVGs.delete(svg);
  trustedSVGs.set(svg, true);
  return true;
}

function sanitizeTrustedSVG(rawSvg) {
  if (isTrustedSVG(rawSvg)) return rawSvg;
  const clean = sanitizeMermaidSVG(rawSvg);
  return clean ? rememberTrustedSVG(clean) : '';
}

// Same ID namespacing as chat-code-model's namespaceMermaidSVGIds, but skips
// re-running the full sanitizer for already-sanitized module-local strings.
function namespaceMermaidSVGIds(svg, suffix) {
  if (!isTrustedSVG(svg)) return rememberTrustedSVG(sanitizeNamespaceMermaidSVGIds(svg, suffix));
  if (!svg || !suffix) return svg;
  const ids = new Set();
  for (const m of svg.matchAll(/\bid="([A-Za-z0-9_.:-]+)"/g)) ids.add(m[1]);
  if (!ids.size) return svg;
  const out = svg
    .replace(/(<style(?=[\s>])[^>]*>)([\s\S]*?)(<\/style\s*>)/gi, (_, open, css, close) => {
      const nextCss = css.replace(/(^|[^A-Za-z0-9_.:-])#([A-Za-z0-9_.:-]+)(?![A-Za-z0-9_.:-])/g, (m, pre, id) => (ids.has(id) ? `${pre}#${id}-${suffix}` : m));
      return `${open}${nextCss}${close}`;
    })
    .replace(/\bid="([A-Za-z0-9_.:-]+)"/g, (full, id) => (ids.has(id) ? `id="${id}-${suffix}"` : full))
    .replace(/url\((['"]?)#([A-Za-z0-9_.:-]+)\1\)/g, (full, q, id) => (ids.has(id) ? `url(${q}#${id}-${suffix}${q})` : full))
    .replace(/\b((?:[A-Za-z_:][\w:.-]*:)?href)="#([A-Za-z0-9_.:-]+)"/gi, (full, attr, id) => (ids.has(id) ? `${attr}="#${id}-${suffix}"` : full));
  return rememberTrustedSVG(out);
}

function isDarkTheme() {
  if (typeof document === 'undefined') return true;
  const root = document.documentElement;
  if (root?.dataset?.theme === 'light') return false;
  if (root?.dataset?.theme === 'dark') return true;
  try {
    return getComputedStyle(root).colorScheme.includes('dark');
  } catch {
    return true;
  }
}

function getCachedSVG(theme, text) {
  const key = `${theme}\0${text}`;
  const hit = svgCache.get(key);
  if (hit !== undefined) {
    svgCache.delete(key);
    svgCache.set(key, hit);
  }
  return hit || '';
}

function putCachedSVG(theme, text, svg) {
  const key = `${theme}\0${text}`;
  svgCache.delete(key);
  svgCache.set(key, svg);
  while (svgCache.size > SVG_CACHE_MAX) {
    svgCache.delete(svgCache.keys().next().value);
  }
}

export function loadMermaidLibrary() {
  if (globalThis.mermaid) return Promise.resolve(globalThis.mermaid);
  if (!mermaidLoadPromise) {
    const p = (async () => {
      await ensureMediaKey();
      return await new Promise((resolve, reject) => {
        const url = mediaURL(clientFor(pageHostID()).path('/api/files/mermaid.js'));
        const script = h('script', {
          src: url,
          onload: () => (globalThis.mermaid ? resolve(globalThis.mermaid) : (script.remove(), reject(new Error('Mermaid 组件未就绪')))),
          onerror: () => { script.remove(); reject(new Error('Mermaid 组件加载失败')); },
        });
        document.head.append(script);
      });
    })().catch((err) => {
      if (mermaidLoadPromise === p) mermaidLoadPromise = null;
      throw err;
    });
    mermaidLoadPromise = p;
  }
  return mermaidLoadPromise;
}

let zoomModalSeq = 0;

function mountSanitizedSVG(container, rawSvg) {
  const clean = sanitizeTrustedSVG(rawSvg);
  if (!clean) {
    container.replaceChildren?.();
    return false;
  }
  if (typeof DOMParser === 'function' && typeof document !== 'undefined' && typeof document.importNode === 'function') {
    const doc = new DOMParser().parseFromString(clean, 'image/svg+xml');
    const root = doc?.documentElement;
    if (!root || root.tagName?.toLowerCase() !== 'svg' || doc.querySelector?.('parsererror')) {
      container.replaceChildren?.();
      return false;
    }
    container.replaceChildren(document.importNode(root, true));
    return true;
  }
  container.innerHTML = clean;
  return true;
}

export function mountNamespacedMermaidSVG(container, rawSvg) {
  return mountSanitizedSVG(container, namespaceMermaidSVGIds(rawSvg, `blk-${++mermaidSeq}`));
}

export async function renderMermaidSVG(text, theme = isDarkTheme() ? 'dark' : 'default') {
  const cached = getCachedSVG(theme, text);
  if (cached) return rememberTrustedSVG(cached);
  let result = '';
  renderChain = renderChain.catch(() => {}).then(async () => {
    const again = getCachedSVG(theme, text);
    if (again) { result = rememberTrustedSVG(again); return; }
    const lib = await loadMermaidLibrary();
    lib.initialize({
      startOnLoad: false,
      securityLevel: 'strict',
      suppressErrorRendering: true,
      htmlLabels: false,
      flowchart: { htmlLabels: false },
      class: { htmlLabels: false },
      state: { htmlLabels: false },
      theme,
      secure: [
        'secure', 'securityLevel', 'startOnLoad', 'suppressErrorRendering',
        'maxTextSize', 'maxEdges', 'htmlLabels', 'themeCSS', 'fontFamily',
        'altFontFamily', 'flowchart', 'class', 'state', 'themeVariables',
      ],
    });
    const out = await lib.render(`argo-chat-mmd-${++mermaidSeq}`, text);
    const clean = sanitizeTrustedSVG(out?.svg || '');
    if (!clean) throw new Error('未生成有效图表 SVG');
    putCachedSVG(theme, text, clean);
    result = clean;
  });
  await renderChain;
  return result;
}

function bindPanZoomStage(stage, canvas, viewState, onScaleChange) {
  const apply = () => {
    const pct = Math.round(viewState.scale * 100);
    canvas.style.transform = `translate(${viewState.x}px, ${viewState.y}px) scale(${viewState.scale})`;
    onScaleChange?.(pct);
  };
  const clampScale = (s) => Math.min(4, Math.max(0.25, Math.round(s * 100) / 100));
  let dragging = null;
  stage.addEventListener?.('pointerdown', (e) => {
    if (e.button !== 0) return;
    dragging = { id: e.pointerId, startX: e.clientX - viewState.x, startY: e.clientY - viewState.y };
    stage.setPointerCapture?.(e.pointerId);
    stage.dataset.dragging = 'true';
  });
  stage.addEventListener?.('pointermove', (e) => {
    if (!dragging || e.pointerId !== dragging.id) return;
    viewState.x = e.clientX - dragging.startX;
    viewState.y = e.clientY - dragging.startY;
    apply();
  });
  const endDrag = (e) => {
    if (!dragging || (e?.pointerId !== undefined && e.pointerId !== dragging.id)) return;
    dragging = null;
    delete stage.dataset.dragging;
  };
  stage.addEventListener?.('pointerup', endDrag);
  stage.addEventListener?.('pointercancel', endDrag);
  stage.addEventListener?.('wheel', (e) => {
    if (!e.ctrlKey && !e.metaKey && Math.abs(e.deltaY) < 4) return;
    e.preventDefault?.();
    const factor = e.deltaY < 0 ? 1.12 : 1 / 1.12;
    viewState.scale = clampScale(viewState.scale * factor);
    apply();
  }, { passive: false });
  apply();
  return {
    zoomBy(delta) { viewState.scale = clampScale(viewState.scale + delta); apply(); },
    reset(scale = 1) { viewState.scale = clampScale(scale); viewState.x = 0; viewState.y = 0; apply(); },
    fit() {
      const svgEl = canvas.querySelector?.('svg');
      const sw = stage.clientWidth || 720, sh = stage.clientHeight || 480;
      const bw = svgEl?.viewBox?.baseVal?.width || svgEl?.getBoundingClientRect?.().width || sw;
      const bh = svgEl?.viewBox?.baseVal?.height || svgEl?.getBoundingClientRect?.().height || sh;
      const ratio = bw > 0 && bh > 0 ? Math.min((sw - 32) / bw, (sh - 32) / bh, 1.25) : 1;
      viewState.scale = clampScale(ratio > 0 ? ratio : 1);
      viewState.x = 0;
      viewState.y = 0;
      apply();
    },
    apply,
  };
}

export function openMermaidZoomModal({ text, svg, initialViewState }) {
  const viewState = {
    scale: initialViewState?.scale || 1,
    x: initialViewState?.x || 0,
    y: initialViewState?.y || 0,
    mode: 'diagram',
  };
  const scaleReadout = h('span.sv-mmd-scale', '100%');
  const canvas = h('div.sv-mmd-zoom-canvas');
  mountSanitizedSVG(canvas, namespaceMermaidSVGIds(svg, `zoom-${++zoomModalSeq}`));
  const stage = h('div.sv-mmd-zoom-stage', canvas);
  const sourcePre = h('pre.sv-mmd-zoom-source', { hidden: true }, h('code', text));
  const controls = bindPanZoomStage(stage, canvas, viewState, (pct) => { scaleReadout.textContent = `${pct}%`; });
  const modeBtn = h('button.btn.sm', {
    type: 'button',
    onclick: () => {
      viewState.mode = viewState.mode === 'diagram' ? 'source' : 'diagram';
      const showDiagram = viewState.mode === 'diagram';
      stage.hidden = !showDiagram;
      sourcePre.hidden = showDiagram;
      modeBtn.textContent = showDiagram ? '查看源码' : '查看图表';
      if (showDiagram) controls.apply();
    },
  }, '查看源码');
  const toolbar = h('div.sv-mmd-zoom-bar',
    h('button.btn.sm', { type: 'button', onclick: () => controls.zoomBy(-0.15) }, '缩小'),
    scaleReadout,
    h('button.btn.sm', { type: 'button', onclick: () => controls.zoomBy(0.15) }, '放大'),
    h('button.btn.sm', { type: 'button', onclick: () => controls.reset(1) }, '100%'),
    h('button.btn.sm', { type: 'button', onclick: () => controls.fit() }, '适应窗口'),
    modeBtn,
    h('button.btn.sm', { type: 'button', onclick: () => copyText(text, '已复制 Mermaid 源码') }, icon('copy'), '复制源码'));
  const body = h('div.sv-mmd-zoom-dialog', { dataset: { draft: 'off' } }, toolbar, stage, sourcePre);
  void modal({
    title: 'Mermaid 图表预览',
    body,
    buttons: [{ label: '关闭', value: null }],
    init: (ctl) => {
      ctl.box.classList.add('mermaid-viewer-modal');
      if (!initialViewState?.scale && typeof requestAnimationFrame === 'function') {
        requestAnimationFrame(() => controls.fit());
      }
    },
  }).then(() => {
    if (initialViewState) {
      initialViewState.scale = viewState.scale;
      initialViewState.x = viewState.x;
      initialViewState.y = viewState.y;
    }
  });
}

export function openCodeZoomModal({ lang, text, buildCodeNode, copyValue }) {
  const copyBtn = h('button.btn.sm', {
    type: 'button',
    onclick: () => (copyValue ? copyValue(text, '已复制代码') : copyText(text, '已复制代码')),
  }, icon('copy'), '复制代码');
  const pre = h('pre.sv-code-zoom-pre', buildCodeNode());
  const body = h('div.sv-code-zoom-body', { dataset: { draft: 'off' } },
    h('div.sv-code-zoom-bar', h('span.sv-code-zoom-lang', lang || '代码'), copyBtn),
    pre);
  void modal({
    title: `${lang || '代码'} · 放大查看`,
    body,
    buttons: [{ label: '关闭', value: null }],
    init: (ctl) => ctl.box.classList.add('code-viewer-modal'),
  });
}

export function renderChatMermaidBlock(b, { copyValue, flashMdCopied } = {}) {
  const block = typeof b === 'string' ? { text: b } : (b || {});
  const text = String(block.text || '');
  // Unclosed streaming fence: show live source without invoking Mermaid or offering a stale zoom snapshot.
  if (block.unclosed) {
    const copy = h('button.icon-btn.sv-copy', {
      type: 'button', title: '复制代码', 'aria-label': '复制代码',
      onclick: () => Promise.resolve(copyValue ? copyValue(text, '已复制代码') : copyText(text, '已复制代码')).then((ok) => { if (ok !== false) flashMdCopied?.(copy); }),
    }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
    return h('div.sv-code.sv-mermaid-streaming',
      h('div.sv-code-head', h('span', 'Mermaid · 生成中…'), h('div.sv-code-actions', copy)),
      h('pre', h('code', text)));
  }

  let mode = 'diagram';
  let currentSVG = '';
  const zoomState = { scale: 0, x: 0, y: 0 };
  const diagramHost = h('div.sv-mermaid-diagram', {
    role: 'img',
    'aria-label': 'Mermaid 图表（点击放大）',
    title: '点击放大查看图表',
    onclick: () => { if (currentSVG) openMermaidZoomModal({ text, svg: currentSVG, initialViewState: zoomState }); },
  });
  const sourcePre = h('pre.sv-mermaid-source', { hidden: true }, h('code', text));
  const errNote = h('div.sv-mermaid-error', { hidden: true, role: 'status' });

  const toggleBtn = h('button.btn.sm.sv-code-act', {
    type: 'button',
    title: '在图表与源码之间切换',
    onclick: () => {
      mode = mode === 'diagram' ? 'source' : 'diagram';
      const showDiagram = mode === 'diagram' && !!currentSVG;
      diagramHost.hidden = !showDiagram;
      sourcePre.hidden = showDiagram;
      toggleBtn.textContent = mode === 'diagram' ? '源码' : '图表';
    },
  }, '源码');
  const zoomBtn = h('button.btn.sm.sv-code-act', {
    type: 'button',
    hidden: true,
    title: '放大查看（支持缩放与拖拽平移）',
    onclick: () => { if (currentSVG) openMermaidZoomModal({ text, svg: currentSVG, initialViewState: zoomState }); },
  }, '放大');
  const copy = h('button.icon-btn.sv-copy', {
    type: 'button', title: '复制 Mermaid 源码', 'aria-label': '复制 Mermaid 源码',
    onclick: () => Promise.resolve(copyValue ? copyValue(text, '已复制代码') : copyText(text, '已复制代码')).then((ok) => { if (ok !== false) flashMdCopied?.(copy); }),
  }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));

  const wrap = h('div.sv-code.sv-mermaid',
    h('div.sv-code-head',
      h('span', 'Mermaid'),
      h('div.sv-code-actions', toggleBtn, zoomBtn, copy)),
    errNote,
    diagramHost,
    sourcePre);

  const theme = isDarkTheme() ? 'dark' : 'default';
  const syncHit = getCachedSVG(theme, text);
  if (syncHit && mountSanitizedSVG(diagramHost, namespaceMermaidSVGIds(syncHit, `blk-${++mermaidSeq}`))) {
    currentSVG = syncHit;
    zoomBtn.hidden = false;
    return wrap;
  }

  const withScrollerAnchor = (mutate) => {
    if (!wrap.isConnected) { mutate(); return; }
    const scroller = wrap.closest?.('.chat-scroll, .sv-body');
    let stuck = false;
    let anchor = null;
    let anchorTop = 0;
    if (scroller) {
      const sh = scroller.scrollHeight || 0;
      const st = scroller.scrollTop || 0;
      const ch = scroller.clientHeight || 0;
      stuck = ch > 0 && sh - st - ch <= 32;
      if (!stuck && typeof scroller.getBoundingClientRect === 'function') {
        const sTop = scroller.getBoundingClientRect().top;
        const candidates = scroller.querySelectorAll?.('.sv-msg, .chat-process') || [];
        let target = null;
        let targetRect = null;
        for (const c of candidates) {
          if (typeof c.getBoundingClientRect !== 'function') continue;
          const r = c.getBoundingClientRect();
          if (r.bottom > sTop + 4) {
            target = c;
            targetRect = r;
            break;
          }
        }
        if (target && targetRect.top < sTop && target.open && (target._procBody || target.classList?.contains?.('chat-process'))) {
          const procBody = target._procBody || target.querySelector?.('.chat-process-body');
          for (const step of procBody?.children || []) {
            if (typeof step.getBoundingClientRect !== 'function') continue;
            const sr = step.getBoundingClientRect();
            if (sr.bottom > sTop + 4) {
              target = step;
              targetRect = sr;
              break;
            }
          }
        }
        if (target && targetRect.top < sTop && (target._msgBody || target.classList?.contains?.('sv-msg'))) {
          const body = target._msgBody || target.querySelector?.('.sv-text');
          const bodyParent = body?.parentElement || body?.parentNode;
          const promptClip = bodyParent?.classList?.contains?.('chat-prompt-clip') ? bodyParent : null;
          const promptBtn = promptClip
            ? (promptClip.nextElementSibling || target.querySelector?.('.chat-prompt-more'))
            : null;
          const promptFoldEnabled = typeof document === 'undefined' || document.documentElement?.dataset?.chatFoldPrompts !== 'false';
          const bodyClipped = Boolean(
            target.classList?.contains?.('folded')
            || (promptFoldEnabled && promptBtn && !promptBtn.hidden && promptBtn.getAttribute?.('aria-expanded') === 'false')
          );
          let matchedChild = null;
          let matchedTop = 0;
          let skipExtras = false;
          if (bodyClipped) {
            const clipEl = promptClip || body;
            const clipBottom = typeof clipEl?.getBoundingClientRect === 'function' ? clipEl.getBoundingClientRect().bottom : targetRect.bottom;
            if (clipBottom > sTop + 4) skipExtras = true;
          } else {
            for (const child of body?.children || []) {
              if (typeof child.getBoundingClientRect !== 'function') continue;
              const cr = child.getBoundingClientRect();
              if (cr.bottom > sTop + 4 && cr.top < targetRect.bottom) {
                matchedChild = child;
                matchedTop = cr.top;
                break;
              }
            }
          }
          if (!matchedChild && !skipExtras) {
            const extras = [
              target._msgImagesBar || target.querySelector?.('.chat-message-images'),
              bodyClipped ? (promptBtn || target.querySelector?.('.sv-unfold')) : null,
              target._msgActions || target.querySelector?.('.chat-message-actions'),
            ];
            for (const ex of extras) {
              if (!ex || ex.hidden || typeof ex.getBoundingClientRect !== 'function') continue;
              const er = ex.getBoundingClientRect();
              if (er.bottom > sTop + 4) {
                matchedChild = ex;
                matchedTop = er.top;
                break;
              }
            }
          }
          if (matchedChild) {
            anchor = matchedChild;
            anchorTop = matchedTop;
          } else {
            anchor = target;
            anchorTop = targetRect.top;
          }
        } else if (target) {
          anchor = target;
          anchorTop = targetRect.top;
        }
      }
    }
    mutate();
    if (!scroller?.isConnected) return;
    const settleTarget = wrap.closest?.('.chat-list') || wrap;
    if (!stuck && anchor?.isConnected && typeof anchor.getBoundingClientRect === 'function') {
      const delta = anchor.getBoundingClientRect().top - anchorTop;
      if (delta) scroller.scrollTop += delta;
      if (typeof CustomEvent === 'function' && typeof settleTarget?.dispatchEvent === 'function') {
        settleTarget.dispatchEvent(new CustomEvent('chat-layout-settle', { bubbles: true }));
      }
    } else if (!stuck && typeof CustomEvent === 'function' && typeof settleTarget?.dispatchEvent === 'function') {
      settleTarget.dispatchEvent(new CustomEvent('chat-layout-settle', { bubbles: true }));
    } else if (stuck && typeof CustomEvent === 'function') {
      if (typeof settleTarget?.dispatchEvent === 'function') {
        settleTarget.dispatchEvent(new CustomEvent('chat-image-settle', { bubbles: true }));
      }
    }
  };

  // Show source cleanly while async first-time render runs, then swap in SVG.
  diagramHost.hidden = true;
  sourcePre.hidden = false;
  void renderMermaidSVG(text, theme).then((svg) => {
    if (!wrap.isConnected && !wrap.closest?.('.agent-chat')?.parentNode) return;
    if (!mountSanitizedSVG(diagramHost, namespaceMermaidSVGIds(svg, `blk-${++mermaidSeq}`))) throw new Error('图表 SVG 校验未通过');
    currentSVG = svg;
    errNote.hidden = true;
    zoomBtn.hidden = false;
    if (mode === 'diagram') {
      withScrollerAnchor(() => {
        diagramHost.hidden = false;
        sourcePre.hidden = true;
      });
    }
  }).catch((err) => {
    if (!wrap.isConnected && !wrap.closest?.('.agent-chat')?.parentNode) return;
    currentSVG = '';
    diagramHost.hidden = true;
    sourcePre.hidden = false;
    zoomBtn.hidden = true;
    toggleBtn.hidden = true;
    errNote.textContent = `Mermaid 语法解析未通过，已展示原始源码（${err?.message || err}）`;
    withScrollerAnchor(() => {
      errNote.hidden = false;
    });
  });

  return wrap;
}
