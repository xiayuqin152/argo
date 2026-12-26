import { nativeArtifact } from './artifact-native.js';
import { h, icon, bus, basename, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { modal, toastError } from './ui.js';
import { post, inNativeShell } from './bridge.js';
import { isImage, previewKind, fileURL, inlineURL, referencedFiles, zoomTo } from './images-model.js';
import { activeHostID, absoluteURL, clientFor } from './host-client.js';
import { ensureMediaKey, mediaKey, mediaURL, pageKey, retryImageWithMediaKey } from './page-key.js';
import { navigationIntent } from './navigation.js';
import { agentContext } from './contexts.js';

// Image/artifact URLs are host resources. A link clicked in a terminal keeps
// its own host even if the page later moves.
const onHost = (file) => ({ ...file, hostID: file.hostID || activeHostID() });
import { openDataPreview } from './data-preview.js';

let hoverTimer, bubble, hoverBound = false;
function onHoverPointerDown() { if (bubble) leaveImage(); }
function onHoverKeyDown(e) {
  if (!bubble || e?.key !== 'Escape' || e.isComposing || e.keyCode === 229) return;
  leaveImage();
}
function bindHoverDismiss() {
  if (hoverBound || typeof document === 'undefined' || typeof document.addEventListener !== 'function') return;
  hoverBound = true;
  document.addEventListener('pointerdown', onHoverPointerDown, true);
  document.addEventListener('keydown', onHoverKeyDown, true);
}
function unbindHoverDismiss() {
  if (!hoverBound) return;
  hoverBound = false;
  if (typeof document !== 'undefined') {
    document.removeEventListener?.('pointerdown', onHoverPointerDown, true);
    document.removeEventListener?.('keydown', onHoverKeyDown, true);
  }
}
export function leaveImage() {
  clearTimeout(hoverTimer);
  hoverTimer = 0;
  unbindHoverDismiss();
  const img = bubble?.querySelector('img');
  // A detached image can still fail after another hover owns the bubble.
  img?.removeEventListener('error', leaveImage);
  img?.removeAttribute('src');
  bubble?.remove(); bubble = null;
}
export function hoverImage(ev, file) {
  ensureStylesheet('images', asset('/css/images.css'));
  file = onHost(file);
  leaveImage();
  const x = ev.clientX, y = ev.clientY;
  const startHost = activeHostID(), startWs = app?.wsId;
  hoverTimer = setTimeout(() => {
    hoverTimer = 0;
    if (activeHostID() !== startHost || app?.wsId !== startWs) return;
    const img = h('img', { src: mediaURL(fileURL(file)), alt: basename(file.path) });
    bubble = h('div.image-hover', { 'data-native-overlay': true, role: 'tooltip', style: { left: Math.max(4, Math.min(x, window.innerWidth - 250)) + 'px', top: Math.max(4, Math.min(y + 18, window.innerHeight - 210)) + 'px' } }, img);
    img.addEventListener('error', leaveImage, { once: true });
    document.body.append(bubble);
    bindHoverDismiss();
  }, 400);
}

const isSafeImageURL = (u) => typeof u === 'string' && (u.startsWith('/api/') || u.startsWith('blob:'));
const isSafeLeafURL = (u) => typeof u === 'string' && u.startsWith('/api/');

function imageSrc(file) {
  if (typeof file?.url === 'string' && file.url) return isSafeImageURL(file.url) ? file.url : null;
  return file?.path ? fileURL(file) : inlineURL(file?.image);
}

function imageLeafURL(file) {
  if (typeof file?.leafUrl === 'string' && isSafeLeafURL(file.leafUrl)) {
    try { return clientFor(file.hostID).leafPath(file.leafUrl); } catch { return undefined; }
  }
  if (typeof file?.url === 'string' && file.url) {
    if (!isSafeLeafURL(file.url)) return undefined;
    try { return clientFor(file.hostID).leafPath(file.url); } catch { return undefined; }
  }
  return file?.path ? fileURL(file, isImage(file.path), { leaf: true }) : undefined;
}

function imageName(file) {
  if (typeof file?.name === 'string' && file.name) return file.name;
  if (file?.path) return basename(file.path);
  return 'Argo-image.' + (file?.image?.type?.split?.('/')[1] || 'png');
}

function imgDataURL(img) {
  if (!img?.naturalWidth || !img?.naturalHeight) return null;
  const canvas = document.createElement('canvas');
  canvas.width = img.naturalWidth; canvas.height = img.naturalHeight;
  try { canvas.getContext('2d').drawImage(img, 0, 0); return canvas.toDataURL('image/png'); }
  catch { return null; }
  finally { canvas.width = 0; canvas.height = 0; }
}

function imageTitle(file) {
  return file?.name || (file?.path ? basename(file.path) : 'Agent 截图');
}

const STRIP_IMAGE_SEL = 'button.chat-attachment-preview, button.chat-image-thumb, button.image-thumb';
function handleStripArrowNav(container, e) {
  if (!container || !e || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey) return;
  if (e.isComposing || e.keyCode === 229) return;
  if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
  const current = e.target?.closest?.(STRIP_IMAGE_SEL);
  if (!current || !container.contains?.(current)) return;
  if (typeof container.querySelectorAll !== 'function') return;
  const items = [...container.querySelectorAll(STRIP_IMAGE_SEL)].filter((el) => !el.disabled && !el.hidden);
  const i = items.indexOf(current);
  if (i < 0 || items.length < 2) return;
  const nextIndex = Math.max(0, Math.min(items.length - 1, i + (e.key === 'ArrowRight' ? 1 : -1)));
  e.preventDefault();
  e.stopPropagation();
  if (nextIndex === i) return;
  const target = items[nextIndex];
  target.focus();
  target.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
}

function dragOut(el, fileOrFn, srcOrFn) {
  el.draggable = true;
  el.addEventListener('dragstart', (e) => {
    const file = typeof fileOrFn === 'function' ? fileOrFn() : fileOrFn;
    const src = typeof srcOrFn === 'function' ? srcOrFn() : srcOrFn;
    if (!file || !src) return;
    const leaf = imageLeafURL(file);
    const name = imageName(file);
    if (inNativeShell()) {
      e.preventDefault();
      post({ type: 'artifact', op: 'drag', hostID: file.hostID, url: leaf,
        image: leaf ? undefined : (src.startsWith('data:') ? src : imgDataURL(el) || undefined), name });
    } else {
      const direct = typeof file.url === 'string' && file.url.startsWith('/api/') ? file.url
        : file.path ? fileURL(file, isImage(file.path)) : '';
      if (direct) {
        const url = absoluteURL(mediaURL(direct));
        e.dataTransfer.setData('text/uri-list', url);
        e.dataTransfer.setData('DownloadURL', `application/octet-stream:${name}:${url}`);
      }
    }
  });
}

async function copyImage(file, src, img) {
  if (inNativeShell()) {
    const leaf = imageLeafURL(file);
    const image = leaf ? undefined : (src.startsWith('data:') ? src : imgDataURL(img));
    if (!leaf && !image) throw new Error('图片还未加载');
    await nativeArtifact('copy', { hostID: file.hostID, url: leaf, image });
    return;
  }
  if (!navigator.clipboard?.write || !window.ClipboardItem) throw new Error('当前浏览器不支持复制图片，请下载后复制');
  // Use PNG for ClipboardItem; canvas treats SVG only as an <img> source.
  const png = new Promise((resolve, reject) => {
    const canvas = document.createElement('canvas');
    canvas.width = img.naturalWidth; canvas.height = img.naturalHeight;
    if (!canvas.width || !canvas.height) { reject(new Error('图片还未加载')); return; }
    try {
      canvas.getContext('2d').drawImage(img, 0, 0);
      canvas.toBlob((b) => {
        canvas.width = 0; canvas.height = 0;
        if (b) resolve(b); else reject(new Error('无法复制图片'));
      }, 'image/png');
    } catch (e) {
      canvas.width = 0; canvas.height = 0;
      reject(e);
    }
  });
  await navigator.clipboard.write([new ClipboardItem({ 'image/png': png })]);
}

const WHEEL_STEP_COOLDOWN_MS = 280;

export async function viewImage(file, opts = {}) {
  ensureStylesheet('images', asset('/css/images.css'));
  leaveImage();
  if (typeof mediaKey === 'function' && typeof pageKey === 'function' && !mediaKey() && pageKey() && typeof ensureMediaKey === 'function') {
    await ensureMediaKey();
  }
  const rawList = Array.isArray(opts?.images) ? opts.images
    : Array.isArray(file?.images) ? file.images
      : null;
  const hasExplicitIndex = Number.isInteger(opts?.index) || Number.isInteger(file?.index);
  const rawIndex = Number.isInteger(opts?.index) ? opts.index
    : Number.isInteger(file?.index) ? file.index
      : 0;
  const hostFallback = file?.hostID || activeHostID();
  const items = [];
  let mappedIndex = -1;
  if (rawList && rawList.length) {
    for (let i = 0; i < rawList.length; i++) {
      const raw = rawList[i];
      if (!raw || typeof raw !== 'object') continue;
      const normalized = onHost({ ...raw, hostID: raw.hostID || hostFallback });
      const src = imageSrc(normalized);
      if (!src) continue;
      if (i === rawIndex) mappedIndex = items.length;
      items.push({ file: normalized, src, title: imageTitle(normalized) });
    }
  }
  if (!items.length && file && typeof file === 'object') {
    const normalized = onHost(file);
    const src = imageSrc(normalized);
    if (src) items.push({ file: normalized, src, title: imageTitle(normalized) });
  }
  if (!items.length) throw new Error('无效的图片');

  let index;
  if (mappedIndex >= 0) {
    index = mappedIndex;
  } else if (rawList && rawList.length) {
    if (!hasExplicitIndex && file && typeof file === 'object') {
      const fSrc = imageSrc(onHost(file));
      const found = fSrc ? items.findIndex((it) => it.src === fSrc) : -1;
      index = found >= 0 ? found : 0;
    } else {
      index = Math.max(0, Math.min(items.length - 1, rawIndex));
    }
  } else {
    index = 0;
  }

  const multi = items.length > 1;
  const current = () => items[index];
  const currentFile = () => current().file;
  const currentSrc = () => current().src;

  let zoom = 1;
  let imgFailed = false;
  let heading = null;
  let dialogBox = null, closeViewer;
  let lastWheelStepAt = 0;
  let swipe = null;

  const img = h('img.image-full', { src: mediaURL(currentSrc()), alt: current().title });
  dragOut(img, currentFile, currentSrc);

  const label = h('output', '100%');
  const counter = multi ? h('span.image-counter', { 'aria-live': 'polite' }, `${index + 1} / ${items.length}`) : null;
  const error = h('p.error-text', { role: 'status' });

  const resetZoom = () => {
    zoom = 1;
    img.style.width = '';
    img.style.maxWidth = '100%';
    label.textContent = '100%';
  };
  const setZoom = (v) => {
    zoom = zoomTo(v);
    img.style.width = (Math.min(img.naturalWidth || 1, viewport.clientWidth || img.naturalWidth || 1) * zoom) + 'px';
    img.style.maxWidth = 'none';
    label.textContent = Math.round(zoom * 100) + '%';
  };
  const act = (text, fn) => h('button.btn.sm', { type: 'button', onclick: fn }, text);
  const openFileBtn = act('在标签页打开', () => {
    const f = currentFile();
    if (f.path) { closeViewer(null, { restoreFocus: false }); bus.emit('open-path', f); }
  });
  const syncOpenFile = () => { openFileBtn.hidden = !currentFile().path; };
  img.addEventListener('load', () => {
    if (img.getAttribute('src') !== mediaURL(currentSrc())) return;
    imgFailed = false;
    error.textContent = '';
    syncOpenFile();
  });
  img.addEventListener('error', () => {
    if (img.getAttribute('src') !== mediaURL(currentSrc())) return;
    imgFailed = true;
    error.textContent = '图片无法读取，临时路径可能已过期或文件已移走。';
    syncOpenFile();
  });

  const prevBtn = multi ? h('button.image-nav.image-nav-prev', {
    type: 'button',
    'aria-label': '上一张图片',
    title: '上一张 (←)',
    onclick: () => step(-1),
  }, icon('back')) : null;
  const nextBtn = multi ? h('button.image-nav.image-nav-next', {
    type: 'button',
    'aria-label': '下一张图片',
    title: '下一张 (→)',
    onclick: () => step(1),
  }, icon('chevron')) : null;

  let filmButtons = [];
  let filmstrip = null;
  if (multi) {
    filmButtons = items.map((it, i) => {
      const thumbImg = h('img', { src: mediaURL(it.src), alt: it.title, loading: 'lazy', decoding: 'async' });
      const btn = h('button.image-filmstrip-item', {
        type: 'button',
        title: it.title,
        'aria-label': `第 ${i + 1} 张：${it.title}`,
        onclick: () => goTo(i),
      }, thumbImg);
      thumbImg.addEventListener('error', () => btn.classList.add('image-filmstrip-failed'), { once: true });
      return btn;
    });
    filmstrip = h('div.image-filmstrip', { role: 'group', 'aria-label': '图片缩略图列表' }, ...filmButtons);
  }

  const syncNav = (scrollThumb = true) => {
    if (!multi) return;
    prevBtn.disabled = index <= 0;
    nextBtn.disabled = index >= items.length - 1;
    filmButtons.forEach((btn, i) => {
      if (i === index) btn.setAttribute('aria-current', 'true');
      else btn.removeAttribute('aria-current');
    });
    if (scrollThumb) filmButtons[index]?.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
  };

  const goTo = (nextIndex) => {
    const clamped = Math.max(0, Math.min(items.length - 1, nextIndex));
    if (clamped === index) return false;
    index = clamped;
    const item = current();
    imgFailed = false;
    resetZoom();
    viewport.scrollLeft = 0;
    viewport.scrollTop = 0;
    error.textContent = '';
    img.setAttribute('src', mediaURL(item.src));
    img.setAttribute('alt', item.title);
    if (heading) heading.textContent = item.title;
    if (counter) counter.textContent = `${index + 1} / ${items.length}`;
    syncNav(true);
    syncOpenFile();
    return true;
  };
  const step = (delta) => goTo(index + delta);

  const tools = h('div.image-tools',
    act('−', () => setZoom(zoom / 1.25)),
    label,
    act('+', () => setZoom(zoom * 1.25)),
    act('适合窗口', resetZoom),
    counter,
    act('复制图片', async () => { try { await copyImage(currentFile(), currentSrc(), img); } catch (e) { toastError('', e); } }),
    openFileBtn,
    h('span.sub', inNativeShell() ? '拖动图片可导出到 Finder / 飞书' : '可拖动或下载图片'));

  const viewport = h('div.image-viewport', {
    onwheel: (e) => {
      if (e.ctrlKey || e.metaKey) {
        e.preventDefault();
        setZoom(zoom * (e.deltaY < 0 ? 1.1 : 1 / 1.1));
        return;
      }
      if (!multi || zoom !== 1) return;
      const ax = Math.abs(e.deltaX || 0);
      const ay = Math.abs(e.deltaY || 0);
      if (ax > ay * 1.2 && ax > 25) {
        e.preventDefault();
        const now = Date.now();
        if (now - lastWheelStepAt < WHEEL_STEP_COOLDOWN_MS) return;
        if (step(e.deltaX > 0 ? 1 : -1)) lastWheelStepAt = now;
      }
    },
    onpointerdown: (e) => {
      if (!multi || zoom !== 1) return;
      if (e.pointerType !== 'touch' && e.pointerType !== 'pen') return;
      swipe = { id: e.pointerId, x: e.clientX, y: e.clientY };
    },
    onpointerup: (e) => {
      if (!swipe || e.pointerId !== swipe.id) return;
      const dx = e.clientX - swipe.x;
      const dy = e.clientY - swipe.y;
      swipe = null;
      if (!multi || zoom !== 1) return;
      if (Math.abs(dx) > 50 && Math.abs(dy) < 80) step(dx < 0 ? 1 : -1);
    },
    onpointercancel: (e) => {
      if (swipe && e.pointerId === swipe.id) swipe = null;
    },
  }, img);

  const viewportWrap = h('div.image-viewport-wrap', viewport, prevBtn, nextBtn);
  const viewer = h('div.image-viewer', tools, error, viewportWrap, filmstrip);

  syncNav(false);
  syncOpenFile();

  const onKeyDown = (e) => {
    if (e.isComposing || e.keyCode === 229) return;
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (dialogBox) {
      const overlays = typeof document !== 'undefined' ? document.getElementById?.('overlays') : null;
      if (overlays?.querySelector?.('.menu')) return;
      const dialogs = overlays?.querySelectorAll?.('.dialog');
      if (dialogs?.length && dialogs[dialogs.length - 1] !== dialogBox) return;
    }
    const tag = e.target?.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || e.target?.isContentEditable) return;
    if (e.key === 'ArrowLeft') {
      if (multi) { e.preventDefault(); e.stopPropagation(); step(-1); }
    } else if (e.key === 'ArrowRight') {
      if (multi) { e.preventDefault(); e.stopPropagation(); step(1); }
    } else if (e.key === 'Home') {
      if (multi) { e.preventDefault(); e.stopPropagation(); goTo(0); }
    } else if (e.key === 'End') {
      if (multi) { e.preventDefault(); e.stopPropagation(); goTo(items.length - 1); }
    } else if (e.key === '+' || e.key === '=') {
      e.preventDefault(); e.stopPropagation(); setZoom(zoom * 1.25);
    } else if (e.key === '-') {
      e.preventDefault(); e.stopPropagation(); setZoom(zoom / 1.25);
    } else if (e.key === '0') {
      e.preventDefault(); e.stopPropagation(); resetZoom();
    }
  };

  let cleaned = false;
  const cleanup = () => {
    if (cleaned) return;
    cleaned = true;
    document.removeEventListener?.('keydown', onKeyDown, true);
  };

  document.addEventListener?.('keydown', onKeyDown, true);
  bus.emit('overlay', true);
  try {
    await modal({
      title: current().title,
      body: viewer,
      center: true,
      init: ({ box, close }) => {
        dialogBox = box;
        closeViewer = close;
        box.classList.add('image-dialog');
        heading = box.querySelector('header h2');
        syncNav(true);
        syncOpenFile();
      },
      onDispose: cleanup,
    });
  } finally {
    cleanup();
    bus.emit('overlay', false);
  }
}

