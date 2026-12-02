// Mac clipboard rules for terminal panes (MAC-01, MAC-02). Pure, so node --test
// covers them without a DOM.
//
// MAC-01 OSC 52: a program on the dev machine (nvim, tmux, Claude Code /copy)
// prints `ESC ] 52 ; Pc ; Pd BEL` to put text on the user's clipboard. Argo
// only ever writes: a query (`Pd` = `?`) would let that program read the Mac
// clipboard, so it is ignored and never answered. An empty `Pd` (clear) is
// ignored too. One write carries at most OSC52_MAX decoded bytes.
export const OSC52_MAX = 1 << 20;
// Base64 of OSC52_MAX bytes, padding included: a longer payload is refused
// before it is decoded.
const OSC52_MAX_B64 = 4 * Math.ceil(OSC52_MAX / 3);

// `data` is xterm's OSC payload after `52;`. Returns
//   {kind: 'write', text} | {kind: 'tooLarge'} | {kind: 'ignore', why}
// where `why` is 'query', 'clear' or 'invalid'.
export function parseOsc52(data) {
  if (typeof data !== 'string') return { kind: 'ignore', why: 'invalid' };
  const semi = data.indexOf(';');
  if (semi < 0) return { kind: 'ignore', why: 'invalid' };
  // Pc: clipboard (c), primary (p), secondary (q), select (s), cut buffers
  // 0-7, or empty for the default. The Mac has one clipboard for all of them.
  if (!/^[cpqs0-7]*$/.test(data.slice(0, semi))) return { kind: 'ignore', why: 'invalid' };
  const payload = data.slice(semi + 1).replace(/\s+/g, '');
  if (payload === '?') return { kind: 'ignore', why: 'query' };
  if (!payload) return { kind: 'ignore', why: 'clear' };
  if (payload.length > OSC52_MAX_B64) return { kind: 'tooLarge' };
  if (!/^[A-Za-z0-9+/]+={0,2}$/.test(payload) || payload.length % 4 === 1) return { kind: 'ignore', why: 'invalid' };
  let bin;
  try { bin = atob(payload); } catch { return { kind: 'ignore', why: 'invalid' }; }
  if (bin.length > OSC52_MAX) return { kind: 'tooLarge' };
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return { kind: 'write', text: new TextDecoder().decode(bytes) };
}

// Only the terminal the user is looking at and working in may write: its
// stream is live (not a replay of old output), its tab is on screen in the
// current workspace, it is that tab's focused pane, and the window is the
// active one. A program in a background tab, another workspace or an
// unfocused window cannot change the clipboard behind the user's back.
export function osc52Accepted({ replaying, visible, focusedPane, windowActive }) {
  return !replaying && !!visible && !!focusedPane && !!windowActive;
}

// MAC-02: plain ⌃V, the key Claude Code (and Codex) use to paste an image.
// ⌘V is the browser paste and never reaches this rule.
export function isControlV(e) {
  return e?.type === 'keydown' && !!e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey
    && !e.isComposing && (e.key === 'v' || e.key === 'V');
}

// Keeps a pane's input in order while the shell answers whether the Mac
// clipboard holds an image. `push(item)` queues one item; `decide(promise)`
// queues a ⌃V whose answer arrives later. Items behind a pending ⌃V wait for
// it, so a key typed during the round trip cannot overtake the ⌃V byte.
// `run(item)` forwards a plain item, `settle(answer)` acts on a ⌃V answer.
export class InputHold {
  constructor({ run, settle, settleTimeoutMs = 0 }) {
    this.run = run;
    this.settle = settle;
    this.settleTimeoutMs = settleTimeoutMs;
    this.queue = null;
    this.cancelSettle = null;
  }
  get holding() { return !!this.queue; }
  decide(promise) {
    const first = !this.queue;
    (this.queue ||= []).push({ pending: Promise.resolve(promise).catch(() => null) });
    if (first) this.drain();
  }
  // True when the item was queued behind a pending decision; false means the
  // caller forwards it now.
  push(item) {
    if (!this.queue) return false;
    this.queue.push({ item });
    return true;
  }
  // The pane went away: nothing queued is sent any more.
  drop() {
    this.queue = null;
    this.cancelSettle?.();
    this.cancelSettle = null;
  }
  async drain() {
    const q = this.queue;
    while (q.length) {
      const next = q[0];
      if (next.pending) {
        const answer = await next.pending;
        if (this.queue !== q) return;
        const done = this.settle(answer);
        if (done && typeof done.then === 'function') {
          let timer = 0;
          let cancel;
          const settled = Promise.resolve(done).catch(() => {});
          const stop = new Promise((resolve) => {
            cancel = resolve;
            if (this.settleTimeoutMs > 0) timer = setTimeout(resolve, this.settleTimeoutMs);
          });
          this.cancelSettle = cancel;
          try { await Promise.race([settled, stop]); }
          finally {
            if (timer) clearTimeout(timer);
            if (this.cancelSettle === cancel) this.cancelSettle = null;
          }
          if (this.queue !== q) return;
        }
      } else this.run(next.item);
      q.shift();
    }
    if (this.queue === q) this.queue = null;
  }
}

// FT22-02: the image types loomd's upload takes (internal/server/upload.go
// imageTypes, checked by magic number there) and its per-request file limit
// (uploadMaxFiles). The terminal and the Agent composer paste with this one
// list; delivery-model.js pasteImageHint (AG-18) says so for any other image.
export const PASTE_IMAGE_TYPES = Object.freeze(['image/png', 'image/jpeg', 'image/gif', 'image/webp']);
export const PASTE_IMAGE_MAX = 20;
export const tooManyImagesText = (dropped) => `一次最多粘贴 ${PASTE_IMAGE_MAX} 张图片，其余 ${dropped} 张没有粘贴`;
export const unsupportedImagesText = (count) => count ? `有 ${count} 张图片格式不支持，未粘贴；请转换为 PNG、JPEG、GIF 或 WebP` : '';

// The pasted files of a type loomd takes, in paste order: `images` are at
// most PASTE_IMAGE_MAX of them, `dropped` how many were over that limit,
// `unsupported` how many actual image files had another format. Text/HTML
// representations are not image files and do not count as skipped images.
export function pastedImages(files) {
  const all = [...(files || [])], ok = all.filter((f) => PASTE_IMAGE_TYPES.includes(f?.type));
  const unsupported = all.filter((f) => f?.type?.startsWith('image/') && !PASTE_IMAGE_TYPES.includes(f.type)).length;
  return { images: ok.slice(0, PASTE_IMAGE_MAX), dropped: Math.max(0, ok.length - PASTE_IMAGE_MAX), unsupported };
}

// Base64 PNG from the shell (⌃V image, screenshot) → the File the ⌘V image
// paste already uploads.
export function clipboardImageFile(base64, name = 'clipboard.png') {
  if (typeof base64 !== 'string' || !base64) return null;
  let bytes;
  if (typeof Uint8Array.fromBase64 === 'function') {
    try { bytes = Uint8Array.fromBase64(base64); } catch { return null; }
  } else {
    let bin;
    try { bin = atob(base64); } catch { return null; }
    bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  }
  if (!bytes.length) return null;
  return new File([bytes], name, { type: 'image/png' });
}
