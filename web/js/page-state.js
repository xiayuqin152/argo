import { OTHER_PER_HOST, OTHER_PER_WORKSPACE, storageSlot } from './host-storage.js';
// Page user state that must not depend on the page origin (D68 item 5).
//
// The page origin is http://127.0.0.1:<tunnel port>; when the saved port is
// taken the Mac shell picks another one and localStorage starts empty. The
// layout already has a host-id-scoped mirror (native-layout.js); this mirrors
// every other user key (settings, sidebar folds, recently closed terminals,
// restore offers, ＋ menu order, review choices, notice dedupe) the same way:
//   * the shell injects `window.loomNative.pageState = {status, keys}` before
//     page scripts, keys being {key: {at, value}} with `value` the exact
//     localStorage text;
//   * on first use the page applies a shell value when the local one is
//     missing or older (per-key timestamps in PAGE_STATE_META) and seeds the
//     shell with local values it does not have yet;
//   * every later write of a mirrored key is posted as `pageStateSave`.
// Outside the shell (a plain browser tab) nothing here runs: the state stays
// in that origin's localStorage, as before.
//
// The key migration helper has no DOM dependencies and runs before page reads.
export const PAGE_STATE_VERSION = 1;
export const PAGE_STATE_META = 'loom.pageState.meta';
// `<prefix><host>`: a host's mirrored values moved aside while another host
// uses this origin (a reused tunnel port), {v, host, at, keys: {key: text}}.
export const PAGE_STATE_STASH = 'loom.pageState.stash.';
const LAYOUT_OWNER = 'loom.layout.owner'; // native-layout.js LAYOUT_OWNER_KEY
export const PAGE_STATE_CAP = 'page.state';
export const MAX_VALUE_BYTES = 64 << 10;

// Kept equal to `PageStateKeys` in mac/Sources/LoomKit/HostPageStateStore.swift
// (page-state.test.mjs compares the two lists).
export const MIRRORED_KEYS = Object.freeze([
  'loom.settings', 'loom.sidebar.projects.collapsed', 'loom.sidebar.workspaces.collapsed',
  'loom.ctxMru', 'loom.agent.recent', 'loom.race.recent', 'loom.fork.recent',
  'loom.review.last', 'loom.review.cli', 'loom.seenHealthWarnings',
  'loom.scheduled.notices', 'loom.automation.notices', 'loom.autonomy.last', 'loom.seen', 'loom.selfNotes', 'loom.cmdRecent',
]);
// Per-workspace keys: `<prefix><workspace id>`; 「我先走了」 keys are
// `<prefix><host id>` (BG41-01).
export const MIRRORED_PREFIXES = Object.freeze(['loom.closed.', 'loom.restore.', 'loom.leave.active:', 'loom.leave.prefs:']);
const WS_ID = /^[A-Za-z0-9_-]{1,200}$/;

export function mirroredKey(key) {
  if (typeof key !== 'string') return false;
  if (MIRRORED_KEYS.includes(key)) return true;
  if (OTHER_PER_HOST.some((p) => key.startsWith(p + '.') && /^[A-Za-z0-9_-]{1,64}$/.test(key.slice(p.length + 1)))) return true;
  if (OTHER_PER_WORKSPACE.some((p) => {
    if (!key.startsWith(p + '.')) return false;
    const [host, ws, ...rest] = key.slice(p.length + 1).split('.');
    return !rest.length && /^[A-Za-z0-9_-]{1,64}$/.test(host) && WS_ID.test(ws || '');
  })) return true;
  return MIRRORED_PREFIXES.some((p) => key.startsWith(p) && WS_ID.test(key.slice(p.length)));
}

const validHost = (h) => typeof h === 'string' && /^[A-Za-z0-9-]{1,64}$/.test(h);
const parse = (text) => { try { return { ok: true, value: JSON.parse(text) }; } catch { return { ok: false }; } };
const utf8Encoder = typeof TextEncoder === 'function' ? new TextEncoder() : null;
const bytes = (s) => { try { return utf8Encoder ? utf8Encoder.encode(s).length : s.length; } catch { return Infinity; } };

// The injected record, checked. status: 'ok' | 'absent' (no file yet) |
// 'newer' (written by a newer shell: read-only, nothing applied or posted) |
// 'unavailable' (not in the shell / old shell).
export function parseInjected(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return { status: 'unavailable', keys: {} };
  if (raw.status === 'newer') return { status: 'newer', keys: {} };
  if (raw.status === 'absent') return { status: 'absent', keys: {} };
  if (raw.status !== 'ok' || !raw.keys || typeof raw.keys !== 'object' || Array.isArray(raw.keys)) return { status: 'unavailable', keys: {} };
  const keys = {};
  for (const [key, rec] of Object.entries(raw.keys)) {
    // One bad entry is skipped, the others still apply.
    if (!mirroredKey(key) || !rec || typeof rec !== 'object') continue;
    // value null is a removal (a dismissed restore offer stays dismissed).
    if (!Number.isFinite(rec.at) || (rec.value !== null && (typeof rec.value !== 'string' || !parse(rec.value).ok))) continue;
    keys[key] = { at: Math.max(0, Math.trunc(rec.at)), value: rec.value };
  }
  return { status: 'ok', keys };
}

