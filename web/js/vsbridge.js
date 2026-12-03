// Page <-> loomd bridge to the loom-bridge VS Code extension (docs/api.md
// v1.5): the "bridge" feed of the window's event socket (events.js, /api/events).
// Every actual editor iframe has a server-issued private workspaceFile scope.
// A reopened logical tab of the same client reuses its scope (E-01), so the
// page only adopts a connection registered after that iframe's URL reply
// (`since`): an older connection of the same scope (openvscode keeps a
// dropped one for its reconnection grace time) never answers for it. Once
// adopted, the frame is pinned to that connection's extension host id, so a
// loomd restart (new connections, new seqs) does not lose it either. The
// page resolves the exact native connection id for that scope; outbound
// operations carry window+folders, and inbound events from any other
// connection are rejected. A queued operation keeps its original scope and
// connection id: it is never reattached to a newer or merely "active" window.
import { LiveSocket, api } from './api.js';
import { activeClient, activeHostID } from './host-client.js';
import { subscribeFeed, unsubscribeFeed, sendFeed, feedIsOpen } from './events.js';
import { toast } from './ui.js';

let active = false;            // a bridge subscription exists for the current workspace
let bridgeWs = null;           // the workspace that subscription names
let handlers = {};
let generation = 0;
let windows = [];              // every actual connection {window, context, workspaceFile, folders}
const expected = new Map();    // context -> {token, scope, folders}; scope null while URL is pending
const selections = new Map();  // context -> latest selection from the expected connection
const queue = new Map();       // context -> [{msg, done, target}], owned by the actual iframe
let lastSent = null;           // last transmitted message, matched by context/path
let lastTarget = null;         // exact target of lastSent (not part of lastSent shape)
const passive = new WeakSet(); // payloads of passive follows (trySendToCode)
const extra = new Map();       // message type -> handler, registered by feature modules
export const onBridge = (type, fn) => { extra.set(type, fn); };
const windowsListeners = new Set();
export const onWindowsChange = (fn) => { windowsListeners.add(fn); };
export const sendBridge = (msg) => active && sendFeed('bridge', msg);

const sorted = (a) => [...a].sort();
function sameFolders(a, b) {
  if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
  const aa = sorted(a), bb = sorted(b);
  return aa.every((p, i) => p === bb[i]);
}
function expectedFor(ctx) { return expected.get(ctx) || null; }
function matchingWindow(ctx, scope, folders, since = 0, host = null) {
  let best = null;
  for (const w of windows) {
    if (!w || w.context !== ctx || w.workspaceFile !== scope || !sameFolders(w.folders, folders)) continue;
    if (host ? w.host !== host : since && !((w.seq || 0) > since)) continue;
    if (!best || (w.seq || 0) < (best.seq || 0)) best = w; // the iframe's first connection
  }
  return best;
}
// The agreed identity lookup: the native connection for the visible iframe of
// this context, or null while it is not online.
// The connection of a frame's own scope (whether or not it is visible).
export function connectionForScope(ctx, scope, folders, since = 0, host = null) {
  const w = scope ? matchingWindow(ctx, scope, sorted(folders || []), since, host) : null;
  return w ? { window: w.window, host: w.host || null } : null;
}
export function expectedWindowID(ctx) {
  const e = expectedFor(ctx);
  if (!e) return null;
  const w = matchingWindow(ctx, e.scope, e.folders, e.since, e.host);
  return w ? w.window : null;
}
// Pin each expectation to the extension host it adopted.
function pinHosts() {
  for (const [ctx, e] of expected) {
    if (e.host || !e.scope) continue;
    const w = matchingWindow(ctx, e.scope, e.folders, e.since);
    if (w?.host) e.host = w.host;
  }
}
// The editor tells the bridge which private scope its visible iframe owns.
// A first open calls expectWindowPending with the actual iframe's token before
// the URL request resolves; later operations for that same token bind only to
// the scope the server issues for it.
export function expectWindowPending(ctx, token, folders) {
  if (!ctx || typeof token !== 'string' || !token || !Array.isArray(folders) || !folders.length) return;
  const prev = expected.get(ctx);
  const changed = !prev || prev.token !== token || prev.scope !== null || !sameFolders(prev.folders, folders);
  if (prev && prev.token !== token) selections.delete(ctx);
  expected.set(ctx, { token, scope: null, since: 0, host: null, folders: sorted(folders) });
  flush();
  if (changed) handlers.onWindows?.();
}
// Clear only the expectation belonging to this actual frame token.
export function clearExpectedWindow(ctx, token) {
  const e = expected.get(ctx);
  if (!e || (token && e.token !== token)) return;
  expected.delete(ctx);
  selections.delete(ctx);
  flush();
  handlers.onWindows?.();
}
export function expectWindow(ctx, token, scope, folders, since = 0, host = null) {
  if (!ctx || typeof token !== 'string' || !token || typeof scope !== 'string' || !scope || !Array.isArray(folders) || !folders.length) {
    const had = expected.delete(ctx);
    selections.delete(ctx);
    if (had) handlers.onWindows?.();
  } else {
    const prev = expected.get(ctx);
    const same = prev && prev.token === token && prev.scope === scope;
    const next = { token, scope, since: Number(since) || 0, host: host || (same ? prev.host : null), folders: sorted(folders) };
    if (!next.host) { const w = matchingWindow(ctx, next.scope, next.folders, next.since); if (w?.host) next.host = w.host; }
    const changed = !prev || prev.token !== next.token || prev.scope !== next.scope || prev.since !== next.since || prev.host !== next.host || !sameFolders(prev.folders, next.folders);
    if (prev && (prev.token !== next.token || prev.scope !== next.scope || !sameFolders(prev.folders, next.folders))) selections.delete(ctx);
    expected.set(ctx, next);
    if (changed) handlers.onWindows?.();
  }
  flush();
}
function targetOf(ctx) {
  const e = expectedFor(ctx);
  return e ? { token: e.token, scope: e.scope, since: e.since, host: e.host, folders: [...e.folders], id: expectedWindowID(ctx) } : null;
}
function sameTarget(a, b) {
  if (!a || !b || a.token !== b.token) return false;
  if (a.id && b.id && a.id !== b.id) return false;
  // Before the URL reply, only this actual iframe's token is authoritative.
  // Native folders arrive with its server-issued scope, not from tab labels.
  return !(a.scope && b.scope) || a.scope === b.scope && sameFolders(a.folders, b.folders);
}
// resolveTarget freezes the first exact connection id for a queued scope. If
// that connection disappears, later connections with the same scope are NOT
// substituted.
function resolveTarget(ctx, target) {
  if (!target) return null;
  const w = matchingWindow(ctx, target.scope, target.folders, target.since, target.host);
  if (!w) return null;
  if (target.id && target.id !== w.window) return null;
  if (!target.id) target.id = w.window;
  return w;
}
function payload(msg, w) { return { ...msg, window: w.window, folders: w.folders }; }
function matchesExpected(m, ctx) {
  const id = expectedWindowID(ctx);
  if (!id || m.window !== id) return false;
  const e = expectedFor(ctx);
  return !!e && sameFolders(m.folders, e.folders);
}

