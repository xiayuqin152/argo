// Browser pane: server owns the tab catalog; the Mac client owns the page.
// Plain Web never displays or controls arbitrary sites.
import { h, icon, bus, isMac, cliLogo, cliLabel, soon, stamp, patchChildren, inert, timeTag } from './util.js';
import { app, saveUiNow, hostFocused, stillFocused } from './state.js';
import { contextExists } from './contexts.js';
import { beginNavigation } from './navigation.js';
import { manualReconnect } from './reconnect.js';
import { activeClient, activeHostID, pageHostID, HostScopedMap, HostScopedSet } from './host-client.js';
import { BrowserConnection } from './browser-client.js';
import { inNativeShell, post as nativePost, shellHas, shellUpgradeToast, SHELL_CAP } from './bridge.js';
import { writeClipboard } from './clipboard.js';
import { mention } from './drop-format.js';
import { isHttpUrl, linkDestinations } from './link-actions.js';
import { contextMenu, toast, toastError, modal, confirmDialog, registerDialog, menuOpen } from './ui.js';
import { register, shortcutOf } from './commands.js';
import { apiFor } from './api.js';
import { hostView, multiHost } from './hosts.js';
import { isLoopbackUrl, loopbackOpenPlan } from './host-egress-model.js';
import { openSystem, refuseLoopback } from './link-actions.js';
import { offerSystemBrowserUrl } from './ports.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { BrowserFindState } from './browserfind-model.js';
import { domainOf, MAX_SUGGESTIONS } from './browser-addr-model.js';
import { openTerminalSearch, canStepTerminalSearch, stepTerminalSearch } from './termsrch.js';
import { draftInsert } from './delivery.js';
import { codeReferenceTarget, addQuote } from './code-context.js';
import { quoteRoutes } from './quote.js';
import { webQuote } from './quote-model.js';
import { grantPageTo } from './browser-page-grant.js';
import {
  registerPaneType, addPane, revealPane, closePane, notePaneFocus, refreshTabs, allPanes, paneOf, visiblePane, focusedPane, focusCurrent,
  zoomTerminals, keyboardInTerminal, addClosedSection, addReopenHandler, restoreBorrowedBrowser, tabOfPane, leafKeysOf, refreshPaneHead,
} from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { addAgentRowExtra, refreshAgentExtras, render as renderSidebar } from './sidebar.js';
import * as M from './browser-model.js';
import { demoDraft, demoMarkdown, stepDescription, canVariable, editDemo, validVarName, defaultDemoName, newDemoId, replayCommand } from './browser-demo.js';
import { REASON_TEXT, reasonText } from './browser-reasons.js';
import { openSettings, settingsOpen, focusSettingsSearch } from './settings.js';
import { deferRender } from './press.js';
import { count } from './perf.js';
import { trackPointer } from './pointer-drag.js';
import { publishBrowserDark, toggleBrowserDarkException } from './browser-dark.js';
import { browserDarkExceptionItem } from './browser-dark-model.js';
import { noteBrowserControl, setBrowserTakeoverControl, resetBrowserControl } from './control-activity.js';

let tabs = []; // server directory for the current workspace
let groups = [];
// The shell injected this tab's native focus (`shell.browser(focus)`) because
// the page view, not Argo's page, holds the first responder. Any focusin on
// Argo's page means the keyboard moved back to a DOM control, so the entry is
// dropped (F7).
const nativeFocus = new Map(); // pane id -> { tab, at }
// The last browser pane a pointer went down in. A click on a non-focusable
// part of the pane (its header/toolbar background) leaves DOM focus on <body>;
// that click still means the user is using this pane, so the new keys accept
// it as a third way to hold the keyboard (B-3).
let lastPointerPane = null;
let host = null; // {connected,ready,stale,available,leaseActive,...}
let revision = 0;
let tabsSig = null; // what the last applied tab directory looked like
let pushed = false;
const known = new HostScopedSet();
const activity = new HostScopedMap();
// B-04: the shell's latest action cue per tab ({op, target, seen}).
const actionCues = new HostScopedMap();
const snapshots = new HostScopedMap();
const downloads = new HostScopedMap();
const assistance = new HostScopedMap();
const histories = new HostScopedMap();
const zooms = new HostScopedMap(); // tab id → {level, mode} for tabs the shell shows at another zoom (U148)
// tab id → {message, url}: the shell could not load the page (OR-016). While an
// entry exists the pane hides the native page view and shows this reason with a
// retry button; a committed document clears it.
const loadErrors = new HostScopedMap();
// FT65-02: tabs whose page the shell released (the `sleeping` event).
const sleeping = new HostScopedSet();
let historyPopover = null;
// FT119-01: per tab, what the shell records ({recording, errors, failed}).
const problems = new Map();
let closeProblemsPopover = () => {};
let problemListWanted = null;
let closeHistoryPopover = () => {};
let state = { state: 'idle', message: '' };
let workspace = null;
let workspaceHost = null; // the host `workspace` belongs to
const bpanes = new HostScopedMap();
// Optional page actions (for example an internal-platform evidence pack) own
// their capability gate. Core only provides the toolbar/menu placement.
const pageActions = [];
export function registerBrowserPageAction(action) {
  if (typeof action?.create === 'function') pageActions.push(action);
}
export function refreshBrowserPageActions() { renderAll(); }
const dismissed = new HostScopedSet();
// A close dismisses only that browser group. A later, newly bound group may
// auto-open once; activity for the group the user closed cannot recreate it.
function dismissKeys({ group = '', session = '', run = '', terminal = '' } = {}) {
  return [group && `group:${group}`, session && `session:${session}`, run && `run:${run}`, terminal && `terminal:${terminal}`].filter(Boolean);
}
function dismiss(st) { for (const key of dismissKeys(st)) dismissed.add(key); }
function undismiss(st) { for (const key of dismissKeys(st)) dismissed.delete(key); }
function activityDismissed(a) {
  // A known new group may appear even when an older session was closed. Without
  // a group, the session/run/terminal aliases are what ties a late event to it.
  return a.group ? dismissed.has(`group:${a.group}`) : dismissKeys(a).some((key) => dismissed.has(key));
}
const shownWarnings = new HostScopedSet();
let catalogWarning = null;
function showCatalogWarning() {
  if (!bpanes.size || !catalogWarning?.message || shownWarnings.has(catalogWarning.backup)) return;
  shownWarnings.add(catalogWarning.backup);
  toast(catalogWarning.message, 'warn');
}

let lastMine = null;
let picking = null; // tab the user is picking an element on (toolbar 选取元素)
let recording = null;
// In-flight cross-host stops keyed by `${hostID}\0${ws}\0${tab}` so leaving a
// recording host frees `recording` immediately while keeping step deletions and
// tab title for the delayed stop event.
const stoppingDemos = new Map();
const pendingDemos = new HostScopedMap(); // host + workspace → unfinished review
const pendingDemo = () => pendingDemos.get(app.wsId);
const demoStopKey = (hostID, ws, tab) => `${hostID}\0${ws || ''}\0${tab || ''}`;
function stopRecording() {
  if (recording && !recording.stopping) {
    recording.stopping = true;
    const hostID = recording.hostID || workspaceHost || activeHostID();
    nativeAction({ type: 'browser', hostID, op: 'record', ws: recording.ws, tab: recording.tab, on: false });
  }
  liveSteps?.close();
}
function detachRecording(hostID = null) {
  if (!recording) return;
  const recHost = recording.hostID || workspaceHost || activeHostID();
  if (hostID && recHost !== hostID) return;
  stopRecording();
  stoppingDemos.set(demoStopKey(recHost, recording.ws, recording.tab), {
    deleted: recording.deleted,
    title: recording.title || '',
  });
  if (stoppingDemos.size > 20) stoppingDemos.delete(stoppingDemos.keys().next().value);
  recording = null;
}
// S1 / BUG-08: allow explicit keyboard Tab/Shift+Tab navigation into the
// address bar while the in-page find bar is open, without weakening the guard
// against programmatic/implicit focus restoration.
let keyboardTabFocus = false;
let keyboardTabFocusTimer = 0;
let keyboardTabFocusBound = false;
function ensureKeyboardTabWatch() {
  if (keyboardTabFocusBound || typeof document === 'undefined' || typeof document.addEventListener !== 'function') return;
  keyboardTabFocusBound = true;
  document.addEventListener('keydown', (e) => {
    if (e.key !== 'Tab' || e.metaKey || e.ctrlKey || e.altKey) return;
    keyboardTabFocus = true;
    clearTimeout(keyboardTabFocusTimer);
    keyboardTabFocusTimer = setTimeout(() => { keyboardTabFocus = false; keyboardTabFocusTimer = 0; }, 0);
  }, true);
}
let raf = 0;
let expiryTimer = 0;
const inShell = () => inNativeShell();
const tabById = (id) => tabs.find((t) => t.id === id) || null;
const takenOver = (t) => !!t?.takeover;
const syncTakeoverControl = () => setBrowserTakeoverControl(tabs.some((t) => t.takeover && (M.ownerRun(t.owner) || M.ownerTerminal(t.owner) || M.ownerSession(t.owner))));
// A takeover event changes only takeover; a hand-back also ends the Agent's wait.
function applyTakeover(m) {
  const t = tabById(m.tab);
  if (!t) return;
  const was = !!t.takeover;
  t.takeover = !!m.active;
  tabsSig = null;
  if (t.takeover && !was) for (const p of bpanes.values()) {
    if (p.ws === workspace && p.st.group === t.group && (p.st.autoBrowser || p.compact)) p.retain();
  }
  if (!t.takeover) t.agentWaiting = false;
  syncTakeoverControl();
  renderAll();
}
const newId = () => 'b' + Math.random().toString(36).slice(2, 10);
// UD04-1: the address bar, back/forward, find and zoom operate a tab from
// Argo's page, where the shell cannot see the input. Tell it which tab the
// user is using (at most once a second while it stays the same), and when the
// user went to something that is not a browser pane (tab omitted).
let useSent = { tab: undefined, at: 0 };
function noteUse(tab) {
  if (!inShell()) return;
  const now = performance.now();
  if (tab === useSent.tab && (!tab || now - useSent.at < 1000)) return;
  useSent = { tab, at: now };
  nativeBrowser('use', tab ? { tab } : {});
}
const paneAt = (el) => bpanes.get(el?.closest?.('.bw-pane')?.dataset?.browser) || null;

function nativeAction(msg) {
  if (!inShell()) return false;
  return nativePost(msg);
}
function nativeBrowser(op, fields = {}) {
  if (!inShell()) { toast('网页操作需要本地 Argo 客户端', 'warn'); return false; }
  return nativePost({ type: 'browser', hostID: workspaceHost || activeHostID(), op, ws: app.wsId, ...fields });
}

// One bounded close transaction, routed by the requesting pane even if the
// active host changes. Like other bridge requests, an absent reply is an error.
const groupCloseRequests = new Map();
const GROUP_CLOSE_TIMEOUT_MS = 10000; // BrowserHostTimeouts.ready, local handshake deadline
function beginGroupClose(hostID, ws, group) {
  const requestId = crypto.randomUUID();
  const scope = { hostID, ws, group, requestId };
  let fail, answer, waitingFor, failure;
  const failed = new Promise((_, reject) => { fail = reject; });
  const timer = setTimeout(() => request.cancel(new Error('浏览器关闭确认超时，请刷新核对关闭结果')), GROUP_CLOSE_TIMEOUT_MS);
  const request = {
    scope,
    cancel(error) { if (!failure) { failure = error; fail(error); } },
    check() { if (failure) throw failure; },
    wait: promise => Promise.race([promise, failed]),
    send(op, fields = {}) {
      request.check();
      waitingFor = op;
      const reply = new Promise(resolve => { answer = resolve; });
      if (!nativeAction({ type: 'browser', op, ...scope, ...fields })) request.cancel(new Error('Mac 客户端未连接，无法确认关闭'));
      return request.wait(reply);
    },
    receive(ev) {
      if (ev.hostID !== hostID || ev.ws !== ws || ev.group !== group) return;
      if (ev.ok !== true) request.cancel(new Error(ev.error || '浏览器关闭确认失败'));
      else if (ev.op === waitingFor) { waitingFor = null; answer(); }
    },
    finish() {
      clearTimeout(timer);
      groupCloseRequests.delete(requestId);
      // Success already consumed the snapshot; every other exit discards it.
      nativeAction({ type: 'browser', op: 'groupCloseCancel', ...scope });
    },
  };
  groupCloseRequests.set(requestId, request);
  return request;
}

function nativeControl(action) {
  if (!inShell()) { toast('授权只能在本地 Argo 客户端完成', 'warn'); return false; }
  return nativePost({ type: 'browserControl', hostID: workspaceHost || activeHostID(), action, ws: app.wsId });
}
function nativeInspect(tab) {
  if (!inShell()) { toast('请在本地 Argo 客户端用 Safari 检查网页', 'warn'); return false; }
  return nativePost({ type: 'browserInspect', hostID: workspaceHost || activeHostID(), ws: app.wsId, tab });
}
// Argo's own popups are drawn inside the page and the native browser view is
// a sibling above it, so a visible popup must make the native view move away.
// Producers register their own root, regardless of its class or parent.
const overlayOpen = () => overlayRects().length > 0;

// The rectangle of every popup that is actually drawn, in CSS viewport pixels
// — the same space as browserFrame.rect. The native side intersects them with
// each shown pane, so a menu or toast that misses the page changes nothing.
const overlayRect = (el) => {
  if (!el.isConnected || el.hidden) return null;
  const s = getComputedStyle(el);
  if (s.display === 'none' || s.visibility === 'hidden' || Number(s.opacity) === 0) return null;
  const r = el.getBoundingClientRect();
  return r.width > 0 && r.height > 0 ? { x: r.left, y: r.top, width: r.width, height: r.height } : null;
};
let readOverlayRoots = null;
export const overlayRects = () => {
  const out = [];
  for (const el of (readOverlayRoots ? readOverlayRoots() : document.querySelectorAll('[data-native-overlay]'))) {
    const r = overlayRect(el);
    if (r) out.push(r);
  }
  return out;
};
const hasNativePane = () => {
  for (const pane of bpanes.values()) if (pane.native && !pane.disposed) return true;
  return false;
};
const hasLivePane = () => {
  for (const pane of bpanes.values()) if (!pane.disposed) return true;
  return false;
};
const NO_OVERLAY = JSON.stringify([[], false, null]);
let overlaySent = NO_OVERLAY;
// Only a popup that lands on a pane can cover the native view. Collect active
// pane rects once per publish (O(P) instead of O(O*P) layout reads) so a
// sidebar menu or corner toast misses them without causing reflows per overlay.
const activePaneRects = () => {
  const out = [];
  for (const p of bpanes.values()) {
    if (p.disposed || !p.native || p.ws !== app.wsId || !p.cur()) continue;
    const b = p.view.getBoundingClientRect();
    if (b.width > 0 && b.height > 0) out.push({ x: b.left, y: b.top, width: b.width, height: b.height });
  }
  return out;
};
// Where the page's own focus is, for the shell's keyboard: inside a popup (a menu, the palette: the
// keyboard is the page's while it is open), or on a native pane's view placeholder (the keyboard
// belongs to that tab's native view). The native view and Argo's page share one first responder.
function focusState() {
  const a = document.activeElement;
  const view = a?.classList?.contains('bw-view') ? findPane((p) => p.native && p.view === a)?.cur()?.id ?? null : null;
  return { focus: !!a?.closest?.('[data-native-overlay]'), view };
}
// Sent from the MutationObserver's microtask, before the page paints: the
// native view never covers a popup for a frame. Only a changed geometry or focus is
// posted; a popup that comes and goes with the same rectangle is one message. The message that
// says the popups are gone carries where the page's focus went (`view`), once.
export function publishOverlay(precomputedPaneRects = null) {
  if (!hasNativePane() && overlaySent === NO_OVERLAY) return false;
  const paneRects = precomputedPaneRects ?? activePaneRects();
  if (!paneRects.length && overlaySent === NO_OVERLAY) return false;
  const rects = paneRects.length ? overlayRects().filter((r) => paneRects.some((b) => M.rectsOverlap(r, b))) : [];
  const { focus, view } = rects.length || overlaySent !== NO_OVERLAY ? focusState() : { focus: false, view: null };
  const sig = JSON.stringify([rects.map((r) => [Math.round(r.x), Math.round(r.y), Math.round(r.width), Math.round(r.height)]), focus, view]);
  if (sig === overlaySent) return false;
  overlaySent = rects.length ? sig : NO_OVERLAY;
  return nativeAction({ type: 'browserOverlay', hostID: workspaceHost || activeHostID(), ws: app.wsId, rects, focus, view });
}

// per-pane state lives in the workspace UI state: app.ui.browser[paneId] = {tab, run}
function paneState(id) {
  if (!app.ui.browser || typeof app.ui.browser !== 'object') app.ui.browser = {};
  const s = app.ui.browser[id];
  if (s && typeof s === 'object') return s;
  return (app.ui.browser[id] = { tab: null, run: null });
}
function agentInfo(run) {
  const a = app.agents.get(run);
  if (a) return a;
  for (const list of app.agentsByWs.values()) { const x = list.find((y) => y.run === run); if (x) return x; }
  return null;
}
const agentName = (run) => { const a = agentInfo(run); return a ? (a.title || cliLabel(a.profile)) : `Agent ${run}`; };
const agentLogo = (run) => { const a = agentInfo(run); return a ? cliLogo(a.profile) : icon('agents'); };
const agentTabs = (run) => tabs.filter((t) => M.ownerRun(t.owner) === run);

function globe(cls = '') {
  const s = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  s.setAttribute('viewBox', '0 0 24 24');
  s.setAttribute('class', 'i ' + cls);
  s.setAttribute('aria-hidden', 'true');
  s.innerHTML = '<circle cx="12" cy="12" r="8.5"/><path d="M3.5 12h17M12 3.5c2.4 2.5 3.6 5.4 3.6 8.5s-1.2 6-3.6 8.5c-2.4-2.5-3.6-5.4-3.6-8.5S9.6 6 12 3.5z"/>';
  return s;
}
const favicon = (t) => (t?.favicon ? h('img.bw-fav', { src: t.favicon, alt: '', 'aria-hidden': 'true' }) : globe('bw-fav'));

// ---------- in-page find (⌘F while a browser pane has the keyboard) ----------

let findBar = null; // the one browser find bar open on the page

class BrowserFindBar {
  constructor(pane) {
    this.pane = pane;
    this.state = new BrowserFindState();
    this.timer = 0;
    this.input = h('input.bw-find-input', {
      type: 'text', placeholder: '在网页中查找', 'aria-label': '在网页中查找',
      spellcheck: 'false', autocomplete: 'off',
    });
    this.ime = createImeGuard();
    bindImeGuard(this.input, this.ime);
    this.count = h('span.bw-find-count', { role: 'status', 'aria-live': 'polite' });
    this.prevBtn = h('button.bw-find-nav', { type: 'button', title: '上一个 (Shift+Enter)', 'aria-label': '上一个', onclick: () => this.step(-1) }, '↑');
    this.nextBtn = h('button.bw-find-nav', { type: 'button', title: '下一个 (Enter)', 'aria-label': '下一个', onclick: () => this.step(1) }, '↓');
    this.el = h('div.bw-find', { role: 'search', 'aria-label': '在网页中查找' },
      icon('search'), this.input, this.count, this.prevBtn, this.nextBtn,
      h('button.bw-find-close', { type: 'button', title: '关闭 (Esc)', 'aria-label': '关闭查找', onclick: () => this.close(true) }, icon('x')));
    this.input.addEventListener('input', (e) => { if (!e.isComposing) this.onInput(); });
    // WKWebView's standard IME order ends with the last input carrying
    // isComposing:true and then compositionend, with no input after it. Read
    // the committed value here too (F3); onInput is idempotent, so a browser
    // that does send a trailing input does not search twice.
    this.input.addEventListener('compositionend', () => this.onInput());
    this.input.addEventListener('keydown', (e) => this.onKey(e));
  }

  open() {
    if (this.state.open) {
      this.input.focus();
      this.input.select();
      // It may have been opened, then the user clicked back into the native
      // page view; ⌘F must bring the keyboard to the bar again.
      this.pane.requestKeyboard('page');
      return true;
    }
    if (findBar && findBar !== this) findBar.close(false);
    findBar = this;
    this.state.show(this.pane.findLast || '');
    this.input.value = this.state.query;
    this.pane.el.insertBefore(this.el, this.pane.assistBar);
    this.pane.findUI = this;
    this.input.focus();
    this.input.select();
    // The keyboard may be on the native page view: the page's input cannot
    // take it from there, so the shell hands it over (browser op `keyboard`).
    this.pane.requestKeyboard('page');
    if (this.state.query) this.search();
    this.paint();
    scheduleFrames();
    return true;
  }

  close(restoreFocus = false) {
    if (!this.state.open) return false;
    clearTimeout(this.timer);
    this.timer = 0;
    this.pane.findLast = this.state.query;
    this.state.close();
    this.el.remove();
    if (findBar === this) findBar = null;
    if (restoreFocus) {
      this.pane.requestKeyboard('tab');
      this.pane.focus();
    }
    scheduleFrames();
    return true;
  }

  onInput() {
    const changed = this.state.setQuery(this.input.value);
    if (!changed) return;
    this.paint();
    clearTimeout(this.timer);
    if (!this.state.query.trim()) return;
    this.timer = setTimeout(() => { this.timer = 0; this.search(); }, 120);
  }

  onKey(e) {
    if (this.ime.ownsKeyDown(e)) return; // CJK candidate keys stay with the IME
    if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); this.close(true); return; }
    if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); this.step(e.shiftKey ? -1 : 1); }
  }

  // WKWebView.find offers no count or index: the shell only reports found.
  search() {
    const tab = this.pane.cur();
    if (!tab || !inShell() || !this.state.query.trim()) return false;
    nativeBrowser('find', { tab: tab.id, query: this.state.query, direction: 'next' });
    return true;
  }

  step(dir) {
    const tab = this.pane.cur();
    if (!tab || !inShell()) return false;
    if (!this.state.query.trim()) { this.input.focus(); return false; }
    nativeBrowser('find', { tab: tab.id, query: this.state.query, direction: dir < 0 ? 'prev' : 'next' });
    return true;
  }

  apply(ev) {
    if (!this.state.apply(ev)) return false;
    this.paint();
    return true;
  }

  // The document changed under the bar: the old count no longer describes it.
  resetResult() {
    if (!this.state.open) return;
    this.state.clearResult();
    this.paint();
  }

  paint() {
    this.count.textContent = this.state.status();
    this.prevBtn.disabled = this.nextBtn.disabled = !this.state.query.trim();
    this.el.classList.toggle('empty', !this.state.query.trim());
  }
}

function sameViewState(a, b) {
  if (!a || !b || a.kind !== b.kind) return false;
  if (a.kind === 'native') return true;
  if (a.kind === 'web') return a.label === b.label && a.url === b.url;
  if (a.kind === 'error') return a.tabId === b.tabId && a.tabUrl === b.tabUrl && a.message === b.message && a.url === b.url;
  if (a.native !== b.native || a.swap !== b.swap || a.pushed !== b.pushed || a.recent.length !== b.recent.length) return false;
  for (let i = 0; i < a.recent.length; i++) {
    const x = a.recent[i], y = b.recent[i];
    if (x.id !== y.id || x.label !== y.label || x.url !== y.url || x.favicon !== y.favicon) return false;
  }
  return true;
}

