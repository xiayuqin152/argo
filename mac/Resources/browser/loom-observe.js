// Loom (api.md 2026-11-02): console and fetch/XHR records for
// `loomd browser console|network`. Installed in the page world of the main
// frame only while the tab's workspace has an Agent grant (at document start
// for new documents, evaluated once into the current one), and stopped when
// the grant ends. It posts small batches to the native "loomObserve" handler;
// the Mac keeps bounded per-tab buffers and redacts again before an Agent
// sees anything. Never records request bodies or headers other than the
// response content type and length, and of response bodies only the head of
// a failed text one (FT119-02); credential-like URL parameters are redacted
// here already.
(() => {
  const key = Symbol.for('loom.observe');
  if (globalThis[key]) { globalThis[key].start(); return; }
  let active = true;
  let queue = [];
  let timer = 0;
  let dropped = 0;
  // Records waiting for the head of their body (BG240-01): a batch holding
  // one waits for it, at most BODY_WAIT, so the order stays as recorded.
  const held = new Set();
  const handler = () => { try { return globalThis.webkit.messageHandlers.loomObserve; } catch { return null; } };
  // Mirror what the replaced function prints (netidle.js already wrapped
  // fetch and XHR send and made them print as native).
  const lookNative = (fn, original) => {
    let text;
    try { text = String(original.toString()); } catch { text = Function.prototype.toString.call(original); }
    Object.defineProperty(fn, 'toString', { value: () => text });
    return fn;
  };
  const now = () => Date.now();
  const flush = () => {
    timer = 0;
    if (queue.some((e) => held.has(e))) return; // its body read schedules the flush
    const batch = queue;
    queue = [];
    if (!batch.length || !active) return;
    if (dropped) { batch.push({ kind: 'dropped', count: dropped }); dropped = 0; }
    try { handler().postMessage(batch); } catch { /* handler removed: grant ended */ }
  };
  const record = (entry) => {
    if (!active) return;
    if (queue.length >= 200) { dropped++; return; }
    queue.push(entry);
    if (!timer) timer = setTimeout(flush, 30);
  };

  // Credential-like query/fragment parameters and token-looking values.
  const SECRET = /^(?:access_?token|id_?token|refresh_?token|token|auth|authorization|code|password|passwd|pwd|secret|client_?secret|session|session_?id|sid|key|api_?key|apikey|signature|sig|x-amz-signature|x-amz-credential|x-amz-security-token|ticket|credential|jwt|assertion|otp)$/i;
  const TOKENISH = /^(?:eyJ[\w-]+\.[\w-]+\.[\w-]*|(?=[\w\-+/=.]*[A-Z])(?=[\w\-+/=.]*[a-z])(?=[\w\-+/=.]*\d)[\w\-+/=.]{32,})$/;
  const redactParams = (text) => text.split('&').map((pair) => {
    const i = pair.indexOf('=');
    if (i < 0) return pair;
    const name = pair.slice(0, i);
    let value = pair.slice(i + 1);
    let decoded = value;
    try { decoded = decodeURIComponent(value.replace(/\+/g, ' ')); } catch { /* keep raw */ }
    if (SECRET.test(name) || TOKENISH.test(decoded)) value = '***';
    return name + '=' + value;
  }).join('&');
  const redactURL = (raw) => {
    let s = String(raw || '').slice(0, 4000);
    // userinfo
    s = s.replace(/^([a-z][a-z0-9+.-]*:\/\/)[^/?#@]*@/i, '$1');
    const hash = s.indexOf('#');
    let frag = '';
    if (hash >= 0) { frag = s.slice(hash + 1); s = s.slice(0, hash); }
    const q = s.indexOf('?');
    if (q >= 0) s = s.slice(0, q + 1) + redactParams(s.slice(q + 1));
    if (hash >= 0) s += '#' + (frag.includes('=') ? redactParams(frag) : frag);
    return s.slice(0, 2000);
  };
  const absolute = (u) => { try { return new URL(String(u), location.href).href; } catch { return String(u); } };

  const show = (v) => {
    if (typeof v === 'string') return v;
    if (v instanceof Error) return `${v.name}: ${v.message}`;
    if (v === undefined) return 'undefined';
    if (typeof v === 'function') return `[function ${v.name || 'anonymous'}]`;
    if (typeof v === 'symbol' || typeof v === 'bigint') return String(v);
    if (v && typeof v === 'object' && v.nodeType === 1) return `<${String(v.localName)}>`;
    try { const j = JSON.stringify(v); return j === undefined ? String(v) : j.slice(0, 500); } catch { return String(v); }
  };
  const consoleText = (args) => args.map(show).join(' ').slice(0, 2000);
  // FT119-01: where an error came from, for the user to hand to an Agent.
  const stackOf = (v) => {
    let s;
    try { s = v && typeof v === 'object' ? v.stack : undefined; } catch { return undefined; }
    return typeof s === 'string' && s ? s.split('\n').slice(0, 20).join('\n').slice(0, 2000) : undefined;
  };

  for (const level of ['log', 'info', 'warn', 'error', 'debug']) {
    const original = console[level];
    if (typeof original !== 'function') continue;
    const wrapped = {
      [level](...args) {
        try {
          const entry = { kind: 'console', level, text: consoleText(args), at: now() };
          if (level === 'error') { const stack = args.map(stackOf).find(Boolean); if (stack) entry.stack = stack; }
          record(entry);
        } catch { /* never break the page */ }
        return original.apply(this, args);
      },
    }[level];
    console[level] = lookNative(wrapped, original);
  }
  addEventListener('error', (e) => {
    if (!(e instanceof ErrorEvent)) return; // resource load errors are not script errors
    const where = e.filename ? ` (${e.filename}:${e.lineno}:${e.colno})` : '';
    // Chromium's message already starts with "Uncaught", WebKit's does not.
    const message = String(e.message || show(e.error)).replace(/^Uncaught /, '');
    record({ kind: 'console', level: 'error', uncaught: true, text: `Uncaught ${message}${where}`.slice(0, 2000), stack: stackOf(e.error), at: now() });
  }, true);
  addEventListener('unhandledrejection', (e) => {
    record({ kind: 'console', level: 'error', uncaught: true, text: `Unhandled rejection: ${show(e.reason)}`.slice(0, 2000), stack: stackOf(e.reason), at: now() });
  });

  const lengthOf = (headerValue) => {
    const n = Number(headerValue);
    return Number.isFinite(n) && n >= 0 ? n : undefined;
  };
  const typeOf = (contentType) => (contentType ? String(contentType).split(';')[0].trim().slice(0, 100) : undefined);
  // FT119-02: a failed (>=400) text response brings the head of its body so
  // the Agent sees why; the Mac keeps it only for local and project hosts
  // and redacts it. Never request bodies, never binary types.
  const BODY_CHARS = 4096, BODY_WAIT = 500;
  const textual = (type) => !!type && (/^text\//.test(type) || /(^|[+/])(json|xml|javascript|x-www-form-urlencoded)$/.test(type));
  const wantsBody = (res, type) => res.status >= 400 && textual(type) && !!res.body;
  // A body that stalls (a slow chunked 4xx) brings what came within
  // BODY_WAIT; one that breaks brings nothing.
  const bodyOf = async (res) => {
    let reader, wait;
    const late = new Promise((resolve) => { wait = setTimeout(() => resolve(null), BODY_WAIT); });
    try {
      reader = res.clone().body.getReader();
      const dec = new TextDecoder();
      let text = '';
      while (text.length < BODY_CHARS) {
        const step = await Promise.race([reader.read(), late]);
        if (!step || step.done) break;
        text += dec.decode(step.value, { stream: true });
      }
      return text.slice(0, BODY_CHARS);
    } catch { return undefined; } finally {
      clearTimeout(wait);
      reader?.cancel().catch(() => {});
    }
  };

  const originalFetch = globalThis.fetch;
  if (typeof originalFetch === 'function') {
    const fetch = {
      fetch(input, init) {
        const start = performance.now();
        let method = 'GET', url = '';
        try {
          method = String((init && init.method) || (input && typeof input === 'object' && input.method) || 'GET').toUpperCase().slice(0, 20);
          url = absolute(input && typeof input === 'object' && 'url' in input ? input.url : input);
        } catch { /* keep defaults */ }
        const promise = originalFetch.apply(this, arguments);
        Promise.resolve(promise).then((res) => {
          const duration = Math.round(performance.now() - start), at = now();
          const contentType = typeOf(res.headers.get('content-type'));
          const entry = { kind: 'network', type: 'fetch', method, url: redactURL(url), status: res.status, ok: res.ok,
            duration, size: lengthOf(res.headers.get('content-length')), contentType, at };
          // Where a redirected request ended (a sign-in page, usually).
          if (res.redirected && res.url) entry.redirect = redactURL(res.url);
          // Recorded now, in response order; the body head is added before
          // its batch goes.
          if (!active || !wantsBody(res, contentType)) { record(entry); return; }
          held.add(entry);
          record(entry);
          bodyOf(res).then((body) => {
            if (body !== undefined) entry.body = body;
            held.delete(entry);
            if (!timer && queue.length) timer = setTimeout(flush, 30);
          });
        }, (err) => {
          record({ kind: 'network', type: 'fetch', method, url: redactURL(url), status: 0, ok: false,
            duration: Math.round(performance.now() - start), error: String((err && err.name) || err).slice(0, 200), at: now() });
        });
        return promise;
      },
    }.fetch;
    globalThis.fetch = lookNative(fetch, originalFetch);
  }

  const XHR = globalThis.XMLHttpRequest;
  if (XHR && XHR.prototype) {
    const meta = new WeakMap();
    const originalOpen = XHR.prototype.open, originalSend = XHR.prototype.send;
    const open = {
      open(method, url) {
        try { meta.set(this, { method: String(method || 'GET').toUpperCase().slice(0, 20), url: absolute(url) }); } catch { /* ignore */ }
        return originalOpen.apply(this, arguments);
      },
    }.open;
    const send = {
      send() {
        const m = meta.get(this);
        if (m) {
          const start = performance.now();
          let failure = '';
          const fail = (e) => { failure = e.type; };
          this.addEventListener('error', fail, { once: true });
          this.addEventListener('abort', fail, { once: true });
          this.addEventListener('timeout', fail, { once: true });
          this.addEventListener('loadend', () => {
            let size, contentType;
            try { size = lengthOf(this.getResponseHeader('content-length')); contentType = typeOf(this.getResponseHeader('content-type')); } catch { /* ignore */ }
            const entry = { kind: 'network', type: 'xhr', method: m.method, url: redactURL(m.url), status: this.status,
              ok: this.status >= 200 && this.status < 400, duration: Math.round(performance.now() - start), size, contentType, at: now() };
            try {
              const ended = this.responseURL;
              if (ended && ended.split('#')[0] !== m.url.split('#')[0]) entry.redirect = redactURL(ended);
            } catch { /* no final URL */ }
            if (failure || this.status === 0) { entry.ok = false; entry.error = failure || 'error'; }
            else if (this.status >= 400 && textual(contentType)) {
              try {
                const r = this.responseType === '' || this.responseType === 'text' ? this.responseText
                  : this.responseType === 'json' && this.response != null ? JSON.stringify(this.response) : undefined;
                if (typeof r === 'string') entry.body = r.slice(0, BODY_CHARS);
              } catch { /* unreadable: no body */ }
            }
            record(entry);
          }, { once: true });
        }
        return originalSend.apply(this, arguments);
      },
    }.send;
    Object.defineProperty(XHR.prototype, 'open', { value: lookNative(open, originalOpen), writable: true, configurable: true, enumerable: true });
    Object.defineProperty(XHR.prototype, 'send', { value: lookNative(send, originalSend), writable: true, configurable: true, enumerable: true });
  }

  Object.defineProperty(globalThis, key, {
    value: Object.freeze({
      start() { active = true; },
      // Grant ended: the wrappers stay (the page may hold references) but
      // record nothing; pending records are discarded.
      stop() { active = false; queue = []; dropped = 0; if (timer) { clearTimeout(timer); timer = 0; } },
    }),
    enumerable: false,
  });
})();
