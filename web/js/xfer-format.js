// Cross-host drags carry a native offer nonce, never credentials or URLs.
import { safeForTerminal } from './drop-format.js';

export const FILE_TRANSFER_MIME = 'application/x-loom-files+json';
export const MAX_TRANSFER_BYTES = 200 * 1024 * 1024;
const uuid = (s) => typeof s === 'string' && /^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i.test(s);
const pathOK = (s) => safeForTerminal(s) && s.startsWith('/') && new TextEncoder().encode(s).length <= 4096;
export const isRemoteDrag = (types) => [...(types || [])].some((t) => t.toLowerCase() === FILE_TRANSFER_MIME);

export function dragReference(host, drag) {
  return uuid(host) && uuid(drag) ? { v: 1, host, drag } : null;
}
export function readRemoteDrag(get) {
  try {
    const custom = get(FILE_TRANSFER_MIME);
    if (custom) {
      const value = JSON.parse(custom);
      return value?.v === 1 ? dragReference(value.host, value.drag) : null;
    }
    // WebKit can hide custom MIME types between different page origins.
    // Its standard URI carrier still transports the opaque native offer.
    const uri = (get('text/uri-list') || '').trim();
    const match = uri.match(/^loom-file:\/\/([^/]+)\/([^/]+)$/);
    return match ? dragReference(match[1], match[2]) : null;
  } catch { return null; }
}
export function sourceFiles(paths, ws, terminal) {
  if (typeof ws !== 'string' || !ws || !Array.isArray(paths) || !paths.length || paths.length > 20 || !paths.every(pathOK)) return null;
  return [...new Set(paths)].map((path) => ({ ws, path, ...(terminal ? { terminal } : {}) }));
}
export function resultFiles(files) {
  return Array.isArray(files) && files.length > 0 && files.length <= 20 && files.every((f) => pathOK(f?.path)
    && Number.isSafeInteger(f.size) && f.size >= 0 && f.size <= MAX_TRANSFER_BYTES) ? files : null;
}
export function transferPercent(m) {
  if (!(m.count > 0 && m.file > 0 && m.file <= m.count && m.total > 0)) return null;
  const phase = m.phase === 'upload' ? 1 : 0;
  return Math.max(0, Math.min(100, ((m.file - 1) * 2 + phase + Math.min(1, m.bytes / m.total)) / (m.count * 2) * 100));
}

// FT59-07: a Mac path pasted as one line of text (Finder's 拷贝为路径名,
// a Mac terminal) into a remote host's terminal. Only the shape is checked
// here; the Mac shell decides whether the file exists. → the path or null.
const MAC_PATH = /^(?:\/Users\/|\/Volumes\/|~\/)[^\r\n]+$/;
export function macLocalPath(text) {
  if (typeof text !== 'string') return null;
  const s = text.replace(/\r?\n$/, '');
  if (!MAC_PATH.test(s) || !safeForTerminal(s) || new TextEncoder().encode(s).length > 4096) return null;
  if (s.split('/').some((seg) => seg === '..' || seg === '.')) return null;
  return s;
}
