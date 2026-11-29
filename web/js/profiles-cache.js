// The Agent CLI catalog the ＋ menu paints from.
//
// Reading /api/agents/profiles costs a round trip (and, before S1, a server
// catalog rebuild), and the menu used to wait for it on every open (W2). The
// last successful answer is kept in memory and in localStorage, so the menu
// paints on the first click and the network refresh only replaces it when the
// catalog actually changed. A first-ever open has no cache and shows a loading
// row instead of doing nothing.
//
import { apiFor, api } from './api.js';
import { app, hostFocused, hostIdentity } from './state.js';
import { activeHostID, SELF_HOST } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { bus } from './util.js';
// The persisted entry and the in-memory copy are keyed by the host the menu is
// for: one window shows every host, and a saved Mac host port that gets
// reallocated to another host must not show that other host's catalog on the
// first frame either (F11). In the Mac shell the key is the host-scoped slot
// (`loom.agent.profiles.<hostID>`, the name round 2 already used), and
// forgetting a host forgets it.
// The persisted entry is keyed by the host, not by the page origin: a saved
// Mac host port that gets reallocated to another host would otherwise show
// that other host's catalog on the first frame (F11). The identity is the one
// already present — the Mac shell's saved hostID, or the hostname loomd
// reports in /api/health. Without either, nothing is persisted (memory still
// works for this page).

const KEY = 'loom.agent.profiles';
const LEGACY_KEY = KEY; // round-1 key: origin-scoped, never read again
const memory = new Map(); // hostID -> catalog
const inflight = new Map(); // hostID -> the refresh in flight

function isCatalog(list) {
  return Array.isArray(list) && list.every((p) => p && typeof p === 'object' && typeof p.name === 'string');
}

// A plain browser page calls its daemon `self`, which says nothing about which
// machine answered on this origin; the hostname loomd reports in /api/health
// does (F11). Without it nothing is persisted (memory still works).
const storageKey = (hostID) => {
  if (hostID === SELF_HOST) return typeof app.pageHostName === 'string' && app.pageHostName ? `${KEY}.${app.pageHostName}` : null;
  try { return storageSlot(KEY, hostID); } catch { return null; }
};

// The last known catalog of the host, or null when this page has never seen
// one. An empty array is a real answer (no CLI installed yet) and paints as such.
export function cachedProfiles(hostID = activeHostID()) {
  const mem = memory.get(hostID);
  if (mem && mem.length) return mem;
  const key = storageKey(hostID);
  if (!key) return null;
  try {
    const raw = localStorage.getItem(key);
    if (!raw) return null;
    const list = JSON.parse(raw);
    return isCatalog(list) ? list : null;
  } catch {
    return null;
  }
}

export function rememberProfiles(list, hostID = activeHostID()) {
  if (!isCatalog(list)) return;
  const changed = JSON.stringify(memory.get(hostID)) !== JSON.stringify(list);
  memory.set(hostID, list);
  if (hostFocused(hostID)) app.profiles = list;
  if (changed) bus.emit('profiles');
  try {
    localStorage.removeItem(LEGACY_KEY);
    const key = storageKey(hostID);
    if (key) localStorage.setItem(key, JSON.stringify(list));
  } catch { /* private mode/quota */ }
}

// One refresh per host shared by every menu opened while it is in flight. A
// request that never settles (the page's GETs have no timeout yet) must not
// poison later opens: after the guard it is no longer joined, and the next open
// starts a fresh read.
const REFRESH_GUARD_MS = 20000;
export function refreshProfiles(hostID = activeHostID(), { rescan = false } = {}) {
  if (typeof hostID === 'object') { rescan = !!hostID.rescan; hostID = activeHostID(); }
  if (rescan) return apiFor(hostID).profiles({ rescan: true }).then((list) => { rememberProfiles(list, hostID); return list; });
  const running = inflight.get(hostID);
  if (running) return running;
  const p = apiFor(hostID).profiles().then((list) => { rememberProfiles(list, hostID); return list; });
  const guard = setTimeout(() => { if (inflight.get(hostID) === p) inflight.delete(hostID); }, REFRESH_GUARD_MS);
  const done = () => {
    clearTimeout(guard);
    if (inflight.get(hostID) === p) inflight.delete(hostID);
  };
  p.then(done, done);
  inflight.set(hostID, p);
  return p;
}