// handlers: {onSend(msg), onCommand(msg), onContext(msg), onWindows(), needWindow(ctx), onDisconnect()}
export function connectBridge(wsId, h) {
  const own = ++generation;
  handlers = h;
  windows = []; expected.clear(); selections.clear(); lastSent = null; lastTarget = null;
  const retired = [...queue.values()].flat();
  queue.clear();
  for (const x of retired) x.done?.(false);
  if (!wsId) { active = false; bridgeWs = null; unsubscribeFeed('bridge'); return; }
  active = true;
  bridgeWs = wsId;
  const subHostID = (typeof activeHostID === 'function' ? activeHostID() : null) || activeClient()?.hostID || activeClient()?.host || null;
  const subMeta = { hostID: subHostID, wsId };
  subscribeFeed('bridge', wsId, {}, { client: activeClient(),
    onData: (m) => {
      if (own !== generation) return;
      if (!m || typeof m.type !== 'string') return;
      if (m.type === 'windows' && Array.isArray(m.windows)) {
        windows = m.windows.filter((w) => w && typeof w.context === 'string' && typeof w.window === 'string');
        pinHosts();
        flush();
        handlers.onWindows?.();
        for (const fn of windowsListeners) fn();
      } else if (m.type === 'selection') {
        if (typeof m.context !== 'string' || typeof m.text !== 'string' || !matchesExpected(m, m.context)) return;
        selections.set(m.context, m);
      } else if (m.type === 'code_context') {
        if (matchesExpected(m, m.context)) handlers.onContext?.(m);
      } else if (m.type === 'send') {
        if (matchesExpected(m, m.context)) handlers.onSend?.(m);
      } else if (m.type === 'command' && typeof m.id === 'string' && matchesExpected(m, m.context)) handlers.onCommand?.(m);
      else if (m.type === 'error') onError(m);
      else if (m.type === 'pickAgent' || m.type === 'agentText') {
        if (matchesExpected(m, m.context)) extra.get(m.type)?.(m, subMeta);
      } else extra.get(m.type)?.(m, subMeta);
    },
    onStale: (out) => { if (own === generation) resendLater(out); },
    onRejected: (out, why) => { if (own === generation && !passive.has(out)) toast('VS Code：操作没有送达：' + why, 'warn'); },
    onState: (state) => {
      if (own === generation && state === 'open') flush();
      if (own !== generation || !['retry', 'gone'].includes(state)) return;
      windows = [];
      handlers.onDisconnect?.();
      handlers.onWindows?.();
    },
  });
}
function onError(m) {
  // A failure is only this request's when it echoes the exact connection the
  // request was sent to. A delayed error from an older frame for the same
  // context+path must not consume, requeue, or reopen the newer target.
  const matches = lastSent && lastTarget && typeof m.context === 'string' && typeof m.path === 'string'
    && m.context === lastSent.msg.context && m.path === lastSent.msg.path
    && m.window === lastTarget.id && sameFolders(m.folders, lastTarget.folders);
  if (matches) {
    const { msg, background } = lastSent;
    const target = lastTarget;
    lastSent = null; lastTarget = null;
    if (m.error === '该上下文的 VS Code 还没打开') {
      if (background) { handlers.backgroundMiss?.(msg.context); return; }
      // Retry only while that exact connection is still the visible target.
      // A closed frame must not be reopened by an in-flight failure.
      if (expectedWindowID(msg.context) !== target.id) {
        toast('VS Code：' + (m.error || '操作失败'), 'warn');
        return;
      }
      enqueue(msg, undefined, target);
      handlers.needWindow?.(msg.context);
      return;
    }
  }
  toast('VS Code：' + (m.error || '操作失败'), 'warn');
}
// BG139-01: loomd refused an operation because the bridge subscription had
// ended before the page saw its end frame. It waits in the queue for the
// resubscribed bridge's window list and goes to the same connection again;
// when that connection is no longer the visible one, the user is told. A
// passive follow is superseded by the next one and is not kept.
function resendLater(out) {
  if (passive.has(out)) return;
  const lost = (ok) => { if (!ok) toast('VS Code：编辑器连接已变化，操作没有送达，请重试', 'warn'); };
  const { window: id, folders, ...msg } = out || {};
  const target = typeof msg.context === 'string' ? targetOf(msg.context) : null;
  if (!target || !id || (target.id && target.id !== id)) { lost(false); return; }
  target.id = id;
  enqueue(msg, lost, target);
}
function enqueue(msg, done, target = targetOf(msg.context)) {
  const list = queue.get(msg.context) || [];
  list.push({ msg, done, target });
  queue.set(msg.context, list);
}
function flush() {
  for (const [ctx, list] of [...queue]) {
    const want = targetOf(ctx);
    const pending = [];
    for (const x of list) {
      // A directory/scope change supersedes an older queued target. Never
      // relabel it onto the newly visible frame.
      if (!sameTarget(want, x.target)) { x.done?.(false); continue; }
      // This is the same actual iframe request whose URL was pending when the
      // operation was queued: adopt the scope the server issued for that token.
      if (x.target && !x.target.scope && want?.scope && want.token === x.target.token) {
        x.target.scope = want.scope;
        x.target.since = want.since;
        x.target.host = want.host;
        x.target.folders = [...want.folders];
      }
      const w = resolveTarget(ctx, x.target);
      if (feedIsOpen('bridge') && w) transmit(x.msg, x.done, x.target, w);
      else pending.push(x);
    }
    if (pending.length) queue.set(ctx, pending);
    else queue.delete(ctx);
  }
}
function transmit(msg, done, target, w = resolveTarget(msg.context, target)) {
  if (!w) { done?.(false); return false; }
  const out = payload(msg, w);
  // BG139-02: a screenshot (up to 28 MB) is its own request, never a frame in
  // the window socket's read loop that every feed's subscribe passes through.
  if (out.type === 'image') {
    api.codeImage({ ws: bridgeWs, ...out }).then(() => done?.(true), (e) => {
      toast('VS Code：' + (e?.message || '图片没有打开'), 'warn');
      done?.(false);
    });
    return true;
  }
  if (!sendFeed('bridge', out)) { done?.(false); return false; }
  lastSent = { msg: out, background: false };
  lastTarget = { token: target.token, scope: w.workspaceFile, folders: [...w.folders], id: w.window };
  done?.(true);
  return true;
}
export function sendToCode(msg, done) {
  if (!active) { done?.(false); return false; }
  const target = targetOf(msg.context);
  if (!target) { done?.(false); return false; }
  if (feedIsOpen('bridge') && target) {
    const w = resolveTarget(msg.context, target);
    if (w) return transmit(msg, done, target, w);
  }
  enqueue(msg, done, target);
  handlers.needWindow?.(msg.context);
  return true;
}
export function trySendToCode(msg) {
  const target = targetOf(msg.context);
  if (!feedIsOpen('bridge') || !target) return false;
  const w = resolveTarget(msg.context, target);
  if (!w) return false;
  const out = payload(msg, w);
  passive.add(out);
  if (!sendFeed('bridge', out)) return false;
  lastSent = { msg: out, background: true };
  lastTarget = { token: target.token, scope: w.workspaceFile, folders: [...w.folders], id: w.window };
  return true;
}
export const selectionFor = (ctx) => selections.get(ctx) || null;
export const windowOnline = (ctx) => expectedWindowID(ctx) !== null;
export const pendingFor = (ctx) => (queue.get(ctx) || []).length;
