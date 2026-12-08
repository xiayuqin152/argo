// Client-side persistence shapes shared by the page and the Mac layout store.
// Pure module (node --test) so the dangerous rules stay testable:
//   * a terminal list is usable only when it is a complete, well-formed array
//     for the workspace that asked for it;
//   * a failed read is not an empty list;
//   * only layout-shaped UI data leaves the page, never terminal output,
//     transcripts or credentials.
import { DEFAULT_PERFORMANCE_MODE, performanceProfile } from './performance-model.js';

export const LAYOUT_VERSION = 1;
// Versioned shapes are upgraded by numbered one-shot steps (D68): step N turns
// a version-N value into version N+1, pure, tested with an old sample. Runtime
// code reads only the current version. A version above the current one was
// written by a newer Argo: it is not read and must not be overwritten.
//   LAYOUT_STEPS: the native snapshot ({version, hostID, workspaces, …}).
//   UI_STEPS: one workspace's UI record (`loom.ws.<id>`, also each record in
//   the native snapshot); its version is the `editorState` field, absent
//   meaning 0. A2 wrote 1.
export const LAYOUT_STEPS = Object.freeze({});
export const UI_VERSION = 2;
const plainObject = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
export const UI_STEPS = Object.freeze({
  // v0 (before 760a0346): one codeHidden for every context. v1 keeps the
  // editor per context (`contexts[k].editor = {open, root}`); a v0 close
  // becomes a close of every stored context and of the current one.
  0: (ui) => {
    const out = { ...ui, editorState: 1 };
    if (ui.codeHidden !== true) return out;
    const contexts = {};
    for (const [k, c] of Object.entries(plainObject(ui.contexts) ? ui.contexts : {})) {
      contexts[k] = plainObject(c) && !plainObject(c.editor) ? { ...c, editor: { open: false } } : c;
    }
    if (typeof ui.ctx === 'string' && ui.ctx && !contexts[ui.ctx]) contexts[ui.ctx] = { tabs: [], active: null, lastRoot: null, editor: { open: false } };
    out.contexts = contexts;
    return out;
  },
  // v1 → v2 (edb412c3, A2): the editor is a workspace list of durable tabs
  // (`editorTabs`, null = defaults); per-context `editor` records go away.
  // An A2 record already has `editorTabs` and keeps it. Otherwise the current
  // context's record decides: closed → no tabs and the column hidden; open
  // with a directory → one tab for it; open without one → the defaults.
  1: (ui) => {
    const contexts = {};
    const src = plainObject(ui.contexts) ? ui.contexts : {};
    for (const [k, c] of Object.entries(src)) {
      if (plainObject(c) && 'editor' in c) { const { editor, ...rest } = c; contexts[k] = rest; } else contexts[k] = c;
    }
    const out = { ...ui, contexts, editorState: 2 };
    if ('editorTabs' in ui) return out;
    const ctx = typeof ui.ctx === 'string' && ui.ctx ? ui.ctx : null;
    const legacy = ctx && plainObject(src[ctx]?.editor) ? src[ctx].editor : null;
    out.editorTabs = null;
    if (legacy && legacy.open !== true) {
      out.editorTabs = { tabs: [], active: null, manual: true };
      out.codeHidden = true;
    } else if (legacy && typeof legacy.root === 'string' && legacy.root.startsWith('/')) {
      const id = 'v1-editor';
      out.editorTabs = { tabs: [{ id, title: legacy.root.split('/').filter(Boolean).pop() || '/', context: ctx, roots: [legacy.root] }], active: id, manual: true };
      out.codeHidden = false;
    }
    return out;
  },
});

// Runs steps[from] … steps[to-1]. {value} on success; {newer: true} for a
// version above `to`; null when a step is missing or fails.
export function upgradeVersioned(value, from, to, steps) {
  if (!Number.isInteger(from) || from < 0) return null;
  if (from > to) return { newer: true };
  let v = value;
  for (let n = from; n < to; n++) {
    const step = steps[n];
    if (typeof step !== 'function') return null;
    try { v = step(v); } catch { return null; }
    if (!v || typeof v !== 'object' || Array.isArray(v)) return null;
  }
  return { value: v };
}

