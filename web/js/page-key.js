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
const MEDIA_STORE = 'loom.mediaKey';
const MEDIA_OWNER_STORE = 'loom.mediaKeyOwner';
const MEDIA_KEY_PATH = '/api/auth/media-key';
const MEDIA_QUERY = 'mk';
const HEX64 = /^[0-9a-f]{64}$/;

let key = '';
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
    } catch { /* storage off: the keys live in this page only */ }
    try { history?.replaceState(history.state, '', loc.pathname + loc.search); } catch { /* not a browser */ }
    return key;
  }
  try {
    key = storage?.getItem(STORE) || '';
    const storedMedia = storage?.getItem(MEDIA_STORE) || '';
    const storedOwner = storage?.getItem(MEDIA_OWNER_STORE) || '';
    media = key && HEX64.test(storedMedia) && storedOwner === key ? storedMedia : '';
  } catch {
    key = '';
    media = '';
  }
  return key;
}

export const pageKey = () => key;
export const mediaKey = () => media;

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
