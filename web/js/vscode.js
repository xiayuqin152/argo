// Workspace-owned editor tabs. Logical tab ids persist. The private server
// scope of a tab's iframe is seeded by a per-client seed for that tab (E-01),
// so an iframe rebuilt by this client (reload, upgrade, page rebuild) reopens
// the same VS Code workspace and VS Code restores its editors. Only one page
// at a time owns the persisted seeds (a Web Lock); a second page of the same
// browser, or a browser without Web Locks, seeds every iframe afresh as
// before. Hidden tabs keep their native buffers.
import { keyHeaders, keyPath, ensureEditorKey, EDITOR_KEY_MISSING } from './page-key.js';
import { h, morph, bus, icon, basename, asset, store } from './util.js';
import { apiFor, SLOW_READ_TIMEOUT_MS } from './api.js';
import { app, ensureEditorTabs, newEditorTabID, saveUi, refreshProjectViews, focusRef, stillFocused } from './state.js';
import { navigationIntent } from './navigation.js';
import { activeHostID, clientFor, pageHostID, pageOrigin } from './host-client.js';
import { MAX_EDITOR_TABS, MAX_EDITOR_FRAMES, editorLimits } from './layout-model.js';
import { contextRoots, contextLabel, rootKey, editorUsesAllRoots, editorTabForPath } from './contexts.js';
import { expectWindow, expectWindowPending, clearExpectedWindow, expectedWindowID, sendToCode, onBridge, onWindowsChange, connectionForScope } from './vsbridge.js';
import { editorFrameURL, EditorSessions } from './editor-origin.js';
import { inNativeShell } from './bridge.js';
import { hostView } from './hosts.js';
import { planUnload, nextUnloadAt, releaseOrder, EDITOR_UNLOAD, editorUnloadPolicy } from './editor-unload-model.js';
import { toast, pickFolder, contextMenu, noProjectState, toastError } from './ui.js';
import { registerRelease } from './release-background.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { dependencyInstallView } from './dependency-install.js';
import { hasCap, CAP, boot } from './caps.js';
import { deferRender } from './press.js';
import { editorBootGate } from './editor-boot-gate.js';
import { effectiveAppearance } from './appearance.js';

if (!document.querySelector('link[data-loom="editor-tabs"]')) document.head.append(h('link', { rel: 'stylesheet', href: asset('/css/editor-tabs.css'), dataset: { loom: 'editor-tabs' } }));
let el, dirSlot, tabsEl, bodyEl, offEl, titleEl, focusBtn, tabsObserver;
let lastFocusState = null, lastActiveTabId = null, lastTabsKey = null, lastTabsWidth = 0, revealRaf = 0;
let editorHealth = typeof boot?.vscode === 'boolean' ? boot : null;
let editorHealthHost = editorHealth ? pageHostID() : null;
// Boot and URL readiness supply editor availability without another health read (N13).
let bootEditorState = true;
export function setEditorHealth(hl, { boot = false } = {}) { editorHealth = hl; editorHealthHost = activeHostID(); if (boot) bootEditorState = true; }
export const endBootEditorState = () => { bootEditorState = false; };
export const hasEditor = () => hasCap(CAP.editor);
const notInstalled = (health) => health?.vscode === false;
const frames = new Map(); // hostID|ws|logical tab id -> actual iframe identity
// Editor attempts exist only while a diagnostic sample is active. Each handle
// belongs to one frame/token and detaches on every terminal path, so late work
// cannot write into a later sample or into a replacement frame.
function createEditorTiming() {
  let active = null;
  const finish = (handle, outcome, at) => {
    if (!handle || handle.done || active !== handle.session) return;
    handle.done = true;
    handle.record.outcome = outcome;
    handle.record.ended = at ?? performance.now();
    if (handle.owner.editorTiming === handle) handle.owner.editorTiming = null;
    handle.session.pending.delete(handle);
  };
  const api = {
    start() {
      if (active) api.stop();
      active = { records: [], pending: new Set() };
    },
    stop() {
      if (!active) return [];
      const session = active;
      for (const handle of [...session.pending]) finish(handle, 'pending');
      active = null;
      return session.records;
    },
    open(frame) {
      if (!active || !frame?.token) return;
      const record = { token: frame.token, open: performance.now(), src: null, load: null, present: null, ended: null, outcome: null };
      const handle = { session: active, owner: frame, record, done: false };
      active.records.push(record);
      active.pending.add(handle);
      frame.editorTiming = handle;
    },
    mark(frame, phase) {
      const handle = frame?.editorTiming;
      if (!handle || handle.done || active !== handle.session) return;
      if (phase === 'present') {
        const at = performance.now();
        handle.record.present = at;
        finish(handle, 'presented', at);
      } else if ((phase === 'src' || phase === 'load') && handle.record[phase] === null) {
        handle.record[phase] = performance.now();
      }
    },
    finish(frame, outcome) { finish(frame?.editorTiming, outcome); },
  };
  return api;
}
export const editorTiming = createEditorTiming();
const closing = new Set();
const reviews = new Map(), reviewPending = new Map();
const dismissed = new Set(); // host id -> its one-time empty state was closed
let shown = null, reviewSeq = 0;
const frameKey = (hostID, ws, tab) => `${hostID}|${ws}|${tab.id}`;
const frameKeyFor = (f) => frameKey(f.hostID, f.ws, f.tab);

