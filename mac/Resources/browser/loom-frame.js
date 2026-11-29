// Loom frame beacon (api.md v1.42). A WKUserScript in the loom-agent content
// world of every frame (forMainFrameOnly: false), at document start. It
// gives the document a random token and reports itself to the native
// "loomFrame" handler, whose WKScriptMessage carries the WKFrameInfo the Mac
// later passes to callAsyncJavaScript(in: frame). The page cannot see this
// world. The frame's place in the tree is its index path from the top window
// (window.parent[i] === window works across origins), read again whenever
// the Mac composes frames, because inserting an iframe shifts the indexes.
(() => {
  if (globalThis.__loomFrame) return;
  const bytes = new Uint8Array(12);
  crypto.getRandomValues(bytes);
  const token = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  const path = () => {
    const out = [];
    let w = window;
    for (let depth = 0; w !== w.parent && depth < 64; depth++) {
      const p = w.parent;
      let index = -1;
      for (let i = 0; i < p.length; i++) {
        if (p[i] === w) { index = i; break; }
      }
      if (index < 0) return null; // detached while walking
      out.unshift(index);
      w = p;
    }
    return out;
  };
  // Viewport size in this document's CSS pixels: the Mac divides the
  // iframe's content box (parent pixels) by it to get the frame's scale.
  const info = () => ({ token, path: path(), url: location.href, width: innerWidth, height: innerHeight });
  const post = (message) => {
    try { globalThis.webkit.messageHandlers.loomFrame.postMessage(message); } catch { /* not in the Argo shell */ }
  };
  Object.defineProperty(globalThis, '__loomFrame', { value: Object.freeze({ token, path, info }), configurable: false, writable: false });
  post({ type: 'frame', ...info() });
  addEventListener('pagehide', () => post({ type: 'gone', token }), { capture: true });
  // Back from the back/forward cache: the same document (and token) again.
  addEventListener('pageshow', (e) => { if (e.persisted) post({ type: 'frame', ...info() }); }, { capture: true });
})();
