// Mac shell layout mirror. The page's canonical per-origin storage stays
// localStorage; the shell also keeps a host-id-scoped snapshot in
// Application Support so a changed tunnel port (and therefore a changed
// origin) restores the same host's layout. Only main-frame pages can use the
// bridge (LoomWindow checks frame/origin/port and the host id again).
//
// A tunnel port can later be reused by a different host, so the origin itself
// is not a host identity. A layout-only owner mark keeps canonical
// `loom.ws.<hostID>.*` records from leaking between hosts that share an origin;
// the previous owner's records are stashed under its stable host id. Settings,
// cookies, other hosts' records and every non-layout key are never touched.
//
// Ownership transfer is ordered and fail-closed: archive the old owner first,
// clear only after the archive persisted, then write the new owner. Any failure
// keeps the old owner and all original records intact (or safely stashed) and
// marks the transition blocked so this page will neither read nor overwrite
// canonical layout until a retry succeeds.
import { post, shellHas, SHELL_CAP } from './bridge.js';
import {
  makeNativeLayout,
  UI_VERSION, nativeLayoutVersion, nativeRecordWins, parseNativeLayout,
} from './layout-model.js';
import {
  HOST_CATALOG_PREFIX, LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT, LAYOUT_OWNER_KEY, LAYOUT_SAVED_AT, LAYOUT_WS,
  FORGET_PER_HOST, FORGET_PER_WORKSPACE, OTHER_PER_HOST, OTHER_PER_WORKSPACE, parseSlot, storageSlot,
} from './host-storage.js';
import { mirrorWrite } from './page-state.js';

export { LAYOUT_OWNER_KEY };
export const LAYOUT_STASH_PREFIX = 'loom.layout.stash.';
const PAGE_STATE_STASH_PREFIX = 'loom.pageState.stash.';
const PAGE_STATE_META_KEY = 'loom.pageState.meta';
// Same key hosts.js uses for rememberFocus/lastFocus; a window-wide record.
const FOCUS_KEY = 'loom.focus';

const shell = () => typeof window !== 'undefined' && !!window.webkit?.messageHandlers?.loom;
const hostID = () => (typeof window !== 'undefined' && typeof window.loomNative?.hostID === 'string' ? window.loomNative.hostID : null);
const storage = () => { try { return window.localStorage; } catch { return null; } };
const validHost = (h) => typeof h === 'string' && /^[A-Za-z0-9-]{1,64}$/.test(h);
const isReadOnlyStatus = (status) => status === 'newer' || status === 'unreadable';
const numberAt = (store, key) => {
  try { const n = Number(store?.getItem(key)); return Number.isFinite(n) ? n : 0; } catch { return 0; }
};
const parseJSON = (text) => { try { return JSON.parse(text); } catch { return null; } };
const isPlainObject = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
// A local record a newer Argo wrote is never replaced by a copy (D68).
const newerRecord = (text) => { const v = parseJSON(text)?.editorState; return Number.isInteger(v) && v > UI_VERSION; };
const readStrict = (store, key) => { try { return { ok: true, value: store.getItem(key) }; } catch { return { ok: false, value: null }; } };
const writeItem = (store, key, value) => { try { store.setItem(key, value); return true; } catch { return false; } };
const removeItem = (store, key) => { try { store.removeItem(key); return true; } catch { return false; } };

let transitionBlock = null;
export const layoutTransitionState = () => transitionBlock;
// The shell's copy was written by a newer Argo (bootstrap `hostLayoutStatus:
// 'newer'`): this page neither reads it nor sends saves that would replace it.
const nativeReadOnly = new Set();
export const nativeLayoutReadOnly = (host = hostID()) => nativeReadOnly.has(host);

function eachKey(store, fn) {
  const keys = [];
  try { for (let i = 0; i < store.length; i++) { const k = store.key(i); if (k) keys.push(k); } } catch { return false; }
  for (const key of keys) fn(key);
  return true;
}

function blocked(code, message) {
  transitionBlock = { code, message };
  return { applied: 0, skipped: 0, blocked: true, code, error: message };
}

