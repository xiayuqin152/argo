// Settings › Agent 「防止 Mac 休眠」. The shell owns auto/on/off and pushes
// {mode, active}; this page only reports the online/working facts it already
// has for every host. A plain browser has neither the row nor bridge traffic.
import { h, bus } from './util.js';
import { post, inNativeShell, shellHas, SHELL_CAP } from './bridge.js';
import { app } from './state.js';
import { hostViews, catalogOf } from './hosts.js';
import { activeHostID, clientFor } from './host-client.js';
import { agentEventsFeed } from './agents-feed.js';
import { createKeepAwakePublisher, keepAwakePageState, keepAwakeState, keepAwakeHint } from './keep-awake-model.js';
import { deviceControlState, nextBrowserControlExpiry, expireBrowserControl } from './control-activity.js';

const LABEL = '防止 Mac 休眠';
export const keepAwakeAvailable = () => inNativeShell() && shellHas(SHELL_CAP.keepAwake);

export function setKeepAwakeMode(mode) {
  if (!keepAwakeAvailable() || !['auto', 'on', 'off'].includes(mode)) return false;
  return post({ type: 'keepAwake', mode });
}

export function onKeepAwake(fn) {
  window.addEventListener('loom:native', (event) => { if (event.detail?.type === 'keepAwake') fn(); });
}

// A native push while Settings is open swaps only this row, preserving other
// fields and the pressed mode button's focus.
export function refreshKeepAwakeRow(root = document) {
  const old = root.querySelector('[data-row="keepAwake"]');
  const next = old && keepAwakeRow();
  if (!next) return false;
  const focusedKey = old.contains(document.activeElement) ? document.activeElement.dataset.key : '';
  old.replaceWith(next);
  if (focusedKey) next.querySelector(`[data-key="${focusedKey}"]`)?.focus();
  return true;
}

export function keepAwakeRow() {
  const state = keepAwakeState();
  if (!state || !keepAwakeAvailable()) return null;
  return h('div.set-row', { dataset: { row: 'keepAwake' } },
    h('div.lbl', LABEL, h('small', keepAwakeHint(state))),
    h('div.seg', { role: 'group', 'aria-label': LABEL, dataset: { key: 'keepAwake' } },
      [['auto', 'Agent 运行时（自动）'], ['on', '始终'], ['off', '关闭']].map(([mode, text]) =>
        h('button', { type: 'button', 'aria-pressed': state.mode === mode ? 'true' : 'false',
          dataset: { key: `keepAwake:${mode}` }, onclick: () => setKeepAwakeMode(mode) }, text))));
}

// Existing Agent/host events are the only triggers. The focused host uses
// agents.js's original feed. Every other online host keeps one event-driven
// feed in auto mode, so a cached working card cannot go stale after a host
// switch. First snapshots gate each background workspace's participation.
export function initKeepAwake({ refreshWs, queueAgentEvent, invalidateListing = () => {} }) {
  const nativeKeepAwake = keepAwakeAvailable();
  const feeds = new Map();      // background hostID -> agentEventsFeed
  const fresh = new Map();      // background hostID -> Set(wsID with a fresh read)
  let floatingHost = null;
  let floatingWs = null;
  const listsFor = (hostID) => {
    const scoped = app.agentsByWs.bound(hostID);
    if (hostID === activeHostID()) return scoped.values();
    const readable = fresh.get(hostID);
    if (!readable) return [];
    return [...scoped].filter(([wsID]) => readable.has(wsID)).map(([, list]) => list);
  };
  const rawPublish = nativeKeepAwake ? createKeepAwakePublisher(
    () => keepAwakePageState(hostViews(), listsFor, deviceControlState()),
    (message) => post(message)) : () => {};
  const publish = () => { if (nativeKeepAwake) rawPublish(); };
  let controlExpiry = 0;
  const publishControl = () => {
    if (!nativeKeepAwake) return;
    publish();
    clearTimeout(controlExpiry);
    const next = nextBrowserControlExpiry();
    if (next) controlExpiry = setTimeout(expireBrowserControl, Math.max(0, next - Date.now()) + 20);
  };
  if (nativeKeepAwake) bus.on('device-control', publishControl);
  const syncFeeds = () => {
    const auto = nativeKeepAwake && (keepAwakeState()?.mode || 'auto') === 'auto';
    const wanted = new Set(auto ? hostViews().filter((h) => h.online && h.id !== activeHostID()).map((h) => h.id) : []);
    if (floatingHost && floatingHost !== activeHostID() && hostViews().some((h) => h.id === floatingHost && h.online)) {
      wanted.add(floatingHost);
    }
    for (const [hostID, feed] of [...feeds]) {
      if (wanted.has(hostID)) continue;
      feeds.delete(hostID);
      fresh.delete(hostID);
      feed.close();
    }
    for (const hostID of wanted) {
      if (feeds.has(hostID)) {
        feeds.get(hostID).sync();
        continue;
      }
      fresh.set(hostID, new Set());
      const feed = agentEventsFeed({
        client: clientFor(hostID), core: false,
        workspaces: () => {
          const list = (catalogOf(hostID)?.workspaces || []).map((w) => w.id);
          return floatingHost === hostID && floatingWs && !list.includes(floatingWs) ? [...list, floatingWs] : list;
        },
        read: (wsID) => { void refreshWs(wsID, undefined, hostID).then((ok) => {
          if (!ok || feeds.get(hostID) !== feed) return;
          fresh.get(hostID)?.add(wsID);
          publish();
        }); },
        onEvent: (m) => {
          queueAgentEvent(hostID, m.ws, m);
          if (floatingHost === hostID) bus.emit('agent-event', { ...(m || {}), hostID });
        },
        onTerminalState: (m) => {
          if (floatingHost === hostID) bus.emit('terminal-state', { ...(m || {}), hostID });
        },
      });
      feeds.set(hostID, feed);
      feed.sync();
    }
  };
  bus.on('floating-terminal', (st) => {
    floatingHost = st?.hostID || null;
    floatingWs = st?.ws || null;
    syncFeeds();
  });
  for (const event of ['agents', 'agents-host']) bus.on(event, publish);
  for (const event of ['hosts', 'host']) bus.on(event, () => { syncFeeds(); publish(); });
  bus.on('hosts-removed', (ids = []) => {
    if (Array.isArray(ids) && ids.includes(floatingHost)) {
      floatingHost = null;
      floatingWs = null;
    }
    syncFeeds();
    publish();
  });
  bus.on('hosts-catalog', () => {
    for (const [hostID, feed] of feeds) {
      const catalog = catalogOf(hostID);
      if (catalog) {
        const ids = new Set(catalog.workspaces.map((w) => w.id));
        for (const wsID of fresh.get(hostID) || []) {
          if (!ids.has(wsID)) {
            fresh.get(hostID)?.delete(wsID);
            app.agentsByWs.bound(hostID).delete(wsID);
            // The validator only matches a representation still held locally;
            // dropping the cache must drop its etag or the next read would
            // send If-None-Match for a body this host no longer has.
            invalidateListing(hostID, wsID);
          }
        }
      }
      feed.sync();
    }
    publish();
  });
  onKeepAwake(() => { bus.emit('keep-awake'); syncFeeds(); publish(); });
  if (keepAwakeState()) bus.emit('keep-awake');
  syncFeeds();
  publishControl();
}