class BrowserPane {
  constructor(leaf, ctx) {
    this.kind = 'browser';
    this.id = leaf.id;
    this.key = 'browser:' + leaf.id;
    this.hostID = activeHostID(); // the host this pane and its native view belong to
    this.ctx = ctx;
    this.st = paneState(this.id);
    this.ws = app.wsId;
    this.disposed = false;
    this.native = inShell();
    this.toolbarDirty = true;
    this.lastBarWidth = null;
    this.tabsEl = h('div.bw-tabs', { role: 'tablist', 'aria-label': '我的标签' });
    this.tabsEl.addEventListener('keydown', (e) => this.onTabKey(e));
    this.agentBtn = h('button.bw-agents', { type: 'button', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: () => this.agentMenu() });
    this.newBtn = h('button.icon-btn.bw-new', { type: 'button', title: '新标签页', 'aria-label': '新标签页', onclick: () => this.startPage() }, icon('plus'));
    this.headFill = h('span.fill');
    // Splitting and closing the pane are the tab bar's: the layout menu, the
    // tab menu, ⌘D / ⌘W (docs/api.md, 取消拆分). While a single user tab owns
    // the pane the toolbar ends with ＋ (OR-017); the tab strip and its own
    // row stay hidden.
    this.singleActs = h('div.bw-single-acts');
    // Decide the first layout from the catalog we already have. Zero user tabs
    // (the start page) and one user tab look the same, so opening a pane and
    // then receiving its first tab changes no geometry. Only a second tab
    // brings the strip back, as Safari hides a one-tab tab bar.
    const { mine, agents } = this.st.group ? { mine: this.pageTabs(), agents: [] } : M.groupTabs(tabs);
    this.singleMode = mine.length <= 1 && agents.every((g) => g.tabs.length === 0);
    // The first render trusts this decision (the catalog we have may be the
    // one the pane was opened from); later renders follow the catalog.
    this.layoutSeeded = false;
    // 拆分时头部右侧的小 ×，和「关闭窗格」⌘W 走同一个 closePane（录制中的
    // 确认在 beforeClose → leaveRecording 里）。Agent 浏览器旁另配「收起」按钮：
    // 仅隐藏右侧窗格并保留后台网页供 Agent 继续操作，随时可从终端顶栏或侧栏再展开。
    this.hideBtn = h('button.icon-btn.bw-hide-btn', {
      type: 'button', hidden: true,
      title: '收起浏览器（网页留在后台供 Agent 使用，点终端顶栏「展开浏览器」可再打开）',
      'aria-label': '收起浏览器',
      onclick: () => void this.hidePane(),
    }, icon('panelRightClose'));
    this.closeBtn = createPaneCloseButton(() => closePane(this.key));
    this.head = h('div.pane-head.bw-head',
      globe('bw-globe'), this.tabsEl, this.newBtn, this.headFill, this.agentBtn, this.hideBtn, this.closeBtn);
    const btn = (name, label, fn, ic) => h('button.icon-btn', { type: 'button', title: label, 'aria-label': label, dataset: { op: name }, onclick: fn }, ic);
    this.backBtn = btn('back', '后退', () => this.nav('back'), icon('back'));
    this.fwdBtn = btn('forward', '前进', () => this.nav('forward'), icon('chevron'));
    this.reloadBtn = btn('reload', '刷新', (e) => {
      if (this.reloadHeld && e.detail) { this.reloadHeld = false; return; }
      this.nav(this.cur()?.loading ? 'stop' : 'reload');
    }, icon('refresh'));
    this.reloadBtn.setAttribute('aria-haspopup', 'menu');
    this.reloadBtn.setAttribute('aria-expanded', 'false');
    this.reloadBtn.oncontextmenu = (e) => { e.preventDefault(); this.cancelReloadHold(); this.reloadMenu(); };
    this.reloadBtn.onpointerdown = (e) => {
      this.cancelReloadHold();
      this.reloadHeld = false;
      if (e.button !== 0 || !e.isPrimary || this.reloadBtn.disabled) return;
      this.reloadHoldTimer = setTimeout(() => {
        this.reloadHeld = true;
        this.reloadMenu();
      }, 500);
    };
    for (const event of ['pointerup', 'pointercancel', 'pointerleave', 'lostpointercapture']) {
      this.reloadBtn.addEventListener(event, () => this.cancelReloadHold());
    }
    this.reloadBtn.onkeydown = (e) => {
      if (e.key === 'ArrowDown') { e.preventDefault(); this.reloadMenu(); }
    };
    this.extBtn = btn('openExternal', this.native ? '在系统浏览器打开' : '在新标签页打开', () => this.external(), icon('open'));
    this.inspectBtn = btn('inspect', '检查网页（Web Inspector；不可用时打开 Safari）', () => this.inspect(), icon('code'));
    this.inspectBtn.title = `检查网页（Web Inspector；不可用时打开 Safari）(${isMac ? '⌥⌘I' : 'Ctrl+Alt+I'})`; // K-05
    this.pickBtn = btn('pick', '选取元素发给 Agent', () => this.togglePick(), icon('pick'));
    // FT42-02: next to 选取元素, the other ways to hand this page to an Agent.
    this.pickMenuBtn = h('button.icon-btn.bw-pick-menu', { type: 'button', title: '引用给 Agent', 'aria-label': '引用给 Agent', 'aria-haspopup': 'menu', dataset: { op: 'pickMenu' }, onclick: () => this.pickMenu() }, icon('chevronDown'));
    this.pageActions = pageActions.map((action) => ({ action, el: action.create(this) }));
    this.recordBtn = h('button.btn.sm.bw-record', { type: 'button', title: '演示给 Agent 看', 'aria-label': '演示给 Agent 看', dataset: { op: 'record' }, onclick: () => this.toggleRecord() }, '●');
    // FT127-01/02: the steps recorded so far, and this workspace's demo library.
    this.demoStepsBtn = h('button.btn.sm.bw-demo-steps-btn', { type: 'button', hidden: true, 'aria-label': '查看已录的步骤', 'aria-haspopup': 'dialog', dataset: { op: 'demoSteps' }, onclick: () => showLiveSteps(this) });
    this.demoLibBtn = h('button.icon-btn.bw-demo-lib', { type: 'button', title: '我录过的演示', 'aria-label': '我录过的演示', 'aria-haspopup': 'menu', dataset: { op: 'demoLibrary' }, onclick: () => void demoLibrary(this) }, icon('chevronDown'));
    this.historyBtn = h('button.btn.sm.bw-history', { type: 'button', hidden: true, 'aria-haspopup': 'dialog', 'aria-label': 'Agent 操作记录', onclick: () => this.showHistory() });
    this.controlBtn = h('button.btn.sm.bw-control', { type: 'button', onclick: () => this.toggleGrant() });
    this.problemsBtn = h('button.btn.sm.bw-problems', { type: 'button', hidden: true, 'aria-label': '网页报错', dataset: { op: 'problems' }, onclick: () => this.problemsClick() });
    // A hidden button still needs an accessible name: before the shell reports a zoom (the usual
    // 100% adaptive tab) the pill's label is not set yet, so it starts as "网页缩放".
    this.zoomBtn = h('button.btn.sm.bw-zoom', { type: 'button', hidden: true, 'aria-haspopup': 'menu', 'aria-expanded': 'false', 'aria-label': '网页缩放', title: '网页缩放', dataset: { op: 'zoom' }, onclick: () => this.zoomMenu() });
    this.pageMenuBtn = btn('pageMenu', '页面菜单', () => this.pageMenu(), icon('more'));
    this.pageMenuBtn.setAttribute('aria-haspopup', 'menu');
    const addrIme = createImeGuard();
    this.addrIme = addrIme;
    this.addrItems = [];
    this.addrIndex = -1;
    this.addrPending = null;
    this.addrPendingPreserve = false;
    this.addrSig = '';
    this.addrDrop = h('div.bw-suggest', { 'data-native-overlay': true, id: `bw-suggest-${this.id}`, role: 'listbox', 'aria-label': '地址建议', hidden: true });
    this.addr = h('input.bw-addr', {
      type: 'text', spellcheck: 'false', autocomplete: 'off', 'aria-label': '地址', placeholder: '输入网址或搜索',
      'aria-autocomplete': 'list', 'aria-controls': `bw-suggest-${this.id}`, 'aria-expanded': 'false',
      onkeydown: (e) => this.onAddressKey(e, addrIme),
      // A composition never opens or refreshes the list (InputEvent and the
      // guard both report it: WebKit's redispatch loses isComposing).
      oninput: (e) => { if (!e.isComposing && !addrIme.composing) this.onAddressInput(); },
      // F1: focusing (⌘L or a click) selects the address but never pops a list.
      // Chromium focuses an input from select(); under load this 0 ms timer can
      // fire *after* ⌘F moved the keyboard to the find bar, which used to steal
      // it back (S1). Only select while the address still owns the focus.
      onfocus: () => {
        setTimeout(() => { if (document.activeElement === this.addr) this.addr.select(); }, 0);
        this.closeSuggestions();
      },
      // A click on a suggestion must run before this closes the list.
      onblur: () => setTimeout(() => { if (document.activeElement !== this.addr) this.closeSuggestions(); }, 120),
    });
    bindImeGuard(this.addr, addrIme);
    // S1: while the in-page find bar is open, only the user may move the
    // keyboard to the address (a click, ⌘L, or Tab/Shift+Tab). A layout/tab
    // update can restore focus to the address implicitly; that implicit focus
    // is bounced back to the query so Esc still reaches the find bar.
    ensureKeyboardTabWatch();
    this.addrFocusAllowed = false;
    this.addr.addEventListener('pointerdown', () => { this.addrFocusAllowed = true; });
    this.addr.addEventListener('pointerup', () => { setTimeout(() => { this.addrFocusAllowed = false; }, 0); });
    this.addr.addEventListener('focus', () => {
      const allowed = this.addrFocusAllowed || keyboardTabFocus;
      this.addrFocusAllowed = false;
      keyboardTabFocus = false;
      clearTimeout(keyboardTabFocusTimer);
      keyboardTabFocusTimer = 0;
      if (!allowed && this.findUI?.state.open) this.findUI.input.focus();
    });
    // The standard IME order ends with compositionend and no input after it;
    // read the committed value there too (F3), idempotently.
    this.addr.addEventListener('compositionend', () => this.onAddressInput());
    this.addrWrap = h('div.bw-addr-wrap', this.addr, this.addrDrop);
    this.bar = h('div.bw-bar', { role: 'toolbar', 'aria-label': '浏览器导航' }, this.backBtn, this.fwdBtn, this.reloadBtn, this.addrWrap, this.zoomBtn, this.historyBtn, this.problemsBtn, this.controlBtn, this.recordBtn, this.demoStepsBtn, this.demoLibBtn, this.pickBtn, this.pickMenuBtn, ...this.pageActions.map((x) => x.el), this.pageMenuBtn, this.inspectBtn, this.extBtn);
    // Apply the initial layout before the pane is connected, so the first
    // paint is already the final one (no strip that appears and disappears).
    this.head.hidden = this.singleMode;
    this.bar.classList.toggle('bw-single', this.singleMode);
    if (this.singleMode) {
      // 与 render() 的切换分支保持一致：＋、收起和小 × 一起进紧凑工具栏。
      this.singleActs.replaceChildren(this.newBtn, this.hideBtn, this.closeBtn);
      this.bar.append(this.singleActs);
    }
    this.assistBar = h('div.bw-assist', { hidden: true, role: 'region', 'aria-label': 'Agent 请你帮一下' });
    this.assistKey = null;
    this.assistPoint = null;
    this.findUI = new BrowserFindBar(this);
    this.findLast = '';
    this.lastUrl = null;
    this.agentBar = h('div.bw-agentbar', { hidden: true, role: 'status' });
    this.view = h('div.bw-view', { tabindex: '-1', role: 'document', 'aria-label': '网页内容' });
    this.connectionState = h('div.bw-connection', { role: 'status', 'aria-live': 'polite' });
    this.netHint = h('div.bw-net-hint', { hidden: true, role: 'status' },
      h('span', '页面加载超过 9 秒。如果是远程代理不可用或连接超时，可以检查网络设置。'),
      h('button.btn.sm', { type: 'button', onclick: () => openSettings('network') }, '检查网络设置'));
    this.netTimer = null;
    this.netTab = null;
    this.netLoading = false;
    this.netSticky = false;
    this.downloadBar = h('div.bw-downloads', { hidden: true, 'aria-label': '网页下载' });
    if (!this.st.terminal && this.st.run && typeof agentInfo === 'function') {
      this.st.terminal = agentInfo(this.st.run)?.terminal || null;
    }
    if (this.st.terminal) this.makePreview();
    this.el = h('div.pane.bw-pane', { dataset: { pane: this.key, browser: this.id } }, this.head, this.bar, this.assistBar, this.agentBar, this.connectionState, this.netHint, this.downloadBar, this.previewBar, this.view, this.previewResize);
    for (const type of ['pointerdown', 'keydown']) this.el.addEventListener(type, (event) => {
      if (event.isTrusted && !this.previewBar?.contains(event.target) && !this.previewResize?.contains(event.target)) this.retain();
    }, true);
    this.el.addEventListener('focusin', () => { if (!this.isPreviewing()) notePaneFocus(this.key); this.sendFrame(true); });
    this.el.addEventListener('mousedown', () => { if (!this.isPreviewing()) notePaneFocus(this.key); this.sendFrame(true); });
    this.ro = new ResizeObserver(() => { count('browser.resize'); scheduleFrames(); });
    this.ro.observe(this.view);
    this.agentBarSig = null;
    this.connSig = null;
    this.downloadSig = null;
    this.viewState = null;
    this._updateDirty = false;
    // Set when the user explicitly selects/interacts with a tab in this pane,
    // so background Agent tool calls on other tabs do not yank the view away.
    this.userLockedTab = null;
    this.lastAutoSwitchAt = 0;
    bpanes.set(this.id, this);
    watchMain();
    showCatalogWarning();
    this.render();
  }
  cur() { return tabById(this.st.tab); }
  group() { return groups.find((g) => g.id === this.st.group); }
  pageTabs() { return M.paneTabs(tabs, this.st.group); }
  makePreview() {
    this.previewSite = h('span.bw-preview-site');
    this.previewAction = h('span.bw-preview-action');
    this._previewDragMoved = false;
    const expand = h('button.bw-preview-open', {
      type: 'button', title: '拖动移动小窗；点击展开浏览器', 'aria-label': '展开浏览器',
      onclick: (e) => {
        if (this._previewDragMoved) {
          this._previewDragMoved = false;
          e.preventDefault();
          e.stopPropagation();
          return;
        }
        this.expandPreview();
      },
      onkeydown: (e) => {
        const delta = { ArrowLeft: [-1, 0], ArrowRight: [1, 0], ArrowUp: [0, -1], ArrowDown: [0, 1] }[e.key];
        if (!delta || !this.previewBar?.offsetHeight) return;
        const b = this.previewBounds();
        if (!b) return;
        e.preventDefault();
        const step = e.shiftKey ? 40 : 12;
        const x = Math.min(b.maxX, Math.max(b.minX, (b.sr.left - b.pr.left) + delta[0] * step));
        const y = Math.min(b.maxY, Math.max(b.minY, (b.sr.top - b.pr.top) + delta[1] * step));
        this.setPreviewCoords(b, x, y);
        saveUiNow();
        scheduleFrames();
      },
    }, globe(), this.previewSite, this.previewAction);
    const take = this.previewTake = h('button.bw-preview-take', { type: 'button', hidden: !this.native, title: '展开网页，暂停 Agent 的写操作',
      onclick: () => { if (this.cur()?.takeover) this.releaseTakeover(); else this.expandPreview(true); } }, '接管');
    this.previewBar = h('div.bw-preview-bar', expand, take,
      h('button.icon-btn', { type: 'button', title: '展开浏览器', 'aria-label': '并排查看网页', onclick: () => this.expandPreview() }, icon('maximize')),
      h('button.icon-btn', { type: 'button', title: '收起浏览器，网页在后台保持打开', 'aria-label': '收起浏览器', onclick: () => void this.hidePane() }, icon('chevronDown')));
    this.previewBar.addEventListener('pointerdown', (e) => {
      if (e.button !== 0 || !this.previewBar?.offsetHeight) return;
      if (e.target?.closest?.('.bw-preview-take, .icon-btn')) return;
      const b0 = this.previewBounds();
      if (!b0) return;
      this.endPreviewDrag?.();
      const startX = b0.sr.left - b0.pr.left;
      const startY = b0.sr.top - b0.pr.top;
      const downX = e.clientX, downY = e.clientY;
      const handle = e.target?.closest?.('.bw-preview-open') || this.previewBar;
      let moved = false, frame = 0, latest = null;
      const applyMove = (dx, dy) => {
        const b = this.previewBounds() || b0;
        const x = Math.min(b.maxX, Math.max(b.minX, startX + dx));
        const y = Math.min(b.maxY, Math.max(b.minY, startY + dy));
        this.setPreviewCoords(b, x, y);
        scheduleFrames();
      };
      this.endPreviewDrag = trackPointer(handle, e, {
        move: (ev) => {
          const dx = (ev.clientX ?? downX) - downX;
          const dy = (ev.clientY ?? downY) - downY;
          if (!moved) {
            if (Math.hypot(dx, dy) < 4) return;
            moved = true;
            this._previewDragMoved = true;
            this.previewBar.classList.add('dragging');
            document.body?.classList?.add('dragging');
          }
          latest = { dx, dy };
          if (typeof requestAnimationFrame !== 'function') { applyMove(dx, dy); return; }
          if (!frame) frame = requestAnimationFrame(() => {
            frame = 0;
            if (latest && !this.disposed) applyMove(latest.dx, latest.dy);
          });
        },
        end: () => {
          if (frame && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(frame);
          frame = 0;
          if (moved && latest && !this.disposed) applyMove(latest.dx, latest.dy);
          this.previewBar.classList.remove('dragging');
          document.body?.classList?.remove('dragging');
          this.endPreviewDrag = null;
          if (moved) {
            saveUiNow();
            scheduleFrames();
            setTimeout(() => { this._previewDragMoved = false; }, 0);
          }
        },
      });
    });
    this.previewResize = h('button.bw-preview-resize', {
      type: 'button', tabindex: '-1', title: '拖动调整小窗大小', 'aria-label': '调整浏览器小窗大小',
      onclick: (e) => { e.preventDefault(); e.stopPropagation(); },
    });
    this.previewResize.addEventListener('pointerdown', (e) => {
      if (e.button !== 0 || !this.previewBar?.offsetHeight) return;
      const b0 = this.previewBounds();
      if (!b0) return;
      e.preventDefault();
      e.stopPropagation();
      this.endPreviewDrag?.();
      const startX = b0.sr.left - b0.pr.left;
      const startY = b0.sr.top - b0.pr.top;
      const startW = b0.sr.width;
      const startH = b0.sr.height;
      const downX = e.clientX, downY = e.clientY;
      let frame = 0, latest = null;
      const applySize = (dx, dy) => {
        const pr = b0.pair.getBoundingClientRect();
        const maxW = Math.max(240, Math.min(720, pr.width - startX - 8));
        const maxH = Math.max(168, Math.min(540, pr.height - startY - 8));
        const w = Math.round(Math.min(maxW, Math.max(240, startW + dx)));
        const h = Math.round(Math.min(maxH, Math.max(168, startH + dy)));
        this.st.previewSize = { w, h };
        b0.slot.style.setProperty('--bw-preview-width', `${w}px`);
        b0.slot.style.setProperty('--bw-preview-height', `${h}px`);
        const b = this.previewBounds();
        if (b) this.setPreviewCoords(b, Math.min(b.maxX, Math.max(b.minX, startX)), Math.min(b.maxY, Math.max(b.minY, startY)));
        scheduleFrames();
      };
      document.body?.classList?.add('dragging');
      this.endPreviewDrag = trackPointer(this.previewResize, e, {
        move: (ev) => {
          latest = { dx: (ev.clientX ?? downX) - downX, dy: (ev.clientY ?? downY) - downY };
          if (typeof requestAnimationFrame !== 'function') { applySize(latest.dx, latest.dy); return; }
          if (!frame) frame = requestAnimationFrame(() => {
            frame = 0;
            if (latest && !this.disposed) applySize(latest.dx, latest.dy);
          });
        },
        end: () => {
          if (frame && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(frame);
          frame = 0;
          if (latest && !this.disposed) applySize(latest.dx, latest.dy);
          document.body?.classList?.remove('dragging');
          this.endPreviewDrag = null;
          if (latest) {
            saveUiNow();
            scheduleFrames();
          }
        },
      });
    });
    this.previewToggle = h('button.icon-btn.bw-preview-toggle', { type: 'button', title: '缩至会话小窗', 'aria-label': '缩至会话小窗',
      onclick: () => {
        this.compact = true;
        this.st.compact = true;
        if (this.st.terminal) notePaneFocus('terminal:' + this.st.terminal);
        saveUiNow();
        this.renderPreview(this.cur());
        this.syncPreviewPosition();
        this.previewBar.querySelector('button').focus({ preventScroll: true });
      } }, icon('restore'));
    this.bar.append(this.previewToggle);
    this.compact = typeof this.st.compact === 'boolean' ? this.st.compact : !!this.st.autoBrowser;
  }
  isPreviewing() {
    return !!this.compact && !!this.el?.classList?.contains('bw-previewing')
      && (!this.previewBar || this.previewBar.offsetHeight !== 0);
  }
  previewBounds() {
    const slot = this.el?.parentElement;
    const pair = slot?.classList?.contains('split-child') ? slot.parentElement : null;
    if (!pair?.classList?.contains('browser-pair')) return null;
    const pr = pair.getBoundingClientRect();
    const sr = slot.getBoundingClientRect();
    if (!(pr.width > 0 && pr.height > 0 && sr.width > 0 && sr.height > 0)) return null;
    const head = pair.querySelector(':scope > .split-child:first-child > .pane-term > .pane-head');
    const headH = head && head.offsetHeight > 0 ? head.offsetHeight : 36;
    const minX = 8;
    const maxX = Math.max(minX, pr.width - sr.width - 8);
    const minY = Math.min(headH + 8, Math.max(8, pr.height - sr.height - 8));
    const maxY = Math.max(minY, pr.height - sr.height - 8);
    return { slot, pair, pr, sr, minX, maxX, minY, maxY };
  }
  setPreviewCoords(b, x, y) {
    const rx = b.maxX > b.minX ? (x - b.minX) / (b.maxX - b.minX) : 1;
    const ry = b.maxY > b.minY ? (y - b.minY) / (b.maxY - b.minY) : 0;
    this.st.previewPos = { rx: Math.min(1, Math.max(0, rx)), ry: Math.min(1, Math.max(0, ry)) };
    this.applyPreviewSlotStyle(b.slot, Math.round(x), Math.round(y));
  }
  applyPreviewSlotStyle(slot, x, y) {
    if (!slot?.style) return;
    if (this.previewSlot && this.previewSlot !== slot) this.clearPreviewSlotStyle(this.previewSlot);
    const prev = this._placedPreview;
    if (this.previewSlot === slot && prev && prev.x === x && prev.y === y) return;
    this.previewSlot = slot;
    this._placedPreview = { x, y };
    slot.style.setProperty('--bw-preview-left', `${x}px`);
    slot.style.setProperty('--bw-preview-top', `${y}px`);
    slot.style.setProperty('--bw-preview-right', 'auto');
  }
  clearPreviewSlotStyle(slot = this.previewSlot) {
    if (slot?.style) {
      slot.style.removeProperty('--bw-preview-left');
      slot.style.removeProperty('--bw-preview-top');
      slot.style.removeProperty('--bw-preview-right');
      slot.style.removeProperty('--bw-preview-width');
      slot.style.removeProperty('--bw-preview-height');
    }
    if (!slot || this.previewSlot === slot) {
      this.previewSlot = null;
      this._placedPreview = null;
    }
  }
  syncPreviewPosition() {
    const pos = this.st?.previewPos;
    const size = this.st?.previewSize;
    const slot = this.el?.parentElement;
    if (this.previewSlot && this.previewSlot !== slot) this.clearPreviewSlotStyle(this.previewSlot);
    if (!this.el?.classList?.contains('bw-previewing')) {
      if (this.previewSlot) this.clearPreviewSlotStyle(slot);
      return;
    }
    if (size && Number.isFinite(size.w) && Number.isFinite(size.h) && slot?.style) {
      const pr = slot.parentElement?.getBoundingClientRect?.();
      const w = Math.round(Math.min(Math.max(240, (pr?.width || 800) - 16), Math.max(240, size.w)));
      const h = Math.round(Math.min(Math.max(168, (pr?.height || 600) - 52), Math.max(168, size.h)));
      this.previewSlot = slot;
      slot.style.setProperty('--bw-preview-width', `${w}px`);
      slot.style.setProperty('--bw-preview-height', `${h}px`);
    }
    if (!pos || !Number.isFinite(pos.rx) || !Number.isFinite(pos.ry)) {
      if (!size && this.previewSlot) this.clearPreviewSlotStyle(slot);
      return;
    }
    const b = this.previewBounds();
    if (!b) return;
    const rx = Math.min(1, Math.max(0, pos.rx));
    const ry = Math.min(1, Math.max(0, pos.ry));
    this.applyPreviewSlotStyle(b.slot, Math.round(b.minX + rx * (b.maxX - b.minX)), Math.round(b.minY + ry * (b.maxY - b.minY)));
  }
  expandPreview(take = false) {
    const t = this.cur();
    if (!t || this.disposed || this.ws !== app.wsId || this.hostID !== activeHostID()) return;
    this.compact = false;
    this.retain();
    this.renderPreview(t);
    if (take) nativeBrowser('takeover', { tab: t.id });
    this.focus();
  }
  renderPreview(t) {
    const enabled = !!t && this.connectionState.hidden && app.settings.browserPreview
      && !assistance.has(t.id) && !loadErrors.has(t.id)
      && !this.findUI.state.open && recording?.pane !== this.key && picking !== t.id && !this.st.detached;
    if (this.previewToggle.hidden !== !enabled) this.previewToggle.hidden = !enabled;
    const previewing = enabled && this.compact;
    this.el.classList.toggle('bw-previewing', previewing);
    if (previewing) queueMicrotask(() => { if (!this.disposed) this.syncPreviewPosition(); });
    else this.clearPreviewSlotStyle();
    if (!previewing) return;
    // Only a host and a verb are needed here. Keep URLs, selectors and typed
    // values out of the card and its accessible labels.
    const taken = !!t.takeover;
    const canTake = this.native && (taken || t.owner !== 'user');
    if (this.previewTake) {
      if (this.previewTake.hidden !== !canTake) this.previewTake.hidden = !canTake;
      if (canTake) {
        const takeLabel = taken ? '交还' : '接管';
        const takeTitle = taken ? '交还给 Agent 继续操作' : '展开网页，暂停 Agent 的写操作';
        if (this.previewTake.textContent !== takeLabel) this.previewTake.textContent = takeLabel;
        if (this.previewTake.title !== takeTitle) this.previewTake.title = takeTitle;
      }
    }
    const act = activity.get(this.st.run || this.st.session || this.st.terminal);
    const live = !taken && M.busyActivity(act) && act.tab === t.id;
    const site = domainOf(t.url) || '浏览器';
    const action = taken ? (t.agentWaiting ? '等交还' : '已接管') : live ? M.actionText(act.op) : t.loading ? '加载中' : '已打开';
    if (this.previewSite.textContent !== site) this.previewSite.textContent = site;
    if (this.previewAction.textContent !== action) this.previewAction.textContent = action;
    this.previewBar.classList.toggle('is-busy', live);
  }
  retain() {
    let dirty = false;
    if (this.compact) {
      this.compact = false;
      this.el.classList.remove('bw-previewing');
      this.clearPreviewSlotStyle?.();
      scheduleFrames();
    }
    if (this.st.compact !== false) {
      this.st.compact = false;
      dirty = true;
    }
    if (this.st.autoBrowser) {
      delete this.st.autoBrowser;
      dirty = true;
    }
    if (dirty) saveUiNow();
  }
  canCloseEmpty() {
    const owner = this.st.autoBrowser, group = this.group();
    return !!owner && observedAutoBrowsers.has(owner) && !!owner.session && owner.hostID === this.hostID && owner.ws === this.ws
      && owner.group === this.st.group && group?.id === owner.group && group.session === owner.session
      && !this.disposed && !this.st.detached && !this.st.name && !group.name
      && !this.groupCloseRequest && recording?.pane !== this.key && !this.pageTabs().length;
  }
  label() { return M.groupLabel(this.group(), this.cur(), this.st.name); }
  async ensureGroup() {
    if (this.disposed || this.ws !== workspace || this.hostID !== workspaceHost) return null;
    if (this.st.group) return this.st.group;
    if (!this.creatingGroup) {
      const pending = apiFor(this.hostID).createBrowserGroup(this.ws).then((g) => {
        // A selection or lifecycle change retires this receipt. It cannot
        // rebind a pane that now shows another group, or save into another UI.
        if (this.disposed || this.creatingGroup !== pending || this.st.group
          || this.ws !== workspace || this.hostID !== workspaceHost) return null;
        this.st.group = g.id;
        if (!groups.some((x) => x.id === g.id)) groups.push(g);
        saveUiNow();
        return g.id;
      }).finally(() => { if (this.creatingGroup === pending) this.creatingGroup = null; });
      this.creatingGroup = pending;
    }
    return this.creatingGroup;
  }
  async rename(name) {
    if (this.disposed || this.ws !== workspace || this.hostID !== workspaceHost) return;
    this.retain();
    const group = await this.ensureGroup();
    if (!group || this.disposed || this.ws !== workspace || this.hostID !== workspaceHost) return;
    await apiFor(this.hostID).renameBrowserGroup(this.ws, group, name);
    if (this.disposed || this.ws !== workspace || this.hostID !== workspaceHost || this.st.group !== group) return;
    if (this.group()) {
      this.group().name = name;
      tabsSig = null;
    }
    this.st.name = name;
    saveUiNow();
    this.render();
  }
  async beforeClose() {
    const { hostID, ws, st } = this;
    // Every way to close the pane (⌘W, its tab, the layout menu) asks first
    // when a demo is being recorded in it.
    if (!this.serverClosed && !(await this.leaveRecording('关闭窗格'))) return false;
    const group = st.group;
    let request;
    try {
      if (this.disposed) throw new Error('浏览器窗格已销毁，关闭已取消');
      if (this.groupCloseRequest) throw new Error('浏览器正在关闭，请等待确认');
      if (!group || this.serverClosed) return true;
      if (inShell()) {
        request = this.groupCloseRequest = beginGroupClose(hostID, ws, group);
        await request.send('groupClosePrepare');
        request.check();
      }
      const deletion = apiFor(hostID).closeBrowserGroup(ws, group);
      const result = await (request ? request.wait(deletion) : deletion);
      const closure = result?.closure;
      const validMembers = members => Array.isArray(members)
        && members.every(t => t && typeof t.id === 'string' && t.id && typeof t.created === 'string')
        && new Set(members.map(t => t.id)).size === members.length;
      if (result?.ok !== true || !Number.isSafeInteger(closure?.revision) || closure.revision < 1
        || typeof closure.epoch !== 'string' || !validMembers(closure.tabs) || !validMembers(closure.live)
        || closure.tabs.some(t => closure.live.some(live => live.id === t.id))) {
        throw new Error('浏览器删除确认缺少有效的页面身份，请刷新后重试。');
      }
      // Only this successful commit can authorize release of captured instances.
      if (request) await request.send('groupClosed', { closure });
      return true;
    }
    catch (e) { if (e.status === 404) return true; toastError('关闭浏览器失败：', e); return false; }
    finally {
      request?.finish();
      if (request && this.groupCloseRequest === request) {
        this.groupCloseRequest = null;
        // A committed directory can precede the HTTP receipt. Reconcile its
        // missing pane only after this transaction has confirmed or cancelled.
        if (this.serverClosed && !this.disposed) void closePane(this.key, { ask: false });
      }
    }
  }
  logo() { return globe(); }
  status() { return null; }
  agentRun() {
    if (this.st.run) return this.st.run;
    const sess = this.group()?.session || this.st.session || '';
    const match = sess.match(/\/run\/([^/]+)$/);
    if (match) return match[1];
    if (!this.st.group) {
      const cur = this.cur();
      return cur ? (M.ownerRun(cur.owner) || '') : '';
    }
    for (const t of this.pageTabs()) {
      const r = M.ownerRun(t.owner);
      if (r) return r;
    }
    return '';
  }
  async hidePane() {
    if (this.disposed) return false;
    if (!(await this.leaveRecording('收起浏览器'))) return false;
    const run = this.agentRun();
    const terminal = this.agentTerminal();
    const sess = this.group()?.session || this.st.session || '';
    dismiss({
      ...this.st,
      run: run || this.st.run || '',
      terminal: terminal || this.st.terminal || this.group()?.terminal || '',
      session: sess,
    });
    await closePane(this.key, { ask: false, keepBrowser: true });
    if (typeof badges === 'function') badges();
    return true;
  }
  agentTerminal() {
    if (this.agentRun()) return '';
    if (this.st.terminal) return this.st.terminal;
    const g = this.group();
    if (g?.terminal) return g.terminal;
    const so = M.sessionOwner(g?.session || this.st.session || '');
    if (so?.kind === 'terminal') return so.id;
    if (!this.st.group) {
      const cur = this.cur();
      return cur ? (M.ownerTerminal(cur.owner) || '') : '';
    }
    for (const t of this.pageTabs()) {
      const term = M.ownerTerminal(t.owner);
      if (term) return term;
    }
    return '';
  }
  externalSession() {
    if (this.agentRun() || this.agentTerminal()) return '';
    const so = M.sessionOwner(this.group()?.session || this.st.session || '');
    if (so?.kind === 'session') return so.id;
    if (!this.st.group) {
      const cur = this.cur();
      return cur ? (M.ownerSession(cur.owner) || '') : '';
    }
    for (const t of this.pageTabs()) {
      const s = M.ownerSession(t.owner);
      if (s) return s;
    }
    return '';
  }
  isSoloPane() {
    if (typeof tabOfPane === 'function' && typeof leafKeysOf === 'function') {
      const tab = tabOfPane(this.key);
      if (tab) return leafKeysOf(tab).length <= 1;
    }
    const view = this.el?.closest?.('.term-tabview');
    if (view) return view.classList.contains('single');
    return true;
  }
  canCollapse() {
    if (this.agentRun() || this.agentTerminal() || this.externalSession()) return true;
    return !!(this.cur() && this.pageTabs().length > 0 && !this.isSoloPane());
  }
  syncHideBtn() {
    if (!this.hideBtn) return;
    const show = this.canCollapse();
    if (this.hideBtn.hidden !== !show) this.hideBtn.hidden = !show;
    if (show) {
      const bound = !!(this.agentRun() || this.agentTerminal());
      const title = bound
        ? '收起浏览器（网页留在后台供 Agent 使用，点终端顶栏「展开浏览器」可再打开）'
        : '收起浏览器（仅关闭窗格，网页留在后台不销毁）';
      if (this.hideBtn.title !== title) this.hideBtn.title = title;
    }
  }
  update() { this.render(); }
  ensureOpen() {
    if (this._updateDirty) { this._updateDirty = false; this.render(); }
    scheduleFrames();
  }
  refit() { this.syncHideBtn(); scheduleFrames(); }
  focus() {
    if (this._updateDirty) { this._updateDirty = false; this.render(); }
    if (this.st.autoBrowser || this.isPreviewing?.()) this.retain();
    notePaneFocus(this.key);
    // Automatic pane focus (new pane, layout, outer tab refresh) must not take
    // the keyboard from an open find query (S1). The user's own Esc or ⌘L moves
    // it explicitly.
    if (this.findUI?.state.open && document.activeElement === this.findUI.input) { this.sendFrame(true); return; }
    if (this.cur() && this.native) this.view.focus(); else this.addr.focus();
    this.sendFrame(true);
  }
  // The page and the native page view share one window first responder. ⌘F/⌘L
  // move the keyboard to Argo's own input; Esc puts it back on the page.
  requestKeyboard(target) {
    const t = this.cur();
    if (this.native && t) nativeBrowser('keyboard', { tab: t.id, target });
  }
  focusAddress() {
    // The user asked for the address (⌘L): allowed even while find is open.
    this.addrFocusAllowed = true;
    this.addr.focus();
    this.addrFocusAllowed = false;
    this.addr.select();
    this.requestKeyboard('page');
    return true;
  }
  openFind() {
    // An old shell ignores the `find` op and never answers; without the
    // capability the bar would open and stay empty forever (S-2).
    if (!shellHas(SHELL_CAP.browserFind)) { toast(shellUpgradeToast('网页查找'), 'warn'); return true; }
    return this.findUI.open();
  }

  // ---------- address completion (shell-matched; the page sees at most 8) ----------

  // Called only by a user's input or compositionend (F1). Sends just the text;
  // the shell matches it against open tabs and its bounded history and answers
  // with at most 8 rows. Focusing the field or a late answer never opens a list.
  onAddressInput() {
    if (!this.native) return;
    const query = this.addr.value;
    this.addrIndex = -1; // F2: typing never preselected a candidate
    this.paintSuggestions();
    if (!query.trim()) { this.closeSuggestions(); return; }
    this.querySuggestions(query, false);
  }
  querySuggestions(query, preserveSelection) {
    if (!this.native) return false;
    // No completion capability: do not post a `browserHistory` op that an old
    // shell drops. The address bar still navigates; it just has no dropdown.
    if (!shellHas(SHELL_CAP.browserHistory)) return false;
    this.addrPending = query;
    this.addrPendingPreserve = !!preserveSelection;
    nativeBrowser('browserHistory', { action: 'suggest', query });
    return true;
  }
  applyCandidates(list) {
    const candidates = (Array.isArray(list) ? list : [])
      .filter((c) => c && /^https?:\/\//i.test(String(c.url || '')))
      .slice(0, MAX_SUGGESTIONS)
      .map((c) => ({ url: String(c.url), title: String(c.title || ''), source: String(c.source || ''), domain: domainOf(c.url) }));
    // F14: a catalog refresh keeps the selected row by URL; a new query does
    // not (addrIndex was reset when the input arrived). Unchanged content is
    // left alone, so a mousedown/mouseup pair is never split by a rebuild.
    const selected = this.addrPendingPreserve && this.addrIndex >= 0
      ? this.addrItems[this.addrIndex]?.url : null;
    const sig = JSON.stringify(candidates.map((c) => [c.url, c.title, c.source]));
    this.addrItems = candidates;
    this.addrIndex = selected ? candidates.findIndex((c) => c.url === selected) : -1;
    if (!candidates.length) { this.closeSuggestions(); return; }
    if (!this.addrDrop.hidden && sig === this.addrSig) { this.paintSuggestions(); return; }
    this.addrSig = sig;
    this.renderSuggestions();
  }
  renderSuggestions() {
    const open = this.addrItems.length > 0;
    this.addrDrop.hidden = !open;
    this.addr.setAttribute('aria-expanded', String(open));
    this.addrDrop.replaceChildren(...this.addrItems.map((item, i) => h('button.bw-suggest-row', {
      type: 'button', role: 'option', title: item.url,
      'aria-selected': String(i === this.addrIndex), 'aria-label': `${item.title} ${item.domain}`,
      // Keep the address focused so the row's click (and the list) survives.
      onmousedown: (e) => e.preventDefault(),
      onclick: () => { this.addrIndex = i; this.chooseSuggestion(false); },
    }, h('span.bw-suggest-title', item.title || item.domain), h('span.bw-suggest-domain', item.domain))));
    // F13: the list may not run past the pane's bottom; scroll inside it.
    this.addrDrop.style.maxHeight = `${Math.max(120, Math.min(320, this.view.clientHeight - 8))}px`;
    // The dropdown is a popup over the native page view (U144): its rect must
    // reach the shell so the view is parked behind a snapshot.
    if (open) scheduleFrames();
  }
  paintSuggestions() {
    const rows = this.addrDrop.children;
    for (let i = 0; i < rows.length; i++) {
      const on = i === this.addrIndex;
      rows[i].setAttribute('aria-selected', String(on));
      if (!on) continue;
      // Scroll only the list, never the pane (a pane-level scroll would move
      // the toolbar out of view).
      const top = rows[i].offsetTop, bottom = top + rows[i].offsetHeight;
      if (top < this.addrDrop.scrollTop) this.addrDrop.scrollTop = top;
      else if (bottom > this.addrDrop.scrollTop + this.addrDrop.clientHeight) {
        this.addrDrop.scrollTop = bottom - this.addrDrop.clientHeight;
      }
    }
  }
  moveSuggestion(delta) {
    if (!this.addrItems.length) return;
    if (this.addrIndex < 0) this.addrIndex = delta > 0 ? 0 : this.addrItems.length - 1;
    else this.addrIndex = (this.addrIndex + delta + this.addrItems.length) % this.addrItems.length;
    this.paintSuggestions();
  }
  chooseSuggestion(complete) {
    const item = this.addrItems[this.addrIndex];
    if (!item) return false;
    this.closeSuggestions();
    if (complete) { this.addr.value = item.url; this.addr.select(); return true; }
    this.addr.value = M.displayUrl(item.url);
    this.go(item.url);
    this.requestKeyboard('tab');
    return true;
  }
  closeSuggestions() {
    const wasOpen = !this.addrDrop.hidden;
    this.addrItems = [];
    this.addrIndex = -1;
    this.addrPending = null;
    this.addrPendingPreserve = false;
    this.addrSig = '';
    this.addrDrop.hidden = true;
    this.addrDrop.replaceChildren();
    this.addr.setAttribute('aria-expanded', 'false');
    if (wasOpen) scheduleFrames();
  }
  onAddressKey(e, ime) {
    // Composition Enter (and WebKit's unmarked redispatch) must not navigate.
    if (ime.ownsKeyDown(e)) return;
    const open = !this.addrDrop.hidden && this.addrItems.length > 0;
    if (open) {
      if (e.key === 'ArrowDown') { e.preventDefault(); this.moveSuggestion(1); return; }
      if (e.key === 'ArrowUp') { e.preventDefault(); this.moveSuggestion(-1); return; }
      if (e.key === 'Tab' && this.addrIndex >= 0) { e.preventDefault(); this.chooseSuggestion(true); return; }
      if (e.key === 'Enter' && this.addrIndex >= 0) { e.preventDefault(); this.chooseSuggestion(false); return; }
    }
    if (e.key === 'Enter') {
      // F2: nothing selected (the default) — the typed text is the URL/search.
      e.preventDefault();
      this.closeSuggestions();
      this.go(this.addr.value);
      this.requestKeyboard('tab');
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      // B-1: cancel the in-flight query even when the list is not open yet.
      // closeSuggestions() clears addrPending, so a delayed answer cannot
      // reopen a list the user already dismissed with Esc.
      this.closeSuggestions();
      if (!open) {
        this.addr.value = M.displayUrl(this.cur()?.url);
        this.addr.select();
      }
    }
  }
  hasNativeFocus() { return nativeFocus.get(this.id)?.tab === this.cur()?.id && this.frame().visible; }
  frame() {
    const t = this.cur();
    const b = this.view.getBoundingClientRect();
    const visible = !this.disposed && this.ws === app.wsId && !!t && this.native && !document.hidden &&
      !loadErrors.has(t.id) &&
      this.view.isConnected && this.view.offsetParent !== null && b.width > 0 && b.height > 0;
    // A compact request may be a full pane after switching to terminal mode
    // or zooming the split. Only shrink the native surface in a visible card.
    const preview = visible && this.previewBar?.offsetHeight > 0;
    return { tab: t ? t.id : null, rect: { x: b.left, y: b.top, width: b.width, height: b.height }, visible, preview };
  }
  applyToolbarForWidth(barWidth) {
    this.lastBarWidth = barWidth;
    this.toolbarDirty = false;
    const cur = this.cur();
    const rec = (!recording?.hostID || recording.hostID === this.hostID) && recording?.tab === cur?.id && recording?.ws === this.ws;
    const plan = M.toolbarPlan({
      width: barWidth, single: this.singleMode === true, native: this.native, recording: !!rec,
      history: histories.get(cur?.id)?.length > 0,
      grant: host?.available ? 'mine' : host?.leaseActive && host?.leaseWorkspace && host.leaseWorkspace !== this.ws ? 'other' : 'none',
      problems: this.renderProblems()?.mode || null,
    });
    // Same value on most frames: writing it anyway dirties style/layout from a
    // ResizeObserver tick, the exact churn the `hidden` writes below avoid.
    if (this.controlBtn.textContent !== plan.control) this.controlBtn.textContent = plan.control;
    // Write only when the desired value differs: assigning the same `hidden`
    // value still dirties style/layout in Blink, and this method runs from a
    // ResizeObserver. The repeated writes used to feed the observer every
    // frame, pegging the renderer (a restored browser pane could block load).
    const want = plan.hidden;
    for (const [name, value] of Object.entries(want)) {
      if (this[name].hidden !== value) this[name].hidden = value;
    }
    // Page actions remain available in the page menu. In a narrow pane their
    // extra toolbar buttons must give the address and grant controls room.
    for (const { action, el } of this.pageActions) {
      const hidden = !this.native || plan.narrow || !action.visible(this, cur);
      if (el.hidden !== hidden) el.hidden = hidden;
    }
  }
  commitFrame(force = false) {
    const f = this.frame();
    if (recording?.pane === this.key && !f.visible && !overlayOpen() && !document.hidden) stopRecording();
    const key = `${f.tab}|${f.visible}|${!!f.preview}|${f.rect.x},${f.rect.y},${f.rect.width},${f.rect.height}`;
    if (!force && key === this.sentFrame) { count('browser.frameSkipped'); return f; }
    this.sentFrame = key;
    nativeAction({ type: 'browserFrame', hostID: this.hostID, pane: this.key, ws: this.ws, tab: f.tab, rect: f.rect, visible: f.visible, ...(f.preview && { preview: true }) });
    // B-01: which tab is on screen decides whether a browser ask-user is being read.
    const shown = `${f.tab}|${f.visible}`;
    if (shown !== this.shownKey) { this.shownKey = shown; bus.emit('browser-shown'); }
    return f;
  }
  // The shell answers every browserFrame by laying out its native view and
  // pushing the tab list back, and a tab push re-renders this pane, which
  // sends a frame again. A frame that says nothing new is therefore never
  // posted: only a changed tab, rect or visibility, or `force` (the user
  // focused this pane, so the shell must make it the owner of the tab's view).
  sendFrame(force = false) {
    if (!this.native) return null;
    this.applyToolbarForWidth(this.bar.clientWidth);
    return this.commitFrame(force);
  }
  // A ResizeObserver tick only matters when this pane places a native view.
  // With no tab there is nothing to position; telling the native side once is
  // enough. Re-sending on every tick made the toolbar's width-dependent button
  // visibility oscillate against the observer and could peg the renderer on a
  // reload that restored an empty browser pane.
  needsFrameSync() {
    if (!this.native) return false;
    if (this.cur()) { this.emptyFrameSent = false; return true; }
    if (this.emptyFrameSent) return false;
    this.emptyFrameSent = true;
    return true;
  }
  syncVisibility() {
    if (this.needsFrameSync()) return this.sendFrame();
    return null;
  }
  show(id, { quiet = false } = {}) {
    this.navigationRequest = null;
    this.creatingGroup = null;
    // An explicit selection supersedes cold restoration, including before
    // this pane receives its first catalog or when the saved tab is reselected.
    this.started = true;
    const page = tabById(id);
    if (page?.group) this.st.group = page.group;
    if (this.st.tab !== id) {
      if (recording?.pane === this.key) stopRecording();
      if (typeof closeHistoryPopover === 'function' && closeHistoryPopover.pane === this.key) closeHistoryPopover();
      if (typeof closeProblemsPopover === 'function' && closeProblemsPopover.pane === this.key) closeProblemsPopover();
      this.findUI.close(false);
      this.closeSuggestions();
      this.st.tab = id;
      saveUiNow();
      const t = tabById(id);
      if (t && !M.ownerRun(t.owner)) lastMine = id;
      if (!quiet && t && this.native) nativeBrowser('activate', { tab: id });
      this.render();
      refreshTabs();
    } else if (id && !quiet && this.native) nativeBrowser('activate', { tab: id });
    scheduleFrames();
  }
  startPage() {
    this.navigationRequest = null;
    this.creatingGroup = null;
    if (this.st.autoBrowser) this.retain();
    if (recording?.pane === this.key) stopRecording();
    if (typeof closeHistoryPopover === 'function' && closeHistoryPopover.pane === this.key) closeHistoryPopover();
    if (typeof closeProblemsPopover === 'function' && closeProblemsPopover.pane === this.key) closeProblemsPopover();
    this.findUI.close(false);
    this.closeSuggestions();
    this.st.tab = null;
    this.userLockedTab = '';
    this.started = true;
    saveUiNow();
    this.render();
    refreshTabs();
    scheduleFrames();
    this.addr.focus();
  }
  async go(text) {
    const request = this.navigationRequest = {}, selected = this.st.tab;
    const current = () => this.navigationRequest === request && !this.disposed
      && !this.serverClosed && !this.groupCloseRequest && this.st.tab === selected
      && this.ws === workspace && this.hostID === workspaceHost;
    if (!current()) return false;
    const url = M.normalizeUrl(text);
    if (!url || !isHttpUrl(url)) { toast('只能打开 http 或 https 网址', 'warn'); return false; }
    if (this.st.autoBrowser) this.retain();
    this.userLockedTab = this.st.tab ?? '';
    if (!this.native) { openSystem(url); return true; }
    const t = this.cur();
    this.clearLoadError(t?.id);
    try {
      const group = t ? t.group : await this.ensureGroup();
      if (!current() || (!t && !group)) return false;
      return nativeBrowser(t ? 'navigate' : 'open', t ? { tab: t.id, url } : { url, group });
    } catch (e) { if (current()) toastError('打开网页失败：', e); return false; }
    finally { if (this.navigationRequest === request) this.navigationRequest = null; }
  }
  nav(what, args = {}) { const t = this.cur(); this.clearLoadError(t?.id); if (t && this.native) nativeBrowser(what, { ...args, tab: t.id }); }
  cancelReloadHold() { clearTimeout(this.reloadHoldTimer); }
  reloadMenu() {
    if (this.disposed || this.reloadBtn.disabled) return;
    const r = this.reloadBtn.getBoundingClientRect();
    contextMenu(r.left, r.bottom, [
      { label: '刷新', icon: 'refresh', key: shortcutOf('browserReload'), onClick: () => this.nav('reload') },
      { label: '硬刷新（忽略缓存）', icon: 'refresh', key: shortcutOf('browserHardReload') || shortcutOf('reviewAgent'), onClick: () => this.nav('reload', { hard: true }) },
    ], { anchor: this.reloadBtn, label: '刷新网页' });
  }
  /// The load-error overlay is the page's own state: drop it and show the page
  /// area again as soon as the user asks for a navigation (OR-016).
  clearLoadError(id) {
    if (!id || !loadErrors.delete(id)) return false;
    this.render();
    return true;
  }
  retryLoad(t) {
    this.clearLoadError(t.id);
    const url = M.normalizeUrl(t.url) || t.url;
    if (!url || !isHttpUrl(url)) { this.addr.focus(); this.addr.select(); return; }
    nativeBrowser('navigate', { tab: t.id, url });
  }
  external() {
    const url = M.normalizeUrl(this.addr.value) || this.cur()?.url;
    if (M.isWebUrl(url)) openSystem(url);
  }
  // FT61-05: after a keyboard close the server removed the tab: focus its
  // neighbour (or, for the shown tab, its successor), or the address bar
  // when none is left or the strip is gone. A close still pending
  // waits; a stale one (the keyboard went elsewhere, even the address bar,
  // or 10 s) is dropped.
  applyCloseFocus(mine) {
    const c = this.closeFocus;
    if (!c) return;
    if (Date.now() - c.at > 10_000 || (document.activeElement && document.activeElement !== document.body && !this.tabsEl.contains(document.activeElement))) { this.closeFocus = null; return; }
    if (mine.some((x) => x.id === c.closed)) return;
    this.closeFocus = null;
    // BG160-01: a tab closed in the background leaves the page on screen (and
    // a demo being recorded there) alone: only the keyboard moves. The shown
    // tab's successor was already chosen by onTabs (nextTabFor, same owner):
    // the keyboard follows it. With one tab left the strip is hidden (single
    // row): the address bar.
    const id = c.shown ? this.st.tab : c.next;
    const next = id && !this.head.hidden && mine.some((x) => x.id === id) ? this.tabsEl.querySelector(`[data-tab="${CSS.escape(id)}"]`) : null;
    if (next) next.focus(); else this.addr.focus();
  }
  // BG160-01: leaving the tab a demo is being recorded in ends the recording;
  // by hand, with steps recorded, the user is asked first. The steps then go
  // to the review list (FT127-01), never straight to an Agent.
  async leaveRecording(what, tabId = null) {
    if (recording?.pane !== this.key || recording.stopping || !recording.count) return true;
    if (tabId && tabId !== recording.tab) return true;
    return confirmDialog('正在录制演示', `已录 ${recording.count} 步。${what}会结束录制；结束后先检查步骤，再决定是否交给 Agent。`,
      { ok: `结束录制并${what}`, cancel: '继续录制' });
  }
  async userShow(id) {
    if (id !== this.st.tab && !(await this.leaveRecording('切换标签'))) return false;
    this.userLockedTab = id;
    this.show(id);
    return true;
  }
  async userClose(t, before) {
    if (!(await this.leaveRecording('关闭标签', t.id))) return false;
    before?.();
    this.closeTab(t);
    return true;
  }
  // FT51-03: the strip's right-click menu, worded like the terminal tabs' (ST-06).
  tabMenu(t, x, y) {
    const ids = [...this.tabsEl.querySelectorAll('[role=tab]')].map((el) => el.dataset.tab);
    const others = M.closeOthers(ids, t.id), right = M.closeRight(ids, t.id);
    const items = [
      { label: '关闭标签', icon: 'x', onClick: () => void this.userClose(t) },
      { label: '关闭其他标签', icon: 'x', danger: true, disabled: !others.length, onClick: () => void this.closeMany(others) },
      { label: '关闭右侧标签', icon: 'x', danger: true, disabled: !right.length, onClick: () => void this.closeMany(right) },
    ];
    for (const g of M.groupTabs(tabs).agents) {
      const live = M.isActive(activity.get(g.run));
      const plan = M.closeGroupPlan(g.tabs, live ? activity.get(g.run)?.tab : null);
      items.push({ label: `关闭 ${agentName(g.run)} 打开的全部`, sub: plan.label, icon: 'x', danger: true, disabled: !plan.close.length, onClick: () => void this.closeMany(plan.close) });
    }
    contextMenu(x, y, items, { label: `标签 ${M.tabLabel(t)}` });
  }
  // Each goes through the shell's own close, so it lands in 最近关闭 (⌘⇧T).
  async closeMany(ids) {
    const list = ids.map(tabById).filter(Boolean);
    if (!list.length) return;
    if (recording && list.some((t) => t.id === recording.tab) && !(await this.leaveRecording('关闭标签', recording.tab))) return;
    for (const t of list) this.closeTab(t);
    if (this.native) toast(`已关闭 ${list.length} 个标签；可在「最近关闭」里找回（⌘⇧T）`);
  }
  closeTab(t) { if (this.native) nativeBrowser('close', { tab: t.id }); else toast('请在本地 Argo 客户端关闭网页', 'warn'); }
  async reorder(from, to) {
    if (!this.native) return;
    const ids = tabs.map((t) => t.id), i = ids.indexOf(from), j = ids.indexOf(to);
    if (i < 0 || j < 0 || i === j) return;
    ids.splice(i, 1); ids.splice(j, 0, from);
    nativeBrowser('reorder', { tabs: ids });
  }
  inspect() {
    const t = this.cur();
    if (!t) return;
    nativeInspect(t.id);
  }
  // FT42-02: the menu beside 选取元素.
  pickMenu() {
    const r = this.pickMenuBtn.getBoundingClientRect();
    contextMenu(r.left, r.bottom + 4, [
      { label: '选取元素发给 Agent', icon: 'pick', onClick: () => this.togglePick() },
      { label: '把选中文字引用给 Agent', icon: 'send', key: shortcutOf('quoteSelection'), title: '没有选中文字时引用当前页面（标题和网址）；只放进输入框，不会自动发送', onClick: () => quotePage(this) },
    ], { anchor: this.pickMenuBtn, label: '引用给 Agent' });
  }
  togglePick() {
    const t = this.cur();
    if (t) nativeBrowser('pick', { tab: t.id, on: picking !== t.id });
  }
  toggleRecord() {
    if (recording) { stopRecording(); return; }
    const item = pendingDemo();
    if (item) { if (item.edited) void sendDemo(); else void reviewDemo(); return; }
    const t = this.cur();
    if (t) nativeBrowser('record', { tab: t.id, on: true });
  }
  toggleGrant() {
    if (!host?.connected || !host?.ready) return;
    const mine = !!host?.available;
    if (!mine && host?.leaseActive && host?.leaseWorkspace && host.leaseWorkspace !== this.ws) {
      toast(`当前已授权给工作区 ${host.leaseWorkspace}`, 'warn');
      return;
    }
    nativeControl(mine ? 'revoke' : 'grant');
  }
  releaseTakeover() {
    const t = this.cur();
    if (t && this.native) nativeBrowser('releaseTakeover', { tab: t.id });
  }
  renderAgentBar() {
    const t = this.cur(), run = t && M.ownerRun(t.owner);
    const taken = takenOver(t), waiting = taken && t.agentWaiting;
    const grants = !run && !taken ? t?.grantedRuns || [] : [];
    const hidden = (!run && !taken && !grants.length) || assistance.has(t?.id);
    if (this.agentBar.hidden !== hidden) this.agentBar.hidden = hidden;
    if (hidden) {
      clearTimeout(this.barTimer);
      if (this.agentBarSig === 'hidden') return;
      this.agentBarSig = 'hidden';
      this.agentBar.replaceChildren();
      return;
    }
    if (grants.length) {
      // The user's own page that Agents may drive for now: who, and a way to
      // take it back (it also ends by itself on another site).
      clearTimeout(this.barTimer);
      const grantNames = grants.map((r) => agentName(r));
      const sig = JSON.stringify(['grants', t.id, t.ws, grants, grantNames]);
      if (sig === this.agentBarSig) return;
      this.agentBarSig = sig;
      this.agentBar.classList.remove('taken');
      this.agentBar.replaceChildren(globe('bw-fav'),
        h('span.t', { title: '这个页面是你交给它们的；换到别的网站后自动收回' }, `已交给 ${grantNames.map((n) => `「${n}」`).join('')}`),
        ...grants.map((r, i) => h('button.btn.sm', { type: 'button', dataset: { revokeGrant: r }, title: `收回「${grantNames[i]}」对这个页面的操作权限`,
          'aria-label': `收回交给「${grantNames[i]}」的页面`, onclick: () => revokeGrant(t, r, this.hostID, this.ws) }, grants.length > 1 ? `撤销「${grantNames[i]}」` : '撤销')));
    } else {
      const act = run ? activity.get(run) : null;
      const live = M.busyActivity(act) && act.tab === t.id;
      // B-04: say what the Agent is doing; a burst of actions keeps each text
      // on screen for a moment instead of flickering through them.
      const want = waiting ? 'Agent 在等这个标签' : taken ? '你正在操作此标签；Agent 写操作已暂停' :
        run ? `「${agentName(run)}」${live ? M.liveActionText(act, actionCues.get(t.id)) : '在使用这个标签'}` : '用户标签';
      const held = M.holdText(this.barText, want, Date.now());
      this.barText = held.shown;
      clearTimeout(this.barTimer);
      if (held.wait > 0) this.barTimer = setTimeout(() => { if (!this.disposed) this.renderAgentBar(); }, held.wait + 10);
      const profile = run ? agentInfo(run)?.profile || '' : '';
      const sig = JSON.stringify(['agent', t.id, t.ws, run || '', profile, taken, waiting, this.native, held.shown.text]);
      if (sig === this.agentBarSig) return;
      this.agentBarSig = sig;
      this.agentBar.classList.toggle('taken', taken);
      this.agentBar.replaceChildren(...[run ? agentLogo(run) : globe('bw-fav'), h('span.t', held.shown.text)].filter(Boolean));
      if (taken) this.agentBar.append(h('button.btn.sm', { type: 'button', disabled: !this.native, onclick: () => this.releaseTakeover() }, waiting ? '交还' : '交还 Agent'));
    }
  }
  renderConnection() {
    const feedRetry = state.state === 'retry';
    const feedStopped = state.state === 'stopped';
    // A connected, ready host without an Agent grant is the normal state; the
    // 「允许 Agent」 control already says so, so the banner only reports problems.
    const hidden = !feedRetry && !feedStopped && this.native && host?.connected && host?.ready && !host?.stale;
    if (this.connectionState.hidden !== hidden) this.connectionState.hidden = hidden;
    if (this.previewBar) this.renderPreview(this.cur());
    if (hidden) {
      if (this.connSig === 'hidden') return;
      this.connSig = 'hidden';
      this.connectionState.replaceChildren();
      return;
    }
    let text = '';
    if (feedRetry || feedStopped) {
      text = `浏览器目录${feedRetry ? '正在重连' : '已停止更新'}：${state.message || (feedRetry ? '请稍候' : '请重试')}`;
    } else if (!this.native) text = '只显示浏览器目录；网页画面与 Agent 操作需要本地 Argo 客户端。';
    else if (!host) text = '正在读取浏览器目录…';
    else if (!host.connected) text = '本地浏览器未连接；Agent 网页操作不可用。';
    else if (!host.ready) text = '本地浏览器正在恢复目录…';
    else if (host.available) text = '本地浏览器已连接；Agent 可操作此工作区。';
    else if (host.leaseActive && host.leaseWorkspace && host.leaseWorkspace !== this.ws) text = `本地浏览器已连接；Agent 授权在其他工作区（${host.leaseWorkspace}）。`;
    else text = `本地浏览器已连接；${reasonText(host.reason, REASON_TEXT.denied)}。`;
    const sig = `${feedStopped ? '1' : '0'}\0${text}`;
    if (sig === this.connSig) return;
    this.connSig = sig;
    const children = [h('span', text)];
    if (feedStopped) children.push(h('button.btn.sm', { type: 'button', onclick: () => {
      if (!sock) return;
      // A refused feed resubscribes itself; a stopped transport needs the
      // shared manual reconnect to retry the window socket too.
      if (sock.blocked) sock.retry();
      else manualReconnect();
    } }, '重试'));
    this.connectionState.replaceChildren(...children);
  }
  renderDownloads() {
    // B-07: this workspace's recent downloads, not only the current tab's;
    // each row has the actions its state allows (the shell does them).
    const dlBucket = typeof downloads.bound === 'function' ? downloads.bound(this.hostID) : downloads;
    const hiddenSet = typeof hiddenDownloads.bound === 'function' ? hiddenDownloads.bound(this.hostID).get(this.ws) : hiddenDownloads;
    const rows = M.downloadRows([...dlBucket.values()], this.ws, { hidden: hiddenSet });
    const hidden = !rows.length;
    if (this.downloadBar.hidden !== hidden) this.downloadBar.hidden = hidden;
    if (hidden) {
      if (this.downloadSig === 'hidden') return;
      this.downloadSig = 'hidden';
      this.downloadBar.replaceChildren();
      return;
    }
    const can = shellHas(SHELL_CAP.browserDownloads);
    const sig = JSON.stringify([can, rows]);
    if (sig === this.downloadSig) return;
    this.downloadSig = sig;
    this.downloadBar.replaceChildren(...rows.map((r) => h('span.bw-dl', h('span', r.text),
      ...r.actions.map((a) => h('button.btn.dl', { type: 'button', disabled: !!a.disabled || (!can && a.action !== 'clear'),
        title: !can && a.action !== 'clear' ? shellUpgradeToast('下载操作') : a.title || a.label, 'aria-label': `${a.label}：${r.text}`,
        onclick: () => downloadAction(r.id, a.action, this.cur(), this.ws, this.hostID) }, a.label)))));
  }
  onTabKey(e) {
    const list = [...this.tabsEl.querySelectorAll('[role=tab]')];
    const i = list.indexOf(document.activeElement);
    if (i < 0) return;
    let n = null;
    if (e.key === 'ArrowRight') n = list[(i + 1) % list.length];
    else if (e.key === 'ArrowLeft') n = list[(i - 1 + list.length) % list.length];
    else if (e.key === 'Home') n = list[0];
    else if (e.key === 'End') n = list[list.length - 1];
    else if (e.key === 'Delete' || e.key === 'Backspace') {
      e.preventDefault();
      const t = tabById(list[i].dataset.tab);
      if (!t) return;
      // FT61-05: like a terminal tab, the keyboard stays on the strip: the
      // neighbour (right, else left) once the tab is gone, else the address bar
      // (also when one tab is left and the strip folds into the single row).
      const closeFocus = { closed: t.id, shown: t.id === this.st.tab, next: M.neighbourAfterClose(list.map((x) => x.dataset.tab), t.id) };
      void this.userClose(t, () => { this.closeFocus = { ...closeFocus, at: Date.now() }; });
      return;
    }
    else if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); void this.userShow(list[i].dataset.tab).then((ok) => ok && this.view.focus()); return; }
    if (!n) return;
    e.preventDefault();
    const id = n.dataset.tab;
    void this.userShow(id).then((ok) => { if (ok) this.tabsEl.querySelector(`[data-tab="${CSS.escape(id)}"]`)?.focus(); });
  }
  agentMenu() {
    const { agents } = M.groupTabs(tabs);
    const items = [];
    for (const g of agents) {
      const live = M.isActive(activity.get(g.run));
      items.push({ header: `${agentName(g.run)}${live ? ' · 正在操作' : ''}` });
      // FT51-03: the whole group at once, minus what the user took over or the Agent is on.
      const plan = M.closeGroupPlan(g.tabs, live ? activity.get(g.run)?.tab : null);
      items.push({ label: plan.label, icon: 'x', danger: true, disabled: !plan.close.length, onClick: () => void this.closeMany(plan.close) });
      for (const t of g.tabs) {
        const busy = live && activity.get(g.run)?.tab === t.id;
        items.push({ label: M.tabLabel(t), logo: agentLogo(g.run), sub: busy ? '操作中' : takenOver(t) ? '已接管' : sleeping.has(t.id) ? '已休眠' : '', checked: this.st.tab === t.id,
          title: t.url, onClick: () => { void this.userShow(t.id).then((ok) => ok && this.view.focus()); } });
      }
    }
    if (!items.length) items.push({ label: 'Agent 还没有打开标签', disabled: true });
    const r = this.agentBtn.getBoundingClientRect();
    contextMenu(r.left, r.bottom + 4, items, { wide: true, anchor: this.agentBtn, label: 'Agent 的标签' });
  }
  pageMenu() {
    const t = this.cur();
    const items = [];
    if (this.canCollapse()) {
      items.push({ label: '收起浏览器', sub: '保留后台网页，随时可再展开', icon: 'panelRightClose', onClick: () => void this.hidePane() });
    }
    for (const { action } of this.pageActions) items.push(...(action.menu?.(this, t) || []));
    if (shellHas(SHELL_CAP.browserDarkAppearance)) {
      const exception = browserDarkExceptionItem(app.settings, t?.url);
      items.push({ header: '网页暗色' },
        { ...exception, onClick: () => toggleBrowserDarkException(t?.url) },
        { label: '网页暗色设置…', icon: 'settings', onClick: () => openSettings('browser') });
    } else if (!items.length) { toast(shellUpgradeToast('网页暗色'), 'warn'); return; }
    const r = this.pageMenuBtn.getBoundingClientRect();
    contextMenu(r.left, r.bottom + 4, items, { anchor: this.pageMenuBtn, label: '页面菜单' });
  }
  // The pill's menu (U148): the shell applies the choice and answers with a `zoom` event.
  zoomMenu() {
    const t = this.cur();
    if (!t) return;
    if (!shellHas(SHELL_CAP.browserZoom)) { toast(shellUpgradeToast('网页缩放'), 'warn'); return; }
    const keys = { adaptive: shortcutOf('browserZoomReset'), in: shortcutOf('browserZoomIn'), out: shortcutOf('browserZoomOut') };
    const items = M.zoomMenu(zooms.get(t.id), keys).map((it) => (it.action ? { ...it, onClick: () => nativeBrowser('zoom', { tab: t.id, action: it.action }) } : it));
    const r = this.zoomBtn.getBoundingClientRect();
    contextMenu(r.left, r.bottom + 4, items, { anchor: this.zoomBtn, label: '网页缩放' });
  }
  showHistory() {
    closeHistoryPopover();
    const t = this.cur(), entries = t && histories.get(t.id);
    if (!entries?.length) return;
    const pop = h('div.bw-history-popover', { 'data-native-overlay': true, role: 'dialog', 'aria-label': 'Agent 操作记录', tabindex: '-1' });
    let closed = false;
    let dialog = null;
    const close = (restore = false) => {
      if (closed) return;
      closed = true;
      dialog?.remove();
      pop.remove(); window.removeEventListener('resize', position); document.removeEventListener('pointerdown', outside, true); document.removeEventListener('keydown', escape, true);
      closeHistoryPopover = () => {}; historyPopover = null; this.historyBtn.setAttribute('aria-expanded', 'false'); scheduleFrames();
      if (restore && this.historyBtn?.isConnected) this.historyBtn.focus();
    };
    dialog = typeof registerDialog === 'function' ? registerDialog({
      close: () => close(false),
      onShortcut: (id) => { if (id === 'closeTab') close(true); },
    }) : null;
    const outside = (e) => {
      if ((dialog && !dialog.isTop()) || (typeof menuOpen === 'function' && menuOpen())) return;
      if (!pop.contains(e.target) && !this.historyBtn.contains(e.target)) close(false);
    };
    const escape = (e) => {
      if ((dialog && !dialog.isTop()) || (typeof menuOpen === 'function' && menuOpen()) || (typeof isImeOwned === 'function' && isImeOwned(e))) return;
      if (e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); e.stopPropagation(); close(true); }
    };
    close.pane = this.key;
    close.tab = t.id;
    closeHistoryPopover = close;
    historyPopover = pop;
    const list = h('div.bw-history-list');
    for (const e of entries) {
      const target = [e.target?.role, e.target?.name, e.target?.ref && `@${e.target.ref}`].filter(Boolean).join(' ');
      list.append(h('button.bw-history-entry', { type: 'button', class: e.ok ? '' : 'failed', onclick: () => {
        close(); requestAnimationFrame(() => requestAnimationFrame(() => nativeBrowser('historyHighlight', {tab:t.id,ws:t.ws,seq:e.seq})));
      } }, h('span.bw-history-title', `#${e.seq} ${e.op} · ${e.ok ? '成功' : '失败'}`),
      h('span', timeTag(e.at, { seconds: true }), ` ${target}${e.target?.framePath ? ` · frame ${JSON.stringify(e.target.framePath)}` : ''}`),
      !e.ok ? h('span', e.error) : null, h('span', e.url)));
    }
    pop.append(h('div.bw-history-head', h('strong', 'Agent 操作记录'), h('button.btn.sm', { type:'button', onclick:() => { close(); nativeBrowser('historySave',{tab:t.id,ws:t.ws}); } }, '存为演示')), list);
    (document.getElementById('overlays') || document.body).append(pop);
    const position = () => {
      const anchor = this.historyBtn.getBoundingClientRect();
      pop.style.left=Math.max(8,Math.min(anchor.right-pop.offsetWidth,innerWidth-pop.offsetWidth-8))+'px';
      pop.style.top=(anchor.bottom+5)+'px';
      pop.style.maxHeight=Math.max(120,innerHeight-anchor.bottom-16)+'px';
    };
    position(); window.addEventListener('resize', position);
    this.historyBtn.setAttribute('aria-expanded','true');
    document.addEventListener('pointerdown', outside, true); document.addEventListener('keydown', escape, true);
    pop.focus(); scheduleFrames();
  }
  // FT119-01: the toolbar's 「记录报错」 or ⚠ count for the shown tab.
  renderProblems() {
    const t = this.cur();
    const item = t && M.problemsButton(problems.get(t.id), { available: this.native && shellHas(SHELL_CAP.browserProblems) });
    if (item && this.problemsBtn.textContent !== item.label) this.problemsBtn.textContent = item.label;
    if (item && this.problemsBtn.title !== item.title) { this.problemsBtn.title = item.title; this.problemsBtn.setAttribute('aria-label', item.label === '记录报错' ? item.label : `网页报错 ${item.label.slice(2)} 条`); }
    if (this.problemsBtn.hasAttribute('aria-haspopup') !== (item?.mode === 'list')) this.problemsBtn.toggleAttribute('aria-haspopup', item?.mode === 'list');
    return item;
  }
  problemsClick() {
    const t = this.cur(), item = t && this.renderProblems();
    if (!item) return;
    if (item.mode === 'record') {
      if (nativeBrowser('problems', { tab: t.id, action: 'record' })) toast('已开始记录这个标签的报错；刷新页面以重现，关闭标签即停止');
      return;
    }
    problemListWanted = { pane: this.key, tab: t.id };
    nativeBrowser('problems', { tab: t.id, action: 'list' });
  }
  showProblems(ev) {
    closeProblemsPopover();
    const t = this.cur();
    if (!t || t.id !== ev.tab) return;
    const entries = Array.isArray(ev.entries) ? ev.entries.filter((e) => e && (e.kind === 'console' || e.kind === 'network')) : [];
    const pop = h('div.bw-history-popover.bw-problems-popover', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '网页报错', tabindex: '-1' });
    let closed = false;
    let dialog = null;
    const close = (restore = false) => {
      if (closed) return;
      closed = true;
      dialog?.remove();
      pop.remove(); window.removeEventListener('resize', position); document.removeEventListener('pointerdown', outside, true); document.removeEventListener('keydown', escape, true);
      closeProblemsPopover = () => {}; this.problemsBtn.setAttribute('aria-expanded', 'false'); scheduleFrames();
      if (restore && this.problemsBtn?.isConnected) this.problemsBtn.focus();
    };
    dialog = typeof registerDialog === 'function' ? registerDialog({
      close: () => close(false),
      onShortcut: (id) => { if (id === 'closeTab') close(true); },
    }) : null;
    const outside = (e) => {
      if ((dialog && !dialog.isTop()) || (typeof menuOpen === 'function' && menuOpen())) return;
      if (!pop.contains(e.target) && !this.problemsBtn.contains(e.target)) close(false);
    };
    const escape = (e) => {
      if ((dialog && !dialog.isTop()) || (typeof menuOpen === 'function' && menuOpen()) || (typeof isImeOwned === 'function' && isImeOwned(e))) return;
      if (e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); e.stopPropagation(); close(true); }
    };
    close.pane = this.key;
    close.tab = t.id;
    closeProblemsPopover = close;
    const picks = entries.map(() => h('input', { type: 'checkbox', checked: true }));
    const list = h('div.bw-history-list');
    entries.forEach((e, i) => {
      const { head, stack } = M.problemLines(e);
      list.append(h('label.bw-history-entry.failed.bw-problem', picks[i], h('span.bw-history-title', head), stack ? h('pre.bw-problem-stack', stack) : null));
    });
    const sendBtn = h('button.btn.sm.primary', { type: 'button', disabled: !entries.length, onclick: () => {
      const chosen = entries.filter((_, i) => picks[i].checked);
      if (!chosen.length) { toast('先勾选要发的报错', 'warn'); return; }
      close();
      void sendProblems(t, chosen, ev);
    } }, '发给 Agent');
    const more = ev.total > entries.length ? `（共 ${ev.total} 条，显示最近 ${entries.length} 条）` : '';
    pop.append(h('div.bw-history-head', h('strong', `网页报错${more}`), sendBtn),
      entries.length ? list : h('p.bw-problem-empty', '这个网页现在没有记录到报错'));
    (document.getElementById('overlays') || document.body).append(pop);
    const position = () => {
      const anchor = this.problemsBtn.getBoundingClientRect();
      pop.style.left = Math.max(8, Math.min(anchor.right - pop.offsetWidth, innerWidth - pop.offsetWidth - 8)) + 'px';
      pop.style.top = (anchor.bottom + 5) + 'px';
      pop.style.maxHeight = Math.max(120, innerHeight - anchor.bottom - 16) + 'px';
    };
    position(); window.addEventListener('resize', position);
    this.problemsBtn.setAttribute('aria-expanded', 'true');
    document.addEventListener('pointerdown', outside, true); document.addEventListener('keydown', escape, true);
    pop.focus(); scheduleFrames();
  }
  renderAssistance() {
    const t = this.cur(), r = t && assistance.get(t.id);
    this.assistBar.hidden = !r;
    const key = r?.id || null;
    if (key !== this.assistKey) {
      this.assistKey = key;
      this.assistBar.replaceChildren();
      this.assistPoint = null;
      if (!r) return;
      const answer = (completed, reason = '') => nativeBrowser('assistAnswer', { ws: t.ws, tab: t.id, id: r.id, completed, reason });
      const reason = h('input', { type: 'text', maxlength: 200, placeholder: '原因（可选）', 'aria-label': '无法完成的原因' });
      const form = h('form.bw-assist-reason', { hidden: true, onsubmit: e => { e.preventDefault(); answer(false, reason.value); } }, reason,
        h('button.btn.sm', { type: 'submit' }, '确认无法完成'));
      this.assistPoint = h('span.bw-assist-point');
      this.assistBar.append(h('span.bw-assist-message', `Agent 请你：${r.message}`, this.assistPoint),
        h('div.bw-assist-actions', h('button.btn.sm', { type: 'button', onclick: () => answer(true) }, '完成'),
          h('button.btn.sm', { type: 'button', onclick: () => { form.hidden = !form.hidden; reason.focus(); scheduleFrames(); } }, '无法完成')), form);
    }
    // `ask-user --point`: the control's state changes while the bar stays (the
    // user scrolls to it, the page draws it again); a reason being typed must survive.
    if (this.assistPoint) {
      const text = M.assistPointText(r.point);
      this.assistPoint.textContent = text && ` ${text}`;
      this.assistPoint.dataset.point = r.point || '';
    }
  }
  render() {
    if (this.disposed) return;
    // Native tab/state pushes rebuild this bar; keep a pressed tab until its
    // click is delivered.
    if (deferRender(() => this.render())) return;
    this._updateDirty = false;
    count('render.browser');
    const t = this.cur();
    // A new document keeps the bar and the query, but not the old document's match count.
    if ((t?.url || null) !== this.lastUrl) {
      this.lastUrl = t?.url || null;
      this.findUI.resetResult();
    }
    const { mine, agents } = this.st.group ? { mine: this.pageTabs(), agents: [] } : M.groupTabs(tabs);
    const focusedTab = this.tabsEl.contains(document.activeElement) ? document.activeElement.dataset.tab : null;
    // One user tab and no Agent tabs: the tab strip would only repeat what the
    // outer pane tab and the address bar already say. Keep one compact row and
    // move its actions into the toolbar (OR-017).
    const agentCount = agents.reduce((s, g) => s + g.tabs.length, 0);
    const derived = mine.length <= 1 && agentCount === 0;
    const single = this.layoutSeeded ? derived : this.singleMode;
    this.layoutSeeded = true;
    if (single !== this.singleMode) {
      this.singleMode = single;
      this.head.hidden = single;
      if (single) {
        // 紧凑行里整条 head 隐藏，＋、收起和小 × 一起搬进工具栏；小 × 显隐仍只由
        // syncPaneCloseButtons 按同标签窗格数控制。
        this.singleActs.replaceChildren(this.newBtn, this.hideBtn, this.closeBtn);
        this.bar.append(this.singleActs);
      } else {
        this.singleActs.remove();
        if (this.newBtn.parentElement !== this.head) this.head.insertBefore(this.newBtn, this.headFill);
        if (this.hideBtn.parentElement !== this.head) this.head.append(this.hideBtn);
        if (this.closeBtn.parentElement !== this.head) this.head.append(this.closeBtn);
      }
      this.bar.classList.toggle('bw-single', single);
    }
    this.syncHideBtn();
    const paneRun = this.agentRun();
    const paneTerm = !paneRun ? this.agentTerminal() : '';
    const paneSess = this.group()?.session || this.st.session || '';
    const liveActivity = paneRun
      ? activity.get(paneRun)
      : (paneTerm ? (activity.get(paneTerm) || activity.get(`${workspace}/terminal/${paneTerm}`)) : null)
        || (paneSess ? activity.get(paneSess) : null);
    const liveAgentTab = liveActivity && M.isActive(liveActivity) ? liveActivity.tab : null;
    // Built aside, then patched in: a tab that looks the same keeps its element.
    const nextTabs = [];
    const sel = mine.find((x) => x.id === this.st.tab) ? this.st.tab : null;
    mine.forEach((x, i) => {
      const on = x.id === sel;
      const agentBusyHere = !!liveAgentTab && x.id === liveAgentTab && !on;
      nextTabs.push(stamp(h('div.bw-tab', {
        draggable: this.native, ondragstart: (e) => e.dataTransfer.setData('application/x-argo-browser-tab', x.id),
        ondragover: (e) => { if ([...e.dataTransfer.types].includes('application/x-argo-browser-tab')) e.preventDefault(); },
        ondrop: (e) => { e.preventDefault(); void this.reorder(e.dataTransfer.getData('application/x-argo-browser-tab'), x.id); },
        role: 'tab', tabindex: on || (!sel && i === 0) ? '0' : '-1', 'aria-selected': on ? 'true' : 'false', dataset: { tab: x.id },
        title: `${M.tabLabel(x)}\n${x.url}${agentBusyHere ? '\nAgent 正在操作此标签' : ''}${sleeping.has(x.id) ? `\n${M.SLEEP_HINT}` : ''}`,
        'aria-label': `${M.tabLabel(x)}${x.loading ? '，正在加载' : ''}${agentBusyHere ? '，Agent 正在操作' : ''}${sleeping.has(x.id) ? '，已休眠' : ''}`,
        onclick: (e) => { if (e.target.closest('button')) return; void this.userShow(x.id); },
        onauxclick: (e) => { if (e.button === 1) { e.preventDefault(); void this.userClose(x); } },
        oncontextmenu: (e) => { e.preventDefault(); this.tabMenu(x, e.clientX, e.clientY); },
      }, x.loading ? h('span.bw-spin', { 'aria-hidden': 'true' }) : favicon(x), h('span.label', M.tabLabel(x)),
      agentBusyHere ? h('span.bw-act', { 'aria-hidden': 'true' }) : null,
      sleeping.has(x.id) ? h('span.bw-sleep', { 'aria-hidden': 'true' }, '已休眠') : null,
      h('button.close', { type: 'button', tabindex: '-1', title: '关闭标签', 'aria-label': `关闭标签 ${M.tabLabel(x)}`, onclick: (e) => { e.stopPropagation(); void this.userClose(x); } }, icon('x'))), x.id, M.tabLabel(x)));
    });
    patchChildren(this.tabsEl, nextTabs);
    if (focusedTab) this.tabsEl.querySelector(`[data-tab="${CSS.escape(focusedTab)}"]`)?.focus();
    this.applyCloseFocus(mine);
    const setHidden = (el, val) => { if (el.hidden !== val) el.hidden = val; };
    const setText = (el, val) => { if (el.textContent !== val) el.textContent = val; };
    const n = agentCount;
    const anyLive = agents.some((g) => M.isActive(activity.get(g.run)));
    const onAgent = !!t && !!M.ownerRun(t.owner);
    setHidden(this.agentBtn, n === 0);
    this.agentBtn.classList.toggle('on', onAgent);
    patchChildren(this.agentBtn, inert([icon('agents'), h('span', 'Agent'), h('span.count-pill', String(n)), anyLive ? h('span.bw-act', { 'aria-hidden': 'true' }) : null, icon('chevronDown', 'bw-caret')]));
    this.agentBtn.setAttribute('aria-label', `Agent 的标签，${n} 个${anyLive ? '，有 Agent 正在操作' : ''}${onAgent ? '，正在查看其中一个' : ''}`);
    this.agentBtn.title = anyLive ? 'Agent 正在使用浏览器' : 'Agent 打开的标签';
    this.backBtn.disabled = !this.native || !t?.canGoBack;
    this.fwdBtn.disabled = !this.native || !t?.canGoForward;
    this.reloadBtn.disabled = !this.native || !t;
    const loading = !!t?.loading;
    patchChildren(this.reloadBtn, inert([icon(loading ? 'x' : 'refresh')]));
    this.reloadBtn.title = loading ? '停止' : '刷新';
    this.reloadBtn.setAttribute('aria-label', this.reloadBtn.title);
    this.reloadBtn.dataset.op = loading ? 'stop' : 'reload';
    if (document.activeElement !== this.addr) this.addr.value = M.displayUrl(t?.url);
    this.extBtn.disabled = !t && !this.addr.value;
    this.inspectBtn.disabled = !t || !this.native;
    if (!this.native) setHidden(this.inspectBtn, true);
    const rec = (!recording?.hostID || recording.hostID === this.hostID) && recording?.tab === t?.id && recording?.ws === this.ws;
    const item = typeof pendingDemos.bound === 'function' ? pendingDemos.bound(this.hostID).get(this.ws) : pendingDemos.get(this.ws);
    const stopping = !!recording?.stopping && (!recording.hostID || recording.hostID === this.hostID) && (!recording.ws || recording.ws === this.ws);
    this.bar.classList.toggle('bw-recording', !!rec);
    if (!this.native) setHidden(this.recordBtn, true);
    this.recordBtn.disabled = !this.native || (!rec && !item && !M.isWebUrl(t?.url)) || stopping || !!item?.delivering || !!item?.reviewing;
    const again = item ? (item.edited ? '重试交给 Agent' : '检查演示') : '';
    setText(this.recordBtn, rec ? '● 停止' : again || '●');
    this.recordBtn.setAttribute('aria-pressed', String(!!rec));
    this.recordBtn.setAttribute('aria-label', rec ? `停止演示录制（已录 ${recording.count} 步）` : again || '演示给 Agent 看');
    setHidden(this.demoStepsBtn, !rec);
    if (rec) setText(this.demoStepsBtn, `录制中 ${recording.count} 步`);
    if (rec) this.demoStepsBtn.setAttribute('aria-label', `查看已录的 ${recording.count} 步`);
    if (!this.native) {
      setHidden(this.pickBtn, true);
      setHidden(this.pickMenuBtn, true);
      if (this.demoLibBtn) setHidden(this.demoLibBtn, true);
      for (const { el } of this.pageActions || []) setHidden(el, true);
    }
    this.pickBtn.disabled = !this.native || !M.isWebUrl(t?.url);
    this.pickBtn.setAttribute('aria-pressed', String(!!t && picking === t.id));
    this.pickMenuBtn.disabled = this.pickBtn.disabled;
    const pill = this.native ? M.zoomPill(zooms.get(t?.id)) : null;
    setHidden(this.zoomBtn, !pill);
    setHidden(this.pageMenuBtn, !this.native);
    if (pill) {
      setText(this.zoomBtn, pill.text);
      this.zoomBtn.title = pill.title;
      this.zoomBtn.setAttribute('aria-label', pill.title);
      this.zoomBtn.classList.toggle('manual', pill.manual);
    }
    if (!this.native) setHidden(this.controlBtn, true);
    const mineGrant = !!host?.available;
    const otherGrant = !!host?.leaseActive && !!host?.leaseWorkspace && host.leaseWorkspace !== this.ws;
    const canGrant = !!host?.connected && !!host?.ready && !otherGrant;
    // The label is set in sendFrame, which already measures the narrow bar.
    this.controlBtn.disabled = !this.native || (!canGrant && !mineGrant);
    // D66 修订: one switch for all hosts and workspaces.
    this.controlBtn.title = mineGrant ? '停止所有主机上的 Agent 使用 Argo 浏览器（一次撤销全部）' : otherGrant ? `当前授权给 ${host.leaseWorkspace}` : canGrant ? '允许你所有主机上的 Agent 使用 Argo 浏览器（带你的登录状态）' : '需要本地 Argo 客户端在线';
    this.controlBtn.setAttribute('aria-pressed', String(mineGrant));
    const history = histories.get(t?.id) || [];
    setHidden(this.historyBtn, !history.length || !!rec);
    setText(this.historyBtn, `Agent · ${history.length} 步`);
    this.renderAssistance();
    this.renderAgentBar();
    this.renderConnection();
    this.renderDownloads();
    this.renderProblems();
    this.renderNetHint(t);
    const loadError = t ? loadErrors.get(t.id) : null;
    this.view.classList.toggle('empty', !t || !!loadError);
    let recent = null;
    let nextView;
    if (!t) {
      recent = mine.slice(-5).reverse();
      nextView = {
        kind: 'start', native: this.native, swap: !!app.settings.browserLinkSwap, pushed: !!pushed,
        recent: recent.map((x) => ({ id: x.id, label: M.tabLabel(x), url: x.url, favicon: x.favicon })),
      };
    } else if (!this.native) {
      nextView = { kind: 'web', label: M.tabLabel(t), url: t.url || '' };
    } else if (loadError) {
      nextView = { kind: 'error', tabId: t.id, tabUrl: t.url || '', message: loadError.message, url: loadError.url || '' };
    } else {
      nextView = { kind: 'native' };
    }
    if (!sameViewState(this.viewState, nextView)) {
      this.viewState = nextView;
      if (nextView.kind === 'start') {
        this.view.replaceChildren(h('div.bw-start', h('div', globe('bw-big'), h('h3', '新标签页'),
          // Without the native client the banner above already says this once.
          this.native ? h('p', `在上方地址栏输入网址或搜索词，回车在本地浏览器打开。终端里的链接 ${app.settings.browserLinkSwap ? (isMac ? '⇧⌘' : 'Shift+Ctrl') : (isMac ? '⌘' : 'Ctrl')}+点击也会在这里打开。`) : null,
          recent.length ? h('div.bw-recent', { role: 'list', 'aria-label': '我的标签' }, recent.map((x) => h('button.list-row', { type: 'button', role: 'listitem', onclick: () => void this.userShow(x.id) }, favicon(x), h('span.nm', M.tabLabel(x)), h('span.sub', x.url)))) : null,
          !pushed ? h('p.hint', '正在读取浏览器目录…') : null)));
      } else if (nextView.kind === 'web') {
        this.view.replaceChildren(h('div.bw-start', h('div', globe('bw-big'), h('h3', nextView.label),
          h('p', '此页面由本地 Argo 客户端使用本地浏览器渲染；普通 Web 不能显示任意站点画面，也不能代授权 Agent 操作。'),
          h('p', { class: 'hint' }, nextView.url),
          h('div.row', h('button.btn.sm', { type: 'button', onclick: () => this.external() }, '在系统浏览器打开')))));
      } else if (nextView.kind === 'error') {
        // The native page view is parked while this overlay is up (frame() says
        // visible:false), so the reason is readable instead of a blank page.
        this.view.replaceChildren(h('div.bw-start.bw-load-failed', h('div',
          icon('warn', 'bw-big'), h('h3', '网页打不开'), h('p', loadError.message),
          loadError.url ? h('p', { class: 'hint' }, loadError.url) : null,
          h('div.row', h('button.btn.sm', { type: 'button', onclick: () => this.retryLoad(t) }, '重试')))));
      } else {
        this.view.replaceChildren();
      }
    }
    this.el.setAttribute('aria-label', `浏览器：${this.label()}`);
    this.toolbarDirty = true;
    scheduleFrames();
  }
  // The Mac owns the page and its native error banner. A long spinner is the
  // one failure signal the web can see, so offer the settings entry there.
  renderNetHint(t) {
    const loading = !!t?.loading && this.native;
    if (!loading) {
      if (this.netTimer) clearTimeout(this.netTimer);
      this.netTimer = null;
      this.netLoading = false;
      if (this.netSticky && t && this.netTab === t.id) {
        this.netHint.hidden = false; // keep it after a slow/failed load
        return;
      }
      this.netTab = null;
      this.netHint.hidden = true;
      return;
    }
    if (this.netTab === t.id && this.netLoading) return;
    if (this.netTimer) clearTimeout(this.netTimer);
    this.netTab = t.id;
    this.netLoading = true;
    this.netSticky = false;
    this.netHint.hidden = true;
    this.netTimer = setTimeout(() => {
      this.netTimer = null;
      this.netLoading = false;
      const cur = this.cur();
      if (!this.disposed && cur?.id === t.id && cur.loading) {
        this.netSticky = true;
        this.netHint.hidden = false;
      }
    }, 9000);
  }
  deactivate() {
    if (typeof closeHistoryPopover === 'function' && closeHistoryPopover.pane === this.key) closeHistoryPopover();
    if (typeof closeProblemsPopover === 'function' && closeProblemsPopover.pane === this.key) closeProblemsPopover();
    if (typeof liveSteps !== 'undefined' && liveSteps?.pane === this.key) liveSteps.close();
    this.closeSuggestions();
  }
  dispose({ closed = false, automatic = false } = {}) {
    this.endPreviewDrag?.();
    this.clearPreviewSlotStyle?.();
    this.groupCloseRequest?.cancel(new Error('浏览器窗格已销毁，请刷新核对关闭结果'));
    this.cancelReloadHold();
    if (this.netTimer) clearTimeout(this.netTimer);
    this.netTimer = null;
    if (this.barTimer) clearTimeout(this.barTimer);
    this.barTimer = 0;
    if (this.disposed) return;
    if (typeof closeHistoryPopover === 'function' && closeHistoryPopover.pane === this.key) closeHistoryPopover();
    if (typeof closeProblemsPopover === 'function' && closeProblemsPopover.pane === this.key) closeProblemsPopover();
    this.findUI.close(false);
    if (typeof liveSteps !== 'undefined' && liveSteps?.pane === this.key) liveSteps.close();
    if (recording?.pane === this.key) stopRecording();
    this.disposed = true;
    nativeFocus.delete(this.id);
    this.ro.disconnect();
    // Tell the shell this host's native page is gone, with the pane's own host:
    // leaving a host must hide its view even though the page now shows another.
    this.sendFrame(true);
    bpanes.bound(this.hostID).delete(this.id);
    watchMain();
    if (closed) {
      if (!automatic) dismiss(this.st);
      if (app.ui.browser) { delete app.ui.browser[this.id]; saveUiNow(); }
    }
    this.el.remove();
    if (closed && typeof badges === 'function') badges();
  }
}
registerPaneType('browser', {
  create: (leaf, ctx) => new BrowserPane(leaf, ctx),
  addMenu: { label: '浏览器', logo: () => globe(), key: () => shortcutOf('newBrowser'), run: () => newBrowserPane() },
});

