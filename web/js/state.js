// App-wide state. Per-workspace UI state persists in localStorage
// `loom.ws.<hostID>.<id>` (current context, each context's terminal tabs and
// splits, panel sizes, selected repos); global settings in `loom.settings`.
import { store, bus } from './util.js';
import { api, apiFor } from './api.js';
import { activeHostID, hostDirectory, HostScopedMap, workspaceKey } from './host-client.js';
import { LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT, LAYOUT_SAVED_AT, LAYOUT_WS, storageSlot } from './host-storage.js';
import { AUTO_RESUME_DEFAULT } from './usage.js';
import { SIDEBAR_DEFAULT_PX, UI_VERSION, sanitizeEditorTabs, sanitizeFloatingTerminal, persistableUi, staleLayoutWrite, upgradeUi } from './layout-model.js';
import { hydrateNativeLayout, publishNativeLayout } from './native-layout.js';
import { flushLayoutSync, layoutSaved } from './layout-sync.js';
import { inNativeShell, post } from './bridge.js';
import { editorRoots, editorDefaultRoot, editorOpensByDefault, editorUsesAllRoots } from './contexts.js';
import { normalizeFontFamily } from './termfont.js';
import { applyExternalSettings, changedFields, mergeSettings } from './settings-sync.js';
import { DEFAULT_BROWSER_DARK_MODE, browserDarkMode, validBrowserDarkExceptions } from './browser-dark-model.js';
import { CHAT_WIDTHS, CHAT_SIZES, DEFAULT_APPEARANCE, validAppearance } from './appearance-model.js';
import { DEFAULT_PERFORMANCE_MODE, validPerformanceMode } from './performance-model.js';
import { TERM_THEME_DEFAULTS, validTermTheme } from './terminal-themes.js';
import { CHAT_THEME_DEFAULTS, validChatTheme } from './chat-themes.js';
import { boot } from './caps.js';

export const DEFAULT_SETTINGS = { termFont: 14, termLineHeight: 1, pasteGuard: true, termFontFamily: '', termScrollback: 5000, termMinContrast: true, termFoldEdits: true, chatFoldPrompts: true, chatContinuous: true, chatTextSize: 'standard', chatWidth: 'comfortable', uiAppearance: DEFAULT_APPEARANCE, workspaceMode: 'terminal', workingEnterMode: 'cli', performanceMode: DEFAULT_PERFORMANCE_MODE, termThemeDark: TERM_THEME_DEFAULTS.dark, termThemeLight: TERM_THEME_DEFAULTS.light, chatThemeDark: CHAT_THEME_DEFAULTS.dark, chatThemeLight: CHAT_THEME_DEFAULTS.light, termOptionMeta: 'off', termScreenReader: false, termCopyOnSelect: false, sidebarFollowOnPress: false, notifyNeedsYou: true, notifyDone: true, notifyAsking: true, notifyReply: true, notifyNeedsYouSound: 'default', notifyNeedsYouVolume: 100, notifyDoneSound: 'none', notifyDoneVolume: 100, browserAutoOpen: true, browserPreview: true, browserLinkSwap: false, browserDarkMode: DEFAULT_BROWSER_DARK_MODE, browserDarkExceptions: [], browserAgentTools: true, browserAgentTabLimit: 3, phoneAgentTools: true, uiAgentTools: true, autoResume: AUTO_RESUME_DEFAULT, checkpointAuto: false, checkpointAutoError: '', checkpointKeep: 30, usageIndicator: true, continuePlan: false, continuePlanLimit: 3, fastForwardLocalMain: false, autoManageCLI: true, takeoverHint: true, webSearchHint: true, customShortcuts: {} };

