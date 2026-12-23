// Materialize passive HTML assets in the parent, never in the sandbox.
// Every read keeps the document's host/workspace/terminal authorization.
import { clientFor } from './host-client.js';
import { fileURL } from './images-model.js';
import { splitDest, resolveDocPath } from './file-markdown-model.js';

// Initial, local product limits approved for one preview; no cross-pane cache.
const MAX_RESOURCES = 32, MAX_ASSET_BYTES = 20 << 20;
const IMAGE_TYPES = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp', 'image/svg+xml']);
const CSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; base-uri 'none'; form-action 'none'";
const attributeText = value => String(value).replaceAll('&', '&amp;').replaceAll('"', '&quot;').replaceAll('<', '&lt;');

// Fragment parsing intentionally ignores <html>/<head>/<body> attributes.
// Retain their first explicit start tags (class/style/lang/dir, etc.) without
// parsing an active document. Only locate tags here; the native inert parser
// still parses their attributes, including entities and quoted '>' characters.
function documentAttributes(text, warnings) {
  const result = {};
  // Avoid lowercasing every byte of embedded data URLs. Only tag names
  // need a case-insensitive comparison.
  const rawEnd = /<\/([a-z]+)(?=[\t\n\r\f />]|$)/ig;
  let i = 0, depth = 0, raw = '';
  while (i < text.length) {
    if (raw) {
      rawEnd.lastIndex = i;
      let close;
      while ((close = rawEnd.exec(text)) && close[1].toLowerCase() !== raw) { /* skip other closing tags */ }
      if (!close) break;
      i = close.index; raw = '';
    }
    const start = text.indexOf('<', i);
    if (start < 0) break;
    if (text.startsWith('<!--', start)) { const end = text.indexOf('-->', start + 4); i = end < 0 ? text.length : end + 3; continue; }
    let end = start + 1, quote = '';
    for (; end < text.length; end++) {
      const c = text[end];
      if (quote) { if (c === quote) quote = ''; }
      else if (c === '"' || c === "'") quote = c;
      else if (c === '>') break;
    }
    if (end >= text.length) break;
    i = end + 1;
    const tag = /^<(\/)?([a-z][a-z0-9:-]*)(?=[\t\n\r\f />])/i.exec(text.slice(start, end + 1));
    if (!tag) continue;
    const closing = !!tag[1], name = tag[2].toLowerCase();
    if (name === 'template') { depth = Math.max(0, depth + (closing ? -1 : 1)); continue; }
    if (closing) continue;
    if (!depth && ['html', 'head', 'body'].includes(name) && !Object.hasOwn(result, name)) {
      const holder = document.createElement('template');
      holder.innerHTML = '<div' + text.slice(start + 1 + tag[2].length, end + 1) + '</div>';
      const div = holder.content.querySelector('div');
      if (!div) continue;
      result[name] = [...div.attributes].map(a => ` ${a.name}="${attributeText(a.value)}"`).join('');
      if (cssResources(div.getAttribute('style') || '')) warnings.add('CSS url/@import/字体资源未支持');
    }
    if (['script', 'style', 'title', 'textarea', 'xmp', 'iframe', 'noembed', 'noframes', 'noscript'].includes(name)) raw = name;
    if (name === 'plaintext') break;
  }
  return result;
}