// One workspace UI record as stored, upgraded to UI_VERSION.
export function upgradeUi(saved) {
  if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return null;
  const from = saved.editorState === undefined ? 0 : saved.editorState;
  return upgradeVersioned(saved, from, UI_VERSION, UI_STEPS);
}
const MAX_LAYOUT_BYTES = 1 << 20;
const MAX_WORKSPACES = 200;
const MAX_DEPTH = 24;
const MAX_ARRAY = 10000;
const MAX_STRING = 8192;
const WS_ID_RE = /^[A-Za-z0-9_-]{1,200}$/;
const utf8Encoder = typeof TextEncoder === 'function' ? new TextEncoder() : null;
const UI_KEYS = new Set([
  'ctx', 'contexts', 'sizes', 'codeHidden', 'codeFocused', 'codeFocusRestore', 'sidebarHidden', 'selected', 'moreOpen',
  'moreTouched', 'collapsed', 'follow', 'browser', 'wsCollapsed', 'editorState', 'editorTabs', 'floatingTerminal',
]);
const SENSITIVE = new Set([
  'token', 'cookie', 'cookies', 'authorization', 'password', 'passwd', 'secret',
  'credential', 'credentials', 'transcript', 'transcripts', 'output', 'buffer',
  'scrollback', 'apikey', 'api_key', 'accesstoken', 'refreshtoken', 'access_token',
  'refresh_token', 'id_token', 'sessiontoken', 'session_token',
]);

export const MAX_EDITOR_TABS = performanceProfile(DEFAULT_PERFORMANCE_MODE).editorTabs;
export const MAX_EDITOR_FRAMES = performanceProfile(DEFAULT_PERFORMANCE_MODE).editorFrames;
export function editorLimits(mode = DEFAULT_PERFORMANCE_MODE) {
  const profile = performanceProfile(mode);
  return { tabs: profile.editorTabs, frames: profile.editorFrames };
}

// One borrowed pane, with its original placement left in contexts[]. No PTY
// contents or runtime identities belong in the layout (including native saves).
export function sanitizeFloatingTerminal(raw) {
  if (!plainObject(raw)) return null;
  for (const key of ['hostID', 'ws', 'id', 'ctx']) {
    if (typeof raw[key] !== 'string' || !raw[key] || raw[key].length > MAX_STRING || /[\x00-\x1f\x7f]/.test(raw[key])) return null;
  }
  const r = raw.rect;
  if (!plainObject(r) || !['x', 'y', 'width', 'height'].every(k => Number.isFinite(r[k])) || r.width <= 0 || r.height <= 0) return null;
  return { hostID: raw.hostID, ws: raw.ws, id: raw.id, ctx: raw.ctx,
    collapsed: raw.collapsed === true, rect: { x: r.x, y: r.y, width: r.width, height: r.height } };
}

// Coordinates are constrained to the main content area, excluding the sidebar,
// titlebar and statusbar. Even a small window keeps every control reachable.
export function floatingRect(rect, bounds) {
  const width = Math.min(bounds.width, Math.max(320, rect?.width ?? 640));
  const height = Math.min(bounds.height, Math.max(190, rect?.height ?? 380));
  return { x: Math.min(bounds.x + bounds.width - width, Math.max(bounds.x, rect?.x ?? bounds.x + bounds.width - width)),
    y: Math.min(bounds.y + bounds.height - height, Math.max(bounds.y, rect?.y ?? bounds.y + bounds.height - height)), width, height };
}

// Below this window width the editor column opens collapsed. It is a
// view-time default: the stored visibility is untouched (persistableUi writes
// the real choice back), and any explicit user choice in this page session
// ends the default.
export const NARROW_EDITOR_PX = 1000;
export function collapseEditorWhenNarrow(ui, width, userChose) {
  if (!ui || userChose || width >= NARROW_EDITOR_PX || ui.codeHidden || ui.codeFocused) return false;
  ui.codeHidden = true;
  ui.codeNarrowAuto = true;
  return true;
}
// WOW-10: the default sidebar width gives way on a narrow window (22% of it,
// never below the 208px that keeps the Agent logos, see app.css
// @container sidebar); a width the user dragged to is kept as is. The stored
// default itself means "not chosen", so no extra flag has to be migrated.
export const SIDEBAR_DEFAULT_PX = 280;
export function sidebarWidth(saved, viewport) {
  if (Number.isFinite(saved) && saved !== SIDEBAR_DEFAULT_PX) return saved;
  return Math.round(Math.min(SIDEBAR_DEFAULT_PX, Math.max(208, viewport * 0.22)));
}
// Two same-origin tabs share one localStorage record. A tab that has not
// changed its layout since its own last write must not overwrite a newer record
// written by the other tab (a reload/close flush used to clobber the other
// client's layout). Local edits still win (last writer wins).
export function staleLayoutWrite({ storedAt = 0, lastWriteAt = 0, fingerprint = '', lastFingerprint = '' } = {}) {
  return !!lastFingerprint && fingerprint === lastFingerprint && storedAt > lastWriteAt;
}

