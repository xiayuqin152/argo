// The dev mock's window socket: GET /api/events (docs/api.md「窗口事件连接」).
// One WebSocket per window; each feed (ui, bridge, watch, browser, …) is a
// subscription named by `src` and `ws`. A feed is a function (conn, params)
// that talks to a virtual connection exactly as the per-feed socket handlers
// of the mock always did: sendJSON, on('text'), on('close'), close(code).
// The mux wraps what a feed sends in {src, ws, sub, data} (sub: the page's
// number for the subscribe frame), starts every subscription with the feed's
// snapshot (the feed sends it when it opens), replaces a feed's subscription
// when the page subscribes again, and drops page → feed messages written for
// a workspace the feed no longer names.
import { EventEmitter } from 'node:events';

// A feed that closes with a code of the per-feed sockets it replaced gets the
// answer loomd gives: 4004/4003/1008/other 4xxx are refusals, 4005 the host's
// own limit, 1011 a server failure the page retries, anything else the feed ending.
const CODES = new Map([[4004, 'notfound'], [4003, 'forbidden'], [1008, 'forbidden'], [4005, 'unavailable'], [1011, 'internal']]);
const codeOf = (c) => CODES.get(c) || (c >= 4000 && c < 5000 ? 'forbidden' : 'ended');

class FeedConn extends EventEmitter {
  constructor(window, src, ws, sub) {
    super();
    Object.assign(this, { window, src, ws, sub });
    this.open = true;
  }
  sendJSON(data) {
    if (this.open) this.window.sendJSON({ src: this.src, ws: this.ws, sub: this.sub, data });
  }
  close(code = 1000) {
    if (!this.open) return;
    this.window.sendJSON({ src: this.src, ws: this.ws, sub: this.sub, type: 'error', code: codeOf(code), error: `订阅已结束（${code}）` });
    this.finish();
  }
  finish() {
    if (!this.open) return;
    this.open = false;
    this.emit('close');
  }
}

const subOK = (v) => Number.isSafeInteger(v) && v > 0;

// feeds: { src: (conn, {ws, ...params}) => void }; a feed with .window spans
// every workspace: subscribed without ws, its frames carry none.
export function serveEvents(window, feeds, stats = {}) {
  const subs = new Map(); // src -> FeedConn
  const fail = (m, code, error) => window.sendJSON({ ...(m?.src ? { src: m.src } : {}), ...(m?.ws ? { ws: m.ws } : {}), ...(subOK(m?.sub) ? { sub: m.sub } : {}), type: 'error', code, error });
  stats.sockets = (stats.sockets || 0) + 1;
  window.on('text', (text) => {
    let m;
    try { m = JSON.parse(text); } catch { return fail(null, 'invalid', '消息不是合法的 JSON'); }
    if (m.type === 'subscribe') {
      stats.subscribes = (stats.subscribes || 0) + 1;
      const feed = feeds[m.src];
      if (!subOK(m.sub)) { const old = subs.get(m.src); subs.delete(m.src); old?.finish(); return fail(m, 'invalid', '缺少 sub 参数，或它不是正整数'); }
      if (!feed) return fail(m, 'unsupported', `没有这个事件源：${m.src}`);
      const old = subs.get(m.src);
      subs.delete(m.src);
      if (feed.window && m.ws) { old?.finish(); return fail(m, 'invalid', '这个事件源不分工作区，订阅时不带 ws'); }
      if (!feed.window && !m.ws) { old?.finish(); return fail(m, 'invalid', '缺少 ws 参数'); }
      const conn = new FeedConn(window, m.src, feed.window ? undefined : m.ws, m.sub);
      subs.set(m.src, conn);
      // The new subscription opens before the old one closes, like loomd.
      feed(conn, m);
      old?.finish();
      if (!conn.open && subs.get(m.src) === conn) subs.delete(m.src);
    } else if (m.type === 'unsubscribe') {
      stats.unsubscribes = (stats.unsubscribes || 0) + 1;
      const old = subs.get(m.src);
      subs.delete(m.src);
      old?.finish();
    } else if (m.data !== undefined) {
      const sub = subs.get(m.src);
      // A refused page message is named by its id, like loomd (BG139-01).
      if (!sub || (sub.ws || '') !== (m.ws || '')) return window.sendJSON({ src: m.src, ws: m.ws, type: 'error', code: 'stale', ...(m.id ? { id: m.id } : {}), error: '订阅已变化，消息没有送达' });
      sub.emit('text', typeof m.data === 'string' ? m.data : JSON.stringify(m.data));
    } else fail(m, 'invalid', '未知的消息类型');
  });
  window.on('close', () => { for (const sub of subs.values()) sub.finish(); subs.clear(); });
}
