// Loom (api.md v1.24): counts the page's unfinished fetch/XHR requests for
// `loomd browser screenshot --wait-idle`. Injected at document start into the
// main frame, page world (the Agent's content world cannot see the page's
// fetch). The shell reads the count through globalThis[Symbol.for('loom.netPending')]().
// A fetch counts until its response headers arrive (or it fails); an XHR until
// loadend. Images, scripts and styles are tracked from the Agent's world
// (img.complete, resource timing), not here.
(() => {
  const key = Symbol.for('loom.netPending');
  if (globalThis[key]) return;
  let pending = 0;
  const done = () => { pending = Math.max(0, pending - 1); };
  const lookNative = (fn, original) => {
    const text = Function.prototype.toString.call(original);
    Object.defineProperty(fn, 'toString', { value: () => text });
    return fn;
  };

  const originalFetch = globalThis.fetch;
  if (typeof originalFetch === 'function') {
    const fetch = {
      fetch(...args) {
        pending++;
        let promise;
        try { promise = originalFetch.apply(this, args); } catch (e) { done(); throw e; }
        Promise.resolve(promise).then(done, done);
        return promise;
      },
    }.fetch;
    globalThis.fetch = lookNative(fetch, originalFetch);
  }

  const XHR = globalThis.XMLHttpRequest;
  if (XHR && XHR.prototype && typeof XHR.prototype.send === 'function') {
    const originalSend = XHR.prototype.send;
    const send = {
      send(...args) {
        pending++;
        let open = true;
        const end = () => { if (open) { open = false; done(); } };
        this.addEventListener('loadend', end, { once: true });
        try { return originalSend.apply(this, args); } catch (e) { end(); throw e; }
      },
    }.send;
    Object.defineProperty(XHR.prototype, 'send', { value: lookNative(send, originalSend), writable: true, configurable: true, enumerable: true });
  }

  Object.defineProperty(globalThis, key, { value: () => pending, enumerable: false });
})();