export function messageImages(text, images, file) {
  ensureStylesheet('images', asset('/css/images.css'));
  file = onHost(file);
  const box = h('div.message-images');
  box.addEventListener('keydown', (e) => handleStripArrowNav(box, e));
  const gallery = [];
  const add = (f, src, alt) => {
    const idx = gallery.length;
    gallery.push(f);
    const img = h('img', { src: mediaURL(src), alt, loading: 'lazy' });
    const button = h('button.image-thumb', { type: 'button', title: '点击放大；拖动导出', onclick: () => viewImage(f, { images: gallery, index: idx }) }, img);
    const onFail = () => { button.classList.add('image-unavailable'); button.title = '图片无法读取或授权已过期'; };
    if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, src, onFail);
    else img.addEventListener('error', onFail);
    dragOut(img, f, src); box.append(button);
  };
  for (const path of referencedFiles(text, file.cwd, app.home).filter(isImage)) add({ ...file, path }, fileURL({ ...file, path }), basename(path));
  for (const image of images || []) { const src = inlineURL(image); if (src) add({ ...file, image, path: null }, src, 'Agent 截图'); }
  return box;
}

export async function previewArtifact(file) {
  ensureStylesheet('images', asset('/css/images.css'));
  const intent = navigationIntent();
  file = onHost({ ws: app.wsId, ctx: app.ui.ctx, ...file });
  file = { ...file, ctx: agentContext(app.ws, file.path, file.ctx) };
  if (file.path && !/\.(docx?|xlsx?|pptx?)$/i.test(file.path)) { (await import('./file-view.js')).openFileView(file, { intent }); return; }
  if (!file.path) throw new Error('缺少产物路径');
  const kind = previewKind(file.path);
  if (!kind) throw new Error('不支持这个产物类型');
  // A document opens in Argo's own preview tab (the same tab the file panel
  // and path links use); the editor is only an explicit choice in its menu.
  if (kind === 'markdown' || kind === 'notebook' || kind === 'mermaid') { (await import('./file-view.js')).openFileView(file, { intent }); return; }
  if (kind === 'data') { await openDataPreview(file); return; }
  if (kind === 'image' && (/\.svg$/i.test(file.path) || !inNativeShell())) {
    viewImage(file).catch((e) => toastError('', e)); return;
  }
  if (kind === 'office') {
    if (!inNativeShell()) throw new Error('Office Quick Look 需要 Mac 客户端');
    await nativeArtifact('quickLook', { hostID: file.hostID, url: fileURL(file, false, { leaf: true }), name: basename(file.path) });
  } else if (inNativeShell()) {
    await nativeArtifact('preview', { hostID: file.hostID, url: fileURL(file, kind === 'image', { leaf: true }), name: basename(file.path) });
  } else {
    if (typeof mediaKey === 'function' && typeof pageKey === 'function' && !mediaKey() && pageKey() && typeof ensureMediaKey === 'function') {
      await ensureMediaKey();
    }
    const frame = h('iframe.artifact-frame', { src: mediaURL(fileURL(file, false)), sandbox: '', title: basename(file.path) });
    bus.emit('overlay', true);
    modal({ title: basename(file.path), body: frame }).finally(() => bus.emit('overlay', false));
  }
}

for (const ev of ['workspace', 'host', 'hosts-removed', 'context', 'terminal-focus', 'settings-visibility', 'overview-visibility', 'floating-terminal', 'pane-zoom', 'overlay-open']) {
  bus.on(ev, leaveImage);
}
bus.on('overlay', (on) => { if (on) leaveImage(); });
window.addEventListener('blur', leaveImage);
document.addEventListener('scroll', leaveImage, true);
