import { nativeArtifact } from './artifact-native.js';
import { h, bus, basename, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { modal, toastError } from './ui.js';
import { post, inNativeShell } from './bridge.js';
import { isImage, previewKind, fileURL, inlineURL, referencedFiles, zoomTo } from './images-model.js';
import { activeHostID, absoluteURL, clientFor } from './host-client.js';
import { navigationIntent } from './navigation.js';
import { agentContext } from './contexts.js';

// Image/artifact URLs are host resources. A link clicked in a terminal keeps
// its own host even if the page later moves.
const onHost = (file) => ({ ...file, hostID: file.hostID || activeHostID() });
import { openDataPreview } from './data-preview.js';

let hoverTimer, bubble;
export function leaveImage() {
  clearTimeout(hoverTimer);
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
  hoverTimer = setTimeout(() => {
    const img = h('img', { src: fileURL(file), alt: basename(file.path) });
    bubble = h('div.image-hover', { 'data-native-overlay': true, role: 'tooltip', style: { left: Math.max(4, Math.min(x, window.innerWidth - 250)) + 'px', top: Math.max(4, Math.min(y + 18, window.innerHeight - 210)) + 'px' } }, img);
    img.addEventListener('error', leaveImage, { once: true });
    document.body.append(bubble);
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
}

function dragOut(el, file, src) {
  el.draggable = true;
  el.addEventListener('dragstart', (e) => {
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
        const url = absoluteURL(direct);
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
    try { canvas.getContext('2d').drawImage(img, 0, 0); canvas.toBlob((b) => b ? resolve(b) : reject(new Error('无法复制图片')), 'image/png'); } catch (e) { reject(e); }
  });
  await navigator.clipboard.write([new ClipboardItem({ 'image/png': png })]);
}

export async function viewImage(file) {
  ensureStylesheet('images', asset('/css/images.css'));
  file = onHost(file);
  leaveImage();
  const src = imageSrc(file);
  if (!src) throw new Error('无效的图片');
  const title = file.name || (file.path ? basename(file.path) : 'Agent 截图');
  const img = h('img.image-full', { src, alt: title });
  dragOut(img, file, src);
  let zoom = 1;
  const label = h('output', '100%');
  const setZoom = (v) => { zoom = zoomTo(v); img.style.width = (Math.min(img.naturalWidth || 1, viewport.clientWidth || img.naturalWidth || 1) * zoom) + 'px'; img.style.maxWidth = 'none'; label.textContent = Math.round(zoom * 100) + '%'; };
  const act = (text, fn) => h('button.btn.sm', { type: 'button', onclick: fn }, text);
  const error = h('p.error-text', { role: 'status' });
  img.addEventListener('error', () => { error.textContent = '图片无法读取，临时路径可能已过期或文件已移走。'; });
  const tools = h('div.image-tools', act('−', () => setZoom(zoom / 1.25)), label, act('+', () => setZoom(zoom * 1.25)), act('适合窗口', () => { img.style.width = ''; img.style.maxWidth = '100%'; zoom = 1; label.textContent = '100%'; }),
    act('复制图片', async () => { try { await copyImage(file, src, img); } catch (e) { toastError('', e); } }),
    act('在 VS Code 打开', () => {
      if (file.path) bus.emit('open-path', { ctx: file.ctx, path: file.path, terminal: file.terminal });
      else {
        const image = src.startsWith('data:') ? src : imgDataURL(img);
        if (image) bus.emit('code-image', { ctx: file.ctx, image });
      }
    }), h('span.sub', inNativeShell() ? '拖动图片可导出到 Finder / 飞书' : '可拖动或下载图片'));
  const viewport = h('div.image-viewport', { onwheel: (e) => { if (e.ctrlKey || e.metaKey) { e.preventDefault(); setZoom(zoom * (e.deltaY < 0 ? 1.1 : 1 / 1.1)); } } }, img);
  bus.emit('overlay', true);
  try { await modal({ title, body: h('div.image-viewer', tools, error, viewport), init: ({ box }) => box.classList.add('image-dialog') }); }
  finally { bus.emit('overlay', false); }
}

export function messageImages(text, images, file) {
  ensureStylesheet('images', asset('/css/images.css'));
  file = onHost(file);
  const box = h('div.message-images');
  const add = (f, src, alt) => {
    const img = h('img', { src, alt, loading: 'lazy' });
    const button = h('button.image-thumb', { type: 'button', title: '点击放大；拖动导出', onclick: () => viewImage(f) }, img);
    img.addEventListener('error', () => { button.classList.add('image-unavailable'); button.title = '图片无法读取或授权已过期'; });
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
  if (kind === 'markdown') { (await import('./file-view.js')).openFileView(file, { intent }); return; }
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
    const frame = h('iframe.artifact-frame', { src: fileURL(file, false), sandbox: '', title: basename(file.path) });
    bus.emit('overlay', true);
    modal({ title: basename(file.path), body: frame }).finally(() => bus.emit('overlay', false));
  }
}

bus.on('workspace', leaveImage);
window.addEventListener('blur', leaveImage);
document.addEventListener('scroll', leaveImage, true);