export function readMeta(text, host) {
  const p = text == null ? { ok: false } : parse(text);
  const m = p.ok && p.value && typeof p.value === 'object' && !Array.isArray(p.value) ? p.value : null;
  if (!m || m.host !== host || !m.at || typeof m.at !== 'object') return { known: !!m, sameHost: false, at: {} };
  const at = {};
  for (const [k, v] of Object.entries(m.at)) if (mirroredKey(k) && Number.isFinite(v)) at[k] = v;
  return { known: true, sameHost: true, at };
}

// Pure decision for one page boot. `local` maps mirrored keys to their raw
// localStorage text (null when absent; undefined when the read failed).
// Returns the localStorage writes, the shell seeds and the new timestamps.
//   * A shell value replaces a local one only when the local one is missing or
//     its timestamp is older. A local value that does not parse is never
//     replaced (it stays read-only, util.js reports it).
//   * Local values seed the shell only when this origin's meta says they are
//     this host's (or there is no meta yet: the first boot after the upgrade);
//     a reused origin never relabels another host's values.
export function planHydrate({ injected, local, meta, now }) {
  const writes = [], seeds = [], at = { ...meta.at };
  if (injected.status === 'newer' || injected.status === 'unavailable') return { writes, seeds, at, publish: false };
  for (const [key, rec] of Object.entries(injected.keys)) {
    const mine = local[key];
    if (mine === undefined) continue;
    if (mine !== null && !parse(mine).ok) continue;
    const localAt = meta.sameHost ? (meta.at[key] ?? 0) : -1;
    if (mine === null && rec.value === null) continue;
    if (mine === null || rec.at > localAt) { writes.push({ key, value: rec.value }); at[key] = rec.at; }
  }
  const mayseed = meta.sameHost || !meta.known;
  if (mayseed) {
    for (const [key, text] of Object.entries(local)) {
      if (text == null || writes.some((w) => w.key === key) || !parse(text).ok || bytes(text) > MAX_VALUE_BYTES) continue;
      const shell = injected.keys[key];
      const localAt = meta.at[key] ?? 0;
      if (shell && shell.at >= localAt) continue;
      const stamp = localAt || now;
      seeds.push({ key, value: text, at: stamp });
      at[key] = stamp;
    }
  }
  return { writes, seeds, at, publish: true };
}

// Whose values the origin's mirrored keys are: the page-state meta's host,
// or before any meta (an A2-era origin) the layout owner. null = unknown.
function localOwner(metaText, ownerText) {
  const m = metaText == null ? null : parse(metaText);
  if (m?.ok && m.value && typeof m.value === 'object' && validHost(m.value.host)) return m.value.host;
  return validHost(ownerText) ? ownerText : null;
}

// The origin was another host's: move its values to that host's stash (merged
// with an older stash, newer timestamp first), take back this host's own stash,
// and plan from there as this host's. null when a stash write failed: nothing
// was removed, and nothing may be read as this host's or sent.
function rehome(ls, host, owner, local, read) {
  const meta = readMeta(read(PAGE_STATE_META), owner);
  const prev = parse(read(PAGE_STATE_STASH + owner) ?? 'null');
  const old = prev.ok && prev.value?.host === owner && prev.value.keys && typeof prev.value.keys === 'object' ? prev.value : { keys: {}, at: {} };
  const keys = { ...old.keys }, at = { ...(old.at || {}) };
  for (const [k, text] of Object.entries(local)) {
    if (text == null) continue;
    if (k in keys && (at[k] ?? 0) > (meta.at[k] ?? 0)) continue;
    keys[k] = text;
    at[k] = meta.at[k] ?? 0;
  }
  try { ls.setItem(PAGE_STATE_STASH + owner, JSON.stringify({ v: PAGE_STATE_VERSION, host: owner, at, keys })); } catch { return null; }
  for (const [k, text] of Object.entries(local)) {
    if (text == null) continue;
    try { ls.removeItem(k); } catch { return null; }
    local[k] = null;
  }
  const mine = parse(read(PAGE_STATE_STASH + host) ?? 'null');
  const own = mine.ok && mine.value?.host === host && mine.value.keys && typeof mine.value.keys === 'object' ? mine.value : null;
  const ownAt = {};
  if (own) {
    for (const [k, text] of Object.entries(own.keys)) {
      if (!mirroredKey(k) || typeof text !== 'string') continue;
      try { ls.setItem(k, text); } catch { return null; }
      local[k] = text;
      if (Number.isFinite(own.at?.[k])) ownAt[k] = own.at[k];
    }
    try { ls.removeItem(PAGE_STATE_STASH + host); } catch { /* restored; a stale stash only repeats this */ }
  }
  return { known: true, sameHost: true, at: ownAt };
}