// Only the first presentation waits for the actual VS Code theme. An iframe
// load or bridge hello can precede remote configuration/theme initialization.
// This deadline fails visibly; it never authorizes displaying the old theme.
const EDITOR_APPEARANCE_TIMEOUT_MS = 15000;
function frameIsCurrent(f) {
  return frames.get(frameKeyFor(f)) === f && shown === frameKeyFor(f)
    && f.hostID === activeHostID() && f.ws === app.wsId && !app.ui.codeHidden
    && (app.settings.rightPanel || 'files') === 'editor';
}
function stopFrameOpening(f) {
  if (f.local || f.url || f.failed || f.installView) return;
  f.stale = true; // showing it again starts a fresh frame intent
  f.opening.abort();
  editorTiming.finish(f, 'cancelled');
}
function stopFrameAppearance(f) {
  const check = f.appearanceCheck;
  f.appearanceCheck = null;
  if (!check) return;
  check.off();
  clearTimeout(check.timer);
  clearTimeout(check.startupTimer);
  check.controller.abort();
}
function presentFrame(f) {
  const check = f.appearanceCheck;
  if (!check?.confirmed || !f.loaded || !frameIsCurrent(f) || f.wrap.hidden) return;
  if (check.mode !== effectiveAppearance()) { beginFrameAppearance(f, true); return; }
  f.presented = true;
  stopFrameAppearance(f);
  f.iframe.style.visibility = '';
  f.skel.remove();
  editorTiming.mark(f, 'present'); // JS visibility, not a native paint claim
  bus.emit('vscode-loaded', f.ctx);
}
function beginFrameAppearance(f, changed = false) {
  if (f.presented || f.failed || !f.url || !frameIsCurrent(f) || f.wrap.hidden) return;
  if (f.appearanceCheck && !changed) return; // needWindow/show must not restart the wait
  stopFrameAppearance(f);
  const check = { mode: effectiveAppearance(), controller: new AbortController(), window: null, confirmed: false };
  f.appearanceCheck = check; // this object is the request generation
  const current = () => f.appearanceCheck === check && frameIsCurrent(f) && !f.wrap.hidden;
  const fail = (error) => { if (current()) frameOpenError(f, error); };
  const probe = () => {
    if (!current()) { if (f.appearanceCheck === check) stopFrameAppearance(f); return; }
    const c = connectionForScope(f.ctx, f.scope, f.roots, f.since, f.host);
    if (check.window) {
      if (!c || c.window !== check.window) fail(new Error('编辑器连接已变化，请重试'));
      return;
    }
    if (!c) return; // the startup deadline covers this frame's exact connection
    check.window = c.window;
    f.window = c.window; f.host ||= c.host;
    check.timer = setTimeout(() => fail(new Error('VS Code 配色初始化超时，请重试')), EDITOR_APPEARANCE_TIMEOUT_MS);
    apiFor(f.hostID).editorWindow({ ws: f.ws, context: f.ctx, window: c.window, folders: [...f.roots],
      action: 'status', appearance: check.mode }, { signal: check.controller.signal }).then((status) => {
      if (!current()) return;
      if (check.mode !== effectiveAppearance()) { beginFrameAppearance(f, true); return; }
      const now = connectionForScope(f.ctx, f.scope, f.roots, f.since, f.host);
      if (!now || now.window !== check.window) { fail(new Error('编辑器连接已变化，请重试')); return; }
      if (status?.appearance !== check.mode) { fail(new Error('VS Code 配色尚未就绪，请重试')); return; }
      check.confirmed = true;
      clearTimeout(check.timer);
      presentFrame(f);
    }, fail);
  };
  check.off = bus.on('vscode-windows', probe);
  // The server socket may take 60s; use the existing slow-read budget for
  // document/extension startup. An online window gets its own full RPC budget.
  check.startupTimer = setTimeout(() => {
    if (!check.window || !f.loaded) fail(new Error('VS Code 启动超时，请重试'));
  }, SLOW_READ_TIMEOUT_MS);
  probe();
}
bus.on('appearance', () => { for (const f of frames.values()) beginFrameAppearance(f, true); });
const stopInactiveAppearance = () => { for (const f of frames.values()) if (!frameIsCurrent(f)) { stopFrameOpening(f); stopFrameAppearance(f); } };
bus.on('host', stopInactiveAppearance);
bus.on('workspace', stopInactiveAppearance);
// End startup appearance handling. Normal live theme changes use VS Code's media listener.
// E-01 seeds: frameKey -> seed, persisted for the page that holds the lock.
const SEEDS_KEY = 'loom.editorSeeds';
let seedLockRequestedAt = null;
let seedLockAt = null; // performance.now() when this page got the seeds (null: not, or not yet)
const seedsOwned = (async () => {
  try {
    if (!globalThis.navigator?.locks?.request) return false;
    // A reloading page releases the lock as it unloads, a moment after the
    // new page asks; wait briefly. A second live page gives up and seeds
    // its iframes afresh.
    return await new Promise((resolve) => {
      seedLockRequestedAt = performance.now();
      navigator.locks.request('argo-editor-seeds', { signal: AbortSignal.timeout(3000) }, () => {
        seedLockAt = performance.now();
        resolve(true);
        return new Promise(() => {}); // held for this page's lifetime
      }).catch(() => resolve(false));
    });
  } catch { return false; }
})();
const seedPattern = /^[A-Za-z0-9_-]{1,64}$/;
async function frameSeed(key) {
  if (!await seedsOwned) return newEditorTabID();
  const seeds = store.get(SEEDS_KEY, {});
  let seed = seeds && typeof seeds === 'object' && !Array.isArray(seeds) ? seeds[key] : null;
  if (typeof seed !== 'string' || !seedPattern.test(seed)) {
    seed = newEditorTabID();
    store.set(SEEDS_KEY, { ...(seeds && typeof seeds === 'object' && !Array.isArray(seeds) ? seeds : {}), [key]: seed });
  }
  return seed;
}
// ---------- E-02: unload idle hidden iframes ----------
// Each frame remembers its own connection while the bridge lists it, so its
// unsaved state can still be asked after the bridge moved to another
// workspace.
onWindowsChange(() => {
  for (const f of frames.values()) {
    if (f.hostID !== activeHostID() || f.ws !== app.wsId || !f.scope) continue;
    const c = connectionForScope(f.ctx, f.scope, f.roots, f.since, f.host);
    if (!c) continue;
    // BG61-02: conflicts belong to a connection; a new one re-announces its own.
    if (f.window && c.window !== f.window && f.conflicts?.size) { f.conflicts.clear(); renderBar(); }
    f.window = c.window; f.host ||= c.host;
  }
});
const resolveUnloadPolicy = () => {
  const p = typeof editorUnloadPolicy === 'function' ? editorUnloadPolicy(app.settings?.performanceMode) : null;
  return p && typeof p.maxHidden === 'number' ? p : EDITOR_UNLOAD;
};
let customUnloadPolicy = null;
let unloadPolicy = resolveUnloadPolicy();
let unloadTimer = 0, unloading = false;
export function setUnloadPolicy(p) {
  customUnloadPolicy = p ? { ...EDITOR_UNLOAD, ...p } : null;
  unloadPolicy = customUnloadPolicy || resolveUnloadPolicy();
  scheduleUnload();
} // e2e only
function syncUnloadPolicy() {
  if (customUnloadPolicy) return;
  const next = resolveUnloadPolicy();
  if (next.idleMs === unloadPolicy.idleMs && next.maxHidden === unloadPolicy.maxHidden) return;
  unloadPolicy = next;
  scheduleUnload();
}
bus.on('performance-mode', syncUnloadPolicy);
bus.on('settings', syncUnloadPolicy);
const isLive = f => !!f.url && f.iframe.src !== 'about:blank';
const shownAt = new Map(); // frameKey -> when its tab was last shown (outlives an unloaded frame)
// BG103-01: frames this page unloaded after their window said nothing is
// unsaved. An unloaded tab not in here (after a reload, say) is unknown.
const cleanUnloaded = new Set();
function unloadView() {
  return [...frames].map(([key, f]) => ({ key, live: isLive(f), shown: key === shown && !f.wrap.hidden,
    review: reviews.has(key) || closing.has(key), hiddenAt: f.hiddenAt ?? Infinity, lastShown: shownAt.get(key) || 0 }));
}
async function frameDirty(key) {
  const f = frames.get(key);
  if (!f?.window) return null; // never connected (or not yet): unknown, kept
  try {
    const st = await apiFor(f.hostID).editorWindow({ ws: f.ws, context: f.ctx, window: f.window, folders: f.roots, action: 'status' });
    return typeof st?.dirty === 'number' ? st.dirty > 0 : null;
  } catch { return null; }
}
async function unloadIdle() {
  if (unloading) return;
  unloading = true;
  let evicted = 0;
  try {
    const view = unloadView();
    for (const key of await planUnload(view, Date.now(), unloadPolicy, frameDirty)) {
      const f = frames.get(key), before = view.find(v => v.key === key);
      // Still the same frame, still hidden since the plan was made.
      if (!f || shown === key || f.hiddenAt !== before.hiddenAt || closing.has(key) || reviews.has(key)) continue;
      evict(key); cleanUnloaded.add(key); evicted++; // the logical tab and its seed stay; showing it reopens the same workspace
    }
  } finally { unloading = false; scheduleUnload({ backoff: evicted === 0 }); }
}
function scheduleUnload({ backoff = false } = {}) {
  clearTimeout(unloadTimer); unloadTimer = 0;
  const view = unloadView();
  const hidden = view.filter(v => v.live && !v.shown && !v.review).length;
  const idleAt = nextUnloadAt(view, unloadPolicy);
  const now = Date.now();
  // When hidden > maxHidden (or an idle deadline already passed) but dirty or
  // disconnected frames prevented any eviction, back off instead of spinning
  // at 0 ms and hammering editorWindow status checks.
  const at = hidden > unloadPolicy.maxHidden
    ? (backoff ? Math.min(idleAt, now + 60_000) : now)
    : (backoff && idleAt <= now ? now + 60_000 : idleAt);
  if (at !== Infinity) unloadTimer = setTimeout(unloadIdle, Math.max(0, at - now));
}
function markHidden(f) { if (f.hiddenAt == null) f.hiddenAt = Date.now(); }

// E-09: loom-bridge reports a file whose disk copy changed under unsaved
// edits (and when that is over); only the frame owning that connection keeps it.
onBridge('conflict', (m, meta) => {
  if (typeof m.path !== 'string' || typeof m.window !== 'string') return;
  const hostID = meta?.hostID || activeHostID();
  let updated = false;
  for (const f of frames.values()) {
    if (f.hostID !== hostID || (meta?.wsId && f.ws !== meta.wsId) || f.window !== m.window || f.ctx !== m.context) continue;
    f.conflicts ||= new Set();
    if (m.on) {
      if (!f.conflicts.has(m.path)) { f.conflicts.add(m.path); updated = true; }
    } else if (f.conflicts.delete(m.path)) {
      updated = true;
    }
  }
  if (updated) renderBar();
});