const wsKey = (host, id) => storageSlot(LAYOUT_WS, host, id);
const savedAtKey = (host, id) => storageSlot(LAYOUT_SAVED_AT, host, id);
const lastKey = (host) => storageSlot(LAYOUT_LAST_WS, host);
const lastAtKey = (host) => storageSlot(LAYOUT_LAST_WS_SAVED_AT, host);

// The canonical layout of one host: `loom.ws.<host>.*`, its timestamps and its
// last workspace. Other hosts' records in the same origin are not part of it.
function canonicalLayout(store, host) {
  const workspaces = {};
  let maxAt = 0, readFailed = false;
  const enumerated = eachKey(store, (key) => {
    const hit = parseSlot(key, LAYOUT_WS);
    if (!hit || hit.hostID !== host) return;
    const raw = readStrict(store, key);
    if (!raw.ok) { readFailed = true; return; }
    const ui = parseJSON(raw.value);
    if (!isPlainObject(ui)) return;
    const savedAt = Math.max(0, Math.trunc(numberAt(store, savedAtKey(host, hit.id))));
    workspaces[hit.id] = { ui, savedAt };
    maxAt = Math.max(maxAt, savedAt);
  });
  const lastRaw = readStrict(store, lastKey(host));
  if (!lastRaw.ok) readFailed = true;
  let lastWs = parseJSON(lastRaw.value);
  if (typeof lastWs !== 'string' || !lastWs) lastWs = null;
  return { workspaces, lastWs, at: Math.max(maxAt, numberAt(store, lastAtKey(host))), ok: enumerated && !readFailed };
}

function clearCanonicalLayout(store, host) {
  const doomed = [];
  const enumerated = eachKey(store, (key) => {
    const ws = parseSlot(key, LAYOUT_WS) || parseSlot(key, LAYOUT_SAVED_AT);
    if ((ws && ws.hostID === host) || key === lastKey(host) || key === lastAtKey(host)) doomed.push(key);
  });
  if (!enumerated) return false;
  let ok = true;
  for (const key of doomed) if (!removeItem(store, key)) ok = false;
  return ok;
}

// F9: the shell removed a saved host from its list. Everything this origin
// keeps for that host goes: layouts and drafts, closed/restore records, the
// per-host recents/notices/context MRU and the cached catalog. Keys of another
// host with the same workspace ids stay (every key carries its host id), and
// window-wide settings (`loom.settings`, …) are never touched.
//
// Called only when the shell's own saved-host list says the host is gone (see
// hosts.js `forget(..., {snapshot:true})`), never for a router list that is
// briefly missing an entry.
export function forgetHostStorage(host, store = storage()) {
  if (!store || !validHost(host)) return false;
  const doomed = new Set();
  const perWorkspace = [LAYOUT_WS, LAYOUT_SAVED_AT, ...OTHER_PER_WORKSPACE, ...FORGET_PER_WORKSPACE];
  const encodedHost = encodeURIComponent(host);
  const legacyQuickPrefix = `loom.quickOpen.recent.${host}|`;
  const chatScopePrefix = `argo.chat:${encodedHost}:`;
  const layoutOfferedPrefix = `loom.layout.offered.${encodedHost}.`;
  const enumerated = eachKey(store, (key) => {
    if (key.startsWith(legacyQuickPrefix) || key.startsWith(chatScopePrefix) || key.startsWith(layoutOfferedPrefix)) { doomed.add(key); return; }
    for (const prefix of perWorkspace) {
      const hit = parseSlot(key, prefix);
      if (hit && hit.hostID === host) { doomed.add(key); return; }
    }
  });
  if (!enumerated) return false;
  try {
    for (const single of [LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT, ...OTHER_PER_HOST, ...FORGET_PER_HOST, HOST_CATALOG_PREFIX]) {
      doomed.add(storageSlot(single, host));
    }
    doomed.add(`loom.boot.${host}`);
    doomed.add(`loom.drafts:${encodedHost}`);
    doomed.add(`loom.drafts:${encodeURIComponent(`${host}:chat`)}`);
    doomed.add(`loom.discuss:${encodedHost}`);
    doomed.add(`loom.recallPins:${encodedHost}`);
    doomed.add(`loom.sentHistory:${encodedHost}`);
    doomed.add(`loom.leave.prefs:${encodedHost}`);
    doomed.add(`loom.leave.active:${encodedHost}`);
    // The layout and page-state stashes of this host (owner-transition archives).
    doomed.add(LAYOUT_STASH_PREFIX + host);
    doomed.add(PAGE_STATE_STASH_PREFIX + host);
    // This host owned the origin's canonical layout: the next hydration may
    // claim it again instead of staying pinned to a host that no longer exists.
    if (store.getItem(LAYOUT_OWNER_KEY) === host) doomed.add(LAYOUT_OWNER_KEY);
    if (parseJSON(store.getItem(PAGE_STATE_META_KEY))?.host === host) doomed.add(PAGE_STATE_META_KEY);
    // The last-focused host (hosts.js writes `{hostID, wsID}` here). It is a
    // window-wide key, so it is removed only when it names this host (R7).
    const focus = parseJSON(store.getItem(FOCUS_KEY));
    if (focus && focus.hostID === host) doomed.add(FOCUS_KEY);
  } catch { return false; }
  const isLiveStore = store === storage();
  let ok = true;
  for (const key of doomed) {
    const existed = isLiveStore && readStrict(store, key).value !== null;
    if (!removeItem(store, key)) ok = false;
    else if (existed) mirrorWrite(key, null);
  }
  return ok;
}