// Runtime state for this page (module scope: one page, one host).
let session = null;

const shellCaps = (win) => (Array.isArray(win?.loom?.shell?.caps) ? win.loom.shell.caps : []);
const postTo = (win, msg) => {
  try { win.webkit.messageHandlers.loom.postMessage(msg); return true; } catch { return false; }
};

// Run once, before the first page read of any key.
export function hydratePageState(win = typeof window !== 'undefined' ? window : null) {
  session = null;
  if (!win?.webkit?.messageHandlers?.loom) return { status: 'unavailable' };
  const host = win.loomNative?.hostID;
  if (!validHost(host) || !shellCaps(win).includes(PAGE_STATE_CAP)) return { status: 'unavailable' };
  let ls;
  try { ls = win.localStorage; } catch { ls = null; }
  if (!ls) return { status: 'unavailable' };
  const injected = parseInjected(win.loomNative.pageState);
  // Old shells keep A2 keys. Their payload belongs to the injected host;
  // normalize it to the same keys the page's host migration now writes.
  const scopedKey = (key) => {
    if (OTHER_PER_HOST.includes(key)) return storageSlot(key, host);
    for (const prefix of OTHER_PER_WORKSPACE) {
      if (key.startsWith(prefix + '.') && WS_ID.test(key.slice(prefix.length + 1))) return storageSlot(prefix, host, key.slice(prefix.length + 1));
    }
    return key;
  };
  const normalized = {};
  for (const [key, value] of Object.entries(injected.keys)) {
    const target = scopedKey(key), previous = normalized[target];
    if (!previous || value.at > previous.at || value.at === previous.at && key === target) normalized[target] = value;
  }
  injected.keys = normalized;
  const read = (k) => { try { return ls.getItem(k); } catch { return undefined; } };
  const local = {};
  try {
    for (let i = 0; i < ls.length; i++) { const k = ls.key(i); if (mirroredKey(k)) local[k] = read(k); }
  } catch { /* enumeration failed: only the shell's keys are compared */ }
  for (const k of Object.keys(injected.keys)) if (!(k in local)) local[k] = read(k);
  const owner = localOwner(read(PAGE_STATE_META), read(LAYOUT_OWNER));
  let meta = readMeta(read(PAGE_STATE_META), host);
  if (owner && owner !== host) {
    const ours = rehome(ls, host, owner, local, read);
    // Fail closed: the other host's values stay, this page neither seeds nor mirrors.
    if (!ours) return { status: 'blocked' };
    meta = ours;
  }
  meta.at = Object.entries(meta.at).reduce((times, [key, at]) => {
    const target = scopedKey(key); times[target] = Math.max(times[target] ?? 0, at); return times;
  }, {});
  const plan = planHydrate({ injected, local, meta, now: Date.now() });
  let applied = 0, failed = 0;
  for (const w of plan.writes) {
    try {
      if (w.value === null) ls.removeItem(w.key); else ls.setItem(w.key, w.value);
      applied += 1;
    } catch { failed += 1; delete plan.at[w.key]; }
  }
  session = { win, ls, host, at: plan.at, publish: plan.publish, status: injected.status };
  saveMeta();
  for (const s of plan.seeds) postTo(win, { type: 'pageStateSave', hostID: host, key: s.key, value: s.value, at: s.at });
  return { status: injected.status, applied, failed, seeded: plan.seeds.length };
}

function saveMeta() {
  if (!session) return;
  try { session.ls.setItem(PAGE_STATE_META, JSON.stringify({ v: PAGE_STATE_VERSION, host: session.host, at: session.at })); } catch { /* best effort */ }
}

// After a successful localStorage write (text) or removal (null).
export function mirrorWrite(key, text, at = Date.now()) {
  if (!session || !session.publish || !mirroredKey(key)) return false;
  if (text != null && bytes(text) > MAX_VALUE_BYTES) return false;
  session.at[key] = at;
  saveMeta();
  return postTo(session.win, { type: 'pageStateSave', hostID: session.host, key, value: text, at });
}

export const pageStateStatus = () => session?.status || 'unavailable';