// ---------- E-07: the editor server restarted ----------
// An iframe loaded from an earlier openvscode-server cannot reconnect (VS
// Code shows 「无法重新连接」). Reload the shown one now and the hidden ones
// when they are shown; E-01 reopens the same workspace, and VS Code restores
// its editors and unsaved buffers from browser storage.
onBridge('vscodeServer', (m, meta) => {
  if (typeof m.server !== 'string' || !m.server) return;
  const hostID = meta?.hostID || activeHostID();
  for (const [key, f] of frames) {
    if (f.hostID !== hostID || !isLive(f) || f.server === m.server) continue;
    if (!f.server) { f.server = m.server; continue; } // opened before the server ran: this is the one it loaded from
    f.stale = true;
    if (key === shown && !f.wrap.hidden) { evict(key); show(); }
  }
});
async function forgetSeed(key) {
  if (!await seedsOwned) return;
  const seeds = store.get(SEEDS_KEY, {});
  if (seeds && typeof seeds === 'object' && key in seeds) { delete seeds[key]; store.set(SEEDS_KEY, seeds); }
}
async function forgetHostSeeds(hostID) {
  if (!hostID || !await seedsOwned) return;
  const seeds = store.get(SEEDS_KEY, {});
  if (!seeds || typeof seeds !== 'object' || Array.isArray(seeds)) return;
  const prefix = `${hostID}|`;
  const next = { ...seeds };
  let removed = false;
  for (const k of Object.keys(next)) {
    if (k.startsWith(prefix)) { delete next[k]; removed = true; }
  }
  if (removed) store.set(SEEDS_KEY, next);
}
const state = () => ensureEditorTabs(app.ws);
const activeTab = () => state()?.tabs.find(t => t.id === state().active) || null;
function sameFolders(a, b) {
  if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
  let sameOrder = true;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) { sameOrder = false; break; }
  }
  if (sameOrder) return true;
  if (a.length <= 1) return false;
  const sa = [...a].sort(), sb = [...b].sort();
  for (let i = 0; i < sa.length; i++) if (sa[i] !== sb[i]) return false;
  return true;
}
const allowed = (ws, roots) => roots.length && roots.every(p => ws?.roots?.some(r => r.path === p));

// E_host sessions and refresh timers per host. Local workspaces keep the
// same-origin editor and never use either.
const sessions = new EditorSessions({ request: (hostID, force) => clientFor(hostID).editor(force, keyHeaders()), margin: 60_000, pageOrigin: pageOrigin() });
const renewTimers = new Map();
const RENEW_RETRY_MS = 15_000;
if (typeof window !== 'undefined') {
  window.addEventListener('loom:native', (event) => { sessions.ack(event?.detail); });
}

// A remote editor that cannot start is a state of the right column, not a
// toast on every show: one dismissible note per host per page session.
class EditorUnavailable extends Error {}
const clearRenew = (hostID) => { const t = renewTimers.get(hostID); if (t) clearTimeout(t); renewTimers.delete(hostID); };

function dropFailedFrame(f) {
  const key = frameKeyFor(f);
  if (frames.get(key) === f) evict(key);
}

function editorProblem(f, hostID, message) {
  if (dismissed.has(hostID)) { dropFailedFrame(f); return; }
  const box = h('div.code-off.editor-unavailable',
    h('p', '远程编辑器暂不可用'),
    h('p.settings-desc', message),
    h('div.row',
      h('button.btn.sm', { type: 'button', onclick: () => retryHost(hostID) }, '重试'),
      h('button.btn.sm', { type: 'button', onclick: () => { dismissed.add(hostID); dropFailedFrame(f); } }, '知道了')));
  f.skel.replaceWith(box);
  f.problem = box;
}

function retryHost(hostID) {
  dismissed.delete(hostID);
  sessions.forget(hostID);
  clearRenew(hostID);
  for (const [key, f] of [...frames]) {
    if (f.hostID !== hostID) continue;
    if (!f.url) evict(key);
    else if (f.failed && !f.presented) {
      // Retry confirmation in place: the loaded workbench may hold unsaved buffers.
      f.problem.replaceWith(f.skel);
      f.problem = null;
      f.failed = false;
    }
  }
  changed();
  if (hostID === activeHostID()) show();
}

// The credential is rotated before its own deadline, while the previous value
// is still valid for the overlap. A loaded workbench therefore keeps making
// requests with one valid cookie throughout. `ensure` without force already
// rotates once the renewal margin is reached; a visible page checks again in
// case a background timer was throttled.
function hasLiveRemoteFrame(hostID, origin = null) {
  const view = hostView(hostID);
  if (!view?.online) return false;
  return [...frames.values()].some((f) =>
    f.hostID === hostID
    && f.editorOrigin
    && f.url
    && !f.offline
    && (!view.editorOrigin || view.editorOrigin === f.editorOrigin)
    && (!origin || f.editorOrigin === origin));
}
async function renew(hostID) {
  if (!hasLiveRemoteFrame(hostID)) return;
  try {
    const session = await sessions.ensure(hostID);
    if (hasLiveRemoteFrame(hostID, session.origin)) scheduleRenewal(hostID, session);
  } catch {
    clearRenew(hostID);
    if (!hasLiveRemoteFrame(hostID)) return;
    const timer = setTimeout(() => {
      if (renewTimers.get(hostID) === timer) renewTimers.delete(hostID);
      const cached = sessions.peek(hostID);
      if (cached && hasLiveRemoteFrame(hostID, cached.origin)) scheduleRenewal(hostID, cached);
    }, RENEW_RETRY_MS);
    renewTimers.set(hostID, timer);
  }
}
function scheduleRenewal(hostID, session) {
  clearRenew(hostID);
  const delay = Math.max(1_000, session.renewAt - Date.now());
  renewTimers.set(hostID, setTimeout(() => renew(hostID), delay));
}
if (typeof document !== 'undefined') {
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState !== 'visible') return;
    for (const hostID of new Set([...frames.values()].filter((f) => f.editorOrigin).map((f) => f.hostID))) {
      if (hasLiveRemoteFrame(hostID)) renew(hostID);
    }
  });
}

// A host that dropped (or was re-registered on a new E_host) leaves the old
// editor origin closed. The iframe keeps its content and native buffers; a
// top bar explains the state and does not cover the editor, so dirty text can
// still be selected and copied. Reloading always goes through the native
// status/close flow first.
function noticeBar(text, actionLabel, action) {
  return h('div.editor-notice', { role: 'status' },
    h('span', text),
    action && actionLabel ? h('button.btn.sm', { type: 'button', onclick: action }, actionLabel) : '');
}

async function reloadHost(hostID) {
  const items = [...frames].filter(([, f]) => f.hostID === hostID);
  const keys = items.map(([key]) => key);
  if (keys.some((key) => closing.has(key))) return false;
  const isShownFrame = (f) => frames.get(shown) === f && f.hostID === activeHostID() && app.wsId === f.ws && !f.wrap.hidden;
  const bgItems = items.filter(([, f]) => !isShownFrame(f));
  const shownItems = items.filter(([, f]) => isShownFrame(f));
  for (const key of keys) closing.add(key);
  renderBar();
  try {
    // Phase 1: read-only status preflight on presented background frames so a
    // dirty/unreachable background tab or cancelled Save prompt never wipes
    // open editor tabs in other background workbenches.
    for (const [key, f] of bgItems) {
      if (frames.get(key) !== f || !f.url || !f.presented) continue;
      let clean = false;
      try { clean = await preflightBackgroundClose(f); }
      catch (e) { toast('无法重新加载编辑器：' + e.message, 'err'); return false; }
      if (!clean) { toast('编辑器还有未保存内容或关闭被取消，已保留窗口', 'warn'); return false; }
    }
    const closedFrames = new Set();
    // Phase 2: close shown frame first (may prompt Save / Don't Save / Cancel).
    for (const [key, f] of shownItems) {
      if (frames.get(key) !== f) continue;
      if (f.url && f.presented) {
        let closed = false;
        try { closed = await closeWindow(f, { background: false, hostScoped: true }); }
        catch (e) { toast('无法重新加载编辑器：' + e.message, 'err'); return false; }
        if (!closed) { toast('编辑器还有未保存内容或关闭被取消，已保留窗口', 'warn'); return false; }
        closedFrames.add(f);
      }
    }
    // Phase 3: close presented background frames, verify no concurrent frame
    // opened/presented on hostID during awaits, and evict atomically.
    const toEvict = [...shownItems];
    for (const [key, f] of bgItems) {
      if (frames.get(key) !== f) continue;
      if (f.url && f.presented) {
        let closed = false;
        try { closed = await closeWindow(f, { background: true, hostScoped: true }); }
        catch (e) { toast('无法重新加载编辑器：' + e.message, 'err'); return false; }
        if (!closed) { toast('编辑器还有未保存内容或关闭被取消，已保留窗口', 'warn'); return false; }
        closedFrames.add(f);
      }
      toEvict.push([key, f]);
    }
    const planned = new Map(toEvict);
    for (const [key, f] of frames) {
      if (f.hostID !== hostID) continue;
      if (planned.get(key) !== f || (f.presented && !closedFrames.has(f))) {
        toast('编辑器状态已变化，已取消重新加载并保留窗口', 'warn');
        return false;
      }
    }
    for (const [key, f] of toEvict) {
      if (frames.get(key) === f) evict(key);
    }
    sessions.forget(hostID);
    clearRenew(hostID);
    dismissed.delete(hostID);
    changed();
    if (hostID === activeHostID()) await show();
    return true;
  } finally {
    for (const key of keys) closing.delete(key);
    renderBar();
  }
}

function setNotice(f, kind, text, actionLabel, action) {
  if (f.offline && f.offlineKind === kind) return;
  f.offline?.remove();
  f.offlineKind = kind;
  f.offline = noticeBar(text, actionLabel, action);
  f.wrap.append(f.offline);
}

