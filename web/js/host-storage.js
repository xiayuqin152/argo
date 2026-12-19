// Host-scoped localStorage keys (U133/D41 P0).
//
// One origin can show several hosts, and two hosts may return the same
// workspace id, so every key that describes a host's data carries the host id:
//   per workspace  <prefix>.<hostID>.<wsID>   loom.ws, loom.layout.savedAt, loom.closed, loom.restore
//   per host       <key>.<hostID>             loom.lastWs, loom.sidebar.*, loom.*.recent, …
// Window-wide settings (loom.settings) stay unscoped.
//
// The pre-scoping keys are moved exactly once by migrateLegacyStorage and then
// never read again (U082): after the marker is written no code path looks at an
// unscoped key.
import { activeHostID, hostOf, isHostID, pageHostID } from './host-client.js';

export const LAYOUT_OWNER_KEY = 'loom.layout.owner';
export const LAYOUT_WS = 'loom.ws';
export const LAYOUT_SAVED_AT = 'loom.layout.savedAt';
export const LAYOUT_LAST_WS = 'loom.lastWs';
export const LAYOUT_LAST_WS_SAVED_AT = 'loom.layout.lastWs.savedAt';
export const HOST_SCOPE_MARKER = 'loom.hostScope';

const WS_ID = /^[A-Za-z0-9_-]{1,200}$/;
// Layout records follow the origin's recorded owner; other state follows
// its page-state owner, so a reused origin never relabels foreign values.
const LAYOUT_PER_WORKSPACE = [LAYOUT_WS, LAYOUT_SAVED_AT];
const LAYOUT_PER_HOST = [LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT];
export const OTHER_PER_WORKSPACE = ['loom.closed', 'loom.restore'];
export const OTHER_PER_HOST = [
  'loom.sidebar.projects.collapsed', 'loom.sidebar.workspaces.collapsed',
  'loom.review.last', 'loom.review.cli', 'loom.agent.recent', 'loom.fork.recent', 'loom.race.recent',
  'loom.automation.notices', 'loom.scheduled.notices', 'loom.ctxMru', 'loom.selfNotes',
];
// Per-host keys that exist only in scoped form and are never migrated: the
// unscoped round-1 Agent catalog belonged to whatever host had this origin (F11),
// so it is dropped by profiles-cache.js, not moved to the page's host. Removing
// a host removes these too.
export const FORGET_PER_HOST = [
  'loom.agent.profiles', 'loom.sidebar.repoHint.off', 'loom.board.mergeInto', 'loom.digestHintDay',
  'loom.fork.asked', 'loom.task.recentBases', 'loom.race.recentChecks', 'loom.quickCommands.recent',
];
export const FORGET_PER_WORKSPACE = ['loom.quickOpen.recent'];
// F9: everything the page keeps for a removed host (the shell's list is the
// authority). `loom.hostCatalog` joins the per-host list here.
export const HOST_CATALOG_PREFIX = 'loom.hostCatalog';

export function storageSlot(prefix, hostID, id = '') {
  const host = hostOf(hostID);
  return id === '' ? `${prefix}.${host}` : `${prefix}.${host}.${id}`;
}
export const activeSlot = (prefix, id = '') => storageSlot(prefix, activeHostID(), id);

// `{hostID, id}` of a per-workspace key, or null when the key is not one.
export function parseSlot(key, prefix) {
  if (typeof key !== 'string' || !key.startsWith(prefix + '.')) return null;
  const rest = key.slice(prefix.length + 1);
  const dot = rest.indexOf('.');
  if (dot <= 0) return null;
  const hostID = rest.slice(0, dot), id = rest.slice(dot + 1);
  return isHostID(hostID) && WS_ID.test(id) ? { hostID, id } : null;
}

function keysOf(storage) {
  const keys = [];
  for (let i = 0; i < storage.length; i++) { const k = storage.key(i); if (k) keys.push(k); }
  return keys;
}

// Moves the unscoped keys to their host-scoped names once. `hostID` is the
// page's own host; layout records go to the origin's recorded owner instead
// when there is one, so a reused origin still hands the previous host's layout
// to the ownership transition in native-layout.js rather than to this host.
// A key is removed only after its scoped copy is verified; any failure leaves
// the old key in place, writes no marker, and the next load tries again.
export function migrateLegacyStorage(storage, hostID) {
  const result = { moved: 0, dropped: 0, done: false };
  if (!storage) return result;
  let host;
  try {
    host = hostOf(hostID);
    if (storage.getItem(HOST_SCOPE_MARKER) === '1') {
      // One-time follow-up move for loom.selfNotes on origins that migrated
      // before loom.selfNotes joined OTHER_PER_HOST.
      const legacyNotes = storage.getItem('loom.selfNotes');
      if (legacyNotes !== null) {
        let notesOwner = host;
        try {
          const recorded = storage.getItem(LAYOUT_OWNER_KEY);
          if (isHostID(recorded)) notesOwner = recorded;
          const meta = JSON.parse(storage.getItem('loom.pageState.meta') || 'null');
          if (isHostID(meta?.host)) notesOwner = meta.host;
        } catch { /* fall back to layout owner / host */ }
        const targetKey = storageSlot('loom.selfNotes', notesOwner);
        if (storage.getItem(targetKey) === null) {
          storage.setItem(targetKey, legacyNotes);
          if (storage.getItem(targetKey) === legacyNotes) {
            storage.removeItem('loom.selfNotes');
            result.moved++;
            result.dropped++;
          }
        } else {
          storage.removeItem('loom.selfNotes');
          result.dropped++;
        }
      }
      return { ...result, done: true };
    }
  } catch { return result; }
  let owner = host;
  try {
    const recorded = storage.getItem(LAYOUT_OWNER_KEY);
    if (isHostID(recorded)) owner = recorded;
  } catch { return result; }

  let stateOwner = owner;
  try {
    const meta = JSON.parse(storage.getItem('loom.pageState.meta') || 'null');
    if (isHostID(meta?.host)) stateOwner = meta.host;
  } catch { /* an A2 origin has no page-state meta */ }
  let ok = true;
  const move = (oldKey, newKey) => {
    try {
      const value = storage.getItem(oldKey);
      if (value === null) return;
      if (storage.getItem(newKey) === null) {
        storage.setItem(newKey, value);
        if (storage.getItem(newKey) !== value) { ok = false; return; }
        result.moved++;
      }
      storage.removeItem(oldKey);
      result.dropped++;
    } catch { ok = false; }
  };

  let keys;
  try { keys = keysOf(storage); } catch { return result; }
  for (const key of keys) {
    for (const [prefixes, target] of [[LAYOUT_PER_WORKSPACE, owner], [OTHER_PER_WORKSPACE, stateOwner]]) {
      for (const prefix of prefixes) {
        if (!key.startsWith(prefix + '.')) continue;
        const id = key.slice(prefix.length + 1);
        if (WS_ID.test(id)) move(key, storageSlot(prefix, target, id));
      }
    }
    for (const [singles, target] of [[LAYOUT_PER_HOST, owner], [OTHER_PER_HOST, stateOwner]]) {
      if (singles.includes(key)) move(key, storageSlot(key, target));
    }
  }
  if (!ok) return result;
  try { storage.setItem(HOST_SCOPE_MARKER, '1'); result.done = true; } catch { /* retried next load */ }
  return result;
}

// Before any scoped key is read: every module that reads a host-scoped key
// imports this file, so the one-time move has always finished first.
try { if (typeof localStorage !== 'undefined') migrateLegacyStorage(localStorage, pageHostID()); } catch { /* storage unavailable */ }