export function persistableUi(ui) {
  if (!ui?.codeNarrowAuto) return ui;
  const { codeNarrowAuto, ...rest } = ui;
  return { ...rest, codeHidden: false };
}
// The editor column is rendered only when at least one Project exists. The
// zero-project first screen has one 「新建项目」 state in the center; the right
// column is not rendered at all. With projects it returns to the stored
// layout, and nothing here writes codeHidden.
export function codeColumnVisible(ui, projectCount) {
  return !!projectCount && !ui?.codeHidden;
}
// Only durable tab layout crosses origins. Actual iframe/native identities
// and document contents stay in the page/VS Code, never in this record.
// One unusable tab (or a duplicate id, or one past MAX_EDITOR_TABS) is
// skipped; the others are kept. null only when the container itself is not a
// tab list.
export function sanitizeEditorTabs(raw) {
  if (!raw || typeof raw !== 'object' || !Array.isArray(raw.tabs)) return null;
  const tabs = [], ids = new Set();
  for (const t of raw.tabs) {
    if (tabs.length >= MAX_EDITOR_TABS) break;
    if (!t || typeof t.id !== 'string' || !WS_ID_RE.test(t.id) || ids.has(t.id)
      || typeof t.title !== 'string' || !t.title.trim() || t.title.length > 200 || /[\x00-\x1f\x7f]/.test(t.title)
      || typeof t.context !== 'string' || !t.context || t.context.length > MAX_STRING || /[\x00-\x1f\x7f]/.test(t.context)
      || !Array.isArray(t.roots) || !t.roots.length || t.roots.length > MAX_ARRAY
      || t.roots.some(p => typeof p !== 'string' || !p.startsWith('/') || p.length > MAX_STRING || /[\x00-\x1f\x7f]/.test(p))) continue;
    ids.add(t.id);
    tabs.push({ id: t.id, title: t.title, context: t.context, roots: [...new Set(t.roots)] });
  }
  return { tabs, active: ids.has(raw.active) ? raw.active : tabs[0]?.id || null, manual: raw.manual === true };
}

// A successful list must be an array and every entry must be a terminal for
// this workspace. One malformed entry rejects the whole response: a partial
// list would look like missing terminals and make reconcile delete their tabs.
export function validTerminalList(raw, wsId) {
  if (!Array.isArray(raw)) return null;
  const ids = new Set();
  const list = [];
  for (const t of raw) {
    if (!t || typeof t !== 'object' || Array.isArray(t)) return null;
    if (typeof t.id !== 'string' || !t.id || ids.has(t.id)) return null;
    if (t.ws !== undefined && (typeof t.ws !== 'string' || (wsId && t.ws !== wsId))) return null;
    if (t.context !== undefined && typeof t.context !== 'string') return null;
    ids.add(t.id);
    list.push(t);
  }
  return list;
}

function cloneValue(value, depth = 0) {
  if (depth > MAX_DEPTH) return undefined;
  if (value === null || typeof value === 'boolean') return value;
  if (typeof value === 'number') return Number.isFinite(value) ? value : undefined;
  if (typeof value === 'string') return value.length <= MAX_STRING ? value : undefined;
  if (Array.isArray(value)) {
    const len = value.length;
    if (len > MAX_ARRAY) return undefined;
    const out = [];
    for (let i = 0; i < len; i++) {
      const c = cloneValue(value[i], depth + 1);
      if (c !== undefined) out.push(c);
    }
    return out;
  }
  if (typeof value === 'object') {
    const out = {};
    for (const k in value) {
      if (!Object.hasOwn(value, k) || SENSITIVE.has(k.toLowerCase())) continue;
      const c = cloneValue(value[k], depth + 1);
      if (c !== undefined) out[k] = c;
    }
    return out;
  }
  return undefined;
}

// Keep the existing UI shape and every field other branches add (editor,
// non-terminal pane metadata, …) while dropping secrets and unbounded data.
export function sanitizeUi(ui) {
  if (!ui || typeof ui !== 'object' || Array.isArray(ui)) return null;
  const out = {};
  for (const key of UI_KEYS) if (Object.prototype.hasOwnProperty.call(ui, key)) {
    if (key === 'editorTabs' && ui[key] == null) continue;
    const v = key === 'editorTabs' ? sanitizeEditorTabs(ui[key]) : key === 'floatingTerminal' ? sanitizeFloatingTerminal(ui[key]) : cloneValue(ui[key]);
    // An unusable editor tab list is left out; the rest of the record stays.
    if (key === 'editorTabs' && v === null) continue;
    if (v !== undefined) out[key] = v;
  }
  if (out.contexts !== undefined && (!out.contexts || typeof out.contexts !== 'object' || Array.isArray(out.contexts))) out.contexts = {};
  if (out.sizes !== undefined) {
    const sizes = out.sizes && typeof out.sizes === 'object' && !Array.isArray(out.sizes) ? out.sizes : {};
    const clean = {};
    for (const k of ['sidebar', 'code']) if (Number.isFinite(sizes[k])) clean[k] = sizes[k];
    out.sizes = clean;
  }
  return out;
}