function hostStateChanged() {
  for (const [key, f] of [...frames]) {
    if (!f.editorOrigin) continue;
    const view = hostView(f.hostID);
    const online = !!view?.online;
    const originChanged = !!(view?.editorOrigin && view.editorOrigin !== f.editorOrigin);
    if (!online || originChanged) {
      if (!f.presented && !f.failed) frameOpenError(f, new Error(online ? '编辑器来源已变化，请重试' : '远程已离线，请恢复连接后重试'));
      sessions.forget(f.hostID);
      clearRenew(f.hostID);
      if (online && !f.loaded) { evict(key); if (f.hostID === activeHostID()) show(); continue; }
      if (online) {
        setNotice(f, 'changed', '远程已重新连接，编辑器来源已变化。重新加载会先按原生流程处理未保存内容；无法确认时保留窗口。',
          '重新加载', () => reloadHost(f.hostID));
      } else {
        setNotice(f, 'offline', '远程已离线，编辑器暂时不可用。恢复连接后可重新加载。');
      }
      continue;
    }
    if (!f.offline) continue;
    f.offline.remove();
    f.offline = null;
    f.offlineKind = null;
    if (!f.loaded) { evict(key); if (f.hostID === activeHostID()) show(); continue; }
    setNotice(f, 'changed', '远程已重新连接，编辑器来源已变化。重新加载会先按原生流程处理未保存内容；无法确认时保留窗口。',
      '重新加载', () => reloadHost(f.hostID));
  }
}
bus.on('hosts', hostStateChanged);

export function retireHost(hostID) {
  if (!hostID) return;
  const prefix = `${hostID}|`;
  for (const [key, f] of [...frames]) {
    if (f.hostID === hostID) evict(key);
  }
  for (const key of [...shownAt.keys()]) {
    if (key.startsWith(prefix)) shownAt.delete(key);
  }
  for (const key of [...cleanUnloaded]) {
    if (key.startsWith(prefix)) cleanUnloaded.delete(key);
  }
  dismissed.delete(hostID);
  sessions.forget(hostID);
  clearRenew(hostID);
  if (editorHealthHost === hostID) {
    editorHealth = null;
    editorHealthHost = null;
  }
  void forgetHostSeeds(hostID);
  scheduleUnload();
}

export function retireWorkspace(hostID, wsID) {
  if (!hostID || !wsID) return;
  const prefix = `${hostID}|${wsID}|`;
  for (const [key, f] of [...frames]) {
    if (f.hostID === hostID && f.ws === wsID) evict(key);
  }
  for (const key of [...shownAt.keys()]) {
    if (key.startsWith(prefix)) shownAt.delete(key);
  }
  for (const key of [...cleanUnloaded]) {
    if (key.startsWith(prefix)) cleanUnloaded.delete(key);
  }
  scheduleUnload();
}

function pruneMissingWorkspaces(hostID, workspaces) {
  if (!hostID || !Array.isArray(workspaces)) return;
  const present = new Set(workspaces.map((w) => w?.id).filter(Boolean));
  const missing = new Set();
  for (const f of frames.values()) {
    if (f.hostID === hostID && !present.has(f.ws)) missing.add(f.ws);
  }
  const prefix = `${hostID}|`;
  for (const key of shownAt.keys()) {
    if (!key.startsWith(prefix)) continue;
    const ws = key.slice(prefix.length).split('|')[0];
    if (ws && !present.has(ws)) missing.add(ws);
  }
  for (const key of cleanUnloaded) {
    if (!key.startsWith(prefix)) continue;
    const ws = key.slice(prefix.length).split('|')[0];
    if (ws && !present.has(ws)) missing.add(ws);
  }
  for (const wsID of missing) retireWorkspace(hostID, wsID);
}

bus.on('hosts-removed', (ids) => { for (const id of ids || []) retireHost(id); });
bus.on('workspace-deleted', ({ hostID, wsID } = {}) => retireWorkspace(hostID, wsID));
bus.on('workspace-lists', () => pruneMissingWorkspaces(activeHostID(), app.workspaces));
bus.on('workspace-list-read', ({ hostID, workspaces } = {}) => pruneMissingWorkspaces(hostID, workspaces));

function revealActive() {
  if (!tabsEl || app.ui.codeHidden || (app.settings.rightPanel || 'files') !== 'editor') return;
  tabsEl.querySelector('[aria-selected="true"]')?.parentElement?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
}
function scheduleRevealActive() {
  if (typeof requestAnimationFrame !== 'function') { revealActive(); return; }
  if (revealRaf) return;
  revealRaf = requestAnimationFrame(() => {
    revealRaf = 0;
    revealActive();
  });
}

