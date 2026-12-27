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
    if (!active || !queue.length) return;
    let end = 0;
    while (end < queue.length && !held.has(queue[end])) end++;
    if (end === 0) return; // head entry is held; its body read schedules the flush
    const batch = end === queue.length ? queue : queue.splice(0, end);
    if (batch === queue) queue = [];
    if (dropped) { batch.push({ kind: 'dropped', count: dropped }); dropped = 0; }
    try { handler().postMessage(batch); } catch { /* handler removed: grant ended */ }
  };
  const record = (entry) => {
    if (!active) return false;
    if (queue.length >= 200) { dropped++; return false; }
    queue.push(entry);
    if (!timer) timer = setTimeout(flush, 30);
    return true;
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

  const SHOW_MAX_DEPTH = 2, SHOW_MAX_ITEMS = 20, SHOW_MAX_CHARS = 500;
  const isUntraversableTag = (tag) => (
    tag === '[object Window]' || tag === '[object global]'
    || tag === '[object Document]' || tag === '[object HTMLDocument]' || tag === '[object XMLDocument]'
    || tag === '[object Storage]' || tag === '[object Blob]' || tag === '[object File]'
    || tag === '[object ArrayBuffer]' || tag === '[object SharedArrayBuffer]' || tag === '[object DataView]'
    || /^\[object (?:(?:Big)?(?:Int|Uint)|Float)(?:8|16|32|64)(?:Clamped)?Array\]$/.test(tag)
    || /Event\]$/.test(tag) || /Element\]$/.test(tag)
  );
  const formatSpecial = (v) => {
    if (v === null) return 'null';
    if (v === undefined) return 'undefined';
    const t = typeof v;
    if (t === 'boolean' || t === 'number' || t === 'symbol' || t === 'bigint') return String(v);
    if (t === 'function') return `[function ${v.name || 'anonymous'}]`;
    if (v instanceof Error) return `${v.name}: ${v.message}`;
    if (v === globalThis || (typeof Window === 'function' && v instanceof Window)) return '[Window]';
    if (typeof Document === 'function' && v instanceof Document) return '[Document]';
    if (typeof Storage === 'function' && v instanceof Storage) return '[Storage]';
    if (typeof Node === 'function' && v instanceof Node) {
      return v.nodeType === 1 ? `<${String(v.localName)}>` : `[${v.nodeName || 'Node'}]`;
    }
    if (typeof Event === 'function' && v instanceof Event) return v.type ? `[Event ${v.type}]` : '[Event]';
    if (typeof Blob === 'function' && v instanceof Blob) return `[Blob ${v.size || 0}]`;
    if (ArrayBuffer.isView(v)) return `[${v.constructor?.name || 'TypedArray'}(${v.byteLength})]`;
    if (v instanceof ArrayBuffer || (typeof SharedArrayBuffer === 'function' && v instanceof SharedArrayBuffer)) {
      return `[${v.constructor?.name || 'ArrayBuffer'}(${v.byteLength})]`;
    }
    if (v instanceof Date) return isNaN(v.getTime()) ? 'Invalid Date' : v.toISOString();
    if (v instanceof RegExp) return String(v);
    if (v instanceof Map) return `[Map(${v.size})]`;
    if (v instanceof Set) return `[Set(${v.size})]`;
    if (v instanceof Promise) return '[Promise]';
    const proto = Object.getPrototypeOf(v);
    if (proto !== Object.prototype && proto !== null && !Array.isArray(v)) {
      const tag = Object.prototype.toString.call(v);
      if (isUntraversableTag(tag)) return tag;
    }
    return null;
  };
  const formatNested = (v, depth, seen, state) => {
    if (state.len >= SHOW_MAX_CHARS) return '';
    if (typeof v === 'string') {
      const s = JSON.stringify(v.length > SHOW_MAX_CHARS ? v.slice(0, SHOW_MAX_CHARS) : v);
      state.len += s.length;
      return s;
    }
    if (v === null || v === undefined || typeof v === 'boolean' || typeof v === 'number') {
      const s = String(v);
      state.len += s.length;
      return s;
    }
    const special = formatSpecial(v);
    if (special !== null) {
      const s = JSON.stringify(special);
      state.len += s.length;
      return s;
    }
    if (seen.has(v)) {
      state.len += 12;
      return '"[Circular]"';
    }
    if (depth >= SHOW_MAX_DEPTH) {
      const s = Array.isArray(v) ? `"[Array(${v.length})]"` : '"[Object]"';
      state.len += s.length;
      return s;
    }
    seen.add(v);
    try {
      if (Array.isArray(v)) {
        const parts = [];
        const limit = Math.min(v.length, SHOW_MAX_ITEMS);
        state.len += 2;
        for (let i = 0; i < limit; i++) {
          if (state.len >= SHOW_MAX_CHARS) break;
          const desc = Object.getOwnPropertyDescriptor(v, i);
          if (!desc) { parts.push('null'); state.len += 5; continue; }
          if (!('value' in desc)) { parts.push('"[Getter]"'); state.len += 11; continue; }
          parts.push(formatNested(desc.value, depth + 1, seen, state));
          state.len += 1;
        }
        if (v.length > limit && state.len < SHOW_MAX_CHARS) {
          const more = `"...+${v.length - limit}"`;
          parts.push(more);
          state.len += more.length + 1;
        }
        return `[${parts.join(',')}]`;
      }
      let keys;
      try { keys = Object.keys(v); } catch { state.len += 10; return '"[Object]"'; }
      const parts = [];
      const limit = Math.min(keys.length, SHOW_MAX_ITEMS);
      state.len += 2;
      for (let i = 0; i < limit; i++) {
        if (state.len >= SHOW_MAX_CHARS) break;
        const k = keys[i];
        const desc = Object.getOwnPropertyDescriptor(v, k);
        if (!desc) continue;
        const keyStr = JSON.stringify(k);
        state.len += keyStr.length + 2;
        if (!('value' in desc)) {
          parts.push(`${keyStr}:"[Getter]"`);
          state.len += 10;
          continue;
        }
        const valStr = formatNested(desc.value, depth + 1, seen, state);
        parts.push(`${keyStr}:${valStr}`);
      }
      if (keys.length > limit && state.len < SHOW_MAX_CHARS) {
        const more = `"...":"+${keys.length - limit}"`;
        parts.push(more);
        state.len += more.length + 1;
      }
      return `{${parts.join(',')}}`;
    } finally {
      seen.delete(v);
    }
  };
  const show = (v) => {
    if (typeof v === 'string') return v.length > 2000 ? v.slice(0, 2000) : v;
    try {
      const special = formatSpecial(v);
      if (special !== null) return special;
      const out = formatNested(v, 0, new Set(), { len: 0 });
      return out.length > SHOW_MAX_CHARS ? out.slice(0, SHOW_MAX_CHARS) : out;
    } catch { return '[Object]'; }
  };
  const consoleText = (args) => args.map(show).join(' ').slice(0, 2000);
  // FT119-01: where an error came from, for the user to hand to an Agent.
  const stackOf = (v) => {
    let s;
    try {
      if (v instanceof Error) {
        s = v.stack;
      } else if (v && typeof v === 'object') {
        const desc = Object.getOwnPropertyDescriptor(v, 'stack');
        s = desc && 'value' in desc ? desc.value : undefined;
      }
    } catch { return undefined; }
    return typeof s === 'string' && s ? s.split('\n').slice(0, 20).join('\n').slice(0, 2000) : undefined;
  };

  let inConsole = false;
  for (const level of ['log', 'info', 'warn', 'error', 'debug']) {
    const original = console[level];
    if (typeof original !== 'function') continue;
    const wrapped = {
      [level](...args) {
        if (active && !inConsole) {
          inConsole = true;
          try {
            try {
              const entry = { kind: 'console', level, text: consoleText(args), at: now() };
              if (level === 'error') { const stack = args.map(stackOf).find(Boolean); if (stack) entry.stack = stack; }
              record(entry);
            } catch { /* never break the page */ }
            return original.apply(this, args);
          } finally {
            inConsole = false;
          }
        }
        return original.apply(this, args);
      },
    }[level];
    console[level] = lookNative(wrapped, original);
  }
  addEventListener('error', (e) => {
    if (!active || !(e instanceof ErrorEvent)) return; // resource load errors are not script errors
    const where = e.filename ? ` (${e.filename}:${e.lineno}:${e.colno})` : '';
    // Chromium's message already starts with "Uncaught", WebKit's does not.
    const message = String(e.message || show(e.error)).replace(/^Uncaught /, '');
    record({ kind: 'console', level: 'error', uncaught: true, text: `Uncaught ${message}${where}`.slice(0, 2000), stack: stackOf(e.error), at: now() });
  }, true);
  addEventListener('unhandledrejection', (e) => {
    if (!active) return;
    record({ kind: 'console', level: 'error', uncaught: true, text: `Unhandled rejection: ${show(e.reason)}`.slice(0, 2000), stack: stackOf(e.reason), at: now() });
  });

  const lengthOf = (headerValue) => {
    if (headerValue == null) return undefined;
    const raw = String(headerValue).trim();
    if (!raw) return undefined;
    const n = Number(raw);
    return Number.isFinite(n) && n >= 0 ? n : undefined;
  };
  const typeOf = (contentType) => (contentType ? String(contentType).split(';')[0].trim().slice(0, 100) : undefined);
  // FT119-02: a failed (>=400) text response brings the head of its body so
  // the Agent sees why; the Mac keeps it only for local and project hosts
  // and redacts it. Never request bodies, never binary types.
  const BODY_CHARS = 4096, BODY_BYTES = 16384, BODY_WAIT = 500, XHR_BODY_MAX_BYTES = 65536;
  const stringifyJSONBounded = (value, maxChars = BODY_CHARS) => {
    const parts = [];
    let len = 0;
    const seen = new Set();
    const push = (s) => {
      if (len >= maxChars || !s) return;
      const rem = maxChars - len;
      if (s.length > rem) { parts.push(s.slice(0, rem)); len = maxChars; }
      else { parts.push(s); len += s.length; }
    };
    const pushString = (s) => {
      const rem = maxChars - len;
      if (rem <= 0) return;
      push(JSON.stringify(s.length > rem ? s.slice(0, rem) : s));
    };
    const write = (v, depth) => {
      if (len >= maxChars) return;
      if (v === null) { push('null'); return; }
      const t = typeof v;
      if (t === 'string') { pushString(v); return; }
      if (t === 'boolean') { push(v ? 'true' : 'false'); return; }
      if (t === 'number') { push(Number.isFinite(v) ? String(v) : 'null'); return; }
      if (t !== 'object') { push('null'); return; }
      if (seen.has(v)) { push('"[Circular]"'); return; }
      if (depth >= 64) { push(Array.isArray(v) ? '"[Array]"' : '"[Object]"'); return; }
      seen.add(v);
      try {
        if (Array.isArray(v)) {
          push('[');
          for (let i = 0; i < v.length && len < maxChars; i++) {
            if (i > 0) push(',');
            if (len >= maxChars) break;
            const desc = Object.getOwnPropertyDescriptor(v, i);
            if (!desc || !('value' in desc)) { push('null'); continue; }
            const item = desc.value;
            if (item === undefined || typeof item === 'function' || typeof item === 'symbol') push('null');
            else write(item, depth + 1);
          }
          push(']');
        } else {
          push('{');
          let first = true;
          for (const k in v) {
            if (len >= maxChars) break;
            if (!Object.prototype.hasOwnProperty.call(v, k)) continue;
            const desc = Object.getOwnPropertyDescriptor(v, k);
            if (!desc || !('value' in desc)) continue;
            const val = desc.value;
            if (val === undefined || typeof val === 'function' || typeof val === 'symbol') continue;
            if (!first) push(',');
            first = false;
            pushString(k);
            push(':');
            write(val, depth + 1);
          }
          push('}');
        }
      } finally {
        seen.delete(v);
      }
    };
    write(value, 0);
    return parts.join('');
  };
  const textual = (type) => {
    if (!type) return false;
    const lower = type.toLowerCase();
    if (lower === 'text/event-stream') return false;
    return /^text\//.test(lower) || /(^|[+/])(json|xml|javascript|x-www-form-urlencoded)$/.test(lower);
  };
  const wantsBody = (res, type) => res.status >= 400 && textual(type) && !!res.body;
  // A body that stalls (a slow chunked 4xx) brings what came within
  // BODY_WAIT; one that breaks brings nothing.
  const bodyOf = async (res) => {
    let reader, wait;
    const late = new Promise((resolve) => { wait = setTimeout(() => resolve(null), BODY_WAIT); });
    try {
      reader = res.clone().body.getReader();
      const dec = new TextDecoder();
      let text = '', bytes = 0;
      while (text.length < BODY_CHARS && bytes < BODY_BYTES) {
        const step = await Promise.race([reader.read(), late]);
        if (!step || step.done) break;
        const chunk = step.value;
        if (!chunk || !chunk.byteLength) continue;
        const take = Math.min(chunk.byteLength, BODY_BYTES - bytes);
        const slice = take < chunk.byteLength ? chunk.subarray(0, take) : chunk;
        bytes += slice.byteLength;
        text += dec.decode(slice, { stream: true });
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
        if (!active) return originalFetch.apply(this, arguments);
        const start = performance.now();
        let method = 'GET', url = '';
        try {
          method = String((init && init.method) || (input && typeof input === 'object' && input.method) || 'GET').toUpperCase().slice(0, 20);
          url = absolute(input && typeof input === 'object' && 'url' in input ? input.url : input);
        } catch { /* keep defaults */ }
        const promise = originalFetch.apply(this, arguments);
        Promise.resolve(promise).then((res) => {
          if (!active) return;
          const duration = Math.round(performance.now() - start), at = now();
          const contentType = typeOf(res.headers.get('content-type'));
          const entry = { kind: 'network', type: 'fetch', method, url: redactURL(url), status: res.status, ok: res.ok,
            duration, size: lengthOf(res.headers.get('content-length')), contentType, at };
          // Where a redirected request ended (a sign-in page, usually).
          if (res.redirected && res.url) entry.redirect = redactURL(res.url);
          // Recorded now, in response order; the body head is added before
          // its batch goes.
          if (!wantsBody(res, contentType)) { record(entry); return; }
          if (!record(entry)) return;
          held.add(entry);
          bodyOf(res).then((body) => {
            if (body !== undefined) entry.body = body;
            held.delete(entry);
            if (active && !timer && queue.length) timer = setTimeout(flush, 30);
          });
        }, (err) => {
          if (!active) return;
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
        if (!active) return originalSend.apply(this, arguments);
        const m = meta.get(this);
        if (m) {
          const start = performance.now();
          let failure = '';
          const fail = (e) => { failure = e.type; };
          this.addEventListener('error', fail, { once: true });
          this.addEventListener('abort', fail, { once: true });
          this.addEventListener('timeout', fail, { once: true });
          this.addEventListener('loadend', () => {
            if (!active) return;
            let size, contentType;
            try { size = lengthOf(this.getResponseHeader('content-length')); contentType = typeOf(this.getResponseHeader('content-type')); } catch { /* ignore */ }
            const entry = { kind: 'network', type: 'xhr', method: m.method, url: redactURL(m.url), status: this.status,
              ok: this.status >= 200 && this.status < 400, duration: Math.round(performance.now() - start), size, contentType, at: now() };
            try {
              const ended = this.responseURL;
              if (ended && ended.split('#')[0] !== m.url.split('#')[0]) entry.redirect = redactURL(ended);
            } catch { /* no final URL */ }
            if (failure || this.status === 0) { entry.ok = false; entry.error = failure || 'error'; }
            else if (this.status >= 400 && textual(contentType) && !(size > XHR_BODY_MAX_BYTES)) {
              try {
                const r = this.responseType === '' || this.responseType === 'text' ? this.responseText
                  : this.responseType === 'json' && this.response != null ? stringifyJSONBounded(this.response, BODY_CHARS) : undefined;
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
      stop() { active = false; queue = []; dropped = 0; held.clear(); if (timer) { clearTimeout(timer); timer = 0; } },
    }),
    enumerable: false,
  });
})();