// U082: the old single `notify` switch was both halves' initial value. The
// value migrates once; there is no remaining `notify` branch.
const storedSettings = store.get('loom.settings', {});
// Not an object: the page runs with defaults and the stored text stays (read-only).
if (!storedSettings || typeof storedSettings !== 'object' || Array.isArray(storedSettings)) store.reject('loom.settings');
const savedSettings = storedSettings && typeof storedSettings === 'object' && !Array.isArray(storedSettings) ? { ...storedSettings } : {};
// The record as it was stored, before the legacy `notify` migration below:
// compared with the page's first values to decide what boot itself changed
// (web/js/settings-sync.js).
const storedSnapshot = { ...savedSettings };
// Older versions stored the full-width toggle outside the shared settings.
if (!('chatWidth' in savedSettings) && store.peek('argo.chat.wide', 0) === 1) savedSettings.chatWidth = 'full';
if (!('notifyNeedsYou' in savedSettings) && !('notifyDone' in savedSettings)) {
  const legacy = savedSettings.notify !== false;
  savedSettings.notifyNeedsYou = legacy;
  savedSettings.notifyDone = legacy;
}
delete savedSettings.notify;

export function defaultUi() {
  return {
    ctx: null,                 // current context key
    contexts: {},              // key -> {tabs: [{id, tree, focus}], active, lastRoot, editor: {open, root}}
    sizes: { sidebar: SIDEBAR_DEFAULT_PX, code: 0.46 },   // code: share of center+code width
    codeHidden: false,         // workspace editor visibility, independent of terminal context
    codeFocused: false,        // editor focus mode (Project/Agent areas hidden, iframes alive)
    codeFocusRestore: null,    // pre-focus {codeHidden,sidebarHidden}, per workspace
    editorTabs: null,          // durable {tabs:[{id,title,context,roots}], active, manual}
    floatingTerminal: null,    // global borrowed terminal + geometry, carried to the workspace on screen
    editorState: UI_VERSION,   // this record's schema version (layout-model.js UI_STEPS)
    sidebarHidden: false,
    selected: [],              // trunk repo paths pinned in front ("已选仓库")
    moreOpen: false,
    collapsed: [],             // collapsed task keys
    follow: {},                // run -> bool
  };
}

// Fields this page has set since its last successful save. Every assignment
// through `app.settings` records one, so saveSettings writes exactly those
// fields and a window cannot roll back settings another window changed
// (web/js/settings-sync.js).
const settingsWrites = new Set();
function trackedSettings(value) {
  return new Proxy(value, {
    set(target, key, next) {
      if (typeof key === 'string') settingsWrites.add(key);
      target[key] = next;
      return true;
    },
    deleteProperty(target, key) {
      if (typeof key === 'string') settingsWrites.add(key);
      return delete target[key];
    },
  });
}
const settingsValue = { ...DEFAULT_SETTINGS, ...savedSettings };

export const app = {
  projects: [],
  workspaces: [],
  projectLayout: { groups: [], pinnedProjects: [], pinnedWorkspaces: [] },
  // The focused workspace is {host, wsId}. The host is the one host-client
  // focus; projects/workspaces/terms/agents below always belong to it.
  get hostId() { return activeHostID(); },
  wsId: null,
  get ws() { return this.workspaces.find((w) => w.id === this.wsId) || null; },
  settings: trackedSettings(settingsValue),
  ui: defaultUi(),
  editorChosen: false,     // the user set editor visibility this page session; ends the narrow-window default
  terms: new HostScopedMap(),      // terminal id -> info (current workspace)
  agents: new HostScopedMap(),     // run -> summary (current workspace)
  agentsByWs: new HostScopedMap(), // wsId -> summaries
  git: new HostScopedMap(),        // root path -> {branch, dirty}
  profiles: [],
  home: null,
  // Stable identity of the machine this page is connected to: the Mac shell's
  // saved hostID when present, else loomd's health host. It scopes browser
  // caches (the Agent catalog) so a reused port cannot show another host's
  // data.
  pageHostName: typeof boot.host === 'string' && boot.host ? boot.host : null,
  restorePending: new HostScopedMap(), // wsId -> {n, at}: terminals offered for restore (FT63-04, restore.js)
};
// The identity that scopes per-host browser records (the Agent catalog, the
// boot snapshot): the Mac shell's saved hostID, else loomd's health host;
// empty until one is known, and then nothing is persisted.
export function hostIdentity() {
  return activeHostID() === 'self' ? app.pageHostName || '' : activeHostID();
}
// The focused workspace as a value, and the check an async continuation makes
// before it writes page state: the host and workspace it started under must
// still be the ones on screen. `hostFocused` is the host-only form.
export const focusRef = () => ({ hostID: activeHostID(), wsID: app.wsId });
export const stillFocused = (ref) => !!ref && ref.hostID === activeHostID() && ref.wsID === app.wsId;
export const hostFocused = (hostID) => hostID === activeHostID();
// A workspace row (stamped with its host by the list loaders) is the focused one.
export const isFocusedWs = (ws) => !!ws && ws.id === app.wsId && (!ws.hostID || ws.hostID === activeHostID());