export function initCode(node) {
  el = node;
  lastFocusState = false;
  lastActiveTabId = null;
  lastTabsKey = null;
  lastTabsWidth = 0;
  if (revealRaf && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(revealRaf);
  revealRaf = 0;
  tabsObserver?.disconnect();
  tabsObserver = null;
  titleEl = h('span.code-title', '代码');
  dirSlot = h('div.code-dir');
  tabsEl = h('div.code-tabs', { role: 'tablist', 'aria-label': '编辑器标签' });
  dirSlot.append(tabsEl);
  if (typeof ResizeObserver === 'function') {
    tabsObserver = new ResizeObserver((entries) => {
      const width = Math.round(entries[entries.length - 1]?.contentRect?.width ?? 0);
      if (width <= 0) { lastTabsWidth = 0; return; }
      if (width === lastTabsWidth) return;
      lastTabsWidth = width;
      scheduleRevealActive();
    });
    tabsObserver.observe(tabsEl);
  }
  focusBtn = h('button.icon-btn.code-focus-toggle', { type: 'button', title: '编辑器专注模式', 'aria-label': '编辑器专注模式', 'aria-pressed': 'false',
    onclick: () => bus.emit('toggle-code-focus') }, icon('maximize'));
  el.append(h('div.code-bar', { role: 'toolbar', 'aria-label': '编辑器' }, titleEl, dirSlot,
    h('div.code-tools',
      h('button.icon-btn', { type: 'button', title: '浏览工作区文件', 'aria-label': '浏览工作区文件', onclick: () => bus.emit('files-reveal') }, icon('files')),
      h('button.icon-btn.code-add', { type: 'button', title: '打开编辑器标签', 'aria-label': '打开编辑器标签', 'aria-haspopup': 'menu',
        onclick: (e) => { const r = e.currentTarget.getBoundingClientRect(); contextMenu(r.left, r.bottom + 2, openChoices().map(c => ({ label: c.label, title: c.title, onClick: c.run })), { anchor: e.currentTarget, label: '打开编辑器标签' }); } }, icon('plus')),
      h('button.icon-btn.code-reload', { type: 'button', title: '重新加载编辑器', 'aria-label': '重新加载编辑器', onclick: () => reload() }, icon('refresh')),
      focusBtn,
      h('button.icon-btn.code-more', { type: 'button', title: '更多', 'aria-label': '更多编辑器操作', 'aria-haspopup': 'menu', onclick: e => barMenu(e.currentTarget) }, icon('more')),
      h('button.icon-btn', { type: 'button', title: '收起编辑器', 'aria-label': '收起编辑器', onclick: () => bus.emit('toggle-code', false) }, icon('x')))));
  bodyEl = h('div.code-body');
  offEl = h('div.code-off', { hidden: true });
  bodyEl.append(offEl); el.append(bodyEl);
}

// WOW-10: a narrow editor column keeps the bar on one line; 「代码」 (leave
// review), reload and focus mode fold into ⋯ (editor-tabs.css @container code).
function barMenu(btn) {
  const tab = activeTab(), f = tab && frames.get(frameKey(activeHostID(), app.wsId, tab));
  const review = f && reviews.get(frameKey(activeHostID(), app.wsId, tab));
  const r = btn.getBoundingClientRect();
  contextMenu(r.left, r.bottom + 4, [
    ...(review ? [{ label: '返回代码（结束审阅）', icon: 'code', disabled: reviewPending.has(f.token), onClick: () => exitReview(f) }] : []),
    { label: '重新加载编辑器', icon: 'refresh', onClick: () => reload() },
    { label: app.ui.codeFocused ? '还原分栏' : '编辑器专注模式', icon: app.ui.codeFocused ? 'restore' : 'maximize', onClick: () => bus.emit('toggle-code-focus') },
  ], { anchor: btn, label: '编辑器操作' });
}

// Editor focus mode is a main.js layout decision; this bar only exposes the
// explicit enter/restore affordance and its state.
function updateFocusButton(on) {
  on = !!on;
  if (!focusBtn || lastFocusState === on) return;
  lastFocusState = on;
  focusBtn.setAttribute('aria-pressed', on ? 'true' : 'false');
  focusBtn.title = on ? '还原分栏' : '编辑器专注模式';
  focusBtn.setAttribute('aria-label', on ? '还原分栏' : '编辑器专注模式');
  focusBtn.replaceChildren(icon(on ? 'restore' : 'maximize'));
}
bus.on('code-focus', updateFocusButton);

function changed() {
  saveUi();
  bus.emit('editor-layout');
}
export const editorTab = () => hasEditor() ? activeTab() : null;
export function source() {
  if (!hasEditor()) return null;
  const f = frames.get(shown);
  if (!f || f.hostID !== activeHostID() || f.ws !== app.wsId || app.ui.codeHidden || f.wrap.hidden) return null;
  return { ws: f.ws, tabID: f.tab.id, context: f.ctx, token: f.token, scope: f.scope,
    window: expectedWindowID(f.ctx), folders: [...f.roots] };
}
export function sourceForMessage(msg) {
  const s = source();
  return s?.window && msg?.context === s.context && msg.window === s.window && sameFolders(msg.folders, s.folders) ? s : null;
}
export function sourceCurrent(s) {
  const now = source();
  return !!s && !!now?.window && ['ws', 'tabID', 'context', 'token', 'scope', 'window'].every(k => s[k] === now[k]) && sameFolders(s.folders, now.folders);
}

function renameTab(tab, button) {
  const input = h('input.code-tab-rename', { value: tab.title, maxlength: 200, 'aria-label': '编辑器标签名称', dataset: { localEnter: '1' } });
  const ime = createImeGuard();
  bindImeGuard(input, ime);
  let done = false, composing = false;
  const finish = (save) => {
    if (done) return; done = true;
    const title = input.value.trim();
    if (save && title && !/[\x00-\x1f\x7f]/.test(title)) {
      tab.title = title;
      const f = frames.get(frameKey(activeHostID(), app.wsId, tab)); if (f) f.iframe.title = `VS Code：${title}`;
      saveUi();
    }
    renderBar();
  };
  input.addEventListener('keydown', e => {
    e.stopPropagation();
    // IME candidate keys and the WebKit redispatch must not finish the rename.
    if (ime.ownsKeyDown(e)) return;
    if (e.key === 'Enter' || e.key === 'Escape') { e.preventDefault(); finish(e.key === 'Enter'); }
  });
  input.addEventListener('compositionstart', () => { composing = true; });
  input.addEventListener('compositionend', () => { composing = false; });
  input.addEventListener('blur', () => finish(true));
  button.replaceWith(input); input.focus(); input.select();
}
function renderBar() {
  if (!dirSlot || app.ui.codeHidden || (app.settings.rightPanel || 'files') !== 'editor') return;
  if (deferRender(renderBar)) return;
  updateFocusButton(!!app.ui.codeFocused);
  const s = state(), tab = activeTab(), f = tab && frames.get(frameKey(activeHostID(), app.wsId, tab));
  const review = f && reviews.get(frameKey(activeHostID(), app.wsId, tab));
  const nextTitle = review ? '审阅' : '代码';
  if (titleEl.textContent !== nextTitle) titleEl.textContent = nextTitle;
  const tabNodes = (s?.tabs || []).map((t) => {
    const button = h('button.code-tab', {
      key: 'tab', type: 'button', role: 'tab', 'aria-selected': t.id === s.active ? 'true' : 'false',
      tabIndex: t.id === s.active ? 0 : -1, title: t.roots.join('\n'), dataset: { editorTab: t.id },
      onclick: () => activateTab(t.id),
      ondblclick: (e) => renameTab(t, e.currentTarget),
      oncontextmenu: (e) => {
        e.preventDefault();
        const btn = e.currentTarget;
        contextMenu(e.clientX, e.clientY, [{ label: '重命名', onClick: () => renameTab(t, btn) }, { label: '关闭标签', onClick: () => closeTab(t.id) }]);
      },
      onkeydown: (e) => {
        if (e.key === 'F2') { e.preventDefault(); renameTab(t, e.currentTarget); }
        if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key)) {
          e.preventDefault();
          const cur = state();
          const i = cur?.tabs.findIndex(x => x.id === t.id) ?? -1, n = cur?.tabs.length || 0;
          if (i < 0 || !n) return;
          const next = e.key === 'Home' ? 0 : e.key === 'End' ? n - 1 : (i + (e.key === 'ArrowRight' ? 1 : n - 1)) % n;
          activateTab(cur.tabs[next].id);
          dirSlot.querySelector(`[data-editor-tab="${cur.tabs[next].id}"]`)?.focus();
        }
      },
    }, t.title);
    return h('div.code-tab-wrap', { key: t.id, role: 'presentation' }, button,
      h('button.icon-btn.code-tab-close', {
        key: 'close', type: 'button', title: `关闭 ${t.title}`, 'aria-label': `关闭编辑器标签 ${t.title}`,
        disabled: closing.has(frameKey(activeHostID(), app.wsId, t)), onclick: () => closeTab(t.id),
      }, icon('x')));
  });
  morph(tabsEl, tabNodes);
  dirSlot.classList.toggle('review-active', !!review);
  const barNodes = [tabsEl];
  // E-04: the editor keeps its own directory when the terminal context
  // changes (the user chose that), but offers the way over.
  // E-09: a file changed on disk under this window's unsaved edits.
  const conflict = f?.conflicts?.size ? [...f.conflicts] : null;
  if (conflict) barNodes.push(h('button.btn.sm.code-conflict', {
    key: 'conflict', type: 'button', title: conflict.join('\n') + '\n磁盘上的版本被 Agent 或其它程序改过；保存时选「覆盖」会丢掉它。点击对比你的版本和磁盘版本。',
    onclick: () => sendToCode({ type: 'compareSaved', context: f.ctx, path: conflict[0] }),
  }, `${basename(conflict[0])}${conflict.length > 1 ? ` 等 ${conflict.length} 个` : ''} 你和 Agent 都改了 · 对比`));
  const follow = !review && followTarget(tab);
  if (follow) barNodes.push(h('button.btn.sm.code-follow', {
    key: 'follow', type: 'button', title: `编辑器显示的是 ${tab.title}；终端在 ${follow.name}`, onclick: () => follow.go(),
  }, `切到 ${follow.name}`));
  if (review) barNodes.push(
    h('span.code-review-scope', { key: 'review-scope', title: review.tooltip || review.label }, review.label),
    h('button.btn.sm.code-back', { key: 'review-back', type: 'button', disabled: reviewPending.has(f.token), onclick: () => exitReview(f) }, '代码'),
  );
  morph(dirSlot, barNodes);
  const activeId = s?.active || null;
  const tabsKey = (s?.tabs || []).map(t => `${t.id}\0${t.title}`).join('\n');
  if (activeId !== lastActiveTabId || tabsKey !== lastTabsKey) {
    lastActiveTabId = activeId;
    lastTabsKey = tabsKey;
    scheduleRevealActive();
  }
}

