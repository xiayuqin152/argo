// The three-way image comparison UI shared by Argo's page (checkpoint file
// diff) and the loom-bridge webview (review / HEAD diff). The two runtime
// packages carry byte-identical copies; web/dev/test/image-diff.test.mjs
// guards the drift.
//
//   const view = createImageDiff({ before, after, missingBefore, missingAfter });
//   stage.append(view.el);
//
// A side is {url} or {base64} (the webview) or null. Side-by-side and overlay
// use the decoded <img>; the difference canvas is built only when that mode
// is first opened, at a bounded preview resolution, in row slices.
import { clampZoom, fitScale, commonSize, diffSize, diffRows, sniffMime, diffSummary } from './image-diff-core.js';

const CHUNK_PIXELS = 262144; // per slice: about 2-8 ms of pixel work
const ZOOM_STEP = 1.25;

function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v == null || v === false) continue;
      if (k === 'class') el.className = v;
      else if (k === 'text') el.textContent = v;
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? '' : String(v));
    }
  }
  for (const kid of kids.flat(Infinity)) if (kid != null) el.append(kid.nodeType ? kid : document.createTextNode(String(kid)));
  return el;
}

function decodeBase64(text) {
  const bin = atob(String(text || ''));
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function prepare(side, label) {
  if (!side) return null;
  const out = { label: side.label || label, url: '', img: null, width: 0, height: 0, error: '', revoke: false };
  let bytes = null;
  if (side.bytes instanceof Uint8Array) bytes = side.bytes;
  else if (typeof side.base64 === 'string') bytes = decodeBase64(side.base64);
  if (bytes) {
    const mime = sniffMime(bytes);
    if (!mime) { out.error = '不是支持的图片类型'; return out; }
    out.url = URL.createObjectURL(new Blob([bytes], { type: mime }));
    out.revoke = true;
  } else if (typeof side.url === 'string' && side.url) {
    out.url = side.url;
  } else {
    out.error = '图片地址为空';
    return out;
  }
  return out;
}

function loadImage(side) {
  if (!side || side.error) return Promise.resolve();
  return new Promise((resolve) => {
    const img = new Image();
    img.decoding = 'async';
    img.alt = side.label;
    img.onload = () => {
      if (side.destroyed) { resolve(); return; }
      side.img = img; side.width = img.naturalWidth; side.height = img.naturalHeight; resolve();
    };
    img.onerror = () => { side.error = '图片无法读取'; resolve(); };
    img.src = side.url;
  });
}

const sizeText = (side) => (side?.img ? `${side.width}×${side.height}` : '');

// createImageDiff builds the viewer. opts:
//   before / after   {url} | {base64} | null
//   beforeLabel / afterLabel       pane captions (default 修改前 / 修改后)
//   missingBefore / missingAfter   placeholders for a one-sided change
//   mode             'side' (default) | 'overlay' | 'diff'
export function createImageDiff(opts = {}) {
  const before = prepare(opts.before, opts.beforeLabel || '修改前');
  const after = prepare(opts.after, opts.afterLabel || '修改后');
  const sides = { before, after };
  const missing = {
    before: before ? '' : (opts.missingBefore || '没有修改前的版本'),
    after: after ? '' : (opts.missingAfter || '没有修改后的版本'),
  };
  const state = { mode: opts.mode || 'side', zoom: null, fit: true, pct: 50, ready: false, destroyed: false, diff: null, diffRun: 0 };
  let statusText = ''; // explicit progress/result; empty means the default size line

  const modeButtons = {};
  const zoomLabel = h('output', { class: 'imgdiff-zoom-label', 'aria-live': 'off' }, '100%');
  const status = h('span', { class: 'imgdiff-status', role: 'status', 'aria-live': 'polite' });
  const modeGroup = h('div', { class: 'imgdiff-modes', role: 'group', 'aria-label': '对比方式' });
  for (const [id, title] of [['side', '并排'], ['overlay', '叠加滑块'], ['diff', '差异高亮']]) {
    const b = h('button', { type: 'button', class: 'imgdiff-mode', dataset: { mode: id }, 'aria-pressed': state.mode === id ? 'true' : 'false', onclick: () => setMode(id) }, title);
    modeButtons[id] = b;
    modeGroup.append(b);
  }
  const stage = h('div', { class: 'imgdiff-stage' });
  const root = h('div', { class: 'imgdiff', dataset: { mode: state.mode, draft: 'off' } },
    h('div', { class: 'imgdiff-bar' }, modeGroup,
      h('div', { class: 'imgdiff-zoom' },
        h('button', { type: 'button', class: 'imgdiff-zoom-btn', 'aria-label': '缩小', title: '缩小', onclick: () => zoomBy(1 / ZOOM_STEP) }, '−'),
        zoomLabel,
        h('button', { type: 'button', class: 'imgdiff-zoom-btn', 'aria-label': '放大', title: '放大', onclick: () => zoomBy(ZOOM_STEP) }, '+'),
        h('button', { type: 'button', class: 'imgdiff-zoom-btn', onclick: () => fitNow() }, '适合')),
      status),
    stage);

  let scrollA = null, scrollB = null, syncing = false, ro = null, diffTimer = 0;

  const both = () => !!(before?.img && after?.img);
  const oneSided = () => !!(before?.img || after?.img);

  function setStatus(text) { statusText = String(text || ''); status.textContent = statusText; }
  // The line under the toolbar: sizes while browsing, progress while the
  // difference canvas is being built.
  function defaultLine() {
    if (!state.ready) {
      const errors = [before, after].filter((s) => s?.error).map((s) => `${s.label}：${s.error}`);
      return errors.length ? errors.join('；') : '正在读取图片…';
    }
    const parts = [];
    for (const which of ['before', 'after']) {
      const side = sides[which];
      if (side?.img) parts.push(`${side.label} ${sizeText(side)}`);
      else if (side?.error) parts.push(`${side.label}：${side.error}`);
      else parts.push(missing[which]);
    }
    return parts.filter(Boolean).join(' · ');
  }
  function setZoomLabel() { zoomLabel.textContent = Math.round((state.zoom || 0) * 100) + '%'; }

  // The stage size is the fit target; a missing side still keeps its column.
  function stageBox(sideBySide) {
    const w = stage.clientWidth || root.clientWidth || 640;
    const hgt = stage.clientHeight || 360;
    return { width: Math.max(40, sideBySide ? (w - 12) / 2 : w - 12), height: Math.max(40, hgt - 34) };
  }

  function fitZoom() {
    if (!oneSided()) return 1;
    if (state.mode === 'side') {
      const list = [before, after].filter((s) => s?.img).map((s) => ({ width: s.width, height: s.height }));
      return fitScale(list, stageBox(true), false); // the box is already one column
    }
    const common = commonSize(before, after);
    return fitScale([{ width: common.width, height: common.height }], stageBox(false), false);
  }

  function applyZoom() {
    if (state.destroyed) return;
    if (state.fit || state.zoom == null) state.zoom = fitZoom();
    setZoomLabel();
    if (state.mode === 'side') {
      for (const side of [before, after]) if (side?.img) {
        side.img.style.width = Math.max(1, Math.round(side.width * state.zoom)) + 'px';
        side.img.style.height = 'auto';
      }
      stage.dataset.zoom = String(state.zoom);
    } else if (state.mode === 'overlay') {
      const common = commonSize(before, after);
      const stack = stage.querySelector('.imgdiff-overlay-stack');
      if (stack) {
        stack.style.width = Math.max(1, Math.round(common.width * state.zoom)) + 'px';
        stack.style.height = Math.max(1, Math.round(common.height * state.zoom)) + 'px';
        for (const side of [before, after]) if (side?.img) {
          side.img.style.width = Math.max(1, Math.round(side.width * state.zoom)) + 'px';
          side.img.style.height = Math.max(1, Math.round(side.height * state.zoom)) + 'px';
        }
      }
      stage.dataset.zoom = String(state.zoom);
    } else if (state.diff?.canvas) {
      const shown = (state.diff.canvas.width / state.diff.scale) * state.zoom;
      state.diff.canvas.style.width = Math.max(1, Math.round(shown)) + 'px';
      state.diff.canvas.style.height = 'auto';
      stage.dataset.zoom = String(state.zoom);
    }
  }

  function fitNow() { state.fit = true; state.zoom = null; applyZoom(); }
  function zoomBy(factor) {
    state.zoom = clampZoom((state.fit || state.zoom == null ? fitZoom() : state.zoom) * factor);
    state.fit = false;
    applyZoom();
  }
  function setOverlay(pct) {
    state.pct = Math.max(0, Math.min(100, Number(pct) || 0));
    const stack = stage.querySelector('.imgdiff-overlay-stack');
    if (!stack) return;
    const afterImg = stack.querySelector('.imgdiff-layer-after');
    if (afterImg) afterImg.style.clipPath = `inset(0 0 0 ${state.pct}%)`;
    const divider = stack.querySelector('.imgdiff-divider');
    if (divider) divider.style.left = state.pct + '%';
    const range = stage.querySelector('.imgdiff-range');
    if (range && Number(range.value) !== state.pct) range.value = String(state.pct);
  }

  function sidePane(side, which) {
    const scroll = h('div', { class: 'imgdiff-scroll', tabindex: '0', 'aria-label': side?.img ? `${side.label}，可滚动` : side?.label || which });
    if (side?.img) {
      side.img.className = `imgdiff-img imgdiff-img-${which}`;
      scroll.append(side.img);
    } else {
      scroll.append(h('div', { class: 'imgdiff-missing', text: side?.error ? `${side.label}：${side.error}` : missing[which] }));
    }
    return h('figure', { class: 'imgdiff-pane', dataset: { side: which } },
      h('figcaption', null, side?.img ? `${side.label}${sizeText(side) ? ` · ${sizeText(side)}` : ''}` : side?.label || which), scroll);
  }

  function renderSide() {
    const panes = [];
    for (const which of ['before', 'after']) {
      const side = sides[which];
      if (!side?.img && !side) {
        panes.push(h('figure', { class: 'imgdiff-pane', dataset: { side: which } },
          h('figcaption', null, which === 'before' ? (opts.beforeLabel || '修改前') : (opts.afterLabel || '修改后')),
          h('div', { class: 'imgdiff-scroll' }, h('div', { class: 'imgdiff-missing', text: missing[which] }))));
      } else {
        panes.push(sidePane(side, which));
      }
    }
    stage.replaceChildren(h('div', { class: 'imgdiff-side' }, panes));
    scrollA = stage.querySelector('.imgdiff-pane[data-side="before"] .imgdiff-scroll');
    scrollB = stage.querySelector('.imgdiff-pane[data-side="after"] .imgdiff-scroll');
    for (const el of [scrollA, scrollB]) {
      if (!el) continue;
      el.addEventListener('scroll', () => {
        if (syncing) return;
        syncing = true;
        const other = el === scrollA ? scrollB : scrollA;
        if (other) { other.scrollLeft = el.scrollLeft; other.scrollTop = el.scrollTop; }
        syncing = false;
      });
    }
  }

  function renderOverlay() {
    if (!both()) {
      stage.replaceChildren(h('div', { class: 'imgdiff-missing' }, '两个版本都是图片时才能叠加对比。'));
      return;
    }
    before.img.className = 'imgdiff-img imgdiff-layer-before';
    after.img.className = 'imgdiff-img imgdiff-layer-after';
    const stack = h('div', { class: 'imgdiff-overlay-stack' }, before.img, after.img,
      h('div', { class: 'imgdiff-divider', 'aria-hidden': 'true' }, h('span', { class: 'imgdiff-divider-handle' })),
      h('span', { class: 'imgdiff-tag imgdiff-tag-before', text: before.label }),
      h('span', { class: 'imgdiff-tag imgdiff-tag-after', text: after.label }));
    const range = h('input', {
      type: 'range', class: 'imgdiff-range', min: '0', max: '100', step: '1', value: String(state.pct),
      'aria-label': '叠加位置：拖动查看修改前与修改后',
      oninput: (e) => setOverlay(e.target.value),
    });
    // Pointer dragging anywhere on the stack moves the divider; the range is
    // the keyboard/accessibility path and must keep its own events.
    let dragging = false;
    const at = (e) => {
      const r = stack.getBoundingClientRect();
      if (!r.width) return;
      setOverlay(((e.clientX - r.left) / r.width) * 100);
    };
    stack.addEventListener('pointerdown', (e) => {
      if (e.target.closest('input')) return;
      dragging = true;
      try { stack.setPointerCapture(e.pointerId); } catch { /* not pointer-capturable */ }
      at(e);
    });
    stack.addEventListener('pointermove', (e) => { if (dragging) at(e); });
    stack.addEventListener('pointerup', () => { dragging = false; });
    stack.addEventListener('pointercancel', () => { dragging = false; });
    stage.replaceChildren(h('div', { class: 'imgdiff-overlay-wrap' }, stack, range));
    setOverlay(state.pct);
  }

  function renderDiffCanvas(summary) {
    if (!state.diff?.canvas) return;
    const scroll = h('div', { class: 'imgdiff-diff-scroll' }, state.diff.canvas);
    stage.replaceChildren(h('div', { class: 'imgdiff-diff' }, scroll));
    applyZoom();
    if (summary) setStatus(summary);
  }

  // A sandboxed SVG response (Content-Security-Policy: sandbox on /api/image)
  // makes the browser treat the image as opaque for canvas reads. Fetching the
  // same bytes again as a same-origin blob gives a readable image without
  // weakening the endpoint's header. Only paid when a canvas read really
  // failed; base64 sides (the webview) never need it.
  async function loadPixelCopies() {
    if (typeof opts.fetchBlob !== 'function') return false;
    let ok = true;
    for (const side of [before, after]) {
      if (state.destroyed) return false;
      if (side?.pixelImg) continue;
      if (!side?.url) { ok = false; continue; }
      let objectURL = '';
      try {
        const blob = await opts.fetchBlob(side.url);
        // destroy() cannot revoke a URL that a late fetch has not created yet.
        if (state.destroyed) return false;
        if (side.pixelURL) { URL.revokeObjectURL(side.pixelURL); side.pixelURL = ''; }
        objectURL = URL.createObjectURL(blob);
        side.pixelURL = objectURL;
        const pixelImg = await new Promise((resolve, reject) => {
          const img = new Image();
          img.onload = () => resolve(img);
          img.onerror = () => reject(new Error('图片无法读取'));
          img.src = objectURL;
        });
        if (state.destroyed) {
          if (side.pixelURL === objectURL) { URL.revokeObjectURL(objectURL); side.pixelURL = ''; }
          return false;
        }
        side.pixelImg = pixelImg;
      } catch {
        if (objectURL && side.pixelURL === objectURL) { URL.revokeObjectURL(objectURL); side.pixelURL = ''; }
        ok = false;
      }
    }
    return ok;
  }

  async function computeDiff() {
    if (!both() || state.diff || state.diffRun) return;
    const run = ++state.diffRun;
    const common = commonSize(before, after);
    const size = diffSize(common.width, common.height);
    const scale = size.width / common.width;
    const makeCanvas = () => {
      const c = document.createElement('canvas');
      c.width = size.width; c.height = size.height;
      return { canvas: c, ctx: c.getContext('2d', { willReadFrequently: true }) };
    };
    let { canvas, ctx } = makeCanvas();
    const draw = (side) => {
      const source = side.pixelImg || side.img;
      ctx.clearRect(0, 0, size.width, size.height);
      ctx.drawImage(source, 0, 0, Math.max(1, Math.round(side.width * scale)), Math.max(1, Math.round(side.height * scale)));
      return ctx.getImageData(0, 0, size.width, size.height).data;
    };
    let a, b;
    try { a = draw(before); b = draw(after); } catch (e) {
      if (!(await loadPixelCopies())) {
        if (run === state.diffRun) {
          state.diffRun = 0;
          setStatus('无法计算差异：图片受保护或格式不受支持');
        }
        return;
      }
      if (state.destroyed || run !== state.diffRun) {
        canvas.width = 0; canvas.height = 0;
        return;
      }
      canvas.width = 0; canvas.height = 0;
      ({ canvas, ctx } = makeCanvas());
      try { a = draw(before); b = draw(after); } catch (e2) {
        if (run === state.diffRun) {
          state.diffRun = 0;
          setStatus('无法计算差异：图片受保护或格式不受支持');
        }
        return;
      }
    }
    if (state.destroyed || run !== state.diffRun) return;
    const out = ctx.createImageData(size.width, size.height);
    const rows = Math.max(1, Math.floor(CHUNK_PIXELS / size.width));
    let row = 0, changed = 0;
    setStatus(`正在计算差异… 0%`);
    const step = () => {
      if (state.destroyed || run !== state.diffRun) return;
      const end = Math.min(size.height, row + rows);
      const from = row * size.width * 4, to = end * size.width * 4;
      changed += diffRows(a.subarray(from, to), b.subarray(from, to), out.data.subarray(from, to));
      row = end;
      if (row < size.height) {
        setStatus(`正在计算差异… ${Math.floor((row / size.height) * 100)}%`);
        diffTimer = setTimeout(step, 0);
        return;
      }
      ctx.putImageData(out, 0, 0);
      const summary = diffSummary(changed, size.width * size.height);
      state.diff = { canvas, changed, total: size.width * size.height, scale, scaled: size.scaled };
      const detail = size.scaled ? `${summary.text}；按 ${size.width}×${size.height} 的预览分辨率计算，原图 ${common.width}×${common.height}` : summary.text;
      if (state.mode === 'diff') renderDiffCanvas(detail);
      else setStatus(detail);
    };
    step();
  }

  function render() {
    if (state.destroyed) return;
    for (const [id, b] of Object.entries(modeButtons)) {
      b.setAttribute('aria-pressed', id === state.mode ? 'true' : 'false');
    }
    root.dataset.mode = state.mode;
    const needBoth = state.mode === 'overlay' || state.mode === 'diff';
    if (needBoth && !both()) {
      stage.replaceChildren(h('div', { class: 'imgdiff-missing' }, state.mode === 'overlay' ? '两个版本都是图片时才能叠加对比。' : '两个版本都是图片时才能计算差异。'));
      setStatus(state.ready ? '只有一侧图片' : '正在读取图片…');
      return;
    }
    if (state.mode === 'side') renderSide();
    else if (state.mode === 'overlay') renderOverlay();
    else if (state.diff?.canvas) { renderDiffCanvas(); setZoomLabel(); }
    else {
      stage.replaceChildren(h('div', { class: 'imgdiff-progress', role: 'status' }, '正在准备差异…'));
      computeDiff();
    }
    if (state.mode !== 'diff') applyZoom();
    status.textContent = statusText || defaultLine();
  }

  function setMode(mode) {
    if (!['side', 'overlay', 'diff'].includes(mode)) return;
    if ((mode === 'overlay' || mode === 'diff') && !both()) return;
    if (state.mode !== mode) { state.fit = true; state.zoom = null; setStatus(''); }
    state.mode = mode;
    render();
  }

  // Ctrl/Cmd+wheel zooms; a plain wheel keeps scrolling the pane.
  stage.addEventListener('wheel', (e) => {
    if (!(e.ctrlKey || e.metaKey)) return;
    e.preventDefault();
    zoomBy(e.deltaY < 0 ? ZOOM_STEP : 1 / ZOOM_STEP);
  }, { passive: false });
  if (typeof ResizeObserver !== 'undefined') {
    ro = new ResizeObserver(() => { if (state.fit) applyZoom(); });
    ro.observe(stage);
  }

  const destroy = () => {
    state.destroyed = true;
    clearTimeout(diffTimer);
    state.diffRun++;
    ro?.disconnect();
    if (state.diff?.canvas) {
      state.diff.canvas.width = 0;
      state.diff.canvas.height = 0;
    }
    state.diff = null;
    for (const side of [before, after]) {
      if (!side) continue;
      side.destroyed = true;
      for (const el of [side.img, side.pixelImg]) {
        if (!el) continue;
        el.onload = null;
        el.onerror = null;
        el.removeAttribute?.('src');
      }
      side.img = null;
      side.pixelImg = null;
      if (side.revoke && side.url) { URL.revokeObjectURL(side.url); side.url = ''; }
      if (side.pixelURL) { URL.revokeObjectURL(side.pixelURL); side.pixelURL = ''; }
    }
  };

  render();
  Promise.all([loadImage(before), loadImage(after)]).then(() => {
    if (state.destroyed) return;
    state.ready = true;
    for (const id of ['overlay', 'diff']) {
      modeButtons[id].disabled = !both();
      modeButtons[id].title = both() ? '' : '两个版本都是图片时可用';
    }
    if (!oneSided()) {
      setStatus([missing.before, missing.after].filter(Boolean).join('；') || '没有图片');
      return;
    }
    state.fit = true;
    state.zoom = null;
    render();
  });

  return { el: root, stage, modeButtons, state, destroy, setMode, setOverlay, zoomBy, fit: fitNow };
}