// Rows loaded from a host carry that host, so an object that travels (events,
// menus, drafts) still says whose it is.
export const stampHost = (rows, hostID) => rows.map((row) => ({ ...row, hostID }));

// Explicit Project mutations reload authoritative derived views. Session/UI
// state and editor instances are never recreated to propagate directory changes.
export async function refreshProjectViews() {
  const hostID = activeHostID(), api = apiFor(hostID);
  const settles = viewsStale;
  viewsStale = null;
  try {
    const [projects, workspaces, projectLayout] = await Promise.all([api.projects(), api.workspaces(), api.projectLayout()]);
    if (!hostFocused(hostID)) return;
    app.projects = stampHost(projects, hostID);
    app.workspaces = stampHost(workspaces, hostID);
    app.projectLayout = projectLayout;
    bus.emit('workspace-lists'); // live lists: boot snapshot, sidebar empty state
    if (app.ws) bus.emit('workspace-updated', { ws: app.ws });
    else bus.emit('workspace');
  } finally { settles?.resolve(); }
}

// While this page removes a checkout, and after a {type:"worktrees"} frame
// (the server's views changed, D65) until the page has re-read them, app.ws
// may still list a checkout whose directory is gone; the server refuses a
// read of it as outside the workspace (403). Reads that pick roots from
// app.ws (MR badges, git status) wait for projectViewsSettled() (one short
// re-read) and skip removingRoot(path). A failed re-read settles too: the
// reads then use the view they have.
let viewsStale = null;
const removing = new Map(); // checkout path -> removals of this page in flight
// whileRemovingRoots runs a removal request of this page (single, batch,
// prune) for paths. Only those paths are skipped, from the request until the
// re-read after its answer (the server re-lists before it answers, so that
// re-read no longer lists what it removed); other roots keep updating.
export async function whileRemovingRoots(paths, remove) {
  for (const p of paths) removing.set(p, (removing.get(p) || 0) + 1);
  try { return await remove(); } finally {
    refreshProjectViews().catch(() => { /* the view it has stays; the next frame reads again */ }).finally(() => {
      for (const p of paths) {
        const n = (removing.get(p) || 0) - 1;
        if (n > 0) removing.set(p, n); else removing.delete(p);
      }
    });
  }
}
export const removingRoot = (path) => removing.has(path);
export function markProjectViewsStale() {
  if (viewsStale) return;
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  viewsStale = { promise, resolve };
}
export const projectViewsSettled = () => viewsStale?.promise;

