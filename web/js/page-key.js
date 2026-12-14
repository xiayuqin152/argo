import { clientFor, pageHostID, setPageKeyHeaders, setMediaURL } from './host-client.js';
// The page key of this browser session (BG10-01). The session cookie alone
// is replayable by any local service the browser sent it to, so loomd also
// wants the page key on /api/ requests (X-Loom-Session) and on WebSockets
// (pk), plus a narrower media key (mk) on browser subresources & EventSource
// that cannot send custom headers.
// It arrives once, in the #loom-key= fragment of the ?t= redirect, which no
// server ever sees; it is kept in this origin's localStorage (other ports
// cannot read it) so a reload or a second tab still has it, and the
// fragment is removed from the address bar at once.
//
// Only imports host-client.js: api.js and the other request helpers import this first.
const STORE = 'loom.pageKey';
const HEADER = 'X-Loom-Session';
const QUERY = 'pk';
const FRAGMENT = /(?:^#|&)loom-key=([0-9a-f]{64})(?:&|$)/;
const EDITOR_STORE = 'loom.editorKey';
const EDITOR_FRAGMENT = /(?:^#|&)loom-editor=([0-9a-f]{64})(?:&|$)/;
const EDITOR_KEY_PATH = '/api/auth/editor-key';
const MEDIA_STORE = 'loom.mediaKey';
const MEDIA_OWNER_STORE = 'loom.mediaKeyOwner';
const MEDIA_KEY_PATH = '/api/auth/media-key';
const MEDIA_QUERY = 'mk';
const HEX64 = /^[0-9a-f]{64}$/;

// EDITOR_KEY_MISSING is what the editor panel shows when no editor key can
// be had: the session is gone, or the page never got a page key.
export const EDITOR_KEY_MISSING = '页面缺少编辑器密钥，请重新打开 Argo 的访问链接（argo token 取得口令后打开 /?t=<口令>）';

let key = '';
let editor = '';
let media = '';

function clearStoredKey(storage, name) {
  if (typeof storage?.removeItem === 'function') storage.removeItem(name);
  else storage?.setItem?.(name, '');
}

export function takePageKey(loc = globalThis.location, storage = globalThis.localStorage, history = globalThis.history) {
  askingMedia = null;
  const m = FRAGMENT.exec(loc?.hash || '');
  if (m) {
    key = m[1];
    editor = EDITOR_FRAGMENT.exec(loc.hash)?.[1] || '';
    media = '';
    try {
      const storedMedia = storage?.getItem?.(MEDIA_STORE) || '';
      const prevOwner = storage?.getItem?.(MEDIA_OWNER_STORE) || '';
      if (prevOwner === key && HEX64.test(storedMedia)) {
        media = storedMedia;
      } else {
        clearStoredKey(storage, MEDIA_STORE);
        clearStoredKey(storage, MEDIA_OWNER_STORE);
      }
      storage?.setItem(STORE, key);
      storage?.setItem(EDITOR_STORE, editor);
    } catch { /* storage off: the keys live in this page only */ }
    try { history?.replaceState(history.state, '', loc.pathname + loc.search); } catch { /* not a browser */ }
    return key;
  }
  try {
    key = storage?.getItem(STORE) || '';
    editor = storage?.getItem(EDITOR_STORE) || '';
    const storedMedia = storage?.getItem(MEDIA_STORE) || '';
    const storedOwner = storage?.getItem(MEDIA_OWNER_STORE) || '';
    media = key && HEX64.test(storedMedia) && storedOwner === key ? storedMedia : '';
  } catch {
    key = '';
    editor = '';
    media = '';
  }
  return key;
}

export const pageKey = () => key;
export const mediaKey = () => media;

// ensureEditorKey makes sure the editor key is there before an editor opens
// (BG69-02). A page restored from storage may hold only its page key (saved
// before editor keys); it asks loomd for its session's editor key with the
// page key, like any change. It resolves false when there is none to have.
let asking = null;
export function ensureEditorKey(fetchImpl = (path, init) => clientFor(pageHostID()).fetch(path, init), storage = globalThis.localStorage) {
  if (editor) return Promise.resolve(true);
  if (!key) return Promise.resolve(false);
  if (!asking) {
    // One request at a time; a failure is not remembered, so the next editor
    // asks again.
    asking = askEditorKey(fetchImpl, storage);
    asking.finally(() => { asking = null; });
  }
  return asking;
}

async function askEditorKey(fetchImpl, storage) {
  try {
    const res = await fetchImpl(EDITOR_KEY_PATH, { method: 'POST', credentials: 'same-origin', headers: { [HEADER]: key } });
    const got = res.ok ? (await res.json())?.key : '';
    if (typeof got !== 'string' || !HEX64.test(got)) return false;
    editor = got;
    try { storage?.setItem(EDITOR_STORE, editor); } catch { /* storage off: this page keeps it */ }
    return true;
  } catch {
    return false;
  }
}

// ensureMediaKey obtains the session's narrow media key (used only as ?mk= on
// browser subresources and EventSource streams that cannot attach X-Loom-Session).
let askingMedia = null;
export function ensureMediaKey(fetchImpl = (path, init) => clientFor(pageHostID()).fetch(path, init), storage = globalThis.localStorage) {
  if (media) return Promise.resolve(true);
  if (!key) return Promise.resolve(false);
  if (!askingMedia) {
    const targetKey = key;
    const p = askMediaKey(fetchImpl, storage, targetKey);
    askingMedia = p;
    p.finally(() => { if (askingMedia === p) askingMedia = null; });
  }
  return askingMedia;
}

async function askMediaKey(fetchImpl, storage, targetKey) {
  try {
    const res = await fetchImpl(MEDIA_KEY_PATH, { method: 'POST', credentials: 'same-origin', headers: { [HEADER]: targetKey } });
    const got = res.ok ? (await res.json())?.key : '';
    if (typeof got !== 'string' || !HEX64.test(got)) return false;
    if (key !== targetKey) return false;
    media = got;
    try {
      clearStoredKey(storage, MEDIA_OWNER_STORE);
      storage?.setItem(MEDIA_STORE, media);
      storage?.setItem(MEDIA_OWNER_STORE, targetKey);
    } catch { /* storage off: this page keeps it */ }
    return true;
  } catch {
    return false;
  }
}

// keyHeaders adds the page key to a fetch headers object (or undefined).
export function keyHeaders(headers) {
  return key ? { ...(headers || {}), [HEADER]: key } : headers;
}

// keyPath puts the editor key into an editor URL (BG27-01): the workbench
// sends no header Loom chooses, so every request under /vscode/ carries a
// key as its first path segment, /vscode/~<editor key>/…, and the workbench
// builds all its URLs under that prefix. It is the editor key, not the page
// key: code in the workbench can read that URL (SEC-L5).
export function keyPath(url) {
  if (!editor || !url.startsWith('/vscode/')) return url;
  return '/vscode/~' + editor + url.slice('/vscode'.length);
}

// keyURL adds the page key to a WebSocket URL.
export function keyURL(url) {
  if (!key) return url;
  return url + (url.includes('?') ? '&' : '?') + QUERY + '=' + key;
}

// mediaURL adds the narrow media key (?mk=) to an /api/ subresource or
// EventSource URL. Non-/api/ URLs (blob:, data:, http:, https:, static assets)
// pass through untouched, and existing mk= parameters are preserved idempotently.
export function mediaURL(url) {
  if (!media || typeof url !== 'string' || !url.startsWith('/api/')) return url;
  const hashAt = url.indexOf('#');
  const base = hashAt >= 0 ? url.slice(0, hashAt) : url;
  const hash = hashAt >= 0 ? url.slice(hashAt) : '';
  const qAt = base.indexOf('?');
  if (qAt >= 0 && /(?:^|&)mk=/.test(base.slice(qAt + 1))) return url;
  return base + (qAt >= 0 ? '&' : '?') + MEDIA_QUERY + '=' + media + hash;
}

// retryImageWithMediaKey attaches an error handler to an <img> loaded from an
// /api/ URL. If the image failed before the session's media key was ready, it
// fetches the media key once and retries with ?mk= before invoking onFail().
export function retryImageWithMediaKey(img, rawUrl, onFail, onSettle = null) {
  if (!img || typeof img.addEventListener !== 'function') return;
  let retried = false;
  let failed = false;
  const fail = (asyncFailure = false) => {
    if (failed) return;
    failed = true;
    img.removeEventListener?.('error', onError);
    const parent = img.parentNode;
    onFail?.();
    if (typeof onSettle === 'function') {
      onSettle(img);
    } else if (asyncFailure && typeof Event === 'function') {
      const target = img.isConnected ? img : (parent?.isConnected ? parent : null);
      target?.dispatchEvent?.(new Event('chat-image-settle', { bubbles: true }));
    }
  };
  const onError = () => {
    const cur = String(img.getAttribute?.('src') || img.src || '');
    const hasMK = /(?:[?&])mk=/.test(cur);
    if (retried || hasMK || !key || typeof rawUrl !== 'string' || !rawUrl.startsWith('/api/')) {
      fail(false);
      return;
    }
    retried = true;
    Promise.resolve(ensureMediaKey()).then((ok) => {
      if (failed) return;
      if (!ok || !media) { fail(true); return; }
      const next = mediaURL(rawUrl);
      if (!next || next === cur) { fail(true); return; }
      img.src = next;
    }, () => fail(true));
  };
  img.addEventListener('error', onError);
}

setPageKeyHeaders(() => keyHeaders());
setMediaURL((url) => {
  if (!media && key && typeof url === 'string' && url.startsWith('/api/')) void ensureMediaKey();
  return mediaURL(url);
});

if (typeof location !== 'undefined') takePageKey();
