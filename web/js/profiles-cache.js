// The Agent CLI catalog the ＋ menu paints from.
//
// Reading /api/agents/profiles costs a round trip (and, before S1, a server
// catalog rebuild), and the menu used to wait for it on every open (W2). The
// last successful answer is kept in memory and in localStorage, so the menu
// paints on the first click and the network refresh only replaces it when the
// catalog actually changed. A first-ever open has no cache and shows a loading
// row instead of doing nothing.
//
import { apiFor } from './api.js';
import { app, hostFocused } from './state.js';
import { activeHostID, SELF_HOST } from './host-client.js';
import { storageSlot } from './host-storage.js';
import { bus } from './util.js';

const KEY = 'loom.agent.profiles';
const edits = new Map(); // hostID -> pending edits across all dialogs
const memory = new Map(); // hostID -> catalog
const inflight = new Map(); // hostID -> { promise, rescan }

export function forgetProfiles(hostID) {
  edits.delete(hostID);
  inflight.delete(hostID);
  memory.delete(hostID);
  const key = storageKey(hostID);
  if (key) try { localStorage.removeItem(key); } catch { /* storage disabled */ }
}
bus.on('hosts-removed', ids => ids.forEach(forgetProfiles));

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
  if (mem) return mem;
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
  inflight.delete(hostID);
  const encoded = JSON.stringify(list);
  const changed = encoded !== JSON.stringify(memory.get(hostID));
  memory.set(hostID, list);
  if (hostFocused(hostID)) {
    app.profiles = list;
    if (changed) bus.emit('profiles');
  }
  if (!changed) return;
  try {
    localStorage.removeItem(KEY); // old, unscoped entry
    const key = storageKey(hostID);
    if (key) localStorage.setItem(key, encoded);
  } catch { /* private mode/quota */ }
}

// Every edit returns the entire catalog, so a manual addition and a change
// from Settings must commit in order. Forgetting a host drops its queue too.
export function editProfile(hostID, body) {
  const queue = edits.get(hostID) || {};
  edits.set(hostID, queue);
  const write = async () => {
    if (edits.get(hostID) !== queue) throw new Error('主机已移除，未保存 CLI 设置');
    const list = await apiFor(hostID).editProfile(body);
    if (edits.get(hostID) === queue) rememberProfiles(list, hostID);
    return list;
  };
  const next = queue.tail ? queue.tail.then(write, write) : write();
  queue.tail = next;
  const done = () => { if (edits.get(hostID)?.tail === next) edits.delete(hostID); };
  next.then(done, done);
  return next;
}

// A rescan supersedes an ordinary request. All its callers, including a form
// still waiting for the first read, receive the newer catalog. The API layer
// owns request deadlines. A completed edit also supersedes pending reads.
export function refreshProfiles(hostID = activeHostID(), { rescan = false } = {}) {
  const running = inflight.get(hostID);
  if (running && (!rescan || running.rescan)) return running.promise;
  const read = apiFor(hostID).profiles({ rescan });
  const settle = (list, error) => {
    const latest = inflight.get(hostID);
    if (latest?.promise !== promise) return latest?.promise || memory.get(hostID) || [];
    if (error || !isCatalog(list)) {
      inflight.delete(hostID);
      throw error || new Error('Agent CLI 列表格式错误');
    }
    rememberProfiles(list, hostID);
    return list;
  };
  const promise = read.then(list => settle(list), error => settle(null, error));
  inflight.set(hostID, { promise, rescan });
  return promise;
}