function sanitizeStoredSettings(target, { onlyPresent = false } = {}) {
  if (!onlyPresent || 'termLineHeight' in target) {
    target.termLineHeight = typeof target.termLineHeight === 'number' && Number.isFinite(target.termLineHeight) ? Math.min(3, Math.max(0.8, Math.round(target.termLineHeight * 100) / 100)) : 1;
  }
  if (!onlyPresent || 'termScrollback' in target) {
    if (!SCROLLBACK_CHOICES.includes(target.termScrollback)) target.termScrollback = DEFAULT_SETTINGS.termScrollback;
  }
  if (!onlyPresent || 'termFontFamily' in target) {
    const f = normalizeFontFamily(target.termFontFamily);
    target.termFontFamily = f === null ? '' : f;
  }
  if (!onlyPresent || 'termOptionMeta' in target) {
    if (!OPTION_META_CHOICES.includes(target.termOptionMeta)) target.termOptionMeta = DEFAULT_SETTINGS.termOptionMeta;
  }
  if (!onlyPresent || 'browserDarkMode' in target) {
    target.browserDarkMode = browserDarkMode(target.browserDarkMode);
  }
  if ((!onlyPresent || 'workingEnterMode' in target) && target.workingEnterMode !== 'queue') target.workingEnterMode = DEFAULT_SETTINGS.workingEnterMode;
  if ((!onlyPresent || 'chatTextSize' in target) && !CHAT_SIZES.some(([size]) => size === target.chatTextSize)) target.chatTextSize = DEFAULT_SETTINGS.chatTextSize;
  if ((!onlyPresent || 'chatWidth' in target) && !CHAT_WIDTHS.some(([width]) => width === target.chatWidth)) target.chatWidth = DEFAULT_SETTINGS.chatWidth;
  if ((!onlyPresent || 'workspaceMode' in target) && target.workspaceMode !== 'session') target.workspaceMode = DEFAULT_SETTINGS.workspaceMode;
  if (!onlyPresent || 'uiAppearance' in target) {
    if (!validAppearance(target.uiAppearance)) target.uiAppearance = DEFAULT_SETTINGS.uiAppearance;
  }
  if (!onlyPresent || 'performanceMode' in target) {
    if (!validPerformanceMode(target.performanceMode)) target.performanceMode = DEFAULT_SETTINGS.performanceMode;
  }
  for (const mode of ['dark', 'light']) {
    const key = mode === 'dark' ? 'termThemeDark' : 'termThemeLight';
    if ((!onlyPresent || key in target) && !validTermTheme(target[key], mode)) target[key] = DEFAULT_SETTINGS[key];
    const chatKey = mode === 'dark' ? 'chatThemeDark' : 'chatThemeLight';
    if ((!onlyPresent || chatKey in target) && !validChatTheme(target[chatKey], mode)) target[chatKey] = DEFAULT_SETTINGS[chatKey];
  }
  if (!onlyPresent || 'browserDarkExceptions' in target) {
    if (!validBrowserDarkExceptions(target.browserDarkExceptions)) target.browserDarkExceptions = DEFAULT_SETTINGS.browserDarkExceptions;
  }
  return target;
}

// TM-10 / TM-09: only the offered values survive a hand-edited store.
export const SCROLLBACK_CHOICES = [5000, 10000, 20000];
export const OPTION_META_CHOICES = ['off', 'left', 'both'];
sanitizeStoredSettings(app.settings);
export const performanceModeStoredAtBoot = () => validPerformanceMode(storedSnapshot.performanceMode);

// The legacy `notify` migration and the normalizations above changed this
// page's values at boot. They are pending like a later edit, as the old
// whole-object save wrote them; anything else waits for a real change. (Drop
// the assignments the boot code made above: writing the value it read back is
// not a change.)
settingsWrites.clear();
const SETTINGS_KEY = 'loom.settings';
for (const key of changedFields(app.settings, { ...DEFAULT_SETTINGS, ...storedSnapshot })) settingsWrites.add(key);

// Non-null after a failed host-ownership transition. In that state this page
// must not read the foreign canonical layout or overwrite it with a new one.
let layoutBlock = null;

// When each workspace's layout was last saved here before this page first
// opened it: the time another Mac's copy is compared with (FT28-03). Saves
// after opening (the terminal list's reconcile) do not count.
const savedBeforeOpen = new HostScopedMap();
export const layoutSavedBeforeOpen = (wsId, hostID = activeHostID()) => savedBeforeOpen.bound(hostID).get(wsId) || 0;