// Leaving a host (or removing it): its browser panes go with it. `dispose` sends
// the invisible frame tagged with that pane's host before the page moves, so the
// shell stops laying out a native view for a host no longer on screen. The tab
// catalog stays with the host; the pane comes back with the saved layout.
export function retireHost(hostID) {
  if (typeof detachRecording === 'function') detachRecording(hostID);
  const own = bpanes.bound(hostID);
  for (const p of [...own.values()]) p.dispose();
  own.clear();
}

const renderPanes = () => {
  const canCheckVisible = typeof visiblePane === 'function';
  for (const p of bpanes.values()) {
    if (p.ws !== app.wsId || (canCheckVisible && !visiblePane(p.key))) {
      p._updateDirty = true;
      continue;
    }
    p._updateDirty = false;
    p.render();
  }
};
const renderAll = () => { renderPanes(); refreshTabs(); };
const findPane = (pred) => [...bpanes.values()].find(pred) || null;
// W9: #main changes only matter while a browser pane is there to place: with
// none, a frame flush sends nothing. Terminal output (the DOM renderer rewrites
// rows every frame) then costs no mutation records and no frame flush.
let mainMo = null, mainWatched = false, syncOverlayWatch = () => {};
function watchMain() {
  syncOverlayWatch();
  const main = document.getElementById('main');
  const want = !!mainMo && !!main && hasNativePane();
  if (want === mainWatched) return;
  mainWatched = want;
  if (want) mainMo.observe(main, { attributes: true, attributeOldValue: true, attributeFilter: ['class', 'hidden'], childList: true, subtree: true });
  else { mainMo.disconnect(); scheduleFrames(); } // the last pane is gone: withdraw its frame/overlay once
}
function scheduleFrames() {
  if (!hasLivePane() && overlaySent === NO_OVERLAY) return;
  if (document.hidden) { flushFrames(); return; }
  if (!raf) raf = requestAnimationFrame(() => { raf = 0; flushFrames(); });
}
function flushFrames() {
  count('browser.flushFrames');
  const items = [];
  // Phase 1 (READ): measure all toolbar widths before any DOM writes.
  for (const p of bpanes.values()) {
    if (p.disposed) continue;
    const frame = p.needsFrameSync();
    const barWidth = p.bar.clientWidth;
    const toolbar = frame || !!p.toolbarDirty || (barWidth > 0 && barWidth !== p.lastBarWidth);
    if (frame || toolbar) items.push({ pane: p, frame, toolbar, barWidth });
  }
  // Phase 2 (WRITE): apply toolbar visibility/labels across all panes.
  for (const item of items) if (item.toolbar) item.pane.applyToolbarForWidth(item.barWidth);
  for (const p of bpanes.values()) {
    if (!p.disposed && (p.st?.previewPos || p.st?.previewSize) && p.el?.classList?.contains('bw-previewing')) p.syncPreviewPosition?.();
  }
  // Phase 3 (READ + POST): measure each pane view once and pass active rects directly to publishOverlay.
  const paneRects = [];
  for (const item of items) {
    if (!item.frame) continue;
    const p = item.pane;
    const f = p.commitFrame();
    if (f && !p.disposed && p.native && p.ws === app.wsId && p.cur() && f.rect.width > 0 && f.rect.height > 0) {
      paneRects.push(f.rect);
    }
  }
  publishOverlay(paneRects);
}
function onTabs(ev) {
  if (!ev || !Array.isArray(ev.tabs) || ev.tabs.some((t) => !t || t.ws !== workspace || typeof t.id !== 'string')) {
    sock?.protocolError('浏览器目录包含无效或其他工作区的标签');
    return false;
  }
  // The subscribe snapshot also carries this workspace's Agent downloads that
  // outlived a restart (the server keeps the newest 200 per workspace). Live
  // download events keep updating the same rows by id.
  if (Array.isArray(ev.downloads)) applyDownloads(ev.downloads);
  const prev = tabs;
  catalogWarning = ev.warning || null;
  showCatalogWarning();
  const next = M.sanitizeTabs(ev.tabs, workspace);
  // The shell re-sends the whole directory after every frame it receives; one
  // that matches what this page already has must not render, save or send
  // another frame (that is how the two sides keep each other busy).
  const nextGroups = M.sanitizeGroups(ev.groups, workspace);
  const sig = M.tabsSnapshot(next, nextGroups, ev);
  if (M.sameTabsSnapshot(sig, tabsSig) && [...bpanes.values()].every((p) => p.ws !== workspace || p.started)) {
    restoreBorrowedDefaults(); // a terminal may have appeared since the last identical catalog
    count('browser.tabsUnchanged');
    return true;
  }
  tabsSig = sig;
  const freshAgent = next.some((t) => !known.has(t.id) && M.ownerRun(t.owner));
  const nextIds = new Set(next.map((t) => t.id));
  for (const id of histories.keys()) if (!nextIds.has(id)) histories.delete(id);
  for (const id of zooms.keys()) if (!nextIds.has(id)) zooms.delete(id);
  for (const id of loadErrors.keys()) if (!nextIds.has(id)) loadErrors.delete(id);
  if (typeof problems !== 'undefined') for (const id of problems.keys()) if (!nextIds.has(id)) problems.delete(id);
  if (typeof actionCues !== 'undefined') for (const id of actionCues.keys()) if (!nextIds.has(id)) actionCues.delete(id);
  for (const [id, request] of assistance) if (request.ws === workspace && !nextIds.has(id)) assistance.delete(id);
  tabs = next; groups = nextGroups; pushed = true;
  syncTakeoverControl();
  if (Number.isSafeInteger(ev.revision)) revision = ev.revision;
  if (ev.host) host = ev.host;
  snapshots.set(workspace, { ...ev, tabs: next, groups, host });
  for (const t of next) known.add(t.id);
  // A newly opened tab can be announced before it enters the directory.
  // Replay just the latest pending activity for this session, once.
  for (const a of activity.values()) {
    if (!a.awaitingTab || !nextIds.has(a.tab)) continue;
    a.awaitingTab = false;
    if (M.isActive(a)) applyActivity(a);
  }
  let moved = false;
  for (const p of bpanes.values()) {
    if (p.ws !== workspace) continue;
    if (!p.st.group) {
      p.st.group = tabById(p.st.tab)?.group
        || (p.st.run && groups.find((g) => g.session === `${workspace}/run/${p.st.run}`)?.id)
        || (p.st.terminal && groups.find((g) => g.terminal === p.st.terminal || g.session === `${workspace}/terminal/${p.st.terminal}`)?.id)
        || null;
      if (p.st.group) {
        moved = true;
        const bound = p.group();
        if (p.st.run && bound?.session) p.st.terminal = bound.terminal || agentInfo(p.st.run)?.terminal || null;
      }
    }
    const group = p.group();
    if (p.st.group && Array.isArray(ev.groups) && !group) {
      p.serverClosed = true;
      // Keep the receipt path alive until native confirmation or an explicit
      // failure. The directory itself never authorizes local view release.
      if (!p.groupCloseRequest) void closePane(p.key, { ask: false });
      continue;
    }
    const before = p.st.tab;
    const own = p.pageTabs();
    if (p.st.autoBrowser && own.some((t) => t.takeover || t.owner === 'user')) p.retain();
    if (Array.isArray(ev.groups) && p.canCloseEmpty?.()) {
      void closePane(p.key, { ask: false, emptyBrowser: true });
      continue;
    }
    p.st.tab = M.nextTabFor(p.st.tab, prev, own);
    if (group && (!p.st.tab || !p.started)) p.st.tab = own.find((t) => t.id === group.current)?.id || own[0]?.id || null;
    if (!p.st.group && !p.st.tab && p.st.run) p.st.tab = latestTabOf(p.st.run);
    if (!p.st.group && !p.st.tab && p.st.terminal && typeof latestTabOfTerminal === 'function') p.st.tab = latestTabOfTerminal(p.st.terminal);
    // An unbound pane is an explicit start page. The workspace's active tab
    // cannot identify its selection; restore only this pane's saved tab/group/run.
    p.started = true;
    if (p.userLockedTab === '') {
      if (p.st.tab !== null) {
        const curTab = tabById(p.st.tab);
        p.userLockedTab = curTab && !M.ownerRun(curTab.owner) && !M.ownerTerminal(curTab.owner) && !M.ownerSession(curTab.owner) ? p.st.tab : null;
      }
    } else if (p.userLockedTab && p.st.tab !== p.userLockedTab && !nextIds.has(p.userLockedTab)) {
      p.userLockedTab = null;
    }
    if (p.st.tab !== before) {
      // The directory moved this pane to another tab (or to the start page).
      // Do what a user's tab switch does in show(): the old document's find
      // bar, popovers and address list must not survive onto the new one.
      p.navigationRequest = null;
      p.creatingGroup = null;
      if (typeof closeHistoryPopover === 'function' && closeHistoryPopover.pane === p.key) closeHistoryPopover();
      if (typeof closeProblemsPopover === 'function' && closeProblemsPopover.pane === p.key) closeProblemsPopover();
      p.findUI.close(false);
      p.closeSuggestions();
      moved = true;
    }
  }
  restoreBorrowedDefaults();
  if (moved) saveUiNow();
  renderAll();
  // Open tabs are completion candidates too; a directory push while the
  // address list is open must refresh it in place.
  for (const p of bpanes.values()) {
    if (p.ws === workspace && document.activeElement === p.addr && (p.addrPending || !p.addrDrop.hidden)) {
      // Preserve the selected row only when the list is already shown; a
      // query still in flight is simply refreshed with the new catalog.
      p.querySuggestions(p.addr.value, !p.addrDrop.hidden);
    }
  }
  if (freshAgent) flashAgents();
  if (typeof badges === 'function') badges();
  scheduleFrames();
  return true;
}
function onHost(ev) {
  if (!ev?.host || (ev.ws && ev.ws !== workspace)) return false;
  host = ev.host;
  tabsSig = null;
  if (!host.available) { histories.clear(); closeHistoryPopover(); }
  snapshots.set(workspace, { ...(snapshots.get(workspace) || {}), host });
  renderAll();
  return true;
}
function onEvent(m) {
  if (m.ws !== workspace) { sock?.protocolError('浏览器事件工作区不匹配'); return; }
  if (m.type === 'tabs') onTabs(m);
  else if (m.type === 'host') onHost(m);
  else if (m.type === 'browserActivity') onActivity(m);
  else if (m.type === 'takeover') applyTakeover(m);
  else if (m.type === 'notice') toast(m.message || reasonText(m.code), 'warn');
  else if (m.type === 'error') sock?.protocolError(m.error || m.message || reasonText(m.code));
  else if (m.type === 'download') onDownload(m);
  else if (m.type === 'dialog' || m.type === 'dialogClosed') { /* native Mac dialog; informational only */ }
  else sock?.protocolError(`不支持的浏览器事件：${m.type}`);
}
// B-12: the page's file chooser asked for dev-machine files. Folders and
// files of this host under the workspace roots (the shell's download path
// enforces the scope); the answer goes back to the waiting chooser.
async function openRemoteChooser(ev) {
  const hostID = ev.hostID;
  const ws = ev.ws;
  const roots = (app.ws?.roots || []).map((r) => r.path).filter(Boolean);
  let chosen = [];
  let answered = false;
  const answer = (files) => {
    if (answered) return;
    answered = true;
    nativeAction({ type: 'browser', hostID, ws, op: 'remoteChooser', id: ev.id, ...(files ? { files } : { cancel: true }) });
  };
  const list = h('div.session-list.remote-pick', { role: 'listbox', 'aria-label': '远程上的文件', 'aria-multiselectable': ev.multiple ? 'true' : 'false' });
  const where = h('div.sub.remote-where');
  const note = h('div.sub', { role: 'status' });
  const fmt = (n) => (n >= 1 << 20 ? `${(n / (1 << 20)).toFixed(1)} MB` : n >= 1024 ? `${Math.round(n / 1024)} KB` : `${n} B`);
  const show = async (path) => {
    list.replaceChildren(h('div.sub', '正在读取…'));
    let v;
    try { v = await apiFor(hostID).browse(path, { files: true }); } catch (e) { if (!answered) list.replaceChildren(h('div.sub', `读取失败：${e.message || e}`)); return; }
    if (answered) return;
    where.textContent = v.path;
    const inRoots = (p) => roots.some((r) => p === r || p.startsWith(r.endsWith('/') ? r : r + '/'));
    const rows = [];
    if (v.parent && inRoots(v.parent)) rows.push(h('button.list-row', { type: 'button', onclick: () => show(v.parent) }, h('span.nm', '..')));
    for (const e of v.entries || []) {
      const picked = chosen.some((c) => c.path === e.path);
      rows.push(h('button.list-row' + (picked ? '.sel' : ''), { type: 'button', role: 'option', 'aria-selected': picked ? 'true' : 'false', title: e.path,
        onclick: () => {
          if (e.dir) { show(e.path); return; }
          const r = M.remotePickToggle(chosen, e, { multiple: !!ev.multiple });
          chosen = r.chosen; note.textContent = r.error || (chosen.length ? `已选 ${chosen.length} 个：${chosen.map((c) => c.name).join('、')}` : '');
          show(v.path);
        } }, e.dir ? icon('folder') : icon('file'), h('span.nm', e.name), e.dir ? null : h('span.sub', fmt(e.size || 0))));
    }
    list.replaceChildren(...rows);
  };
  const start = roots[0] || '';
  const done = modal({
    title: '从远程选择文件', body: h('div', where, list, note),
    buttons: [{ label: '取消', value: null }, { label: '选择', primary: true, onClick: () => (chosen.length ? chosen : false) }],
  });
  if (start) show(start); else list.replaceChildren(h('div.sub', '这个工作区没有目录可选'));
  answer(await done);
}
function handleRemoteChooser(ev) {
  if (typeof ev.id !== 'string') return false;
  // BG62-01 / BUG-05: a chooser for another host or workspace must be
  // cancelled back to its originating host/ws so its native picker never hangs.
  if (ev.hostID !== (workspaceHost || activeHostID()) || ev.ws !== workspace || !workspace) {
    nativeAction({ type: 'browser', hostID: ev.hostID, ws: ev.ws, op: 'remoteChooser', id: ev.id, cancel: true });
    return true;
  }
  openRemoteChooser(ev);
  return true;
}
// FT46-02: the web tabs the user closed in this workspace, as the shell keeps
// them (memory only). ⌘⇧T in a browser pane reopens the newest; 最近关闭 lists them.
let closedWeb = [];
function reopenWeb(key) {
  if (!inShell() || !shellHas(SHELL_CAP.browserReopen)) return false;
  return nativeBrowser('reopenClosed', key ? { key } : {});
}
addReopenHandler(() => {
  const p = focusedPane();
  if (p?.kind !== 'browser' || !closedWeb.length) return false;
  reopenWeb();
  return true;
});
addClosedSection((close) => {
  if (!closedWeb.length) return null;
  return h('div.closed-web', h('div.sec', '网页'), h('div.session-list', { role: 'list', 'aria-label': '最近关闭的网页' },
    ...closedWeb.map((c) => h('button.list-row.session-row.closed-row', { type: 'button', role: 'listitem', title: c.url,
      'aria-label': `重新打开网页「${c.title || c.url}」`, onclick: () => { close(); reopenWeb(c.key); } },
    h('span.closed-logo', globe()), h('span.session-main', h('span.nm', c.title || M.displayUrl(c.url)), h('span.sub', M.displayUrl(c.url))),
    h('span.session-time', M.closedAgo(c.closedAt))))));
});
// Rows the user cleared (✕): the shell forgets the file, the page the row.
const hiddenDownloads = new HostScopedMap(); // host -> (ws -> Set of cleared download ids)
function downloadAction(id, action, tab, ws = workspace, hostID = workspaceHost || activeHostID()) {
  if (action === 'clear' && ws) {
    const byWs = hiddenDownloads.bound(hostID);
    let set = byWs.get(ws);
    if (!set) { set = new Set(); byWs.set(ws, set); }
    set.add(id);
  }
  if (action === 'agent' || action === 'path') sendingDownloads.set(id, tab?.id || null);
  if (inShell()) nativeBrowser('download', { id, action, ...(ws ? { ws } : {}), ...(hostID ? { hostID } : {}) });
  const panes = typeof bpanes.bound === 'function' ? bpanes.bound(hostID) : bpanes;
  for (const p of panes.values()) p.renderDownloads();
}
// B-08 / FT42-01: the shell uploaded the file (a local host keeps its path).
const sendingDownloads = new Map();
function onDownloadSent(ev) {
  const tab = tabById(sendingDownloads.get(ev.id));
  sendingDownloads.delete(ev.id);
  if (ev.error) { toast(`下载没有传到远程：${ev.error}`, 'warn'); return; }
  if (typeof ev.path !== 'string' || !ev.path) return;
  if (ev.mode === 'path') { toast(`已在远程：${ev.path}（路径已复制）`); return; }
  const target = pickTarget(tab);
  if (target && draftInsert(target.id, mention(ev.path) + ' ', target.hostID)) toast(`已放进「${target.label()}」的输入框；写好要做什么再发送`);
  else toast(`已在远程：${ev.path}；没有可见的 Agent 终端，打开一个 Agent 后再发给它`, 'warn');
}
// The subscribe snapshot replaces this workspace's rows with the server's
// records: the ones that outlived a restart reappear in the download bar.
function applyDownloads(list) {
  const rows = M.downloadSnapshot(list);
  for (const [key, v] of downloads) if (v.ws === workspace) downloads.delete(key);
  for (const r of rows) downloads.set(`${workspace}:${r.id}`, { ...r, ws: workspace });
  for (const p of bpanes.values()) p.renderDownloads();
}
function onDownload(m) {
  downloads.set(`${workspace}:${m.id}`, { ...m, ws: workspace });
  if (downloads.size > 30) downloads.delete(downloads.keys().next().value);
  for (const p of bpanes.values()) p.renderDownloads();
  if (m.state === 'canceled') toast(`下载已取消：${m.name}`, 'warn');
  else if (m.state === 'failed') toast(`下载失败：${m.name}（${m.error || '原因未知'}）`, 'warn');
}
// Element picks (api.md 2026-11-02): the native overlay reports start/end;
// a picked element goes into an Agent's draft and is never sent by itself.
function onPick(ev) {
  if (ev.active) { picking = ev.tab; toast('点选网页元素发给 Agent；Esc 退出'); }
  else if (picking === ev.tab) picking = null;
  renderAll();
  if (ev.error) toast(ev.error, 'warn');
  if (ev.selection && typeof ev.selection.pageRef === 'string') void sendPick(ev.selection, ev);
}
function onDemo(ev) {
  const hostID = ev.hostID || workspaceHost || activeHostID();
  const onHost = hostID === (workspaceHost || activeHostID());
  const curWs = typeof workspace !== 'undefined' ? workspace : app.wsId;
  if (ev.active) {
    if (!onHost || !curWs || (ev.ws && ev.ws !== curWs)) {
      if (ev.error && onHost) toast(ev.error, 'warn');
      else if (typeof nativeAction === 'function') nativeAction({ type: 'browser', hostID, op: 'record', ws: ev.ws, tab: ev.tab, on: false });
      return;
    }
    if (!recording || recording.tab !== ev.tab || recording.hostID !== hostID) {
      const pane = findPane(p => p.st.tab === ev.tab && p.ws === ev.ws && p.frame().visible) || findPane(p => p.st.tab === ev.tab && p.ws === ev.ws);
      recording = { hostID, tab: ev.tab, ws: ev.ws, pane: pane?.key, count: 0, target: pickTarget(tabById(ev.tab)), title: tabById(ev.tab)?.title || '', steps: [], deleted: new Set() };
    }
    recording.count = ev.count || 0;
    // FT127-01: the step just stored, at its index (a merged fill replaces its row).
    if (Number.isInteger(ev.index) && ev.index >= 0 && ev.index < 500 && ev.step && typeof ev.step === 'object') {
      recording.steps[ev.index] = ev.step;
      recording.deleted.delete(ev.index);
    }
    liveSteps?.paint();
  } else {
    const sameRec = recording && (!recording.hostID || recording.hostID === hostID) && (!ev.ws || !recording.ws || recording.ws === ev.ws) && (!ev.tab || recording.tab === ev.tab);
    const stopKey = `${hostID}\0${ev.ws || ''}\0${ev.tab || ''}`;
    const stashed = !sameRec && typeof stoppingDemos !== 'undefined' ? stoppingDemos.get(stopKey) : null;
    if (stashed) stoppingDemos.delete(stopKey);
    const target = sameRec ? recording.target : null;
    const deleted = sameRec ? recording.deleted : (stashed?.deleted || new Set());
    const title = onHost && ev.ws === app.wsId ? (tabById(ev.tab)?.title || stashed?.title || (sameRec ? recording.title : '') || '') : (stashed?.title || (sameRec ? recording.title : '') || '');
    if (sameRec) {
      recording = null;
      liveSteps?.close();
    }
    if (ev.demo?.steps?.length) {
      // FT127-01: the steps are reviewed before anything is stored or handed over.
      pendingDemos.bound(hostID).set(ev.ws, { hostID, demo: ev.demo, tab: ev.tab, ws: ev.ws, target, deleted, vars: new Map(),
        name: defaultDemoName(title, ev.demo.url) });
      if (onHost && hostID === activeHostID() && ev.ws === app.wsId) void reviewDemo();
    } else if (ev.demo && onHost && hostID === activeHostID() && ev.ws === app.wsId) {
      toast('演示已结束，没有录到操作');
    }
  }
  if (ev.error && onHost) toast(ev.error, 'warn');
  if (onHost) renderAll();
}
// FT127-01 ②: while recording, the steps so far; a mis-click is deleted here.
let liveSteps = null;
function showLiveSteps(pane) {
  liveSteps?.close();
  if (!recording || recording.pane !== pane.key || (recording.hostID && recording.hostID !== pane.hostID)) return;
  const anchor = pane.demoStepsBtn;
  const list = h('ol.bw-history-list.bw-demo-steps');
  const pop = h('div.bw-history-popover.bw-demo-live', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '已录的演示步骤', tabindex: '-1' },
    h('div.bw-history-head', h('strong', '已录的演示步骤'), h('span.bw-demo-hint', '删掉点错的步骤；停止后还能再改')), list);
  const position = () => {
    const r = anchor.getBoundingClientRect();
    pop.style.left = Math.max(8, Math.min(r.right - pop.offsetWidth, innerWidth - pop.offsetWidth - 8)) + 'px';
    pop.style.top = (r.bottom + 5) + 'px';
    pop.style.maxHeight = Math.max(120, innerHeight - r.bottom - 16) + 'px';
  };
  let closed = false;
  let dialog = null;
  const close = (restore = false) => {
    if (closed) return;
    closed = true;
    dialog?.remove();
    pop.remove(); window.removeEventListener('resize', position); document.removeEventListener('pointerdown', outside, true); document.removeEventListener('keydown', escape, true);
    anchor.setAttribute('aria-expanded', 'false'); liveSteps = null; scheduleFrames();
    if (restore && anchor?.isConnected !== false) anchor.focus();
  };
  dialog = typeof registerDialog === 'function' ? registerDialog({
    close: () => close(false),
    onShortcut: (id) => { if (id === 'closeTab') close(true); },
  }) : null;
  const outside = (e) => {
    if ((dialog && !dialog.isTop()) || (typeof menuOpen === 'function' && menuOpen())) return;
    if (!pop.contains(e.target) && !anchor.contains(e.target)) close(false);
  };
  const escape = (e) => {
    if ((dialog && !dialog.isTop()) || (typeof menuOpen === 'function' && menuOpen()) || (typeof isImeOwned === 'function' && isImeOwned(e))) return;
    if (e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); e.stopPropagation(); close(true); }
  };
  const paint = () => {
    if (!recording) { close(); return; }
    list.replaceChildren(...recording.steps.map((s, i) => {
      if (!s) return null;
      const off = recording.deleted.has(i);
      return h('li.bw-demo-step' + (off ? '.off' : ''), h('span.bw-demo-desc', `${i + 1}. ${stepDescription(s)}`),
        h('button.btn.sm', { type: 'button', 'aria-label': `${off ? '恢复' : '删除'}第 ${i + 1} 步`, onclick: () => {
          if (off) recording.deleted.delete(i); else recording.deleted.add(i);
          paint();
        } }, off ? '恢复' : '删除'));
    }).filter(Boolean));
    list.scrollTop = list.scrollHeight;
  };
  liveSteps = { pane: pane.key, close, paint };
  (document.getElementById('overlays') || document.body).append(pop);
  paint(); position(); window.addEventListener('resize', position);
  anchor.setAttribute('aria-expanded', 'true');
  document.addEventListener('pointerdown', outside, true); document.addEventListener('keydown', escape, true);
  pop.focus(); scheduleFrames();
}
// FT127-01 ①: review the stopped demo: delete steps, turn typed values into
// {{variables}}, name it; then hand it over, copy its reference, or drop it.
// Closing the dialog keeps it (the record button reopens it).
async function reviewDemo() {
  const item = pendingDemo();
  if (!item || item.reviewing || item.hostID !== activeHostID() || item.ws !== app.wsId) return;
  item.reviewing = true;
  renderAll();
  const deleted = new Set(item.deleted), vars = new Map(item.vars);
  const name = h('input.text', { value: item.name, maxlength: '80', 'aria-label': '演示名称' });
  const err = h('div.error-text', { role: 'alert' });
  const list = h('ol.bw-demo-steps.bw-demo-review');
  const paint = (focusVar) => {
    list.replaceChildren(...item.demo.steps.map((s, i) => {
      const off = deleted.has(i), v = vars.get(i);
      const text = (name) => `${i + 1}. ${stepDescription(name != null ? { ...s, ...(s.action === 'fill' ? { text: `{{${name}}}` } : { values: [`{{${name}}}`] }) } : s)}`;
      const desc = h('span.bw-demo-desc', text(v));
      const varInput = v != null ? h('input.text.code.bw-demo-var', { value: v, 'aria-label': `第 ${i + 1} 步的变量名`, oninput: (e) => { vars.set(i, e.target.value.trim()); desc.textContent = text(vars.get(i)); } }) : null;
      return h('li.bw-demo-step' + (off ? '.off' : ''), desc,
        varInput,
        canVariable(s) && !off ? h('button.btn.sm', { type: 'button', 'aria-label': `${v != null ? '还原' : '改成变量'}：第 ${i + 1} 步`,
          onclick: () => { if (v != null) vars.delete(i); else vars.set(i, `value_${i + 1}`); paint(v == null ? i : null); } }, v != null ? '还原' : '改成变量') : null,
        h('button.btn.sm', { type: 'button', 'aria-label': `${off ? '恢复' : '删除'}第 ${i + 1} 步`, onclick: () => { if (off) deleted.delete(i); else deleted.add(i); paint(); } }, off ? '恢复' : '删除'));
    }));
    if (focusVar != null) list.querySelectorAll('li')[focusVar]?.querySelector('.bw-demo-var')?.select();
  };
  paint();
  const check = (value) => {
    const names = [...vars].filter(([i]) => !deleted.has(i)).map(([, v]) => v);
    if (names.some((v) => !validVarName(v))) { err.textContent = '变量名只能用字母、数字和下划线，且不以数字开头'; return false; }
    if (new Set(names).size !== names.length) { err.textContent = '每个变量名只能用一次'; return false; }
    if (deleted.size >= item.demo.steps.length) { err.textContent = '至少保留一步，或者点「丢弃」'; return false; }
    return value;
  };
  const choice = await modal({ title: '演示步骤', labelId: 'bw-demo-review-title',
    body: h('div.bw-demo-review-body', h('div.form-row', h('label', '名称'), name), list, err),
    buttons: [{ label: '丢弃', value: 'discard' }, { label: '复制', onClick: () => check('copy') }, { label: '交给 Agent', primary: true, onClick: () => check('send') }] });
  item.reviewing = false;
  const own = pendingDemos.bound(item.hostID);
  if (own.get(item.ws) !== item) { renderAll(); return; }
  item.deleted = deleted; item.vars = vars; item.name = name.value.trim() || item.name;
  if (choice === 'discard') { own.delete(item.ws); toast('演示已丢弃'); }
  else if (choice === 'copy' || choice === 'send') {
    item.mode = choice;
    item.edited = editDemo(item.demo, { deleted, vars });
    if (hostFocused(item.hostID) && app.wsId === item.ws) void sendDemo();
  }
  renderAll();
}
// FT127-02: kept in the workspace's demo library (not the upload directory),
// then referenced from the Agent's input box or the clipboard. Each save
// attempt has its own id, so a retry never collides with an earlier one.
async function sendDemo() {
  const item = pendingDemo();
  if (!item?.edited || item.delivering || item.hostID !== activeHostID() || item.ws !== app.wsId) return;
  item.delivering = true;
  // The uploads and the draft belong to the host this demo was recorded on;
  // both uploads must reach the same daemon even if the page moves (M6/L7).
  const hostID = item.hostID;
  const hostApi = apiFor(hostID);
  try {
    if (!item.saved) {
      const id = newDemoId();
      item.saved = await hostApi.saveDemo(item.ws, { id, name: item.name, demo: item.edited, markdown: demoMarkdown(item.edited, `demo:${id}`) });
    }
    if (!hostFocused(hostID) || app.wsId !== item.ws) { toast('页面已切换，演示已保存；回到原主机和工作区后继续', 'warn'); return; }
    const text = demoDraft(item.saved.markdown, item.saved.json);
    const target = item.mode === 'copy' ? null : item.target && paneOf(item.target.id, hostID) === item.target && visiblePane(item.target.key) ? item.target : pickTarget(tabById(item.tab));
    if (target && draftInsert(target.id, text, target.hostID || hostID)) toast(`演示「${item.saved.name}」已存进演示库，并放进「${target.label()}」的输入框；补充说明后发送`);
    else { await (typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text)); toast(item.mode === 'copy' ? `演示「${item.saved.name}」已存进演示库，引用已复制` : '没有可见的 Agent；演示已存进演示库，引用已复制，粘贴给 Agent 即可'); }
    const own = pendingDemos.bound(hostID);
    if (own.get(item.ws) === item) own.delete(item.ws);
  } catch (e) { toastError(`演示交付失败：`, e, { kind: 'warn', suffix: '；点录制按钮重试' }); }
  finally { item.delivering = false; renderAll(); }
}
// FT127-02 ②: this workspace's recent demos, from the ▾ beside ●.
async function demoLibrary(pane) {
  const hostID = pane.hostID || activeHostID();
  const ws = pane.ws;
  const hostApi = apiFor(hostID);
  const current = () => !pane.disposed && hostFocused(hostID) && app.wsId === ws && pane.demoLibBtn?.isConnected !== false;
  let list;
  try { list = (await hostApi.listDemos(ws)).demos || []; }
  catch (e) { if (hostFocused(hostID) && app.wsId === ws) toastError('读不到演示库：', e, { kind: 'warn' }); return; }
  if (!current()) return;
  const r = pane.demoLibBtn.getBoundingClientRect();
  const items = list.slice(0, 20).map((d) => ({ label: d.name, sub: `${d.steps} 步`, title: d.url, onClick: () => {
    if (!current()) return;
    contextMenu(r.left, r.bottom + 4, [
      { header: d.name },
      { label: '交给当前 Agent', onClick: () => {
        if (!current()) return;
        const target = pickTarget(pane.cur());
        const text = demoDraft(d.markdown, d.json);
        if (target && draftInsert(target.id, text, target.hostID || hostID)) toast(`演示「${d.name}」已放进「${target.label()}」的输入框`);
        else toast('没有可见的 Agent 终端；先打开一个 Agent', 'warn');
      } },
      { label: '复制回放命令', onClick: () => (typeof writeClipboard === 'function' ? writeClipboard(replayCommand(`demo:${d.id}`, d.vars || [])) : navigator.clipboard.writeText(replayCommand(`demo:${d.id}`, d.vars || []))).then(() => toast('回放命令已复制'), (e) => toast(`复制失败：${e.message || e}`, 'warn')) },
      '-',
      { label: '删除', danger: true, onClick: async () => {
        if (!(await confirmDialog('删除演示', `删除演示「${d.name}」？已经引用它的 Agent 将无法再回放。`, { ok: '删除', danger: true }))) return;
        try { await hostApi.deleteDemo(ws, d.id); if (hostFocused(hostID)) toast(`已删除演示「${d.name}」`); }
        catch (e) { if (hostFocused(hostID)) toastError('删除失败：', e, { kind: 'warn' }); }
      } },
    ], { wide: true, anchor: pane.demoLibBtn, label: `演示「${d.name}」` });
  } }));
  if (!items.length) items.push({ label: '还没有录过演示', disabled: true });
  contextMenu(r.left, r.bottom + 4, [{ header: '我录过的演示' }, ...items], { wide: true, anchor: pane.demoLibBtn, label: '我录过的演示' });
}
// The Agent the element goes to: the one using this tab when its terminal
// is visible, else the visible Agent terminal code references go to.
function pickTarget(tab) {
  const run = M.ownerRun(tab?.owner) || findPane((p) => p.st.tab === tab?.id && p.st.run)?.st.run;
  const own = run && paneOf(app.agents.get(run)?.terminal);
  return own?.agent && visiblePane(own.key) ? own : codeReferenceTarget();
}
async function sendPick(sel, ev = null) {
  const tab = tabById(sel.tab);
  const target = pickTarget(tab);
  const hostID = ev?.hostID || workspaceHost || activeHostID();
  const ws = ev?.ws || tab?.ws || app.wsId;
  const hostApi = apiFor(hostID);
  try {
    const upload = async (blob, name) => {
      const form = new FormData();
      form.append('file', blob, name);
      return (await hostApi.upload(form))[0].path;
    };
    const shot = sel.png ? await upload(new Blob([Uint8Array.from(atob(sel.png), (c) => c.charCodeAt(0))], { type: 'image/png' }), 'element.png') : '';
    const details = await upload(new Blob([M.pickDetails(sel, { shot })], { type: 'text/markdown' }), 'element.md');
    if (!hostFocused(hostID) || app.wsId !== ws) {
      toast('页面已切换，这次选取没有插入；请回到原主机和工作区重新选取', 'warn');
      return;
    }
    const text = M.pickDraft(sel, [details, shot].filter(Boolean));
    const liveTarget = target && paneOf(target.id, hostID) === target && visiblePane(target.key) ? target : pickTarget(tabById(sel.tab));
    if (liveTarget && draftInsert(liveTarget.id, text, liveTarget.hostID || hostID)) {
      // The user handed this page to the Agent that received the pick; only
      // that run may drive it (the element.md command uses --tab).
      grantPageTo(liveTarget, sel.tab, ws, hostID);
      const t = toast(`已放进「${liveTarget.label()}」的输入框；写好问题再发送`, '', 8000);
      // FT42-03: the table itself, for a spreadsheet or a message. The click is the gesture the clipboard needs.
      if (sel.table?.tsv && t) t.append(h('button.btn.sm', { type: 'button', onclick: () => (typeof writeClipboard === 'function' ? writeClipboard(sel.table.tsv) : navigator.clipboard.writeText(sel.table.tsv)).then(() => toast('表格已复制为 TSV'), (e) => toast(`复制失败：${e.message || e}`, 'warn')) }, '复制为 TSV'));
      return;
    }
    await (typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text));
    toast('没有可见的 Agent 终端；元素引用已复制，粘贴给 Agent 即可');
  } catch (e) {
    if (hostFocused(hostID) && app.wsId === ws) {
      toastError('元素没有发给 Agent：', e, { kind: 'warn', suffix: target ? '' : '（先打开一个 Agent 终端再选取）' });
    }
  }
}
// FT42-02: 「把选中文字引用给 Agent」 from the palette, the 选取元素 menu or
// ⇧⌘L: the shell reads the tab's selection in the agent world (≤ 64 KiB,
// U158's limit) or, with nothing selected, quotes the page itself; nothing
// else of the page is read. The answer is B-05's quote event (onQuote).
// The visible user page the command palette's evidence-pack entry reads. Plain
// Web has no native page data, so it returns null instead of guessing a tab.
export function currentEvidenceBrowser() {
  const p = findPane((x) => x.ws === app.wsId && x.native && x.frame().visible && M.isWebUrl(x.cur()?.url))
    || findPane((x) => x.ws === app.wsId && x.native && M.isWebUrl(x.cur()?.url));
  const t = p?.cur();
  return p && t ? { tab: t.id, ws: p.ws } : null;
}