// The terminal's context when the shown tab does not cover it: an existing
// tab of that context is activated, otherwise one is opened for it.
function followTarget(tab) {
  const ws = app.ws, ctx = app.ui.ctx;
  if (!tab || !ws || !ctx || tab.context === ctx) return null;
  const roots = contextRoots(ws, ctx);
  if (!roots.length || roots.every(r => tab.roots.includes(r))) return null;
  const name = contextLabel(ws, ctx).name || basename(roots[0]) || '/';
  const existing = state()?.tabs.find(t => t.context === ctx);
  return { name, go: () => existing ? activateTab(existing.id) : openTab(ctx, roots) };
}
export function activateTab(id, { manual = true } = {}) {
  if (!hasEditor()) return false;
  const s = state(), tab = s?.tabs.find(t => t.id === id);
  if (!tab) return false;
  if (source()?.tabID === id) return true;
  s.active = id; if (manual) s.manual = true;
  if (app.ui.codeHidden) { app.editorChosen = true; app.ui.codeNarrowAuto = false; }
  app.ui.codeHidden = false; changed(); show(); return true;
}
// FT65-01: at the tab cap, close the least recently viewed tab that is
// known to have nothing unsaved: a loaded one only when VS Code itself
// closed it clean (closeWindow, the same check as closeTab, BG103-02), an
// unloaded one only when this page unloaded it clean (BG103-01). At the
// frame cap, unload the least recently viewed clean frame. false when none.
async function makeRoom(forTabCap) {
  const s = state(), ws = app.wsId;
  const limits = typeof editorLimits === 'function' ? editorLimits(app.settings?.performanceMode) : null;
  const maxTabs = typeof limits?.tabs === 'number' ? limits.tabs : MAX_EDITOR_TABS;
  const tabCap = typeof forTabCap === 'boolean' ? forTabCap : s.tabs.length >= maxTabs;
  const items = tabCap
    ? s.tabs.map(t => { const key = frameKey(activeHostID(), ws, t), f = frames.get(key), live = !!f && isLive(f); return { key, live, cleanUnloaded: !live && cleanUnloaded.has(key), shown: key === shown, review: reviews.has(key) || closing.has(key), lastShown: shownAt.get(key) || 0 }; })
    : unloadView().filter(v => v.live);
  for (const key of releaseOrder(items)) {
    if (app.wsId !== ws || state() !== s) return false;
    const f = frames.get(key), live = !!f && isLive(f);
    if (!tabCap) {
      if (live && await frameDirty(key) === false && frames.get(key) === f && !closing.has(key) && !reviews.has(key) && app.wsId === ws && state() === s && shown !== key) { evict(key); cleanUnloaded.add(key); return true; }
      continue;
    }
    if (live) {
      closing.add(key); renderBar();
      let ok = false;
      try { ok = await closeWindow(f, { background: true }); } catch { ok = false; } // 409: connection changed, the window stays
      finally { closing.delete(key); renderBar(); }
      if (!ok || frames.get(key) !== f) continue;
    } else if (!cleanUnloaded.has(key) || frames.has(key) && isLive(frames.get(key))) continue;
    if (app.wsId !== ws || state() !== s) return false;
    const i = s.tabs.findIndex(t => frameKey(activeHostID(), ws, t) === key);
    if (i < 0) continue;
    s.tabs.splice(i, 1); evict(key); forgetSeed(key); shownAt.delete(key); cleanUnloaded.delete(key); changed(); renderBar();
    return true;
  }
  return false;
}
async function openTab(ctx, roots, { manual = true } = {}) {
  if (!hasEditor()) return null;
  dismissed.delete(activeHostID()); // an explicit open is a new attempt
  const s = state();
  if (!s || !ctx || !allowed(app.ws, roots)) return null;
  const limits = typeof editorLimits === 'function' ? editorLimits(app.settings?.performanceMode) : null;
  const maxTabs = typeof limits?.tabs === 'number' ? limits.tabs : MAX_EDITOR_TABS;
  const frameCap = typeof limits?.frames === 'number' ? limits.frames : (typeof MAX_EDITOR_FRAMES === 'number' ? MAX_EDITOR_FRAMES : MAX_EDITOR_TABS);
  let tab = s.tabs.find(t => t.context === ctx && sameFolders(t.roots, roots));
  if (!tab) {
    if (s.tabs.length >= maxTabs && (!await makeRoom(true) || state() !== s)) {
      toast(`最多保留 ${maxTabs} 个编辑器标签，没有能确认已保存、可以自动关掉的；请先关闭不用的标签`, 'warn'); return null;
    }
    if (frames.size >= frameCap && (!await makeRoom(false) || state() !== s)) {
      toast(`最多保留 ${frameCap} 个同时运行的编辑器窗口，没有能确认已保存、可以自动释放的；请先关闭不用的标签`, 'warn'); return null;
    }
    tab = { id: newEditorTabID(), title: roots.length === 1 ? basename(roots[0]) || '/' : ctx.slice(5), context: ctx, roots: [...roots] };
    s.tabs.push(tab);
  }
  // A new explicit file/review open retries a failed URL/session attempt.
  // Keep pending and loaded workbenches; they own their queued operations
  // and may have unsaved buffers.
  const key = frameKey(activeHostID(), app.wsId, tab);
  if (frames.get(key)?.failed) evict(key);
  activateTab(tab.id, { manual });
  return tab;
}
export async function selectRoot(ctx, root) { return !!await openTab(ctx, [root]); }
// E-03: what the empty editor and 「＋」 offer. First the terminal's current
// context as one tab (a task: all its repositories, so search spans them),
// then each repository of a task, then another directory, which joins the
// project's shared directories as it always did and says so.
export function openChoices() {
  const ws = app.ws, ctx = app.ui.ctx, roots = ws ? contextRoots(ws, ctx) : [];
  const out = [];
  if (roots.length) {
    const name = contextLabel(ws, ctx).name || basename(roots[0]) || '/';
    out.push({ label: roots.length > 1 ? `打开 ${name}（${roots.length} 个仓库）` : `打开 ${name}`, title: roots.join('\n'), run: () => openTab(ctx, roots) });
    if (roots.length > 1) for (const r of roots) out.push({ label: contextLabel(ws, rootKey(r)).name || basename(r) || r, title: r, run: () => openTab(rootKey(r), [r]) });
  }
  out.push({ label: '其他目录…（加入项目共享目录）', title: '选择一个目录打开到新编辑器标签；这个目录会加入项目的共享目录', run: () => chooseDirectory() });
  return out;
}
export async function chooseDirectory() {
  if (!hasEditor()) return false;
  const ws = app.ws;
  if (!ws) { bus.emit('run', 'newProject'); return false; }
  const hostApi = apiFor(activeHostID());
  const path = await pickFolder({ title: '打开编辑器目录 · 加入项目共享目录', start: activeTab()?.roots[0] || ws.path || app.home || '' });
  if (!path || app.wsId !== ws.id) return false;
  try {
    const { selectedRoot } = await hostApi.addProjectRoot(ws.projectId, path);
    await refreshProjectViews();
    if (app.wsId !== ws.id) return false;
    const root = app.ws.roots.find(r => r.path === selectedRoot);
    if (!root) throw new Error('服务未返回所选目录');
    return selectRoot(rootKey(selectedRoot), selectedRoot);
  } catch (e) { toastError('打开目录失败：', e); return false; }
}

// Explicit file/review requests choose their source tab without moving the
// terminal context. Passive events never call this function.
export async function prepareOpen(ctx, path, { review = false } = {}) {
  if (!hasEditor() || !app.ws || !ctx) return null;
  let roots = contextRoots(app.ws, ctx), sourceContext = ctx;
  // Review repos may be authorized descendants or canonical aliases. The
  // editor still opens registered folders; the review keeps its own repo.
  if (review && path) roots = allowed(app.ws, [path]) ? [path] : roots;
  else if (typeof path === 'string') {
    const target = editorTabForPath(app.ws, state()?.tabs, state()?.active, ctx, path);
    if (target) { roots = target.roots; sourceContext = target.context; }
  }
  if (!roots.length && !review) roots = activeTab()?.roots || [];
  if (!review && editorUsesAllRoots(app.ws, ctx) && !path) sourceContext = ctx;
  const tab = await openTab(sourceContext, roots);
  if (tab && !review) reviews.delete(frameKey(activeHostID(), app.wsId, tab));
  renderBar(); return tab;
}

export async function prepareReview(ctx, repo, scope) {
  const origin = focusRef(), ui = app.ui, context = ui.ctx, intent = navigationIntent();
  const current = () => intent() && hasEditor() && stillFocused(origin) && app.ui === ui && app.ui.ctx === context;
  const { setRightPanel } = await import('./file-explorer.js');
  if (!current()) throw new Error('主机、工作区或上下文已切换，请重新打开审阅');
  if (repo && !allowed(app.ws, [repo])) {
    // stat uses Workspace.Resolve, including canonical symlink authorization.
    const st = await apiFor(origin.hostID).stat(origin.wsID, repo);
    if (!current()) throw new Error('主机、工作区或上下文已切换，请重新打开审阅');
    if (!st?.dir) throw new Error('审阅目录已不存在或不是目录');
  }
  const tab = await prepareOpen(ctx, repo, { review: true });
  if (!current()) throw new Error('主机、工作区或上下文已切换，请重新打开审阅');
  if (!tab) throw new Error('没有打开审阅所需的 VS Code 窗口');
  setRightPanel('editor');
  const frame = await show();
  if (!current() || activeTab() !== tab || frame?.hostID !== origin.hostID || frame?.ws !== origin.wsID || frame?.ctx !== tab.context) {
    throw new Error('编辑器目标已改变，请重新打开审阅');
  }
  if (!frame.url) throw new Error('VS Code 尚未就绪，请查看右侧面板后重试');
  reviews.set(frameKey(origin.hostID, origin.wsID, tab), scope);
  renderBar();
  return tab;
}