export function snapshotWorkspace(ui, savedAt) {
  const clean = sanitizeUi(ui);
  if (!clean) return null;
  return { savedAt: Number.isFinite(savedAt) ? Math.max(0, Math.trunc(savedAt)) : 0, ui: clean };
}

// 'current' | 'older' (upgradable) | 'newer' (another Argo's, read-only) |
// 'invalid' for an injected or stashed native snapshot.
export function nativeLayoutVersion(raw) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw) || !Number.isInteger(raw.version) || raw.version < 0) return 'invalid';
  if (raw.version === LAYOUT_VERSION) return 'current';
  return raw.version > LAYOUT_VERSION ? 'newer' : 'older';
}

// Native layout records are host-scoped and versioned. Everything not in the
// page's layout whitelist is ignored on the way in as well. An older version
// is upgraded by LAYOUT_STEPS; a newer one is not read (null). One unusable
// workspace record is skipped, the others are kept.
export function parseNativeLayout(raw, hostID) {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null;
  const up = upgradeVersioned(raw, raw.version, LAYOUT_VERSION, LAYOUT_STEPS);
  if (!up || up.newer) return null;
  raw = up.value;
  if (typeof raw.hostID !== 'string' || !raw.hostID) return null;
  if (hostID && raw.hostID.toLowerCase() !== String(hostID).toLowerCase()) return null;
  if (!Number.isFinite(raw.savedAt)) return null;
  const input = raw.workspaces;
  if (!input || typeof input !== 'object' || Array.isArray(input)) return null;
  const workspaces = {};
  let count = 0;
  for (const [ws, rec] of Object.entries(input)) {
    if (count >= MAX_WORKSPACES) break;
    if (typeof ws !== 'string' || !WS_ID_RE.test(ws) || !rec || typeof rec !== 'object' || Array.isArray(rec)) continue;
    if (!Number.isFinite(rec.savedAt)) continue;
    const ui = sanitizeUi(rec.ui);
    if (!ui) continue;
    workspaces[ws] = { savedAt: Math.max(0, Math.trunc(rec.savedAt)), ui };
    count += 1;
  }
  return {
    version: LAYOUT_VERSION,
    hostID: raw.hostID,
    savedAt: Math.max(0, Math.trunc(raw.savedAt)),
    lastWs: typeof raw.lastWs === 'string' && raw.lastWs ? raw.lastWs : null,
    workspaces,
  };
}

function snapshotFitsBytes(snapshot) {
  let json;
  try { json = JSON.stringify(snapshot); } catch { return false; }
  if (typeof json !== 'string') return true;
  if (json.length * 3 <= MAX_LAYOUT_BYTES) return true;
  if (json.length > MAX_LAYOUT_BYTES) return false;
  if (!utf8Encoder) return false;
  return utf8Encoder.encode(json).length <= MAX_LAYOUT_BYTES;
}

export function makeNativeLayout({ hostID, lastWs, workspaces, savedAt }) {
  const records = {};
  if (workspaces && typeof workspaces === 'object') {
    for (const ws in workspaces) {
      if (!Object.hasOwn(workspaces, ws)) continue;
      if (!WS_ID_RE.test(ws)) return null;
      const rec = workspaces[ws];
      const one = snapshotWorkspace(rec?.ui, rec?.savedAt);
      if (one) records[ws] = one;
    }
  }
  const snapshot = {
    version: LAYOUT_VERSION,
    hostID,
    savedAt: Number.isFinite(savedAt) ? Math.max(0, Math.trunc(savedAt)) : Date.now(),
    lastWs: typeof lastWs === 'string' && lastWs ? lastWs : null,
    workspaces: records,
  };
  return snapshotFitsBytes(snapshot) ? snapshot : null;
}

export function snapshotJsonBytes(snapshot) {
  let json;
  try { json = JSON.stringify(snapshot); } catch { return Infinity; }
  if (typeof json !== 'string') return 0;
  if (!utf8Encoder) return Infinity;
  return utf8Encoder.encode(json).length;
}

// Newer record wins; an older injected snapshot never overwrites the layout
// the current session already wrote under the same key.
export function nativeRecordWins(localRaw, localSavedAt, record) {
  if (!localRaw) return true;
  return Number(record?.savedAt || 0) > Number(localSavedAt || 0);
}


// ST-19: the sidebar sash. Dragging keeps the width within [min, max]; a drag
// past `collapseBelow` hides the sidebar (VS Code's habit; ⌘⇧B brings it back);
// a double-click goes back to `reset`.
export const SIDEBAR_WIDTH = Object.freeze({ min: 200, max: 480, reset: 280, collapseBelow: 150 });
export function sidebarDrag(width) {
  if (!(width >= SIDEBAR_WIDTH.collapseBelow)) return { collapse: true };
  return { collapse: false, width: Math.min(SIDEBAR_WIDTH.max, Math.max(SIDEBAR_WIDTH.min, Math.round(width))) };
}