export function loadUi(wsId, hostID = activeHostID()) {
  if (layoutBlock) return defaultUi();
  const storedAt = savedAtOf(hostID, wsId);
  const opened = savedBeforeOpen.bound(hostID);
  if (!opened.has(wsId)) opened.set(wsId, storedAt);
  const key = storageSlot(LAYOUT_WS, hostID, wsId);
  const stored = store.get(key, null);
  const d = defaultUi();
  if (stored === null) return d;
  // An older record is upgraded by its numbered steps (written back on the
  // next save). A newer or unusable one is not read and stays as it is: the
  // key is read-only for this page (util.js store) and main.js says so.
  const up = upgradeUi(stored);
  if (!up || up.newer) { store.reject(key, up?.newer ? 'newer' : 'shape'); return d; }
  const saved = up.value;
  const ui = { ...d, ...saved, sizes: { ...d.sizes, ...(saved.sizes && typeof saved.sizes === 'object' ? saved.sizes : {}) }, contexts: saved.contexts && typeof saved.contexts === 'object' && !Array.isArray(saved.contexts) ? saved.contexts : {} };
  ui.editorState = UI_VERSION;
  ui.editorTabs = sanitizeEditorTabs(saved.editorTabs);
  ui.floatingTerminal = sanitizeFloatingTerminal(saved.floatingTerminal);
  // Seed write state for an already up-to-date record so unchanged boots and
  // switches skip redundant localStorage writes and full-host native IPC scans.
  const wkey = workspaceKey(hostID, wsId);
  if (stored.editorState === UI_VERSION && !layoutWriteState.has(wkey)) {
    layoutWriteState.set(wkey, { fingerprint: layoutFingerprint(persistableUi(ui)), at: storedAt });
  }
  return ui;
}

let saveTimer = null;
let pendingSave = null;
// Per page: the exact layout this tab last persisted, and when. A tab that has
// not changed its own layout must not overwrite a newer layout another tab
// wrote (two tabs share one origin/localStorage; the Mac client has its own
// store). Without this, closing or reloading an old tab flushed its stale
// in-memory layout over the other tab's newer one.
const layoutWriteState = new Map(); // workspaceKey(host, ws) -> {fingerprint, at}
const failedNativeWrites = new Set(); // workspaceKey(host, ws) whose save did not reach the shell
const savedAtOf = (hostID, wsId) => { const n = Number(store.get(storageSlot(LAYOUT_SAVED_AT, hostID, wsId), 0)); return Number.isFinite(n) ? n : 0; };
const layoutFingerprint = (ui) => JSON.stringify(ui);

export function persistUi(hostID, wsId, ui, at = Date.now()) {
  if (!wsId) return false;
  // A host the shell removed has had its page storage cleared (F9); a debounced
  // save captured before that must not write the keys back.
  if (!hostDirectory().has(hostID)) return false;
  if (layoutBlock) {
    bus.emit('layout-save-error', { hostID, wsId, message: layoutBlock.error || '布局归属未完成，原布局保持不变' });
    return false;
  }
  bus.emit('layout-saving', { hostID, wsID: wsId, contexts: ui.contexts });
  ui = persistableUi(ui);
  const fingerprint = layoutFingerprint(ui);
  const key = workspaceKey(hostID, wsId);
  const previous = layoutWriteState.get(key);
  const storedAt = savedAtOf(hostID, wsId);
  if (staleLayoutWrite({ storedAt, lastWriteAt: previous?.at || 0, fingerprint, lastFingerprint: previous?.fingerprint || '' })) {
    // The record on disk is newer than our last write and this tab has made no
    // layout change since then. Leave the other client's record alone.
    return true;
  }
  if (previous && previous.fingerprint === fingerprint && !failedNativeWrites.has(key) && storedAt <= previous.at) {
    return true;
  }
  const slot = storageSlot(LAYOUT_WS, hostID, wsId);
  if (store.unreadable(slot)) {
    // The last successful record and timestamp stay untouched.
    bus.emit('layout-save-error', { hostID, wsId, message: '这个工作区保存的布局无法读取，原记录保持不变，本页的布局改动不会保存' });
    return false;
  }
  let wrote = false;
  if (typeof store.setRaw === 'function') {
    wrote = store.setRaw(slot, fingerprint);
  } else {
    try { localStorage.setItem(slot, fingerprint); wrote = true; } catch { wrote = false; }
  }
  if (!wrote) {
    // The last successful record and timestamp stay untouched.
    bus.emit('layout-save-error', { hostID, wsId, message: '浏览器拒绝保存布局（存储空间不足或被禁用），上次保存仍然保留' });
    return false;
  }
  // Keep actual edits newer than the native mirror even if the clock moved
  // backwards. The stale-tab check above still protects unchanged layouts.
  at = Math.max(at, storedAt + 1);
  store.set(storageSlot(LAYOUT_SAVED_AT, hostID, wsId), at);
  layoutWriteState.set(key, { fingerprint, at });
  // The Mac shell gets the same host-scoped mirror; outside the shell this is a no-op.
  const nativeOK = publishNativeLayout({ hostID, wsId, ui, savedAt: at });
  layoutSaved(hostID, wsId, ui); // loomd's per-device copy (FT28-03)
  if (inNativeShell() && !nativeOK) {
    failedNativeWrites.add(key);
    bus.emit('layout-save-error', { hostID, wsId, message: 'Mac 未能保存该远程的布局副本；本地浏览器里的布局仍然保留' });
    return false;
  }
  if (inNativeShell()) failedNativeWrites.delete(key);
  return true;
}