function evict(key) {
  const f = frames.get(key);
  if (!f) return;
  editorTiming.finish(f, 'cancelled');
  stopFrameAppearance(f);
  f.installView?.stop();
  clearExpectedWindow(f.ctx, f.token);
  if (typeof reviewPending !== 'undefined') {
    const pending = reviewPending.get(f.token);
    if (pending) {
      pending.cancel?.();
      reviewPending.delete(f.token);
    }
  }
  // Let the workbench unload before the element goes: removing the iframe in
  // the same task drops its extension host connection without the goodbye,
  // and openvscode then keeps that host for its 3 h reconnection grace (E-02).
  const wrap = f.wrap, done = () => wrap.remove();
  wrap.hidden = true;
  f.iframe.addEventListener('load', done, { once: true });
  setTimeout(done, 5000);
  f.opening?.abort();
  f.iframe.src = 'about:blank'; frames.delete(key); reviews.delete(key);
  if (![...frames.values()].some((x) => x.hostID === f.hostID)) clearRenew(f.hostID);
  if (shown === key) shown = null;
  bus.emit('editor-source'); bus.emit('vscode-frames');
}
// The editor of the focused host. A local workspace keeps the same-origin
// `/vscode/` editor it always had; a dev machine's editor is a different
// origin (E_host) and only loads after the Mac shell installed its cookie.
async function ensureFrame(tab, ws = app.wsId) {
  if (!hasEditor()) return null;
  const hostID = activeHostID(), hostApi = apiFor(hostID), client = clientFor(hostID);
  const workspace = app.workspaces.find(w => w.id === ws);
  if (!allowed(workspace, tab.roots)) { toast('编辑器目录已不在工作区授权范围内', 'warn'); return null; }
  const key = frameKey(hostID, ws, tab), visible = () => frames.get(key) === f && shown === key && hostID === activeHostID() && ws === app.wsId && !app.ui.codeHidden;
  let f = frames.get(key);
  if (f) {
    if (visible()) { if (f.scope) expectWindow(f.ctx, f.token, f.scope, f.roots, f.since, f.host); else expectWindowPending(f.ctx, f.token, f.roots); }
    await f.ready;
    return frames.get(key) === f ? f : null;
  }
  const limits = typeof editorLimits === 'function' ? editorLimits(app.settings?.performanceMode) : null;
  const frameCap = typeof limits?.frames === 'number'
    ? limits.frames
    : (typeof MAX_EDITOR_FRAMES === 'number' ? MAX_EDITOR_FRAMES : MAX_EDITOR_TABS);
  if (frames.size >= frameCap) {
    if (typeof makeRoom === 'function') await makeRoom(false);
    if (hostID !== activeHostID() || ws !== app.wsId || !hasEditor() || (typeof state === 'function' && !state()?.tabs.includes(tab))) return null;
    f = frames.get(key);
    if (f) {
      if (visible()) { if (f.scope) expectWindow(f.ctx, f.token, f.scope, f.roots, f.since, f.host); else expectWindowPending(f.ctx, f.token, f.roots); }
      await f.ready;
      return frames.get(key) === f ? f : null;
    }
    if (frames.size >= frameCap) { toast(`已有 ${frameCap} 个编辑器窗口，请先关闭不用的标签`, 'warn'); return null; }
  }
  const skel = h('div.skeleton', { 'aria-hidden': 'true' }, h('div.msg', `正在打开 VS Code：${tab.title}…`));
  // allow-scripts + allow-same-origin are both needed by the workbench; there
  // is deliberately no allow-top-navigation*, so the editor cannot replace
  // this page. attached only once the editor is known to exist.
  const iframe = h('iframe', { title: `VS Code：${tab.title}`, allow: 'clipboard-read; clipboard-write',
    sandbox: 'allow-scripts allow-same-origin allow-forms allow-popups allow-modals allow-downloads' });
  iframe.style.visibility = 'hidden'; // retain layout while the startup theme is unconfirmed
  const wrap = h('div.code-frame', { dataset: { ctx: tab.context, tab: tab.id, ws, root: tab.roots.join(',') }, hidden: true }, skel);
  let finishOpen;
  f = { hostID, local: client.leaf, wrap, iframe, skel, tab, opening: new AbortController(), ready: new Promise(resolve => { finishOpen = resolve; }), loaded: false, ctx: tab.context, ws, roots: [...tab.roots], token: newEditorTabID(), scope: null, url: null, editorOrigin: null, offline: null };
  frames.set(key, f); bodyEl.append(wrap);
  editorTiming.open(f);
  const waitForInstall = (health) => {
    f.installView = dependencyInstallView('vscode', { health, onReady: async () => {
      if (frames.get(key) !== f) return;
      if (hostID === activeHostID()) setEditorHealth({ vscode: true });
      evict(key);
      if (hostID === activeHostID() && ws === app.wsId) { changed(); await show(); }
    } });
    skel.replaceWith(h('div.code-off.vscode-missing', f.installView.node));
  };
  let health = editorHealthHost === hostID ? editorHealth : null;
  if (notInstalled(health)) { waitForInstall(health); finishOpen(); return f; }
  if (visible()) expectWindowPending(f.ctx, f.token, f.roots);
  iframe.addEventListener('load', () => {
    if (!f.url || iframe.src === 'about:blank') return;
    f.loaded = true;
    editorTiming.mark(f, 'load');
    presentFrame(f);
  });
  const origin = focusRef(), ui = app.ui;
  const current = () => frames.get(key) === f && !f.opening.signal.aborted && stillFocused(origin) && app.ui === ui;
  try {
    // The seed reuses the backend workspace; the token identifies this live
    // iframe. Keep that token stable so queued operations stay with it.
    let opened;
    if (client.leaf) {
      await editorBootGate.wait();
      if (frames.get(key) !== f) return null;
      const [seed, keyReady] = await Promise.all([frameSeed(key), ensureEditorKey()]);
      if (!keyReady) throw new Error(EDITOR_KEY_MISSING);
      if (frames.get(key) !== f) return null;
      opened = await hostApi.vscodeUrl(ws, f.ctx, f.tab.roots, seed, { signal: f.opening.signal });
    } else {
      if (!inNativeShell()) throw new EditorUnavailable('远程的编辑器只能在 Mac 版 Argo 里打开。');
      // Cookie preparation uses the captured host and can overlap the gate.
      // Promise.all handles early failure while seed/URL wait for the gate.
      const [session, target] = await Promise.all([
        sessions.ensure(hostID),
        (async () => {
          await editorBootGate.wait();
          if (!current()) return null;
          const seed = await frameSeed(key);
          if (!current()) return null;
          return hostApi.vscodeUrl(ws, f.ctx, f.tab.roots, seed, { signal: f.opening.signal });
        })(),
      ]);
      if (!current()) return null;
      const src = editorFrameURL(session.origin, target.url);
      if (!src) throw new Error('远程返回的编辑器地址不在该宿主的编辑器来源上');
      opened = { ...target, url: src };
      f.editorOrigin = session.origin;
      scheduleRenewal(hostID, session);
    }
    if (frames.get(key) !== f) return null;
    if (opened.ready === false) {
      if (hostID === activeHostID()) setEditorHealth({ ...health, vscode: false });
      waitForInstall({ ...health, vscode: false }); if (visible()) f.installView.start(); return f;
    }
    f.url = opened.url; f.scope = opened.scope; f.roots = opened.folders;
    f.since = opened.since || 0; f.server = opened.server || null;
    if (visible()) expectWindow(f.ctx, f.token, f.scope, f.roots, f.since, f.host);
    wrap.prepend(iframe);
    iframe.src = client.leaf ? keyPath(f.url) : f.url;
    editorTiming.mark(f, 'src');
  } catch (e) {
    if (frames.get(key) !== f || !client.leaf && !current()) return null;
    f.opening.abort(); // a failed native preparation no longer needs its URL read
    frameOpenError(f, e);
  } finally {
    if (!client.leaf && !current() && frames.get(key) === f) stopFrameOpening(f);
    finishOpen();
  }
  return f;
}
function frameOpenError(f, error) {
  editorTiming.finish(f, 'failed');
  stopFrameAppearance(f);
  f.failed = true;
  if (frameIsCurrent(f)) clearExpectedWindow(f.ctx, f.token);
  const message = error?.message || String(error);
  if (f.local) {
    f.skel.querySelector('.msg')?.replaceChildren('打开 VS Code 失败：' + message);
    f.skel.removeAttribute('aria-hidden');
    f.skel.append(h('button.btn.sm.code-retry', { type: 'button', onclick: () => {
      const key = frameKeyFor(f);
      if (frames.get(key) === f) { evict(key); show(); }
    } }, '重试'));
    toastError('打开 VS Code 失败：', error);
  } else editorProblem(f, f.hostID, message);
}
export async function ensure(ctx, roots, { ws = app.wsId } = {}) {
  if (ws !== app.wsId) return null;
  const tab = state()?.tabs.find(t => t.context === ctx && (!roots || sameFolders(t.roots, Array.isArray(roots) ? roots : [roots])));
  return tab ? ensureFrame(tab, ws) : null;
}
function hideFrames() {
  shown = null;
  for (const f of frames.values()) { stopFrameOpening(f); stopFrameAppearance(f); f.wrap.hidden = true; markHidden(f); f.installView?.stop(); clearExpectedWindow(f.ctx, f.token); }
  bus.emit('editor-source');
  scheduleUnload();
}
export async function show() {
  if (!hasEditor() || (app.settings.rightPanel || 'files') !== 'editor' || app.ui.codeHidden) {
    hideFrames();
    offEl.hidden = true;
    return null;
  }
  renderBar();
  const tab = activeTab();
  if (!app.ws || !tab) {
    hideFrames();
    offEl.hidden = false;
    // Zero Project: the center owns the only 「新建项目」 state and the whole
    // right column is not rendered (main.js applyLayout), so this panel must
    // not render a second copy.
    offEl.replaceChildren(app.ws ? h('div.code-open', h('p', '选择要编辑的目录'),
      ...openChoices().map((c, i) => h(i === 0 ? 'button.btn' : 'button.btn.sm', { type: 'button', title: c.title, onclick: () => c.run() }, c.label)))
      : app.projects?.length ? noProjectState() : '');
    return null;
  }
  offEl.hidden = true;
  const key = frameKey(activeHostID(), app.wsId, tab), previous = shown;
  if (frames.get(key)?.stale) evict(key);
  shown = key;
  for (const [k, f] of frames) { f.wrap.hidden = k !== key; if (k !== key) { stopFrameOpening(f); stopFrameAppearance(f); markHidden(f); f.installView?.stop(); clearExpectedWindow(f.ctx, f.token); } }
  if (previous !== shown) bus.emit('editor-source');
  const f = await ensureFrame(tab);
  if (f && shown === key && app.wsId === f.ws && f.hostID === activeHostID() && !app.ui.codeHidden) { f.wrap.hidden = false; f.hiddenAt = null; shownAt.set(key, Date.now()); cleanUnloaded.delete(key); f.installView?.start(); beginFrameAppearance(f); }
  scheduleUnload();
  return f;
}
export function focus() { const f = frames.get(shown); f?.iframe.focus(); return !!f; }
// The one close check (closeTab, and makeRoom at the tab cap): VS Code
// closes every editor itself, and only "closed with nothing unsaved" lets
// the frame go. The shown frame may ask the user (Save / Don't Save); a
// background one gives up on anything unsaved instead of asking unseen.
async function preflightBackgroundClose(f) {
  if (!f.url || !f.presented) return true;
  const canQueryScope = f.hostID === activeHostID() && app.wsId === f.ws && !!f.scope;
  const window = f.window || (canQueryScope ? connectionForScope(f.ctx, f.scope, f.roots, f.since, f.host)?.window : null);
  if (!window) return false;
  const identity = { ws: f.ws, context: f.ctx, window, folders: f.roots };
  const still = () => frames.get(frameKeyFor(f)) === f && (frames.get(shown) !== f || f.wrap.hidden);
  const status = await apiFor(f.hostID).editorWindow({ ...identity, action: 'status' });
  return still() && status.dirty === 0;
}
async function closeWindow(f, { background = false, hostScoped = false } = {}) {
  if (f.failed && !f.presented) return true; // failed before presentation: never held user edits
  if (!f.url || !f.presented) return !background || hostScoped; // closeTab/reload/reloadHost: never presented; makeRoom background: keep active opens
  const canQueryScope = f.hostID === activeHostID() && app.wsId === f.ws && !!f.scope;
  const window = background
    ? (f.window || (canQueryScope ? connectionForScope(f.ctx, f.scope, f.roots, f.since, f.host)?.window : null))
    : expectedWindowID(f.ctx);
  if (!window) {
    if (background) return false;
    throw new Error('编辑器连接未就绪，未保存内容保留，请连接后重试');
  }
  const identity = { ws: f.ws, context: f.ctx, window, folders: f.roots };
  const still = () => {
    if (frames.get(frameKeyFor(f)) !== f) return false;
    if (hostScoped && background) return frames.get(shown) !== f || f.wrap.hidden;
    return f.hostID === activeHostID() && app.wsId === f.ws && (frames.get(shown) === f) !== background;
  };
  const status = await apiFor(f.hostID).editorWindow({ ...identity, action: 'status' });
  if (!still() || background && status.dirty !== 0) return false;
  if (status.dirty) focus();
  const closed = await apiFor(f.hostID).editorWindow({ ...identity, action: 'close' });
  return still() && closed.closed === true && closed.dirty === 0;
}
export async function closeTab(id) {
  const s = state(), hostID = activeHostID(), ws = app.wsId, tab = s?.tabs.find(t => t.id === id);
  if (!tab) return false;
  const key = frameKey(hostID, ws, tab);
  if (closing.has(key)) return false;
  activateTab(id); const f = frames.get(key);
  closing.add(key); renderBar();
  try {
    if (f && !await closeWindow(f)) return false;
    if (hostID !== activeHostID() || ws !== app.wsId || state() !== s || f && frames.get(key) !== f) return false;
    const i = s.tabs.indexOf(tab);
    s.tabs.splice(i, 1); evict(key); forgetSeed(key); cleanUnloaded.delete(key);
    s.active = s.tabs[Math.min(i, s.tabs.length - 1)]?.id || null; s.manual = true;
    if (!s.tabs.length) { app.ui.codeHidden = true; app.ui.codeNarrowAuto = false; }
    changed(); await show(); return true;
  } catch (e) { toastError('关闭编辑器失败：', e); return false; }
  finally { closing.delete(key); renderBar(); }
}
export async function reload() {
  if (!hasEditor()) return false;
  const hostID = activeHostID(), tab = activeTab(), ws = app.wsId, key = tab && frameKey(hostID, ws, tab), f = frames.get(key);
  if (!f || closing.has(key)) return false;
  closing.add(key); renderBar();
  try {
    if (!await closeWindow(f) || hostID !== activeHostID() || app.wsId !== ws || frames.get(key) !== f) return false;
    evict(key); changed(); await show(); return true;
  } catch (e) { toastError('重新加载失败：', e); return false; }
  finally { closing.delete(key); renderBar(); }
}
// Workspace navigation hides live editors rather than evicting dirty buffers.
export function dropOtherWorkspaces() { hideFrames(); }
export const frameCount = () => frames.size;
export const seedLock = async () => ({ owned: await seedsOwned, requestedAt: seedLockRequestedAt, at: seedLockAt });
export const frameKeys = () => [...frames.keys()];
export const cleanUnloadedKeys = () => [...cleanUnloaded]; // e2e only
// FT65-05 「释放后台的」 (monitor 「资源」): unload hidden editors whose own
// window says nothing is unsaved, FT65-01's rule. The shown one is not
// touched; one closing, in review, not connected or that cannot answer is
// kept. The logical tab stays: showing it again reopens the workspace.
registerRelease('editor', { label: '编辑器', release: async () => {
  let released = 0, kept = 0;
  for (const [key, f] of [...frames]) {
    const inUse = () => key === shown && !f.wrap.hidden;
    if (inUse() || !f.url) continue; // shown, or no workbench loaded yet
    // The frame's own window (E-01: pinned to its connection, never another
    // iframe's orphan of the same scope); BG103-01: released = known clean.
    const dirty = closing.has(key) || reviews.has(key) ? null : await frameDirty(key);
    if (dirty === false && frames.get(key) === f && !inUse() && !closing.has(key) && !reviews.has(key)) { evict(key); cleanUnloaded.add(key); released++; } else kept++;
  }
  return { released, kept };
} });

