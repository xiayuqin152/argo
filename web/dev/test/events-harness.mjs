// Loads the page's events.js (and optionally modules that import it) into a
// vm context with a fake LiveSocket and manual timers, so the window socket's
// subscribe / replace / resubscribe / retry logic runs as shipped.
import fs from 'node:fs';
import vm from 'node:vm';

const read = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8')
  .replace(/^import [^;]*;\n/gm, '').replace(/^export (async )?/gm, '$1');

// extra: [{ file, names }] modules concatenated after events.js; their
// exported names are returned next to events.js's own. opts.LiveSocket swaps
// the fake transport for a real one (the integration test dials loomd) and
// keeps the real timers. opts.globals stand in for what the extra modules
// import from elsewhere.
export function pageEvents(extra = [], opts = {}) {
  const sockets = [];           // every LiveSocket the page constructed, in order
  const subs = [];              // every subscribe frame sent, kept when a test clears sent
  const timers = [];            // { at, fn, id }
  let now = 0, nextId = 1;
  const handlers = new Map();
  // api.js's core feeds: what the status bar counts besides the core sockets.
  const coreFeeds = new Set();
  const coreFeedState = (feed, on = true) => { if (on) coreFeeds.add(feed); else coreFeeds.delete(feed); };
  const bus = {
    on(name, fn) { if (!handlers.has(name)) handlers.set(name, new Set()); const set = handlers.get(name); set.add(fn); return () => set.delete(fn); },
    emit(name, v) { for (const fn of handlers.get(name) || []) fn(v); },
  };

  // What api.js's LiveSocket tells its handlers, in its order: state 'open',
  // then onOpen, then onReconnect when it was open before and was lost.
  class FakeLive {
    constructor(path, h) {
      Object.assign(this, { path, h, open: false, closed: false, state: 'connecting', message: '', sent: [], everOpened: false, lost: false });
      this.cycle = { exhausted: false, failures: 0, reset() { this.exhausted = false; this.failures = 0; } };
      this.retries = 0;
      sockets.push(this);
    }
    send(m) {
      if (!this.open) return false;
      const v = typeof m === 'string' ? JSON.parse(m) : m;
      this.sent.push(v);
      if (v.type === 'subscribe') subs.push(v);
      return true;
    }
    retry() { if (this.closed || this.open) return false; this.retries++; this.cycle.reset(); this.state = 'connecting'; this.h.onState?.('connecting', {}); return true; }
    // test controls
    up() {
      this.open = true; this.state = 'open';
      const again = this.lost; this.everOpened = true; this.lost = false;
      this.h.onState?.('open', {}); this.h.onOpen?.(); if (again) this.h.onReconnect?.();
    }
    down(state = 'retry', message = '已断开') {
      this.open = false; this.state = state; this.message = message; if (this.everOpened) this.lost = true;
      if (state === 'exhausted') this.cycle.exhausted = true;
      this.h.onState?.(state, { message });
    }
    receive(m) { this.h.onText?.(m); }
    close() { this.open = false; this.closed = true; this.state = 'closed'; }
  }

  const windowHandlers = new Map();
  const window = {
    addEventListener: (name, fn) => { if (!windowHandlers.has(name)) windowHandlers.set(name, []); windowHandlers.get(name).push(fn); },
    removeEventListener: (name, fn) => { const fns = windowHandlers.get(name) || []; const i = fns.indexOf(fn); if (i >= 0) fns.splice(i, 1); },
  };
  const fireWindow = (name, event = {}) => { for (const fn of [...(windowHandlers.get(name) || [])]) fn(event); };
  const windowListenerCount = (name) => (windowHandlers.get(name) || []).length;

  const sandbox = {
    module: { exports: {} }, activeClient: () => ({ hostID: 'self' }), activeHostID: () => 'self', clientFor: (x) => x, LiveSocket: opts.LiveSocket || FakeLive, coreFeedState, bus,
    window,
    setTimeout: opts.LiveSocket ? setTimeout : (fn, ms = 0) => { const id = nextId++; timers.push({ at: now + ms, fn, id }); return id; },
    clearTimeout: opts.LiveSocket ? clearTimeout : (id) => { const i = timers.findIndex((t) => t.id === id); if (i >= 0) timers.splice(i, 1); },
    console,
    ...opts.globals,
  };
  // the real policy module, evaluated in the same context
  const policy = read('reconnect-policy.js');
  const names = ['subscribeFeed', 'unsubscribeFeed', 'sendFeed', 'feedIsOpen', 'resubscribeFeed', 'eventsInfo', 'retireEvents', 'hostBuses', ...extra.flatMap((e) => e.names)];
  const source = `${policy}\n${read('events.js')}\n${extra.map((e) => read(e.file)).join('\n')}\nmodule.exports = { ${names.join(', ')} };`;
  vm.runInNewContext(source, sandbox, { filename: 'web/js/events.js' });

  const advance = (ms) => {
    const end = now + ms;
    for (;;) {
      timers.sort((a, b) => a.at - b.at);
      const t = timers[0];
      if (!t || t.at > end) break;
      timers.shift(); now = t.at; t.fn();
    }
    now = end;
  };
  const sock = () => sockets.at(-1);
  const subscribes = (s = sock()) => s.sent.filter((m) => m.type === 'subscribe');
  // the sub of the page's last subscribe for src and ws: loomd tags that
  // subscription's frames with it
  const subOf = (src, ws) => subs.findLast((m) => m.src === src && (m.ws || '') === (ws || ''))?.sub;
  // a frame loomd writes for a feed; sub defaults to the subscription of src and ws
  const frame = (src, ws, data, sub = subOf(src, ws)) => sock().receive({ src, ws, sub, data });
  const fail = (src, ws, code, error = '订阅已结束', sub = subOf(src, ws)) => sock().receive({ src, ws, sub, type: 'error', code, error });
  return { ...sandbox.module.exports, sockets, sock, advance, frame, fail, subscribes, subOf, bus, coreFeeds, fireWindow, windowListenerCount };
}