function quotePage(pane) {
  const t = pane?.cur();
  if (!pane?.native || !M.isWebUrl(t?.url)) { toast('这个标签没有可引用的网页', 'warn'); return false; }
  if (!shellHas(SHELL_CAP.browserQuote)) { toast(shellUpgradeToast('「把选中文字引用给 Agent」'), 'warn'); return true; }
  return !!nativeBrowser('quote', { tab: t.id });
}
quoteRoutes.push({ active: () => inShell() && !!shortcutBrowser(), run: () => quotePage(shortcutBrowser()) });
// B-05: the page's context menu 「引用给 Agent」 (selected text) and
// 「引用此页」 (title, URL, tab id) arrive as one quote event; they become a
// chip in the composer of the Agent this tab belongs to, like a terminal
// quote (U158), and are never sent by themselves.
function onQuote(ev) {
  if (ev.error) { toast(ev.error, 'warn'); return; }
  const hostID = ev.hostID || workspaceHost || activeHostID();
  const tab = tabById(ev.tab);
  const ws = ev.ws || tab?.ws;
  const r = webQuote({ kind: ev.kind, text: ev.text, title: ev.title, url: ev.url, tab: ev.tab, ws });
  if (r.error) { toast(r.error, 'warn'); return; }
  const target = pickTarget(tab);
  if (!target) { toast('没有可见的 Agent 终端；先打开一个 Agent 再引用', 'warn'); return; }
  if (addQuote(target.id, r.quote)) {
    // The user handed the page to this Agent; the quote text promises
    // `loomd browser --tab`, which needs the grant for exactly this run.
    grantPageTo(target, ev.tab, ws, hostID);
    toast(`已放进「${target.label()}」的输入框；写好问题再发送`);
  }
}
// FT119-01: the chosen errors as one plain-text block in the Agent's input
// box, masked by loomd's shared rules first (D79); never sent by itself.
async function sendProblems(tab, chosen, ev) {
  const hostID = ev?.hostID || workspaceHost || activeHostID();
  const ws = tab?.ws || app.wsId;
  const hostApi = apiFor(hostID);
  const target = pickTarget(tab);
  try {
    const { text } = await hostApi.redact(M.problemsText(chosen, { url: typeof ev?.url === 'string' ? ev.url : '', title: typeof ev?.title === 'string' ? ev.title : '' }));
    if (!hostFocused(hostID) || app.wsId !== ws) {
      toast('页面已切换，报错没有插入；请回到原主机和工作区重试', 'warn');
      return;
    }
    const liveTarget = target && paneOf(target.id, hostID) === target && visiblePane(target.key) ? target : pickTarget(tab);
    if (liveTarget && draftInsert(liveTarget.id, text, liveTarget.hostID || hostID)) { toast(`已放进「${liveTarget.label()}」的输入框；补充说明后发送`); return; }
    await (typeof writeClipboard === 'function' ? writeClipboard(text) : navigator.clipboard.writeText(text));
    toast('没有可见的 Agent 终端；报错已复制，粘贴给 Agent 即可');
  } catch (e) {
    if (hostFocused(hostID) && app.wsId === ws) toastError('报错没有发给 Agent：', e, { kind: 'warn' });
  }
}
function latestTabOf(run) {
  const act = activity.get(run);
  if (act?.tab && tabById(act.tab)) return act.tab;
  const list = agentTabs(run);
  return list.length ? list[list.length - 1].id : null;
}
function terminalLabel(terminal) {
  const tp = typeof paneOf === 'function' ? paneOf(terminal) : null;
  return tp?.label?.() || `终端 ${terminal}`;
}
function terminalTabs(terminal) {
  if (!terminal) return [];
  const termGroups = new Set();
  for (const g of groups) {
    const so = M.sessionOwner(g.session);
    if (g.terminal === terminal || (so?.kind === 'terminal' && so.id === terminal)) termGroups.add(g.id);
  }
  return tabs.filter((t) => M.ownerTerminal(t.owner) === terminal || (t.group && termGroups.has(t.group)));
}
function latestTabOfTerminal(terminal) {
  if (!terminal) return null;
  const acts = [activity.get(terminal), activity.get(`${workspace}/terminal/${terminal}`)]
    .filter((a) => a?.tab && tabById(a.tab))
    .sort((x, y) => (y.seen || 0) - (x.seen || 0));
  if (acts.length) return acts[0].tab;
  const group = groups.find((g) => g.terminal === terminal || g.session === `${workspace}/terminal/${terminal}`);
  if (group?.current && tabById(group.current)) return group.current;
  const list = terminalTabs(terminal);
  return list.length ? list[list.length - 1].id : null;
}
function flashAgents() {
  for (const p of bpanes.values()) {
    p.agentBtn.classList.remove('flash');
    void p.agentBtn.offsetWidth;
    p.agentBtn.classList.add('flash');
    setTimeout(() => p.agentBtn.classList.remove('flash'), 1200);
  }
}
// The user takes a page back from an Agent run it was handed to; the tab list
// that follows says it is done.
function revokeGrant(tab, run, hostID = workspaceHost || activeHostID(), ws = tab?.ws || workspace) {
  const targetHost = hostID || workspaceHost || activeHostID();
  apiFor(targetHost).revokeBrowserPage(ws || tab?.ws || workspace, tab.id, run)
    .catch((e) => { if (hostFocused(targetHost)) toastError('没有收回页面：', e, { kind: 'warn' }); });
}
function onActivity(m) {
  const a = M.activityFrom(m);
  if (!a) return;
  noteBrowserControl(m);
  activity.set(a.run || a.session || a.terminal, a);
  armExpiry();
  a.awaitingTab = !!a.tab && a.op !== 'close' && !tabById(a.tab);
  if (!a.awaitingTab) applyActivity(a);
  renderAll();
  badges();
}
function applyActivity(a) {
  const now = Date.now();
  for (const p of bpanes.values()) {
    const match = a.group
      ? p.st.group === a.group
      : (a.run && p.st.run === a.run)
        || (a.terminal && (p.agentTerminal?.() || p.st.terminal) === a.terminal)
        || (a.session && (p.group?.()?.session || p.st.session) === a.session);
    if (!(match && a.tab && tabById(a.tab))) continue;
    const cur = p.cur?.() || null;
    const interactive = !!p.findUI?.state?.open
      || (typeof document !== 'undefined' && document.activeElement === p.addr)
      || (typeof recording !== 'undefined' && recording?.pane === p.key)
      || (typeof picking !== 'undefined' && !!cur && picking === cur.id)
      || (typeof nativeFocus !== 'undefined' && nativeFocus.has(p.id));
    if (M.shouldFollowActivity({
      currentTab: cur,
      targetTab: a.tab,
      userLocked: p.userLockedTab != null,
      interactive,
      lastSwitchAt: p.lastAutoSwitchAt || 0,
      now,
    })) {
      p.lastAutoSwitchAt = now;
      p.show(a.tab, { quiet: true });
    }
  }
  if (app.settings.browserAutoOpen && !activityDismissed(a)) autoOpen(a);
  if (a.claim && openedClaims.delete(a.claim)) showClaimed(a);
}
// The tab the shell opened for a link this window sent `loomd ui url` for
// (claim): it is in its caller's own group, shown by that group's pane (made
// beside the Agent's terminal when there is none, auto-open setting or not:
// the link was asked for) and brought to the front.
function showClaimed(a) {
  if (!a.tab || !tabById(a.tab)) return;
  undismiss(a);
  let p = findPane((x) => x.st.group === a.group);
  if (!p) { autoOpen(a); p = findPane((x) => x.st.group === a.group); }
  if (!p) return;
  if (p.st.autoBrowser || p.compact) p.retain();
  p.show(a.tab);
  revealPane(p.key, { focus: false });
}
function armExpiry() {
  clearTimeout(expiryTimer);
  const now = Date.now();
  let next = Infinity;
  for (const [run, a] of activity) {
    if (!M.isActive(a, now)) activity.delete(run);
    else next = Math.min(next, a.seen + M.ACTIVE_MS - now);
  }
  if (next !== Infinity) expiryTimer = setTimeout(() => { armExpiry(); renderAll(); badges(); }, next + 20);
}
// A legacy borrowed default had an independent single browser leaf and no
// detached choice. Move that same leaf once; every later call is a no-op.
function restoreBorrowedDefault(p) {
  if (p.ws !== workspace || p.hostID !== workspaceHost || p.serverClosed || p.st.detached === true) return false;
  const group = p.group();
  if (group && !group.session) return false;
  const terminal = group?.terminal || p.st.terminal || (p.st.run && agentInfo(p.st.run)?.terminal);
  return terminal ? restoreBorrowedBrowser(p.key, 'terminal:' + terminal) : false;
}
function restoreBorrowedDefaults() { for (const p of bpanes.values()) restoreBorrowedDefault(p); }