function flushPending() {
  if (!pendingSave) return true;
  const p = pendingSave;
  pendingSave = null;
  return persistUi(p.hostID, p.wsId, p.ui, p.at);
}

// Debounced for focus/drag churn; the captured host, workspace id and UI object
// mean a timer cannot write one workspace's layout under another's key.
export function saveUi() {
  if (!app.wsId || layoutBlock) return;
  pendingSave = { hostID: app.hostId, wsId: app.wsId, ui: app.ui, at: Date.now() };
  clearTimeout(saveTimer);
  saveTimer = setTimeout(() => { saveTimer = null; flushPending(); }, 250);
}

export function saveUiNow() {
  clearTimeout(saveTimer);
  saveTimer = null;
  let ok = true;
  const p = pendingSave;
  pendingSave = null;
  if (p && (!app.wsId || p.hostID !== app.hostId || p.wsId !== app.wsId || p.ui !== app.ui)) ok = persistUi(p.hostID, p.wsId, p.ui, p.at) && ok;
  if (app.wsId) ok = persistUi(app.hostId, app.wsId, app.ui, Date.now()) && ok;
  return ok;
}

export function rememberWorkspace(id, hostID = activeHostID()) {
  if (layoutBlock || !hostDirectory().has(hostID)) return false;
  store.set(storageSlot(LAYOUT_LAST_WS, hostID), id);
  store.set(storageSlot(LAYOUT_LAST_WS_SAVED_AT, hostID), Date.now());
  return true;
}

// Save only the fields this page changed, merged into the record as it is
// stored now. Another window may have changed other fields since this page
// read them; writing the whole in-memory object would roll those back (the
// global sidebar width was the visible case).
export function saveSettings() {
  const stored = store.peek(SETTINGS_KEY, null);
  const prev = stored && typeof stored === 'object' && !Array.isArray(stored) ? stored : {};
  const merged = mergeSettings(prev, app.settings, [...settingsWrites]);
  let persisted = true;
  if (!store.set(SETTINGS_KEY, merged)) {
    // The pending fields stay pending: a later save retries them.
    persisted = false;
    const message = store.unreadable(SETTINGS_KEY)
      ? '保存的设置无法读取，原值保持不变，本次修改只在本页有效'
      : '浏览器拒绝保存设置（存储空间不足或被禁用）';
    bus.emit('settings-save-error', { message });
  } else {
    // The page now runs on the record it wrote, other windows' fields included.
    // Write the raw value, not through the proxy: these are not local edits.
    Object.assign(settingsValue, merged);
    sanitizeStoredSettings(settingsValue);
    settingsWrites.clear();
  }
  bus.emit('settings', app.settings, { persisted });
}

