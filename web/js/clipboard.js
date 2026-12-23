// Clipboard writes for read-only views. copyText writes text already at
// hand; copyLater takes text still being fetched and hands the clipboard a
// ClipboardItem promise inside the click: real WebKit refuses writeText
// after an await (NotAllowedError, measured for FT2-02). Inside the Mac
// shell, a refused WebKit write recovers through the native clipboardWrite
// bridge (NSPasteboard.general, <= 1 MiB UTF-8 while key).
import { toast } from './ui.js';
import { inNativeShell, shellHas, post, SHELL_CAP } from './bridge.js';

const NATIVE_CLIPBOARD_MAX = 1 << 20;

let nativeWindowKey = null;
if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('loom:native', (e) => {
    if (e?.detail?.type === 'windowFocus') {
      const k = typeof e.detail.key === 'boolean' ? e.detail.key : e.detail.focused;
      if (typeof k === 'boolean') nativeWindowKey = k;
    }
  });
}

function utf8ByteLength(str) {
  if (typeof TextEncoder === 'function') return new TextEncoder().encode(str).length;
  return unescape(encodeURIComponent(str)).length;
}

export function tryNativeClipboardWrite(text) {
  if (typeof text !== 'string' || text.length === 0) return false;
  if (typeof inNativeShell !== 'function' || inNativeShell() !== true) return false;
  if (typeof shellHas !== 'function' || typeof SHELL_CAP !== 'object' || !SHELL_CAP?.clipboardWrite) return false;
  if (shellHas(SHELL_CAP.clipboardWrite) !== true) return false;
  if (nativeWindowKey === false) return false;
  if (nativeWindowKey !== true && !(typeof document !== 'undefined' && typeof document.hasFocus === 'function' && document.hasFocus())) {
    return false;
  }
  if (utf8ByteLength(text) > NATIVE_CLIPBOARD_MAX) return false;
  return typeof post === 'function' && post({ type: 'clipboardWrite', text }) === true;
}

function tryExecCommandCopy(text) {
  if (typeof text !== 'string' || typeof document === 'undefined' || typeof document.execCommand !== 'function' || !document.body) {
    return false;
  }
  const prevActive = document.activeElement;
  const sel = typeof document.getSelection === 'function' ? document.getSelection() : null;
  const savedRanges = [];
  if (sel && sel.rangeCount > 0) {
    for (let i = 0; i < sel.rangeCount; i++) savedRanges.push(sel.getRangeAt(i).cloneRange());
  }
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.setAttribute('aria-hidden', 'true');
  ta.tabIndex = -1;
  Object.assign(ta.style, { position: 'fixed', top: '-9999px', left: '-9999px', opacity: '0', pointerEvents: 'none' });
  let ok = false;
  try {
    // native-overlay-exempt: invisible temporary textarea for synchronous execCommand copy fallback, removed immediately.
    document.body.append(ta);
    ta.focus?.({ preventScroll: true });
    ta.select?.();
    ta.setSelectionRange?.(0, text.length);
    ok = document.execCommand('copy') === true;
  } catch {
    ok = false;
  } finally {
    ta.remove?.();
    if (sel) {
      try {
        sel.removeAllRanges();
        for (const r of savedRanges) sel.addRange(r);
      } catch { /* ignore selection restore errors */ }
    }
    if (prevActive && prevActive !== ta && typeof prevActive.focus === 'function') {
      try { prevActive.focus({ preventScroll: true }); } catch { /* ignore */ }
    }
  }
  return ok;
}

export async function writeClipboard(text) {
  const str = String(text ?? '');
  if (typeof navigator !== 'undefined' && typeof navigator.clipboard?.writeText === 'function') {
    try {
      await navigator.clipboard.writeText(str);
      return;
    } catch (err) {
      if (tryNativeClipboardWrite(str)) return;
      throw err;
    }
  }
  if (tryNativeClipboardWrite(str)) return;
  if (tryExecCommandCopy(str)) return;
  throw new Error('浏览器不允许访问剪贴板');
}

export async function copyText(text, done = '已复制', { silentFail = false } = {}) {
  try {
    await writeClipboard(text);
    toast(done);
    return true;
  } catch {
    if (!silentFail) toast('复制失败：浏览器不允许访问剪贴板', 'err');
    return false;
  }
}

// copyLater resolves with the fetched value (text: its string) or rejects
// with the fetch's own error, so the caller can word the result.
export async function copyLater(pending, text = (v) => v) {
  const value = pending.then((v) => { const t = text(v); if (!t) throw new Error('没有可复制的内容'); return v; });
  try {
    if (typeof window !== 'undefined' && window.ClipboardItem && navigator.clipboard?.write) {
      await navigator.clipboard.write([new ClipboardItem({ 'text/plain': value.then((v) => new Blob([text(v)], { type: 'text/plain' })) })]);
    } else await writeClipboard(text(await value));
    return await value;
  } catch {
    const why = await value.then(() => null, (err) => err);
    if (!why) {
      const resolved = await value;
      if (tryNativeClipboardWrite(text(resolved))) return resolved;
    }
    throw why || new Error('浏览器不允许访问剪贴板');
  }
}