// Keep the previous owner's latest local records before another host claims
// this origin. Nothing is cleared unless this returns true.
function archiveOwner(store, owner) {
  if (!validHost(owner)) return false;
  const current = canonicalLayout(store, owner);
  if (!current.ok) return false;
  if (!Object.keys(current.workspaces).length && !current.lastWs) return true;
  const oldRaw = readStrict(store, LAYOUT_STASH_PREFIX + owner);
  if (!oldRaw.ok) return false;
  const oldParsed = parseJSON(oldRaw.value);
  // A stash a newer Argo wrote is not merged into (that would replace it).
  if (nativeLayoutVersion(oldParsed) === 'newer') return false;
  const old = parseNativeLayout(oldParsed, owner);
  const workspaces = {};
  if (old) for (const [id, rec] of Object.entries(old.workspaces)) workspaces[id] = rec;
  for (const [id, rec] of Object.entries(current.workspaces)) {
    const prev = workspaces[id];
    if (!prev || rec.savedAt > prev.savedAt) workspaces[id] = rec;
  }
  const lastWs = old && old.savedAt > current.at ? old.lastWs : current.lastWs;
  const savedAt = Math.max(current.at, old?.savedAt || 0);
  const snapshot = makeNativeLayout({ hostID: owner, lastWs, workspaces, savedAt });
  if (!snapshot) return false;
  return writeItem(store, LAYOUT_STASH_PREFIX + owner, JSON.stringify(snapshot));
}

function restoreStash(store, host) {
  const stashRaw = readStrict(store, LAYOUT_STASH_PREFIX + host);
  if (!stashRaw.ok) return { applied: 0, skipped: 0, writeFailed: true };
  const snap = parseNativeLayout(parseJSON(stashRaw.value), host);
  if (!snap) return { applied: 0, skipped: 0, writeFailed: false };
  return applySnapshot(store, host, snap);
}

// One host's mirror from the shell into its own `loom.ws.<host>.*` records: a
// record is written only when the mirror's is newer than what is already there,
// and the host's last workspace likewise. Another host's records are never read.
function applySnapshot(store, host, snap) {
  let applied = 0, skipped = 0, writeFailed = false;
  for (const [ws, rec] of Object.entries(snap.workspaces)) {
    const key = wsKey(host, ws);
    const local = readStrict(store, key);
    if (!local.ok) { skipped += 1; writeFailed = true; continue; }
    if (newerRecord(local.value) || !nativeRecordWins(local.value, numberAt(store, savedAtKey(host, ws)), rec)) { skipped += 1; continue; }
    if (writeItem(store, key, JSON.stringify(rec.ui)) && writeItem(store, savedAtKey(host, ws), String(rec.savedAt))) applied += 1;
    else { skipped += 1; writeFailed = true; }
  }
  if (snap.lastWs) {
    const last = readStrict(store, lastKey(host));
    if (!last.ok) writeFailed = true;
    else if (!last.value || snap.savedAt > numberAt(store, lastAtKey(host))) {
      if (!writeItem(store, lastKey(host), JSON.stringify(snap.lastWs)) || !writeItem(store, lastAtKey(host), String(snap.savedAt))) writeFailed = true;
    }
  }
  return { applied, skipped, writeFailed };
}