// Another window of this origin saved settings. Take its fields, keep the ones
// this page changed and has not saved, and let the layout redraw (main.js) so
// a width changed elsewhere shows here at once.
window.addEventListener('storage', (event) => {
  if (!event || event.key !== SETTINGS_KEY || typeof event.newValue !== 'string') return;
  if (store.unreadable(SETTINGS_KEY)) return;
  let record;
  try { record = JSON.parse(event.newValue); } catch { return; }
  if (!record || typeof record !== 'object' || Array.isArray(record)) return;
  const sanitized = sanitizeStoredSettings({ ...record }, { onlyPresent: true });
  const applied = applyExternalSettings(settingsValue, sanitized, settingsWrites);
  if (!applied.length) return;
  bus.emit('settings', app.settings);
  bus.emit('settings-external', { keys: applied });
});

// per-context terminal layout
export function ctxUi(key) {
  if (!key) return null;
  let c = app.ui.contexts[key];
  if (!c) { c = { tabs: [], active: null, lastRoot: null }; app.ui.contexts[key] = c; }
  return c;
}

export const newEditorTabID = () => Array.from(globalThis.crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('');
export function ensureEditorTabs(ws, key = app.ui.ctx) {
  if (!ws) return null;
  if (app.ui.editorTabs) return app.ui.editorTabs;
  const state = { tabs: [], active: null, manual: true };
  // No stored tabs: one default editor for the current context, never one per root.
  const open = editorOpensByDefault(ws, key);
  const root = editorDefaultRoot(ws, key, app.ui.contexts[key]?.lastRoot);
  const roots = editorUsesAllRoots(ws, key) ? editorRoots(ws, key) : root && ws.roots.some(r => r.path === root) ? [root] : [];
  if (open && roots.length) {
    const tab = { id: newEditorTabID(), title: roots.length === 1 ? roots[0].split('/').filter(Boolean).pop() || '/' : key.slice(5), context: key, roots };
    state.tabs.push(tab); state.active = tab.id;
  }
  app.ui.codeHidden = !open;
  app.ui.editorTabs = state;
  return state;
}

export const layoutBlockStatus = () => layoutBlock;

// Retry the ownership transition after the browser storage becomes usable.
// A successful retry reloads the page in main.js so the recovered layout, not
// the temporary empty/default UI, is what gets used and saved next.
export function retryLayoutOwnership() {
  const res = hydrateNativeLayout();
  if (res.blocked) { layoutBlock = res; return layoutBlock; }
  layoutBlock = null;
  return res;
}

// Before the first loadUi: a host-scoped snapshot from the shell fills a fresh
// origin (changed tunnel port). A newer local record always wins.
const hydrated = hydrateNativeLayout();
if (hydrated.blocked) {
  layoutBlock = hydrated;
  // Published after main.js has registered its listeners.
  setTimeout(() => {
    if (layoutBlock) bus.emit('layout-owner-error', { ...layoutBlock, retry: retryLayoutOwnership });
  }, 0);
}

// Closing a browser page may skip beforeunload (WebKit); all three lifecycle
// signals flush the latest state. The Mac shell also calls this directly with
// a request id; the ordered `layoutFlush` message is the native barrier that
// says every preceding layoutSave for this flush has been delivered.
// Other write-behind page records (the boot snapshot) flush at the same
// moments; they never take part in the shell's layout barrier result.
const flushHooks = [];
export const onLayoutFlush = (fn) => { flushHooks.push(fn); };
const runFlushHooks = () => { for (const fn of flushHooks) { try { fn(); } catch (e) { console.warn(e); } } };
const flushLayout = () => { runFlushHooks(); const saved = saveUiNow(); flushLayoutSync(); return saved && failedNativeWrites.size === 0; };
const flushLayoutForShell = (id) => {
  const saved = flushLayout();
  const host = typeof window !== 'undefined' && typeof window.loomNative?.hostID === 'string' ? window.loomNative.hostID : null;
  if (typeof id === 'string' && id && host) post({ type: 'layoutFlush', hostID: host, flushID: id, ok: saved });
  return saved;
};
window.addEventListener('beforeunload', flushLayout);
window.addEventListener('pagehide', flushLayout);
document.addEventListener('visibilitychange', () => { if (document.hidden) flushLayout(); });
window.__loomFlushLayout = flushLayoutForShell;
