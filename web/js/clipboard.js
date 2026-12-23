// Clipboard writes for read-only views. copyText writes text already at
// hand; copyLater takes text still being fetched and hands the clipboard a
// ClipboardItem promise inside the click: real WebKit refuses writeText
// after an await (NotAllowedError, measured for FT2-02).
import { toast } from './ui.js';

export async function copyText(text, done = '已复制') {
  try {
    await navigator.clipboard.writeText(text);
    toast(done);
    return true;
  } catch { toast('复制失败：浏览器不允许访问剪贴板', 'err'); return false; }
}

// copyLater resolves with the fetched value (text: its string) or rejects
// with the fetch's own error, so the caller can word the result.
export async function copyLater(pending, text = (v) => v) {
  const value = pending.then((v) => { const t = text(v); if (!t) throw new Error('没有可复制的内容'); return v; });
  try {
    if (window.ClipboardItem && navigator.clipboard?.write) {
      await navigator.clipboard.write([new ClipboardItem({ 'text/plain': value.then((v) => new Blob([text(v)], { type: 'text/plain' })) })]);
    } else await navigator.clipboard.writeText(text(await value));
    return await value;
  } catch (e) {
    const why = await value.then(() => null, (err) => err);
    throw why || new Error('浏览器不允许访问剪贴板');
  }
}