// Seed localStorage from the snapshot the shell injected before page scripts.
// The stable host id, not the origin, owns the canonical layout. First use on
// an unowned legacy origin keeps what is there. A different owner's records
// are archived and removed only after the archive write succeeds; failure
// leaves the old owner in place and blocks this page from touching them.
export function hydrateNativeLayout(win = typeof window !== 'undefined' ? window : null) {
  if (!win) return { applied: 0, skipped: 0 };
  const expected = typeof win.loomNative?.hostID === 'string' ? win.loomNative.hostID : null;
  if (!validHost(expected)) return { applied: 0, skipped: 0 };
  const native = win.loomNative;
  // A2 shells inject one hostLayout. Use it only when the newer hostLayouts
  // field is absent and its identity matches the bootstrap host. An explicit
  // but invalid new payload must not revive the legacy copy. Both formats
  // still pass through the same version, owner and snapshot guards below.
  const mirrors = Object.hasOwn(native, 'hostLayouts')
    ? (native.hostLayouts && typeof native.hostLayouts === 'object' && !Array.isArray(native.hostLayouts) ? native.hostLayouts : {})
    : (typeof native.hostLayout?.hostID === 'string' && native.hostLayout.hostID.toLowerCase() === expected.toLowerCase()
      ? { [expected]: native.hostLayout } : {});
  nativeReadOnly.clear();
  const statuses = win.loomNative?.hostLayoutStatuses;
  if (statuses && typeof statuses === 'object') {
    for (const [host, status] of Object.entries(statuses)) {
      if (validHost(host) && isReadOnlyStatus(status)) nativeReadOnly.add(host);
    }
  }
  if (isReadOnlyStatus(win.loomNative?.hostLayoutStatus)) nativeReadOnly.add(expected);
  for (const [host, raw] of Object.entries(mirrors)) {
    if (validHost(host) && nativeLayoutVersion(raw) === 'newer') nativeReadOnly.add(host);
  }
  const store = (() => { try { return win.localStorage; } catch { return null; } })();
  if (!store) return blocked('storage-unavailable', '无法访问浏览器布局存储。原布局没有被读取或覆盖；恢复存储后重试。');
  const ownerRaw = readStrict(store, LAYOUT_OWNER_KEY);
  if (!ownerRaw.ok) return blocked('storage-read-failed', '无法读取当前 origin 的布局归属。原布局没有被读取或覆盖；恢复存储后重试。');
  const owner = ownerRaw.value;
  if (owner && owner !== expected) {
    if (!archiveOwner(store, owner)) {
      return blocked('archive-failed', '无法为之前的远程备份布局（浏览器存储空间不足或被禁用，或备份由更新版本的 Argo 写入）。原布局没有改动，本页不会读取或覆盖它。');
    }
    if (!clearCanonicalLayout(store, owner)) {
      return blocked('clear-failed', '原布局已备份，但无法清理当前 origin 的旧布局记录。原布局没有丢失，本页不会继续。');
    }
  }
  if (owner !== expected) {
    if (!writeItem(store, LAYOUT_OWNER_KEY, expected)) {
      return blocked('owner-failed', '无法记录当前 origin 的布局归属（浏览器存储不可用）。原布局没有丢失，本页不会继续。');
    }
  }
  transitionBlock = null;
  const restored = restoreStash(store, expected);
  let applied = restored.applied, skipped = restored.skipped;
  let writeFailed = restored.writeFailed;
  // Every host the shell has a mirror for: the page host's own (this origin's
  // owner) and the other hosts' the unified window shows. Their records are
  // host-scoped keys, so one host's mirror cannot reach another's records.
  for (const [mirrorHost, raw] of Object.entries(mirrors)) {
    if (!validHost(mirrorHost) || nativeLayoutReadOnly(mirrorHost)) continue;
    const snap = parseNativeLayout(raw, mirrorHost);
    if (!snap) continue;
    const r = applySnapshot(store, mirrorHost, snap);
    applied += r.applied; skipped += r.skipped; writeFailed = writeFailed || r.writeFailed;
  }
  if (writeFailed) {
    const message = '布局副本已保留，但写入本地布局存储失败；本次不会覆盖原记录。';
    transitionBlock = { code: 'write-failed', message };
    return { applied, skipped, blocked: true, code: 'write-failed', error: message };
  }
  return { applied, skipped };
}