function assetTarget(file, dest, roots) {
  const value = String(dest || '').trim(), split = splitDest(value);
  // Recheck after decoding: Markdown's root-relative convention is not an
  // HTML URL convention. The server still checks realpaths and symlinks.
  if (!split?.path || split.path !== split.path.trim() || /^[a-z][\w+.-]*:|^\//i.test(split.path) || /[\\\x00-\x1f\x7f]/.test(split.path)) return null;
  return resolveDocPath(file.path, value, roots);
}

// Dependency detection, not CSS rewriting: skip comments/strings and decode
// identifier escapes so u\72l() / @\69mport cannot evade the static subset.
function cssResources(text) {
  let i = 0;
  const name = () => {
    let value = '';
    while (i < text.length) {
      const c = text[i];
      if (/[-_a-z0-9\u0080-\uffff]/i.test(c)) { value += c; i++; }
      else if (c === '\\' && i + 1 < text.length && !/[\n\r\f]/.test(text[i + 1])) {
        i++;
        const hex = /^[0-9a-f]{1,6}/i.exec(text.slice(i));
        if (!hex) value += text[i++];
        else {
          const code = parseInt(hex[0], 16);
          value += String.fromCodePoint(code > 0 && code <= 0x10ffff ? code : 0xfffd);
          i += hex[0].length;
          if (/[\t\n\r\f ]/.test(text[i] || '')) { if (text[i] === '\r' && text[i + 1] === '\n') i++; i++; }
        }
      } else break;
    }
    return value.toLowerCase();
  };
  while (i < text.length) {
    const c = text[i];
    if (c === '/' && text[i + 1] === '*') { const end = text.indexOf('*/', i + 2); i = end < 0 ? text.length : end + 2; }
    else if (c === '"' || c === "'") {
      i++;
      while (i < text.length) { const next = text[i++]; if (next === '\\') i++; else if (next === c || /[\n\r\f]/.test(next)) break; }
    } else if (c === '@') { i++; if (['import', 'font-face'].includes(name())) return true; }
    else if (/[-_a-z\u0080-\uffff\\]/i.test(c)) {
      const start = i, value = name();
      if (i === start) { i++; continue; }
      if (text[i] === '(' && ['url', 'src', 'image', 'image-set', '-webkit-image-set'].includes(value)) return true;
    } else i++;
  }
  return false;
}

function imageData(bytes, type) {
  let binary = '';
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return `data:${type};base64,${btoa(binary)}`;
}

export async function prepareHTMLPreview(text, file, roots, { signal, current, textBytes }) {
  const check = () => { if (signal.aborted || !current()) throw new DOMException('预览已取消', 'AbortError'); };
  check();
  // Template contents stay inert, including images/iframes; DOMParser's
  // detached HTML documents may initiate resource loads in some engines.
  const template = document.createElement('template');
  template.innerHTML = text;
  const root = template.content, warnings = new Set(), cache = new Map();
  const attributes = documentAttributes(text, warnings), policies = [];
  let bytes = 0, stopped = false;
  const budget = () => { stopped = true; warnings.add('超出资源预算，已停止读取'); };
  async function body(response, limit) {
    const chunks = [];
    let size = 0;
    if (!response.body) return new Uint8Array();
    const reader = response.body.getReader();
    const cancel = () => { reader.cancel().catch(() => {}); };
    signal.addEventListener('abort', cancel, { once: true });
    try {
      while (true) {
        check();
        const part = await reader.read();
        check();
        if (part.done) break;
        size += part.value.byteLength; bytes += part.value.byteLength;
        if (size > limit || bytes > MAX_ASSET_BYTES) { budget(); throw new Error('超出资源预算'); }
        chunks.push(part.value);
      }
    } finally {
      signal.removeEventListener('abort', cancel);
      await reader.cancel().catch(() => {}); reader.releaseLock();
    }
    const result = new Uint8Array(size);
    let at = 0;
    for (const chunk of chunks) { result.set(chunk, at); at += chunk.length; }
    return result;
  }
  async function read(dest, kind) {
    check();
    const target = assetTarget(file, dest, roots);
    if (!target) { warnings.add('外部或越界资源未加载'); return null; }
    const key = JSON.stringify([file.hostID, file.ws, target.path]);
    if (cache.has(key)) {
      const hit = cache.get(key);
      if (hit.kind !== kind) warnings.add('同一路径的不同资源类型未加载');
      return hit.kind === kind ? hit.value : null;
    }
    if (stopped) return null;
    if (cache.size >= MAX_RESOURCES || bytes >= MAX_ASSET_BYTES) { budget(); return null; }
    const item = { kind, value: null }; cache.set(key, item);
    try {
      // Deliberately carry no session/skill URL override from a document.
      const ref = { hostID: file.hostID, ws: file.ws, terminal: file.terminal, path: target.path };
      const response = await clientFor(file.hostID).fetch(fileURL(ref, kind === 'image' ? true : 'download', { leaf: true }), {
        credentials: 'same-origin', signal,
        ...(kind === 'css' ? { headers: { Range: `bytes=0-${textBytes - 1}` } } : {}),
      });
      if (signal.aborted || !current()) await response.body?.cancel().catch(() => {});
      check();
      const data = await body(response, kind === 'css' ? textBytes : MAX_ASSET_BYTES);
      check();
      if (!response.ok) {
        // Same empty-file contract as readRange; an unsatisfiable head range
        // is a valid empty stylesheet only when the server reports size zero.
        if (kind === 'css' && response.status === 416 && response.headers.get('Content-Range') === 'bytes */0') { item.value = ''; return item.value; }
        throw new Error('资源读取失败');
      }
      if (kind === 'image') {
        const type = (response.headers.get('Content-Type') || '').split(';')[0].trim().toLowerCase();
        if (!IMAGE_TYPES.has(type)) throw new Error('图片类型不支持');
        item.value = imageData(data, type);
      } else {
        const range = /\/(\d+)$/.exec(response.headers.get('Content-Range') || '');
        if (range && +range[1] > data.length) { budget(); warnings.add('CSS 超过文本上限'); return null; }
        const css = new TextDecoder('utf-8', { fatal: true }).decode(data);
        if (css.includes('\0')) throw new Error('CSS 不是文本');
        if (cssResources(css)) { warnings.add('CSS url/@import/字体资源未支持'); return null; }
        // A literal </style> must never become markup when the template is
        // serialized. CSS escapes preserve it in strings/selectors.
        item.value = css.replaceAll('<', '\\3c ');
      }
    } catch (e) {
      check();
      if (e.name === 'AbortError') throw e;
      warnings.add('部分资源读取失败');
    }
    return item.value;
  }
  for (const base of root.querySelectorAll('base')) base.remove();
  for (const meta of root.querySelectorAll('meta[http-equiv]')) {
    const pragma = meta.getAttribute('http-equiv').trim().toLowerCase();
    if (pragma === 'content-security-policy') policies.push(`<meta http-equiv="Content-Security-Policy" content="${attributeText(meta.getAttribute('content') || '')}">`);
    if (pragma === 'refresh' || pragma === 'content-security-policy') meta.remove();
  }
  for (const script of root.querySelectorAll('script')) { script.remove(); warnings.add('脚本/模块不执行'); }
  for (const node of root.querySelectorAll('[srcset]')) { node.removeAttribute('srcset'); warnings.add('srcset 未支持'); }
  for (const node of root.querySelectorAll('style,[style]')) if (cssResources(node.tagName.toLowerCase() === 'style' ? node.textContent : node.getAttribute('style'))) warnings.add('CSS url/@import/字体资源未支持');
  // Process in document order, one request at a time. Failures are cached too:
  // repeated tags never cause unbounded retries within this preview.
  for (const node of root.querySelectorAll('img[src],link')) {
    check();
    if (node.tagName.toLowerCase() === 'img') {
      const src = node.getAttribute('src');
      if (/^data:/i.test(src)) continue; // existing inline images; bounded by the HTML text cap
      node.removeAttribute('src');
      const image = await read(src, 'image');
      if (image) node.setAttribute('src', image);
    } else {
      const rel = (node.getAttribute('rel') || '').toLowerCase().split(/\s+/);
      const href = node.getAttribute('href');
      node.removeAttribute('href');
      if (!rel.includes('stylesheet') || rel.includes('alternate') || node.hasAttribute('disabled')) { node.remove(); continue; }
      const css = await read(href, 'css');
      if (css === null) { node.remove(); continue; }
      const style = document.createElement('style');
      style.textContent = css;
      if (node.hasAttribute('media')) style.setAttribute('media', node.getAttribute('media'));
      node.replaceWith(style);
    }
  }
  check();
  return { html: `<!doctype html><html${attributes.html || ''}><head${attributes.head || ''}><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="${CSP}">${policies.join('')}</head><body${attributes.body || ''}>${template.innerHTML}</body></html>`, warnings: [...warnings] };
}
