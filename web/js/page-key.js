import { clientFor, pageHostID } from './host-client.js';
// The page key of this browser session (BG10-01). The session cookie alone
// is replayable by any local service the browser sent it to, so loomd also
// wants the page key on changes (X-Loom-Session) and on WebSockets (pk).
// It arrives once, in the #loom-key= fragment of the ?t= redirect, which no
// server ever sees; it is kept in this origin's localStorage (other ports
// cannot read it) so a reload or a second tab still has it, and the
// fragment is removed from the address bar at once.
//
// No imports: api.js and the other request helpers import this first.
const STORE = 'loom.pageKey';
const HEADER = 'X-Loom-Session';
const QUERY = 'pk';
const FRAGMENT = /(?:^#|&)loom-key=([0-9a-f]{64})(?:&|$)/;
const EDITOR_STORE = 'loom.editorKey';
const EDITOR_FRAGMENT = /(?:^#|&)loom-editor=([0-9a-f]{64})(?:&|$)/;
const EDITOR_KEY_PATH = '/api/auth/editor-key';
const HEX64 = /^[0-9a-f]{64}$/;

// EDITOR_KEY_MISSING is what the editor panel shows when no editor key can
// be had: the session is gone, or the page never got a page key.
export const EDITOR_KEY_MISSING = '页面缺少编辑器密钥，请重新打开 Argo 的访问链接（argo token 取得口令后打开 /?t=<口令>）';

let key = '';
let editor = '';

export function takePageKey(loc = globalThis.location, storage = globalThis.localStorage, history = globalThis.history) {
  const m = FRAGMENT.exec(loc?.hash || '');
  if (m) {
    key = m[1];
    editor = EDITOR_FRAGMENT.exec(loc.hash)?.[1] || '';
    try { storage?.setItem(STORE, key); storage?.setItem(EDITOR_STORE, editor); } catch { /* storage off: the keys live in this page only */ }
    try { history?.replaceState(history.state, '', loc.pathname + loc.search); } catch { /* not a browser */ }
    return key;
  }
  try { key = storage?.getItem(STORE) || ''; editor = storage?.getItem(EDITOR_STORE) || ''; } catch { key = ''; editor = ''; }
  return key;
}

export const pageKey = () => key;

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

if (typeof location !== 'undefined') takePageKey();