// Publish the layout of one host the shell knows. The page host's records must
// belong to the host that owns this origin; otherwise nothing is published (a
// reused origin must never relabel another host's layout). The other hosts of
// the unified window have only host-scoped records here, which cannot be anyone
// else's, so they need no owner check. The shell accepts a layout only for a
// host it has saved.
//
// A shell with `layout.patch` merges what it is sent into that host's snapshot,
// so after one seed per host and page session only the saved workspace's record
// goes out: the cost of a save no longer grows with the number of workspaces
// (every click on the sidebar and every sash drag saves). The seed carries every
// record this origin holds for the host, merged and never replacing, so the
// shell's copy is brought up to date once; a shell that rejects a save
// (`layoutError`, which names no host) has every host seeded again. A shell
// without the capability replaces its snapshot with whatever it receives, so it
// always gets the complete set.
const seeded = new Set(); // hosts seeded in this page session
export const reseedNativeLayout = () => { seeded.clear(); };

export function publishNativeLayout({ hostID: layoutHost = hostID(), wsId, ui, savedAt = Date.now() }) {
  if (!shell()) return false;
  const host = layoutHost;
  if (transitionBlock || nativeLayoutReadOnly(host)) return false;
  if (!validHost(hostID()) || !validHost(host)) return false;
  const store = storage();
  if (!store) return false;
  if (host === hostID()) {
    const ownerRaw = readStrict(store, LAYOUT_OWNER_KEY);
    if (!ownerRaw.ok || ownerRaw.value !== host) return false;
  }
  const lastRaw = readStrict(store, lastKey(host));
  if (!lastRaw.ok) return false;
  const lastWs = parseJSON(lastRaw.value);
  const merging = shellHas(SHELL_CAP.layoutPatch);
  if (merging && seeded.has(host)) {
    const snapshot = makeNativeLayout({ hostID: host, lastWs, workspaces: { [wsId]: { ui, savedAt } }, savedAt });
    if (!snapshot || !snapshot.workspaces[wsId]) return false;
    return post({ type: 'layoutSave', hostID: host, snapshot, merge: true });
  }
  const workspaces = {};
  let readFailed = false;
  const enumerated = eachKey(store, (key) => {
    const hit = parseSlot(key, LAYOUT_WS);
    if (!hit || hit.hostID !== host) return;
    if (hit.id === wsId) {
      if (isPlainObject(ui)) workspaces[hit.id] = { ui, savedAt };
      return;
    }
    const raw = readStrict(store, key);
    if (!raw.ok) { readFailed = true; return; }
    const parsed = parseJSON(raw.value);
    if (isPlainObject(parsed)) workspaces[hit.id] = { ui: parsed, savedAt: numberAt(store, savedAtKey(host, hit.id)) };
  });
  if (!enumerated || readFailed) return false;
  // The current workspace may not be in localStorage yet (first save on this
  // origin): include it explicitly.
  if (!Object.hasOwn(workspaces, wsId) && isPlainObject(ui)) {
    workspaces[wsId] = { ui, savedAt };
  }
  const snapshot = makeNativeLayout({ hostID: host, lastWs, workspaces, savedAt });
  if (!snapshot) return false;
  const sent = post({ type: 'layoutSave', hostID: host, snapshot, ...(merging ? { merge: true } : {}) });
  if (sent && merging) seeded.add(host);
  return sent;
}