// Session browsers use the ordinary layout tree: beside their terminal when
// one is registered, otherwise as an independent tab in the current context.
// Automatic creation never changes the active tab or takes the keyboard.
function addSessionBrowser(leaf, tp) {
  return addPane(leaf, tp?.ctx
    ? { ctx: tp.ctx, nextTo: tp.key, dir: 'h', share: M.AUTO_SPLIT_SHARE, focus: false }
    : { ctx: app.ui.ctx, focus: false });
}
function autoOpen(a) {
  if (findPane((p) => a.group ? p.st.group === a.group : a.run ? p.st.run === a.run : a.terminal ? (p.agentTerminal?.() || p.st.terminal) === a.terminal : false)) return;
  if (a.op === 'close') return;
  const tab = tabById(a.tab || (a.run ? latestTabOf(a.run) : a.terminal && typeof latestTabOfTerminal === 'function' ? latestTabOfTerminal(a.terminal) : null));
  if (!tab || (a.group && tab.group !== a.group)) return;
  const group = groups.find((g) => g.id === tab.group);
  const ag = app.agents.get(a.run);
  const tp = paneOf(a.terminal || ag?.terminal);
  if (!tp?.ctx && !a.group) return;
  const leaf = { k: 'browser', id: newId() };
  const terminalId = tp?.id || a.terminal || ag?.terminal || null;
  const autoOwner = group?.session ? { hostID: workspaceHost, ws: workspace, group: group.id, session: group.session } : null;
  Object.assign(paneState(leaf.id), { tab: tab.id, run: a.run || null, terminal: terminalId, session: a.session, group: a.group || null,
    autoBrowser: autoOwner, ...(terminalId && autoOwner ? { compact: true } : {}) });
  if (state.state === 'open' && paneState(leaf.id).autoBrowser) observedAutoBrowsers.add(paneState(leaf.id).autoBrowser);
  addSessionBrowser(leaf, tp);
}
export function openAgentTab(run, { focus = true } = {}) {
  const tab = latestTabOf(run);
  const group = tabById(tab)?.group || groups.find((g) => g.session === `${workspace}/run/${run}`)?.id;
  const ag = app.agents.get(run);
  const tp = ag && paneOf(ag.terminal);
  const session = groups.find((g) => g.id === group)?.session || `${workspace}/run/${run}`;
  undismiss({ run, group, session, terminal: tp?.id || ag?.terminal });
  const p = findPane((x) => group ? x.st.group === group : x.st.run === run);
  if (p) { if (p.st.autoBrowser || p.compact) p.retain(); p.userLockedTab = null; if (tab) p.show(tab); revealPane(p.key, { focus }); if (typeof badges === 'function') badges(); return true; }
  const leaf = { k: 'browser', id: newId() };
  Object.assign(paneState(leaf.id), { tab, run, group: group || null, terminal: tp?.id || ag?.terminal || null, compact: false });
  const np = addSessionBrowser(leaf, tp);
  if (np) revealPane(np.key, { focus });
  if (typeof badges === 'function') badges();
  return !!np;
}
export function openTerminalTab(terminal, { focus = true } = {}) {
  if (!terminal) return false;
  const tab = latestTabOfTerminal(terminal);
  const group = tabById(tab)?.group || groups.find((g) => g.terminal === terminal || g.session === `${workspace}/terminal/${terminal}`)?.id;
  const tp = paneOf(terminal);
  const session = groups.find((g) => g.id === group)?.session || `${workspace}/terminal/${terminal}`;
  undismiss({ group: group || '', session, terminal });
  const p = findPane((x) => !x.disposed && (!x.ws || x.ws === workspace) && (group ? x.st.group === group : (x.agentTerminal?.() || x.st.terminal) === terminal));
  if (p) { if (p.st.autoBrowser || p.compact) p.retain(); p.userLockedTab = null; if (tab) p.show(tab); revealPane(p.key, { focus }); if (typeof badges === 'function') badges(); return true; }
  const leaf = { k: 'browser', id: newId() };
  Object.assign(paneState(leaf.id), { tab, run: null, group: group || null, terminal, session, compact: false });
  const np = addSessionBrowser(leaf, tp);
  if (np) revealPane(np.key, { focus });
  if (typeof badges === 'function') badges();
  return !!np;
}
function badges(sidebar = true) {
  const openRuns = new Set();
  const openTerminals = new Set();
  for (const bp of bpanes.values()) {
    if (bp.disposed || bp.ws !== workspace) continue;
    bp.syncHideBtn?.();
    const r = bp.agentRun?.() || bp.st?.run || '';
    if (r) openRuns.add(r);
    const term = bp.agentTerminal?.() || (!r && bp.st?.terminal) || '';
    if (term) openTerminals.add(term);
  }
  const want = new Map();
  const groupList = typeof groups !== 'undefined' ? groups : [];
  for (const p of allPanes()) {
    if (p.kind !== 'terminal') continue;
    const run = p.agent?.run;
    if (run) {
      const ag = app.agents.get(run) || p.agent;
      const model = M.agentBadgeModel({
        ask: M.browserAsk(ag),
        busy: M.busyActivity(activity.get(run)),
        tabCount: M.agentTabCount(tabs, run),
        paneOpen: openRuns.has(run),
      });
      if (model) want.set(p.key, { tp: p, run, terminal: '', model });
    } else if (p.id) {
      const busy = M.busyActivity(activity.get(p.id)) || M.busyActivity(activity.get(`${workspace}/terminal/${p.id}`));
      const tabCount = typeof M.terminalTabCount === 'function' ? M.terminalTabCount(tabs, p.id, groupList) : 0;
      const ask = M.browserAsk(p.info?.unmanaged);
      const model = M.agentBadgeModel({
        ask,
        busy,
        tabCount,
        paneOpen: openTerminals.has(p.id),
      });
      if (model) want.set(p.key, { tp: p, run: '', terminal: p.id, model });
    }
  }
  for (const p of allPanes()) {
    if (p.kind !== 'terminal') continue;
    const head = p.el.querySelector('.pane-head');
    const have = head?.querySelector('.bw-busy');
    const w = want.get(p.key);
    if (!w) {
      if (have) {
        have.remove();
        if (typeof refreshPaneHead === 'function') refreshPaneHead(p.key);
      }
      continue;
    }
    const sig = `${w.run ? 'r:' + w.run : 't:' + w.terminal}|${w.model.kind}|${w.model.terminalLabel}|${w.model.tab || ''}`;
    if (have?.dataset.sig === sig) continue;
    have?.remove();
    const node = w.model.kind === 'ask'
      ? askBadge(w.run, w.model.tab, w.model.terminalLabel, w.terminal ? { terminal: w.terminal } : undefined)
      : busyBadge(w.run, w.model.terminalLabel, { kind: w.model.kind, title: w.model.title, ...(w.terminal ? { terminal: w.terminal } : {}) });
    node.dataset.sig = sig;
    if (head) {
      head.insertBefore(node, head.querySelector('.acts'));
      if (typeof refreshPaneHead === 'function') refreshPaneHead(p.key);
    }
  }
  if (sidebar) {
    renderSidebar();
    if (typeof refreshAgentExtras === 'function') refreshAgentExtras();
  }
}
function busyBadge(run, text, { kind = 'busy', title = '点击打开它正在用的标签', terminal = '', iconOnly = false } = {}) {
  const cls = kind === 'hidden' ? 'button.bw-busy.idle' : 'button.bw-busy';
  const who = run ? agentName(run) : terminalLabel(terminal);
  return h(cls, { type: 'button', dataset: run ? { run } : { terminal }, title: iconOnly ? `${text} · ${title}` : title, 'aria-label': `${who} ${text}`,
    onclick: (e) => { e.stopPropagation(); if (run) openAgentTab(run); else openTerminalTab(terminal); }, onmousedown: (e) => e.stopPropagation() }, globe(), iconOnly ? null : text);
}
addAgentRowExtra((a) => {
  if (!a || (a.ws && a.ws !== workspace)) return null;
  if (a.run) {
    // B-01: waiting in ask-user is the Agent waiting for you, not using the browser.
    const open = findPane((bp) => !bp.disposed && bp.ws === workspace && (bp.agentRun?.() || bp.st?.run) === a.run);
    const model = M.agentBadgeModel({
      ask: M.browserAsk(a),
      busy: M.busyActivity(activity.get(a.run)),
      tabCount: M.agentTabCount(tabs, a.run),
      paneOpen: !!open,
    });
    if (!model || (model.kind === 'busy' && open && visiblePane(open.key))) return null;
    if (model.kind === 'ask') return { node: Object.assign(askBadge(a.run, model.tab), { tabIndex: -1 }), label: '等你在浏览器里操作' };
    return { node: Object.assign(busyBadge(a.run, model.terminalLabel, { kind: model.kind, title: model.title, iconOnly: true }), { tabIndex: -1 }), label: model.terminalLabel };
  }
  if (a.terminal) {
    const groupList = typeof groups !== 'undefined' ? groups : [];
    const open = findPane((bp) => !bp.disposed && bp.ws === workspace && (bp.agentTerminal?.() || (!bp.agentRun?.() && !bp.st?.run && bp.st?.terminal)) === a.terminal);
    const model = M.agentBadgeModel({
      ask: M.browserAsk(a),
      busy: M.busyActivity(activity.get(a.terminal)) || M.busyActivity(activity.get(`${workspace}/terminal/${a.terminal}`)),
      tabCount: typeof M.terminalTabCount === 'function' ? M.terminalTabCount(tabs, a.terminal, groupList) : 0,
      paneOpen: !!open,
    });
    if (!model || (model.kind === 'busy' && open && visiblePane(open.key))) return null;
    if (model.kind === 'ask') return { node: Object.assign(askBadge('', model.tab, undefined, { terminal: a.terminal }), { tabIndex: -1 }), label: '等你在浏览器里操作' };
    return { node: Object.assign(busyBadge('', model.terminalLabel, { kind: model.kind, title: model.title, terminal: a.terminal, iconOnly: true }), { tabIndex: -1 }), label: model.terminalLabel };
  }
  return null;
}, { nav: true });
function askBadge(run, tab, text = '等你', { terminal = '' } = {}) {
  const who = run ? agentName(run) : terminalLabel(terminal);
  return h('button.bw-busy.ask', { type: 'button', dataset: run ? { run } : { terminal }, title: '打开它在等你操作的标签', 'aria-label': `${who} 在等你在浏览器里操作，打开那个标签`,
    onclick: (e) => { e.stopPropagation(); showTab(tab, run ? { run } : { terminal }); }, onmousedown: (e) => e.stopPropagation() }, globe(), text);
}
// B-01: whether this window shows `tab` on screen (the shell's notification rules).
export const tabShown = (tab) => !!findPane((p) => p.cur()?.id === tab && p.frame().visible);
// B-01: open the tab a browser ask-user waits in, beside its Agent's terminal,
// and put the focus there. The tab list of a workspace just switched to may
// still be on its way: wait for it a little.
export async function showTab(tab, { run = null, terminal = null, focus = true, wait = 3000, hostID = activeHostID(), ws = app.wsId, valid = () => true, intent = beginNavigation() } = {}) {
  const current = () => intent() && stillFocused({ hostID, wsID: ws }) && valid();
  if (!current()) return false;
  const until = Date.now() + wait;
  while (!tabById(tab) && Date.now() < until) {
    await new Promise((r) => setTimeout(r, 50));
    if (!current()) return false;
  }
  if (!current() || !tabById(tab)) return false;
  const group = tabById(tab)?.group || null;
  const ag = run && app.agents.get(run);
  const termId = terminal || ag?.terminal || groups.find((g) => g.id === group)?.terminal || '';
  const tp = termId ? paneOf(termId) : null;
  const session = groups.find((g) => g.id === group)?.session || (run ? `${workspace}/run/${run}` : termId ? `${workspace}/terminal/${termId}` : '');
  undismiss({ run: run || '', group: group || '', session, terminal: tp?.id || termId || '' });
  const p = findPane((x) => x.cur()?.id === tab && x.frame().visible)
    || (run && findPane((x) => x.st.run === run))
    || (termId && findPane((x) => (group ? x.st.group === group : (x.agentTerminal?.() || x.st.terminal) === termId)))
    || findPane((x) => x.cur()?.id === tab);
  if (p) { if (p.st.autoBrowser || p.compact) p.retain(); p.userLockedTab = null; p.show(tab); revealPane(p.key, { focus, intent, valid: current }); if (typeof badges === 'function') badges(); return true; }
  const leaf = { k: 'browser', id: newId() };
  Object.assign(paneState(leaf.id), { tab, run: run || null, group, terminal: tp?.id || termId || null, compact: false, ...(session ? { session } : {}) });
  const np = addSessionBrowser(leaf, tp);
  if (np) revealPane(np.key, { focus, intent, valid: current });
  if (typeof badges === 'function') badges();
  return !!np;
}

