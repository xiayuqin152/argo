import { LiveSocket, coreFeedState } from './api.js';
import { bus } from './util.js';
import { ReconnectCycle, STABLE_CONNECTION_MS } from './reconnect-policy.js';
import { activeClient, activeHostID, clientFor } from './host-client.js';
function createHostBus(hostClient) {
// The window's one event socket: WebSocket /api/events (docs/api.md「窗口事件连接」).
//
// The per-workspace feeds (loomd ui events, the VS Code bridge, the file
// watch, the browser directory, background sessions) used to be one socket
// each, closed and rebuilt on every workspace switch. Here they share one
// socket that lives as long as the window; a feed is subscribed by name and
// workspace, and switching sends a subscribe frame instead of a handshake:
//
//   page → loomd  {type:'subscribe', src, ws, sub, …params}   {type:'unsubscribe', src}
//                 {src, ws, id, data}                         a message for a feed
//   loomd → page  {src, ws, sub, data}                        the feed's own message
//                 {src, ws, sub, type:'error', code, error}   the subscription ended
//                 {src, ws, type:'error', code, id, …}        message `id` was not handed
//                                                             to the feed (onStale/onRejected)
//
// Subscribing again for a feed replaces its subscription, and loomd starts it
// with the feed's current snapshot (the state the feed's own socket used to
// open with), so a workspace that changed while it was not shown is fresh when
// it comes back. Every subscribe frame carries a new `sub` and loomd tags the
// subscription's frames with it: a frame of a subscription the feed replaced
// is dropped, even when both name the same workspace (another CLI for
// background, a retry after overflow).
//
// A window feed (the Agent events, OR-014) is one subscription for every
// workspace: subscribed with ws '', its frames carry no ws and each message
// names its own workspace.
//
// Recovery follows the other sockets (U049): the transport is a core
// LiveSocket with three automatic attempts; when it opens again, every
// subscription is sent again, every feed gets its snapshot again and the page
// hears one 'transport-reconnect'. A feed that loomd ends for a transient
// reason (it fell behind, it failed to start) subscribes again on its own
// bounded cycle; a core feed's failure is shown in the status bar like the
// transport's.

const feeds = new Map(); // src -> feed
let sock = null;
let subSeq = 0; // the last sub sent; grows for the page's lifetime
// Page → feed messages loomd may still refuse by id (BG139-01): a refusal
// comes back within a round trip, so a message is kept for a short while.
const sent = new Map(); // id -> {src, ws, data, at}
let sentSeq = 0;
const SENT_KEEP_MS = 10000;
const SENT_MAX = 64;

// Codes after which asking again cannot help; "unavailable" is the host's own
// limit (inotify exhausted) and is shown by the feature, not retried.
const REFUSED = new Set(['invalid', 'notfound', 'forbidden', 'unsupported']);
const TRANSIENT = new Set(['overflow', 'ended', 'internal']);

function socket() {
  if (sock && !sock.closed) return sock;
  sock = new LiveSocket('/api/events', {
    core: true, client: hostClient,
    onOpen: () => {
      for (const feed of [...feeds.values()]) {
        if (feeds.get(feed.src) === feed) sendSubscribe(feed);
      }
    },
    onText: route,
    onState: transport,
    // The page-level event streams were down: main re-reads its lists once.
    onReconnect: () => { if (hostClient.hostID === activeHostID()) bus.emit('transport-reconnect'); },
  });
  return sock;
}

// The socket's own states reach every feed, except that "open" belongs to the
// feed's subscription (sendSubscribe) and a feed loomd refused keeps its final state.
function transport(state, info) {
  if (state === 'open') return;
  sent.clear(); // ids belong to the socket that went away
  for (const feed of [...feeds.values()]) {
    clearTimeout(feed.retryTimer); feed.retryTimer = null;
    clearTimeout(feed.stableTimer); feed.stableTimer = null;
    if (feeds.get(feed.src) !== feed) continue;
    if (feed.state !== 'gone' && feed.state !== 'unavailable') tell(feed, state, info);
  }
}

function tell(feed, state, info = {}) {
  feed.state = state;
  feed.message = info.message || '';
  feed.nextDelay = info.delay || 0;
  if (feed.core) coreFeedState(feed);
  feed.h.onState?.(state, info);
}

function sendSubscribe(feed) {
  if (!sock?.open) return false;
  clearTimeout(feed.retryTimer); feed.retryTimer = null;
  clearTimeout(feed.stableTimer); feed.stableTimer = null;
  const sub = ++subSeq;
  if (!sock.send({ type: 'subscribe', src: feed.src, ws: feed.ws, ...feed.params, sub })) return false;
  feed.sub = sub;
  feed.stableTimer = setTimeout(() => { feed.stableTimer = null; feed.cycle.reset(); }, STABLE_CONNECTION_MS);
  // A refused feed keeps showing why until loomd accepts it again (its first message).
  if (feed.state !== 'gone' && feed.state !== 'unavailable') tell(feed, 'open');
  return true;
}

function route(m) {
  if (!m || typeof m.src !== 'string') return;
  const feed = feeds.get(m.src);
  if (!feed) return;
  // A refused page message is named by its own id, not a subscription.
  if (m.type === 'error' && m.id !== undefined) { messageRefused(feed, m); return; }
  // A frame loomd wrote before it handled the page's last subscribe.
  if (m.sub !== feed.sub) return;
  if (m.type === 'error') { refused(feed, m); return; }
  if (m.data === undefined) return;
  if (feed.state !== 'open') tell(feed, 'open');
  feed.h.onData?.(m.data);
}

// loomd did not hand one page message to its feed. That says nothing about the
// subscription: the feed gets the message back, to send again once loomd has
// it subscribed (stale: the subscription ended before the page saw its end
// frame) or to tell the user why it failed.
function messageRefused(feed, m) {
  const x = sent.get(m.id);
  if (!x) return;
  sent.delete(m.id);
  if (x.src !== feed.src || x.ws !== feed.ws) return;
  if (m.code === 'stale') feed.h.onStale?.(x.data);
  else feed.h.onRejected?.(x.data, m.error || '消息没有送达');
}

function refused(feed, m) {
  clearTimeout(feed.stableTimer); feed.stableTimer = null;
  const why = m.error || '订阅已结束';
  if (m.code === 'unavailable') { tell(feed, 'unavailable', { message: why }); return; }
  if (REFUSED.has(m.code)) { tell(feed, 'gone', { message: why, code: m.code }); return; }
  if (m.code === 'stale' || !TRANSIENT.has(m.code)) return; // nothing the feed can act on
  const r = feed.cycle.recordFailure();
  if (r.exhausted) {
    tell(feed, 'exhausted', { attempt: r.failures, failures: r.failures, max: r.max, message: `自动重连已停止（${r.failures}/${r.max}）：${why}` });
    return;
  }
  const secs = Math.ceil(r.delay / 1000);
  tell(feed, 'retry', { attempt: r.failures, failures: r.failures, max: r.max, delay: r.delay, message: `已断开，${secs} 秒后重连（${r.failures}/${r.max}）：${why}` });
  feed.retryTimer = setTimeout(() => {
    feed.retryTimer = null;
    if (feeds.get(feed.src) === feed) sendSubscribe(feed);
  }, r.delay);
}

function stop(feed) {
  clearTimeout(feed.retryTimer); feed.retryTimer = null;
  clearTimeout(feed.stableTimer); feed.stableTimer = null;
  if (feed.core) coreFeedState(feed, false);
}

// Subscribe feed `src` to workspace `ws`, replacing its current subscription.
// params are the feed's own (watch: {roots}, background: {profile}).
// ws '' subscribes a window feed. handlers: {onData(message), onState(state,
// info), onStale(data)?, onRejected(data, why)?, core} (onStale/onRejected get
// back a message sent with sendFeed that loomd did not hand to the feed; core:
// the feed's failures show in the status bar); state is the LiveSocket
// vocabulary (connecting, open, retry, waiting-host, exhausted) plus 'gone'
// (loomd refused the subscription: unknown workspace, scope not allowed) and
// 'unavailable' (the host cannot provide the feed).
function subscribeFeed(src, ws, params = {}, handlers = {}) {
  const old = feeds.get(src);
  if (old) stop(old);
  const feed = { client: hostClient, src, ws: ws || '', sub: 0, params, h: handlers, core: !!handlers.core, cycle: new ReconnectCycle(), retryTimer: null, stableTimer: null, state: 'connecting', message: '', nextDelay: 0 };
  feeds.set(src, feed);
  const s = socket();
  // Choosing a workspace or context is a fresh start, as the per-workspace
  // sockets this one replaced were: an exhausted transport tries again.
  if (s.cycle.exhausted) s.retry();
  if (!sendSubscribe(feed)) tell(feed, s.state, { message: s.message });
  return feed;
}

// Leave the feed. `only` limits it to one subscription: the feed's owner may
// already have replaced it with its successor.
function unsubscribeFeed(src, only) {
  const feed = feeds.get(src);
  if (!feed || (only && feed !== only)) return;
  stop(feed);
  feeds.delete(src);
  sock?.send({ type: 'unsubscribe', src });
  if (feeds.size === 0 && hostClient.hostID !== activeHostID()) retireEvents(hostClient.hostID);
}

// A message for the feed, tagged with the workspace it was written for. False
// when the socket is not open or the feed is not subscribed and open.
function sendFeed(src, data) {
  const feed = feeds.get(src);
  if (!feed || feed.state !== 'open' || !sock?.open) return false;
  const id = ++sentSeq;
  if (!sock.send({ src, ws: feed.ws, id, data })) return false;
  const now = Date.now();
  for (const [k, x] of sent) { if (sent.size < SENT_MAX && now - x.at < SENT_KEEP_MS) break; sent.delete(k); }
  sent.set(id, { src, ws: feed.ws, data, at: now });
  return true;
}

// True while the feed is subscribed, open, and its socket is open.
function feedIsOpen(src) {
  const feed = feeds.get(src);
  return !!feed && feed.state === 'open' && !!sock?.open;
}

// Ask loomd for the feed's snapshot again and give its retry budget back
// (the user pressed 「重试」, or the feed was stopped and may start again).
function resubscribeFeed(src) {
  const feed = feeds.get(src);
  if (!feed) return false;
  feed.cycle.reset();
  return sendSubscribe(feed);
}

// The socket and each feed's state, for tests and the performance diagnosis.
const eventsInfo = () => ({
  open: !!sock?.open,
  state: sock?.state || 'idle',
  feeds: [...feeds.values()].map((f) => ({ src: f.src, ws: f.ws, state: f.state, failures: f.cycle.failures, exhausted: f.cycle.exhausted, retrying: !!f.retryTimer })),
});

let unlisten = null;
if (typeof window !== 'undefined') {
  // The user's 「重试」 refills only a spent transient cycle. retryAllSockets()
  // may already have moved its visible state to connecting, so use the durable
  // cycle rather than feed.state; final refusals stay refused and cancelled
  // feeds are absent from this map.
  const offManual = bus.on('manual-reconnect', () => {
    for (const feed of [...feeds.values()]) {
      if (feeds.get(feed.src) !== feed) continue;
      if (feed.cycle.exhausted && feed.state !== 'gone' && feed.state !== 'unavailable') resubscribeFeed(feed.src);
    }
  });
  // Back from the back/forward cache every socket was closed by pagehide.
  const onPageShow = (e) => { if (e.persisted && feeds.size) socket(); };
  window.addEventListener('pageshow', onPageShow);
  unlisten = () => { offManual(); window.removeEventListener('pageshow', onPageShow); };
}

function close() { unlisten?.(); for (const feed of feeds.values()) { feed.retired = true; stop(feed); } feeds.clear(); sent.clear(); sock?.close(); sock = null; }
return { subscribeFeed, unsubscribeFeed, sendFeed, feedIsOpen, resubscribeFeed, eventsInfo, close };

}

const hostBuses = new Map();
function hostBus(ref = activeClient()) {
  const client = clientFor(ref);
  let hub = hostBuses.get(client.hostID);
  if (!hub) { hub = createHostBus(client); hostBuses.set(client.hostID, hub); }
  return hub;
}
const existingBus = (ref = activeClient()) => hostBuses.get(clientFor(ref).hostID);
export const subscribeFeed = (src, ws, params = {}, handlers = {}) => hostBus(handlers.client || activeClient()).subscribeFeed(src, ws, params, handlers);
// Cleanup and read/send calls may run after retireEvents removed the bus; never resurrect its listeners.
export const unsubscribeFeed = (src, only) => existingBus(only?.client || activeClient())?.unsubscribeFeed(src, only);
export const sendFeed = (src, data) => existingBus()?.sendFeed(src, data) ?? false;
export const feedIsOpen = (src) => existingBus()?.feedIsOpen(src) ?? false;
export const resubscribeFeed = (src) => existingBus()?.resubscribeFeed(src) ?? false;
export const eventsInfo = () => existingBus()?.eventsInfo() ?? { open: false, state: 'idle', feeds: [] };
export function retireEvents(hostID) { hostBuses.get(hostID)?.close(); hostBuses.delete(hostID); }