function exitReview(f) {
  if (reviewPending.has(f.token)) return;
  const r = reviews.get(frameKeyFor(f)), requestId = `review-exit-${++reviewSeq}`;
  let done = false;
  const timer = setTimeout(() => finish('编辑器没有响应，审阅窗口保留'), 20000);
  const cancel = () => {
    if (done) return;
    done = true;
    clearTimeout(timer);
    reviewPending.delete(f.token);
  };
  const finish = error => {
    if (done) return;
    done = true;
    clearTimeout(timer); reviewPending.delete(f.token);
    if (error) toast('返回代码失败：' + error, 'err');
    else if (reviews.get(frameKeyFor(f)) === r) reviews.delete(frameKeyFor(f));
    renderBar();
  };
  reviewPending.set(f.token, { requestId, finish, cancel, frame: f }); renderBar();
  sendToCode({ type: 'reviewExit', context: f.ctx, requestId }, ok => { if (!ok) finish('编辑器未连接'); });
}
onBridge('reviewExit', (m, meta) => {
  const hostID = meta?.hostID || activeHostID();
  for (const p of reviewPending.values()) {
    if (p.requestId === m.requestId && p.frame.hostID === hostID && (!meta?.wsId || p.frame.ws === meta.wsId) && p.frame.ctx === m.context) {
      p.finish(m.error);
      break;
    }
  }
});