export function newBrowserPane({ tab = undefined, focus = true } = {}) {
  if (!app.ui.ctx) return false;
  const leaf = { k: 'browser', id: newId() };
  const pick = tab !== undefined ? tab : null;
  Object.assign(paneState(leaf.id), { tab: pick, run: null, group: tabById(pick)?.group || null });
  return !!addPane(leaf, { focus });
}
// Links `loomd ui url` opened for an identifiable caller: the claim tokens this
// window put on a native open, until loomd's browserActivity for the tab comes
// back with the same token.
const openedClaims = new Map();
const CLAIM_KEEP_MS = 60_000;
function openClaimed(url, claim, { reuse = false } = {}) {
  const url2 = M.normalizeUrl(url);
  if (!url2) return false;
  const now = Date.now();
  for (const [token, at] of openedClaims) if (now - at > CLAIM_KEEP_MS) openedClaims.delete(token);
  openedClaims.set(claim, now);
  // reuse: loomd moves the caller's own tab to the link and says so with this
  // token (the Agent's page is not a new native tab): nothing is opened here.
  if (reuse) return true;
  // No pane and no group of the page's own: the Hub decides whose tab it is and
  // which group holds it (the caller's), and says so in the activity event.
  if (nativeBrowser('open', { url: url2, claim })) return true;
  openedClaims.delete(claim);
  return false;
}
function openInLoom(url, { ctx, key, claim, reuse } = {}) {
  if (claim && inShell()) return openClaimed(url, claim, { reuse });
  const c = ctx && contextExists(app.ws, ctx) ? ctx : app.ui.ctx;
  // Closing a native group is asynchronous. A pane awaiting its receipt
  // rejects navigation, so a new link needs another destination.
  const reusable = x => x.ctx === c && !x.groupCloseRequest && !x.serverClosed && !x.st.run && !x.group()?.session;
  let p = findPane(x => reusable(x) && x.frame().visible) || findPane(reusable);
  if (!p) {
    const leaf = { k: 'browser', id: newId() };
    Object.assign(paneState(leaf.id), { tab: null, run: null });
    // Beside an Agent's terminal the browser takes most of the room; beside a plain shell it splits evenly.
    const beside = key ? allPanes().find((x) => x.key === key && x.ctx === c) : null;
    p = addPane(leaf, beside ? { ctx: c, nextTo: key, dir: 'h', share: beside.isAgentPane ? M.AUTO_SPLIT_SHARE : 0.5, focus: false } : { ctx: c, focus: false });
    if (p && !p.frame().visible) revealPane(p.key);
  } else revealPane(p.key);
  if (!p) return false;
  const url2 = M.normalizeUrl(url);
  if (url2 && inShell()) void p.go(url2);
  else if (url2) openSystem(url2);
  return true;
}
// U159/N1: a loopback link opened from a remote host's project is that host's.
// The Argo browser opens it only when that browser really egresses through the
// remote host; otherwise the shell's tunnel (system browser) is the only path,
// and a plain Web page cannot reach it at all. Never this Mac's port.
const linkPlan = (url, want, hostID = activeHostID()) => loopbackOpenPlan({ url, want, view: hostView(hostID), hostID, pageHostID: pageHostID(), inShell: inNativeShell() });
function openArgo(url, { ctx, key, hostID, claim, reuse } = {}) {
  const targetHost = hostID || activeHostID();
  const plan = linkPlan(url, 'argo', targetHost);
  if (plan === 'refuse') { refuseLoopback(url, targetHost); return; }
  if (plan === 'offer-system') { offerSystemBrowserUrl(url, targetHost); return; }
  if (isLoopbackUrl(url) && targetHost !== activeHostID()) {
    if (plan === 'argo') { offerSystemBrowserUrl(url, targetHost); return; }
    if (plan === 'open') { openSystem(url, targetHost); return; }
  }
  openInLoom(url, { ctx, key, claim, reuse });
}
bus.on('open-url', ({ url, ev, force, ctx, key, hostID, claim, reuse }) => {
  if (!isHttpUrl(url)) return;
  // Link actions always use the raw destination string; never re-normalize or
  // decode it. `force:'argo'` comes from the link menu's Argo row, a modifier
  // click, and a program's link the user opened (link-actions.js), all in the
  // context the user is in or chose.
  if (force === 'argo') { openArgo(url, { ctx, key, hostID, claim, reuse }); return; }
  if (force === 'primary') {
    const dest = linkDestinations({ native: inNativeShell(), mac: isMac, swap: !!app.settings.browserLinkSwap }).primary;
    if (dest.kind === 'argo') openArgo(url, { ctx, key, hostID, claim, reuse });
    else openSystem(url, hostID);
    return;
  }
  const act = M.linkAction({ meta: !!ev?.metaKey, ctrl: !!ev?.ctrlKey, shift: !!ev?.shiftKey }, { mac: isMac, swap: !!app.settings.browserLinkSwap });
  if (act === 'external') { openSystem(url, hostID); }
  else if (act === 'loom') openArgo(url, { ctx, key, hostID });
});

