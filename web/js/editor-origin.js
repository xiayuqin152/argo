// Per-host editor origins (E_host). A dev machine's editor is served by its
// own loopback origin, never by this page's daemon: the page may only load
// `/vscode/` documents from the origin that host's router issued, and only the
// Mac shell can install the HttpOnly session cookie (the server sends it over
// the Bearer-authenticated native connection). Nothing here guesses an origin,
// accepts a non-loopback one, or falls back to the local daemon.
//
// Pure data and text: no DOM and no network, so `node --test` drives it.

export const EDITOR_COOKIE_EVENT = 'editorCookie';
export const DEFAULT_RENEW_MARGIN = 30_000;
const LOOPBACK = /^http:\/\/127\.0\.0\.1:([1-9][0-9]{0,4})$/;

// Canonical `http://127.0.0.1:<port>`, or null. Literal loopback only: no
// localhost alias, DNS name, https, path, query, userinfo or alternate
// spelling, and no port 0.
export function editorOrigin(value) {
  if (typeof value !== 'string' || value.length > 40) return null;
  const match = LOOPBACK.exec(value);
  if (!match) return null;
  const port = Number(match[1]);
  return port <= 65535 ? `http://127.0.0.1:${port}` : null;
}

// The URL the iframe may navigate to: a `/vscode/` path made absolute against
// that host's own editor origin. An absolute URL, protocol-relative path or a
// path outside `/vscode/` is refused, so a remote reply cannot move the frame
// to another origin or back onto this page.
export function editorFrameURL(origin, path) {
  const base = editorOrigin(origin);
  if (!base || typeof path !== 'string' || path.length > 8192 || /[\\\r\n]/.test(path)) return null;
  if (!path.startsWith('/vscode/') || path.startsWith('//')) return null;
  let url, decoded;
  try { url = new URL(path, base); decoded = decodeURIComponent(url.pathname); } catch { return null; }
  if (url.origin !== base || !decoded.startsWith('/vscode/') || decoded.includes('\\') ||
    decoded.split('/').includes('..') || decoded.split('/').includes('.')) return null;
  return url.href;
}

// A stale acknowledgement from a former rotation is at least a renewal margin
// older; a small tolerance covers a shell that serializes the deadline with
// less precision than the JSON reply.
const ACK_EXPIRY_TOLERANCE = 2_000;

// One `loom:native` acknowledgement from the Mac shell that it installed (or
// failed to install) the editor cookie. Only a message for the waiter's own
// host and origin settles the wait; an older rotation's acknowledgement does
// not.
export function editorCookieAck(detail, expect = {}) {
  if (!detail || detail.type !== EDITOR_COOKIE_EVENT || typeof detail.hostID !== 'string') return null;
  if (expect.hostID && detail.hostID !== expect.hostID) return null;
  if (detail.ok === false) {
    return { hostID: detail.hostID, ok: false, message: typeof detail.message === 'string' && detail.message ? detail.message : 'Mac 壳没有安装编辑器 Cookie' };
  }
  const origin = editorOrigin(detail.origin);
  if (!origin) return null;
  if (expect.origin && origin !== expect.origin) return null;
  const expiresAt = typeof detail.expiresAt === 'string' ? Date.parse(detail.expiresAt) : NaN;
  if (!Number.isFinite(expiresAt)) return null;
  return { hostID: detail.hostID, origin, expiresAt, ok: true };
}

// Sessions for every remote host, keyed by host id. `request(hostID, force)`
// asks the router (POST /api/hosts/<id>/editor) and returns {origin,
// expiresAt}; a session only becomes usable after the shell acknowledged the
// cookie for exactly that origin, so the iframe cannot start before the cookie
// is in the store.
export class EditorSessions {
  constructor({ request, now = () => Date.now(), timeout = 15_000, margin = DEFAULT_RENEW_MARGIN,
    pageOrigin = '', setTimer = (fn, ms) => setTimeout(fn, ms), clearTimer = (id) => clearTimeout(id) } = {}) {
    if (typeof request !== 'function') throw new TypeError('EditorSessions needs request(hostID, force)');
    this._request = request;
    this._now = now;
    this._timeout = timeout;
    this._margin = margin;
    this._pageOrigin = editorOrigin(pageOrigin) || pageOrigin;
    this._setTimer = setTimer;
    this._clearTimer = clearTimer;
    this._byHost = new Map();
    this._inflight = new Map();
    this._waiters = new Set();
    this._acked = new Map(); // hostID -> latest shell acknowledgement
  }