register('newBrowser', { title: '新建浏览器窗格', run: () => newBrowserPane(), icon: 'link', category: '浏览器', enabled: () => !!app.ui.ctx });
// ⌘= ⌘- ⌘0 act on the focused native browser pane and on nothing else (the key is left alone
// elsewhere); the shell applies the level and answers with a `zoom` event.
const focusedBrowser = () => {
  if (typeof document !== 'undefined' && (
    !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
    || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
  )) return null;
  const p = focusedPane();
  return p?.kind === 'browser' && p.native && p.cur() ? p : null;
};
// The new keys (⌘F/⌘L/⌘R/⌘[/⌘]) must act only on the pane that really has the
// keyboard: DOM focus inside that pane, or the native view whose focus the
// shell injected for this tab — and the pane must be visible. `focusedPane()`
// alone falls back to the tab's last-focused pane, which is too wide for keys
// with larger effects than zoom (F7). Zoom keeps the D42 test unchanged.
const shortcutBrowser = () => {
  const p = focusedBrowser();
  if (!p || !p.frame().visible) return null;
  const a = document.activeElement;
  const bodyFocus = !a || a === document.body || a === document.documentElement;
  if (!bodyFocus && a && p.el.contains(a)) return p;
  if (bodyFocus && lastPointerPane === p.id) return p;
  const injected = nativeFocus.get(p.id);
  return injected && injected.tab === p.cur()?.id ? p : null;
};
const shortcutEnabled = () => inShell() && !!shortcutBrowser();
const zoomCommand = (action) => () => {
  const p = focusedBrowser();
  if (!p) return false;
  // The old shell ignores `zoom` after swallowing the key, so the shortcut
  // looked dead. Say why instead (S-2); the key is handled (a toast is not a
  // silent swallow).
  if (!shellHas(SHELL_CAP.browserZoom)) { toast(shellUpgradeToast('网页缩放'), 'warn'); return true; }
  return !!p && nativeBrowser('zoom', { tab: p.cur().id, action });
};
const zoomEnabled = () => inShell() && !!focusedBrowser();
// FT38-03: the same keys zoom the terminal font while the keyboard is in a
// terminal pane (Mac only: elsewhere Ctrl+- / Ctrl+= belong to the shell).
// The keyboard decides: a browser pane keeps its page zoom.
const zoomTerminal = () => (isMac && !focusedBrowser() ? keyboardInTerminal() : null);
const zoomKey = (action, dir) => ({
  enabled: () => zoomEnabled() || !!zoomTerminal(),
  run: () => { const t = zoomTerminal(); return t ? zoomTerminals(dir, t) : zoomCommand(action)(); },
});
register('browserZoomIn', { title: '放大网页或终端文字', icon: 'link', category: '浏览器', key: 'Mod+=', ...zoomKey('in', 1) });
register('browserZoomOut', { title: '缩小网页或终端文字', icon: 'link', category: '浏览器', key: 'Mod+-', ...zoomKey('out', -1) });
register('browserZoomReset', { title: '网页缩放自适应 / 终端字号还原', icon: 'link', category: '浏览器', key: 'Mod+0', ...zoomKey('adaptive', 0) });

// ⌘F is one command for both panes: a browser pane opens the in-page find bar,
// anywhere else the terminal's own search keeps the key; over the settings
// page it focuses the settings search (FT52-01). The native Edit menu
// calls `find` too (CommandMenu), so the shortcut works while the native page
// view holds the keyboard.
register('find', {
  // On a Mac ⌘F; elsewhere Ctrl+Shift+F stays the terminal-search shortcut
  // (plain Ctrl+F belongs to the shell), exactly as terminalSearch had it.
  title: '查找', icon: 'search', category: '浏览器', key: isMac ? 'Mod+F' : 'Mod+Shift+F',
  // Strict: the browser pane that really has the keyboard, or a terminal with
  // its own search. A stale tab.focus browser pane must not swallow the key.
  enabled: () => {
    const p = focusedPane();
    if (p?.floating && typeof document !== 'undefined' && document.activeElement?.closest?.('.floating-terminal')) {
      return !!p.chat?.active || !!p.canFindMember?.() || (!!p.term && !!p.searchAddon);
    }
    if (settingsOpen()) return true;
    const ov = typeof document !== 'undefined' && document.getElementById?.('overview');
    if (ov && !ov.hidden) return !!ov.querySelector?.('input[type="search"], .ov-filter');
    const b = shortcutBrowser();
    if (b) return true;
    return !!p?.canFindMember?.() || (!!p?.term && !!p?.searchAddon);
  },
  run: () => {
    const p = focusedPane();
    if (p?.floating && typeof document !== 'undefined' && document.activeElement?.closest?.('.floating-terminal')) {
      if (p.canFindMember?.()) return p.openFind();
      if (p.chat?.active) { p.chat.navigation.open('search'); return true; }
      return openTerminalSearch(p);
    }
    if (settingsOpen()) return focusSettingsSearch();
    const ov = typeof document !== 'undefined' && document.getElementById?.('overview');
    if (ov && !ov.hidden) {
      const f = ov.querySelector?.('input[type="search"], .ov-filter');
      if (f) { f.focus(); f.select?.(); return true; }
      return false;
    }
    const b = shortcutBrowser();
    if (b) return b.openFind();
    if (p?.canFindMember?.()) return p.openFind();
    if (p?.chat?.active) { p.chat.navigation.open('search'); return true; }
    return p ? openTerminalSearch(p) : false;
  },
});
// K-05: ⌥⌘I is Safari/Chrome's inspector key. In a focused native browser pane
// the terminal broadcast command (which owns the key) hands it to this one.
register('browserInspect', {
  title: '在 Safari 检查网页', icon: 'code', category: '浏览器',
  enabled: () => { const b = shortcutBrowser(); return !!b && !b.inspectBtn.disabled; },
  run: () => { const b = shortcutBrowser(); if (!b) return false; b.inspect(); return true; },
});
const findingPane = () => { const p = shortcutBrowser(); return p?.findUI?.state.open ? p : null; };
// TM-13: without a browser find bar the same keys go on with the focused
// terminal's search (Mac only: elsewhere Ctrl+G belongs to the shell).
const findingTerminal = () => {
  if (!isMac) return null;
  const p = focusedPane();
  if (!p) return null;
  if (!p.floating && (settingsOpen() || (typeof document !== 'undefined' && !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)))) return null;
  if (p.floating && typeof document !== 'undefined' && !document.activeElement?.closest?.('.floating-terminal')) return null;
  return canStepTerminalSearch(p) ? p : null;
};
const findStep = (dir) => () => {
  const b = inShell() && findingPane();
  if (b) return !!b.findUI.step(dir);
  const t = findingTerminal();
  return t ? stepTerminalSearch(t, dir) : false;
};
register('browserFindNext', { title: '查找下一个', icon: 'search', category: '浏览器', key: 'Mod+G', enabled: () => (inShell() && !!findingPane()) || !!findingTerminal(), run: findStep(1) });
register('browserFindPrevious', { title: '查找上一个', icon: 'search', category: '浏览器', enabled: () => (inShell() && !!findingPane()) || !!findingTerminal(), run: findStep(-1) });
register('browserFocusAddress', { title: '聚焦地址栏', icon: 'link', category: '浏览器', key: 'Mod+L', enabled: shortcutEnabled, run: () => !!shortcutBrowser()?.focusAddress() });
// F8: ⌘R always reloads. The toolbar button keeps its refresh/stop toggle.
register('browserReload', { title: '刷新网页', icon: 'refresh', category: '浏览器', key: 'Mod+R', enabled: shortcutEnabled, run: () => { const p = shortcutBrowser(); if (!p) return false; p.nav('reload'); return true; } });
// ⇧⌘R is owned by reviewAgent; it delegates here while a browser pane has focus.
register('browserHardReload', { title: '硬刷新（忽略缓存）', icon: 'refresh', category: '浏览器', enabled: shortcutEnabled, run: () => { const p = shortcutBrowser(); if (!p) return false; p.nav('reload', { hard: true }); return true; } });
register('browserBack', { title: '后退', icon: 'back', category: '浏览器', key: 'Mod+[', enabled: shortcutEnabled, run: () => { const p = shortcutBrowser(); if (!p) return false; p.nav('back'); return true; } });
register('browserForward', { title: '前进', icon: 'chevron', category: '浏览器', key: 'Mod+]', enabled: shortcutEnabled, run: () => { const p = shortcutBrowser(); if (!p) return false; p.nav('forward'); return true; } });
register('browserDemo', { title: '演示给 Agent 看', icon: 'pick', category: '浏览器', enabled: () => inShell() && [...bpanes.values()].some(p => p.ws === app.wsId && M.isWebUrl(p.cur()?.url)), run: () => {
  const p = findPane(x => x.ws === app.wsId && x.frame().visible && M.isWebUrl(x.cur()?.url)) || findPane(x => x.ws === app.wsId && M.isWebUrl(x.cur()?.url));
  if (!p) return false;
  revealPane(p.key); p.toggleRecord(); return true;
} });
register('browserPickElement', { title: '选取网页元素发给 Agent', icon: 'pick', category: '浏览器', enabled: () => inShell() && [...bpanes.values()].some((p) => p.ws === app.wsId && M.isWebUrl(p.cur()?.url)), run: () => {
  const p = findPane((x) => x.ws === app.wsId && x.frame().visible && M.isWebUrl(x.cur()?.url)) || findPane((x) => x.ws === app.wsId && M.isWebUrl(x.cur()?.url));
  if (!p) return false;
  revealPane(p.key);
  p.togglePick();
  return true;
} });
register('browserQuoteSelection', { title: '把选中文字引用给 Agent', icon: 'send', category: '浏览器', enabled: () => inShell() && [...bpanes.values()].some((p) => p.ws === app.wsId && p.native && M.isWebUrl(p.cur()?.url)), run: () => {
  const p = shortcutBrowser() || findPane((x) => x.ws === app.wsId && x.native && x.frame().visible && M.isWebUrl(x.cur()?.url));
  if (!p) return false;
  return quotePage(p);
} });
register('browserShowAgent', { title: '打开 Agent 正在用的浏览器标签', icon: 'agents', category: '浏览器', enabled: () => !!app.ws, run: () => {
  let best = null;
  for (const a of activity.values()) if (M.isActive(a) && (!best || a.seen > best.seen)) best = a;
  if (!best) { toast('现在没有 Agent 在用浏览器'); return true; }
  if (best.run) return openAgentTab(best.run);
  if (best.terminal) return openTerminalTab(best.terminal);
  if (best.tab) return showTab(best.tab);
  return false;
} });
const collapsibleBrowser = () => {
  const f = focusedPane();
  if (f?.kind === 'browser' && f.ws === app.wsId && f.canCollapse()) return f;
  return findPane((p) => !p.disposed && p.ws === app.wsId && visiblePane(p.key) && p.canCollapse())
    || findPane((p) => !p.disposed && p.ws === app.wsId && p.canCollapse());
};
register('collapseBrowser', {
  title: '收起浏览器', icon: 'panelRightClose', category: '浏览器',
  keywords: '折叠 隐藏 收起 浏览器 collapse hide browser',
  why: '当前没有可收起的浏览器窗格',
  enabled: () => !!collapsibleBrowser(),
  run: () => {
    const p = collapsibleBrowser();
    if (!p) return false;
    void p.hidePane();
    return true;
  },
});

const scheduleBadges = soon(() => badges(false));
let sock = null;
let observedAutoBrowsers = new WeakSet();
function onBrowserState(s) {
  if (s.state !== 'open') observedAutoBrowsers = new WeakSet();
  state = s;
  for (const p of bpanes.values()) p.renderConnection();
  if (s.state === 'open') renderAll();
}
function syncWorkspace() {
  if (workspace === app.wsId && workspaceHost === activeHostID()) return;
  if (typeof liveSteps !== 'undefined') liveSteps?.close();
  if (typeof detachRecording === 'function') detachRecording(workspaceHost);
  else stopRecording();
  resetBrowserControl();
  sock?.close(); sock = null;
  histories.clear(); zooms.clear(); actionCues.clear(); closeHistoryPopover();
  nativeFocus.clear();
  lastPointerPane = null;
  for (const p of bpanes.values()) {
    p.navigationRequest = null;
    p.creatingGroup = null;
    p.closeSuggestions();
  }
  workspace = app.wsId;
  workspaceHost = activeHostID();
  const saved = snapshots.get(workspace);
  tabs = saved?.tabs || []; groups = saved?.groups || []; host = saved?.host || null; revision = saved?.revision || 0; pushed = !!saved; tabsSig = null;
  known.clear(); activity.clear(); lastMine = null; picking = null;
  clearTimeout(expiryTimer); expiryTimer = 0;
  for (const t of tabs) known.add(t.id);
  closedWeb = [];
  problems.clear(); closeProblemsPopover(); problemListWanted = null;
  if (typeof scheduleBadges === 'function') scheduleBadges();
  if (!workspace) return;
  if (inShell() && shellHas(SHELL_CAP.browserReopen)) nativeBrowser('closedTabs');
  if (inShell() && shellHas(SHELL_CAP.browserProblems)) nativeBrowser('problems', { action: 'state' });
  const ws = workspace, hostID = workspaceHost;
  const mine = () => workspace === ws && workspaceHost === hostID;
  sock = new BrowserConnection({ ws, client: activeClient(), onMessage: (m) => { if (mine()) onEvent(m); }, onState: onBrowserState });
  sock.start();
}
export function initBrowser() {
  ensureKeyboardTabWatch();
  publishBrowserDark();
  const ISOLATED_SUBTREE = '.xterm, .tabbar, .tabs, .ahp-list, .chat-list, .sb-tree, .files-list, .file-code, .file-markdown, .vault-list, .sv-list, .wt-scroll';
  // xterm rewrites its root's class on every pointer move without changing it, so a mutation record is
  // a change only when the attribute's value differs; a pointer over a terminal then costs no frame flush.
  const changed = (records) => records.some((r) => {
    const node = r.target.nodeType === 1 ? r.target : r.target.parentElement;
    // Isolated scrollable/list subtrees and descendants of non-browser panes
    // repaint inside a fixed container and cannot move a sibling native browser
    // view. Pane/layout container attribute changes remain observed.
    if (node?.closest?.(ISOLATED_SUBTREE) && (r.type === 'childList' || !node.matches?.(ISOLATED_SUBTREE))) return false;
    if (node?.closest?.('.pane:not(.bw-pane)') && (r.type === 'childList' || !node.matches?.('.pane'))) return false;
    return r.type !== 'attributes' || r.target.getAttribute(r.attributeName) !== r.oldValue;
  });
  mainMo = new MutationObserver((records) => { if (changed(records)) { count('browser.mutation'); scheduleFrames(); } });
  // A popup is drawn inside the page, under the native pane. Post its
  // rectangles from the observer's microtask (before paint) so the shell can
  // park the native view in the same frame; rAF would be one frame too late.
  const rootMo = new MutationObserver(records => { if (changed(records)) publishOverlay(); });
  const rootSizes = new ResizeObserver(() => publishOverlay());
  let roots = [];
  let overlayWatching = false;
  function watchOverlays() {
    const next = [...document.querySelectorAll('[data-native-overlay]')];
    if (next.length === roots.length && next.every((el, i) => el === roots[i])) return;
    rootMo.disconnect(); rootSizes.disconnect();
    roots = next;
    for (const el of roots) {
      // Observe the frame, not its terminal output subtree. Drag transforms,
      // collapsed triggers and resized popovers all use the same contract.
      rootMo.observe(el, { attributes: true, attributeOldValue: true, attributeFilter: ['class', 'style', 'hidden'] });
      rootSizes.observe(el);
    }
  }
  const isRegistered = (node) => node.nodeType === 1 && (
    (node.hasAttribute ? node.hasAttribute('data-native-overlay') : node.matches('[data-native-overlay]'))
    || (node.childElementCount > 0 && !!node.querySelector('[data-native-overlay]'))
  );
  const hasRegistered = (list) => {
    if (!list) return false;
    for (let i = 0; i < list.length; i++) if (isRegistered(list[i])) return true;
    return false;
  };
  const OVERLAY_ISOLATED_SUBTREE = '.xterm, .tabbar, .tabs, .ahp-list, .pane-head, #statusbar, .agent-chat, .chat-list, .sb-tree, .files-list, .file-code, .file-markdown, .vault-list, .sv-list, .wt-scroll';
  const hasOverlayMutation = (records) => {
    for (let i = 0; i < records.length; i++) {
      const r = records[i];
      if (r.type === 'attributes') return true;
      // Isolated panel/list subtrees never mount [data-native-overlay] roots.
      if (r.target?.closest?.(OVERLAY_ISOLATED_SUBTREE)) continue;
      if (hasRegistered(r.addedNodes) || hasRegistered(r.removedNodes)) return true;
    }
    return false;
  };
  const overlayMo = new MutationObserver(records => {
    if (!hasOverlayMutation(records)) return;
    watchOverlays();
    publishOverlay();
  });
  function syncOverlayRoots() {
    if (!overlayWatching) return document.querySelectorAll('[data-native-overlay]');
    const pending = overlayMo.takeRecords?.();
    if (pending?.length && hasOverlayMutation(pending)) {
      watchOverlays();
      if (typeof queueMicrotask === 'function') queueMicrotask(publishOverlay);
      else Promise.resolve().then(publishOverlay);
    }
    return roots;
  }
  readOverlayRoots = syncOverlayRoots;
  syncOverlayWatch = () => {
    const want = hasNativePane();
    if (want === overlayWatching) return;
    overlayWatching = want;
    if (want) {
      overlayMo.observe(document.body, { childList: true, subtree: true, attributes: true, attributeFilter: ['data-native-overlay'] });
      watchOverlays();
    } else {
      overlayMo.disconnect(); rootMo.disconnect(); rootSizes.disconnect(); roots = [];
    }
    publishOverlay();
  };
  watchMain();
  // A popup's input or first item takes focus a moment after it opens: tell the shell then.
  document.addEventListener('focusin', () => { if (overlaySent !== NO_OVERLAY) publishOverlay(); }, true);
  // Any DOM focus means the keyboard is Argo's page, not a tab's native view:
  // the shortcuts must fall back to the real DOM-focus test (F7).
  document.addEventListener('focusin', () => nativeFocus.clear(), true);
  // B-3: remember the pane a pointer landed in, so a click on its non-focusable
  // header/toolbar background (DOM focus goes to <body>) still counts.
  document.addEventListener('pointerdown', (e) => {
    lastPointerPane = e.target?.closest?.('.bw-pane')?.dataset?.browser || null;
    if (e.isTrusted) noteUse(paneAt(e.target)?.cur()?.id || null);
  }, true);
  document.addEventListener('keydown', (e) => {
    const p = e.isTrusted && paneAt(e.target);
    if (p) noteUse(p.cur()?.id || null);
  }, true);
  // The keyboard moved to a terminal or another pane without a click.
  document.addEventListener('focusin', (e) => { if (!paneAt(e.target)) noteUse(null); }, true);
  // B-4: focus moved from the address/find bar to anything else (a terminal,
  // the settings page, another pane's button): a keyboard handoff requested
  // while the view was parked no longer matches the page's focus, so cancel it.
  document.addEventListener('focusin', (e) => {
    if (!inShell() || !hasNativePane()) return;
    if (e.target?.closest?.('.bw-addr-wrap, .bw-find, .bw-view')) return;
    nativeAction({ type: 'browser', hostID: workspaceHost || activeHostID(), op: 'keyboard', target: 'cancel', ws: app.wsId });
  }, true);
  window.addEventListener('resize', () => {
    for (const p of bpanes.values()) {
      if (!p.disposed && p.st?.previewPos && p.el?.classList?.contains('bw-previewing')) p.syncPreviewPosition?.();
    }
    scheduleFrames();
  });
  const scrollAffectsBrowser = (target) => {
    if (!(target instanceof Element)) return true;
    if (target.closest('.xterm')) return false;
    if (!overlayWatching) return true;
    for (const p of bpanes.values()) {
      if (!p.disposed && p.native && p.ws === app.wsId && p.view && target !== p.view && target.contains(p.view)) return true;
    }
    for (const r of syncOverlayRoots()) {
      if (target !== r && target.contains(r)) return true;
    }
    return false;
  };
  window.addEventListener('scroll', (e) => {
    if (!hasNativePane() && overlaySent === NO_OVERLAY) return;
    if (scrollAffectsBrowser(e.target)) scheduleFrames();
  }, true);
  // Esc in Argo's own UI also ends a pick (the page overlay handles its own).
  document.addEventListener('keydown', (e) => { if (picking && e.key === 'Escape' && !isImeOwned(e)) nativeBrowser('pick', { tab: picking, on: false }); }, true);
  document.addEventListener('visibilitychange', scheduleFrames);
  for (const ev of ['context', 'terminals-changed']) bus.on(ev, scheduleFrames);
  bus.on('pane-zoom', () => {
    const canCheckVisible = typeof visiblePane === 'function';
    for (const p of bpanes.values()) {
      if (p._updateDirty && p.ws === app.wsId && (!canCheckVisible || visiblePane(p.key))) {
        p._updateDirty = false;
        p.render();
      }
    }
    scheduleFrames();
  });
  bus.on('workspace', () => { syncWorkspace(); scheduleFrames(); });
  // An Agent, terminal, or context change can add, swap, or reveal Agent
  // terminal panes whose headers carry browser badges; coalesce bursts once.
  for (const ev of ['agents', 'terminals-changed', 'context']) bus.on(ev, scheduleBadges);
  bus.on('settings', (s, meta) => { publishBrowserDark(meta?.persisted !== false); renderAll(); });
  const closeOrphanPopovers = (force = false) => {
    const canVis = typeof visiblePane === 'function';
    if (closeHistoryPopover.pane && (force || (canVis && !visiblePane(closeHistoryPopover.pane)))) closeHistoryPopover();
    if (closeProblemsPopover.pane && (force || (canVis && !visiblePane(closeProblemsPopover.pane)))) closeProblemsPopover();
    if (liveSteps?.pane && (force || (canVis && !visiblePane(liveSteps.pane)))) liveSteps.close();
  };
  for (const ev of ['context', 'terminals-changed', 'pane-zoom']) bus.on(ev, () => closeOrphanPopovers(false));
  bus.on('host', () => closeOrphanPopovers(true));
  bus.on('manual-reconnect', () => { sock?.retry(); });
  bus.on('browser-open', ({ url }) => { if (M.isWebUrl(url)) openInLoom(url); });
  window.addEventListener('pagehide', () => {
    sock?.suspend();
    clearTimeout(expiryTimer); expiryTimer = 0;
    cancelAnimationFrame(raf); raf = 0;
    for (const p of bpanes.values()) p.syncVisibility();
  });
  window.addEventListener('pageshow', (ev) => { if (ev.persisted) { sock?.start(); armExpiry(); scheduleFrames(); } });
  syncWorkspace();
}
const deadFocus = (a) => !a || a === document.body || a === document.documentElement || !a.isConnected || a.getClientRects().length === 0 || a.classList.contains('bw-view');
export function onNativeBrowser(ev) {
  // The shell keeps one browser per host and always tags what it sends. A
  // browser event without a host cannot be attributed: reject it rather than
  // acting on the page's current host (L6).
  if (typeof ev?.hostID !== 'string' || !ev.hostID) return false;
  if (ev.type === 'groupCloseResult') {
    groupCloseRequests.get(ev.requestId)?.receive(ev);
    return true;
  }
  // The answer to Settings' 「清除浏览历史」 of one host: the row can belong to
  // any host, so it is not tied to the host or workspace on screen (D50 Q3).
  if (ev.type === 'browserHistory' && typeof ev.cleared === 'boolean') {
    const name = multiHost() ? hostView(ev.hostID)?.name : '';
    if (ev.cleared) toast(name ? `已清除「${name}」在本地的浏览历史` : '已清除这台远程在本地的浏览历史');
    else if (ev.error) toast(String(ev.error), 'warn');
    return true;
  }
  // L4: a host the page has just left gives the keyboard back from its view
  // while it parks it (yieldPage). The page's own focus is all it touches, so
  // it is handled for any host; that host's tab ids say nothing here.
  if (ev.type === 'focusReturn' && ev.hostID !== (workspaceHost || activeHostID())) {
    if (deadFocus(document.activeElement)) focusCurrent();
    return true;
  }
  if (ev.type === 'remoteChooser') return handleRemoteChooser(ev);
  if (ev.type === 'demo' && !ev.active) { onDemo(ev); return true; }
  if (ev.hostID !== (workspaceHost || activeHostID())) return false;
  if (ev?.type === 'history') {
    if (ev.ws !== workspace) return false;
    histories.set(ev.tab, Array.isArray(ev.entries) ? ev.entries.slice(0,200) : []);
    if (!histories.get(ev.tab).length && typeof closeHistoryPopover === 'function' && closeHistoryPopover.tab === ev.tab) closeHistoryPopover();
    renderAll(); return true;
  }
  if (ev?.type === 'historyError') { if(ev.ws===workspace) toast(ev.message, 'warn'); return true; }
  if (ev?.type === 'assistance') {
    if (ev.request) assistance.set(ev.tab, { ...ev.request, ws: ev.ws }); else assistance.delete(ev.tab);
    renderAll(); return true;
  }
  if (ev?.type === 'focus') {
    if (ev.ws !== workspace || ev.ws !== app.wsId) return false;
    const pane = findPane(p => p.key === ev.pane && p.native && p.ws === ev.ws && p.st.tab === ev.tab && p.frame().visible);
    if (!pane) return false;
    // Update pane ownership without moving DOM focus out of the native WKView
    // (which may currently hold a marked-text composition). Remember that the
    // shell, not Argo's page, holds the keyboard for this tab (F7).
    notePaneFocus(pane.key);
    if (pane.st.autoBrowser) pane.retain();
    pane.userLockedTab = ev.tab;
    nativeFocus.set(pane.id, { tab: ev.tab, at: performance.now() });
    return true;
  }
  if (ev?.type === 'focusReturn') {
    // The shell took the keyboard back from a native view that went out of sight (its pane closed or put
    // away): typing goes to the page's own focus, which may name nothing, an element that is gone or hidden,
    // or the view's placeholder. Then it goes to the current pane (a terminal just split off, say).
    if (typeof ev.tab === 'string') {
      for (const [id, f] of nativeFocus) if (f.tab === ev.tab) nativeFocus.delete(id);
    } else nativeFocus.clear();
    if (deadFocus(document.activeElement)) focusCurrent();
    return true;
  }
  if (ev?.type === 'zoom') {
    if (ev.ws !== workspace || typeof ev.tab !== 'string') return false;
    const z = M.zoomState(ev);
    if (!z) return false;
    zooms.set(ev.tab, z);
    for (const p of bpanes.values()) if (p.cur()?.id === ev.tab) p.render();
    return true;
  }
  if (ev?.type === 'find') {
    if (ev.ws !== workspace || ev.ws !== app.wsId || typeof ev.tab !== 'string') return false;
    const pane = findPane((p) => p.cur()?.id === ev.tab);
    if (!pane?.findUI) return false;
    pane.findUI.apply(ev);
    return true;
  }
  if (ev?.type === 'browserHistory') {
    if (ev.ws !== workspace || ev.ws !== app.wsId) return false;
    // Only a response to the query this pane is waiting for, and only while
    // the user is still in the address field: a late or unsolicited answer
    // never opens the list (F1).
    if (typeof ev.query !== 'string' || !Array.isArray(ev.candidates)) return false;
    for (const p of bpanes.values()) {
      if (p.ws !== app.wsId || p.addrPending !== ev.query || document.activeElement !== p.addr) continue;
      p.addrPending = null;
      p.applyCandidates(ev.candidates);
    }
    return true;
  }
  if (ev?.type === 'findReset') {
    if (ev.ws !== workspace || ev.ws !== app.wsId || typeof ev.tab !== 'string') return false;
    findPane((p) => p.cur()?.id === ev.tab)?.findUI?.resetResult();
    return true;
  }
  if (ev?.type === 'closedTabs') {
    if (ev.ws !== workspace) return false;
    closedWeb = M.closedTabsFrom(ev);
    return true;
  }
  if (ev?.type === 'problems') {
    if (ev.ws !== workspace || typeof ev.tab !== 'string') return false;
    problems.set(ev.tab, { recording: ev.recording === true, errors: Number(ev.errors) || 0, failed: Number(ev.failed) || 0 });
    for (const p of bpanes.values()) if (p.cur()?.id === ev.tab) p.sendFrame();
    return true;
  }
  if (ev?.type === 'problemList') {
    if (ev.ws !== workspace || typeof ev.tab !== 'string') return false;
    // Only the list this page asked for, into the pane that asked.
    const wanted = problemListWanted;
    if (wanted?.tab !== ev.tab) return true;
    problemListWanted = null;
    findPane((p) => p.key === wanted.pane)?.showProblems(ev);
    return true;
  }
  if (ev?.type === 'downloadSent') {
    if (ev.ws !== workspace || typeof ev.id !== 'string') return false;
    onDownloadSent(ev);
    return true;
  }
  if (ev?.type === 'sleeping') {
    if (ev.ws !== workspace) return false;
    const next = M.sleepingFrom(ev);
    if (!next) return false;
    const own = sleeping.bound(ev.hostID || workspaceHost || activeHostID());
    own.clear();
    for (const id of next) own.add(id);
    renderAll();
    return true;
  }
  if (ev?.type === 'crashed') {
    // B-11: the shell reloaded a crashed page; say so instead of a silent reload.
    if (ev.ws !== workspace || typeof ev.tab !== 'string') return false;
    toast(M.crashText(ev, tabById(ev.tab)), 'warn');
    return true;
  }
  if (ev?.type === 'loadError') {
    if (ev.ws !== workspace || ev.ws !== app.wsId || typeof ev.tab !== 'string') return false;
    const message = typeof ev.message === 'string' ? ev.message.trim() : '';
    if (message) loadErrors.set(ev.tab, { message, url: typeof ev.url === 'string' ? ev.url : '' });
    else loadErrors.delete(ev.tab);
    for (const p of bpanes.values()) if (p.cur()?.id === ev.tab) p.render();
    return true;
  }
  if (ev?.type === 'demo') { onDemo(ev); return true; }
  if (ev?.type === 'action') {
    if (ev.ws !== workspace) return false;
    const cue = M.actionFrom(ev);
    if (!cue) return false;
    actionCues.set(cue.tab, cue);
    for (const p of bpanes.values()) if (p.cur()?.id === cue.tab) p.renderAgentBar();
    return true;
  }
  if (ev?.type === 'open' && M.isWebUrl(ev.url)) return openInLoom(ev.url);
  if (ev?.type === 'host' || ev?.type === 'tabs' || ev?.type === 'takeover' || ev?.type === 'activity') {
    if (!ev.ws || ev.ws !== workspace) return false;
  }
  if (ev?.type === 'host' || ev?.type === 'tabs' || ev?.type === 'takeover') {
    if (ev.type === 'host' && ev.host) onHost(ev);
    else if (ev.type === 'tabs' && (!Number.isSafeInteger(ev.revision) || ev.revision >= revision)) onTabs(ev);
    else if (ev.type === 'takeover') applyTakeover(ev);
    return true;
  }
  if (ev?.type === 'activity') { onActivity(ev); return true; }
  if (ev?.type === 'pick') {
    if (ev.ws !== workspace) return false;
    onPick(ev);
    return true;
  }
  if (ev?.type === 'quote') {
    if (ev.ws !== workspace) return false;
    onQuote(ev);
    return true;
  }
  return false;
}
export const paneCount = () => bpanes.size; // freezewatch: what the page tells the shell about itself
export const tabCount = () => tabs.length; // FT65-05: this workspace's web tabs, one shell web view each
bus.on('workspace-deleted', ({ hostID, wsID } = {}) => {
  if (wsID) snapshots.bound(hostID || activeHostID()).delete(wsID);
});
bus.on('hosts-removed', (ids = []) => {
  if (!Array.isArray(ids)) return;
  for (const id of ids) snapshots.bound(id).clear();
});
export const _debug = { get tabs() { return tabs; }, get findBar() { return findBar; }, get host() { return host; }, get picking() { return picking; }, get recording() { return recording; }, loadErrors, panes: bpanes, activity, flushFrames, renderAll, overlayRects, publishOverlay, onEvent, get socket() { return sock; }, get revision() { return revision; } };