  peek(hostID) { return this._byHost.get(hostID) || null; }

  // Host offline or replaced: the old origin and credential are dead. Pending
  // waits fail now instead of a frame starting against a dead listener.
  forget(hostID) {
    this._byHost.delete(hostID);
    this._inflight.delete(hostID);
    this._acked.delete(hostID);
    for (const waiter of [...this._waiters]) {
      if (waiter.hostID !== hostID) continue;
      this._settle(waiter, new Error('远程已离线，编辑器连接已失效'));
    }
  }

  async ensure(hostID, { force = false } = {}) {
    const cached = this._byHost.get(hostID);
    if (!force && cached && this._now() < cached.renewAt) return cached;
    const running = this._inflight.get(hostID);
    if (running) return running;
    const promise = this._install(hostID, force || !!cached).finally(() => {
      if (this._inflight.get(hostID) === promise) this._inflight.delete(hostID);
    });
    this._inflight.set(hostID, promise);
    return promise;
  }

  // The shell's acknowledgement. It is remembered per host: the native
  // connection can answer before this page finishes the HTTP request, and a
  // late waiter must still find it. Returns true when it was accepted.
  ack(detail) {
    const parsed = editorCookieAck(detail);
    if (!parsed) return false;
    parsed.receivedAt = this._now();
    this._acked.set(parsed.hostID, parsed);
    let settled = false;
    for (const waiter of [...this._waiters]) {
      if (waiter.hostID !== parsed.hostID) continue;
      if (parsed.ok) {
        if (parsed.origin !== waiter.origin || parsed.expiresAt < waiter.expiresAt - ACK_EXPIRY_TOLERANCE) continue;
        this._settle(waiter, null, parsed);
      } else {
        this._settle(waiter, new Error(parsed.message));
      }
      settled = true;
    }
    return settled;
  }

  async _install(hostID, force) {
    const startedAt = this._now();
    const info = await this._request(hostID, force);
    const origin = editorOrigin(info?.origin);
    const expiresAt = typeof info?.expiresAt === 'string' ? Date.parse(info.expiresAt) : NaN;
    if (!origin || origin === this._pageOrigin || !Number.isFinite(expiresAt) || expiresAt <= this._now()) {
      throw new Error('远程返回的编辑器来源无效');
    }
    await this._wait(hostID, origin, expiresAt, startedAt);
    const session = { hostID, origin, expiresAt, renewAt: expiresAt - this._margin };
    this._byHost.set(hostID, session);
    return session;
  }

  _wait(hostID, origin, expiresAt, startedAt) {
    const acked = this._acked.get(hostID);
    if (acked?.ok && acked.origin === origin && acked.expiresAt >= expiresAt - ACK_EXPIRY_TOLERANCE) {
      return Promise.resolve(acked);
    }
    if (acked?.ok === false && acked.receivedAt >= startedAt) {
      return Promise.reject(new Error(acked.message));
    }
    return new Promise((resolve, reject) => {
      const waiter = { hostID, origin, expiresAt, startedAt, resolve, reject, timer: null };
      waiter.timer = this._setTimer(() => {
        this._settle(waiter, new Error('等待 Mac 壳安装编辑器 Cookie 超时'));
      }, this._timeout);
      this._waiters.add(waiter);
    });
  }

  _settle(waiter, error, value) {
    if (!this._waiters.delete(waiter)) return;
    this._clearTimer(waiter.timer);
    if (error) waiter.reject(error);
    else waiter.resolve(value);
  }
}
